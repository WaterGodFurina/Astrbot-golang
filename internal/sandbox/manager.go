// Package sandbox implements the sandbox runtime interface for skill execution.
//
// The sandbox is an isolated execution environment (container or VM) where
// skill scripts run without access to the host filesystem. Skills discovered
// in the sandbox are cached locally via SkillManager.SetSandboxSkillsCache().
//
// In the Python version, this was handled by computer_tools/booters which
// executed code inside Docker containers. In Go, we provide a simplified
// interface that can be backed by either:
//   - Docker exec (via aiodocker equivalent)
//   - Local process isolation (restricted Go subprocess)
//   - Remote sandbox API (HTTP)
package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/WaterGodFurina/Astrbot-golang/internal/log"
	"github.com/WaterGodFurina/Astrbot-golang/internal/skills"
	"io"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var logger = log.GetDefault().WithComponent("Sandbox")

// managedSkillsFile 对齐 Python computer_client._MANAGED_SKILLS_FILE：沙盒
// /workspace/skills 下的宿主托管技能清单，推送前据此清理上一轮托管的技能
// 目录（沙盒内置技能不受影响）。
const managedSkillsFile = ".astrbot_managed_skills.json"

// skillsRootName 对齐 Python SANDBOX_SKILLS_ROOT（"skills"，位于 /workspace 下）。
const skillsRootName = "skills"

// hostSkillsProvider 返回宿主本地技能目录中需要推送进沙盒的技能
// （name → 宿主目录路径），等价 Python computer_client._collect_sync_skill_dirs
// 的宿主侧部分。返回 nil 表示未接线（跳过推送）。
var hostSkillsProvider func(activeOnly bool) map[string]string

// SetHostSkillsProvider wires the host skill-dir snapshot used by
// pushHostSkills. Called by sandbox.NewManager when a SkillManager is set.
// 收集语义对齐 _collect_sync_skill_dirs：只推 active 本地/插件技能
// （sandbox_only 无宿主目录、未激活插件技能与文件缺失条目天然缺席），
// 不含 workspace 技能（会话工作区，对齐本体不推 workspace）。
func SetHostSkillsProvider(fn func(activeOnly bool) map[string]string) {
	if fn == nil {
		return
	}
	hostSkillsProvider = fn
}

// PushHostSkills pushes the host's active local skills into the sandbox's
// /workspace/skills (mirrors Python _sync_skills_to_sandbox apply phase):
// previous managed skills are removed first, then each host skill dir is
// copied file-by-file via WriteFile, and the managed list is persisted inside
// the sandbox. Non-skill files under existing sandbox skills stay untouched;
// sandbox builtin skills are never removed.
func (m *Manager) PushHostSkills(ctx context.Context, sessionID string) error {
	if hostSkillsProvider == nil {
		return nil
	}
	sb, err := m.EnsureSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if sb.booter == nil || !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb) // race 兜底：确保下一轮 EnsureSession 立即重建。
		return fmt.Errorf("sandbox not running (will auto-recreate)")
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return pushHostSkillsLocked(ctx, sb.booter, hostSkillsProvider(true))
}

