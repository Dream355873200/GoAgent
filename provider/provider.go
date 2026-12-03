// Package provider defines the LLM provider interface.
// Framework users can implement this interface to support any model.
// Built-in implementations are provided for Anthropic, OpenAI, etc.
package provider

import (
	"context"
	"time"

	"github.com/Dream355873200/GoAgent/message"
)

// Provider is the interface that all LLM backends must implement.
type Provider interface {
	// Stream sends a request and returns a channel of streaming events.
	// The channel is closed when the response is complete or an error occurs.
	// The caller should cancel the context to abort the stream.
	Stream(ctx context.Context, req *Request) (<-chan StreamEvent, error)

	// Complete is a convenience method for non-streaming use cases
	// (e.g., autocompact summarization). Blocks until response is ready.
	Complete(ctx context.Context, req *Request) (*Response, error)

	// Capabilities returns the model's capability information.
	Capabilities() Capabilities
}

// ResponseFormat 指定结构化输出格式（JSON Object / JSON Schema）。
type ResponseFormat struct {
	// Type 取值 "json_object" 或 "json_schema"。
	Type string `json:"type"`
	// Name 是 JSON Schema 名称（OpenAI json_schema 必填，空时默认 "response"）。
	Name string `json:"name,omitempty"`
	// Description 是格式说明（可选）。
	Description string `json:"description,omitempty"`
	// Schema 是 JSON Schema 对象（map[string]any 或结构体）。
	Schema map[string]any `json:"schema,omitempty"`
	// Strict 为 true 时要求模型严格遵循 schema（OpenAI / Anthropic 支持）。
	Strict bool `json:"strict,omitempty"`
}

// Request 是发送给 LLM 的请求。
type Request struct {
	Messages     []message.Message `json:"messages"`
	SystemPrompt string            `json:"system,omitempty"`
	SystemBlocks []SystemBlock     `json:"system_blocks,omitempty"` // 多段 system prompt（用于 prompt caching）
	Tools        []ToolDefinition  `json:"tools,omitempty"`
	MaxTokens    int               `json:"max_tokens,omitempty"`
	Model        string            `json:"model,omitempty"`
	Thinking     *ThinkingConfig   `json:"thinking,omitempty"` // Extended Thinking 配置（Anthropic 风格）
	// ReasoningEffort 是思考强度档位（OpenAI/Anthropic/Gemini 统一档位）：
	//   "off" = 关闭思考；"low"/"medium"/"high"/"max" = 强度档位；空 = 不干预（跟随默认）。
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// ResponseFormat 约束模型输出结构化 JSON（Structured Outputs）。
	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`
	// PromptCacheKey / PromptCacheRetention 用于 OpenAI 等支持按 key 路由和延长留存（如 "24h"）的缓存。
	PromptCacheKey       string `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention string `json:"prompt_cache_retention,omitempty"`
	// PreviousResponseID 用于 OpenAI Responses API 串联有状态响应（可选）。
	PreviousResponseID string `json:"previous_response_id,omitempty"`
}

