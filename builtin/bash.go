package builtin

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/Dream355873200/GoAgent"
)

// BashInput 是 Bash 工具的输入。
type BashInput struct {
	Command     string `json:"command" desc:"要执行的 shell 命令" required:"true"`
	Description string `json:"description,omitempty" desc:"命令的简短描述"`
	Timeout     int    `json:"timeout,omitempty" desc:"超时时间（毫秒），默认 120000（2分钟）"`
}

// BashTool 返回 shell 命令执行工具定义。
func BashTool() goagent.ToolDef {
	return goagent.ToolDef{
		Description: "执行 shell 命令并返回输出。支持 timeout 和工作目录配置。" +
			"用于运行构建、测试、git 操作、文件管理等系统命令。" +
			"注意：优先用专用工具而不是 Bash 拼凑——找文件用 Glob/Grep（不是 dir/findstr）、" +
			"对比文件用专用对比工具、跑项目命令用项目专用工具。" +
			"Bash 是兜底手段，不是首选。",
		Input:              BashInput{},
		Permission:         goagent.Normal,
		MaxResultSizeChars: 50000,
		InterruptMode:      "block",
		Execute: func(ctx goagent.Context, in BashInput) (string, error) {
			return executeBash(ctx, in)
		},
	}
}

func executeBash(ctx context.Context, in BashInput) (string, error) {
	if in.Command == "" {
		return "", fmt.Errorf("command 不能为空")
	}

	// 设置超时。沙箱在场时策略 Timeout 是上限（min 语义）。
	timeoutMs := in.Timeout
	if timeoutMs <= 0 {
		timeoutMs = 120_000 // 默认 2 分钟。
	}
	if sb := sandboxOf(ctx); sb != nil {
		if capMs := int(sb.Policy().Timeout.Milliseconds()); capMs > 0 && capMs < timeoutMs {
			timeoutMs = capMs
		}
	}
	timeout := time.Duration(timeoutMs) * time.Millisecond

	childCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 根据平台选择 shell。
	shell := "bash"
	flag := "-c"
	if runtime.GOOS == "windows" {
		shell = "cmd"
		flag = "/c"
	}

	cmd := exec.CommandContext(childCtx, shell, flag, in.Command)
	// 工作目录优先级：沙箱 CommandDir > 会话工作目录（WithSessionWorkDir
	// 注入）> 进程 cwd。沙箱根优先是刻意的——见 sandbox.go 的优先级规则。
	sb := sandboxOf(ctx)
	if sb != nil {
		if d := sb.CommandDir(); d != "" {
			cmd.Dir = d
		}
		if allowEnv := sb.Policy().Env; len(allowEnv) > 0 {
			var filtered []string
			for _, k := range allowEnv {
				if v, ok := os.LookupEnv(k); ok {
					filtered = append(filtered, k+"="+v)
				}
			}
			cmd.Env = filtered
		}
	} else if wd := goagent.WorkDirFromContext(ctx); wd != "" {
		cmd.Dir = wd
	}

	// Tier 2+ 预留：沙箱实现 ExecSession（如 Docker）时命令路由进沙箱执行。
	var output []byte
	var err error
	if es, ok := sb.(goagent.ExecSession); ok {
		output, err = es.Exec(childCtx, shell, []string{flag, in.Command}, cmd.Dir)
	} else {
		output, err = cmd.CombinedOutput()
	}
	result := strings.TrimRight(string(output), "\n\r ")

	if childCtx.Err() == context.DeadlineExceeded {
		if result != "" {
			return fmt.Sprintf("(命令超时 %dms)\n%s", timeoutMs, result), nil
		}
		return "", fmt.Errorf("命令超时 (%dms)", timeoutMs)
	}

	if err != nil {
		if result != "" {
			return fmt.Sprintf("(退出码非零)\n%s", result), nil
		}
		return "", fmt.Errorf("命令执行失败: %w", err)
	}

	if result == "" {
		return "(无输出)", nil
	}
	return result, nil
}

// runCommand 是内部辅助函数，执行命令并返回输出；若沙箱实现 ExecSession 则自动路由进沙箱。
func runCommand(ctx context.Context, name string, args ...string) (string, error) {
	childCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if sb := sandboxOf(ctx); sb != nil {
		if es, ok := sb.(goagent.ExecSession); ok {
			output, err := es.Exec(childCtx, name, args, sb.CommandDir())
			return strings.TrimRight(string(output), "\n\r "), err
		}
	}
	cmd := exec.CommandContext(childCtx, name, args...)
	output, err := cmd.CombinedOutput()
	return strings.TrimRight(string(output), "\n\r "), err
}