func pushHostSkillsLocked(ctx context.Context, b Booter, hostSkills map[string]string) error {
	// 1. Load the previous managed-skills list (empty when absent).
	prev := loadManagedList(ctx, b)
	// 2. Remove previously managed skill dirs (aligned with the apply phase).
	// 清理失败必须上报（此前被 _ = 吞掉，导致本地沙盒托管技能永远删不掉）。
	var firstErr error
	for _, name := range prev {
		if err := removeSandboxTree(ctx, b, skillsRootName+"/"+name); err != nil {
			logger.Warn("清理沙盒旧托管技能 %s 失败: %v", name, err)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	// 3. Copy host skill dirs into /workspace/skills.
	managed := make([]string, 0, len(hostSkills))
	names := make([]string, 0, len(hostSkills))
	for name := range hostSkills {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		dir := hostSkills[name]
		if err := copyHostSkillDir(ctx, b, dir, skillsRootName+"/"+name); err != nil {
			logger.Warn("推送技能 %s 到沙盒失败: %v", name, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		managed = append(managed, name)
	}
	// 4. Persist the managed list inside the sandbox.
	payload, _ := json.Marshal(map[string]interface{}{"managed_skills": managed})
	if err := b.WriteFile(ctx, skillsRootName+"/"+managedSkillsFile, string(payload)); err != nil {
		logger.Warn("写沙盒托管技能清单失败: %v", err)
		if firstErr == nil {
			firstErr = err
		}
	}
	logger.Debug("已推送 %d 个宿主技能到沙盒 %s", len(managed), sessionIDOf(b))
	return firstErr
}

// loadManagedList reads the managed-skills list from the sandbox.
func loadManagedList(ctx context.Context, b Booter) []string {
	data, err := b.ReadFile(ctx, skillsRootName+"/"+managedSkillsFile)
	if err != nil {
		return nil
	}
	var payload struct {
		ManagedSkills []string `json:"managed_skills"`
	}
	if json.Unmarshal([]byte(data), &payload) != nil {
		return nil
	}
	out := make([]string, 0, len(payload.ManagedSkills))
	for _, name := range payload.ManagedSkills {
		name = strings.TrimSpace(name)
		if name != "" && !strings.Contains(name, "/") && name != "." && name != ".." {
			out = append(out, name)
		}
	}
	return out
}

// sandboxTreeRemover 是 booter 的内部可信删除能力：绕过面向 LLM 工具调用的
// 破坏性命令黑名单（黑名单只应约束 sh -c 入口，不应挡住沙盒自身清理托管技能）。
type sandboxTreeRemover interface {
	RemoveTree(ctx context.Context, rel string) error
}

// removeSandboxTree deletes a directory (or file) inside the sandbox workspace.
// Prefers the booter's internal trusted remover; only falls back to a shell
// `rm -rf` for backends without one. Errors are returned, never swallowed.
func removeSandboxTree(ctx context.Context, b Booter, rel string) error {
	if r, ok := b.(sandboxTreeRemover); ok {
		return r.RemoveTree(ctx, rel)
	}
	// rel 由受控常量与技能名拼出（技能名经 skillNameRe 校验），无路径注入。
	_, _, _, err := b.Exec(ctx, "sh", []string{"-c", "rm -rf '" + rel + "'"}, SandboxWorkdir)
	return err
}

// copyHostSkillDir copies a host skill directory into the sandbox file by
// file (nested dirs flattened into posix paths under relDir).
func copyHostSkillDir(ctx context.Context, b Booter, hostDir, relDir string) error {
	return filepath.WalkDir(hostDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(hostDir, p)
		if err != nil {
			return err
		}
		// #nosec G304 -- p is derived from filepath.WalkDir over the host
		// skills root (managed local directory).
		content, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return b.WriteFile(ctx, relDir+"/"+filepath.ToSlash(rel), string(content))
	})
}

func sessionIDOf(b Booter) string { return string(b.Type()) }

// BooterType identifies the sandbox backend.
type BooterType string

const (
	BooterLocal  BooterType = "local"
	BooterDocker BooterType = "docker"
	BooterRemote BooterType = "remote"
)

// Booter is the interface for sandbox execution backends.
type Booter interface {
	Type() BooterType
	Start(ctx context.Context) error
	Stop() error
	IsRunning() bool
	Exec(ctx context.Context, cmd string, args []string, workdir string) (stdout, stderr string, exitCode int, err error)
	// ListSkills discovers SKILL.md files inside the sandbox's workspace.
	ListSkills(ctx context.Context) ([]skills.SandboxCacheEntry, error)
	// ReadFile reads a text file from the sandbox workspace.
	ReadFile(ctx context.Context, path string) (string, error)
	// ReadFileBytes reads arbitrary binary content from the sandbox workspace.
	// Unlike ReadFile, it preserves non-UTF-8 bytes (zip/images).
	ReadFileBytes(ctx context.Context, path string) ([]byte, error)
	// WriteFile writes text content to a file in the sandbox workspace.
	WriteFile(ctx context.Context, path, content string) error
	// WriteFileBytes writes arbitrary binary content to a file in the sandbox
	// workspace. Unlike WriteFile (which may travel through text/JSON channels),
	// this preserves bytes such as zip/images.
	WriteFileBytes(ctx context.Context, path string, content []byte) error
}

// blockedCmdPatterns 对齐 Python booters/local.py 的 _BLOCKED_COMMAND_PATTERNS：
// 本地沙箱（无隔离）下的破坏性 shell 命令黑名单。命中即拒绝执行。
var blockedCmdPatterns = []string{
	" rm -rf ", " rm -fr ", " rm -r ", " mkfs", " dd if=",
	" shutdown", " reboot", " poweroff", " halt", " sudo ",
	":(){:|:&};:", " kill -9 ", " killall ",
}

// isSafeLocalCommand 检查 sh -c 形式的命令串是否命中破坏性命令黑名单
// （对齐 Python _is_safe_command 的包裹空格匹配）。
func isSafeLocalCommand(args []string) bool {
	if len(args) >= 2 && args[0] == "-c" {
		cmd := " " + strings.ToLower(strings.TrimSpace(args[1])) + " "
		for _, pat := range blockedCmdPatterns {
			if strings.Contains(cmd, pat) {
				return false
			}
		}
	}
	return true
}

// maxSandboxOutput 限制单条沙箱命令捕获的 stdout/stderr 总量（1MB，对齐
// pipeline 宿主 shell 工具 maxShellOutput），超限部分丢弃并附加截断标记，
// 防止 `yes` 一类高输出命令在超时窗口内把宿主内存灌满。
const maxSandboxOutput = 1 << 20

// cappedBuffer 是上限缓冲 Writer：达到 max 后丢弃后续写入（不报错，避免
// SIGPIPE 噪音）并标记截断，String() 在截断时附加提示。
type cappedBuffer struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	max  int
	trun bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() >= b.max {
		b.trun = true
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.max {
		_, _ = b.buf.Write(p[:b.max-b.buf.Len()])
		b.trun = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	if b.trun {
		s += "\n[输出超过 1MB 已截断]"
	}
	return s
}

// stringBuffer 是 dockerRun 输出参数的抽象：strings.Builder 与 cappedBuffer
// 都满足（dockerOutput 等工具调用保持 strings.Builder，沙箱 Exec 用
// cappedBuffer 限流）。
type stringBuffer interface {
	Write(p []byte) (int, error)
	String() string
}

// LocalBooter executes commands as local subprocesses with restricted env,
// backing the sandbox's /workspace onto a host directory. This gives a working
// sandbox runtime without Docker: file operations are mapped into the host
// root so anything written via sandbox file tools can be read back, and vice
// versa.
//
// 注意：本地子进程没有 CPU/内存/磁盘等资源限制，也缺少强隔离，仅用于
// 开发/测试场景。不可信代码请使用 DockerBooter 或 RemoteBooter。
type LocalBooter struct {
	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	root    string // host directory backing the sandbox /workspace
}

// NewLocalBooter creates a local sandbox booter.
func NewLocalBooter() *LocalBooter {
	return &LocalBooter{}
}

// SetRoot overrides the host directory that backs the sandbox /workspace.
func (b *LocalBooter) SetRoot(root string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.root = root
}

func (b *LocalBooter) Type() BooterType { return BooterLocal }

func (b *LocalBooter) Start(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running {
		return fmt.Errorf("local booter already running")
	}
	if b.root == "" {
		b.root = filepath.Join("data", "sandbox", "workspace")
	}
	if err := os.MkdirAll(b.root, 0o750); err != nil {
		return err
	}
	b.running = true
	logger.Debug("Local sandbox booter started (root=%s)", b.root)
	return nil
}

func (b *LocalBooter) Stop() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.running {
		return nil
	}
	b.running = false
	if b.cancel != nil {
		b.cancel()
	}
	logger.Debug("Local sandbox booter stopped")
	return nil
}

func (b *LocalBooter) IsRunning() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}

// mapPath maps a sandbox path (/workspace/... or a relative path) onto the
// host backing directory. Absolute paths outside /workspace are shadowed under
// the root so the booter cannot touch the real host filesystem. 路径先做
// filepath.Clean，再拼接到 root 下并用 filepath.Rel 校验，防止 `../../x`
// 一类相对路径逃出沙盒根目录。
func (b *LocalBooter) mapPath(path string) (string, error) {
	raw := strings.TrimSpace(path)
	if raw == "" {
		return "", fmt.Errorf("沙盒路径为空")
	}
	// 统一用 slash 形式做 /workspace 前缀剥离（Windows 上 filepath.FromSlash 会把
	// SandboxWorkdir "/workspace" 变成 "\workspace"，导致 TrimPrefix 失配、绝对与
	// 相对路径映射到不同落点），剥离后再转 OS 分隔符参与拼接与校验。
	slash := filepath.ToSlash(raw)
	slash = pathpkg.Clean(slash)
	slash = strings.TrimPrefix(slash, SandboxWorkdir)
	slash = strings.TrimPrefix(slash, "/")
	p := filepath.Clean(filepath.FromSlash(slash))
	b.mu.Lock()
	root := b.root
	b.mu.Unlock()
	if root == "" {
		root = filepath.Join("data", "sandbox", "workspace")
	}
	joined := filepath.Join(root, p)
	rel, err := filepath.Rel(root, joined)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("沙盒路径越界：%q 逃出沙盒根目录 %s", path, root)
	}
	if err := verifyNoSymlinkEscape(root, joined); err != nil {
		return "", err
	}
	return joined, nil
}

// verifyNoSymlinkEscape 解析 p 最深一层已存在的祖先的真实路径，校验其仍在
// root 之内。词法检查挡不住沙盒内指向宿主目录的符号链接（如 /workspace/evil
// -> /etc），只有解析符号链接后才能确认真实落点没有逃出沙盒根目录。
func verifyNoSymlinkEscape(root, p string) error {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		// 根目录本身不存在，沙盒内不可能有符号链接，无从逃逸。
		return nil
	}
	cur := p
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			rel, rerr := filepath.Rel(resolvedRoot, resolved)
			if rerr != nil {
				return rerr
			}
			if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("沙盒路径 %q 经符号链接逃出沙盒根目录 %s", p, root)
			}
			return nil
		}
		// 目标尚未创建（写入新文件等）：逐级向上找已存在的祖先再解析。
		parent := filepath.Dir(cur)
		if parent == cur || parent == root {
			return nil
		}
		cur = parent
	}
}

