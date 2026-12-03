package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/Dream355873200/GoAgent/message"
)

// SessionStore 是会话持久化的抽象接口。
// 开发者可实现此接口接入 Redis、MySQL、MongoDB 等存储。
// 框架提供默认的文件系统实现（FileStore）。
//
// 示例（自定义 Redis 实现）：
//
//	type RedisStore struct { client *redis.Client }
//
//	func (s *RedisStore) Create(ctx context.Context, sess *Session) error {
//	    data, _ := json.Marshal(sess)
//	    return s.client.Set(ctx, "session:"+sess.ID, data, 24*time.Hour).Err()
//	}
//	// ... 实现其余方法
type SessionStore interface {
	// Create 创建并持久化一个新会话。
	Create(ctx context.Context, sess *Session) error

	// Get 根据 sessionID 获取会话（含消息历史）。
	// 如果会话不存在，返回 nil, nil。
	Get(ctx context.Context, sessionID string) (*Session, error)

	// List 列出所有会话摘要（不含完整消息历史）。
	List(ctx context.Context) ([]*SessionSummary, error)

	// Delete 删除指定会话。
	Delete(ctx context.Context, sessionID string) error

	// AppendMessage 向会话追加一条消息（增量写入）。
	AppendMessage(ctx context.Context, sessionID string, msg message.Message) error

	// UpdateState 更新会话状态。
	UpdateState(ctx context.Context, sessionID string, state State) error
}

// SessionSummary 是会话的简要信息（用于列表展示）。
type SessionSummary struct {
	ID           string `json:"id"`
	State        string `json:"state"`
	TurnCount    int    `json:"turn_count"`
	CreatedAt    int64  `json:"created_at"`              // Unix 毫秒
	UpdatedAt    int64  `json:"updated_at"`              // Unix 毫秒
	FirstMessage string `json:"first_message,omitempty"` // 第一条消息摘要
}

type cachedSummary struct {
	modTime time.Time
	size    int64
	summary *SessionSummary
}

// FileStore 是基于文件系统的 SessionStore 实现。
// 使用 JSONL 格式存储，内置按文件 mtime+size 校验的摘要缓存，避免 List() 每次全量反序列化全部会话。
type FileStore struct {
	storage *Storage
	idxMu   sync.RWMutex
	index   map[string]cachedSummary
}

// NewFileStore 创建基于文件系统的 SessionStore。
func NewFileStore(dir string) *FileStore {
	return &FileStore{
		storage: NewStorage(dir),
		index:   make(map[string]cachedSummary),
	}
}

func (fs *FileStore) invalidate(sessionID string) {
	fs.idxMu.Lock()
	delete(fs.index, sessionID)
	fs.idxMu.Unlock()
}

func (fs *FileStore) Create(ctx context.Context, sess *Session) error {
	defer fs.invalidate(sess.ID)
	// 写入元数据。
	if err := fs.storage.WriteMetadata(sess.ID, sess.Metadata); err != nil {
		return err
	}
	// 写入初始状态。
	return fs.storage.WriteState(sess.ID, sess.State)
}

func (fs *FileStore) Get(ctx context.Context, sessionID string) (*Session, error) {
	if !fs.storage.Exists(sessionID) {
		return nil, nil
	}
	return Restore(fs.storage, sessionID)
}

func (fs *FileStore) List(ctx context.Context) ([]*SessionSummary, error) {
	ids, err := fs.storage.ListSessions()
	if err != nil {
		return nil, err
	}

	summaries := make([]*SessionSummary, 0, len(ids))
	for _, id := range ids {
		path, err := fs.storage.sessionPath(id)
		if err != nil {
			continue
		}
		fi, err := os.Stat(path)
		if err != nil {
			continue
		}

		fs.idxMu.RLock()
		entry, hit := fs.index[id]
		fs.idxMu.RUnlock()
		if hit && entry.size == fi.Size() && entry.modTime.Equal(fi.ModTime()) && entry.summary != nil {
			cp := *entry.summary
			summaries = append(summaries, &cp)
			continue
		}

		sess, err := Restore(fs.storage, id)
		if err != nil {
			continue // 跳过损坏的会话
		}
		sum := &SessionSummary{
			ID:           sess.ID,
			State:        sess.State.String(),
			TurnCount:    sess.TurnCount,
			CreatedAt:    sess.CreatedAt.UnixMilli(),
			UpdatedAt:    sess.UpdatedAt.UnixMilli(),
			FirstMessage: firstMessagePreview(sess.Messages),
		}
		fs.idxMu.Lock()
		fs.index[id] = cachedSummary{modTime: fi.ModTime(), size: fi.Size(), summary: sum}
		fs.idxMu.Unlock()
		cp := *sum
		summaries = append(summaries, &cp)
	}
	return summaries, nil
}

func (fs *FileStore) Delete(ctx context.Context, sessionID string) error {
	fs.invalidate(sessionID)
	return fs.storage.Delete(sessionID)
}

