package goagent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Dream355873200/GoAgent/cost"
	"github.com/Dream355873200/GoAgent/extractmem"
	"github.com/Dream355873200/GoAgent/memory"
	"github.com/Dream355873200/GoAgent/message"
	"github.com/Dream355873200/GoAgent/provider"
	"github.com/Dream355873200/GoAgent/provider/scripted"
	"github.com/Dream355873200/GoAgent/session"
	"github.com/Dream355873200/GoAgent/statedir"
	"github.com/Dream355873200/GoAgent/task"
)

// TestAppCloseGracefulAndIdempotent 验证 App.Close 取消在途运行、解除等待中的
// 审批/提问/前端工具、清理会话状态并可幂等重复调用。
func TestAppCloseGracefulAndIdempotent(t *testing.T) {
	ph := NewPermissionHandler()
	ask := NewAskUserHandler()
	st := NewSteeringHub()
	st.Enqueue("s1", "queued")

	m := scripted.New(
		scripted.Tools(scripted.ToolCall{ID: "c1", Name: "slow_write", Input: map[string]string{}}),
		scripted.Text("done"),
	)
	app := New(
		WithProvider(m),
		WithApprover(ph),
		WithSteeringHub(st),
		WithYoloClassifier(false),
		WithSessionManager(session.NewManager(session.NewMemoryStore())),
	)
	app.SetAskUserHandler(ask)
	app.Tool("slow_write", ToolDef{
		Description: "write",
		Input:       struct{}{},
		Permission:  Normal,
		Execute: func(ctx Context, _ struct{}) (string, error) {
			return "ok", nil
		},
	})

	// 启动一个会阻塞在审批上的运行。
	events := app.RunSession(context.Background(), "s1", "go")
	select {
	case <-ph.Requests():
	case <-time.After(2 * time.Second):
		t.Fatal("未收到审批请求")
	}

	// 启动一个等待中的前端工具。
	feDone := make(chan error, 1)
	go func() {
		_, err := app.frontend.wait(context.Background(), "s1", "fc1", "chart")
		feDone <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if pending := app.PendingFrontendTools("s1"); len(pending) != 1 || pending[0].Name != "chart" {
		t.Fatalf("PendingFrontendTools 应携带工具名, got %+v", pending)
	}

	// 并发关闭并等待排空。
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := app.Close(ctx); err != nil {
		t.Fatalf("App.Close 失败: %v", err)
	}
	if err := app.Close(ctx); err != nil {
		t.Fatalf("重复 App.Close 应幂等: %v", err)
	}

	for range events {
	}
	select {
	case <-feDone:
	case <-time.After(time.Second):
		t.Fatal("Close 应解除等待中的前端工具")
	}
	if st.PendingQueued("s1") != 0 {
		t.Fatal("Close 应清空 SteeringHub 队列")
	}
}

// TestHandlersConcurrentCloseNoPanic 验证 PermissionHandler 与 AskUserHandler
// 并发 Close 与发起请求时不会出现 send on closed channel panic。
func TestHandlersConcurrentCloseNoPanic(t *testing.T) {
	ph := NewPermissionHandler()
	ask := NewAskUserHandler()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			ph.ApproveWithReason(ctx, "Bash", "{}", Normal)
		}()
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			_, _ = ask.AskSessionCtx(ctx, "s1", "q?", nil)
		}()
	}
	time.Sleep(10 * time.Millisecond)
	ph.Close()
	ask.Close()
	wg.Wait()
}

// TestSteeringHubNoLeakOnEmptySteer 验证对无活跃运行的会话调用 Steer 不会泄漏 lane，
// CloseSession 会清理对应 lane。
func TestSteeringHubNoLeakOnEmptySteer(t *testing.T) {
	st := NewSteeringHub()
	for i := 0; i < 100; i++ {
		_ = st.Steer("ghost-session", "hi")
	}
	st.mu.Lock()
	n := len(st.lanes)
	st.mu.Unlock()
	if n != 0 {
		t.Fatalf("失败的 Steer 不应创建 lane，got %d", n)
	}

	app := New(WithSteeringHub(st))
	st.Enqueue("s1", "hello")
	app.CloseSession("s1")
	if st.PendingQueued("s1") != 0 {
		t.Fatal("CloseSession 应清理 SteeringHub 中的会话车道")
	}
}

