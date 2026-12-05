package goagent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Dream355873200/GoAgent/protocol/a2a"
)

// A2AConfig 配置 GoAgent 的 A2A（Agent-to-Agent）服务端协议面。
type A2AConfig struct {
	// Name / Description / Version / URL 用于生成 AgentCard。
	Name        string
	Description string
	Version     string
	URL         string
	// Skills 可选显式技能清单；为空时自动从 App 已注册工具推导。
	Skills []a2a.AgentSkill
}

const a2aMaxRetainedTasks = 500

type a2aTaskRecord struct {
	task      a2a.Task
	cancel    context.CancelFunc
	updatedAt time.Time
	terminal  bool
}

type a2aServer struct {
	app *App
	cfg A2AConfig

	mu    sync.Mutex
	tasks map[string]*a2aTaskRecord
}

// A2AHandler 返回独立的 A2A HTTP 处理器，暴露：
//   - GET  /.well-known/agent-card.json（及兼容路径 /.well-known/agent.json）
//   - POST /a2a（JSON-RPC 2.0：message/send、message/stream、tasks/get、tasks/cancel）
func (a *App) A2AHandler(cfg A2AConfig) http.Handler {
	if cfg.Name == "" {
		cfg.Name = "goagent"
	}
	if cfg.Version == "" {
		cfg.Version = clientVersionString
	}
	s := &a2aServer{
		app:   a,
		cfg:   cfg,
		tasks: make(map[string]*a2aTaskRecord),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/agent-card.json", s.handleCard)
	mux.HandleFunc("GET /.well-known/agent.json", s.handleCard)
	mux.HandleFunc("POST /a2a", s.handleRPC)
	return mux
}

func (s *a2aServer) cardFor(r *http.Request) a2a.AgentCard {
	url := s.cfg.URL
	if url == "" && r != nil && r.Host != "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		url = scheme + "://" + r.Host + "/a2a"
	}
	skills := s.cfg.Skills
	if len(skills) == 0 {
		s.app.mu.RLock()
		for _, name := range s.app.toolOrder {
			if rt := s.app.tools[name]; rt != nil {
				skills = append(skills, a2a.AgentSkill{
					ID:          name,
					Name:        name,
					Description: rt.def.Description,
				})
			}
		}
		s.app.mu.RUnlock()
	}
	return a2a.AgentCard{
		ProtocolVersion: a2a.ProtocolVersion,
		Name:            s.cfg.Name,
		Description:     s.cfg.Description,
		URL:             url,
		Version:         s.cfg.Version,
		Capabilities: a2a.AgentCapabilities{
			Streaming:              true,
			StateTransitionHistory: true,
		},
		DefaultInputModes:  []string{"text"},
		DefaultOutputModes: []string{"text"},
		Skills:             skills,
	}
}

func (s *a2aServer) handleCard(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.cardFor(r))
}

func (s *a2aServer) handleRPC(w http.ResponseWriter, r *http.Request) {
	var req a2a.RPCRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeA2AJSON(w, a2a.RPCResponse{
			JSONRPC: "2.0",
			Error:   &a2a.RPCError{Code: -32700, Message: "无效的 JSON-RPC 请求体"},
		})
		return
	}
	switch req.Method {
	case "message/send", "tasks/send":
		s.handleSend(w, r, req)
	case "message/stream", "tasks/sendSubscribe":
		s.handleStream(w, r, req)
	case "tasks/get":
		s.handleGet(w, req)
	case "tasks/cancel":
		s.handleCancel(w, req)
	default:
		writeA2AJSON(w, a2a.RPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &a2a.RPCError{Code: -32601, Message: "不支持的 A2A 方法: " + req.Method},
		})
	}
}

