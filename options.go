package goagent

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/Dream355873200/GoAgent/agent"
	"github.com/Dream355873200/GoAgent/bgtask"
	"github.com/Dream355873200/GoAgent/compaction"
	"github.com/Dream355873200/GoAgent/hooks"
	"github.com/Dream355873200/GoAgent/internal/loop"
	"github.com/Dream355873200/GoAgent/message"
	"github.com/Dream355873200/GoAgent/observer"
	"github.com/Dream355873200/GoAgent/permission"
	"github.com/Dream355873200/GoAgent/plan"
	"github.com/Dream355873200/GoAgent/provider"
	"github.com/Dream355873200/GoAgent/session"
	"github.com/Dream355873200/GoAgent/sessionmem"
	"github.com/Dream355873200/GoAgent/statedir"
	"github.com/Dream355873200/GoAgent/task"
)

// Option configures an App.
type Option interface {
	apply(c *appConfig)
}

type optionFunc func(c *appConfig)

func (f optionFunc) apply(c *appConfig) { f(c) }

// SessionProfile 是单次会话解析出的多维度配置快照（供 WithSessionResolver 返回）。
// 零值字段回退到 App 的全局默认配置；多租户/多模式宿主只需查一次表返回结构体，
// 替代分别注册 9 个 WithSession* 回调。
type SessionProfile struct {
	WorkDir        string
	Model          string
	ThinkingEffort string
	PromptDir      string
	ProjectContext []string
	RoleCard       string
	PermissionMode *PermissionModeOption
	ToolFilter     func(toolName string) bool
	SubAgentTrace  func(ctx Context) string
}

// appConfig holds all configuration for an App, grouped internally by domain.
type appConfig struct {
	providerConfig *ProviderConfig // Provider 配置（与 provider 二选一）
	provider       provider.Provider
	fallback       provider.Provider
	thinkingEffort string // 思考强度档位（off/low/medium/high；空 = 不干预）

	promptConfig
	limitConfig
	toolConfig
	permissionConfig
	sessionConfig
	memoryConfig
	observabilityConfig
	runtimeConfig
	httpAppConfig
}

type promptConfig struct {
	systemPrompt        string
	promptDir           string
	projectContextFiles []string
	enableGitStatus     bool   // 是否在 system prompt 中注入 Git 状态（默认不启用）
	codingPrompt        bool   // WithCodingPreset 启用完整软件工程提示词套件
	envInfo             *bool  // nil=自动（有工作目录/编程预设/内置文件或Shell工具时注入）；显式 true/false 强制开关
	promptCacheTTL      string // 可选 Prompt Cache TTL（Anthropic 支持 "5m" 或 "1h"；空为服务端默认）
}

type limitConfig struct {
	maxTurns            int
	maxConcurrency      int
	tokenBudget         int // 总 token 预算，0 表示无限
	skipInputValidation bool
	compaction          CompactionConfig
	postCompact         []compaction.ReminderSource
}

type toolConfig struct {
	builtinTools      bool
	deferredThreshold int // >0 时超出该数量的后续工具（如 MCP 工具）自动标为 Deferred，经 tool_search 按需激活
	namedTools        []NamedTool
	toolKits          []ToolKit
	subAgentDefs      []AgentDef
	subagentStream    string
	maxSubagents      int
	mcpServers        []agent.MCPServerConfig
	hooks             []hooks.Hook
	enableTaskTools   bool
	enablePlanTools   bool
	enableAskTools    bool
	enableBgTaskTools bool
	enableIssueTools  bool
	taskStore         task.StoreInterface
	planStore         plan.StoreInterface
	bgTaskStore       bgtask.StoreInterface
}

type permissionConfig struct {
	approver         Approver
	permissionMode   *permission.PermissionMode
	permissionRules  *permission.RuleSet
	permissionGuards []permission.Guard
	yoloPromptFile   string
	yoloDisabled     bool
	yoloModel        string
	classifier       permission.Classifier
}

type sessionConfig struct {
	sessionManager      *session.Manager
	stateDir            string // 实例级状态目录名（空 = 回退 statedir.Name()）
	autoPersist         *bool  // nil 表示使用默认（true）
	sessionStream       *SessionStreamConfig
	transcriptSink      func(sessionID string, msgs []message.Message)
	sessionResolverFn   func(sessionID string) SessionProfile
	sessionWorkDirFn    func(sessionID string) string
	sessionModelFn      func(sessionID string) string
	sessionThinkingFn   func(sessionID string) string
	sessionProjectCtxFn func(sessionID string) []string
	sessionPromptDirFn  func(sessionID string) string
	sessionToolFilterFn func(sessionID, toolName string) bool
	sessionRoleCardFn   func(sessionID string) string
	subAgentTraceFn     func(ctx Context) string
	sessionPermModeFn   func(sessionID string) (PermissionModeOption, bool)
}

type memoryConfig struct {
	memoryDir        string
	sessionMemoryCfg *sessionmem.Config
	retrieval        *RetrievalConfig
}

type observabilityConfig struct {
	observers         []observer.Observer
	costTracking      bool
	analyticsTracking bool
	logger            *slog.Logger
	debug             bool
}

type runtimeConfig struct {
	sandbox       Sandbox
	sandboxPolicy Policy
	suspendGate   *loop.SuspendGate
	steering      *SteeringHub
}

type httpAppConfig struct {
	httpRoutes         map[string]func(http.ResponseWriter, *http.Request)
	httpAuthToken      string
	httpAllowedOrigins []string
	httpInsecure       bool
	agui               AGUIConfig
}

// resolveSessionProfile 合并 WithSessionResolver 与单项 WithSession* 覆盖（单项优先）。
func (c appConfig) resolveSessionProfile(sessionID string) SessionProfile {
	var p SessionProfile
	if sessionID == "" {
		return p
	}
	if c.sessionResolverFn != nil {
		p = c.sessionResolverFn(sessionID)
	}
	return p
}

func (c appConfig) resolveSessionWorkDir(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	if c.sessionWorkDirFn != nil {
		if d := c.sessionWorkDirFn(sessionID); d != "" {
			return d
		}
	}
	return c.resolveSessionProfile(sessionID).WorkDir
}

func (c appConfig) resolveSessionModel(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	if c.sessionModelFn != nil {
		if m := c.sessionModelFn(sessionID); m != "" {
			return m
		}
	}
	return c.resolveSessionProfile(sessionID).Model
}

func (c appConfig) resolveSessionThinking(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	if c.sessionThinkingFn != nil {
		if t := c.sessionThinkingFn(sessionID); t != "" {
			return t
		}
	}
	return c.resolveSessionProfile(sessionID).ThinkingEffort
}