// TestSessionResolverAndStateDirIsolation 验证 WithSessionResolver 单次解析多维配置、
// WithNamedTools 直接注册工具、以及 WithStateDir 实例级隔离不修改全局状态。
func TestSessionResolverAndStateDirIsolation(t *testing.T) {
	origGlobal := statedir.Name()

	workDir := t.TempDir()
	mode := PermissionPlanOnly
	app1 := New(
		WithStateDir(".app1"),
		WithNamedTools(
			NamedTool{Name: "read_only", Def: ToolDef{Description: "r", Input: struct{}{}, Permission: ReadOnly, Execute: func(Context, struct{}) (string, error) { return "r", nil }}},
			NamedTool{Name: "hidden_tool", Def: ToolDef{Description: "h", Input: struct{}{}, Permission: ReadOnly, Execute: func(Context, struct{}) (string, error) { return "h", nil }}},
		),
		WithSessionResolver(func(id string) SessionProfile {
			if id == "vip" {
				return SessionProfile{
					WorkDir:        workDir,
					Model:          "custom-model",
					ThinkingEffort: "high",
					RoleCard:       "你是架构师",
					PermissionMode: &mode,
					ToolFilter:     func(name string) bool { return name != "hidden_tool" },
				}
			}
			return SessionProfile{}
		}),
	)
	app2 := New(WithStateDir(".app2"))

	if statedir.Name() != origGlobal {
		t.Fatalf("WithStateDir 不应修改全局 statedir: got %q, want %q", statedir.Name(), origGlobal)
	}
	if app1.StateDir() != ".app1" || app2.StateDir() != ".app2" {
		t.Fatalf("多 App StateDir 应互相隔离: app1=%q app2=%q", app1.StateDir(), app2.StateDir())
	}
	if got := app1.stateDirJoin(workDir, "sessions"); got != filepath.Join(workDir, ".app1", "sessions") {
		t.Fatalf("stateDirJoin 错误: %q", got)
	}
	if app1.SessionModel("vip") != "custom-model" || app1.SessionThinking("vip") != "high" {
		t.Fatalf("SessionResolver 模型/思考解析失败: model=%q thinking=%q", app1.SessionModel("vip"), app1.SessionThinking("vip"))
	}
	if app1.SessionPermissionMode("vip") != PermissionPlanOnly {
		t.Fatalf("SessionResolver 权限模式解析失败: %v", app1.SessionPermissionMode("vip"))
	}
	if !strings.Contains(app1.SessionSystemPrompt("vip"), "你是架构师") {
		t.Fatal("SessionSystemPrompt 应包含 RoleCard")
	}

	// 验证工具过滤生效：hidden_tool 不应出现在发给模型的工具清单中。
	m := scripted.New(scripted.Text("ok").Expect(func(r *provider.Request) error {
		for _, td := range r.Tools {
			if td.Name == "hidden_tool" {
				t.Errorf("hidden_tool 应被 ToolFilter 过滤")
			}
		}
		if r.Model != "custom-model" || r.ReasoningEffort != "high" {
			t.Errorf("请求应应用 SessionResolver 模型与思考档位: model=%q effort=%q", r.Model, r.ReasoningEffort)
		}
		return nil
	}))
	app1.SetProvider(m)
	for range app1.RunWithSessionHistory(context.Background(), "vip", nil, "hi") {
	}
	m.AssertDone(t)
}