func (s *a2aServer) startTask(ctx context.Context, params a2a.MessageSendParams) (taskID, contextID, input string, runCtx context.Context, cancel context.CancelFunc, err error) {
	var parts []string
	for _, p := range params.Message.Parts {
		if p.Text != "" {
			parts = append(parts, p.Text)
		}
	}
	input = strings.TrimSpace(strings.Join(parts, "\n"))
	if input == "" {
		return "", "", "", nil, nil, fmt.Errorf("message.parts 中缺少文本输入")
	}
	taskID = params.ID
	if taskID == "" {
		taskID = params.Message.TaskID
	}
	if taskID == "" {
		taskID = newRequestID("a2a")
	}
	contextID = params.ContextID
	if contextID == "" {
		contextID = params.Message.ContextID
	}
	if contextID == "" {
		contextID = newRequestID("ctx")
	}
	runCtx, cancel = context.WithCancel(ctx)
	nowTime := time.Now().UTC()
	now := nowTime.Format(time.RFC3339)
	rec := &a2aTaskRecord{
		task: a2a.Task{
			Kind:      "task",
			ID:        taskID,
			ContextID: contextID,
			Status:    a2a.TaskStatus{State: a2a.TaskStateWorking, Timestamp: now},
			History:   []a2a.Message{params.Message},
		},
		cancel:    cancel,
		updatedAt: nowTime,
	}
	s.mu.Lock()
	s.tasks[taskID] = rec
	s.pruneTasksLocked()
	s.mu.Unlock()
	return taskID, contextID, input, runCtx, cancel, nil
}

// pruneTasksLocked 限制内存中保留的已完结 A2A 任务数，防止长跑 HTTP 服务内存持续增长。
func (s *a2aServer) pruneTasksLocked() {
	if len(s.tasks) <= a2aMaxRetainedTasks {
		return
	}
	for len(s.tasks) > a2aMaxRetainedTasks {
		var oldestID string
		var oldestTime time.Time
		for id, rec := range s.tasks {
			if rec == nil || !rec.terminal {
				continue
			}
			if oldestID == "" || rec.updatedAt.Before(oldestTime) {
				oldestID = id
				oldestTime = rec.updatedAt
			}
		}
		if oldestID == "" {
			return // 全部都在运行中，不淘汰活跃任务
		}
		delete(s.tasks, oldestID)
	}
}

func (s *a2aServer) runEvents(ctx context.Context, contextID, input string) <-chan Event {
	if s.app.Sessions() != nil {
		return s.app.RunSession(ctx, contextID, input)
	}
	return s.app.RunWithSessionHistory(ctx, contextID, nil, input)
}

func (s *a2aServer) finishTask(taskID string, state a2a.TaskState, finalText, errMsg string) a2a.Task {
	nowTime := time.Now().UTC()
	now := nowTime.Format(time.RFC3339)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.tasks[taskID]
	if rec == nil {
		return a2a.Task{Kind: "task", ID: taskID, Status: a2a.TaskStatus{State: state, Timestamp: now}}
	}
	// 已经进入终态（例如 tasks/cancel 已将任务标为 canceled）时保留原终态，避免并发竞态覆盖。
	if rec.terminal {
		return rec.task
	}
	rec.terminal = true
	rec.updatedAt = nowTime
	rec.cancel = nil
	rec.task.Status = a2a.TaskStatus{State: state, Timestamp: now}
	if errMsg != "" {
		rec.task.Status.Message = &a2a.Message{
			Role:  "agent",
			Parts: []a2a.Part{{Kind: "text", Text: errMsg}},
		}
	} else if finalText != "" {
		msg := a2a.Message{
			Role:  "agent",
			Parts: []a2a.Part{{Kind: "text", Text: finalText}},
		}
		rec.task.Status.Message = &msg
		rec.task.History = append(rec.task.History, msg)
		rec.task.Artifacts = []a2a.Artifact{{
			ArtifactID: taskID + "-result",
			Name:       "response",
			Parts:      []a2a.Part{{Kind: "text", Text: finalText}},
		}}
	}
	s.pruneTasksLocked()
	return rec.task
}

func (s *a2aServer) handleSend(w http.ResponseWriter, r *http.Request, req a2a.RPCRequest) {
	var params a2a.MessageSendParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &a2a.RPCError{Code: -32602, Message: "参数解析失败"}})
		return
	}
	taskID, contextID, input, runCtx, cancel, err := s.startTask(r.Context(), params)
	if err != nil {
		writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &a2a.RPCError{Code: -32602, Message: err.Error()}})
		return
	}
	defer cancel()

	var text strings.Builder
	state := a2a.TaskStateCompleted
	errMsg := ""
	for ev := range s.runEvents(runCtx, contextID, input) {
		switch ev.Type {
		case EventTextDelta:
			text.WriteString(ev.Text)
		case EventError:
			state = a2a.TaskStateFailed
			errMsg = errString(ev.Error)
		case EventInterrupted:
			state = a2a.TaskStateCanceled
			errMsg = ev.InterruptReason
		}
	}
	task := s.finishTask(taskID, state, text.String(), errMsg)
	writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: task})
}

