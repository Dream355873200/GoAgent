// Package statedir 管理框架在项目（工作）目录下存放运行状态的目录名。
//
// 会话存储（RunCLI / RunHTTP 自动创建时）、计划文件、后台任务输出、项目
// skill（commands）、worktree、会话记忆与动态 pipeline 快照都位于这个目录
// 下。默认 ".yume"；宿主可以用 goagent.WithStateDir 或 Set 改成自己的名字。
package statedir

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// Default 是默认的状态目录名。
const Default = ".yume"

var current atomic.Pointer[string]

// Name 返回当前生效的状态目录名。
func Name() string {
	if p := current.Load(); p != nil {
		return *p
	}
	return Default
}

// Validate 校验状态目录名是否为合法的单个路径段（不含路径分隔符，不是 "." 或 ".."）。
// 空字符串合法，表示使用默认值。
func Validate(name string) error {
	if name == "" {
		return nil
	}
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") || filepath.IsAbs(name) || filepath.VolumeName(name) != "" {
		return fmt.Errorf("statedir: %q 不是合法的目录名（必须是单个路径段）", name)
	}
	return nil
}

// Set 设置进程级默认状态目录名（空字符串恢复默认值）。
// 单个 App 推荐用 goagent.WithStateDir 进行实例级隔离，避免多 App 互相覆盖。
func Set(name string) error {
	if err := Validate(name); err != nil {
		return err
	}
	if name == "" {
		current.Store(nil)
		return nil
	}
	current.Store(&name)
	return nil
}

// Join 返回 root 下当前默认状态目录中的路径，即 filepath.Join(root, Name(), elem...)。
// root 为空时相对于进程当前目录。
func Join(root string, elem ...string) string {
	return JoinNamed("", root, elem...)
}

// JoinNamed 返回 root 下指定状态目录名 dirName 中的路径；dirName 为空时回退 Name()。
func JoinNamed(dirName, root string, elem ...string) string {
	if dirName == "" {
		dirName = Name()
	}
	return filepath.Join(append([]string{root, dirName}, elem...)...)
}
