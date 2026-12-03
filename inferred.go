package goagent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Dream355873200/GoAgent/executor"
)

// ToolOption 是 InferTool 的可选配置。
type ToolOption func(*ToolDef)

// WithEffect 设置工具的副作用分级（EffectReadOnly / EffectParallel / EffectExclusive）。
func WithEffect(effect executor.Class) ToolOption {
	return func(d *ToolDef) {
		d.Effect = effect
	}
}

// WithFileEdit 标记工具为文件编辑类（AcceptEdits 权限模式下自动放行）。
func WithFileEdit() ToolOption {
	return func(d *ToolDef) {
		d.FileEdit = true
	}
}

// WithConcurrent 设置工具允许并行执行（等价于 WithEffect(EffectParallel)）。
func WithConcurrent() ToolOption {
	return func(d *ToolDef) {
		d.Effect = EffectParallel
		d.Concurrent = true
	}
}

// WithInterruptMode 设置工具的中断行为："cancel" 或 "block"。
func WithInterruptMode(mode string) ToolOption {
	return func(d *ToolDef) {
		d.InterruptMode = mode
	}
}

// WithMaxResultSize 设置工具结果的最大字符数。
func WithMaxResultSize(n int) ToolOption {
	return func(d *ToolDef) {
		d.MaxResultSizeChars = n
	}
}

// InferTool 从函数签名自动推断 Input Schema，生成 NamedTool。
//
// 函数签名：func(ctx context.Context, input T) (output D, error)
//
//   - T 的 struct tags（json, desc）生成 JSON Schema
//   - D 自动 json.Marshal 为 string
//   - context.Context 自动适配为 goagent.Context
//   - 若未显式指定 Effect，ReadOnly 工具默认推导为 EffectReadOnly
//   - 传入非 Permission / ToolOption 的无效参数时立即 panic 暴露装配错误
//
// 用法：
//
//	app.UseTools(goagent.InferTool("deploy", "部署服务", deployService))
//	app.UseTools(goagent.InferTool("deploy", "部署服务", deployService, goagent.Normal))
//	app.UseTools(goagent.InferTool("bash", "执行命令", bashFn, goagent.Normal, goagent.WithInterruptMode("block")))
func InferTool[T, D any](name, description string, fn func(context.Context, T) (D, error), opts ...any) NamedTool {
	var zero T

	perm := ReadOnly
	var toolOpts []ToolOption

	for _, o := range opts {
		if o == nil {
			continue
		}
		switch v := o.(type) {
		case Permission:
			perm = v
		case ToolOption:
			toolOpts = append(toolOpts, v)
		default:
			panic(fmt.Sprintf("goagent.InferTool(%q): 不支持的选项类型 %T（只接受 Permission 或 ToolOption）", name, o))
		}
	}

	def := ToolDef{
		Description: description,
		Input:       zero,
		Permission:  perm,
		Execute: func(ctx Context, in T) (string, error) {
			result, err := fn(ctx.Context, in)
			if err != nil {
				return "", err
			}
			data, err := json.Marshal(result)
			if err != nil {
				return "", err
			}
			return string(data), nil
		},
	}

	for _, o := range toolOpts {
		o(&def)
	}
	if def.Effect == EffectDefault && def.Permission == ReadOnly {
		def.Effect = EffectReadOnly
	}

	return NamedTool{
		Name: name,
		Def:  def,
	}
}
