package goagent

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ---------------------------------------------------------------------------
// ContainerSandbox（Tier 2）：基于 Docker / Podman CLI 的进程与网络隔离沙箱。
//
// 每次 Enter 创建一个带 os.Root 保护的临时工作目录并挂载到容器 /workspace，
// 实现 ExecSession：Bash / Git / Grep 等命令全部路由到容器内执行，真正落地
// Policy.Net（默认 --network=none）、Policy.Env（仅白名单透传）与只读根文件系统。
// ---------------------------------------------------------------------------

// ContainerSandboxConfig 配置 Tier 2 容器沙箱。
type ContainerSandboxConfig struct {
	// Runtime 容器运行时命令（默认 "docker"，可设为 "podman"）。
	Runtime string
	// Image 容器镜像（必填，如 "alpine:3.20" / "python:3.12-slim" / "golang:1.25-alpine"）。
	Image string
	// BaseDir 宿主机临时挂载目录的父目录（空 = os.TempDir()）。
	BaseDir string
	// MemoryLimit 可选容器内存上限（如 "512m"；空默认 "512m"）。
	MemoryLimit string
	// CPUs 可选 CPU 核数上限（如 "1.0"；空默认 "1.0"）。
	CPUs string
	// ReadOnlyRootFS 为 true 时容器根文件系统只读（/workspace 与 /tmp 可写）。默认 true。
	ReadOnlyRootFS *bool
	// ExtraArgs 附加 docker run 参数（可选）。
	ExtraArgs []string
}

// ContainerSandbox Tier 2 容器沙箱工厂。
type ContainerSandbox struct {
	cfg ContainerSandboxConfig
}

// NewContainerSandbox 创建容器沙箱。
func NewContainerSandbox(cfg ContainerSandboxConfig) *ContainerSandbox {
	if cfg.Runtime == "" {
		cfg.Runtime = "docker"
	}
	if cfg.MemoryLimit == "" {
		cfg.MemoryLimit = "512m"
	}
	if cfg.CPUs == "" {
		cfg.CPUs = "1.0"
	}
	return &ContainerSandbox{cfg: cfg}
}

// Enter 创建宿主机受控工作目录并返回实现 SandboxSession + FSSession + ExecSession 的会话。
func (s *ContainerSandbox) Enter(ctx context.Context, sessionID string, policy Policy) (SandboxSession, error) {
	if strings.TrimSpace(s.cfg.Image) == "" {
		return nil, fmt.Errorf("sandbox: ContainerSandbox 缺少 Image 配置")
	}
	base := s.cfg.BaseDir
	if base == "" {
		base = os.TempDir()
	}
	prefix := "goagent-ctr-"
	if n := sanitizeName(sessionID); n != "" {
		prefix = "goagent-ctr-" + n + "-"
	}
	root, err := os.MkdirTemp(base, prefix+"*")
	if err != nil {
		return nil, fmt.Errorf("sandbox: 创建容器沙箱目录失败: %w", err)
	}
	if len(policy.FS) == 0 {
		policy.FS = []FSRule{{Path: root, Access: FSReadWrite}}
	} else {
		for i := range policy.FS {
			if policy.FS[i].Path == "" {
				policy.FS[i].Path = root
			} else if !filepath.IsAbs(policy.FS[i].Path) {
				policy.FS[i].Path = filepath.Join(root, policy.FS[i].Path)
			}
		}
	}
	store, err := newRootFSStore(root, policy)
	if err != nil {
		_ = os.RemoveAll(root)
		return nil, err
	}
	return &containerSandboxSession{
		cfg:    s.cfg,
		root:   root,
		base:   base,
		policy: policy,
		fs:     store,
	}, nil
}

type containerSandboxSession struct {
	cfg    ContainerSandboxConfig
	root   string
	base   string
	policy Policy
	fs     *rootFSStore
}

var (
	_ SandboxSession = (*containerSandboxSession)(nil)
	_ FSSession      = (*containerSandboxSession)(nil)
	_ ExecSession    = (*containerSandboxSession)(nil)
)

func (s *containerSandboxSession) Root() string       { return s.root }
func (s *containerSandboxSession) CommandDir() string { return s.root }
func (s *containerSandboxSession) Policy() Policy     { return s.policy }

