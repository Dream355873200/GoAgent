package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/Dream355873200/GoAgent/message"
)

// Manager 是面向开发者的会话管理器。
// 封装 SessionStore，提供创建/恢复/列出/删除会话的高级 API。
//
// 使用方式：
//
//	// 1. 选择存储后端
//	store := session.NewMemoryStore()       // 内存（测试用）
//	store := session.NewFileStore("./data") // 文件系统
//	store := myRedisStore{}                 // 自定义 Redis
//
//	// 2. 创建 Manager
//	mgr := session.NewManager(store)
//
//	// 3. 注册到 App
//	app := goagent.New(goagent.WithSessionManager(mgr))
//
//	// 4. 在 Gin 路由中使用
//	r.POST("/chat", func(c *gin.Context) {
//	    sessionID := c.Query("session_id")
//	    for ev := range app.RunSession(ctx, sessionID, msg) { ... }
//	})
type Manager struct {
	store SessionStore
	mu    sync.RWMutex
	// active 追踪当前正在运行的会话，防止同一会话并发执行。
	active map[string]bool
}

// NewManager 创建会话管理器。
func NewManager(store SessionStore) *Manager {
	return &Manager{
		store:  store,
		active: make(map[string]bool),
	}
}

// Create 创建一个新会话，返回 sessionID。
// metadata 可以传入自定义键值对（可选）。
func (m *Manager) Create(ctx context.Context, metadata map[string]string) (string, error) {
	sess := NewSession()
	if metadata != nil {
		sess.Metadata.Custom = metadata
	}
	if err := m.store.Create(ctx, sess); err != nil {
		return "", fmt.Errorf("创建会话失败: %w", err)
	}
	return sess.ID, nil
}

// Get 获取会话信息（含消息历史）。
// 如果会话不存在返回 nil, nil。
func (m *Manager) Get(ctx context.Context, sessionID string) (*Session, error) {
	return m.store.Get(ctx, sessionID)
}

// List 列出所有会话摘要。
func (m *Manager) List(ctx context.Context) ([]*SessionSummary, error) {
	return m.store.List(ctx)
}

// Delete 删除指定会话。
func (m *Manager) Delete(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	if m.active[sessionID] {
		m.mu.Unlock()
		return fmt.Errorf("会话 %s 正在运行中，无法删除", sessionID)
	}
	m.mu.Unlock()
	return m.store.Delete(ctx, sessionID)
}

// Acquire 标记会话为活跃状态。
// 防止同一会话被并发执行。如果已被占用返回错误。
// 内部使用，由 App.RunSession 调用。
func (m *Manager) Acquire(sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active[sessionID] {
		return &busyError{id: sessionID}
	}
	m.active[sessionID] = true
	return nil
}

// ErrBusy 表示会话正在运行中（Acquire 失败）；用 errors.Is 判断。
var ErrBusy = errors.New("session busy")

type busyError struct{ id string }

func (e *busyError) Error() string        { return fmt.Sprintf("会话 %s 正在运行中", e.id) }
func (e *busyError) Is(target error) bool { return target == ErrBusy }

// Release 释放会话的活跃状态。
// 内部使用，由 App.RunSession 在结束时调用。
func (m *Manager) Release(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.active, sessionID)
}

// IsBusy 查询会话是否正在运行（Acquire/Release 之间的窗口）。
// 供 HTTP 层做 /chat 准入分流：忙 → 插话通道，空闲 → 新 run。
func (m *Manager) IsBusy(sessionID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active[sessionID]
}

// GetOrCreate 获取会话，如果不存在则创建。
// 适用于前端不区分"新建"和"继续"的场景。
func (m *Manager) GetOrCreate(ctx context.Context, sessionID string, metadata map[string]string) (*Session, error) {
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if sess != nil {
		return sess, nil
	}

	// 不存在，创建新会话（使用传入的 ID）。
	sess = NewSessionWithID(sessionID)
	if metadata != nil {
		sess.Metadata.Custom = metadata
	}
	if err := m.store.Create(ctx, sess); err != nil {
		return nil, fmt.Errorf("创建会话失败: %w", err)
	}
	return sess, nil
}

// AppendMessage 向会话追加消息。
// 内部使用，由 agent loop 在每轮结束时调用。
func (m *Manager) AppendMessage(ctx context.Context, sessionID string, msg message.Message) error {
	return m.store.AppendMessage(ctx, sessionID, msg)
}

// UpdateState 更新会话状态。
func (m *Manager) UpdateState(ctx context.Context, sessionID string, state State) error {
	return m.store.UpdateState(ctx, sessionID, state)
}

// WriteCheckpoint 写入挂起点检查记录（执行位置 + 挂起原因）。
// 配合消息历史逐条落盘，构成恢复所需的全部现场——resume 时
// RunWithHistory(历史) + checkpoint 的执行位置继续未完成那步。
// 存储后端未实现 Checkpointer 时返回 ErrCheckpointUnsupported。
func (m *Manager) WriteCheckpoint(ctx context.Context, sessionID string, cp Checkpoint) error {
	c, ok := m.store.(Checkpointer)
	if !ok {
		return ErrCheckpointUnsupported
	}
	return c.WriteCheckpoint(ctx, sessionID, cp)
}

// ReadLastCheckpoint 读取最近一条挂起点检查记录。
// 无 checkpoint（会话从未挂起）返回 nil, nil。
// 存储后端未实现 Checkpointer 时返回 ErrCheckpointUnsupported。
func (m *Manager) ReadLastCheckpoint(ctx context.Context, sessionID string) (*Checkpoint, error) {
	c, ok := m.store.(Checkpointer)
	if !ok {
		return nil, ErrCheckpointUnsupported
	}
	return c.ReadLastCheckpoint(ctx, sessionID)
}

// ClearCheckpoint 清除会话的挂起检查点。
func (m *Manager) ClearCheckpoint(ctx context.Context, sessionID string) error {
	if c, ok := m.store.(CheckpointClearer); ok {
		return c.ClearCheckpoint(ctx, sessionID)
	}
	if c, ok := m.store.(Checkpointer); ok {
		return c.WriteCheckpoint(ctx, sessionID, Checkpoint{Cleared: true})
	}
	return ErrCheckpointUnsupported
}

// Fork 从源会话 srcID 复制（或截断至 atMessageUID）创建一个新分支会话。
func (m *Manager) Fork(ctx context.Context, srcID, atMessageUID, newID string) (string, error) {
	bs, ok := m.store.(BranchStore)
	if !ok {
		return "", ErrBranchUnsupported
	}
	return bs.Fork(ctx, srcID, atMessageUID, newID)
}

// Rewind 将空闲会话回溯到 toMessageUID（含该消息）。会话正在运行时拒绝回溯。
func (m *Manager) Rewind(ctx context.Context, sessionID, toMessageUID string) error {
	m.mu.RLock()
	busy := m.active[sessionID]
	m.mu.RUnlock()
	if busy {
		return fmt.Errorf("会话 %s 正在运行中，无法回溯", sessionID)
	}
	bs, ok := m.store.(BranchStore)
	if !ok {
		return ErrBranchUnsupported
	}
	return bs.Rewind(ctx, sessionID, toMessageUID)
}

// Close 关闭底层存储后端（如 SQLiteStore 实现 io.Closer 时释放文件句柄与 WAL）。
func (m *Manager) Close() error {
	if m == nil || m.store == nil {
		return nil
	}
	if closer, ok := m.store.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// Store 返回底层 SessionStore（供高级用户使用）。
func (m *Manager) Store() SessionStore {
	return m.store
}
