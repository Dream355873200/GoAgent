package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Dream355873200/GoAgent/message"
	"github.com/Dream355873200/GoAgent/provider"
)

// Responses API（POST {BaseURL}/responses）支持：
//   - previous_response_id、prompt_cache_key、prompt_cache_retention
//   - reasoning.effort + reasoning.summary + reasoning.encrypted_content 多轮回传
//   - text.format Structured Outputs（json_object / json_schema）
//   - 流式 function_call 完成即发射 EventToolUseStart（真正的流式工具并发派发）
//   - input_tokens_details.cached_tokens 与 output_tokens_details.reasoning_tokens 归一化

type responsesUsage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	TotalTokens        int `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details,omitempty"`
	OutputTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details,omitempty"`
}

func (u *responsesUsage) toUsage() provider.Usage {
	if u == nil {
		return provider.Usage{}
	}
	cached := 0
	if u.InputTokensDetails != nil {
		cached = u.InputTokensDetails.CachedTokens
	}
	reasoning := 0
	if u.OutputTokensDetails != nil {
		reasoning = u.OutputTokensDetails.ReasoningTokens
	}
	return provider.Usage{
		InputTokens:     max(u.InputTokens-cached, 0),
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: cached,
		ReasoningTokens: reasoning,
	}
}

type responsesOutputItem struct {
	ID               string `json:"id,omitempty"`
	Type             string `json:"type"` // "message" | "function_call" | "reasoning"
	Role             string `json:"role,omitempty"`
	CallID           string `json:"call_id,omitempty"`
	Name             string `json:"name,omitempty"`
	Arguments        string `json:"arguments,omitempty"`
	EncryptedContent string `json:"encrypted_content,omitempty"`
	Summary          []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"summary,omitempty"`
	Content []struct {
		Type string `json:"type"` // "output_text" | "refusal"
		Text string `json:"text,omitempty"`
	} `json:"content,omitempty"`
}

type responsesObject struct {
	ID                string                `json:"id,omitempty"`
	Status            string                `json:"status,omitempty"`
	Output            []responsesOutputItem `json:"output,omitempty"`
	Usage             *responsesUsage       `json:"usage,omitempty"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details,omitempty"`
	Error *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error,omitempty"`
}

func (p *Provider) buildResponsesBody(req *provider.Request, stream bool) ([]byte, error) {
	p.mu.RLock()
	model := p.config.Model
	disableTools := p.config.DisableTools
	extra := p.config.ExtraBody
	p.mu.RUnlock()
	if req.Model != "" {
		model = req.Model
	}

	body := map[string]any{
		"model":  model,
		"input":  toResponsesInput(req.Messages),
		"stream": stream,
	}

	instructions := req.SystemPrompt
	if instructions == "" && len(req.SystemBlocks) > 0 {
		var parts []string
		for _, sb := range req.SystemBlocks {
			if sb.Text != "" {
				parts = append(parts, sb.Text)
			}
		}
		instructions = strings.Join(parts, "\n\n")
	}
	if instructions != "" {
		body["instructions"] = instructions
	}
	if req.MaxTokens > 0 {
		body["max_output_tokens"] = req.MaxTokens
	}
	if req.PreviousResponseID != "" {
		body["previous_response_id"] = req.PreviousResponseID
	}
	if req.PromptCacheKey != "" {
		body["prompt_cache_key"] = req.PromptCacheKey
	}
	if req.PromptCacheRetention != "" {
		body["prompt_cache_retention"] = req.PromptCacheRetention
	}
	if !p.thinkingKnobDisabled(model) && req.ReasoningEffort != "" && req.ReasoningEffort != "off" {
		body["reasoning"] = map[string]any{
			"effort":  req.ReasoningEffort,
			"summary": "auto",
		}
		body["include"] = []string{"reasoning.encrypted_content"}
	}
	if rf := req.ResponseFormat; rf != nil {
		if tf := buildResponsesTextFormat(rf); tf != nil {
			body["text"] = map[string]any{"format": tf}
		}
	}
	if len(req.Tools) > 0 && !disableTools {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			entry := map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.InputSchema,
			}
			if t.Strict {
				entry["strict"] = true
			}
			tools = append(tools, entry)
		}
		body["tools"] = tools
	}
	if len(extra) > 0 {
		maps.Copy(body, extra)
	}
	return json.Marshal(body)
}

