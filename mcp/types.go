// Package mcp — MCP 协议数据类型定义。
package mcp

import (
	"fmt"
	"strings"
)

// ToolInfo 描述 MCP 服务器提供的一个工具。
type ToolInfo struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	InputSchema map[string]any `json:"inputSchema,omitempty"`
}

// ToolCallResult 是 MCP 工具调用的结果。
type ToolCallResult struct {
	Content []ContentItem `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

// ContentItem 是 MCP 工具结果中的内容项。
type ContentItem struct {
	Type     string           `json:"type"` // "text", "image", "audio", "resource", "resource_link"
	Text     string           `json:"text,omitempty"`
	MimeType string           `json:"mimeType,omitempty"`
	Data     string           `json:"data,omitempty"`
	URI      string           `json:"uri,omitempty"`
	Resource *ResourceContent `json:"resource,omitempty"`
}

// ResourceContent 内嵌资源（type=resource）。
type ResourceContent struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// ExtractText 把工具结果转为文本：文本项原样拼接，内嵌文本资源展开，
// 二进制内容（图片/音频/二进制资源）以占位说明代替（模型至少知道产出了什么）。
func (r *ToolCallResult) ExtractText() string {
	var parts []string
	for _, item := range r.Content {
		switch item.Type {
		case "text":
			parts = append(parts, item.Text)
		case "image", "audio":
			parts = append(parts, fmt.Sprintf("[%s %s，%d 字节 base64]", item.Type, item.MimeType, len(item.Data)))
		case "resource":
			if res := item.Resource; res != nil {
				if res.Text != "" {
					parts = append(parts, res.Text)
				} else {
					parts = append(parts, fmt.Sprintf("[resource %s %s]", res.URI, res.MimeType))
				}
			}
		case "resource_link":
			parts = append(parts, fmt.Sprintf("[resource_link %s]", item.URI))
		}
	}
	return strings.Join(parts, "\n")
}