func (fs *FileStore) AppendMessage(ctx context.Context, sessionID string, msg message.Message) error {
	fs.invalidate(sessionID)
	return fs.storage.WriteMessage(sessionID, msg)
}

func (fs *FileStore) UpdateState(ctx context.Context, sessionID string, state State) error {
	fs.invalidate(sessionID)
	return fs.storage.WriteState(sessionID, state)
}

// WriteCheckpoint 写入挂起点检查记录（Checkpointer 接口）。
func (fs *FileStore) WriteCheckpoint(ctx context.Context, sessionID string, cp Checkpoint) error {
	return fs.storage.WriteCheckpoint(sessionID, cp)
}

// ReadLastCheckpoint 读取最近一条挂起点检查记录（Checkpointer 接口）。
// 无 checkpoint 返回 nil, nil。
func (fs *FileStore) ReadLastCheckpoint(ctx context.Context, sessionID string) (*Checkpoint, error) {
	return fs.storage.ReadLastCheckpoint(sessionID)
}

// ClearCheckpoint 清除会话挂起检查点。
func (fs *FileStore) ClearCheckpoint(ctx context.Context, sessionID string) error {
	return fs.storage.ClearCheckpoint(sessionID)
}

// Fork 实现 BranchStore：从 srcID 复制（或按 atMessageUID 截断）创建新会话分支。
func (fs *FileStore) Fork(ctx context.Context, srcID, atMessageUID, newID string) (string, error) {
	src, err := fs.Get(ctx, srcID)
	if err != nil {
		return "", err
	}
	if src == nil {
		return "", fmt.Errorf("session: 源会话 %q 不存在", srcID)
	}
	msgs, err := sliceMessagesUpTo(src.Messages, atMessageUID)
	if err != nil {
		return "", err
	}
	if newID == "" {
		newID = NewSession().ID
	}
	meta := src.Metadata
	meta.ParentSessionID = srcID
	meta.ForkedAtUID = atMessageUID

	now := time.Now()
	metaData, _ := json.Marshal(meta)
	stateData, _ := json.Marshal(map[string]string{"state": StateIdle.String()})
	records := make([]Record, 0, len(msgs)+2)
	records = append(records,
		Record{Type: RecordMetadata, Timestamp: now, Data: metaData},
		Record{Type: RecordState, Timestamp: now, Data: stateData},
	)
	for _, m := range msgs {
		b, err := json.Marshal(m)
		if err != nil {
			return "", err
		}
		records = append(records, Record{Type: RecordMessage, Timestamp: now, Data: b})
	}
	if err := fs.storage.RewriteRecords(newID, records); err != nil {
		return "", err
	}
	fs.invalidate(newID)
	return newID, nil
}

// Rewind 实现 BranchStore：原子重写会话文件回溯到指定消息 UID（空串清空消息）。
func (fs *FileStore) Rewind(ctx context.Context, sessionID, toMessageUID string) error {
	sess, err := fs.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	if sess == nil {
		return fmt.Errorf("session: 会话 %q 不存在", sessionID)
	}
	var kept []message.Message
	if toMessageUID != "" {
		kept, err = sliceMessagesUpTo(sess.Messages, toMessageUID)
		if err != nil {
			return err
		}
	}
	now := time.Now()
	metaData, _ := json.Marshal(sess.Metadata)
	stateData, _ := json.Marshal(map[string]string{"state": StateIdle.String()})
	records := make([]Record, 0, len(kept)+2)
	records = append(records,
		Record{Type: RecordMetadata, Timestamp: sess.CreatedAt, Data: metaData},
		Record{Type: RecordState, Timestamp: now, Data: stateData},
	)
	for _, m := range kept {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		records = append(records, Record{Type: RecordMessage, Timestamp: now, Data: b})
	}
	if err := fs.storage.RewriteRecords(sessionID, records); err != nil {
		return err
	}
	fs.invalidate(sessionID)
	return nil
}

var (
	_ Checkpointer = (*FileStore)(nil)
	_ BranchStore  = (*FileStore)(nil)
)

// Checkpointer 是可选的挂起点检查能力（SessionStore 的扩展接口）。
// FileStore / MemoryStore / SQLiteStore 均已实现；未实现的 store 上调用
// Manager 的 checkpoint 方法返回 ErrCheckpointUnsupported。
type Checkpointer interface {
	WriteCheckpoint(ctx context.Context, sessionID string, cp Checkpoint) error
	ReadLastCheckpoint(ctx context.Context, sessionID string) (*Checkpoint, error)
}

// CheckpointClearer 是 Checkpointer 的可选扩展：清除已恢复的挂起检查点。
type CheckpointClearer interface {
	ClearCheckpoint(ctx context.Context, sessionID string) error
}

// ErrCheckpointUnsupported 存储后端不支持挂起点检查。
var ErrCheckpointUnsupported = fmt.Errorf("session store 不支持 checkpoint")

// MemoryStore 是基于内存的 SessionStore 实现。
// 不做持久化，进程重启后数据丢失。
// 适用于测试和临时场景。
// 并发安全：HTTP 层多会话并行时会并发读写，全部方法持锁。
type MemoryStore struct {
	mu       sync.Mutex
	sessions map[string]*Session
}