func (c appConfig) resolveSessionPromptDir(sessionID string) string {
	if sessionID == "" {
		return c.promptDir
	}
	if c.sessionPromptDirFn != nil {
		if d := c.sessionPromptDirFn(sessionID); d != "" {
			return d
		}
	}
	if d := c.resolveSessionProfile(sessionID).PromptDir; d != "" {
		return d
	}
	return c.promptDir
}

func (c appConfig) resolveSessionProjectContext(sessionID string) []string {
	if sessionID == "" {
		return nil
	}
	var extra []string
	if p := c.resolveSessionProfile(sessionID); len(p.ProjectContext) > 0 {
		extra = append(extra, p.ProjectContext...)
	}
	if c.sessionProjectCtxFn != nil {
		extra = append(extra, c.sessionProjectCtxFn(sessionID)...)
	}
	return extra
}

func (c appConfig) resolveSessionRoleCard(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	if c.sessionRoleCardFn != nil {
		if card := c.sessionRoleCardFn(sessionID); card != "" {
			return card
		}
	}
	return c.resolveSessionProfile(sessionID).RoleCard
}

func (c appConfig) resolveSessionPermMode(sessionID string) (PermissionModeOption, bool) {
	if sessionID == "" {
		return 0, false
	}
	if c.sessionPermModeFn != nil {
		if m, ok := c.sessionPermModeFn(sessionID); ok {
			return m, true
		}
	}
	if pm := c.resolveSessionProfile(sessionID).PermissionMode; pm != nil {
		return *pm, true
	}
	return 0, false
}

func (c appConfig) resolveSessionToolFilter(sessionID string) func(toolName string) bool {
	if sessionID == "" {
		return nil
	}
	if c.sessionToolFilterFn != nil {
		fn := c.sessionToolFilterFn
		return func(toolName string) bool { return fn(sessionID, toolName) }
	}
	return c.resolveSessionProfile(sessionID).ToolFilter
}

func (c appConfig) resolveSubAgentTraceDir(ctx Context) string {
	if c.subAgentTraceFn != nil {
		if d := c.subAgentTraceFn(ctx); d != "" {
			return d
		}
	}
	if ctx.SessionID != "" {
		if fn := c.resolveSessionProfile(ctx.SessionID).SubAgentTrace; fn != nil {
			return fn(ctx)
		}
	}
	return ""
}

// ProviderConfig 是 LLM Provider 的配置，可直接传给 New()。
// 支持两种类型：OpenAI 兼容 API 和 Anthropic API。
//
// 示例：
//
//	app := goagent.New(goagent.ProviderConfig{
//	    Type:   "openai",
//	    Model:  "gpt-4o",
//	    APIKey: "sk-...",
//	    BaseURL: "https://api.openai.com/v1",
//	})
//
// 可与 With* Option 混用：
//
//	app := goagent.New(
//	    goagent.ProviderConfig{
//	        Type:   "openai",
//	        Model:  "deepseek-chat",
//	    },
//	    goagent.WithSystemPrompt("你是助手"),
//	    goagent.WithMaxTurns(50),
//	)
type ProviderConfig struct {
	// Type 指定 Provider 类型："openai" 或 "anthropic"。
	// 默认为 "openai"。
	Type string

	// Model 模型名称。
	// OpenAI 默认 "qwen2.5:7b"，Anthropic 默认 "claude-sonnet-4-6-v1"。
	Model string

	// APIKey API 密钥。留空表示无需鉴权（如本地 Ollama）。
	APIKey string

	// BaseURL API 基础 URL。
	// OpenAI 默认 "http://localhost:11434/v1"，Anthropic 不需要。
	BaseURL string

	// ContextWindow 模型的上下文窗口大小（token 数）。
	// 不设置时使用 Provider 的默认值（OpenAI 32768，Anthropic 200000）。
	// 如果模型上下文窗口与默认值不同，需手动指定。
	ContextWindow int

	// MaxOutputTokens 模型的最大输出 token 数。
	// 不设置时不传 max_tokens 参数，让模型 API 自动使用最大输出长度。
	MaxOutputTokens int
}

// ensure ProviderConfig implements Option.
var _ Option = ProviderConfig{}

func (cfg ProviderConfig) apply(c *appConfig) {
	c.providerConfig = &cfg
}

func defaultConfig() appConfig {
	return appConfig{
		limitConfig: limitConfig{
			maxTurns:       100,
			maxConcurrency: 10,
			compaction: CompactionConfig{
				AutoCompactThreshold: 0.8,
				MaxResultSize:        50_000,
			},
		},
	}
}

// CompactionConfig controls context compression behavior.
type CompactionConfig struct {
	// AutoCompactThreshold is the fraction of the context window (0.0-1.0)
	// at which automatic compression kicks in. Default: 0.8
	AutoCompactThreshold float64

	// MaxResultSize is the maximum character count for a single tool result.
	// Results larger than this are persisted to disk and replaced with a reference.
	// Default: 50000
	MaxResultSize int

	// TailBudgetRatio is the token budget (as a fraction of the context window)
	// protecting recent messages verbatim from compaction (snip/collapse).
	// 0 = 10% of the window; negative = legacy fixed-count tail (collapse keeps
	// the last 6 messages, snip the last 4). See compaction.Config.TailBudgetRatio.
	TailBudgetRatio float64

	// ArtifactDir 超大工具结果落盘目录。空时在有真实会话且可写工作目录时按
	// <stateDir>/artifacts/<sessionID> 启用（设为 "-" 可显式关闭落盘、仅截断）。
	ArtifactDir string

	// DisableCachePreserving 关闭缓存友好压缩（默认 false = 开启：日常轮次不改写
	// 早期历史消息，保持 KV Prefix Cache 命中）。
	DisableCachePreserving bool
}

// Approver is the interface for handling user permission prompts.
// The framework calls this when a tool requires approval.
type Approver interface {
	// Approve asks the user to approve a tool call.
	// Returns true to allow, false to deny.
	// toolName and input describe what the tool wants to do.
	// permission is the tool's declared Permission level.
	Approve(toolName string, input string, permission Permission) (allow bool, alwaysAllow bool)
}

// ContextApprover 是 Approver 的可选扩展。实现它的审批者在工具调用的 ctx
// 下审批：用 SessionIDFromContext(ctx) 取得发起审批的会话（把请求路由给
// 该会话的用户），ctx 取消（用户中断）时应立即返回拒绝。PermissionHandler
// 已实现此接口。
type ContextApprover interface {
	ApproveWithContext(ctx context.Context, toolName string, input string, permission Permission) (allow bool, alwaysAllow bool)
}

// ReasonApprover 是 ContextApprover 的可选扩展：拒绝时给出原因，原因写进交给
// 模型的工具结果（"权限被拒绝: <原因>"）。PermissionHandler 实现它：/approve 的
// reason、AG-UI 审批的 reason、停车超时都经此到达模型。
type ReasonApprover interface {
	ApproveWithReason(ctx context.Context, toolName string, input string, permission Permission) (allow bool, alwaysAllow bool, reason string)
}

