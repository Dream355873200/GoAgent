// issue.go 问题记录工具：测试/开发过程中发现缺陷时记录下来，
// 修复后关闭——与 Task 系统同存储（metadata.kind=issue 区分），
// 天然继承会话隔离、落盘、闲置回收。
//
// 语义对齐 Claude Code 的「发现问题 → 记录 → 修复 → 勾掉」工作流：
// AI 在测试过程中发现 bug（tap 后白屏、断言失败、logcat 有 crash），
// 调 IssueReport 记录；修完调 IssueResolve 关闭。前端「问题」页签
// 与 analyze 静态问题合并展示。
package builtin

import (
	"fmt"
	"strings"

	"github.com/Dream355873200/GoAgent"
	"github.com/Dream355873200/GoAgent/task"
)

// issueKind metadata 键值：task 的 kind 元数据标为 issue（前端区分展示）。
const issueKind = "issue"

type issueReportInput struct {
	Title string `json:"title" desc:"问题简述（一句话概括缺陷或异常）" required:"true"`
	// Severity 严重度：error=功能不可用/崩溃；warning=功能可用但有缺陷；info=体验或改进建议
	Severity string `json:"severity" desc:"严重度" enum:"error,warning,info" required:"true"`
	// Detail 复现步骤、上下文与诊断证据
	Detail string `json:"detail,omitempty" desc:"复现步骤、现象与诊断证据"`
	// Evidence 关联的证据文件路径（逗号分隔多个）
	Evidence string `json:"evidence,omitempty" desc:"关联证据文件路径（逗号分隔，如日志、截图或报告路径）"`
}

// IssueReportTool 报告一个问题（测试、巡检或执行过程中发现缺陷时使用）。
func IssueReportTool(store task.StoreInterface) goagent.ToolDef {
	return goagent.ToolDef{
		Description: "记录执行或验证过程中发现的缺陷/问题，修复后使用 IssueResolve 关闭。" +
			"跨多轮的工作项用 TaskCreate，具体缺陷与异常记录用本工具。",
		Input:      issueReportInput{},
		Permission: goagent.ReadOnly,
		Effect:     goagent.EffectParallel,
		Execute: func(ctx goagent.Context, in issueReportInput) (string, error) {
			sev := strings.ToLower(in.Severity)
			switch sev {
			case "error", "warning", "info":
			default:
				return "", fmt.Errorf("severity 必须是 error/warning/info")
			}
			meta := map[string]any{issueKind: sev}
			if in.Evidence != "" {
				meta["evidence"] = in.Evidence
			}
			t := storeFor(ctx, store).Create(in.Title, in.Detail, "修复问题："+in.Title, meta)
			return fmt.Sprintf("已记录问题 #%s [%s]: %s（修复后调用 IssueResolve 关闭）", t.ID, sev, in.Title), nil
		},
	}
}

type issueResolveInput struct {
	// IssueID 问题任务 ID
	IssueID string `json:"issueId" desc:"问题 ID（IssueReport 返回的编号）" required:"true"`
	// Resolution 修复说明（怎么修的）
	Resolution string `json:"resolution,omitempty" desc:"修复说明（做了什么改动）"`
}

// IssueResolveTool 关闭一个已修复的问题。
func IssueResolveTool(store task.StoreInterface) goagent.ToolDef {
	return goagent.ToolDef{
		Description: "将 IssueReport 记录的问题标记为已解决。在修复完成并验证通过后调用，保留可追溯的解决记录。",
		Input:       issueResolveInput{},
		Permission:  goagent.ReadOnly,
		Effect:      goagent.EffectParallel,
		Execute: func(ctx goagent.Context, in issueResolveInput) (string, error) {
			s := storeFor(ctx, store)
			t := s.Get(in.IssueID)
			if t == nil {
				return "", fmt.Errorf("问题 #%s 不存在", in.IssueID)
			}
			if t.Status != task.StatusPending && t.Status != task.StatusInProgress {
				return "", fmt.Errorf("问题 #%s 状态是 %s，无需关闭", in.IssueID, t.Status)
			}
			// 修复说明追加进描述（历史可查）
			patch := task.UpdatePatch{Status: task.StatusCompleted}
			if in.Resolution != "" {
				patch.Description = t.Description + "\n[修复] " + in.Resolution
			}
			if _, err := s.Update(in.IssueID, patch); err != nil {
				return "", err
			}
			return fmt.Sprintf("问题 #%s 已关闭: %s", in.IssueID, t.Subject), nil
		},
	}
}