// NewMemoryStore 创建基于内存的 SessionStore。
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{sessions: make(map[string]*Session)}
}

func (ms *MemoryStore) Create(ctx context.Context, sess *Session) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	cp := *sess
	cp.Messages = append([]message.Message(nil), sess.Messages...)
	ms.sessions[sess.ID] = &cp
	return nil
}

func (ms *MemoryStore) Get(ctx context.Context, sessionID string) (*Session, error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	sess, ok := ms.sessions[sessionID]
	if !ok {
		return nil, nil
	}
	// 返回副本：调用方（agent 运行时）会改写返回会话的消息视图，不能
	// 影响存储里的对话记录，也不能与 List 等方法并发读写同一对象。
	cp := *sess
	cp.Messages = append([]message.Message(nil), sess.Messages...)
	return &cp, nil
}

func (ms *MemoryStore) List(ctx context.Context) ([]*SessionSummary, error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	summaries := make([]*SessionSummary, 0, len(ms.sessions))
	for _, sess := range ms.sessions {
		summaries = append(summaries, &SessionSummary{
			ID:           sess.ID,
			State:        sess.State.String(),
			TurnCount:    sess.TurnCount,
			CreatedAt:    sess.CreatedAt.UnixMilli(),
			UpdatedAt:    sess.UpdatedAt.UnixMilli(),
			FirstMessage: firstMessagePreview(sess.Messages),
		})
	}
	return summaries, nil
}

func (ms *MemoryStore) Delete(ctx context.Context, sessionID string) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	delete(ms.sessions, sessionID)
	return nil
}

func (ms *MemoryStore) AppendMessage(ctx context.Context, sessionID string, msg message.Message) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	sess, ok := ms.sessions[sessionID]
	if !ok {
		return nil
	}
	sess.AddMessage(msg)
	return nil
}

func (ms *MemoryStore) UpdateState(ctx context.Context, sessionID string, state State) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	sess, ok := ms.sessions[sessionID]
	if !ok {
		return nil
	}
	sess.SetState(state)
	return nil
}

func (ms *MemoryStore) WriteCheckpoint(ctx context.Context, sessionID string, cp Checkpoint) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	sess, ok := ms.sessions[sessionID]
	if !ok {
		return fmt.Errorf("session: 会话 %q 不存在", sessionID)
	}
	cp.CreatedAt = time.Now().UnixMilli()
	if cp.Cleared {
		sess.LastCheckpoint = nil
	} else {
		c := cp
		sess.LastCheckpoint = &c
	}
	return nil
}

func (ms *MemoryStore) ReadLastCheckpoint(ctx context.Context, sessionID string) (*Checkpoint, error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	sess, ok := ms.sessions[sessionID]
	if !ok || sess.LastCheckpoint == nil {
		return nil, nil
	}
	c := *sess.LastCheckpoint
	return &c, nil
}

func (ms *MemoryStore) ClearCheckpoint(ctx context.Context, sessionID string) error {
	return ms.WriteCheckpoint(ctx, sessionID, Checkpoint{Cleared: true})
}

func (ms *MemoryStore) Fork(ctx context.Context, srcID, atMessageUID, newID string) (string, error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	src, ok := ms.sessions[srcID]
	if !ok {
		return "", fmt.Errorf("session: 源会话 %q 不存在", srcID)
	}
	msgs, err := sliceMessagesUpTo(src.Messages, atMessageUID)
	if err != nil {
		return "", err
	}
	if newID == "" {
		newID = NewSession().ID
	}
	now := time.Now()
	meta := src.Metadata
	meta.ParentSessionID = srcID
	meta.ForkedAtUID = atMessageUID
	turns := 0
	for _, m := range msgs {
		if m.Role == message.RoleAssistant && !m.IsMeta {
			turns++
		}
	}
	ms.sessions[newID] = &Session{
		ID:        newID,
		State:     StateIdle,
		Messages:  msgs,
		Metadata:  meta,
		CreatedAt: now,
		UpdatedAt: now,
		TurnCount: turns,
	}
	return newID, nil
}

func (ms *MemoryStore) Rewind(ctx context.Context, sessionID, toMessageUID string) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	sess, ok := ms.sessions[sessionID]
	if !ok {
		return fmt.Errorf("session: 会话 %q 不存在", sessionID)
	}
	var kept []message.Message
	if toMessageUID != "" {
		var err error
		kept, err = sliceMessagesUpTo(sess.Messages, toMessageUID)
		if err != nil {
			return err
		}
	}
	turns := 0
	for _, m := range kept {
		if m.Role == message.RoleAssistant && !m.IsMeta {
			turns++
		}
	}
	sess.Messages = kept
	sess.TurnCount = turns
	sess.State = StateIdle
	sess.LastCheckpoint = nil
	sess.UpdatedAt = time.Now()
	return nil
}

var (
	_ Checkpointer = (*MemoryStore)(nil)
	_ BranchStore  = (*MemoryStore)(nil)
)
