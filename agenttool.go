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
// AgentTool 转接头：把一整个 agent 循环包成一个普通工具（ToolDef）。
//
// 与 SubAgent（WithSubAgents）是同一机制的两个朝向：
//   - SubAgent 是**运行时委派行为**——LLM 在对话中自主决定叫哪个子 agent
//     （WithSubAgents 注册成 Agent_<name> 工具，调不调由模型现场判断）
//   - AgentTool 是**构造时组合零件**——开发者写代码时把某个 agent 钉死成
//     一个固定名字的工具，可进 app.Tool() 注册表、pipeline 节点工具集、
//     动态 Pipeline 的按名解析工具箱、路由表等一切 ToolDef 能出现的位置
//
// 典型用途：领域助手模式——主 agent 对话里挂一个「项目助手」工具，内部
// 是带独立工具集的多轮 agent 循环（如 RAG 检索 + 领域查询），跑完只把
// 最终文本回传主对话，主 agent 上下文不被检索过程撑爆。
//
// 执行复用 agent.Runner（与 SubAgent 同一条路径）：独立消息历史、独立
// SystemPrompt、独立工具集、MaxTurns 上限。
// ---------------------------------------------------------------------------

// AgentToolInput 是 AgentTool 的输入 schema。
type AgentToolInput struct {
	// Task 是交给子 agent 的任务描述（会成为子 agent 的首条 user message）。
	Task string `json:"task" desc:"交给此 agent 的完整任务描述（背景+目标+产出要求），它是子 agent 看到的唯一输入" required:"true"`
	// Background 为 true 时后台运行：立即返回 task_id，完成后自动通知。
	Background bool `json:"run_in_background,omitempty" desc:"设为 true 在后台运行：立即返回 task_id，你可以继续其他工作，完成后会自动收到通知（也可用 TaskOutput 查看、TaskStop 终止）。仅当你确实有可并行推进的工作时使用"`
}

// AgentToolOf 把一个 agent.Definition 包装成 ToolDef。
// 每次工具调用 = 一次完整的隔离 agent 运行（独立历史，跑完即弃）。
//
// prov 是子 agent 的 LLM provider（def.Provider 非空时以它为准）；两者
// 都为空则调用时报错。需要跟随 App 运行时切换的 provider、或需要后台
// 运行（run_in_background）时用 App.AgentTool。
//
// 示例：
//
//	app.Tool("project_assistant", goagent.AgentToolOf(
//	    agent.Definition{
//	        Name:         "project_assistant",
//	        Description:  "回答漫剧项目的设定与进度问题",
//	        SystemPrompt: "你是项目资料助手…",
//	        Tools:        []agent.ToolDef{…},   // 检索世界观/角色/分镜
//	        MaxTurns:     8,
//	    },
//	    prov,
//	))
func AgentToolOf(def agent.Definition, prov provider.Provider) ToolDef {
	return agentToolDef(def, func() provider.Provider { return prov }, nil, nil)
}

// AgentTool 同 AgentToolOf，但 provider 在每次调用时取 App 当前的
// provider（SetProvider 切换后立即生效）。def.Provider 非空时以它为准。
// 启用 WithBgTaskTools 时支持 run_in_background。
//
// 子 agent 的工具通常取自 App 已注册的工具（见 AgentTools）：
//
//	tools, err := app.AgentTools("Read", "Glob", "Grep")
//	app.Tool("Agent_explore", app.AgentTool(agent.Definition{
//	    Name: "explore", Description: "只读探索代码库", SystemPrompt: "…",
//	    Tools: tools, MaxTurns: 20,
//	}))
func (a *App) AgentTool(def agent.Definition) ToolDef {
	traceFn := func(ctx Context) string {
		a.mu.RLock()
		cfg := a.config
		a.mu.RUnlock()
		return cfg.resolveSubAgentTraceDir(ctx)
	}
	return agentToolDef(def, a.Provider, a.BgTasks, traceFn)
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
		Concurrent:  true,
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
	runner := agent.NewRunner(prov).OnProgress(progress.update)
	if rt != nil && rt.agents.fullStream() {
		runner.ForwardTo(path)
	}
	go func() {
		defer cancel()
		defer stop(nil)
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

// NamedAgentTool 是 AgentToolOf 的 NamedTool 形态（UseTools/ToolKit/节点
// Tools 字段直接吃这个）。
func NamedAgentTool(name string, def agent.Definition, prov provider.Provider) NamedTool {
	return NamedTool{Name: name, Def: AgentToolOf(def, prov)}
}

// AgentTools 把 App 已注册的工具按名转成子 agent 工具（agent.ToolDef），
// 描述、入参 schema、权限级别与并发声明与注册时一致。任一名字未注册即返回
// 错误。
//
// 子 agent 在某次 agent 运行之中被调用时，这些工具的每次调用都先校验入参，
// 再过该运行的检查链（plan 模式、中间件、hooks、权限门），按工具声明的
// 权限级别检查——与主 agent 直接调用同一工具时一致（见 agent.Runner.Run）。
// 不经 agent.Runner、直接调用 Execute 时只做入参校验。
func (a *App) AgentTools(names ...string) ([]agent.ToolDef, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]agent.ToolDef, 0, len(names))
	for _, name := range names {
		rt, ok := a.tools[name]
		if !ok {
			return nil, fmt.Errorf("goagent: 工具 %q 未注册", name)
		}
		def := rt.def
		var inputSchema map[string]any
		if !a.config.skipInputValidation {
			inputSchema = schema.AsMap(rt.inputSchema)
		}
		toolName := name
			serial := !def.Concurrent
			if def.Effect != EffectDefault {
				serial = def.Effect == EffectExclusive
			}
			out = append(out, agent.ToolDef{
				Name:        name,
				Description: def.Description,
				InputSchema: rt.inputSchema,
				Permission:  permission.Level(def.Permission),
				Serial:      serial,
			Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
				if inputSchema != nil {
					if err := schema.Validate(inputSchema, input); err != nil {
						return "", fmt.Errorf("工具 %q 的参数不符合其入参 schema，未执行：\n%v", toolName, err)
					}
				}
				return def.call(ctx, input)
			},
		})
	}
	return out, nil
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
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil
	}
	path := filepath.Join(dir, safename.Sanitize(toolUseID)+".jsonl")
	var mu sync.Mutex
	return func(ev agent.AgentEvent) {
		b, err := json.Marshal(map[string]any{
			"ts": time.Now().UnixMilli(), "type": ev.Type, "text": ev.Text,
			"tool": ev.Tool, "input": ev.Input, "result": ev.Result,
		})
		if err != nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		_, _ = f.Write(append(b, '\n'))
	}
}
