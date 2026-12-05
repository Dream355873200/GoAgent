// Package mcp 实现 Model Context Protocol (MCP) 客户端。
//
// 客户端统一由官方 Go SDK（github.com/modelcontextprotocol/go-sdk）承载，
// 入口为 Dial 与 Connect（见 dial.go）：支持 stdio / Streamable HTTP / legacy SSE、
// OAuth 2.1 + PKCE + RFC 9728、Roots、Sampling、Elicitation、Resources、Prompts、
// 调用取消、进度通知、工具列表动态变更与图片结果。
package mcp

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Client 是 MCP 协议客户端（通过 Dial 或 Connect 建立）。
type Client struct {
	mu              sync.RWMutex
	name            string             // 配置名（工具名前缀；空则回落服务端自报名）
	sdkClient       *sdk.Client        // Dial 建立的 SDK 客户端（用于动态管理 Roots）
	session         *sdk.ClientSession // Dial 建立的 SDK 会话
	tools           []ToolInfo
	connected       bool
	serverInfo      *ServerInfo
	protocolVersion string

	// 进度令牌 → 回调；工具列表变更订阅者；子进程 stderr 尾部；进行中调用（elicitation）。
	progressSeq atomic.Int64
	progress    sync.Map
	listenersMu sync.Mutex
	listeners   []func([]ToolInfo)
	stderr      *tailBuffer
	calls       inflight
}

// ServerInfo 包含 MCP 服务器信息。
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Progress 是工具调用期间服务端发来的进度通知（notifications/progress）。
type Progress struct {
	Progress float64
	Total    float64 // 0 表示总量未知
	Message  string
}

// String 返回一行进度描述。
func (p Progress) String() string {
	switch {
	case p.Total > 0 && p.Message != "":
		return fmt.Sprintf("[%g/%g] %s", p.Progress, p.Total, p.Message)
	case p.Total > 0:
		return fmt.Sprintf("进度 %g/%g", p.Progress, p.Total)
	case p.Message != "":
		return p.Message
	default:
		return fmt.Sprintf("进度 %g", p.Progress)
	}
}

// ListTools 获取服务器提供的所有工具列表（自动翻页）。
func (c *Client) ListTools(ctx context.Context) ([]ToolInfo, error) {
	if !c.IsConnected() || c.session == nil {
		return nil, fmt.Errorf("MCP 客户端未连接")
	}
	all, err := c.sdkListTools(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.tools = all
	c.mu.Unlock()
	return all, nil
}

// CallTool 调用指定的 MCP 工具。ctx 取消时调用立即返回并通知服务端取消（notifications/cancelled）。
func (c *Client) CallTool(ctx context.Context, name string, arguments map[string]any) (*ToolCallResult, error) {
	return c.CallToolWithProgress(ctx, name, arguments, nil)
}

// CallToolWithProgress 同 CallTool，onProgress 非空时接收服务端的进度通知。
func (c *Client) CallToolWithProgress(ctx context.Context, name string, arguments map[string]any, onProgress func(Progress)) (*ToolCallResult, error) {
	if !c.IsConnected() || c.session == nil {
		return nil, fmt.Errorf("MCP 客户端未连接")
	}
	if arguments == nil {
		arguments = map[string]any{}
	}
	return c.sdkCallTool(ctx, name, arguments, onProgress)
}

// OnToolsChanged 订阅工具列表变更：服务端发出 notifications/tools/list_changed
// 后客户端重新列出工具，以新列表调用 fn（在后台协程中）。
func (c *Client) OnToolsChanged(fn func(tools []ToolInfo)) {
	c.listenersMu.Lock()
	defer c.listenersMu.Unlock()
	c.listeners = append(c.listeners, fn)
}

// Disconnect 断开与 MCP 服务器的连接（关闭会话；stdio 服务器进程随之终止）。
func (c *Client) Disconnect() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.connected = false
	if c.session != nil {
		return c.session.Close()
	}
	return nil
}

// IsConnected 返回客户端是否已连接。
func (c *Client) IsConnected() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected
}

// ServerName 返回服务器名称：配置名优先，未配置时取服务端自报名。
func (c *Client) ServerName() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.name != "" {
		return c.name
	}
	if c.serverInfo != nil {
		return c.serverInfo.Name
	}
	return ""
}

// ServerInfo 返回服务端握手时自报的信息（未连接返回 nil）。
func (c *Client) ServerInfo() *ServerInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.serverInfo
}

// NegotiatedVersion 返回握手协商出的协议版本（未连接时为空）。
func (c *Client) NegotiatedVersion() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.protocolVersion
}