func buildResponsesTextFormat(rf *provider.ResponseFormat) map[string]any {
	switch rf.Type {
	case "json_object":
		return map[string]any{"type": "json_object"}
	case "json_schema":
		name := rf.Name
		if name == "" {
			name = "response"
		}
		f := map[string]any{
			"type":   "json_schema",
			"name":   name,
			"schema": rf.Schema,
		}
		if rf.Description != "" {
			f["description"] = rf.Description
		}
		if rf.Strict {
			f["strict"] = true
		}
		return f
	default:
		return nil
	}
}

func toResponsesInput(msgs []message.Message) []map[string]any {
	var items []map[string]any
	for _, msg := range msgs {
		switch msg.Role {
		case message.RoleUser:
			if message.IsToolResultMessage(msg) {
				for _, b := range msg.Content {
					if b.Type != "tool_result" {
						continue
					}
					items = append(items, map[string]any{
						"type":    "function_call_output",
						"call_id": b.ForToolUseID,
						"output":  b.Text,
					})
				}
				continue
			}
			var parts []map[string]any
			for _, b := range msg.Content {
				switch b.Type {
				case "text":
					if t := stripThinkTags(b.Text); t != "" {
						parts = append(parts, map[string]any{"type": "input_text", "text": t})
					}
				case "image":
					if b.Data != "" {
						media := b.MediaType
						if media == "" {
							media = "image/png"
						}
						parts = append(parts, map[string]any{
							"type":      "input_image",
							"image_url": "data:" + media + ";base64," + b.Data,
						})
					}
				case "document":
					if b.Data != "" {
						media := b.MediaType
						if media == "" {
							media = "application/pdf"
						}
						name := b.Title
						if name == "" {
							name = "document.pdf"
						}
						parts = append(parts, map[string]any{
							"type":      "input_file",
							"filename":  name,
							"file_data": "data:" + media + ";base64," + b.Data,
						})
					}
				}
			}
			if len(parts) > 0 {
				items = append(items, map[string]any{
					"type":    "message",
					"role":    "user",
					"content": parts,
				})
			}

		case message.RoleAssistant:
			var textParts []map[string]any
			for _, b := range msg.Content {
				switch b.Type {
				case "redacted_thinking":
					// 回传 OpenAI Responses API 的加密推理项以保持多轮思维连续性。
					if b.Data != "" {
						item := map[string]any{
							"type":              "reasoning",
							"encrypted_content": b.Data,
							"summary":           []any{},
						}
						if b.Signature != "" {
							item["id"] = b.Signature
						}
						items = append(items, item)
					}
				case "text":
					if t := stripThinkTags(b.Text); t != "" {
						textParts = append(textParts, map[string]any{"type": "output_text", "text": t})
					}
				case "tool_use":
					if len(textParts) > 0 {
						items = append(items, map[string]any{
							"type":    "message",
							"role":    "assistant",
							"content": textParts,
						})
						textParts = nil
					}
					args := string(b.Input)
					if args == "" {
						args = "{}"
					}
					items = append(items, map[string]any{
						"type":      "function_call",
						"call_id":   b.ToolUseID,
						"name":      b.ToolName,
						"arguments": args,
					})
				}
			}
			if len(textParts) > 0 {
				items = append(items, map[string]any{
					"type":    "message",
					"role":    "assistant",
					"content": textParts,
				})
			}
		}
	}
	return items
}

func (p *Provider) doResponses(ctx context.Context, jsonBody []byte) (*http.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.config.BaseURL+"/responses", bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("创建 Responses HTTP 请求失败: %w", err)
	}
	p.setHeaders(httpReq)
	resp, err := p.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("Responses HTTP 请求失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		dumpFailedRequest(jsonBody)
		return nil, p.handleHTTPError(resp)
	}
	return resp, nil
}

