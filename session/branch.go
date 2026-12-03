package session

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/Dream355873200/GoAgent/message"
)

// BranchStore 是会话分支与回溯（Fork / Rewind）的可选扩展接口。
// MemoryStore、FileStore 与 SQLiteStore 均已实现。
type BranchStore interface {
	// Fork 从源会话 srcID 复制历史到新会话 newID（newID 为空时自动生成）。
	// atMessageUID 非空时截断到该 UID（含该消息）；空串表示复制完整历史。
	// 返回新建分支会话的 ID。
	Fork(ctx context.Context, srcID, atMessageUID, newID string) (string, error)

	// Rewind 将会话回溯到 toMessageUID（含该消息，其后的消息被截断移除）。
	// 若 toMessageUID 为空则清空全部消息历史。
	Rewind(ctx context.Context, sessionID, toMessageUID string) error
}

// ErrBranchUnsupported 存储后端不支持 Fork / Rewind。
var ErrBranchUnsupported = fmt.Errorf("session store 不支持分支/回溯")

// sliceMessagesUpTo 截取消息序列至 targetUID（含）；targetUID 为空时返回完整副本。
// 自动做工具配对修复（EnsureToolResultPairing）并清理切点后的越界摘要。
func sliceMessagesUpTo(msgs []message.Message, targetUID string) ([]message.Message, error) {
	if targetUID == "" {
		out := make([]message.Message, len(msgs))
		copy(out, msgs)
		return EnsureToolResultPairing(out), nil
	}
	cut := -1
	for i, m := range msgs {
		if m.UID == targetUID {
			cut = i
			break
		}
	}
	if cut < 0 {
		return nil, fmt.Errorf("session: 未找到消息 UID %q", targetUID)
	}
	out := make([]message.Message, cut+1)
	copy(out, msgs[:cut+1])
	return EnsureToolResultPairing(out), nil
}

// firstMessagePreview 按 UTF-8 rune 边界安全截取首条消息摘要（最多 80 字符）。
func firstMessagePreview(msgs []message.Message) string {
	for _, m := range msgs {
		if m.IsMeta {
			continue
		}
		text := message.ExtractText(m)
		if text == "" {
			continue
		}
		if utf8.RuneCountInString(text) <= 80 {
			return text
		}
		r := []rune(text)
		return string(r[:80]) + "..."
	}
	return ""
}
