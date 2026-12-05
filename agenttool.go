package goagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Dream355873200/GoAgent/agent"
	"github.com/Dream355873200/GoAgent/bgtask"
	"github.com/Dream355873200/GoAgent/internal/loop"
	"github.com/Dream355873200/GoAgent/internal/safename"
	"github.com/Dream355873200/GoAgent/message"
	"github.com/Dream355873200/GoAgent/observer"
	"github.com/Dream355873200/GoAgent/permission"
	"github.com/Dream355873200/GoAgent/provider"
	"github.com/Dream355873200/GoAgent/schema"
)

// ---------------------------------------------------------------------------
// AgentDef 与子 Agent 工具转接头：把一整个隔离的 agent 循环包成普通工具（NamedTool / ToolDef）。
//
// 统一使用根包 NamedTool（InferTool 返回值）与 ToolNames（从 App 注册表按名选取），
// 调用方无需接触底层 agent.ToolDef 或编写反射桥接代码。
//
// 两个入口：
//   - NewAgentTool(def AgentDef) NamedTool         —— 独立构造（需填 def.Provider 与 def.Tools）
//   - (a *App) AgentTool(def AgentDef) (ToolDef, error) —— 绑定 App（动态 Provider、支持 ToolNames 与后台运行）
//   - WithSubAgents(defs ...AgentDef)              —— 构造 App 时批量注册为 Agent_<name>
// ---------------------------------------------------------------------------

// AgentDef 定义一个可包装为工具的子 Agent。
type AgentDef struct {
	// Name 是子 agent 的名称（同时作为 NewAgentTool 的默认工具名，WithSubAgents 注册为 Agent_<Name>）。
	Name string
	// Description 是展示给主模型的能力描述，用于决定何时委派任务。
	Description string
	// SystemPrompt 是子 agent 的系统提示词。
	SystemPrompt string
	// Tools 直接提供给子 agent 的工具列表（直接传 InferTool 返回的 NamedTool）。
	Tools []NamedTool
	// ToolNames 按名从 App 已注册工具表中选取的工具名（仅 App.AgentTool / WithSubAgents 生效）。
	ToolNames []string
	// MaxTurns 是子 agent 的最大轮次（<=0 默认 10）。
	MaxTurns int
	// Model 可选模型覆盖（空则使用 Provider 当前模型）。
	Model string
	// MaxTokens 可选单次响应输出上限（0 由 Provider 决定）。
	MaxTokens int
	// Provider 可选专属 Provider（为空时 App.AgentTool 使用 App 当前 Provider）。
	Provider provider.Provider
}

// AgentToolInput 是子 Agent 工具的输入 schema。
type AgentToolInput struct {
	// Task 是交给子 agent 的任务描述（会成为子 agent 的首条 user message）。
	Task string `json:"task" desc:"交给此 agent 的完整任务描述（背景+目标+产出要求），它是子 agent 看到的唯一输入" required:"true"`
	// Background 为 true 时后台运行：立即返回 task_id，完成后自动通知。
	Background bool `json:"run_in_background,omitempty" desc:"设为 true 在后台运行：立即返回 task_id，你可以继续其他工作，完成后会自动收到通知（也可用 TaskOutput 查看、TaskStop 终止）。仅当你确实有可并行推进的工作时使用"`
}

// NewAgentTool 把一个 AgentDef 独立包装成 NamedTool，可直接传给 app.UseTools /
// PipelineAgentDef.Tools / WithNamedTools。
// 每次工具调用 = 一次完整的隔离 agent 运行（独立历史，跑完即弃）。
// 工具列表直接接收 InferTool 返回的 NamedTool；需动态跟随 App.Provider 或按 ToolNames
// 从 App 注册表取工具时请使用 App.AgentTool。
func NewAgentTool(def AgentDef) NamedTool {
	ad := buildAgentDefinition(def, nil, false)
	return NamedTool{
		Name: def.Name,
		Def:  agentToolDef(ad, func() provider.Provider { return def.Provider }, nil, nil),
	}
}

// AgentTool 把 AgentDef 包装为绑定当前 App 的 ToolDef：
//   - Provider 默认跟随 App 当前 Provider（SetProvider 后立即生效，def.Provider 非空优先）
//   - 同时支持 def.Tools（直接传 NamedTool）与 def.ToolNames（从 App 注册表按名解析，缺失即报错）
//   - 启用 WithBgTaskTools 时自动支持 run_in_background 后台运行
func (a *App) AgentTool(def AgentDef) (ToolDef, error) {
	a.mu.RLock()
	skipValidation := a.config.skipInputValidation
	resolved, err := a.resolveAgentToolsLocked(def.ToolNames, skipValidation)
	a.mu.RUnlock()
	if err != nil {
		return ToolDef{}, err
	}
	ad := buildAgentDefinition(def, resolved, skipValidation)
	traceFn := func(ctx Context) string {
		a.mu.RLock()
		cfg := a.config
		a.mu.RUnlock()
		return cfg.resolveSubAgentTraceDir(ctx)
	}
	return agentToolDef(ad, a.Provider, a.BgTasks, traceFn), nil
}