// --- Options ---

// WithProvider sets the LLM provider.
func WithProvider(p provider.Provider) Option {
	return optionFunc(func(c *appConfig) {
		c.provider = p
	})
}

// WithFallback sets a fallback LLM provider for when the primary is overloaded.
func WithFallback(p provider.Provider) Option {
	return optionFunc(func(c *appConfig) {
		c.fallback = p
	})
}

// WithSystemPrompt sets the system prompt for the agent.
func WithSystemPrompt(prompt string) Option {
	return optionFunc(func(c *appConfig) {
		c.systemPrompt = prompt
	})
}

// WithMaxTurns sets the maximum number of agent loop iterations. Default: 100.
func WithMaxTurns(n int) Option {
	return optionFunc(func(c *appConfig) {
		c.maxTurns = n
	})
}

// WithToolInputValidation 开关工具入参校验（默认开启）。开启时每次工具调用
// 执行前按工具的入参 schema 检查类型、必填字段与枚举值；不合规的调用不执行，
// 错误说明作为工具结果返回给模型修正。只在宿主的工具有意接受 schema 之外的
// 入参时关闭。
func WithToolInputValidation(enabled bool) Option {
	return optionFunc(func(c *appConfig) {
		c.skipInputValidation = !enabled
	})
}

// WithMaxConcurrency sets the maximum number of concurrent tool executions. Default: 10.
func WithMaxConcurrency(n int) Option {
	return optionFunc(func(c *appConfig) {
		c.maxConcurrency = n
	})
}

// WithSessionResolver 注册统一的会话配置解析函数（单次查询返回 SessionProfile），
// 可替代分别注册多个 WithSession* 回调。各字段零值回退全局配置；若同时配置了
// 单项 WithSession* 回调，单项优先。
func WithSessionResolver(fn func(sessionID string) SessionProfile) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionResolverFn = fn
	})
}

// WithDeferredTools 启用延迟工具发现（Deferred Tool Search）：当本次运行注册的工具总数
// 超过 threshold（且 >0）时，超出部分的工具自动转为延迟加载——初始请求不下发其完整 schema，
// 模型通过内置 tool_search 按关键词按需检索并激活，大幅节省多 MCP Server 场景的上下文开销。
// 单个工具也可在 ToolDef.Deferred = true 上显式标记。
func WithDeferredTools(threshold int) Option {
	return optionFunc(func(c *appConfig) {
		c.deferredThreshold = threshold
	})
}

// WithPromptCacheTTL 设置支持 Prompt Caching 的 Provider 的缓存生存时间（如 Anthropic 的 "5m" 或 "1h"）。
// 为空时使用服务端默认 TTL（5 分钟）。
func WithPromptCacheTTL(ttl string) Option {
	return optionFunc(func(c *appConfig) {
		c.promptCacheTTL = ttl
	})
}

// WithNamedTools 在构造阶段直接注册一组具名工具，无需空白导入 builtin 包：
//
//	app := goagent.New(
//	    goagent.WithProvider(prov),
//	    goagent.WithNamedTools(builtin.CoreTools()...),
//	)
func WithNamedTools(tools ...NamedTool) Option {
	return optionFunc(func(c *appConfig) {
		c.namedTools = append(c.namedTools, tools...)
	})
}

// WithSteeringHub 注入外部构造的插话通道（避免 WithSteering() + app.Steering() 两步取回）。
func WithSteeringHub(hub *SteeringHub) Option {
	return optionFunc(func(c *appConfig) {
		c.steering = hub
	})
}

// WithSuspendGate 注入外部构造的挂起门闩（避免 WithSuspend() + app.SuspendGate() 两步取回）。
func WithSuspendGate(gate *loop.SuspendGate) Option {
	return optionFunc(func(c *appConfig) {
		c.suspendGate = gate
	})
}

// WithSessionWorkDir sets a resolver that maps a session ID to its working
// directory. The resolved directory is propagated to every tool's
// Context.WorkDir (Bash sets cmd.Dir; Read/Write/Edit/Glob/Grep resolve
// relative paths against it), letting one process serve multiple sessions
// rooted at different directories. Returning "" falls back to the process cwd.
func WithSessionWorkDir(fn func(sessionID string) string) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionWorkDirFn = fn
	})
}

// WithSessionModel 注册会话 → 模型解析函数：每次运行开始时按会话解析模型
// 覆盖（非空则该会话的所有请求用此模型，provider 默认模型不受影响）。
// 单进程多会话各自记住自己的模型，切换互不影响；宿主负责持久化（读取侧），
// 写入侧走宿主自己的 API（如引擎的 POST /threads/{id}）。
func WithSessionModel(fn func(sessionID string) string) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionModelFn = fn
	})
}

// WithSessionThinking 注册会话 → 思考档位解析函数：每次运行按会话解析
// 档位覆盖（非空则该会话用此档位）。宿主负责校验档位在当前模型的支持
// 集内（openai.ThinkingLevels）与持久化；写入侧走宿主自己的 API。
func WithSessionThinking(fn func(sessionID string) string) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionThinkingFn = fn
	})
}

// WithSandbox 启用工具执行沙箱。每次 App.Run / RunPipeline 创建一个
// SandboxSession（策略 defaultPolicy，policy 为零值时由沙箱归一化为
// 「沙箱根读写」）；pipeline 节点可用 PipelineNode.Sandbox 覆盖策略。
//
// 沙箱在场且根非空时，有效工作目录 = 沙箱根（覆盖 WithSessionWorkDir
// 解析的目录）——Bash/GitCommit/相对路径解析全部落到沙箱内。
// 默认不配置 = 无沙箱，行为与历史版本完全一致。
//
// Tier 1（DirSandbox/WorktreeSandbox）防意外不防恶意；进程级隔离是
// 宿主部署者的责任。详见 sandbox.go 头注释与 README「沙箱层」。
func WithSandbox(sb Sandbox, defaultPolicy Policy) Option {
	return optionFunc(func(c *appConfig) {
		c.sandbox = sb
		c.sandboxPolicy = defaultPolicy
	})
}

// WithMemoryDir sets the directory for persistent cross-session memory.
// The framework automatically manages files in this directory.
// If not set, cross-session memory is disabled.
func WithMemoryDir(dir string) Option {
	return optionFunc(func(c *appConfig) {
		c.memoryDir = dir
	})
}

// WithProjectContext adds a project context file that is loaded into every session.
// Equivalent to CLAUDE.md in Claude Code.
func WithProjectContext(path string) Option {
	return optionFunc(func(c *appConfig) {
		c.projectContextFiles = append(c.projectContextFiles, path)
	})
}