// TestHTTPHandlerAndDeleteTaskRouting 验证 app.HTTPHandler(HTTPConfig) 可直接挂载、
// 鉴权生效，且 DELETE /tasks/{id}?session_id= 正确按会话分区删除。
func TestHTTPHandlerAndDeleteTaskRouting(t *testing.T) {
	store := task.NewSessionStore(task.SessionStoreConfig{})
	app := New(
		WithProvider(scripted.New(scripted.Text("ok"))),
		WithTaskStore(store),
		WithSessionManager(session.NewManager(session.NewMemoryStore())),
	)
	defer app.Close(context.Background())

	created := store.ForSession("sA").Create("t1", "desc", "", nil)
	h := app.HTTPHandler(HTTPConfig{
		AuthToken: "tok-123",
		Routes: map[string]func(http.ResponseWriter, *http.Request){
			"GET /custom-ping": func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("pong"))
			},
		},
	})
	srv := httptest.NewServer(h)
	defer srv.Close()

	// 未带 token 应 401。
	resp, err := http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("未授权应返回 401, got %d", resp.StatusCode)
	}

	// 带 token 访问扩展路由。
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/custom-ping", nil)
	req.Header.Set("Authorization", "Bearer tok-123")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("扩展路由应返回 200, got %d", resp.StatusCode)
	}

	// DELETE /tasks/{id}?session_id=sA 应按会话分区删除。
	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/tasks/"+created.ID+"?session_id=sA", nil)
	delReq.Header.Set("Authorization", "Bearer tok-123")
	resp, err = http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /tasks 应返回 204, got %d", resp.StatusCode)
	}
	if got := store.ForSession("sA").Get(created.ID); got != nil {
		t.Fatalf("任务应已被删除, got %+v", got)
	}

	// 验证 Middleware WithTools 多次传入求并集。
	var hit []string
	app.Use(MiddlewareFunc(func(_ Context, name string, _ json.RawMessage) *Decision {
		hit = append(hit, name)
		return nil
	}), WithTools("a"), WithTools("b"))
	if !app.middlewares[len(app.middlewares)-1].matches("a") || !app.middlewares[len(app.middlewares)-1].matches("b") {
		t.Fatal("多次 WithTools 应求并集而非覆盖")
	}
}

// TestP0_AGUIMultiToolResult_CostPricing_ExtractMem 验证三处 P0 修复：
// 1) AG-UI MESSAGES_SNAPSHOT 不丢弃同条 RoleUser 中的多个并行 tool_result；
// 2) cost 定价表覆盖主流模型且正确归一化 Bedrock/Vertex/OpenRouter 模型 ID；
// 3) extractmem 写入 >200 行 MEMORY.md 时不截断丢失原有行。
func TestP0_AGUIMultiToolResult_CostPricing_ExtractMem(t *testing.T) {
	// 1. AG-UI 并行工具结果展开
	transcript := []message.Message{{
		UID:  "m-tools",
		Role: message.RoleUser,
		Content: []message.ContentBlock{
			{Type: "tool_result", ForToolUseID: "t1", Text: "res1"},
			{Type: "tool_result", ForToolUseID: "t2", Text: "res2", IsError: true},
		},
	}}
	got := aguiMessages(transcript)
	if len(got) != 2 || got[0].Role != "tool" || got[0].ToolCallID != "t1" || got[1].ToolCallID != "t2" || got[1].Error != "res2" {
		t.Fatalf("并行 tool_result 应全部展开为 AG-UI tool 消息, got %+v", got)
	}

	// 2. Cost 定价与云厂商 ID 归一化
	for _, tc := range []struct {
		model string
		want  float64
	}{
		{"claude-opus-4-6", 5.0},
		{"us.anthropic.claude-sonnet-4-6-v1:0", 3.0},
		{"claude-sonnet-4-6@20250929", 3.0},
		{"openai/gpt-4o-2024-11-20", 2.5},
		{"deepseek-chat", 0.28},
		{"gemini-2.5-pro", 1.25},
	} {
		p, ok := cost.LookupPricing(tc.model)
		if !ok || p.InputPerMillion != tc.want {
			t.Fatalf("LookupPricing(%q) = (%+v, %v), want input=%.2f", tc.model, p, ok, tc.want)
		}
	}

	// 3. extractmem 不截断 >200 行的 MEMORY.md
	dir := t.TempDir()
	am := memory.NewAutoMemory(dir)
	var lines []string
	for i := 1; i <= 230; i++ {
		lines = append(lines, "- **old-"+string(rune('a'+(i%26)))+"**: line")
	}
	lines[229] = "- **tail_sentinel**: must_survive"
	if err := am.SaveMain(strings.Join(lines, "\n")); err != nil {
		t.Fatal(err)
	}
	ext := extractmem.NewExtractor(scripted.New(scripted.Text("- **new_pref**: use gofmt")), am)
	n, err := ext.Extract(context.Background(), []message.Message{
		message.NewUserMessage("u1"),
		message.NewAssistantMessage("a1"),
		message.NewUserMessage("u2"),
	})
	if err != nil || n != 1 {
		t.Fatalf("Extract 失败: n=%d err=%v", n, err)
	}
	raw, err := am.LoadMainRaw()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "must_survive") || !strings.Contains(raw, "new_pref") || strings.Contains(raw, "... (truncated)") {
		t.Fatalf("MEMORY.md 被截断或丢失数据: len=%d", len(raw))
	}
}

