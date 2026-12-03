// Package a2a 定义 Agent-to-Agent (A2A) 开放协议的线上类型（AgentCard、JSON-RPC 2.0
// 任务请求/响应、任务状态机与 SSE 流式事件）。
package a2a

import "encoding/json"

// ProtocolVersion 是本包实现的 A2A 协议版本。
const ProtocolVersion = "1.0"

// TaskState 是 A2A 任务生命周期状态。
type TaskState string

const (
	TaskStateSubmitted     TaskState = "submitted"
	TaskStateWorking       TaskState = "working"
	TaskStateInputRequired TaskState = "input-required"
	TaskStateAuthRequired  TaskState = "auth-required"
	TaskStateCompleted     TaskState = "completed"
	TaskStateCanceled      TaskState = "canceled"
	TaskStateFailed        TaskState = "failed"
	TaskStateRejected      TaskState = "rejected"
)

// IsTerminal 报告任务是否已进入终态。
func (s TaskState) IsTerminal() bool {
	return s == TaskStateCompleted || s == TaskStateCanceled || s == TaskStateFailed || s == TaskStateRejected
}

// AgentCard 是 GET /.well-known/agent-card.json（兼容 /.well-known/agent.json）的自描述文档。
type AgentCard struct {
	ProtocolVersion    string            `json:"protocolVersion"`
	Name               string            `json:"name"`
	Description        string            `json:"description,omitempty"`
	URL                string            `json:"url"`
	Version            string            `json:"version,omitempty"`
	Capabilities       AgentCapabilities `json:"capabilities"`
	DefaultInputModes  []string          `json:"defaultInputModes,omitempty"`
	DefaultOutputModes []string          `json:"defaultOutputModes,omitempty"`
	Skills             []AgentSkill      `json:"skills,omitempty"`
}

// AgentCapabilities 描述 A2A 服务端能力。
type AgentCapabilities struct {
	Streaming              bool `json:"streaming"`
	PushNotifications      bool `json:"pushNotifications,omitempty"`
	StateTransitionHistory bool `json:"stateTransitionHistory,omitempty"`
}

// AgentSkill 描述 Agent 暴露的一项技能。
type AgentSkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

// RPCRequest 是 JSON-RPC 2.0 请求。
type RPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// RPCResponse 是 JSON-RPC 2.0 响应。
type RPCResponse struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      any       `json:"id"`
	Result  any       `json:"result,omitempty"`
	Error   *RPCError `json:"error,omitempty"`
}

// RPCError 是 JSON-RPC 2.0 错误对象。
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// Message 是 A2A 消息。
type Message struct {
	MessageID string         `json:"messageId,omitempty"`
	Role      string         `json:"role"` // "user" | "agent"
	Parts     []Part         `json:"parts"`
	ContextID string         `json:"contextId,omitempty"`
	TaskID    string         `json:"taskId,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// Part 是消息或 Artifact 的内容分片（text / data / file）。
type Part struct {
	Kind string `json:"kind"` // "text" | "data" | "file"
	Text string `json:"text,omitempty"`
	Data any    `json:"data,omitempty"`
}

// MessageSendParams 是 message/send 与 message/stream（及兼容 tasks/send）的参数。
type MessageSendParams struct {
	ID        string         `json:"id,omitempty"` // 兼容 0.3 tasks/send
	Message   Message        `json:"message"`
	ContextID string         `json:"contextId,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// TaskIDParams 是 tasks/get 与 tasks/cancel 的参数。
type TaskIDParams struct {
	ID string `json:"id"`
}

// TaskStatus 是任务的当前状态快照。
type TaskStatus struct {
	State     TaskState `json:"state"`
	Message   *Message  `json:"message,omitempty"`
	Timestamp string    `json:"timestamp,omitempty"`
}

// Artifact 是任务产出的结构化/文本交付物。
type Artifact struct {
	ArtifactID string         `json:"artifactId"`
	Name       string         `json:"name,omitempty"`
	Parts      []Part         `json:"parts"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

// Task 是 A2A 任务对象。
type Task struct {
	Kind      string         `json:"kind"` // "task"
	ID        string         `json:"id"`
	ContextID string         `json:"contextId"`
	Status    TaskStatus     `json:"status"`
	Artifacts []Artifact     `json:"artifacts,omitempty"`
	History   []Message      `json:"history,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
}

// TaskStatusUpdateEvent 是流式任务状态更新事件。
type TaskStatusUpdateEvent struct {
	Kind      string     `json:"kind"` // "status-update"
	TaskID    string     `json:"taskId"`
	ContextID string     `json:"contextId"`
	Status    TaskStatus `json:"status"`
	Final     bool       `json:"final"`
}

// TaskArtifactUpdateEvent 是流式产出增量事件。
type TaskArtifactUpdateEvent struct {
	Kind      string   `json:"kind"` // "artifact-update"
	TaskID    string   `json:"taskId"`
	ContextID string   `json:"contextId"`
	Artifact  Artifact `json:"artifact"`
	Append    bool     `json:"append,omitempty"`
	LastChunk bool     `json:"lastChunk,omitempty"`
}