// WithSessionProjectContext sets a resolver that maps a session ID to extra
// project context files, appended to the global list for runs of that session
// only. This lets one process serve sessions with different domain rulebooks
// (e.g. per-product profiles) without restart. Returning nil adds nothing.
func WithSessionProjectContext(fn func(sessionID string) []string) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionProjectCtxFn = fn
	})
}

// WithSessionPromptDir sets a resolver that maps a session ID to a prompt
// directory overriding the global one for that session's runs (empty result
// keeps the global promptDir). System prompt sections are assembled per run,
// so different sessions can carry different prompt flavors concurrently.
func WithSessionPromptDir(fn func(sessionID string) string) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionPromptDirFn = fn
	})
}

// WithSessionToolFilter sets a per-session tool visibility predicate: runs of
// the given session only see tools for which the predicate returns true.
// Unregistered hosts (nil fn) keep every tool visible — the default.
func WithSessionToolFilter(fn func(sessionID, toolName string) bool) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionToolFilterFn = fn
	})
}

// WithSessionRoleCard sets a per-session role card injected into the system
// prompt (after the base identity sections). Empty result = no card. Teams
// use this to give member sessions their persistent identity: 「你是谁、
// 会什么、能用什么工具、向谁汇报」.
func WithSessionRoleCard(fn func(sessionID string) string) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionRoleCardFn = fn
	})
}

// WithSubAgentTraceDir sets a resolver that returns the trace directory for
// a sub-agent run (from the calling tool's Context). Each run appends its
// full event stream (thinking/tool/text) as JSONL to <dir>/<toolUseID>.jsonl
// — hosts use this to render read-only sub-agent timelines. nil = off.
func WithSubAgentTraceDir(fn func(ctx Context) string) Option {
	return optionFunc(func(c *appConfig) {
		c.subAgentTraceFn = fn
	})
}

// WithSessionPermissionMode sets a per-session permission mode override:
// when the resolver returns ok=true, that session's permission gate uses the
// returned mode instead of the global one (WithPermissionMode / runtime
// override). Teams use this so member sessions run in auto mode while the
// main sessions keep the user-chosen mode.
func WithSessionPermissionMode(fn func(sessionID string) (PermissionModeOption, bool)) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionPermModeFn = fn
	})
}

// WithApprover sets the approval handler for tool permission prompts.
func WithApprover(a Approver) Option {
	return optionFunc(func(c *appConfig) {
		c.approver = a
	})
}

// WithCompaction sets the context compression configuration.
func WithCompaction(cfg CompactionConfig) Option {
	return optionFunc(func(c *appConfig) {
		c.compaction = cfg
	})
}

// WithTokenBudget 设置总 token 预算。0 表示无限（默认）。
// 当消耗超过预算时，agent 循环会自动终止。
func WithTokenBudget(tokens int) Option {
	return optionFunc(func(c *appConfig) {
		c.tokenBudget = tokens
	})
}

// WithSessionManager 设置会话管理器，启用多轮对话持久化。
// 配置后可使用 App.RunSession() 接续对话。
//
// 示例：
//
//	store := session.NewMemoryStore()              // 内存存储（测试）
//	store := session.NewFileStore("./sessions")    // 文件存储
//	mgr := session.NewManager(store)
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithSessionManager(mgr),
//	)
//
//	// 创建新会话
//	sessionID, _ := mgr.Create(ctx, nil)
//
//	// 第一轮对话
//	for ev := range app.RunSession(ctx, sessionID, "你好") { ... }
//
//	// 第二轮对话（自动加载历史）
//	for ev := range app.RunSession(ctx, sessionID, "继续上面的话题") { ... }
func WithSessionManager(mgr *session.Manager) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionManager = mgr
	})
}

// WithAutoPersist 控制 RunSession() 是否在结束后自动持久化消息。
// 默认为 true（自动持久化到 SessionStore）。
// 设为 false 时，框架只负责加载历史、管理并发，不自动写入。
// 开发者需自行从事件流或 FinalMessages() 收集数据并持久化。
//
// 适用场景：
//   - false: 业务层需要自定义持久化逻辑（如存 DB、加业务字段）
//   - true:  快速原型、CLI 工具等不需要自定义存储的场景
func WithAutoPersist(enabled bool) Option {
	return optionFunc(func(c *appConfig) {
		c.autoPersist = &enabled
	})
}

// --- Built-in Approvers ---

// AutoApprover returns an Approver that automatically approves everything.
// Use in CI/CD or trusted environments. Not recommended for production.
func AutoApprover() Approver {
	return &autoApprover{}
}

type autoApprover struct{}

func (a *autoApprover) Approve(string, string, Permission) (bool, bool) {
	return true, false
}

// --- WithBuiltinTools ---

// WithBuiltinTools 一行开启所有内置工具（Read/Write/Edit/Glob/Grep/Bash/WebSearch/WebFetch）。
// 等价于手动调用 app.UseTools(builtin.CoreTools()...)。
// 注意：AskUser 不在此列，需通过 WithAskTools() 单独启用。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithBuiltinTools(),
//	    goagent.WithAskTools(),
//	)
func WithBuiltinTools() Option {
	return optionFunc(func(c *appConfig) {
		c.builtinTools = true
	})
}

// WithToolKits 注册一组 ToolKit 预设。
// ToolKit 是按领域分组的工具集合，如 FileKit、ShellKit 等。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithToolKits(goagent.FileKit(), goagent.ShellKit()),
//	)
func WithToolKits(kits ...ToolKit) Option {
	return optionFunc(func(c *appConfig) {
		c.toolKits = append(c.toolKits, kits...)
	})
}

// --- 权限配置 Options ---

// WithPermissionMode 设置权限模式。
// 控制框架如何处理工具权限：
//   - PermissionDefault — 默认（ReadOnly 自动通过，其他询问用户）
//   - PermissionAcceptEdits — 自动接受只读工具与编辑类工具（FileEdit），
//     高风险的编辑与其他工具仍询问
//   - PermissionAuto — 自动模式：非只读工具调用逐个交给 YOLO 分类器判定
//   - PermissionBypass — 不询问：普通操作直接放行，高风险操作交给 YOLO
//     分类器判定（见 permission.HighRisk）
//   - PermissionPlanOnly — 只允许只读工具（规划模式）
//   - PermissionDenyAll — 不询问，直接拒绝所有非只读操作
//
// deny 规则与 Guard 在所有模式下最先生效。auto / bypass 模式需要分类器
// 判定而分类器不可用时（未配置 provider、WithYoloClassifier(false)、调用
// 失败），该调用改为询问审批者，没有审批者则拒绝。
//
// 示例：
//
//	// CI/CD 环境：不询问，高风险操作由分类器把关
//	app := goagent.New(goagent.WithPermissionMode(goagent.PermissionBypass))
//
//	// 规划模式，只允许读取
//	app := goagent.New(goagent.WithPermissionMode(goagent.PermissionPlanOnly))
func WithPermissionMode(mode PermissionModeOption) Option {
	return optionFunc(func(c *appConfig) {
		m := permission.PermissionMode(mode)
		c.permissionMode = &m
	})
}