type customThinkingProvider struct {
	provider.Provider
	levels []string
}

func (p customThinkingProvider) ThinkingLevels(string) []string { return p.levels }

// TestGeneralPurposeDefaultsAndHTTPConsistency 验证通用化改造与 HTTP 一致性：
// 1) 默认提示词为通用智能体且不注入本机 Shell/Environment；WithCodingPreset 加载完整编程提示词与环境段；
// 2) QuickReadOnlyTool / InferTool 使用 Effect 语义，非法选项立即 panic；
// 3) GET /thinking 尊重 Provider 的 ThinkingLevelsProvider、GET /tools 返回 effect、POST /askuser 校验会话归属与 safename。
func TestGeneralPurposeDefaultsAndHTTPConsistency(t *testing.T) {
	// 1. 通用默认 vs 编程预设
	general := New()
	gp := general.GetSystemPrompt()
	if strings.Contains(gp, "软件工程") || strings.Contains(gp, "Claude Code") || strings.Contains(gp, "# Environment") {
		t.Fatalf("通用默认提示词不应包含编程/Claude Code/本机环境假设:\n%s", gp)
	}
	coding := New(WithCodingPreset())
	cp := coding.GetSystemPrompt()
	if !strings.Contains(cp, "软件工程") || !strings.Contains(cp, "# Environment") || strings.Contains(cp, "Claude Code") {
		t.Fatalf("WithCodingPreset 应加载编程套件与环境段且不含旧品牌:\n%s", cp)
	}

	// 2. QuickReadOnlyTool / InferTool 使用 Effect，无效选项 panic
	ro := QuickReadOnlyTool("ping", "ping", func(Context, struct{}) (string, error) { return "pong", nil }, struct{}{})
	if ro.Def.Effect != EffectReadOnly {
		t.Fatalf("QuickReadOnlyTool.Effect = %v, want EffectReadOnly", ro.Def.Effect)
	}
	inf := InferTool("lookup", "lookup", func(context.Context, struct{}) (string, error) { return "ok", nil })
	if inf.Def.Effect != EffectReadOnly {
		t.Fatalf("InferTool(ReadOnly).Effect = %v, want EffectReadOnly", inf.Def.Effect)
	}
	var panicked bool
	func() {
		defer func() { panicked = recover() != nil }()
		InferTool("bad", "bad", func(context.Context, struct{}) (string, error) { return "", nil }, "invalid-opt")
	}()
	if !panicked {
		t.Fatal("InferTool 传入非法选项类型应 panic")
	}

	// 3. HTTP: GET /thinking、GET /tools、POST /askuser 会话归属校验与 safename
	ask := NewAskUserHandler()
	app := New(
		WithProvider(customThinkingProvider{Provider: scripted.New(), levels: []string{"off", "low", "high"}}),
		WithNamedTools(ro),
	)
	app.SetAskUserHandler(ask)
	defer app.Close(context.Background())

	srv := httptest.NewServer(app.HTTPHandler())
	defer srv.Close()

	// GET /thinking 应返回自定义 Provider 的档位而非硬编码 openai 表
	resp, err := http.Get(srv.URL + "/thinking")
	if err != nil {
		t.Fatal(err)
	}
	var thinkResp struct {
		Values []string `json:"values"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&thinkResp)
	resp.Body.Close()
	if strings.Join(thinkResp.Values, ",") != "off,low,high" {
		t.Fatalf("GET /thinking 应使用 Provider.ThinkingLevels, got %v", thinkResp.Values)
	}

	// GET /tools 应包含 effect 字段且推导 concurrent=true
	resp, err = http.Get(srv.URL + "/tools")
	if err != nil {
		t.Fatal(err)
	}
	var toolsResp []struct {
		Name       string `json:"name"`
		Effect     string `json:"effect"`
		Concurrent bool   `json:"concurrent"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&toolsResp)
	resp.Body.Close()
	if len(toolsResp) != 1 || toolsResp[0].Effect != "read_only" || !toolsResp[0].Concurrent {
		t.Fatalf("GET /tools 应输出 effect=read_only 与 concurrent=true, got %+v", toolsResp)
	}

	// GET /pending-tools 对非法 session_id 应 400
	resp, err = http.Get(srv.URL + "/pending-tools?session_id=../evil")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法 session_id 应返回 400, got %d", resp.StatusCode)
	}

	// POST /askuser 带错误 session_id 不得代答其他会话的提问（HTTP 模式下提问路由到会话日志，经 PendingBySession 取回）
	ansCh := make(chan string, 1)
	go func() {
		ans, _ := ask.AskSession("sess-owner", "确认吗?", nil)
		ansCh <- ans
	}()
	var reqItem *AskUserRequest
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if reqItem = ask.PendingBySession("sess-owner"); reqItem != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if reqItem == nil {
		t.Fatal("未出现待处理提问")
	}
	wrongResp, err := http.Post(srv.URL+"/askuser", "application/json", strings.NewReader(`{"request_id":"`+reqItem.RequestID+`","session_id":"sess-other","answer":"hijack"}`))
	if err != nil {
		t.Fatal(err)
	}
	wrongResp.Body.Close()
	if wrongResp.StatusCode != http.StatusNotFound {
		t.Fatalf("跨会话代答 /askuser 应返回 404, got %d", wrongResp.StatusCode)
	}
	okResp, err := http.Post(srv.URL+"/askuser", "application/json", strings.NewReader(`{"request_id":"`+reqItem.RequestID+`","session_id":"sess-owner","answer":"yes"}`))
	if err != nil {
		t.Fatal(err)
	}
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK || <-ansCh != "yes" {
		t.Fatalf("正确会话应成功作答, status=%d", okResp.StatusCode)
	}
}

