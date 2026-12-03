package compaction

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// spillPreviewBytes 是大工具结果落盘后在消息视图中保留的头/尾预览字节数上限。
const spillPreviewBytes = 1500

// spillToArtifact 将超大工具结果落盘为独立文件，返回结构化引用文本（含文件路径、总大小与头尾预览）。
// 使用内容哈希命名（去重幂等）：多轮重复扫到同一条结果不会重复写盘，且前缀字节稳定不破坏 KV Cache。
func spillToArtifact(artifactDir, toolUseID, content string) (string, error) {
	if artifactDir == "" {
		return "", fmt.Errorf("artifactDir 为空")
	}
	if err := os.MkdirAll(artifactDir, 0o755); err != nil {
		return "", fmt.Errorf("创建 artifact 目录失败: %w", err)
	}
	sum := sha256.Sum256([]byte(content))
	hashHex := hex.EncodeToString(sum[:8])
	name := "result_" + hashHex + ".txt"
	if toolUseID != "" {
		safeID := sanitizeArtifactID(toolUseID)
		if safeID != "" {
			name = safeID + "_" + hashHex + ".txt"
		}
	}
	fullPath := filepath.Join(artifactDir, name)
	if _, err := os.Stat(fullPath); os.IsNotExist(err) {
		if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
			return "", fmt.Errorf("写入 artifact 失败: %w", err)
		}
	}
	preview := headTail(content, spillPreviewBytes, spillPreviewBytes,
		fmt.Sprintf("\n\n[... 中间内容已省略，完整输出共 %d 字节，已落盘至 %s，可按需使用 Read 工具分段查看 ...]\n\n", len(content), fullPath))
	return fmt.Sprintf("[超大工具结果已落盘 | path=%s | bytes=%d]\n%s", fullPath, len(content), preview), nil
}

func sanitizeArtifactID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 32 {
			break
		}
	}
	return b.String()
}