// WithThinkingEffort 设置思考强度档位（默认档；运行时可经 SetThinkingEffort 切换）。
//
// 取值：
//   - "off"     — 关闭思考（OpenAI 兼容端映射 reasoning_effort="none"；
//     Anthropic 端不启用 Extended Thinking）
//   - "low"/"medium"/"high" — 思考强度档位
//   - ""（缺省）— 不干预，跟随模型端默认行为
//
// 生效与否取决于模型/端点是否支持该参数（不支持时端点可能校验报错）。
func WithThinkingEffort(effort string) Option {
	return optionFunc(func(c *appConfig) {
		c.thinkingEffort = effort
	})
}

// PermissionModeOption 是公共权限模式类型。
type PermissionModeOption int

const (
	// PermissionDefault 默认权限模式。
	PermissionDefault PermissionModeOption = PermissionModeOption(permission.ModeDefault)
	// PermissionBypass 不询问用户：普通操作直接放行，高风险操作交给 YOLO
	// 分类器判定。适用于 CI/CD 或受信环境。
	PermissionBypass PermissionModeOption = PermissionModeOption(permission.ModeBypassPermissions)
	// PermissionAcceptEdits 自动接受只读工具与编辑类工具（ToolDef.FileEdit）
	// 的调用，高风险的编辑除外。
	PermissionAcceptEdits PermissionModeOption = PermissionModeOption(permission.ModeAcceptEdits)
	// PermissionPlanOnly 只允许只读操作，拒绝所有写操作。
	PermissionPlanOnly PermissionModeOption = PermissionModeOption(permission.ModePlan)
	// PermissionDenyAll 不询问用户，直接拒绝所有非只读操作。
	PermissionDenyAll PermissionModeOption = PermissionModeOption(permission.ModeDontAsk)
	// PermissionAuto 自动模式：每个非只读、非白名单的工具调用都交给 YOLO
	// 分类器判定，判定为危险的拒绝；allow 规则命中的直接放行，ask 规则
	// 命中的仍询问用户。
	PermissionAuto PermissionModeOption = PermissionModeOption(permission.ModeAuto)
)

// WithPermissionRules 设置自定义权限规则。
// 规则按优先级评估：deny > ask > allow。
//
// 示例：
//
//	rules := goagent.NewPermissionRules().
//	    Allow("Read", "").     // 允许所有 Read
//	    Allow("Bash", "git *"). // 允许 git 命令
//	    Deny("Bash", "rm *").  // 禁止删除命令
//	    Ask("Write", "")       // 写文件需要确认
//
//	app := goagent.New(goagent.WithPermissionRules(rules))
func WithPermissionRules(rules *PermissionRules) Option {
	return optionFunc(func(c *appConfig) {
		c.permissionRules = rules.toInternal()
	})
}

// WithPermissionGuard 注册一条权限策略 Guard（单调：可拒不可放，见
// permission.Guard）。可多次调用按序追加；运行期可用 App.AddPermissionGuard
// 追加/覆盖（对在跑的下一个 run 立即生效）。
func WithPermissionGuard(gd permission.Guard) Option {
	return optionFunc(func(c *appConfig) {
		c.permissionGuards = append(c.permissionGuards, gd)
	})
}

// WithPermissionClassifier 用自定义分类器替换默认的 YOLO 分类器：规则引擎、
// 外部策略服务，或在 permission.NewYoloClassifier 之前加一道快速判断的组合。
// 调用时机与 YOLO 相同——auto 模式判定每个非只读、非白名单的调用，bypass 模式
// 判定高风险调用与命中 ask 规则的调用。裁决为 BehaviorAsk 或返回错误时改为
// 询问审批者（没有审批者则拒绝）；拒绝原因写进交给模型的工具结果。设置后
// WithYoloClassifier、WithYoloClassifierModel、WithYoloPromptFile 不再生效。
//
//	goagent.WithPermissionClassifier(permission.ClassifierFunc(
//	    func(ctx context.Context, req permission.ClassifyRequest) (permission.Classification, error) {
//	        if strings.Contains(req.Input, "prod") {
//	            return permission.Classification{Behavior: permission.BehaviorDeny, Reason: "禁止操作生产环境"}, nil
//	        }
//	        return permission.Classification{Behavior: permission.BehaviorAllow}, nil
//	    }))
func WithPermissionClassifier(c permission.Classifier) Option {
	return optionFunc(func(c2 *appConfig) {
		c2.classifier = c
	})
}

// PermissionRules 是面向开发者的权限规则构建器。
// 支持链式调用。
type PermissionRules struct {
	rules []permRuleEntry
}

type permRuleEntry struct {
	toolPattern  string
	inputPattern string
	behavior     permission.PermissionBehavior
	reason       string
}

// NewPermissionRules 创建权限规则构建器。
func NewPermissionRules() *PermissionRules {
	return &PermissionRules{}
}

// Allow 添加一条允许规则。
// toolPattern 匹配工具名（支持 * 通配符）。
// inputPattern 匹配输入内容（空字符串匹配所有）。
func (r *PermissionRules) Allow(toolPattern, inputPattern string) *PermissionRules {
	r.rules = append(r.rules, permRuleEntry{
		toolPattern:  toolPattern,
		inputPattern: inputPattern,
		behavior:     permission.BehaviorAllow,
		reason:       "规则允许",
	})
	return r
}

// Deny 添加一条拒绝规则。
func (r *PermissionRules) Deny(toolPattern, inputPattern string) *PermissionRules {
	r.rules = append(r.rules, permRuleEntry{
		toolPattern:  toolPattern,
		inputPattern: inputPattern,
		behavior:     permission.BehaviorDeny,
		reason:       "规则拒绝",
	})
	return r
}

// Ask 添加一条需询问规则。
func (r *PermissionRules) Ask(toolPattern, inputPattern string) *PermissionRules {
	r.rules = append(r.rules, permRuleEntry{
		toolPattern:  toolPattern,
		inputPattern: inputPattern,
		behavior:     permission.BehaviorAsk,
		reason:       "规则要求确认",
	})
	return r
}

// AllowWithReason 添加带说明的允许规则。
func (r *PermissionRules) AllowWithReason(toolPattern, inputPattern, reason string) *PermissionRules {
	r.rules = append(r.rules, permRuleEntry{
		toolPattern:  toolPattern,
		inputPattern: inputPattern,
		behavior:     permission.BehaviorAllow,
		reason:       reason,
	})
	return r
}

