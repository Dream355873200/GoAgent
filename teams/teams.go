// Package teams 实现多 agent 团队协作运行时（GoAgent Teams L1）。
//
// 模型：leader（队长）+ members（成员）。leader 的工具面板里，每个成员
// 注入为一个 assign 工具（并发安全）——leader 发起调用即把任务分派给该
// 成员；成员是轻量 loop（角色卡 + 工具子集 + 微/自动压缩），其
// thinking/tool/progress 事件经 EmitFromTool 以 subagent_progress 透出
//（前端实时可见），最终产出作为 tool 结果交回 leader，由 leader 汇总后
// 向用户报告。
//
// 与 pipeline 的分工（见 YCode docs/pipeline-teams-plan.md 判据）：
// pipeline 承载同构数据项的变换流（map/reduce）；teams 承载需要探索决策、
// 成员间协作的目标导向任务。两者可嵌套：team lead 对同构子任务建 pipeline。
//
// L1 边界：成员按分派同步执行（无自主循环）、无成员间点对点通信、
// 无跨 run 常驻记忆。这些是 L2/L3 的内容。
package teams

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/Dream355873200/GoAgent/agent"
	"github.com/Dream355873200/GoAgent/executor"
	"github.com/Dream355873200/GoAgent/internal/loop"
	"github.com/Dream355873200/GoAgent/permission"
	"github.com/Dream355873200/GoAgent/provider"
)

// MemberRuntime 一个成员（leader 或 member）的可运行描述。
type MemberRuntime struct {
	// Name 成员唯一标识（leader 固定为 "leader"；成员限 [a-z][a-z0-9_]{0,31}）。
	Name string
	// Role 角色卡：身份/职责/输出规范（作为成员 system prompt）。
	Role string
	// Tools 成员可用工具（宿主从注册表解析后的运行条目）。
	Tools []loop.ToolEntry
	// MaxTurns 单任务最大轮次（默认 40）。
	MaxTurns int
	// Provider 必填（宿主按成员/团队填充）。
	Provider provider.Provider
}

// Event 团队事件（带成员归属，宿主透出到 UI）。
type Event struct {
	Member   string
	Type     string // thinking / tool / progress / error
	Text     string
	ToolName string
}

// Config 团队运行配置。
type Config struct {
	Leader  MemberRuntime
	Members []MemberRuntime
	// SharedContext 团队共享背景（注入 leader 与所有成员 prompt）。
	SharedContext string
	// OnEvent 团队事件回调（成员归属的事件流）。
	OnEvent func(Event)
}

var memberNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// Run 运行团队：leader 以 task 为主任务启动循环，通过分派工具驱动成员；
// leader 的最终文本即向用户的汇报。在某次 agent 运行之中调用时（ctx 来自
// 该运行的工具执行），队长与成员的循环继承该运行的作用域（见
// loop.NewChild）：每次工具调用按工具声明的权限级别过同一条检查链，观测
// 数据归属同一会话。
func Run(ctx context.Context, cfg Config, task string) (string, error) {
	if err := validate(cfg); err != nil {
		return "", err
	}

	// leader 工具 = 声明工具 + 每成员一个分派工具（并发安全：一轮可同时
	// 分派多个成员，成员互不阻塞地并行执行）。
	leaderTools := make([]loop.ToolEntry, 0, len(cfg.Leader.Tools)+len(cfg.Members))
	leaderTools = append(leaderTools, cfg.Leader.Tools...)
	for _, m := range cfg.Members {
		member := m
		leaderTools = append(leaderTools, loop.ToolEntry{
			Name:        "assign_" + m.Name,
			Description: fmt.Sprintf("把任务分派给成员 %s（职责：%s）。任务说明必须自包含：目标、上下文、产出格式。成员完成后其产出作为本工具结果返回。", m.Name, firstLine(m.Role)),
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"task": map[string]any{"type": "string", "description": "分派给成员的任务说明（自包含）"},
				},
				"required": []string{"task"},
			},
			// 分派本身没有副作用；成员的每次工具调用各自过检查链。
			Permission: permission.LevelReadOnly,
			Class:      executor.ClassParallel,
			ExecuteFn: func(mctx context.Context, input json.RawMessage) (string, error) {
				var args struct {
					Task string `json:"task"`
				}
				if err := json.Unmarshal(input, &args); err != nil {
					return "", fmt.Errorf("分派参数解析失败: %w", err)
				}
				return runMember(mctx, cfg, member, args.Task)
			},
		})
	}

	leader := cfg.Leader
	leader.Tools = leaderTools
	return runViaRunner(ctx, cfg, leader, "队长", task)
}