// SystemBlock 是 system prompt 的一个段（用于 prompt caching）。
type SystemBlock struct {
	// Text 是段落的文本内容。
	Text string `json:"text"`
	// CacheControl 是此段的缓存控制。nil 表示不缓存。
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// CacheControl 是 prompt caching 的控制参数。
type CacheControl struct {
	// Type 是缓存类型。目前只支持 "ephemeral"。
	Type string `json:"type"`
	// TTL 可选缓存生存时间（Anthropic 支持 "5m" 或 "1h"；空为服务端默认 5m）。
	TTL string `json:"ttl,omitempty"`
}

// ThinkingConfig 是 Extended Thinking 的请求参数。
type ThinkingConfig struct {
	// Type 取值 "enabled" / "adaptive" / "disabled"。
	Type string `json:"type"`
	// BudgetTokens 是 thinking 的 token 预算（Type=="enabled" 时有效）。
	BudgetTokens int `json:"budget_tokens,omitempty"`
	// Interleaved 为 true 时启用工具调用间交错思考（Anthropic interleaved-thinking）。
	Interleaved bool `json:"interleaved,omitempty"`
}

// ToolDefinition 是发送给 LLM 的工具 JSON Schema 描述。
type ToolDefinition struct {
	Name         string        `json:"name"`
	Description  string        `json:"description"`
	InputSchema  any           `json:"input_schema"`
	Strict       bool          `json:"strict,omitempty"`        // 严格入参 Schema 校验（OpenAI/Anthropic）
	DeferLoading bool          `json:"defer_loading,omitempty"` // 延迟加载标记（Anthropic tool search）
	CacheControl *CacheControl `json:"cache_control,omitempty"` // 工具级缓存控制
}

// Response is the complete (non-streaming) response from the LLM.
type Response struct {
	Message    message.Message `json:"message"`
	Usage      Usage           `json:"usage"`
	StopReason StopReason      `json:"stop_reason"`
}

// StreamEvent is a single event in a streaming response.
type StreamEvent struct {
	Type EventType

	// For TextDelta events
	Text string

	// For ThinkingDelta events — 模型的思考过程增量输出
	Thinking string

	// For ToolUseStart events — a new tool call is being emitted
	ToolCall *message.ToolCall

	// For MessageComplete — the full assembled assistant message
	Message *message.Message

	// For Usage updates
	Usage *Usage

	// For Error events
	Error error

	// StopReason, set on MessageComplete
	StopReason StopReason
}

// EventType categorizes streaming events.
type EventType int

const (
	EventTextDelta       EventType = iota // incremental text output
	EventThinkingDelta                    // incremental thinking output
	EventToolUseStart                     // a tool_use block is fully parsed
	EventUsage                            // token usage update
	EventMessageComplete                  // full message assembled, stream done
	EventError                            // an error occurred
)

// StopReason indicates why the model stopped generating.
type StopReason string

const (
	StopEndTurn       StopReason = "end_turn"
	StopToolUse       StopReason = "tool_use"
	StopMaxTokens     StopReason = "max_tokens"
	StopPromptTooLong StopReason = "prompt_too_long"
)

// Usage tracks token consumption for a single request.
//
// 语义约定（所有 Provider 实现必须归一到这一口径）：
//   - InputTokens 不含缓存部分（Anthropic 原生口径）；OpenAI 的 prompt_tokens
//     含缓存命中，实现需减去 cached_tokens 后再填入。
//   - 每条模型响应只上报一次终值（EventUsage 可以多次发送，但后发的值必须
//     是累计终值）；消费方按字段取最大值合并，不做累加。
type Usage struct {
	InputTokens       int `json:"input_tokens"`
	OutputTokens      int `json:"output_tokens"`
	CacheReadTokens   int `json:"cache_read_input_tokens,omitempty"`
	CacheCreateTokens int `json:"cache_creation_input_tokens,omitempty"`
	ReasoningTokens   int `json:"reasoning_tokens,omitempty"`
}

// ContextTokens 返回本次请求占用的上下文大小（含缓存读写部分）。
func (u Usage) ContextTokens() int {
	return u.InputTokens + u.CacheReadTokens + u.CacheCreateTokens
}

// MergeUsage 合并同一条响应的多次用量上报：逐字段取最大值。a 为 nil 时
// 返回 b 的副本。用于兼容先发初值、再发终值的流式实现。
func MergeUsage(a, b *Usage) *Usage {
	if b == nil {
		return a
	}
	if a == nil {
		c := *b
		return &c
	}
	m := *a
	m.InputTokens = max(m.InputTokens, b.InputTokens)
	m.OutputTokens = max(m.OutputTokens, b.OutputTokens)
	m.CacheReadTokens = max(m.CacheReadTokens, b.CacheReadTokens)
	m.CacheCreateTokens = max(m.CacheCreateTokens, b.CacheCreateTokens)
	m.ReasoningTokens = max(m.ReasoningTokens, b.ReasoningTokens)
	return &m
}

// Capabilities describes what the model can do.
type Capabilities struct {
	ContextWindow    int // total context window size in tokens
	MaxOutputTokens  int // maximum output tokens per response
	SupportsTools    bool
	SupportsVision   bool
	SupportsThinking bool
	SupportsCaching  bool
	ModelID          string // e.g. "claude-sonnet-4-6-v1"
}

// ModelSwitcher 是可选接口，Provider 实现后支持运行时切换模型。
type ModelSwitcher interface {
	// SetModel 动态切换当前使用的模型。
	SetModel(modelID string)
}

// ThinkingLevelsProvider 是可选接口，Provider 实现后按指定模型返回支持的思考强度档位列表
// （nil 表示该模型无思考档位旋钮）。HTTP GET /thinking 优先通过该接口查询，不再硬编码绑定单个 Provider。
type ThinkingLevelsProvider interface {
	ThinkingLevels(modelID string) []string
}

// TokenCounter 是可选接口，Provider 实现后提供服务端精确 token 计数（如 Anthropic
// messages.count_tokens、Gemini Models.CountTokens），替代客户端启发式估算。
type TokenCounter interface {
	CountTokens(ctx context.Context, req *Request) (int, error)
}

// PromptTooLongError is returned when the API rejects a request due to context size.
type PromptTooLongError struct {
	Message    string
	TokenCount int
	Limit      int
}

func (e *PromptTooLongError) Error() string {
	return e.Message
}

// MaxOutputTokensError is returned when the response was truncated.
type MaxOutputTokensError struct {
	PartialMessage message.Message
}

func (e *MaxOutputTokensError) Error() string {
	return "response truncated: max output tokens reached"
}

// OverloadError is returned when the model is overloaded (for fallback).
type OverloadError struct {
	Message string
}

func (e *OverloadError) Error() string {
	return e.Message
}

// RateLimitError is returned when the API rejects a request due to rate
// limits (HTTP 429: TPM/RPM quota). Unlike overload, fallback providers
// won't help (same account, same quota) — the caller should wait and
// retry the same provider.
type RateLimitError struct {
	Message string
	// RetryAfter 服务端建议的等待时长（来自 Retry-After 响应头；0 = 未提供）。
	RetryAfter time.Duration
}

func (e *RateLimitError) Error() string {
	return e.Message
}