func (b *LocalBooter) Exec(ctx context.Context, cmd string, args []string, workdir string) (string, string, int, error) {
	b.mu.Lock()
	running := b.running
	b.mu.Unlock()
	if !running {
		return "", "", -1, fmt.Errorf("local sandbox not running")
	}
	if strings.TrimSpace(workdir) == "" {
		workdir = SandboxWorkdir
	}
	dir, err := b.mapPath(workdir)
	if err != nil {
		return "", "", -1, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", "", -1, err
	}
	// 本地沙箱无隔离：先做破坏性命令黑名单拦截（对齐 Python local.py 的
	// _is_safe_command），命中即拒绝，避免 LLM 工具调用 rm -rf/mkfs 等。
	if !isSafeLocalCommand(args) {
		return "", "", -1, fmt.Errorf("blocked unsafe shell command")
	}
	// #nosec G204 -- 本地沙箱执行核心：cmd/args 由 Booter 从沙箱操作（LLM 给定的工具调用）构造，
	// 环境变量已最小化（localBooterEnv 剔除敏感变量），工作目录限定在沙箱映射路径内。
	c := exec.CommandContext(ctx, cmd, args...) // nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
	c.Dir = dir
	// 显式设置最小化环境：只保留 PATH（嵌套子进程找命令）、HOME 与本地化变量。
	// 默认 exec 会继承宿主全部环境变量，沙箱内 `env` 可读到 ASTRBOT_*/API key
	// 等敏感变量，这里全部剔除。
	c.Env = localBooterEnv()
	// 输出有上限缓冲（maxSandboxOutput）：高输出命令只保留前 1MB。
	var stdout, stderr cappedBuffer
	stdout.max, stderr.max = maxSandboxOutput, maxSandboxOutput
	c.Stdout = &stdout
	c.Stderr = &stderr
	err = c.Run()
	if err == nil {
		return stdout.String(), stderr.String(), 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return stdout.String(), stderr.String(), ee.ExitCode(), nil
	}
	return stdout.String(), stderr.String(), -1, err
}