// runMember 通过统一的 agent.Runner 运行单个成员（角色卡 + 共享背景 + 微/自动压缩），
// 与子代理共享同一套执行引擎、panic 恢复与截断续写逻辑。
func runMember(ctx context.Context, cfg Config, member MemberRuntime, task string) (string, error) {
	if strings.TrimSpace(task) == "" {
		return "", fmt.Errorf("任务说明不能为空")
	}
	return runViaRunner(ctx, cfg, member, "成员 "+member.Name+" ", task)
}

func runViaRunner(ctx context.Context, cfg Config, m MemberRuntime, label, task string) (string, error) {
	prov, maxTurns := resolve(m)
	sys := m.Role
	if cfg.SharedContext != "" {
		sys += "\n\n[团队共享背景]\n" + cfg.SharedContext
	}
	tools := make([]agent.ToolDef, 0, len(m.Tools))
	for _, t := range m.Tools {
		tools = append(tools, agent.ToolDef{
			Name:               t.Name,
			Description:        t.Description,
			InputSchema:        t.InputSchema,
			Permission:         t.Permission,
			Class:              t.Class,
			MaxResultSizeChars: t.MaxResultSizeChars,
			InterruptBehavior:  t.InterruptBehavior,
			Strict:             t.Strict,
			Execute:            t.ExecuteFn,
		})
	}
	def := agent.Definition{
		Name:         m.Name,
		SystemPrompt: sys,
		Tools:        tools,
		MaxTurns:     maxTurns,
		Provider:     prov,
	}
	runner := agent.NewRunner(prov).OnEvent(func(ev agent.AgentEvent) {
		switch ev.Type {
		case "text":
			notify(cfg, m.Name, "text", ev.Text)
		case "thinking":
			notify(cfg, m.Name, "thinking", ev.Text)
		case "tool_start":
			notify(cfg, m.Name, "tool", ev.Tool)
		case "tool_done":
			notify(cfg, m.Name, "tool_done", ev.Result)
		case "error":
			notify(cfg, m.Name, "error", ev.Text)
		}
	})
	res, err := runner.Run(ctx, def, task)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if res != nil && strings.TrimSpace(res.FinalText) != "" {
			return res.FinalText, nil
		}
		return "", fmt.Errorf("%s执行失败: %w", label, err)
	}
	return res.FinalText, nil
}

// notify 团队事件透出（OnEvent 回调 + 主对话流 subagent_progress 双通道）。
func notify(cfg Config, member, typ, text string) {
	if cfg.OnEvent != nil {
		cfg.OnEvent(Event{Member: member, Type: typ, Text: text})
	}
}

func resolve(m MemberRuntime) (provider.Provider, int) {
	prov := m.Provider
	maxTurns := m.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 40
	}
	return prov, maxTurns
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func validate(cfg Config) error {
	if strings.TrimSpace(cfg.Leader.Role) == "" {
		return fmt.Errorf("队长缺少角色定义")
	}
	if cfg.Leader.Provider == nil {
		return fmt.Errorf("队长缺少 provider")
	}
	seen := map[string]bool{"leader": true}
	for i, m := range cfg.Members {
		if !memberNameRe.MatchString(m.Name) {
			return fmt.Errorf("成员 %d 名字 %q 不合法（限 [a-z][a-z0-9_]，≤32 字符）", i, m.Name)
		}
		if seen[m.Name] {
			return fmt.Errorf("成员名 %q 重复", m.Name)
		}
		seen[m.Name] = true
		if strings.TrimSpace(m.Role) == "" {
			return fmt.Errorf("成员 %s 缺少角色定义", m.Name)
		}
		if m.Provider == nil {
			return fmt.Errorf("成员 %s 缺少 provider", m.Name)
		}
	}
	return nil
}
