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