// localBooterEnv returns the minimal environment for sandbox commands: PATH
// plus a few locale variables. Host secrets (ASTRBOT_*, API keys, tokens) are
// deliberately excluded so `env` inside the sandbox cannot leak them.
func localBooterEnv() []string {
	path := os.Getenv("PATH")
	if strings.TrimSpace(path) == "" {
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	env := []string{"PATH=" + path}
	for _, key := range []string{"HOME", "LANG", "LC_ALL", "LC_CTYPE", "TZ"} {
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	return env
}

func (b *LocalBooter) ListSkills(ctx context.Context) ([]skills.SandboxCacheEntry, error) {
	b.mu.Lock()
	running := b.running
	b.mu.Unlock()
	if !running {
		return nil, fmt.Errorf("local sandbox not running")
	}
	root, err := b.mapPath(SandboxWorkdir)
	if err != nil {
		return nil, err
	}
	skillsRoot := filepath.Join(root, "skills")
	var entries []skills.SandboxCacheEntry
	_ = filepath.WalkDir(skillsRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !strings.EqualFold(d.Name(), "SKILL.md") {
			return nil
		}
		dir := filepath.Base(filepath.Dir(p))
		// #nosec G304 -- p comes from filepath.WalkDir over the sandbox skills
		// root (managed local directory), matching SKILL.md entries.
		content, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		entries = append(entries, skills.SandboxCacheEntry{
			Name:        dir,
			Description: skills.ParseFrontmatterDescription(string(content)),
			Path:        filepath.ToSlash(filepath.Join(SandboxWorkdir, "skills", dir, "SKILL.md")),
		})
		return nil
	})
	return entries, nil
}

func (b *LocalBooter) ReadFile(ctx context.Context, path string) (string, error) {
	data, err := b.ReadFileBytes(ctx, path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (b *LocalBooter) ReadFileBytes(ctx context.Context, path string) ([]byte, error) {
	b.mu.Lock()
	running := b.running
	b.mu.Unlock()
	if !running {
		return nil, fmt.Errorf("local sandbox not running")
	}
	host, err := b.mapPath(path)
	if err != nil {
		return nil, err
	}
	// #nosec G304 -- host is the result of mapPath, which confines reads to the
	// sandbox workspace root.
	data, err := os.ReadFile(host)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("file not found: %s", path)
		}
		return nil, err
	}
	return data, nil
}

func (b *LocalBooter) WriteFile(ctx context.Context, path, content string) error {
	return b.WriteFileBytes(ctx, path, []byte(content))
}

func (b *LocalBooter) WriteFileBytes(ctx context.Context, path string, content []byte) error {
	b.mu.Lock()
	running := b.running
	b.mu.Unlock()
	if !running {
		return fmt.Errorf("local sandbox not running")
	}
	host, err := b.mapPath(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(host), 0o750); err != nil {
		return err
	}
	return os.WriteFile(host, content, 0o600)
}

// RemoveTree 在本地沙盒根目录内直接删除目录/文件（内部可信操作，绕过面向
// LLM 的 sh -c 黑名单；路径经 mapPath 校验仍在沙盒根内）。
func (b *LocalBooter) RemoveTree(ctx context.Context, rel string) error {
	b.mu.Lock()
	running := b.running
	b.mu.Unlock()
	if !running {
		return fmt.Errorf("local sandbox not running")
	}
	host, err := b.mapPath(pathpkg.Join(SandboxWorkdir, rel))
	if err != nil {
		return err
	}
	return os.RemoveAll(host)
}

// SandboxWorkdir is the sandbox workspace directory used as the cwd for
// shell/python exec and the base for relative file paths.
const SandboxWorkdir = "/workspace"

// DockerBooter executes commands inside a Docker container.
//
// Mirrors AstrBot's Docker sandbox logic (computer_tools/booters/boxlite.py
// and bay_manager.py): a long-lived sandbox container is created once per
// session and reused within that session; shell/python/file operations run
// inside it via `docker exec`, and files are transferred via the Docker CLI.
// Containers are labeled with the session token so sessions never share a
// /workspace and StopSession only removes its own container.
type DockerBooter struct {
	mu          sync.Mutex
	running     bool
	containerID string
	name        string
	image       string
	// sessionID 由 Manager.EnsureSession 注入：容器名与 label 均按会话派生，
	// 避免不同会话共享同一容器（/workspace 互见）及 StopSession 误杀他人容器。
	sessionID string

	// 资源/网络隔离参数（可经 ASTRBOT_SANDBOX_* 环境变量覆盖，默认值见
	// NewDockerBooter）：memory/cpus/pidsLimit 限制容器资源，network 默认
	// "none" 切断容器网络（设 "full" 等可放行），capDropAll 移除全部
	// Linux capabilities。
	memory     string
	cpus       string
	pidsLimit  string
	network    string
	capDropAll bool
}

// NewDockerBooter creates a Docker-based sandbox booter.
func NewDockerBooter(image string) *DockerBooter {
	if image == "" {
		image = "ubuntu:22.04"
	}
	return &DockerBooter{
		image:      image,
		name:       fmt.Sprintf("astrbot-sandbox-%d", time.Now().UnixNano()),
		memory:     sandboxEnv("ASTRBOT_SANDBOX_MEMORY", "512m"),
		cpus:       sandboxEnv("ASTRBOT_SANDBOX_CPUS", "1"),
		pidsLimit:  sandboxEnv("ASTRBOT_SANDBOX_PIDS_LIMIT", "64"),
		network:    sandboxEnv("ASTRBOT_SANDBOX_NETWORK", "none"),
		capDropAll: true,
	}
}

// sandboxEnv returns the value of an ASTRBOT_SANDBOX_* env override, or the
// fallback when unset/blank.
func sandboxEnv(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func (b *DockerBooter) Type() BooterType { return BooterDocker }

// SetSessionID scopes this booter's container to one session. Called by
// Manager.EnsureSession right after the factory creates the booter.
func (b *DockerBooter) SetSessionID(sessionID string) {
	b.mu.Lock()
	b.sessionID = sessionID
	b.mu.Unlock()
}

func (b *DockerBooter) Start(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.running {
		return nil
	}
	token := "default"
	if b.sessionID != "" {
		sum := sha256.Sum256([]byte(b.sessionID))
		token = hex.EncodeToString(sum[:8])
	}
	b.name = fmt.Sprintf("astrbot-sandbox-%s-%d", token, time.Now().UnixNano())
	// 只复用属于本会话的容器（session 标签隔离）；否则不同会话会共享同一
	// /workspace 并互相 StopSession 误杀。
	sessionFilter := "label=astrbot.sandbox.session=" + token
	if out, err := dockerOutput(ctx, "ps", "-aq", "--filter", "label=astrbot.sandbox=managed", "--filter", sessionFilter); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			running, err := dockerOutput(ctx, "inspect", "-f", "{{.State.Running}}", line)
			if err != nil {
				continue
			}
			if strings.TrimSpace(running) == "true" {
				b.containerID = line
				b.running = true
				logger.Debug("Docker sandbox booter reusing container %s", line)
				return nil
			}
			_, startErr := dockerOutput(ctx, "start", line)
			if startErr == nil {
				b.containerID = line
				b.running = true
				logger.Debug("Docker sandbox booter restarted container %s", line)
				return nil
			}
			logger.I18nWarn("docker start 失败，移除容器 %s: %v", line, startErr)
			_, _ = dockerOutput(ctx, "rm", "-f", line)
		}
	}
	// Create a fresh container that idles until exec'd into. Resource limits,
	// capability drops and (by default) no network are applied so a runaway
	// skill cannot exhaust the host or reach internal services.
	args := []string{"run", "-d", "--name", b.name,
		"--label", "astrbot.sandbox=managed",
		"--label", "astrbot.sandbox.session=" + token,
		"--workdir", "/workspace"}
	if b.memory != "" {
		args = append(args, "--memory", b.memory)
	}
	if b.cpus != "" {
		args = append(args, "--cpus", b.cpus)
	}
	if b.pidsLimit != "" {
		args = append(args, "--pids-limit", b.pidsLimit)
	}
	if b.network != "" {
		args = append(args, "--network", b.network)
	}
	if b.capDropAll {
		args = append(args, "--cap-drop", "ALL")
	}
	args = append(args, b.image, "tail", "-f", "/dev/null")
	if out, err := dockerOutput(ctx, args...); err != nil {
		logger.I18nWarn("docker run 失败: %v (%s)", err, strings.TrimSpace(out))
		return fmt.Errorf("start docker sandbox: %w", err)
	} else {
		b.containerID = strings.TrimSpace(out)
	}
	logger.Debug("Docker sandbox booter started (image=%s, container=%s)", b.image, b.containerID)
	b.running = true
	return nil
}

