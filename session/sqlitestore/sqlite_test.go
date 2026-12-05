package sqlitestore_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Dream355873200/GoAgent/message"
	"github.com/Dream355873200/GoAgent/session"
	"github.com/Dream355873200/GoAgent/session/sqlitestore"
)

func TestSQLiteStoreCheckpointForkRewind(t *testing.T) {
	ctx := context.Background()
	store, err := sqlitestore.New(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	mgr := session.NewManager(store)
	sid, err := mgr.Create(ctx, map[string]string{"owner": "test"})
	if err != nil {
		t.Fatal(err)
	}
	u1 := message.NewUserMessage("第一条中文用户消息")
	u1.UID = "u1"
	a1 := message.NewAssistantMessage("第一条回复")
	a1.UID = "a1"
	u2 := message.NewUserMessage("第二条消息")
	u2.UID = "u2"
	for _, m := range []message.Message{u1, a1, u2} {
		if err := mgr.AppendMessage(ctx, sid, m); err != nil {
			t.Fatal(err)
		}
	}

	if err := mgr.WriteCheckpoint(ctx, sid, session.Checkpoint{Reason: "suspend", Turn: 1, MessageUID: "a1"}); err != nil {
		t.Fatal(err)
	}
	cp, err := mgr.ReadLastCheckpoint(ctx, sid)
	if err != nil || cp == nil || cp.MessageUID != "a1" {
		t.Fatalf("Checkpoint 异常: %v %+v", err, cp)
	}
	if err := mgr.ClearCheckpoint(ctx, sid); err != nil {
		t.Fatal(err)
	}
	if cp2, err := mgr.ReadLastCheckpoint(ctx, sid); err != nil || cp2 != nil {
		t.Fatalf("ClearCheckpoint 后应为 nil: %v %+v", err, cp2)
	}

	forkID, err := mgr.Fork(ctx, sid, "a1", "")
	if err != nil {
		t.Fatal(err)
	}
	forked, err := mgr.Get(ctx, forkID)
	if err != nil || len(forked.Messages) != 2 || forked.Metadata.ParentSessionID != sid {
		t.Fatalf("Fork 结果异常: %v %+v", err, forked)
	}

	if err := mgr.Rewind(ctx, sid, "u1"); err != nil {
		t.Fatal(err)
	}
	rewound, err := mgr.Get(ctx, sid)
	if err != nil || len(rewound.Messages) != 1 || rewound.Messages[0].UID != "u1" {
		t.Fatalf("Rewind 结果异常: %v %+v", err, rewound)
	}
}
