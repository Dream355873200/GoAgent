package gemini

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Dream355873200/GoAgent/message"
	"github.com/Dream355873200/GoAgent/provider"
)

func TestBuildRequestStructuredToolsAndMultimodal(t *testing.T) {
	req := &provider.Request{
		SystemPrompt:    "be concise",
		MaxTokens:       1024,
		ReasoningEffort: "high",
		ResponseFormat: &provider.ResponseFormat{
			Type:   "json_schema",
			Schema: map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}},
		},
		Tools: []provider.ToolDefinition{{
			Name:        "search",
			Description: "search docs",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}},
		}},
		Messages: []message.Message{{
			Role: message.RoleUser,
			Content: []message.ContentBlock{
				{Type: "text", Text: "analyze"},
				{Type: "document", MediaType: "application/pdf", Data: base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))},
			},
		}},
	}
	contents, cfg := buildRequest(req)
	if cfg.SystemInstruction == nil || cfg.MaxOutputTokens != 1024 {
		t.Fatalf("system/maxTokens 未正确组装: %+v", cfg)
	}
	if cfg.ThinkingConfig == nil || !cfg.ThinkingConfig.IncludeThoughts || *cfg.ThinkingConfig.ThinkingBudget != 24576 {
		t.Fatalf("thinking 配置不符: %+v", cfg.ThinkingConfig)
	}
	if cfg.ResponseMIMEType != "application/json" || cfg.ResponseJsonSchema == nil {
		t.Fatalf("Structured Outputs 未设置: mime=%q schema=%v", cfg.ResponseMIMEType, cfg.ResponseJsonSchema)
	}
	if len(cfg.Tools) != 1 || len(cfg.Tools[0].FunctionDeclarations) != 1 || cfg.Tools[0].FunctionDeclarations[0].Name != "search" {
		t.Fatalf("工具声明不符: %+v", cfg.Tools)
	}
	if len(contents) != 1 || len(contents[0].Parts) != 2 || contents[0].Parts[1].InlineData == nil || contents[0].Parts[1].InlineData.MIMEType != "application/pdf" {
		t.Fatalf("PDF 多模态块未转换: %+v", contents)
	}
}

func TestCompleteAndCountTokensMockHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "countTokens") {
			_ = json.NewEncoder(w).Encode(map[string]any{"totalTokens": 42})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []any{map[string]any{
				"finishReason": "STOP",
				"content": map[string]any{
					"role": "model",
					"parts": []any{
						map[string]any{"thought": true, "text": "thinking..."},
						map[string]any{"text": "hello gemini"},
						map[string]any{"functionCall": map[string]any{"id": "fc1", "name": "ping", "args": map[string]any{"x": 1}}},
					},
				},
			}},
			"usageMetadata": map[string]any{
				"promptTokenCount":        100,
				"cachedContentTokenCount": 30,
				"candidatesTokenCount":    20,
				"thoughtsTokenCount":      12,
			},
		})
	}))
	defer srv.Close()

	p, err := New(context.Background(), Config{
		APIKey:     "test-key",
		BaseURL:    srv.URL,
		Model:      "gemini-2.5-pro",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	n, err := p.CountTokens(context.Background(), &provider.Request{Messages: []message.Message{message.NewUserMessage("hi")}})
	if err != nil || n != 42 {
		t.Fatalf("CountTokens = (%d, %v), want (42, nil)", n, err)
	}
	resp, err := p.Complete(context.Background(), &provider.Request{Messages: []message.Message{message.NewUserMessage("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StopReason != provider.StopToolUse || resp.Usage.InputTokens != 70 || resp.Usage.CacheReadTokens != 30 || resp.Usage.ReasoningTokens != 12 {
		t.Fatalf("响应解析不符: stop=%s usage=%+v", resp.StopReason, resp.Usage)
	}
	if message.ExtractText(resp.Message) != "hello gemini" || message.ExtractThinking(resp.Message) != "thinking..." {
		t.Fatalf("消息内容不符: %+v", resp.Message)
	}
}
