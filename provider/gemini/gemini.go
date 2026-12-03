// Package gemini 实现基于官方 google.golang.org/genai SDK 的 Google Gemini Provider。
//
// 支持 Gemini Developer API（APIKey）与 Vertex AI（Project + Location），覆盖：
//   - 流式与非流式推理（Stream / Complete）
//   - 工具调用（FunctionCall / FunctionResponse，含原始 JSON Schema 透传）
//   - Thinking（IncludeThoughts + ThinkingBudget / ThinkingLevel + ThoughtSignature 回传）
//   - 多模态输入（图片 / PDF 文档 / 音频）
//   - Structured Outputs（ResponseMIMEType + ResponseJsonSchema）
//   - 服务端精确 token 计数（CountTokens）与运行时切换模型（SetModel）
package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"google.golang.org/genai"

	"github.com/Dream355873200/GoAgent/message"
	"github.com/Dream355873200/GoAgent/provider"
)

// DefaultModel 是未指定模型时的默认 Gemini 模型。
const DefaultModel = "gemini-2.5-flash"

// Config 配置 Gemini Provider。
type Config struct {
	// APIKey Gemini Developer API 密钥（Vertex AI 模式可留空改走 ADC）。
	APIKey string
	// Model 默认模型 ID（默认 gemini-2.5-flash）。
	Model string
	// BaseURL 可选自定义端点（代理 / 测试 mock）。
	BaseURL string
	// Backend 可选后端（默认 Gemini API；填 Project 时自动使用 Vertex AI）。
	Backend genai.Backend
	// Project / Location 用于 Vertex AI。
	Project  string
	Location string
	// HTTPClient 可选自定义 HTTP 客户端（代理 / OTel / httprr）。
	HTTPClient *http.Client
	// ContextWindow / MaxOutputTokens 可选覆盖默认值。
	ContextWindow   int
	MaxOutputTokens int
}

// Provider 实现 provider.Provider / ModelSwitcher / ThinkingLevelsProvider / TokenCounter。
type Provider struct {
	client *genai.Client
	cfg    Config

	mu    sync.RWMutex
	model string
}

// New 创建 Gemini Provider。
func New(ctx context.Context, cfg Config) (*Provider, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	cc := &genai.ClientConfig{
		APIKey:     cfg.APIKey,
		Backend:    cfg.Backend,
		Project:    cfg.Project,
		Location:   cfg.Location,
		HTTPClient: cfg.HTTPClient,
	}
	if cc.Backend == genai.BackendUnspecified && cfg.Project != "" {
		cc.Backend = genai.BackendVertexAI
	}
	if cfg.BaseURL != "" {
		cc.HTTPOptions = genai.HTTPOptions{BaseURL: cfg.BaseURL}
	}
	client, err := genai.NewClient(ctx, cc)
	if err != nil {
		return nil, fmt.Errorf("gemini: 创建客户端失败: %w", err)
	}
	return &Provider{
		client: client,
		cfg:    cfg,
		model:  cfg.Model,
	}, nil
}

// Ensure interface compliance.
var (
	_ provider.Provider               = (*Provider)(nil)
	_ provider.ModelSwitcher          = (*Provider)(nil)
	_ provider.ThinkingLevelsProvider = (*Provider)(nil)
	_ provider.TokenCounter           = (*Provider)(nil)
)

// SetModel 动态切换模型。
func (p *Provider) SetModel(modelID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.model = modelID
}

func (p *Provider) currentModel() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.model
}

// Capabilities 返回当前模型能力描述。
func (p *Provider) Capabilities() provider.Capabilities {
	model := p.currentModel()
	ctxWin := p.cfg.ContextWindow
	if ctxWin <= 0 {
		ctxWin = 1_048_576
	}
	maxOut := p.cfg.MaxOutputTokens
	if maxOut <= 0 {
		maxOut = 65_536
	}
	return provider.Capabilities{
		ContextWindow:    ctxWin,
		MaxOutputTokens:  maxOut,
		SupportsTools:    true,
		SupportsVision:   true,
		SupportsThinking: true,
		SupportsCaching:  true,
		ModelID:          model,
	}
}

// ThinkingLevels 返回 Gemini 模型支持的思考档位。
func (p *Provider) ThinkingLevels(string) []string {
	return []string{"off", "low", "medium", "high"}
}