// DenyWithReason 添加带说明的拒绝规则。
func (r *PermissionRules) DenyWithReason(toolPattern, inputPattern, reason string) *PermissionRules {
	r.rules = append(r.rules, permRuleEntry{
		toolPattern:  toolPattern,
		inputPattern: inputPattern,
		behavior:     permission.BehaviorDeny,
		reason:       reason,
	})
	return r
}

// toInternal 转换为内部 RuleSet。
func (r *PermissionRules) toInternal() *permission.RuleSet {
	rs := permission.NewRuleSet()
	for _, entry := range r.rules {
		rs.AddRule(permission.Rule{
			ToolPattern:  entry.toolPattern,
			InputPattern: entry.inputPattern,
			Behavior:     entry.behavior,
			Reason:       entry.reason,
		})
	}
	return rs
}

// --- 权限预设 ---

// PermissionPresetCI 返回 CI/CD 环境的权限预设。
// 所有工具自动通过，无需人工确认。
func PermissionPresetCI() Option {
	return WithPermissionMode(PermissionBypass)
}

// PermissionPresetPlan 返回规划模式的权限预设。
// 只允许只读工具，拒绝所有写操作。
func PermissionPresetPlan() Option {
	return WithPermissionMode(PermissionPlanOnly)
}

// PermissionPresetInteractive 返回交互式开发的权限预设。
// ReadOnly 和 Normal 自动通过，Dangerous 仍需确认。
func PermissionPresetInteractive() Option {
	return WithPermissionMode(PermissionAcceptEdits)
}

// --- Hooks ---

// WithHooks 注册 hook 回调。
// Hooks 在 agent 循环的关键事件点触发（工具执行前后、循环退出前等）。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithHooks(myLoggingHook, myAuditHook),
//	)
func WithHooks(h ...hooks.Hook) Option {
	return optionFunc(func(c *appConfig) {
		c.hooks = append(c.hooks, h...)
	})
}

// --- Sub-Agents ---

// WithSessionMemory 启用会话内定期记忆提取。
// 在长对话中定期提取关键信息到 session_memory.md，防止重要上下文在 autocompact 时丢失。
// 对齐 Claude Code 的 SessionMemory 机制。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithSessionMemory(sessionmem.Config{
//	        MinTokensToInit:        10000,
//	        MinTokensBetweenUpdate: 5000,
//	        MemoryDir:              ".yume/.session-memory",
//	    }),
//	)
func WithSessionMemory(cfg sessionmem.Config) Option {
	return optionFunc(func(c *appConfig) {
		c.sessionMemoryCfg = &cfg
	})
}

// WithSubAgents 注册子 agent 定义。
// 每个 AgentDef 会自动生成一个 Agent_<name> 工具供 LLM 调用，可直接传 NamedTool（Tools）
// 或按名选取 App 已注册工具（ToolNames）。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithSubAgents(
//	        goagent.AgentDef{
//	            Name:         "researcher",
//	            Description:  "专门做代码搜索和分析的 agent",
//	            SystemPrompt: "你是一个代码研究助手...",
//	            ToolNames:    []string{"Read", "Glob", "Grep"},
//	            MaxTurns:     5,
//	        },
//	    ),
//	)
func WithSubAgents(defs ...AgentDef) Option {
	return optionFunc(func(c *appConfig) {
		c.subAgentDefs = append(c.subAgentDefs, defs...)
	})
}

// --- Observer 系统 Options ---

// WithObservers 注册一个或多个 Observer。
// Observer 接收 agent 循环的事件（工具执行、Token 用量、权限决策等），
// 用于接入 Prometheus、审计日志、外部监控系统等。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithObservers(myPrometheusObserver, myAuditLogger),
//	)
func WithObservers(obs ...observer.Observer) Option {
	return optionFunc(func(c *appConfig) {
		c.observers = append(c.observers, obs...)
	})
}

// --- HTTP 扩展路由 Option ---

// WithHTTPRoutes 在 RunHTTP 的内置路由之外注册宿主自定义端点。
// 典型用途：领域通知端点（如「用户在编辑器保存了文件」→ 注入会话消息）。
// pattern 遵循 http.ServeMux 语法（如 "POST /notify/user-edit"）；
// 与内置路由同 pattern 时按 ServeMux 语义（后注册生效，重复注册 panic）。
// 仅 RunHTTP 模式生效（RunCLI/Execute 忽略）。
//
// 示例：
//
//	app := goagent.New(cfg,
//	    goagent.WithHTTPRoutes(map[string]func(http.ResponseWriter, *http.Request){
//	        "POST /notify/ping": func(w http.ResponseWriter, r *http.Request) {
//	            w.Write([]byte("pong"))
//	        },
//	    }),
//	)
func WithHTTPRoutes(routes map[string]func(http.ResponseWriter, *http.Request)) Option {
	return optionFunc(func(c *appConfig) {
		if c.httpRoutes == nil {
			c.httpRoutes = make(map[string]func(http.ResponseWriter, *http.Request))
		}
		for p, h := range routes {
			c.httpRoutes[p] = h
		}
	})
}

// WithHTTPAuthToken 为 RunHTTP 的所有端点启用令牌鉴权：请求须携带
// "Authorization: Bearer <token>"（或 X-GoAgent-Token 头、?token= 查询参数，
// 供无法设置请求头的 EventSource 使用）。配置令牌后才允许监听非回环地址。
func WithHTTPAuthToken(token string) Option {
	return optionFunc(func(c *appConfig) {
		c.httpAuthToken = token
	})
}

// WithHTTPAllowedOrigins 允许来自这些源（如 "http://localhost:5173"）的浏览器
// 跨源请求，并为它们返回 CORS 响应头。未列出的跨站请求一律拒绝（防止任意
// 网页借用户的浏览器向本机服务下指令）。
func WithHTTPAllowedOrigins(origins ...string) Option {
	return optionFunc(func(c *appConfig) {
		c.httpAllowedOrigins = append(c.httpAllowedOrigins, origins...)
	})
}

// WithHTTPInsecure 允许在未配置 WithHTTPAuthToken 时监听非回环地址。只在
// 由其他机制（网关鉴权、私有网络）保护的环境中使用：服务端点可以驱动
// agent 执行工具。
func WithHTTPInsecure() Option {
	return optionFunc(func(c *appConfig) {
		c.httpInsecure = true
	})
}

// WithCostTracking 启用成本追踪。
// 内部自动创建 cost.Observer + cost.Tracker，并注册为 Observer。
// 可通过 App.Usage() 获取追踪结果。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithCostTracking(),
//	)
//
//	// 获取 token 使用统计
//	summary := app.Usage()
func WithCostTracking() Option {
	return optionFunc(func(c *appConfig) {
		c.costTracking = true
	})
}

// WithAnalytics 启用使用分析追踪。
// 内部自动创建 analytics.Observer + analytics.Tracker，并注册为 Observer。
// 可通过 App.Analytics() 获取追踪结果。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithAnalytics(),
//	)
//
//	// 获取分析统计
//	summary := app.Analytics()
func WithAnalytics() Option {
	return optionFunc(func(c *appConfig) {
		c.analyticsTracking = true
	})
}