func (b *DockerBooter) Stop() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.running || b.containerID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, _ = dockerOutput(ctx, "rm", "-f", b.containerID)
	b.running = false
	logger.Debug("Docker sandbox booter stopped (container=%s)", b.containerID)
	return nil
}

func (b *DockerBooter) IsRunning() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}

func (b *DockerBooter) Exec(ctx context.Context, cmd string, args []string, workdir string) (string, string, int, error) {
	b.mu.Lock()
	cid := b.containerID
	b.mu.Unlock()
	if cid == "" {
		return "", "", -1, fmt.Errorf("docker sandbox not running")
	}
	dockerArgs := []string{"exec"}
	if workdir != "" {
		dockerArgs = append(dockerArgs, "-w", workdir)
	}
	dockerArgs = append(dockerArgs, cid)
	if cmd == "sh" || cmd == "/bin/sh" {
		// Pass a single command string so pipes/redirection work. Callers may
		// pass the command either as ["-c", "cmd"] or as ["cmd"].
		cmdStart := 0
		if len(args) > 0 && args[0] == "-c" {
			cmdStart = 1
		}
		joined := strings.Join(args[cmdStart:], " ")
		dockerArgs = append(dockerArgs, "sh", "-c", joined)
	} else {
		dockerArgs = append(dockerArgs, cmd)
		dockerArgs = append(dockerArgs, args...)
	}
	var stdout, stderr cappedBuffer
	stdout.max, stderr.max = maxSandboxOutput, maxSandboxOutput
	code, err := dockerRun(ctx, dockerArgs, nil, &stdout, &stderr)
	return stdout.String(), stderr.String(), code, err
}

func (b *DockerBooter) ListSkills(ctx context.Context) ([]skills.SandboxCacheEntry, error) {
	b.mu.Lock()
	cid := b.containerID
	b.mu.Unlock()
	if cid == "" {
		return nil, fmt.Errorf("docker sandbox not running")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := dockerOutput(ctx, "exec", cid, "sh", "-c",
		"find /workspace/skills -name SKILL.md -o -name skill.md 2>/dev/null")
	if err != nil {
		return nil, err
	}
	var entries []skills.SandboxCacheEntry
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		dir := filepath.Dir(line)
		name := filepath.Base(dir)
		desc := ""
		if content, err := b.ReadFile(ctx, line); err == nil {
			desc = skills.ParseFrontmatterDescription(content)
		}
		entries = append(entries, skills.SandboxCacheEntry{
			Name:        name,
			Description: desc,
			Path:        strings.ReplaceAll(line, "\\", "/"),
		})
	}
	return entries, nil
}

// maxSandboxFileBytes 限制单次沙箱文件读取字节数（1MB，与命令输出上限
// maxSandboxOutput 一致），防止超大文件把宿主内存灌满。
const maxSandboxFileBytes = 1 << 20

func (b *DockerBooter) ReadFile(ctx context.Context, path string) (string, error) {
	data, err := b.ReadFileBytes(ctx, path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (b *DockerBooter) ReadFileBytes(ctx context.Context, path string) ([]byte, error) {
	b.mu.Lock()
	cid := b.containerID
	b.mu.Unlock()
	if cid == "" {
		return nil, fmt.Errorf("docker sandbox not running")
	}
	// 容器内先 realpath 归一，再校验仍位于 /workspace 之下（防 ../ 与符号
	// 链接逃逸），随后用 head -c 限制读取字节数，避免 cat 超大文件灌满宿主
	// 内存。path 经位置参数传入，避免手工拼接引号。stdout 保留原始字节。
	script := `p="$1"; ` +
		`real=$(realpath -m -- "$p" 2>/dev/null) || exit 3; ` +
		`case "$real" in ` + SandboxWorkdir + `|` + SandboxWorkdir + `/*) ;; *) echo "path escapes workspace: $real" >&2; exit 4;; esac; ` +
		`[ -f "$real" ] || exit 1; ` +
		`head -c ` + strconv.Itoa(maxSandboxFileBytes) + ` -- "$real"`
	var stdout, stderr strings.Builder
	code, err := dockerRun(ctx, []string{"exec", "-w", SandboxWorkdir, cid, "sh", "-c", script, "sh", path}, nil, &stdout, &stderr)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("file not found or outside workspace: %s", path)
	}
	return []byte(stdout.String()), nil
}

func (b *DockerBooter) WriteFile(ctx context.Context, path, content string) error {
	return b.WriteFileBytes(ctx, path, []byte(content))
}

func (b *DockerBooter) WriteFileBytes(ctx context.Context, path string, content []byte) error {
	b.mu.Lock()
	cid := b.containerID
	b.mu.Unlock()
	if cid == "" {
		return fmt.Errorf("docker sandbox not running")
	}
	// 容器内 realpath 归一后校验仍在 /workspace 下，再 mkdir -p 父目录并
	// cat 写入（路径经位置参数传入，避免拼接引号）。stdin 直接喂原始字节，
	// 不做字符串/JSON 编码，保证 zip 等二进制不被破坏。
	script := `p="$1"; ` +
		`real=$(realpath -m -- "$p" 2>/dev/null) || exit 3; ` +
		`case "$real" in ` + SandboxWorkdir + `|` + SandboxWorkdir + `/*) ;; *) echo "path escapes workspace: $real" >&2; exit 4;; esac; ` +
		`mkdir -p -- "$(dirname -- "$real")" || exit 5; ` +
		`cat > -- "$real"`
	var stdout, stderr strings.Builder
	code, err := dockerRun(ctx, []string{"exec", "-i", "-w", SandboxWorkdir, cid, "sh", "-c", script, "sh", path}, bytes.NewReader(content), &stdout, &stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("write file failed (exit %d): %s", code, stderr.String())
	}
	return nil
}

// RemoveTree 在容器内直接删除目录/文件（不经过 sh -c，内部可信操作）。
func (b *DockerBooter) RemoveTree(ctx context.Context, rel string) error {
	b.mu.Lock()
	cid := b.containerID
	b.mu.Unlock()
	if cid == "" {
		return fmt.Errorf("docker sandbox not running")
	}
	var stdout, stderr strings.Builder
	code, err := dockerRun(ctx, []string{"exec", "-w", SandboxWorkdir, cid, "rm", "-rf", rel}, nil, &stdout, &stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("remove %s failed (exit %d): %s", rel, code, stderr.String())
	}
	return nil
}

// dockerOutput runs a docker command and returns stdout as a string.
func dockerOutput(ctx context.Context, args ...string) (string, error) {
	var stdout, stderr strings.Builder
	code, err := dockerRun(ctx, args, nil, &stdout, &stderr)
	if err != nil {
		return stdout.String(), err
	}
	if code != 0 {
		return stdout.String(), fmt.Errorf("docker %v failed (exit %d): %s", args, code, stderr.String())
	}
	return stdout.String(), nil
}

// dockerRun executes the `docker` CLI, optionally feeding stdin, and captures
// stdout/stderr. Returns the process exit code.
func dockerRun(ctx context.Context, args []string, stdin io.Reader, stdout, stderr stringBuffer) (int, error) {
	bin := os.Getenv("ASTRBOT_DOCKER_BIN")
	if bin == "" {
		bin = "docker"
	}
	// #nosec G204 -- docker CLI invocation is the sandbox's core purpose; the
	// sandbox workspaces are isolated containers, and args are constructed by
	// the Booter from sandbox operations.
	cmd := exec.CommandContext(ctx, bin, args...) // nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
	if stdin != nil {
		cmd.Stdin = stdin
	}
	if stdout != nil {
		cmd.Stdout = stdout
	}
	if stderr != nil {
		cmd.Stderr = stderr
	}
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return ee.ExitCode(), nil
	}
	return -1, err
}

