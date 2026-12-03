package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Dream355873200/GoAgent/message"
)

// SQLiteStore 基于纯 Go modernc.org/sqlite 的持久化 SessionStore 实现（零 CGO）。
// 支持 WAL 并发读、O(1) 摘要列表查询、事务级 Fork/Rewind 与持久化 Checkpoint。
type SQLiteStore struct {
	db *sql.DB
}

// NewSQLiteStore 打开或创建 SQLite 会话存储（支持文件路径或 ":memory:"）。
func NewSQLiteStore(dsn string) (*SQLiteStore, error) {
	if dsn == "" {
		return nil, fmt.Errorf("session: SQLite dsn 不能为空")
	}
	if dsn != ":memory:" && !strings.HasPrefix(dsn, "file:") {
		if dir := filepath.Dir(dsn); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("session: 创建 SQLite 目录失败: %w", err)
			}
		}
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("session: 打开 SQLite 失败: %w", err)
	}
	// 单写连接避免 SQLITE_BUSY，同时开启 WAL 与 busy_timeout 保障并发安全。
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		PRAGMA journal_mode = WAL;
		PRAGMA foreign_keys = ON;
		PRAGMA busy_timeout = 5000;

		CREATE TABLE IF NOT EXISTS sessions (
			id              TEXT PRIMARY KEY,
			state           TEXT NOT NULL DEFAULT 'idle',
			metadata_json   TEXT NOT NULL DEFAULT '{}',
			turn_count      INTEGER NOT NULL DEFAULT 0,
			first_message   TEXT NOT NULL DEFAULT '',
			checkpoint_json TEXT NOT NULL DEFAULT '',
			created_at      INTEGER NOT NULL,
			updated_at      INTEGER NOT NULL
		);

		CREATE TABLE IF NOT EXISTS session_messages (
			seq        INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			uid        TEXT NOT NULL DEFAULT '',
			role       TEXT NOT NULL,
			is_meta    INTEGER NOT NULL DEFAULT 0,
			data_json  TEXT NOT NULL,
			created_at INTEGER NOT NULL
		);

		CREATE INDEX IF NOT EXISTS idx_session_messages_sid_seq ON session_messages(session_id, seq);
		CREATE INDEX IF NOT EXISTS idx_sessions_updated ON sessions(updated_at DESC);
	`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("session: 初始化 SQLite 表结构失败: %w", err)
	}
	return &SQLiteStore{db: db}, nil
}

// Close 关闭底层数据库连接。
func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

var (
	_ SessionStore      = (*SQLiteStore)(nil)
	_ Checkpointer      = (*SQLiteStore)(nil)
	_ CheckpointClearer = (*SQLiteStore)(nil)
	_ BranchStore       = (*SQLiteStore)(nil)
)

func (s *SQLiteStore) Create(ctx context.Context, sess *Session) error {
	metaJSON, err := json.Marshal(sess.Metadata)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	created := sess.CreatedAt.UnixMilli()
	if created <= 0 {
		created = now
	}
	updated := sess.UpdatedAt.UnixMilli()
	if updated <= 0 {
		updated = now
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx,
		`INSERT OR REPLACE INTO sessions (id, state, metadata_json, turn_count, first_message, checkpoint_json, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, '', ?, ?)`,
		sess.ID, sess.State.String(), string(metaJSON), sess.TurnCount, firstMessagePreview(sess.Messages), created, updated,
	)
	if err != nil {
		return err
	}
	for _, m := range sess.Messages {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		isMeta := 0
		if m.IsMeta {
			isMeta = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_messages (session_id, uid, role, is_meta, data_json, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			sess.ID, m.UID, string(m.Role), isMeta, string(b), now,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) Get(ctx context.Context, sessionID string) (*Session, error) {
	var (
		stateStr, metaJSON, cpJSON string
		turnCount                  int
		createdMs, updatedMs       int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT state, metadata_json, turn_count, checkpoint_json, created_at, updated_at FROM sessions WHERE id = ?`,
		sessionID,
	).Scan(&stateStr, &metaJSON, &turnCount, &cpJSON, &createdMs, &updatedMs)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	sess := &Session{
		ID:        sessionID,
		State:     parseState(stateStr),
		TurnCount: turnCount,
		CreatedAt: time.UnixMilli(createdMs),
		UpdatedAt: time.UnixMilli(updatedMs),
	}
	_ = json.Unmarshal([]byte(metaJSON), &sess.Metadata)
	if cpJSON != "" {
		var cp Checkpoint
		if json.Unmarshal([]byte(cpJSON), &cp) == nil && !cp.Cleared {
			sess.LastCheckpoint = &cp
		}
	}

	rows, err := s.db.QueryContext(ctx, `SELECT data_json FROM session_messages WHERE session_id = ? ORDER BY seq ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var m message.Message
		if json.Unmarshal([]byte(raw), &m) == nil {
			sess.Messages = append(sess.Messages, m)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sess.Messages = EnsureToolResultPairing(sess.Messages)
	return sess, nil
}

func (s *SQLiteStore) List(ctx context.Context) ([]*SessionSummary, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, state, turn_count, created_at, updated_at, first_message FROM sessions ORDER BY updated_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*SessionSummary
	for rows.Next() {
		var item SessionSummary
		if err := rows.Scan(&item.ID, &item.State, &item.TurnCount, &item.CreatedAt, &item.UpdatedAt, &item.FirstMessage); err != nil {
			return nil, err
		}
		out = append(out, &item)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) Delete(ctx context.Context, sessionID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, sessionID)
	return err
}

func (s *SQLiteStore) AppendMessage(ctx context.Context, sessionID string, msg message.Message) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	isMeta := 0
	if msg.IsMeta {
		isMeta = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO session_messages (session_id, uid, role, is_meta, data_json, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		sessionID, msg.UID, string(msg.Role), isMeta, string(b), now,
	); err != nil {
		return err
	}
	turnInc := 0
	if msg.Role == message.RoleAssistant && !msg.IsMeta {
		turnInc = 1
	}
	preview := ""
	if !msg.IsMeta {
		preview = firstMessagePreview([]message.Message{msg})
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sessions
		 SET turn_count = turn_count + ?,
		     first_message = CASE WHEN first_message = '' THEN ? ELSE first_message END,
		     updated_at = ?
		 WHERE id = ?`,
		turnInc, preview, now, sessionID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *SQLiteStore) UpdateState(ctx context.Context, sessionID string, state State) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET state = ?, updated_at = ? WHERE id = ?`,
		state.String(), time.Now().UnixMilli(), sessionID,
	)
	return err
}

func (s *SQLiteStore) WriteCheckpoint(ctx context.Context, sessionID string, cp Checkpoint) error {
	cp.CreatedAt = time.Now().UnixMilli()
	var payload string
	if !cp.Cleared {
		b, err := json.Marshal(cp)
		if err != nil {
			return err
		}
		payload = string(b)
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET checkpoint_json = ?, updated_at = ? WHERE id = ?`,
		payload, cp.CreatedAt, sessionID,
	)
	return err
}