func buildAgentDefinition(def AgentDef, fromApp []agent.ToolDef, skipValidation bool) agent.Definition {
	tools := make([]agent.ToolDef, 0, len(fromApp)+len(def.Tools))
	tools = append(tools, fromApp...)
	for _, nt := range def.Tools {
		tools = append(tools, namedToolToAgentTool(nt.Name, nt.Def, nil, skipValidation))
	}
	return agent.Definition{
		Name:         def.Name,
		Description:  def.Description,
		SystemPrompt: def.SystemPrompt,
		Tools:        tools,
		MaxTurns:     def.MaxTurns,
		Model:        def.Model,
		MaxTokens:    def.MaxTokens,
		Provider:     def.Provider,
	}
}

func (a *App) resolveAgentToolsLocked(names []string, skipValidation bool) ([]agent.ToolDef, error) {
	if len(names) == 0 {
		return nil, nil
	}
	out := make([]agent.ToolDef, 0, len(names))
	for _, name := range names {
		rt, ok := a.tools[name]
		if !ok {
			return nil, fmt.Errorf("goagent: 工具 %q 未注册", name)
		}
		out = append(out, namedToolToAgentTool(name, rt.def, rt.inputSchema, skipValidation))
	}
	return out, nil
}

// namedToolToAgentTool 统一把根包 ToolDef 转为底层 agent.ToolDef，
// 完整保留 InputSchema、入参校验、Permission、Effect、MaxResultSizeChars 与 Strict。
func namedToolToAgentTool(name string, def ToolDef, precomputedSchema any, skipValidation bool) agent.ToolDef {
	if precomputedSchema == nil {
		precomputedSchema = inputSchemaOf(def)
	}
	var validateMap map[string]any
	if !skipValidation {
		validateMap = schema.AsMap(precomputedSchema)
	}
	toolName := name
	d := def
	return agent.ToolDef{
		Name:               name,
		Description:        d.Description,
		InputSchema:        precomputedSchema,
		Permission:         permission.Level(d.Permission),
		Class:              d.Effect,
		MaxResultSizeChars: d.MaxResultSizeChars,
		InterruptBehavior:  d.InterruptMode,
		Strict:             d.Strict,
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			if validateMap != nil {
				if err := schema.Validate(validateMap, input); err != nil {
					return "", fmt.Errorf("工具 %q 的参数不符合其入参 schema，未执行：\n%v", toolName, err)
				}
			}
			return d.call(ctx, input)
		},
	}
}