// sessionBooter is one session's (群/私聊 unified_msg_origin) sandbox backend.
// The per-session mutex serializes concurrent tool ops within the same session
// (a session runs at most one agent task at a time anyway).
type sessionBooter struct {
	mu     sync.Mutex
	booter Booter
}

// BrowserCapable is implemented by booters whose backend exposes browser automation + execution-history APIs (shipyard_neo). Manager routes the computer-use browser/skill tools through it.
type BrowserCapable interface {
	Capabilities() []string
	BrowserExec(ctx context.Context, body map[string]interface{}, timeoutSec int) (string, error)
	BrowserExecBatch(ctx context.Context, body map[string]interface{}) (string, error)
	BrowserRunSkill(ctx context.Context, skillKey string, body map[string]interface{}) (string, error)
	GetExecutionHistory(ctx context.Context, params map[string]string) (string, error)
	GetExecution(ctx context.Context, executionID string) (string, error)
	AnnotateExecution(ctx context.Context, executionID string, body map[string]interface{}) (string, error)
}

// routeBrowser returns the session's BrowserCapable booter (dead sessions are dropped for auto-rebuild on next use).
func (m *Manager) routeBrowser(ctx context.Context, sessionID string) (BrowserCapable, error) {
	sb, err := m.EnsureSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	bc, ok := sb.booter.(BrowserCapable)
	if !ok {
		return nil, fmt.Errorf("current sandbox backend does not support browser/neo skill APIs (requires shipyard_neo)")
	}
	return bc, nil
}

// SessionCaps reports the session sandbox's capability list ([] when the backend is not capability-aware).
func (m *Manager) SessionCaps(ctx context.Context, sessionID string) []string {
	bc, err := m.routeBrowser(ctx, sessionID)
	if err != nil {
		return nil
	}
	return bc.Capabilities()
}

