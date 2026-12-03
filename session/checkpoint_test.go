package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Dream355873200/GoAgent/message"
)

// checkpoint 往返：写入 → 读取最近一条 → Restore 回填到 Session。
func TestCheckpoint_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	storage := NewStorage(dir)
	sid := "sess-cp-1"

	// 无 checkpoint 时返回 nil, nil。
	cp, err := storage.ReadLastCheckpoint(sid)
	if err != nil {
		t.Fatalf("空会话读取不应报错: %v", err)
	}
	if cp != nil {
		t.Fatalf("无 checkpoint 应返回 nil, got %+v", cp)
	}

	// 写两条：恢复点应是最后一条。
	if err := storage.WriteCheckpoint(sid, Checkpoint{Reason: "approval", Turn: 2, PendingStep: "deploy"}); err != nil {
		t.Fatal(err)
	}
	if err := storage.WriteCheckpoint(sid, Checkpoint{Reason: "user", Turn: 3, PendingStep: "confirm"}); err != nil {
		t.Fatal(err)
	}

	cp, err = storage.ReadLastCheckpoint(sid)
	if err != nil {
		t.Fatal(err)
	}
	if cp == nil || cp.Reason != "user" || cp.Turn != 3 || cp.PendingStep != "confirm" {
		t.Fatalf("应取最后一条 checkpoint, got %+v", cp)
	}
	if cp.CreatedAt == 0 {
		t.Fatal("CreatedAt 应自动填充")
	}
}

// Restore 把 checkpoint 回填到 Session.LastCheckpoint。
func TestCheckpoint_RestoreBackfill(t *testing.T) {
	dir := t.TempDir()
	storage := NewStorage(dir)
	sid := "sess-cp-2"

	if err := storage.WriteCheckpoint(sid, Checkpoint{Reason: "approval", Turn: 5, PendingStep: "tool:deploy"}); err != nil {
		t.Fatal(err)
	}

	sess, err := Restore(storage, sid)
	if err != nil {
		t.Fatal(err)
	}
	if sess.LastCheckpoint == nil || sess.LastCheckpoint.Reason != "approval" || sess.LastCheckpoint.Turn != 5 {
		t.Fatalf("Restore 应回填 checkpoint, got %+v", sess.LastCheckpoint)
	}
}