// Stream 发起流式请求。
func (p *Provider) Stream(ctx context.Context, req *provider.Request) (<-chan provider.StreamEvent, error) {
	model := req.Model
	if model == "" {
		model = p.currentModel()
	}
	contents, cfg := buildRequest(req)

	out := make(chan provider.StreamEvent, 64)
	go func() {
		defer close(out)
		var (
			fullText     strings.Builder
			fullThinking strings.Builder
			blocks       []message.ContentBlock
			lastUsage    *provider.Usage
			stopReason   = provider.StopEndTurn
			callSeq      int
		)

		for resp, err := range p.client.Models.GenerateContentStream(ctx, model, contents, cfg) {
			if err != nil {
				out <- provider.StreamEvent{Type: provider.EventError, Error: classifyError(err)}
				return
			}
			if resp == nil {
				continue
			}
			if resp.UsageMetadata != nil {
				u := toUsage(resp.UsageMetadata)
				lastUsage = provider.MergeUsage(lastUsage, &u)
			}
			if len(resp.Candidates) == 0 || resp.Candidates[0] == nil {
				continue
			}
			cand := resp.Candidates[0]
			if cand.FinishReason != "" {
				stopReason = mapFinishReason(cand.FinishReason)
			}
			if cand.Content == nil {
				continue
			}
			for _, part := range cand.Content.Parts {
				if part == nil {
					continue
				}
				switch {
				case part.Thought && part.Text != "":
					fullThinking.WriteString(part.Text)
					out <- provider.StreamEvent{Type: provider.EventThinkingDelta, Thinking: part.Text}
				case part.Text != "":
					fullText.WriteString(part.Text)
					out <- provider.StreamEvent{Type: provider.EventTextDelta, Text: part.Text}
				case part.FunctionCall != nil:
					callSeq++
					fc := part.FunctionCall
					id := fc.ID
					if id == "" {
						id = fmt.Sprintf("gemini_call_%d", callSeq)
					}
					args, _ := json.Marshal(fc.Args)
					if len(args) == 0 || string(args) == "null" {
						args = json.RawMessage("{}")
					}
					tc := message.ToolCall{ID: id, Name: fc.Name, Input: args}
					blocks = append(blocks, message.ContentBlock{
						Type:      "tool_use",
						ToolUseID: id,
						ToolName:  fc.Name,
						Input:     args,
						Signature: base64.StdEncoding.EncodeToString(part.ThoughtSignature),
					})
					out <- provider.StreamEvent{Type: provider.EventToolUseStart, ToolCall: &tc}
				}
			}
		}

		var assembled []message.ContentBlock
		if fullThinking.Len() > 0 {
			assembled = append(assembled, message.ContentBlock{Type: "thinking", Thinking: fullThinking.String()})
		}
		if fullText.Len() > 0 {
			assembled = append(assembled, message.ContentBlock{Type: "text", Text: fullText.String()})
		}
		assembled = append(assembled, blocks...)
		if len(blocks) > 0 && stopReason == provider.StopEndTurn {
			stopReason = provider.StopToolUse
		}
		if lastUsage != nil {
			out <- provider.StreamEvent{Type: provider.EventUsage, Usage: lastUsage}
		}
		out <- provider.StreamEvent{
			Type:       provider.EventMessageComplete,
			Message:    &message.Message{Role: message.RoleAssistant, Content: assembled},
			StopReason: stopReason,
		}
	}()

	return out, nil
}

// Complete 非流式调用。
func (p *Provider) Complete(ctx context.Context, req *provider.Request) (*provider.Response, error) {
	model := req.Model
	if model == "" {
		model = p.currentModel()
	}
	contents, cfg := buildRequest(req)
	resp, err := p.client.Models.GenerateContent(ctx, model, contents, cfg)
	if err != nil {
		return nil, classifyError(err)
	}
	msg, stopReason := fromResponse(resp)
	var usage provider.Usage
	if resp != nil && resp.UsageMetadata != nil {
		usage = toUsage(resp.UsageMetadata)
	}
	return &provider.Response{
		Message:    msg,
		Usage:      usage,
		StopReason: stopReason,
	}, nil
}