func agentToolDef(def agent.Definition, resolve func() provider.Provider, bgMgr func() *bgtask.Manager, traceFn func(Context) string) ToolDef {
	desc := fmt.Sprintf("启动专属 agent「%s」执行任务并返回其结论。%s\n"+
		"该 agent 拥有独立的工具集和多轮推理循环——适合需要多步检索/分析的领域任务；"+
		"返回值是它的最终结论（推理过程不回传，不占用你的上下文）。",
		def.Name, def.Description)
	if bgMgr != nil {
		desc += "\n互不依赖的多个任务可在同一轮并行发起多次调用；需要边等边做其他事时用 run_in_background。"
	}
	return ToolDef{
		Description: desc,
		Input:       AgentToolInput{},
		Permission:  Normal,
		Effect:      EffectParallel,
		Execute: func(ctx Context, in AgentToolInput) (string, error) {
			if in.Task == "" {
				return "", fmt.Errorf("task 不能为空")
			}
			sctx, err := enterSubRun(ctx, fmt.Sprintf("agent「%s」", def.Name))
			if err != nil {
				return "", err
			}
			ctx.Context = sctx
			run := def
			if ctx.WorkDir != "" {
				// 子 agent 的工具随 ctx 扎根会话工作目录，提示词同步告知
				run.SystemPrompt += "\n\n# 环境\n工作目录: " + ctx.WorkDir + "（工具中的相对路径以此为基准）"
			}
			toolUseID := observer.ToolCallIDFromContext(ctx)
			agentID := toolUseID
			if agentID == "" {
				agentID = newRequestID("agent")
			}
			var mgr *bgtask.Manager
			if bgMgr != nil {
				mgr = bgMgr()
			}
			if in.Background {
				if mgr == nil {
					return "", fmt.Errorf("后台运行未启用（宿主未开启后台任务），请去掉 run_in_background 直接运行")
				}
				return startBackgroundAgent(ctx, mgr, run, resolve(), in.Task, toolUseID, agentID)
			}

			// 子代理的 ctx 可被单独取消（InterruptAgent）：父运行不受影响，收到
			// 错误结果后继续。在会话运行之中时登记到子代理表，并带上自己的插话车道。
			subCtx, cancel := context.WithCancelCause(ctx.Context)
			defer cancel(nil)
			rt := sessionRuntimeFrom(ctx)
			path := agentID
			if rt != nil {
				handle, err := rt.agents.start(agentID, agentIDFrom(ctx), def.Name, false, func(reason string) {
					cancel(&agentInterrupt{reason: reason})
				})
				if err != nil {
					return "", err
				}
				path = handle.info.Path
				subCtx = loop.WithChildSteering(withAgentID(subCtx, agentID), handle.lane)
			}
			finish := func(status, detail, result string, res *agent.RunResult) {
				if rt == nil {
					return
				}
				var msgs []message.Message
				if res != nil {
					msgs = res.Messages
				}
				rt.agents.finish(agentID, status, detail, result, msgs)
			}

			progress := newAgentProgress(ctx, toolUseID, def.Name, path)
			if rt != nil {
				progress.onUpdate = func(p agent.Progress) { rt.agents.progress(agentID, p.Activity, p.ToolUses, p.Tokens) }
			}
			runner := agent.NewRunner(resolve()).OnProgress(progress.update).OnEvent(subAgentTracer(traceFn, ctx, toolUseID))
			if rt != nil && rt.agents.fullStream() {
				runner.ForwardTo(path)
			}
			result, err := runner.Run(subCtx, run, in.Task)
			if err != nil {
				var ai *agentInterrupt
				if errors.As(context.Cause(subCtx), &ai) && ctx.Err() == nil {
					progress.finish(AgentCancelled, ai.reason)
					finish(AgentCancelled, ai.reason, "", nil)
					return "", errors.New(interruptedAgentText(def.Name, ai.reason))
				}
				progress.finish(AgentFailed, err.Error())
				finish(AgentFailed, err.Error(), "", nil)
				return "", fmt.Errorf("agent「%s」执行失败: %w", def.Name, err)
			}
			progress.finish(AgentDone, "")
			finish(AgentDone, "", result.FinalText, result)
			return fmt.Sprintf("%s\n\n--- agent「%s」: %d 轮, %d+%d tokens ---",
				result.FinalText, def.Name, result.TurnCount,
				result.Usage.InputTokens, result.Usage.OutputTokens), nil
		},
	}
}

// startBackgroundAgent 在后台启动子 agent 并立即返回。任务脱离本次 run：
// 保留会话值（工作目录等）但不随本轮中断取消，只响应 TaskStop 与
// InterruptAgent；进度仍经本轮事件流推送直到本轮结束，之后只写入任务输出
// 文件。终态由 bgtask 的 OnTaskDone 回注会话。
func startBackgroundAgent(ctx Context, mgr *bgtask.Manager, def agent.Definition, prov provider.Provider, task, toolUseID, agentID string) (string, error) {
	runCtx, stop := context.WithCancelCause(context.WithoutCancel(ctx.Context))
	rt := sessionRuntimeFrom(ctx)
	path := agentID
	// 用原子指针保存 taskID，避免 rt.agents.start 注册的 cancel 闭包在
	// RegisterAgent 返回前被并发触发导致数据竞态。
	var taskIDPtr atomic.Pointer[string]
	if rt != nil {
		handle, err := rt.agents.start(agentID, agentIDFrom(ctx), def.Name, true, func(reason string) {
			stop(&agentInterrupt{reason: reason})
			if p := taskIDPtr.Load(); p != nil && *p != "" {
				_ = mgr.Kill(*p)
			}
		})
		if err != nil {
			stop(nil)
			return "", err
		}
		path = handle.info.Path
		runCtx = loop.WithChildSteering(withAgentID(runCtx, agentID), handle.lane)
	}
	taskID, taskCtx, cancel := mgr.RegisterAgent(ctx.SessionID, def.Name, task, def.Name, def.Model, toolUseID)
	taskIDPtr.Store(&taskID)
	// 若在 RegisterAgent 之前就已被 InterruptAgent 取消，立即同步终止后台任务。
	if runCtx.Err() != nil {
		_ = mgr.Kill(taskID)
	}
	context.AfterFunc(taskCtx, func() { stop(nil) })
	if rt != nil {
		rt.agents.setTask(agentID, taskID)
	}

	progress := newAgentProgress(runCtx, toolUseID, def.Name, path)
	progress.onUpdate = func(p agent.Progress) {
		mgr.UpdateProgress(taskID, p.ToolUses, p.Tokens)
		if p.Activity != "" {
			_ = mgr.AppendOutput(taskID, p.Activity+"\n")
		}
		if rt != nil {
			rt.agents.progress(agentID, p.Activity, p.ToolUses, p.Tokens)
		}
	}
	go func() {
		defer cancel()
		defer stop(nil)
		runner := agent.NewRunner(prov).OnProgress(progress.update)
		if rt != nil && rt.agents.fullStream() {
			runner.ForwardTo(path)
		}
		result, err := runner.Run(runCtx, def, task)
		if err != nil {
			status := AgentFailed
			var ai *agentInterrupt
			if errors.As(context.Cause(runCtx), &ai) || taskCtx.Err() != nil {
				status = AgentCancelled
			}
			progress.finish(status, err.Error())
			mgr.Fail(taskID, err)
			if rt != nil {
				rt.agents.finish(agentID, status, err.Error(), "", nil)
			}
			return
		}
		progress.finish(AgentDone, "")
		_ = mgr.AppendOutput(taskID, "\n"+result.FinalText+"\n")
		mgr.Complete(taskID, result.FinalText, result.Messages)
		if rt != nil {
			rt.agents.finish(agentID, AgentDone, "", result.FinalText, result.Messages)
		}
	}()
	return fmt.Sprintf("agent「%s」已在后台启动（task_id=%s，agent_id=%s）。完成后会自动通知你；"+
		"期间可继续其他工作，需要时用 TaskOutput 查看进度、agent_send 补充指示、TaskStop 终止。不要轮询等待。", def.Name, taskID, agentID), nil
}