func (s *SQLiteStore) ReadLastCheckpoint(ctx context.Context, sessionID string) (*Checkpoint, error) {
	var cpJSON string
	err := s.db.QueryRowContext(ctx, `SELECT checkpoint_json FROM sessions WHERE id = ?`, sessionID).Scan(&cpJSON)
	if err == sql.ErrNoRows || cpJSON == "" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cp Checkpoint
	if err := json.Unmarshal([]byte(cpJSON), &cp); err != nil {
		return nil, err
	}
	if cp.Cleared {
		return nil, nil
	}
	return &cp, nil
}

func (s *SQLiteStore) ClearCheckpoint(ctx context.Context, sessionID string) error {
	return s.WriteCheckpoint(ctx, sessionID, Checkpoint{Cleared: true})
}

func (s *SQLiteStore) Fork(ctx context.Context, srcID, atMessageUID, newID string) (string, error) {
	src, err := s.Get(ctx, srcID)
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
	if err := s.Create(ctx, &Session{
		ID:        newID,
		State:     StateIdle,
		Messages:  msgs,
		Metadata:  meta,
		CreatedAt: now,
		UpdatedAt: now,
		TurnCount: turns,
	}); err != nil {
		return "", err
	}
	return newID, nil
}

func (s *SQLiteStore) Rewind(ctx context.Context, sessionID, toMessageUID string) error {
	sess, err := s.Get(ctx, sessionID)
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
	turns := 0
	for _, m := range kept {
		if m.Role == message.RoleAssistant && !m.IsMeta {
			turns++
		}
	}
	now := time.Now().UnixMilli()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DELETE FROM session_messages WHERE session_id = ?`, sessionID); err != nil {
		return err
	}
	for _, m := range kept {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		isMeta := 0
		if m.IsMeta {
			isMeta = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO session_messages (session_id, uid, role, is_meta, data_json, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			sessionID, m.UID, string(m.Role), isMeta, string(b), now,
		); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE sessions SET state = ?, turn_count = ?, first_message = ?, checkpoint_json = '', updated_at = ? WHERE id = ?`,
		StateIdle.String(), turns, firstMessagePreview(kept), now, sessionID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func parseState(s string) State {
	switch s {
	case "running":
		return StateRunning
	case "requires_action":
		return StateRequiresAction
	case "suspended":
		return StateSuspended
	case "completed":
		return StateCompleted
	default:
		return StateIdle
	}
}