// --- Store 接口注入 Options ---

// WithTaskStore 注入自定义 Task 存储后端。
// 如果不注入，默认使用内存存储（task.NewStore()）。
//
// 示例：
//
//	// 使用 Redis 存储
//	redisStore := myRedisTaskStore{} // 实现 task.StoreInterface
//	app := goagent.New(
//	    goagent.WithTaskStore(redisStore),
//	)
func WithTaskStore(store task.StoreInterface) Option {
	return optionFunc(func(c *appConfig) {
		c.taskStore = store
	})
}

// WithPlanStore 注入自定义 Plan 存储后端。
// 如果不注入，默认使用文件存储（状态目录下的 plans/，默认 .yume/plans，见 WithStateDir）。
//
// 示例：
//
//	dbStore := myDBPlanStore{} // 实现 plan.StoreInterface
//	app := goagent.New(
//	    goagent.WithPlanStore(dbStore),
//	)
func WithPlanStore(store plan.StoreInterface) Option {
	return optionFunc(func(c *appConfig) {
		c.planStore = store
	})
}

// WithBgTaskStore 注入自定义后台任务存储后端。
// 如果不注入，默认使用内存存储（bgtask.NewManager("")）。
//
// 示例：
//
//	// 使用数据库存储
//	dbStore := myDBBgTaskStore{} // 实现 bgtask.StoreInterface
//	app := goagent.New(
//	    goagent.WithBgTaskStore(dbStore),
//	)
func WithBgTaskStore(store bgtask.StoreInterface) Option {
	return optionFunc(func(c *appConfig) {
		c.bgTaskStore = store
	})
}

// --- MCP Servers Options ---

// WithMCP 配置 MCP 服务器。
// App 构造时逐个连接（单个超时 30s），发现的工具以 mcp__<name>__<tool>
// 注册到 agent 工具集；连接失败只记告警，不阻断构造。Name 必填。
// stdio（Command）与 Streamable HTTP（URL）二选一，Transport 可省略。
// 退出前调用 App.CloseMCP 终止 stdio 服务器进程。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithMCP(
//	        agent.MCPServerConfig{
//	            Name:    "filesystem",
//	            Command: "npx",
//	            Args:    []string{"-y", "@modelcontextprotocol/server-filesystem", "/path/to/dir"},
//	        },
//	        agent.MCPServerConfig{
//	            Name: "docs",
//	            URL:  "https://example.com/mcp",
//	            Auth: "Bearer <token>",
//	        },
//	    ),
//	)
//	defer app.CloseMCP()
func WithMCP(servers ...agent.MCPServerConfig) Option {
	return optionFunc(func(c *appConfig) {
		c.mcpServers = append(c.mcpServers, servers...)
	})
}

// --- 子系统开关 Options ---

// WithTaskTools 启用 Task 管理工具（TaskCreate/TaskUpdate/TaskGet/TaskList）。
// 默认不启用。CLI 应用如需任务管理能力需显式添加此 Option。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithTaskTools(),
//	)
func WithTaskTools() Option {
	return optionFunc(func(c *appConfig) {
		c.enableTaskTools = true
	})
}

// WithPlanTools 启用 Plan Mode 工具（EnterPlanMode/ExitPlanMode）。
// 默认不启用。CLI 应用如需规划模式需显式添加此 Option。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithPlanTools(),
//	)
func WithPlanTools() Option {
	return optionFunc(func(c *appConfig) {
		c.enablePlanTools = true
	})
}

// WithAskTools 启用 AskUser 工具。
// 默认不启用。CLI/TUI 应用如需与用户交互确认需显式添加此 Option。
// 也可通过 InteractKit() 手动注册。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithAskTools(),
//	)
func WithAskTools() Option {
	return optionFunc(func(c *appConfig) {
		c.enableAskTools = true
	})
}

// WithBgTaskTools 启用后台任务工具（TaskStop/TaskOutput）。
// 默认不启用。CLI 应用如需后台任务管理需显式添加此 Option。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithBgTaskTools(),
//	)
func WithBgTaskTools() Option {
	return optionFunc(func(c *appConfig) {
		c.enableBgTaskTools = true
	})
}

// WithIssueTools 启用问题记录工具（IssueReport/IssueResolve）。
// 默认不启用。面向测试驱动场景：agent 边测边记缺陷（与 task 同存储，
// metadata.kind=issue 区分），修复后关闭、历史保留。
//
// 与 WithTaskTools 同时启用时复用同一个 store（含会话分区）；
// 单独启用时自建内存 store。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithTaskTools(),
//	    goagent.WithIssueTools(),
//	)
func WithIssueTools() Option {
	return optionFunc(func(c *appConfig) {
		c.enableIssueTools = true
	})
}

// WithLogger 注入库内日志（pipeline 运行轨迹、节点错误现场等）。
// 默认 slog.Default()——宿主可通过 slog.SetDefault 全局接管，或用本 Option
// 按 App 实例注入。库此前直写 stdlib log（stderr），与宿主日志体系不通。
//
// 示例：
//
//	import "log/slog"
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithLogger(slog.New(myHandler)),
//	)
func WithLogger(l *slog.Logger) Option {
	return optionFunc(func(c *appConfig) {
		c.logger = l
	})
}

// WithDebugMode 开启测试模式：loop 引擎的细节日志全部输出。
//
// 默认只打关键事件（每轮摘要、限流重试、后备切换、错误现场）；
// 测试模式下额外输出逐轮请求参数（消息数/工具数/max_tokens）、
// 工具调用开始/完成明细、节点启停耗时等中间信息——对齐
// design/BACKLOG.md「自迭代闭环」的信息暴露原则：测试模式的中间信息
// 应尽可能可获取。
//
// 日志级别全部走 Info/Warn/Error（不依赖 slog 的 Debug level），
// 宿主无需调整 handler 级别，开启即生效。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithDebugMode(), // 排查/测试时打开，生产关闭
//	)
func WithDebugMode() Option {
	return optionFunc(func(c *appConfig) {
		c.debug = true
	})
}

// WithSuspend 启用挂起/恢复：返回 SuspendGate，宿主持有它发起挂起
// （gate.Suspend()）、唤醒续跑（gate.Resume()）或终止（gate.Terminate()）。
//
// 三语义彻底分开（TODO 定稿）：
//   - 终止（已有）：POST /interrupt → ctx cancel → 循环退出；
//   - 挂起（本选项）：goroutine 挂起而非取消，状态活在内存，
//     审批到达/用户确认后唤醒从挂起点续跑；
//   - 恢复：挂起点继续未完成那步，不是从头重跑。
//
// 挂起机制复用 429 等待的地基（select 等 channel），服务秒级~分钟级
// 审批等待。进程重启场景配合 checkpoint（见 App.Checkpoint）使用。
//
// 示例：
//
//	gate := goagent.WithSuspend()  // 注意：作为 Option 传入 New() 时 gate 为 nil，
//	                               // 请用 app := goagent.New(...); gate := app.SuspendGate()
func WithSuspend() Option {
	return optionFunc(func(c *appConfig) {
		c.suspendGate = loop.NewSuspendGate()
	})
}