// BrowserExec runs a single browser automation command in the session sandbox.
func (m *Manager) BrowserExec(ctx context.Context, sessionID string, body map[string]interface{}, timeoutSec int) (string, error) {
	bc, err := m.routeBrowser(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return bc.BrowserExec(ctx, body, timeoutSec)
}

// BrowserExecBatch runs ordered browser commands in one round-trip.
func (m *Manager) BrowserExecBatch(ctx context.Context, sessionID string, body map[string]interface{}) (string, error) {
	bc, err := m.routeBrowser(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return bc.BrowserExecBatch(ctx, body)
}

// BrowserRunSkill replays a released browser skill in the session sandbox.
func (m *Manager) BrowserRunSkill(ctx context.Context, sessionID, skillKey string, body map[string]interface{}) (string, error) {
	bc, err := m.routeBrowser(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return bc.BrowserRunSkill(ctx, skillKey, body)
}

// GetExecutionHistory lists sandbox execution records for the session.
func (m *Manager) GetExecutionHistory(ctx context.Context, sessionID string, params map[string]string) (string, error) {
	bc, err := m.routeBrowser(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return bc.GetExecutionHistory(ctx, params)
}

// GetExecution reads one execution record by id.
func (m *Manager) GetExecution(ctx context.Context, sessionID, executionID string) (string, error) {
	bc, err := m.routeBrowser(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return bc.GetExecution(ctx, executionID)
}

// AnnotateExecution patches one execution record.
func (m *Manager) AnnotateExecution(ctx context.Context, sessionID, executionID string, body map[string]interface{}) (string, error) {
	bc, err := m.routeBrowser(ctx, sessionID)
	if err != nil {
		return "", err
	}
	return bc.AnnotateExecution(ctx, executionID, body)
}

// Manager manages per-session sandbox booters, mirroring astrbot-py's
// computer_client.session_booter map: each session (group / private chat) gets
// its own sandbox (at most one), reused across that session's tool calls. A
// stale (unhealthy) sandbox is torn down and rebuilt on the next use — the
// "auto re-enable a new sandbox on 404" behavior. 单机沙盒总数由沙盒侧（Bay）
// 的配置决定，宿主不另设硬上限（与 Python 一致）。
type Manager struct {
	mu       sync.RWMutex
	factory  func() Booter
	sessions map[string]*sessionBooter
	skillMgr *skills.SkillManager
}

// NewManager creates a sandbox manager.
func NewManager(skillMgr *skills.SkillManager) *Manager {
	m := &Manager{
		skillMgr: skillMgr,
		sessions: make(map[string]*sessionBooter),
	}
	// 接线宿主技能目录快照（等价 Python computer_client._collect_sync_skill_dirs
	// 的宿主侧）：推送进沙盒的 = active 本地/插件技能（sandbox_only 无宿主目录
	// 天然缺席；文件缺失目录跳过）。⚠️ 本体推送侧还会按插件激活状态过滤——
	// Go 宿主由注入侧 filterSkillsForCurrentConfig 统一承担（sandbox 包不
	// 依赖 pipeline 的激活快照），未激活插件的技能目录可能多推一份，但
	// 不会进入 LLM 技能清单。
	if skillMgr != nil {
		SetHostSkillsProvider(func(activeOnly bool) map[string]string {
			out := map[string]string{}
			for _, sk := range skillMgr.ListSkillsView(activeOnly, "local", false) {
				if sk.SourceType == skills.SourceSandboxOnly {
					continue
				}
				local := filepath.FromSlash(sk.Path)
				if info, err := os.Stat(local); err != nil || !info.IsDir() {
					continue
				}
				out[sk.Name] = local
			}
			return out
		})
	}
	return m
}

// SetBooterFactory sets the booter factory (from lifecycle's sandbox config).
// Existing per-session booters are stopped and discarded; the next use of a
// session lazily creates a fresh one.
func (m *Manager) SetBooterFactory(fn func() Booter) {
	m.mu.Lock()
	m.factory = fn
	old := m.sessions
	m.sessions = make(map[string]*sessionBooter)
	m.mu.Unlock()
	for _, sb := range old {
		if sb != nil && sb.booter != nil {
			if err := sb.booter.Stop(); err != nil {
				logger.Error("停止旧 sandbox booter 失败: %v", err)
			}
		}
	}
}

// EnsureSession returns the session's sandbox booter, creating + booting a new one on first use (mirrors Python get_booter). 宿主不做主动健康检测——沙盒总部（Bay）自行管理沙盒生命周期；若上一次操作已把该会话沙盒标记失效（markDeadIfNeeded 命中 "Sandbox not found"），这里停掉旧 booter 并原地重建（对齐 py get_booter 的 available()→shutdown→reboot 语义）。
func (m *Manager) EnsureSession(ctx context.Context, sessionID string) (*sessionBooter, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("sandbox session id is empty")
	}
	m.mu.RLock()
	sb := m.sessions[sessionID]
	m.mu.RUnlock()
	if sb != nil {
		if sb.booter != nil && sb.booter.IsRunning() {
			return sb, nil
		}
		// 死沙盒：先停旧（回收 Bay/容器残留），再丢弃条目进入下方重建。
		if sb.booter != nil {
			_ = sb.booter.Stop()
		}
		m.dropSession(sessionID, sb)
	}
	m.mu.RLock()
	factory := m.factory
	m.mu.RUnlock()
	if factory == nil {
		return nil, fmt.Errorf("no booter configured")
	}
	b := factory()
	// 会话隔离：需要按会话派生后端资源的 booter（Docker 容器名/标签）在此
	// 注入 sessionID，确保每会话独立容器，StopSession 只停自己。
	if ss, ok := b.(interface{ SetSessionID(string) }); ok {
		ss.SetSessionID(sessionID)
	}
	if err := b.Start(ctx); err != nil {
		return nil, err
	}
	sb = &sessionBooter{booter: b}
	m.mu.Lock()
	// 并发下可能已被其他 goroutine 创建，保留已存在者并停掉本次多余的。
	if existing := m.sessions[sessionID]; existing != nil {
		m.mu.Unlock()
		_ = b.Stop()
		return existing, nil
	}
	m.sessions[sessionID] = sb
	m.mu.Unlock()
	// boot/rebuild 后同步一次技能（对齐 py get_booter 的 boot→_sync_skills_to_sandbox 时机）；后续轮次不再重推，技能变更走 SyncSkillsToActiveSessions。
	m.syncSessionSkills(ctx, sb)
	return sb, nil
}

// syncSessionSkills 推送宿主 active 技能进沙盒并回扫刷新缓存（py _sync_skills_to_sandbox 语义）。/workspace/skills 由 volume 挂载，容器刚就绪时可能尚未挂好（首次扫描 0 技能），带短重试窗口；任何失败只告警，不阻塞会话使用。
func (m *Manager) syncSessionSkills(ctx context.Context, sb *sessionBooter) {
	if sb == nil || sb.booter == nil {
		return
	}
	if hostSkillsProvider != nil && sb.booter.IsRunning() {
		sb.mu.Lock()
		if err := pushHostSkillsLocked(ctx, sb.booter, hostSkillsProvider(true)); err != nil {
			logger.Warn("推送宿主技能到沙盒失败: %v", err)
		}
		sb.mu.Unlock()
	}
	if m.skillMgr == nil {
		return
	}
	for attempt := 0; attempt < 5; attempt++ {
		sb.mu.Lock()
		entries, err := sb.booter.ListSkills(ctx)
		sb.mu.Unlock()
		if err == nil && len(entries) > 0 {
			m.skillMgr.SetSandboxSkillsCache(entries)
			return
		}
		if err == nil && attempt == 4 {
			m.skillMgr.SetSandboxSkillsCache(entries)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// SyncSkillsToActiveSessions 对全部运行中的会话沙盒重推宿主技能并刷新缓存（对齐 py sync_skills_to_active_sandboxes）：WebUI 技能增删改/插件装卸后调用，best-effort。
func (m *Manager) SyncSkillsToActiveSessions(ctx context.Context) {
	m.mu.RLock()
	sessions := make(map[string]*sessionBooter, len(m.sessions))
	for id, sb := range m.sessions {
		sessions[id] = sb
	}
	m.mu.RUnlock()
	if len(sessions) == 0 {
		return
	}
	logger.Debug("同步技能到 %d 个活跃沙盒", len(sessions))
	for _, sb := range sessions {
		if sb == nil || sb.booter == nil || !sb.booter.IsRunning() {
			continue
		}
		m.syncSessionSkills(ctx, sb)
	}
}

// Start boots the sandbox for a session (lazily creates it if absent).
func (m *Manager) Start(ctx context.Context, sessionID string) error {
	_, err := m.EnsureSession(ctx, sessionID)
	return err
}

// Stop shuts down every session's sandbox.
func (m *Manager) Stop() error {
	m.mu.Lock()
	old := m.sessions
	m.sessions = make(map[string]*sessionBooter)
	m.mu.Unlock()
	var firstErr error
	for _, sb := range old {
		if sb != nil && sb.booter != nil {
			if err := sb.booter.Stop(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// StopSession tears down one session's sandbox (e.g. on session end).
func (m *Manager) StopSession(sessionID string) error {
	m.mu.Lock()
	sb := m.sessions[sessionID]
	delete(m.sessions, sessionID)
	m.mu.Unlock()
	if sb == nil || sb.booter == nil {
		return nil
	}
	return sb.booter.Stop()
}

// SyncSkills refreshes the sandbox skill cache from a session's sandbox.
func (m *Manager) SyncSkills(ctx context.Context, sessionID string) error {
	sb, err := m.EnsureSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if sb.booter == nil || !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb) // race 兜底：确保下一轮 EnsureSession 立即重建。
		return fmt.Errorf("sandbox not running (will auto-recreate)")
	}
	entries, err := sb.booter.ListSkills(ctx)
	if err != nil {
		return fmt.Errorf("list sandbox skills: %w", err)
	}
	if m.skillMgr != nil {
		m.skillMgr.SetSandboxSkillsCache(entries)
	}
	logger.Debug("Synced %d skills from sandbox session %s", len(entries), sessionID)
	return nil
}

// Exec runs a command in the session's sandbox.
func (m *Manager) Exec(ctx context.Context, sessionID, cmd string, args []string, workdir string) (string, string, int, error) {
	sb, err := m.EnsureSession(ctx, sessionID)
	if err != nil {
		return "", "", -1, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if !sb.booter.IsRunning() {
		// 该会话沙盒已失效（Bay 侧被回收），丢弃会话，下一次调用自动拉取新沙盒。
		m.dropSession(sessionID, sb)
		return "", "", -1, fmt.Errorf("sandbox not running (will auto-recreate)")
	}
	startTime := time.Now()
	stdout, stderr, code, err := sb.booter.Exec(ctx, cmd, args, workdir)
	elapsed := time.Since(startTime)
	logger.Debug("Exec[%s] %s %v (exit=%d, %v)", sessionID, cmd, args, code, elapsed)
	// 操作命中死沙盒（Bay "Sandbox not found"，booter 已自我重置）时丢弃该会话，
	// 下一次 EnsureSession 自动拉取新沙盒（对齐 astrbot 行为）。
	if !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb)
	}
	return stdout, stderr, code, err
}

// ReadFile reads a file from the session's sandbox workspace.
func (m *Manager) ReadFile(ctx context.Context, sessionID, path string) (string, error) {
	sb, err := m.EnsureSession(ctx, sessionID)
	if err != nil {
		return "", err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb)
		return "", fmt.Errorf("sandbox not running (will auto-recreate)")
	}
	content, err := sb.booter.ReadFile(ctx, path)
	if !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb)
	}
	return content, err
}

// ReadFileBytes reads arbitrary binary content from the session's sandbox
// workspace. Binary-safe: the bytes are never decoded as a JSON string field.
func (m *Manager) ReadFileBytes(ctx context.Context, sessionID, path string) ([]byte, error) {
	sb, err := m.EnsureSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb)
		return nil, fmt.Errorf("sandbox not running (will auto-recreate)")
	}
	data, err := sb.booter.ReadFileBytes(ctx, path)
	if !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb)
	}
	return data, err
}

// WriteFile writes content to a file in the session's sandbox workspace.
func (m *Manager) WriteFile(ctx context.Context, sessionID, path, content string) error {
	sb, err := m.EnsureSession(ctx, sessionID)
	if err != nil {
		return err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb)
		return fmt.Errorf("sandbox not running (will auto-recreate)")
	}
	err = sb.booter.WriteFile(ctx, path, content)
	if !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb)
	}
	return err
}

