package anthropic

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Dream355873200/GoAgent/message"
	"github.com/Dream355873200/GoAgent/provider"
)

func TestToolResultImageBecomesImageBlock(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString([]byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10})
	blk := toolResultBlock(message.ContentBlock{Type: "tool_result", ForToolUseID: "t1", Text: "[IMAGE jpeg " + b64 + "]\n#1 帧 64"})
	data, err := json.Marshal(blk)
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, want := range []string{`"type":"image"`, `"media_type":"image/jpeg"`, `"data":"` + b64 + `"`, `"text":"#1 帧 64"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("缺少 %s：%s", want, s)
		}
	}
	if strings.Contains(s, "[IMAGE") {
		t.Fatalf("标记不应以文本形式发出：%s", s)
	}
}

func TestToolResultBrokenImageDegradesToText(t *testing.T) {
	blk := toolResultBlock(message.ContentBlock{Type: "tool_result", ForToolUseID: "t1", Text: "[IMAGE png not*base64]\n说明"})
	data, _ := json.Marshal(blk)
	if s := string(data); strings.Contains(s, `"type":"image"`) || !strings.Contains(s, "数据无效") {
		t.Fatalf("坏图应降级为文本：%s", s)
	}
}

func TestPlainToolResultUnchanged(t *testing.T) {
	data, _ := json.Marshal(toolResultBlock(message.ContentBlock{Type: "tool_result", ForToolUseID: "t1", Text: "ok"}))
	if !strings.Contains(string(data), `"text":"ok"`) {
		t.Fatalf("普通结果应原样：%s", data)
	}
}

func TestHistoryCacheBreakpointAndTTL(t *testing.T) {
	p := New("test-key", WithModel("claude-sonnet-4-6"))
	req := &provider.Request{
		SystemBlocks: []provider.SystemBlock{{
			Text:         "sys",
			CacheControl: &provider.CacheControl{Type: "ephemeral", TTL: "1h"},
		}},
		Messages: []message.Message{
			message.NewUserMessage("turn 1"),
			message.NewAssistantMessage("reply 1"),
			message.NewUserMessage("turn 2"),
		},
	}
	params, err := p.buildParams(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	if !strings.Contains(s, `"ttl":"1h"`) {
		t.Fatalf("SystemBlock 应透传 1h TTL: %s", s)
	}
	// 自动在最后一条历史消息块上挂 cache_control
	lastMsgRaw, _ := json.Marshal(params.Messages[len(params.Messages)-1])
	if !strings.Contains(string(lastMsgRaw), `"cache_control":{"type":"ephemeral"}`) {
		t.Fatalf("历史消息末尾块应自动挂载 cache_control 断点: %s", string(lastMsgRaw))
	}
}

func TestAdaptiveThinkingStructuredOutputPDFAndToolFlags(t *testing.T) {
	p := New("test-key", WithModel("claude-sonnet-4-6"), WithContext1M())
	if p.Capabilities().ContextWindow != 1_000_000 {
		t.Fatalf("WithContext1M 应上报 1M 窗口, got %d", p.Capabilities().ContextWindow)
	}
	req := &provider.Request{
		Thinking:        &provider.ThinkingConfig{Type: "adaptive", Interleaved: true},
		ReasoningEffort: "max",
		ResponseFormat: &provider.ResponseFormat{
			Type:   "json_schema",
			Schema: map[string]any{"type": "object", "properties": map[string]any{"ok": map[string]any{"type": "boolean"}}},
		},
		Tools: []provider.ToolDefinition{{
			Name:         "search",
			Description:  "search",
			InputSchema:  map[string]any{"type": "object"},
			Strict:       true,
			DeferLoading: true,
		}},
		Messages: []message.Message{{
			Role: message.RoleUser,
			Content: []message.ContentBlock{
				{Type: "document", MediaType: "application/pdf", Title: "spec.pdf", Data: base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))},
			},
		}},
	}
	params, reqOpts, err := p.buildParamsWithOpts(req)
	if err != nil {
		t.Fatal(err)
	}
	if len(reqOpts) == 0 {
		t.Fatal("应附加 anthropic-beta 请求头（context-1m + interleaved-thinking）")
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, want := range []string{`"type":"adaptive"`, `"effort":"max"`, `"type":"json_schema"`, `"strict":true`, `"defer_loading":true`, `"type":"document"`, `"media_type":"application/pdf"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("序列化请求缺少 %s:\n%s", want, s)
		}
	}
}