// FileStore 实现 Checkpointer（Manager 能力探测路径）。
func TestCheckpoint_ManagerViaFileStore(t *testing.T) {
	dir := t.TempDir()
	mgr := NewManager(NewFileStore(dir))
	ctx := context.Background()

	sid, err := mgr.Create(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := mgr.WriteCheckpoint(ctx, sid, Checkpoint{Reason: "approval", Turn: 1}); err != nil {
		t.Fatalf("FileStore 应支持 checkpoint: %v", err)
	}
	cp, err := mgr.ReadLastCheckpoint(ctx, sid)
	if err != nil || cp == nil || cp.Turn != 1 {
		t.Fatalf("读取失败: cp=%+v err=%v", cp, err)
	}
}

type bareSessionStore struct{ SessionStore }

// 未实现 Checkpointer 的自定义存储 → ErrCheckpointUnsupported。
func TestCheckpoint_UnsupportedStore(t *testing.T) {
	mgr := NewManager(bareSessionStore{NewMemoryStore()})
	ctx := context.Background()

	if err := mgr.WriteCheckpoint(ctx, "s", Checkpoint{}); err != ErrCheckpointUnsupported {
		t.Fatalf("未实现 Checkpointer 应返回 ErrCheckpointUnsupported, got %v", err)
	}
	if _, err := mgr.ReadLastCheckpoint(ctx, "s"); err != ErrCheckpointUnsupported {
		t.Fatalf("读取也应返回 ErrCheckpointUnsupported, got %v", err)
	}
}

// checkpoint 记录与消息记录混排：ReadAll 不受影响。
func TestCheckpoint_MixedWithMessages(t *testing.T) {
	dir := t.TempDir()
	storage := NewStorage(dir)
	sid := "sess-cp-3"

	if err := storage.WriteState(sid, StateRunning); err != nil {
		t.Fatal(err)
	}
	if err := storage.WriteCheckpoint(sid, Checkpoint{Reason: "user", Turn: 1}); err != nil {
		t.Fatal(err)
	}
	if err := storage.WriteState(sid, StateSuspended); err != nil {
		t.Fatal(err)
	}

	records, err := storage.ReadAll(sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 {
		t.Fatalf("应有 3 条记录, got %d", len(records))
	}

	// 文件确实落盘。
	if _, err := os.Stat(filepath.Join(dir, sid+".jsonl")); err != nil {
		t.Fatalf("JSONL 文件应存在: %v", err)
	}
}

// SQLiteStore / FileStore / MemoryStore 共同覆盖：持久 Checkpoint + Clear、Fork、Rewind 与摘要列表。
func TestStores_SQLiteFileMemory_ForkRewindCheckpoint(t *testing.T) {
	stores := []struct {
		name  string
		makeS func(t *testing.T) SessionStore
	}{
		{"Memory", func(t *testing.T) SessionStore { return NewMemoryStore() }},
		{"File", func(t *testing.T) SessionStore { return NewFileStore(t.TempDir()) }},
		{"SQLite", func(t *testing.T) SessionStore {
			s, err := NewSQLiteStore(filepath.Join(t.TempDir(), "sessions.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			return s
		}},
	}

	for _, sc := range stores {
		t.Run(sc.name, func(t *testing.T) {
			mgr := NewManager(sc.makeS(t))
			ctx := context.Background()
			sid, err := mgr.Create(ctx, map[string]string{"env": "test"})
			if err != nil {
				t.Fatal(err)
			}
			u1 := message.NewUserMessage("第一个问题")
			u1.UID = "u1"
			a1 := message.NewAssistantMessage("第一个回答")
			a1.UID = "a1"
			u2 := message.NewUserMessage("第二个问题")
			u2.UID = "u2"
			a2 := message.NewAssistantMessage("第二个回答")
			a2.UID = "a2"
			for _, m := range []message.Message{u1, a1, u2, a2} {
				if err := mgr.AppendMessage(ctx, sid, m); err != nil {
					t.Fatal(err)
				}
			}

			// Checkpoint 写入与清除
			if err := mgr.WriteCheckpoint(ctx, sid, Checkpoint{Reason: "suspend", Turn: 2, MessageUID: "a2"}); err != nil {
				t.Fatal(err)
			}
			if cp, err := mgr.ReadLastCheckpoint(ctx, sid); err != nil || cp == nil || cp.MessageUID != "a2" {
				t.Fatalf("Checkpoint 读取失败: cp=%+v err=%v", cp, err)
			}
			if err := mgr.ClearCheckpoint(ctx, sid); err != nil {
				t.Fatal(err)
			}
			if cp, err := mgr.ReadLastCheckpoint(ctx, sid); err != nil || cp != nil {
				t.Fatalf("ClearCheckpoint 后应返回 nil: cp=%+v err=%v", cp, err)
			}

			// Fork 到 a1
			forkID, err := mgr.Fork(ctx, sid, "a1", "")
			if err != nil {
				t.Fatalf("Fork 失败: %v", err)
			}
			forked, err := mgr.Get(ctx, forkID)
			if err != nil || forked == nil || len(forked.Messages) != 2 || forked.Metadata.ParentSessionID != sid || forked.Metadata.ForkedAtUID != "a1" {
				t.Fatalf("Fork 结果不符: %+v err=%v", forked, err)
			}

			// Rewind 原会话到 a1
			if err := mgr.Rewind(ctx, sid, "a1"); err != nil {
				t.Fatalf("Rewind 失败: %v", err)
			}
			rewound, err := mgr.Get(ctx, sid)
			if err != nil || len(rewound.Messages) != 2 {
				t.Fatalf("Rewind 后应剩 2 条消息, got %d err=%v", len(rewound.Messages), err)
			}

			// List 摘要校验（TurnCount 与首条消息）
			list, err := mgr.List(ctx)
			if err != nil || len(list) != 2 {
				t.Fatalf("List 应返回 2 个会话, got %d err=%v", len(list), err)
			}
			if list[0].FirstMessage != "第一个问题" || list[0].TurnCount != 1 {
				t.Fatalf("摘要字段不符: %+v", list[0])
			}
		})
	}
}