// WriteFileBytes writes arbitrary binary content into the session's sandbox
// workspace. Binary-safe: the bytes are never converted to a string/JSON field.
func (m *Manager) WriteFileBytes(ctx context.Context, sessionID, path string, content []byte) error {
	sb, err := m.EnsureSession(ctx, sessionID)
	if err != nil {
		return err
	}
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb)
		return fmt.Errorf("sandbox not running (will auto-recreate)")
	}
	err = sb.booter.WriteFileBytes(ctx, path, content)
	if !sb.booter.IsRunning() {
		m.dropSession(sessionID, sb)
	}
	return err
}

// dropSession removes a session's booter from the map only if it is still the
// current entry (a concurrent rebuild may have replaced it meanwhile).
func (m *Manager) dropSession(sessionID string, sb *sessionBooter) {
	m.mu.Lock()
	if m.sessions[sessionID] == sb {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
}

// IsRunning returns whether the session's sandbox is active.
func (m *Manager) IsRunning(sessionID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	sb := m.sessions[sessionID]
	return sb != nil && sb.booter != nil && sb.booter.IsRunning()
}

// SessionCount returns the number of active per-session sandboxes.
func (m *Manager) SessionCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// SupportsNeoAPIs reports whether the session's sandbox backend exposes browser + neo-skill lifecycle APIs (shipyard_neo only).
func (m *Manager) SupportsNeoAPIs(ctx context.Context, sessionID string) bool {
	_, err := m.routeBrowser(ctx, sessionID)
	return err == nil
}

// SessionCapsNow reports an already-booted session's sandbox capabilities WITHOUT creating/booting it (nil when absent or backend-unaware), mirroring Python reading session_booter.get(session_id).capabilities.
func (m *Manager) SessionCapsNow(sessionID string) []string {
	m.mu.RLock()
	sb := m.sessions[sessionID]
	m.mu.RUnlock()
	if sb == nil || sb.booter == nil {
		return nil
	}
	if !sb.booter.IsRunning() {
		return nil
	}
	if bc, ok := sb.booter.(BrowserCapable); ok {
		return bc.Capabilities()
	}
	return []string{}
}