func (s *containerSandboxSession) ResolvePath(p string, op FSOp) (string, error) {
	if p == "" {
		return s.root, nil
	}
	var abs string
	if filepath.IsAbs(p) {
		abs = filepath.Clean(p)
	} else {
		abs = filepath.Clean(filepath.Join(s.root, p))
	}
	if err := checkPath(s.policy.FS, abs, op); err != nil {
		return "", err
	}
	if err := s.fs.checkNoSymlinkEscape(abs, op); err != nil {
		return "", err
	}
	return abs, nil
}

func (s *containerSandboxSession) ReadFile(p string) ([]byte, error) { return s.fs.ReadFile(p) }
func (s *containerSandboxSession) WriteFile(p string, data []byte, perm os.FileMode) error {
	return s.fs.WriteFile(p, data, perm)
}
func (s *containerSandboxSession) Stat(p string) (os.FileInfo, error)        { return s.fs.Stat(p) }
func (s *containerSandboxSession) ReadDir(p string) ([]os.DirEntry, error)   { return s.fs.ReadDir(p) }
func (s *containerSandboxSession) MkdirAll(p string, perm os.FileMode) error { return s.fs.MkdirAll(p, perm) }
func (s *containerSandboxSession) FS() fs.FS                                 { return s.fs.FS() }

// buildDockerArgs 构建容器执行参数（供单元测试与 Exec 共用）。
func (s *containerSandboxSession) buildDockerArgs(name string, args []string, dir string) []string {
	runArgs := []string{
		"run", "--rm",
		"--memory", s.cfg.MemoryLimit,
		"--cpus", s.cfg.CPUs,
		"--pids-limit", "128",
	}
	if s.cfg.ReadOnlyRootFS == nil || *s.cfg.ReadOnlyRootFS {
		runArgs = append(runArgs, "--read-only", "--tmpfs", "/tmp:rw,noexec,nosuid,size=64m")
	}
	if s.policy.Net == NetDenyAll {
		runArgs = append(runArgs, "--network", "none")
	}
	// 挂载工作目录到 /workspace，并按相对路径映射子工作目录。
	runArgs = append(runArgs, "-v", s.root+":/workspace")
	workDir := "/workspace"
	if dir != "" && pathContains(s.root, dir) {
		if rel, err := filepath.Rel(s.root, dir); err == nil && rel != "." && rel != "" {
			workDir = "/workspace/" + filepath.ToSlash(rel)
		}
	}
	runArgs = append(runArgs, "-w", workDir)

	// 环境变量仅按 Policy.Env 白名单透传。
	for _, k := range s.policy.Env {
		if v, ok := os.LookupEnv(k); ok {
			runArgs = append(runArgs, "-e", k+"="+v)
		}
	}
	runArgs = append(runArgs, s.cfg.ExtraArgs...)
	runArgs = append(runArgs, s.cfg.Image)

	// Windows 宿主传来的 cmd /c 自动翻译为容器内 sh -c。
	if strings.EqualFold(name, "cmd") && len(args) >= 2 && strings.EqualFold(args[0], "/c") {
		runArgs = append(runArgs, "sh", "-c", strings.Join(args[1:], " "))
	} else {
		runArgs = append(runArgs, name)
		runArgs = append(runArgs, args...)
	}
	return runArgs
}

// Exec 实现 ExecSession：把命令路由到隔离容器内执行。
func (s *containerSandboxSession) Exec(ctx context.Context, name string, args []string, dir string) ([]byte, error) {
	dockerArgs := s.buildDockerArgs(name, args, dir)
	cmd := exec.CommandContext(ctx, s.cfg.Runtime, dockerArgs...)
	return cmd.CombinedOutput()
}

func (s *containerSandboxSession) Close() error {
	if s.fs != nil {
		s.fs.close()
	}
	if s.root == "" {
		return nil
	}
	if !pathContains(s.base, s.root) {
		return fmt.Errorf("sandbox: 拒绝删除容器沙箱根 %s（不在 %s 下）", s.root, s.base)
	}
	err := os.RemoveAll(s.root)
	s.root = ""
	return err
}