// CountTokens 实现 provider.TokenCounter。
func (p *Provider) CountTokens(ctx context.Context, req *provider.Request) (int, error) {
	model := req.Model
	if model == "" {
		model = p.currentModel()
	}
	contents, cfg := buildRequest(req)
	ctCfg := &genai.CountTokensConfig{
		SystemInstruction: cfg.SystemInstruction,
		Tools:             cfg.Tools,
	}
	res, err := p.client.Models.CountTokens(ctx, model, contents, ctCfg)
	if err != nil {
		return 0, classifyError(err)
	}
	return int(res.TotalTokens), nil
}

func buildRequest(req *provider.Request) ([]*genai.Content, *genai.GenerateContentConfig) {
	cfg := &genai.GenerateContentConfig{}

	sysText := req.SystemPrompt
	if sysText == "" && len(req.SystemBlocks) > 0 {
		var parts []string
		for _, sb := range req.SystemBlocks {
			if sb.Text != "" {
				parts = append(parts, sb.Text)
			}
		}
		sysText = strings.Join(parts, "\n\n")
	}
	if sysText != "" {
		cfg.SystemInstruction = genai.NewContentFromText(sysText, genai.RoleUser)
	}
	if req.MaxTokens > 0 {
		cfg.MaxOutputTokens = int32(req.MaxTokens)
	}

	// Thinking 配置
	if tc := buildThinkingConfig(req); tc != nil {
		cfg.ThinkingConfig = tc
	}

	// Structured Outputs
	if rf := req.ResponseFormat; rf != nil {
		switch rf.Type {
		case "json_object":
			cfg.ResponseMIMEType = "application/json"
		case "json_schema":
			cfg.ResponseMIMEType = "application/json"
			if len(rf.Schema) > 0 {
				cfg.ResponseJsonSchema = rf.Schema
			}
		}
	}

	// Tools
	if len(req.Tools) > 0 {
		decls := make([]*genai.FunctionDeclaration, 0, len(req.Tools))
		for _, t := range req.Tools {
			decls = append(decls, &genai.FunctionDeclaration{
				Name:                 t.Name,
				Description:          t.Description,
				ParametersJsonSchema: t.InputSchema,
			})
		}
		cfg.Tools = []*genai.Tool{{FunctionDeclarations: decls}}
	}

	return toGenAIContents(req.Messages), cfg
}

func buildThinkingConfig(req *provider.Request) *genai.ThinkingConfig {
	if req.Thinking != nil {
		switch req.Thinking.Type {
		case "disabled":
			zero := int32(0)
			return &genai.ThinkingConfig{ThinkingBudget: &zero}
		case "enabled":
			if req.Thinking.BudgetTokens > 0 {
				b := int32(req.Thinking.BudgetTokens)
				return &genai.ThinkingConfig{IncludeThoughts: true, ThinkingBudget: &b}
			}
		case "adaptive":
			return &genai.ThinkingConfig{IncludeThoughts: true}
		}
	}
	switch strings.ToLower(strings.TrimSpace(req.ReasoningEffort)) {
	case "off":
		zero := int32(0)
		return &genai.ThinkingConfig{ThinkingBudget: &zero}
	case "low":
		b := int32(4096)
		return &genai.ThinkingConfig{IncludeThoughts: true, ThinkingBudget: &b}
	case "medium":
		b := int32(12288)
		return &genai.ThinkingConfig{IncludeThoughts: true, ThinkingBudget: &b}
	case "high", "max":
		b := int32(24576)
		return &genai.ThinkingConfig{IncludeThoughts: true, ThinkingBudget: &b}
	}
	return nil
}