// agentProgress 把 Runner 进度转成 subagent_progress 事件（经所属 run 的
// 事件流下发，按 tool_use ID 关联到调用卡片）。
type agentProgress struct {
	ctx            context.Context
	id, name, path string
	last           agent.Progress
	mu             sync.Mutex
	onUpdate       func(agent.Progress)
}

func newAgentProgress(ctx context.Context, toolUseID, name, path string) *agentProgress {
	return &agentProgress{ctx: ctx, id: toolUseID, name: name, path: path}
}

func (p *agentProgress) update(pr agent.Progress) {
	p.mu.Lock()
	p.last = pr
	p.mu.Unlock()
	if p.onUpdate != nil {
		p.onUpdate(pr)
	}
	p.emit("running", pr)
}

func (p *agentProgress) finish(status, errText string) {
	p.mu.Lock()
	pr := p.last
	p.mu.Unlock()
	pr.Activity = errText
	p.emit(status, pr)
}

func (p *agentProgress) emit(status string, pr agent.Progress) {
	if p.id == "" {
		return
	}
	loop.EmitFromTool(p.ctx, loop.Event{
		Type:          loop.EvtSubAgentProgress,
		ToolUseID:     p.id,
		AgentID:       p.id,
		AgentDesc:     p.name,
		AgentStatus:   status,
		AgentActivity: pr.Activity,
		AgentToolUses: pr.ToolUses,
		AgentTokens:   pr.Tokens,
		AgentPath:     p.path,
	})
}

// ToolPermission 返回已注册工具的权限级别；未注册返回 false。
func (a *App) ToolPermission(name string) (Permission, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	rt, ok := a.tools[name]
	if !ok {
		return 0, false
	}
	return rt.def.Permission, true
}

// Provider 返回 App 当前使用的 LLM provider（SetProvider 后为新值）。
func (a *App) Provider() provider.Provider {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.provider
}

// subAgentTracer 把子代理细粒度事件追加为 JSONL 轨迹（宿主配置了
// TraceDir 才生效；<dir>/<toolUseID>.jsonl，供只读时间线渲染）。
func subAgentTracer(traceFn func(Context) string, ctx Context, toolUseID string) func(agent.AgentEvent) {
	if traceFn == nil {
		return nil
	}
	dir := traceFn(ctx)
	if dir == "" || toolUseID == "" {
		return nil
	}
	if err := safename.Check("tool_use_id", toolUseID); err != nil {
		return nil
	}
	path := filepath.Join(dir, toolUseID+".jsonl")
	var mu sync.Mutex
	var made bool
	return func(ev agent.AgentEvent) {
		line, err := json.Marshal(struct {
			Timestamp int64 `json:"ts"`
			agent.AgentEvent
		}{time.Now().UnixMilli(), ev})
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if !made {
			_ = os.MkdirAll(dir, 0o755)
			made = true
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
	}
}