func (p *Provider) completeResponses(ctx context.Context, req *provider.Request) (*provider.Response, error) {
	body, err := p.buildResponsesBody(req, false)
	if err != nil {
		return nil, err
	}
	resp, err := p.doResponses(ctx, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var ro responsesObject
	if err := json.NewDecoder(resp.Body).Decode(&ro); err != nil {
		return nil, fmt.Errorf("解析 Responses 响应失败: %w", err)
	}
	if ro.Error != nil && ro.Error.Message != "" {
		return nil, fmt.Errorf("Responses API 错误 (%s): %s", ro.Error.Code, ro.Error.Message)
	}
	msg, stopReason := fromResponsesObject(&ro)
	return &provider.Response{
		Message:    msg,
		Usage:      ro.Usage.toUsage(),
		StopReason: stopReason,
	}, nil
}

func fromResponsesObject(ro *responsesObject) (message.Message, provider.StopReason) {
	var blocks []message.ContentBlock
	hasToolCall := false
	for _, item := range ro.Output {
		switch item.Type {
		case "reasoning":
			var sum strings.Builder
			for _, s := range item.Summary {
				if s.Text != "" {
					sum.WriteString(s.Text)
				}
			}
			if sum.Len() > 0 {
				blocks = append(blocks, message.ContentBlock{Type: "thinking", Thinking: sum.String()})
			}
			if item.EncryptedContent != "" {
				blocks = append(blocks, message.ContentBlock{
					Type:      "redacted_thinking",
					Data:      item.EncryptedContent,
					Signature: item.ID,
				})
			}
		case "message":
			for _, c := range item.Content {
				if c.Text != "" {
					blocks = append(blocks, message.ContentBlock{
						Type: "text",
						Text: stripThinkTags(c.Text),
					})
				}
			}
		case "function_call":
			hasToolCall = true
			args := sanitizeToolCallArgs(item.Arguments)
			blocks = append(blocks, message.ContentBlock{
				Type:      "tool_use",
				ToolUseID: item.CallID,
				ToolName:  item.Name,
				Input:     json.RawMessage(args),
			})
		}
	}
	stopReason := provider.StopEndTurn
	if ro.IncompleteDetails != nil && ro.IncompleteDetails.Reason == "max_output_tokens" {
		stopReason = provider.StopMaxTokens
	} else if hasToolCall {
		stopReason = provider.StopToolUse
	}
	return message.Message{Role: message.RoleAssistant, Content: blocks}, stopReason
}

func (p *Provider) streamResponses(ctx context.Context, req *provider.Request) (<-chan provider.StreamEvent, error) {
	body, err := p.buildResponsesBody(req, true)
	if err != nil {
		return nil, err
	}
	resp, err := p.doResponses(ctx, body)
	if err != nil {
		return nil, err
	}
	out := make(chan provider.StreamEvent, 64)
	go p.consumeResponsesStream(ctx, resp, out)
	return out, nil
}

func (p *Provider) consumeResponsesStream(ctx context.Context, resp *http.Response, out chan<- provider.StreamEvent) {
	defer close(out)
	defer resp.Body.Close()

	var timedOut atomic.Bool
	idleTimer := time.AfterFunc(streamIdleTimeout, func() {
		timedOut.Store(true)
		_ = resp.Body.Close()
	})
	defer idleTimer.Stop()

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)

	var (
		fullText      strings.Builder
		fullThinking  strings.Builder
		redactedItems []message.ContentBlock
		emittedCalls  = map[string]bool{}
		toolCalls     []message.ToolCall
		finalUsage    *provider.Usage
		stopReason    = provider.StopEndTurn
	)
	type callAccum struct {
		callID string
		name   string
		args   strings.Builder
	}
	callsByItem := map[string]*callAccum{}
	var eventName string

	emitCall := func(itemID, callID, name, rawArgs string) {
		key := callID
		if key == "" {
			key = itemID
		}
		if key == "" || emittedCalls[key] {
			return
		}
		emittedCalls[key] = true
		tc := message.ToolCall{
			ID:    callID,
			Name:  name,
			Input: json.RawMessage(sanitizeToolCallArgs(rawArgs)),
		}
		toolCalls = append(toolCalls, tc)
		out <- provider.StreamEvent{Type: provider.EventToolUseStart, ToolCall: &tc}
	}

	for scanner.Scan() {
		idleTimer.Reset(streamIdleTimeout)
		if ctx.Err() != nil {
			out <- provider.StreamEvent{Type: provider.EventError, Error: ctx.Err()}
			return
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if raw == "" || raw == "[DONE]" {
			continue
		}

		var ev struct {
			Type      string               `json:"type"`
			Delta     string               `json:"delta"`
			ItemID    string               `json:"item_id"`
			CallID    string               `json:"call_id"`
			Name      string               `json:"name"`
			Arguments string               `json:"arguments"`
			Item      *responsesOutputItem `json:"item"`
			Response  *responsesObject     `json:"response"`
			Error     *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			continue
		}
		typ := ev.Type
		if typ == "" {
			typ = eventName
		}

		switch typ {
		case "response.output_text.delta":
			if ev.Delta != "" {
				fullText.WriteString(ev.Delta)
				out <- provider.StreamEvent{Type: provider.EventTextDelta, Text: ev.Delta}
			}
		case "response.reasoning_summary_text.delta":
			if ev.Delta != "" {
				fullThinking.WriteString(ev.Delta)
				out <- provider.StreamEvent{Type: provider.EventThinkingDelta, Thinking: ev.Delta}
			}
		case "response.output_item.added":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				callsByItem[ev.Item.ID] = &callAccum{callID: ev.Item.CallID, name: ev.Item.Name}
			}
		case "response.function_call_arguments.delta":
			if acc := callsByItem[ev.ItemID]; acc != nil {
				acc.args.WriteString(ev.Delta)
			}
		case "response.function_call_arguments.done":
			acc := callsByItem[ev.ItemID]
			callID, name := ev.CallID, ev.Name
			args := ev.Arguments
			if acc != nil {
				if callID == "" {
					callID = acc.callID
				}
				if name == "" {
					name = acc.name
				}
				if args == "" {
					args = acc.args.String()
				}
			}
			emitCall(ev.ItemID, callID, name, args)
		case "response.output_item.done":
			if ev.Item == nil {
				continue
			}
			switch ev.Item.Type {
			case "function_call":
				emitCall(ev.Item.ID, ev.Item.CallID, ev.Item.Name, ev.Item.Arguments)
			case "reasoning":
				if ev.Item.EncryptedContent != "" {
					redactedItems = append(redactedItems, message.ContentBlock{
						Type:      "redacted_thinking",
						Data:      ev.Item.EncryptedContent,
						Signature: ev.Item.ID,
					})
				}
			}
		case "response.completed", "response.incomplete":
			if ev.Response != nil {
				if ev.Response.Usage != nil {
					u := ev.Response.Usage.toUsage()
					finalUsage = &u
				}
				if ev.Response.IncompleteDetails != nil && ev.Response.IncompleteDetails.Reason == "max_output_tokens" {
					stopReason = provider.StopMaxTokens
				}
			}
		case "response.failed", "error":
			msg := "Responses API 流式错误"
			if ev.Error != nil && ev.Error.Message != "" {
				msg = ev.Error.Message
			} else if ev.Response != nil && ev.Response.Error != nil && ev.Response.Error.Message != "" {
				msg = ev.Response.Error.Message
			}
			out <- provider.StreamEvent{Type: provider.EventError, Error: fmt.Errorf("%s", msg)}
			return
		}
	}

	if err := scanner.Err(); err != nil {
		if timedOut.Load() {
			out <- provider.StreamEvent{Type: provider.EventError, Error: fmt.Errorf("Responses 流空闲超时（%s 无数据）", streamIdleTimeout)}
			return
		}
		if ctx.Err() != nil {
			out <- provider.StreamEvent{Type: provider.EventError, Error: ctx.Err()}
			return
		}
		out <- provider.StreamEvent{Type: provider.EventError, Error: fmt.Errorf("读取 Responses SSE 流失败: %w", err)}
		return
	}

	if len(toolCalls) > 0 && stopReason == provider.StopEndTurn {
		stopReason = provider.StopToolUse
	}
	var blocks []message.ContentBlock
	if fullThinking.Len() > 0 {
		blocks = append(blocks, message.ContentBlock{Type: "thinking", Thinking: fullThinking.String()})
	}
	blocks = append(blocks, redactedItems...)
	if fullText.Len() > 0 {
		blocks = append(blocks, message.ContentBlock{Type: "text", Text: fullText.String()})
	}
	for _, tc := range toolCalls {
		blocks = append(blocks, message.ContentBlock{
			Type:      "tool_use",
			ToolUseID: tc.ID,
			ToolName:  tc.Name,
			Input:     tc.Input,
		})
	}
	if finalUsage != nil {
		out <- provider.StreamEvent{Type: provider.EventUsage, Usage: finalUsage}
	}
	out <- provider.StreamEvent{
		Type:       provider.EventMessageComplete,
		Message:    &message.Message{Role: message.RoleAssistant, Content: blocks},
		StopReason: stopReason,
	}
}