// TestM3_DeferredToolSearchActivation 验证 WithDeferredTools + tool_search 按需激活：
// 初始请求只发非延迟工具 + tool_search，调 tool_search 后下一轮激活对应延迟工具并执行成功。
func TestM3_DeferredToolSearchActivation(t *testing.T) {
	var turn1Tools, turn2Tools []string
	m := scripted.New(
		scripted.Tools(scripted.ToolCall{ID: "s1", Name: "tool_search", Input: map[string]any{"query": "weather"}}).Expect(func(r *provider.Request) error {
			for _, td := range r.Tools {
				turn1Tools = append(turn1Tools, td.Name)
			}
			return nil
		}),
		scripted.Tools(scripted.ToolCall{ID: "w1", Name: "get_weather", Input: map[string]any{}}).Expect(func(r *provider.Request) error {
			for _, td := range r.Tools {
				turn2Tools = append(turn2Tools, td.Name)
			}
			return nil
		}),
		scripted.Text("sunny"),
	)
	app := New(
		WithProvider(m),
		WithDeferredTools(1),
		WithNamedTools(
			QuickReadOnlyTool("eager_tool", "always loaded", func(Context, struct{}) (string, error) { return "e", nil }, struct{}{}),
			QuickReadOnlyTool("get_weather", "query city weather forecast", func(Context, struct{}) (string, error) { return "25C", nil }, struct{}{}),
			QuickReadOnlyTool("send_email", "send email message", func(Context, struct{}) (string, error) { return "sent", nil }, struct{}{}),
		),
	)
	res, err := app.Execute(context.Background(), "check weather")
	if err != nil || res.FinalText != "sunny" {
		t.Fatalf("Execute 失败: res=%+v err=%v", res, err)
	}
	if strings.Join(turn1Tools, ",") != "eager_tool,tool_search" {
		t.Fatalf("第 1 轮应只下发非延迟工具与 tool_search, got %v", turn1Tools)
	}
	if strings.Join(turn2Tools, ",") != "eager_tool,tool_search,get_weather" {
		t.Fatalf("第 2 轮应在前缀不变的前提下追加激活的 get_weather, got %v", turn2Tools)
	}
	m.AssertDone(t)
}

