package goagent

// ToolKit 是按领域分组的工具集合。
// 开发者可通过 WithToolKits() 快速注册一组相关工具，
// 或通过 ToolKit.Tools() 获取工具列表后自定义注册。
//
// 框架内置以下 ToolKit（位于 github.com/Dream355873200/GoAgent/builtin）：
//   - builtin.FileKit()    — 文件操作：Read/Write/Edit
//   - builtin.SearchKit()  — 搜索：Glob/Grep
//   - builtin.ShellKit()   — Shell 执行：Bash
//   - builtin.InteractKit() — 用户交互：AskUser
//   - builtin.CodeKit()    — 代码开发全套：FileKit + SearchKit + ShellKit
//   - builtin.AllKit()     — 全部核心工具
type ToolKit struct {
	// Name 是工具包名称。
	Name string
	// Description 是工具包描述。
	Description string
	// tools 是此工具包包含的工具列表。
	tools []NamedTool
}

// Tools 返回此工具包中的所有工具。
func (k ToolKit) Tools() []NamedTool {
	return k.tools
}

// WithTools 返回添加了工具的新 ToolKit（用于链式构建）。
func (k ToolKit) WithTools(tools ...NamedTool) ToolKit {
	k.tools = append(k.tools, tools...)
	return k
}