// WithSteering 启用运行中插话通道（双车道）。
//
// 启用后：
//   - hub.Steer(id, text)：向活跃 run 的 guide 车道插话，在工具批结束
//     边界进入模型上下文（不打断模型流）；无活跃 run 返回 ErrNotSteerable
//   - hub.Enqueue(id, text)：排队，run 结束后 RunSession 自动续跑
//   - HTTP /chat 在会话忙时自动改走插话；新增 POST /queue 排队端点
//
// 用法（hub 由 App 创建并接线，New 之后取回引用）：
//
//	app := goagent.New(..., goagent.WithSteering())
//	hub := app.Steering()
func WithSteering() Option {
	return optionFunc(func(c *appConfig) {
		c.steering = NewSteeringHub()
	})
}

// WithTranscriptSink 注册对话记录落地回调：每完成一个循环轮次（工具结果
// 已写回上下文）以及每次 run 结束时，以该会话当前的完整对话记录（含
// tool_use / tool_result / thinking；压缩不改写它，自动摘要以摘要记录的形式
// 追加在其中）调用 fn。
//
// 面向自管存储的宿主（RunWithHistory / RunWithSessionHistory）：下一轮
// 直接把最后一次收到的列表作为 history 传回，模型就能看到此前的工具调用
// 与结果，而不必从事件流重建、也不会丢失 run 中途被中断时已完成的轮次；
// 发生过自动摘要时，循环按摘要记录还原模型视图，不会再请求模型摘要一遍。
// fn 在 run 的 goroutine 内同步调用，应尽快返回；msgs 不得被修改。
func WithTranscriptSink(fn func(sessionID string, msgs []message.Message)) Option {
	return optionFunc(func(c *appConfig) {
		c.transcriptSink = fn
	})
}

// WithPostCompactReminder 注册压缩后重注入源（可多次调用，全部生效）。
//
// 压缩把旧轮次连同文件内容一起折叠成摘要，模型会「失忆」：再编辑
// 已读文件时凭摘要残句拼 old_string 失败率大增；宿主维护的关键工件
// （任务规范、最新报告）也随原文消失。注册的源在每次实际压缩完成后
// 被调用，返回的文本各自独立成 user 消息重新注入上下文。
//
// 库内已提供 builtin.NewReadStateRehydrater()（最近已读文件重水合）；
// 宿主固定资产（SPEC/报告等）用 compaction.ReminderSourceFunc 自定义。
func WithPostCompactReminder(rs compaction.ReminderSource) Option {
	return optionFunc(func(c *appConfig) {
		if rs != nil {
			c.postCompact = append(c.postCompact, rs)
		}
	})
}

// WithCodingPreset 启用软件工程 / 编码 Agent 预设：加载完整的编码提示词套件
// （identity / doing_tasks / actions / using_tools / tone_style / output_efficiency / reminder）
// 并自动注入宿主环境信息段。未启用时，App 默认使用极简的通用智能体提示词，不掺杂编程假设。
func WithCodingPreset() Option {
	return optionFunc(func(c *appConfig) {
		c.codingPrompt = true
	})
}

// WithEnvironmentInfo 显式开关 system prompt 中的 # Environment 段（平台/Shell/工作目录）。
// 未显式设置时自动判断：启用了 WithCodingPreset / WithGitContext、配置了会话工作目录、
// 或启用了本地内置工具时注入；纯对话 / 业务 API Agent 默认不注入本机 OS 与 Shell 信息。
func WithEnvironmentInfo(enabled bool) Option {
	return optionFunc(func(c *appConfig) {
		c.envInfo = &enabled
	})
}

// WithGitContext 启用开发环境上下文注入。
// 开启后会在 system prompt 中注入：
//   - 环境信息（平台、架构、Shell）
//   - Git 分支和文件变更状态
//
// 适用于代码开发场景，默认不启用（Web 应用等非开发场景无需开启）。
//
// 示例：
//
//	app := goagent.New(
//	    goagent.WithProvider(provider),
//	    goagent.WithGitContext(),
//	)
func WithGitContext() Option {
	return optionFunc(func(c *appConfig) {
		c.enableGitStatus = true
	})
}

// WithPromptDir 指定外部 prompt 目录。
// 启用后，所有 prompt 文件优先从此目录加载（如 dir/system-identity.prompt.md），
// 找不到则 fallback 到嵌入的默认值。
//
// 使用 prompts.ExportDefaults(dir) 可一键导出所有默认 prompt 到指定目录，
// 然后修改文件后通过此 Option 加载。
func WithPromptDir(dir string) Option {
	return optionFunc(func(c *appConfig) {
		c.promptDir = dir
	})
}

// WithStateDir 设置当前 App 实例在项目（工作）目录下存放运行状态的目录名，
// 默认回退 statedir.Name()（".yume"）。只作用于本 App 实例（不修改全局状态），
// 多 App 并存时互不污染。name 必须是单个路径段，不合法时 New 会 panic。
func WithStateDir(name string) Option {
	return optionFunc(func(c *appConfig) {
		if err := statedir.Validate(name); err != nil {
			panic("goagent: WithStateDir: " + err.Error())
		}
		c.stateDir = name
	})
}

// WithYoloPromptFile 指定 YOLO 分类器的 prompt 文件路径。未指定时依次使用
// 提示词目录（WithPromptDir）中的同名文件、嵌入的默认值。
func WithYoloPromptFile(path string) Option {
	return optionFunc(func(c *appConfig) {
		c.yoloPromptFile = path
	})
}

// WithYoloClassifier 开关 YOLO 分类器（默认开启，需要 provider）。分类器只在
// auto 模式（判定每个非只读调用）与 bypass 模式（只判定高风险调用）下被
// 调用，其他模式没有额外开销。关闭后，这两种模式中需要判定的调用改为询问
// 审批者，没有审批者则拒绝。
func WithYoloClassifier(enabled bool) Option {
	return optionFunc(func(c *appConfig) {
		c.yoloDisabled = !enabled
	})
}

// WithYoloClassifierModel 指定 YOLO 分类器使用的模型（同一个 provider 上的
// 模型 ID，如更快更便宜的小模型）。未指定时使用主 provider 当前的模型。
func WithYoloClassifierModel(model string) Option {
	return optionFunc(func(c *appConfig) {
		c.yoloModel = model
	})
}
