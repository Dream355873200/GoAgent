package mcp

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// ResourceInfo 描述 MCP 服务器暴露的一项资源。
type ResourceInfo struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// PromptInfo 描述 MCP 服务器暴露的一项提示词模板。
type PromptInfo struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
}

// PromptArgument 描述 MCP 提示词模板的一个参数。
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// PromptMessage 是 prompts/get 返回的一条消息。
type PromptMessage struct {
	Role string `json:"role"`
	Text string `json:"text"`
}

func buildMCPHTTPClient(cfg ServerConfig) *http.Client {
	var rt http.RoundTripper = http.DefaultTransport
	if cfg.OAuth != nil && cfg.OAuth.HTTPClient != nil && cfg.OAuth.HTTPClient.Transport != nil {
		rt = cfg.OAuth.HTTPClient.Transport
	}
	if cfg.OAuth != nil {
		rt = newOAuthTransport(cfg.URL, cfg.OAuth, rt)
	}
	if len(cfg.Headers) > 0 {
		rt = headerTransport{headers: cfg.Headers, base: rt}
	}
	return &http.Client{Transport: rt}
}

func handleSampling(ctx context.Context, handler SamplingHandler, req *sdk.CreateMessageRequest) (*sdk.CreateMessageResult, error) {
	if req == nil || req.Params == nil {
		return nil, fmt.Errorf("mcp: sampling 请求缺少参数")
	}
	sr := SamplingRequest{
		SystemPrompt: req.Params.SystemPrompt,
		MaxTokens:    int(req.Params.MaxTokens),
	}
	for _, m := range req.Params.Messages {
		if m == nil {
			continue
		}
		text := ""
		if tc, ok := m.Content.(*sdk.TextContent); ok && tc != nil {
			text = tc.Text
		}
		sr.Messages = append(sr.Messages, SamplingMessage{Role: string(m.Role), Text: text})
	}
	res, err := handler(ctx, sr)
	if err != nil {
		return nil, err
	}
	return &sdk.CreateMessageResult{
		Role:       sdk.Role("assistant"),
		Model:      res.Model,
		StopReason: res.StopReason,
		Content:    &sdk.TextContent{Text: res.Text},
	}, nil
}

// AddRoots 动态向已连接的 MCP 客户端追加根目录并通知服务端。
func (c *Client) AddRoots(roots ...Root) {
	if c.sdkClient == nil || len(roots) == 0 {
		return
	}
	sr := make([]*sdk.Root, 0, len(roots))
	for _, r := range roots {
		sr = append(sr, &sdk.Root{URI: r.URI, Name: r.Name})
	}
	c.sdkClient.AddRoots(sr...)
}

// RemoveRoots 动态移除指定 URI 的根目录并通知服务端。
func (c *Client) RemoveRoots(uris ...string) {
	if c.sdkClient == nil || len(uris) == 0 {
		return
	}
	c.sdkClient.RemoveRoots(uris...)
}

// ListResources 分页列出 MCP 服务器提供的全部资源（resources/list）。
func (c *Client) ListResources(ctx context.Context) ([]ResourceInfo, error) {
	if c.session == nil {
		return nil, fmt.Errorf("mcp: ListResources 需要通过 Dial/Connect 建立的连接")
	}
	var all []ResourceInfo
	cursor := ""
	for {
		res, err := c.session.ListResources(ctx, &sdk.ListResourcesParams{Cursor: cursor})
		if err != nil {
			return nil, fmt.Errorf("mcp: 列出资源失败: %w", err)
		}
		for _, r := range res.Resources {
			if r == nil {
				continue
			}
			all = append(all, ResourceInfo{
				URI:         r.URI,
				Name:        r.Name,
				Description: r.Description,
				MimeType:    r.MIMEType,
			})
		}
		if res.NextCursor == "" || res.NextCursor == cursor {
			return all, nil
		}
		cursor = res.NextCursor
	}
}

// ReadResource 读取指定 URI 的资源内容（resources/read）。
func (c *Client) ReadResource(ctx context.Context, uri string) ([]ResourceContent, error) {
	if c.session == nil {
		return nil, fmt.Errorf("mcp: ReadResource 需要通过 Dial/Connect 建立的连接")
	}
	res, err := c.session.ReadResource(ctx, &sdk.ReadResourceParams{URI: uri})
	if err != nil {
		return nil, fmt.Errorf("mcp: 读取资源 %q 失败: %w", uri, err)
	}
	out := make([]ResourceContent, 0, len(res.Contents))
	for _, item := range res.Contents {
		if item == nil {
			continue
		}
		rc := ResourceContent{
			URI:      item.URI,
			MimeType: item.MIMEType,
			Text:     item.Text,
		}
		if len(item.Blob) > 0 {
			rc.Blob = base64.StdEncoding.EncodeToString(item.Blob)
		}
		out = append(out, rc)
	}
	return out, nil
}

// ListPrompts 分页列出 MCP 服务器提供的全部提示词模板（prompts/list）。
func (c *Client) ListPrompts(ctx context.Context) ([]PromptInfo, error) {
	if c.session == nil {
		return nil, fmt.Errorf("mcp: ListPrompts 需要通过 Dial/Connect 建立的连接")
	}
	var all []PromptInfo
	cursor := ""
	for {
		res, err := c.session.ListPrompts(ctx, &sdk.ListPromptsParams{Cursor: cursor})
		if err != nil {
			return nil, fmt.Errorf("mcp: 列出提示词失败: %w", err)
		}
		for _, p := range res.Prompts {
			if p == nil {
				continue
			}
			info := PromptInfo{
				Name:        p.Name,
				Description: p.Description,
			}
			for _, arg := range p.Arguments {
				if arg == nil {
					continue
				}
				info.Arguments = append(info.Arguments, PromptArgument{
					Name:        arg.Name,
					Description: arg.Description,
					Required:    arg.Required,
				})
			}
			all = append(all, info)
		}
		if res.NextCursor == "" || res.NextCursor == cursor {
			return all, nil
		}
		cursor = res.NextCursor
	}
}

// GetPrompt 获取并渲染指定的 MCP 提示词模板（prompts/get）。
func (c *Client) GetPrompt(ctx context.Context, name string, args map[string]string) ([]PromptMessage, error) {
	if c.session == nil {
		return nil, fmt.Errorf("mcp: GetPrompt 需要通过 Dial/Connect 建立的连接")
	}
	res, err := c.session.GetPrompt(ctx, &sdk.GetPromptParams{Name: name, Arguments: args})
	if err != nil {
		return nil, fmt.Errorf("mcp: 获取提示词 %q 失败: %w", name, err)
	}
	out := make([]PromptMessage, 0, len(res.Messages))
	for _, m := range res.Messages {
		if m == nil {
			continue
		}
		text := ""
		if tc, ok := m.Content.(*sdk.TextContent); ok && tc != nil {
			text = tc.Text
		}
		out = append(out, PromptMessage{Role: string(m.Role), Text: text})
	}
	return out, nil
}