func toGenAIContents(msgs []message.Message) []*genai.Content {
	// 记住每个 tool_use ID 对应的函数名，供 FunctionResponse 回填 Name。
	callNames := map[string]string{}
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == "tool_use" && b.ToolUseID != "" {
				callNames[b.ToolUseID] = b.ToolName
			}
		}
	}

	var out []*genai.Content
	for _, m := range msgs {
		role := genai.RoleUser
		if m.Role == message.RoleAssistant {
			role = genai.RoleModel
		}
		var parts []*genai.Part
		for _, b := range m.Content {
			switch b.Type {
			case "text":
				if t := message.StripThinkTags(b.Text); t != "" {
					parts = append(parts, genai.NewPartFromText(t))
				}
			case "image", "document", "audio":
				if b.Data != "" {
					raw, err := base64.StdEncoding.DecodeString(b.Data)
					if err == nil {
						mime := b.MediaType
						if mime == "" {
							switch b.Type {
							case "image":
								mime = "image/png"
							case "document":
								mime = "application/pdf"
							case "audio":
								mime = "audio/wav"
							}
						}
						parts = append(parts, genai.NewPartFromBytes(raw, mime))
					}
				}
			case "tool_use":
				var args map[string]any
				_ = json.Unmarshal(b.Input, &args)
				if args == nil {
					args = map[string]any{}
				}
				part := &genai.Part{
					FunctionCall: &genai.FunctionCall{
						ID:   b.ToolUseID,
						Name: b.ToolName,
						Args: args,
					},
				}
				if b.Signature != "" {
					if sig, err := base64.StdEncoding.DecodeString(b.Signature); err == nil {
						part.ThoughtSignature = sig
					}
				}
				parts = append(parts, part)
			case "tool_result":
				name := callNames[b.ForToolUseID]
				if name == "" {
					name = "tool"
				}
				respPayload := map[string]any{"output": b.Text}
				if b.IsError {
					respPayload["error"] = b.Text
				}
				parts = append(parts, &genai.Part{
					FunctionResponse: &genai.FunctionResponse{
						ID:       b.ForToolUseID,
						Name:     name,
						Response: respPayload,
					},
				})
			}
		}
		if len(parts) > 0 {
			out = append(out, &genai.Content{Role: role, Parts: parts})
		}
	}
	return out
}

func fromResponse(resp *genai.GenerateContentResponse) (message.Message, provider.StopReason) {
	var blocks []message.ContentBlock
	stopReason := provider.StopEndTurn
	if resp == nil || len(resp.Candidates) == 0 || resp.Candidates[0] == nil {
		return message.Message{Role: message.RoleAssistant}, stopReason
	}
	cand := resp.Candidates[0]
	if cand.FinishReason != "" {
		stopReason = mapFinishReason(cand.FinishReason)
	}
	hasCall := false
	if cand.Content != nil {
		callSeq := 0
		for _, part := range cand.Content.Parts {
			if part == nil {
				continue
			}
			switch {
			case part.Thought && part.Text != "":
				blocks = append(blocks, message.ContentBlock{Type: "thinking", Thinking: part.Text})
			case part.Text != "":
				blocks = append(blocks, message.ContentBlock{Type: "text", Text: part.Text})
			case part.FunctionCall != nil:
				hasCall = true
				callSeq++
				fc := part.FunctionCall
				id := fc.ID
				if id == "" {
					id = fmt.Sprintf("gemini_call_%d", callSeq)
				}
				args, _ := json.Marshal(fc.Args)
				if len(args) == 0 || string(args) == "null" {
					args = json.RawMessage("{}")
				}
				blocks = append(blocks, message.ContentBlock{
					Type:      "tool_use",
					ToolUseID: id,
					ToolName:  fc.Name,
					Input:     args,
					Signature: base64.StdEncoding.EncodeToString(part.ThoughtSignature),
				})
			}
		}
	}
	if hasCall && stopReason == provider.StopEndTurn {
		stopReason = provider.StopToolUse
	}
	return message.Message{Role: message.RoleAssistant, Content: blocks}, stopReason
}

func toUsage(u *genai.GenerateContentResponseUsageMetadata) provider.Usage {
	if u == nil {
		return provider.Usage{}
	}
	cached := int(u.CachedContentTokenCount)
	return provider.Usage{
		InputTokens:     max(int(u.PromptTokenCount)-cached, 0),
		OutputTokens:    int(u.CandidatesTokenCount),
		CacheReadTokens: cached,
		ReasoningTokens: int(u.ThoughtsTokenCount),
	}
}

func mapFinishReason(r genai.FinishReason) provider.StopReason {
	switch r {
	case genai.FinishReasonMaxTokens:
		return provider.StopMaxTokens
	case genai.FinishReasonStop:
		return provider.StopEndTurn
	default:
		return provider.StopEndTurn
	}
}

func classifyError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Code == http.StatusTooManyRequests:
			return &provider.RateLimitError{Message: apiErr.Error()}
		case apiErr.Code >= 500:
			return &provider.OverloadError{Message: apiErr.Error()}
		case apiErr.Code == http.StatusBadRequest && strings.Contains(strings.ToLower(apiErr.Message), "token"):
			return &provider.PromptTooLongError{Message: apiErr.Error()}
		}
	}
	return err
}
