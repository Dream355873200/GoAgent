package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"
)

// 假 MCP 服务器：同一套应答逻辑，分别以 stdio 子进程（测试二进制自身
// 以 GOAGENT_MCP_FAKE=1 重入）和 httptest 服务器两种形态跑。

func TestMain(m *testing.M) {
	if os.Getenv("GOAGENT_MCP_FAKE") == "1" {
		runFakeStdioServer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// 测试专用 JSON-RPC 线格式类型（供假 MCP 服务器编解码）。
type wireMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type fakeRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// fakeHandle 对一条请求给出结果（nil 结果 = 通知，不回复）。
func fakeHandle(msg wireMessage) (result any, rpcErr *fakeRPCError) {
	switch msg.Method {
	case "initialize":
		return map[string]any{
			"protocolVersion": DefaultProtocolVersion,
			"serverInfo":      map[string]any{"name": "fake server!", "version": "1"},
			"capabilities":    map[string]any{"tools": map[string]any{}},
		}, nil
	case "tools/list":
		var p struct {
			Cursor string `json:"cursor"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		if p.Cursor == "" {
			return map[string]any{
				"tools":      []any{map[string]any{"name": "echo", "description": "回显", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"msg": map[string]any{"type": "string"}}}}},
				"nextCursor": "page2",
			}, nil
		}
		return map[string]any{"tools": []any{map[string]any{"name": "fail.tool"}}}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		if p.Name == "echo" {
			return map[string]any{"content": []any{map[string]any{"type": "text", "text": fmt.Sprint(p.Arguments["msg"])}}}, nil
		}
		return map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "boom"}}}, nil
	}
	return nil, &fakeRPCError{Code: -32601, Message: "method not found"}
}

func runFakeStdioServer() {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	out := json.NewEncoder(os.Stdout)
	for in.Scan() {
		var msg wireMessage
		if json.Unmarshal(in.Bytes(), &msg) != nil || len(msg.ID) == 0 || msg.Method == "" {
			continue // 通知 / 对 ping 的回复
		}
		if msg.Method == "tools/call" {
			// 响应前穿插：非 JSON 日志行、通知、服务端发起的 ping
			fmt.Fprintln(os.Stdout, "log: calling tool")
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{}})
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": "srv-1", "method": "ping"})
		}
		result, rpcErr := fakeHandle(msg)
		reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
		if rpcErr != nil {
			reply["error"] = rpcErr
		} else {
			reply["result"] = result
		}
		_ = out.Encode(reply)
	}
}

func fakeHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Token") != "secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var msg wireMessage
		_ = json.NewDecoder(r.Body).Decode(&msg)
		if len(msg.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if msg.Method == "initialize" {
			w.Header().Set("Mcp-Session-Id", "sess-1")
		} else if r.Header.Get("Mcp-Session-Id") != "sess-1" {
			http.Error(w, "missing session", http.StatusBadRequest)
			return
		}
		result, rpcErr := fakeHandle(msg)
		reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
		if rpcErr != nil {
			reply["error"] = rpcErr
		} else {
			reply["result"] = result
		}
		body, _ := json.Marshal(reply)
		if msg.Method == "tools/call" {
			// SSE 形态：先一条通知，再响应
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", body)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
}

func exerciseServer(t *testing.T, cfg ServerConfig) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client, tools, err := Connect(ctx, cfg)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer client.Disconnect()

	if len(tools) != 2 {
		t.Fatalf("翻页后应发现 2 个工具，得到 %d", len(tools))
	}
	if tools[0].Name != "mcp__fake__echo" || tools[1].Name != "mcp__fake__fail_tool" {
		t.Fatalf("工具注册名应取配置名并净化: %q %q", tools[0].Name, tools[1].Name)
	}
	if tools[1].InputSchema["type"] != "object" {
		t.Fatalf("缺省 schema 应补为 object: %v", tools[1].InputSchema)
	}
	if got := client.ServerInfo().Name; got != "fake server!" {
		t.Fatalf("服务端自报名: %q", got)
	}

	out, err := tools[0].Execute(ctx, json.RawMessage(`{"msg":"hi"}`))
	if err != nil || out != "hi" {
		t.Fatalf("echo: out=%q err=%v", out, err)
	}
	// 连续调用：id 配对不串（旧实现所有调用共用一个 id）
	for i := 0; i < 3; i++ {
		msg := fmt.Sprintf("n%d", i)
		if out, err := tools[0].Execute(ctx, json.RawMessage(`{"msg":"`+msg+`"}`)); err != nil || out != msg {
			t.Fatalf("第 %d 次 echo: out=%q err=%v", i, out, err)
		}
	}
	if _, err := tools[1].Execute(ctx, nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("isError 结果应转为带正文的错误: %v", err)
	}
}

func TestStdioServer(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exerciseServer(t, ServerConfig{
		Name:    "fake",
		Command: exe,
		Args:    []string{"-test.run=^$"},
		Env:     map[string]string{"GOAGENT_MCP_FAKE": "1"},
	})
}

func TestHTTPServer(t *testing.T) {
	srv := fakeHTTPServer(t)
	defer srv.Close()
	exerciseServer(t, ServerConfig{Name: "fake", URL: srv.URL, Headers: map[string]string{"X-Token": "secret"}})
}

func TestStdioServerExitReportsStderr(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// 未设 GOAGENT_MCP_FAKE：子进程作为普通测试二进制跑一个不存在的测试后退出
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err = Dial(ctx, ServerConfig{Name: "dead", Command: exe, Args: []string{"-test.run=^$"}})
	if err == nil {
		t.Fatal("服务器提前退出应报错（不能永久阻塞）")
	}
}

func TestSendRespectsContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body) // 读完请求体，服务端才能感知客户端断开
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := Dial(ctx, ServerConfig{Name: "slow", URL: srv.URL}); err == nil {
		t.Fatal("超时应返回错误")
	}
}

func TestValidateAndToolName(t *testing.T) {
	if (ServerConfig{Name: "a"}).Validate() == nil {
		t.Fatal("command/url 都缺应报错")
	}
	if (ServerConfig{Name: "a", Command: "x", URL: "y"}).Validate() == nil {
		t.Fatal("command/url 同时给应报错")
	}
	long := ToolName("srv", strings.Repeat("x", 100))
	if len(long) != 64 || !strings.HasPrefix(long, "mcp__srv__") {
		t.Fatalf("超长名应截断到 64: %q", long)
	}
}

// 覆盖 MCP 2025-11-25 扩展能力：Roots、Sampling、Resources、Prompts、SSE 传输与 OAuth 2.1 + PKCE + RFC 9728 发现。
func TestM4_MCPCapabilitiesSSEAndOAuth(t *testing.T) {
	// 1) 构建官方 SDK Server（提供 Resource、Prompt 与会反向调用 roots/list + sampling/createMessage 的工具）
	srv := sdk.NewServer(&sdk.Implementation{Name: "m4-server", Version: "1.0"}, nil)
	srv.AddResource(&sdk.Resource{
		URI:      "file:///docs/readme.md",
		Name:     "readme",
		MIMEType: "text/markdown",
	}, func(ctx context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{
			Contents: []*sdk.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: "text/markdown",
				Text:     "# Hello MCP Resource",
			}},
		}, nil
	})
	srv.AddPrompt(&sdk.Prompt{
		Name:        "summarize",
		Description: "摘要模板",
		Arguments:   []*sdk.PromptArgument{{Name: "topic", Required: true}},
	}, func(ctx context.Context, req *sdk.GetPromptRequest) (*sdk.GetPromptResult, error) {
		return &sdk.GetPromptResult{
			Messages: []*sdk.PromptMessage{{
				Role:    "user",
				Content: &sdk.TextContent{Text: "请总结：" + req.Params.Arguments["topic"]},
			}},
		}, nil
	})
	srv.AddTool(&sdk.Tool{
		Name:        "inspect_client",
		Description: "检查客户端 roots 与 sampling 能力",
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		roots, err := req.Session.ListRoots(ctx, &sdk.ListRootsParams{})
		if err != nil {
			return nil, err
		}
		sampled, err := req.Session.CreateMessage(ctx, &sdk.CreateMessageParams{
			MaxTokens: 64,
			Messages: []*sdk.SamplingMessage{{
				Role:    "user",
				Content: &sdk.TextContent{Text: "ping"},
			}},
		})
		if err != nil {
			return nil, err
		}
		sampledText := ""
		if tc, ok := sampled.Content.(*sdk.TextContent); ok {
			sampledText = tc.Text
		}
		var uris []string
		for _, r := range roots.Roots {
			uris = append(uris, r.URI)
		}
		return &sdk.CallToolResult{
			Content: []sdk.Content{&sdk.TextContent{
				Text: fmt.Sprintf("roots=%s;sampled=%s", strings.Join(uris, ","), sampledText),
			}},
		}, nil
	})

	// 分别通过 legacy SSE 端点暴露，验证自动回退（Streamable HTTP 失败 → SSE 成功）与显式 sse 传输
	sseHandler := sdk.NewSSEHandler(func(*http.Request) *sdk.Server { return srv }, nil)
	ts := httptest.NewServer(sseHandler)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := Dial(ctx, ServerConfig{
		Name:  "m4",
		URL:   ts.URL,
		Roots: []Root{{URI: "file:///workspace", Name: "ws"}},
		Sampling: func(ctx context.Context, req SamplingRequest) (*SamplingResult, error) {
			return &SamplingResult{Model: "mock-llm", Text: "pong:" + req.Messages[0].Text, StopReason: "end_turn"}, nil
		},
	})
	if err != nil {
		t.Fatalf("Dial (自动回退 SSE) 失败: %v", err)
	}
	defer client.Disconnect()

	// 验证 Resources
	resources, err := client.ListResources(ctx)
	if err != nil || len(resources) != 1 || resources[0].URI != "file:///docs/readme.md" {
		t.Fatalf("ListResources 异常: %v %+v", err, resources)
	}
	resContents, err := client.ReadResource(ctx, "file:///docs/readme.md")
	if err != nil || len(resContents) != 1 || resContents[0].Text != "# Hello MCP Resource" {
		t.Fatalf("ReadResource 异常: %v %+v", err, resContents)
	}

	// 验证 Prompts
	prompts, err := client.ListPrompts(ctx)
	if err != nil || len(prompts) != 1 || prompts[0].Name != "summarize" {
		t.Fatalf("ListPrompts 异常: %v %+v", err, prompts)
	}
	pMsgs, err := client.GetPrompt(ctx, "summarize", map[string]string{"topic": "GoAgent"})
	if err != nil || len(pMsgs) != 1 || pMsgs[0].Text != "请总结：GoAgent" {
		t.Fatalf("GetPrompt 异常: %v %+v", err, pMsgs)
	}

	// 验证动态 AddRoots + 服务端回调 roots/list 与 sampling/createMessage
	client.AddRoots(Root{URI: "file:///extra", Name: "extra"})
	callRes, err := client.CallTool(ctx, "inspect_client", nil)
	if err != nil {
		t.Fatalf("CallTool inspect_client 失败: %v", err)
	}
	txt := callRes.ExtractText()
	if !strings.Contains(txt, "file:///workspace") || !strings.Contains(txt, "file:///extra") || !strings.Contains(txt, "sampled=pong:ping") {
		t.Fatalf("Roots/Sampling 回调结果异常: %q", txt)
	}

	// 2) OAuth 2.1 + PKCE + RFC 9728 发现 + Token 注入
	pkce, err := GeneratePKCE()
	if err != nil || pkce.Method != "S256" || pkce.Verifier == "" || pkce.Challenge == "" {
		t.Fatalf("PKCE 生成失败: %v %+v", err, pkce)
	}
	var oauthSrv *httptest.Server
	oauthSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			_ = json.NewEncoder(w).Encode(ProtectedResourceMetadata{
				Resource:             oauthSrv.URL,
				AuthorizationServers: []string{oauthSrv.URL},
			})
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(AuthServerMetadata{
				Issuer:                oauthSrv.URL,
				AuthorizationEndpoint: oauthSrv.URL + "/authorize",
				TokenEndpoint:         oauthSrv.URL + "/token",
			})
		default:
			if r.Header.Get("Authorization") != "Bearer tok-123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer oauthSrv.Close()

	prm, asm, err := DiscoverOAuth(ctx, oauthSrv.URL+"/mcp", oauthSrv.Client())
	if err != nil || prm == nil || asm == nil || asm.TokenEndpoint != oauthSrv.URL+"/token" {
		t.Fatalf("DiscoverOAuth 异常: err=%v prm=%+v asm=%+v", err, prm, asm)
	}
	store := NewMemoryTokenStore()
	_ = store.Save(oauthSrv.URL, &oauth2.Token{AccessToken: "tok-123", Expiry: time.Now().Add(time.Hour)})
	authClient := buildMCPHTTPClient(ServerConfig{
		URL:   oauthSrv.URL,
		OAuth: &OAuthConfig{TokenStore: store, HTTPClient: oauthSrv.Client()},
	})
	resp, err := authClient.Get(oauthSrv.URL + "/protected")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("oauthTransport 应自动注入 Bearer token，得到状态 %d", resp.StatusCode)
	}
}