func (s *a2aServer) handleStream(w http.ResponseWriter, r *http.Request, req a2a.RPCRequest) {
	var params a2a.MessageSendParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &a2a.RPCError{Code: -32602, Message: "参数解析失败"}})
		return
	}
	taskID, contextID, input, runCtx, cancel, err := s.startTask(r.Context(), params)
	if err != nil {
		writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &a2a.RPCError{Code: -32602, Message: err.Error()}})
		return
	}
	defer cancel()

	sw, stop, ok := openSSE(w)
	if !ok {
		return
	}
	defer stop()

	emitSSE := func(result any) {
		data, err := json.Marshal(a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: result})
		if err != nil {
			return
		}
		sw.writeEvent([]byte("data: " + string(data) + "\n\n"))
	}

	emitSSE(a2a.TaskStatusUpdateEvent{
		Kind:      "status-update",
		TaskID:    taskID,
		ContextID: contextID,
		Status:    a2a.TaskStatus{State: a2a.TaskStateWorking, Timestamp: time.Now().UTC().Format(time.RFC3339)},
	})

	var text strings.Builder
	state := a2a.TaskStateCompleted
	errMsg := ""
	artifactID := taskID + "-result"
	chunkIdx := 0
	for ev := range s.runEvents(runCtx, contextID, input) {
		switch ev.Type {
		case EventTextDelta:
			text.WriteString(ev.Text)
			emitSSE(a2a.TaskArtifactUpdateEvent{
				Kind:      "artifact-update",
				TaskID:    taskID,
				ContextID: contextID,
				Artifact: a2a.Artifact{
					ArtifactID: artifactID,
					Name:       "response",
					Parts:      []a2a.Part{{Kind: "text", Text: ev.Text}},
				},
				Append: chunkIdx > 0,
			})
			chunkIdx++
		case EventNeedApproval, EventAskUser:
			emitSSE(a2a.TaskStatusUpdateEvent{
				Kind:      "status-update",
				TaskID:    taskID,
				ContextID: contextID,
				Status:    a2a.TaskStatus{State: a2a.TaskStateInputRequired, Timestamp: time.Now().UTC().Format(time.RFC3339)},
			})
		case EventError:
			state = a2a.TaskStateFailed
			errMsg = errString(ev.Error)
		case EventInterrupted:
			state = a2a.TaskStateCanceled
			errMsg = ev.InterruptReason
		}
	}
	task := s.finishTask(taskID, state, text.String(), errMsg)
	emitSSE(a2a.TaskStatusUpdateEvent{
		Kind:      "status-update",
		TaskID:    taskID,
		ContextID: contextID,
		Status:    task.Status,
		Final:     true,
	})
}

func (s *a2aServer) handleGet(w http.ResponseWriter, req a2a.RPCRequest) {
	var params a2a.TaskIDParams
	if err := json.Unmarshal(req.Params, &params); err != nil || params.ID == "" {
		writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &a2a.RPCError{Code: -32602, Message: "id 参数必填"}})
		return
	}
	s.mu.Lock()
	rec := s.tasks[params.ID]
	var out a2a.Task
	found := rec != nil
	if found {
		out = rec.task
	}
	s.mu.Unlock()
	if !found {
		writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &a2a.RPCError{Code: -32001, Message: "任务不存在"}})
		return
	}
	writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: out})
}

func (s *a2aServer) handleCancel(w http.ResponseWriter, req a2a.RPCRequest) {
	var params a2a.TaskIDParams
	if err := json.Unmarshal(req.Params, &params); err != nil || params.ID == "" {
		writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &a2a.RPCError{Code: -32602, Message: "id 参数必填"}})
		return
	}
	s.mu.Lock()
	rec := s.tasks[params.ID]
	var cancelFn context.CancelFunc
	if rec != nil {
		cancelFn = rec.cancel
	}
	s.mu.Unlock()
	if rec == nil {
		writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Error: &a2a.RPCError{Code: -32001, Message: "任务不存在"}})
		return
	}
	if cancelFn != nil {
		cancelFn()
	}
	task := s.finishTask(params.ID, a2a.TaskStateCanceled, "", "任务已取消")
	writeA2AJSON(w, a2a.RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: task})
}

func writeA2AJSON(w http.ResponseWriter, resp a2a.RPCResponse) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