type cachingScripted struct {
	*scripted.Model
}

func (c cachingScripted) Capabilities() provider.Capabilities {
	caps := c.Model.Capabilities()
	caps.SupportsCaching = true
	return caps
}

// TestAuditFixes_CacheTTLStrictArtifactAndClose 验证审计修复项：
//  1. WithPromptCacheTTL("1h") 与 ToolDef.Strict=true 透传到 Provider 请求；
//  2. 默认 Compaction ArtifactDir 自动落盘至 <workDir>/<stateDir>/artifacts/<sessionID>；
//  3. App.Close 级联关闭实现 io.Closer 的 SessionStore（如 SQLiteStore）。
func TestAuditFixes_CacheTTLStrictArtifactAndClose(t *testing.T) {
	workDir := t.TempDir()
	dbPath := filepath.Join(workDir, "sessions.db")
	sqlStore, err := session.NewSQLiteStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(sqlStore)

	var gotSysTTL, gotToolTTL string
	var gotStrict bool
	var gotToolResult string
	m := scripted.New(
		scripted.Tools(scripted.ToolCall{ID: "t1", Name: "big_tool", Input: map[string]any{}}).Expect(func(r *provider.Request) error {
			if len(r.SystemBlocks) > 0 && r.SystemBlocks[0].CacheControl != nil {
				gotSysTTL = r.SystemBlocks[0].CacheControl.TTL
			}
			for _, td := range r.Tools {
				if td.Name == "big_tool" {
					gotStrict = td.Strict
					if td.CacheControl != nil {
						gotToolTTL = td.CacheControl.TTL
					}
				}
			}
			return nil
		}),
		scripted.Text("done").Expect(func(r *provider.Request) error {
			for _, msg := range r.Messages {
				for _, b := range msg.Content {
					if b.Type == "tool_result" && b.ForToolUseID == "t1" {
						gotToolResult = b.Text
					}
				}
			}
			return nil
		}),
	)
	app := New(
		WithProvider(cachingScripted{m}),
		WithSessionManager(mgr),
		WithSessionWorkDir(func(string) string { return workDir }),
		WithPromptCacheTTL("1h"),
		WithCompaction(CompactionConfig{MaxResultSize: 4000}),
	)
	app.Tool("big_tool", ToolDef{
		Description: "returns oversized text",
		Input:       struct{}{},
		Permission:  ReadOnly,
		Strict:      true,
		Execute: func(Context, struct{}) (string, error) {
			return strings.Repeat("abcdefghij", 600), nil // 6000 > MaxResultSize(4000)
		},
	})

	for ev := range app.RunSession(context.Background(), "sess-audit", "go") {
		if ev.Type == EventError {
			t.Fatalf("运行出错: %v", ev.Error)
		}
	}
	m.AssertDone(t)

	if gotSysTTL != "1h" || gotToolTTL != "1h" || !gotStrict {
		t.Fatalf("PromptCacheTTL/Strict 透传失败: sysTTL=%q toolTTL=%q strict=%v", gotSysTTL, gotToolTTL, gotStrict)
	}
	if !strings.Contains(gotToolResult, "[超大工具结果已落盘") {
		t.Fatalf("默认 ArtifactDir 应将超大结果落盘并替换为引用，实际: %q", gotToolResult[:min(120, len(gotToolResult))])
	}
	artDir := filepath.Join(workDir, app.StateDir(), "artifacts", "sess-audit")
	entries, err := os.ReadDir(artDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("落盘目录 %s 应包含 artifact 文件: err=%v entries=%v", artDir, err, entries)
	}

	// App.Close 应级联关闭 SQLiteStore，使临时目录在 Windows 上也能干净删除。
	if err := app.Close(context.Background()); err != nil {
		t.Fatalf("App.Close 失败: %v", err)
	}
	if _, err := sqlStore.List(context.Background()); err == nil {
		t.Fatal("App.Close 后 SQLiteStore 应已关闭，List 应返回错误")
	}
}
