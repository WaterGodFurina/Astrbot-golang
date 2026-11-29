package sandbox

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/WaterGodFurina/Astrbot-golang/internal/skills"
)

func TestLocalBooterFileRoundTrip(t *testing.T) {
	b := NewLocalBooter()
	b.SetRoot(t.TempDir())
	ctx := context.Background()
	if err := b.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer b.Stop()

	// Write a relative path -> must land under /workspace (the root).
	if err := b.WriteFile(ctx, "notes.txt", "hello sandbox"); err != nil {
		t.Fatalf("write relative: %v", err)
	}
	// The same file must be readable via the absolute sandbox path.
	got, err := b.ReadFile(ctx, SandboxWorkdir+"/notes.txt")
	if err != nil {
		t.Fatalf("read absolute: %v", err)
	}
	if got != "hello sandbox" {
		t.Errorf("read back %q, want %q", got, "hello sandbox")
	}
	// And via the relative path.
	if got, err := b.ReadFile(ctx, "notes.txt"); err != nil || got != "hello sandbox" {
		t.Errorf("read relative failed: err=%v got=%q", err, got)
	}

	// Writing an absolute /workspace path is mapped too.
	if err := b.WriteFile(ctx, SandboxWorkdir+"/sub/a.txt", "nested"); err != nil {
		t.Fatalf("write nested: %v", err)
	}
	if got, err := b.ReadFile(ctx, "sub/a.txt"); err != nil || got != "nested" {
		t.Errorf("read nested failed: err=%v got=%q", err, got)
	}

	// Host filesystem must not be reachable: /etc/hostname is shadowed under root.
	if _, err := b.ReadFile(ctx, "/etc/hostname"); err == nil {
		t.Errorf("expected error reading host /etc/hostname via sandbox")
	}
}

// TestLocalBooterBinaryRoundTrip: WriteFileBytes/ReadFileBytes must preserve
// arbitrary bytes (zip header, 0x00, 0xff) without text conversion.
func TestLocalBooterBinaryRoundTrip(t *testing.T) {
	b := NewLocalBooter()
	b.SetRoot(t.TempDir())
	ctx := context.Background()
	if err := b.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer b.Stop()
	want := []byte{'P', 'K', 0x03, 0x04, 0x00, 0xff, 0xfe, 'z', 'i', 'p'}
	if err := b.WriteFileBytes(ctx, "report.zip", want); err != nil {
		t.Fatalf("WriteFileBytes: %v", err)
	}
	got, err := b.ReadFileBytes(ctx, "report.zip")
	if err != nil {
		t.Fatalf("ReadFileBytes: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("binary round-trip corrupted: got %v want %v", got, want)
	}
}

// TestLocalBooterSymlinkEscapeRejected: a symlink inside the sandbox root that
// points outside must not smuggle host file access (bug.md 3.3).
func TestLocalBooterSymlinkEscapeRejected(t *testing.T) {
	root := t.TempDir()
	b := NewLocalBooter()
	b.SetRoot(root)
	ctx := context.Background()
	if err := b.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer b.Stop()
	if err := os.Symlink("/etc", filepath.Join(root, "evil")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink unavailable (needs Developer Mode/admin): %v", err)
		}
		t.Fatalf("symlink: %v", err)
	}
	if _, err := b.ReadFile(ctx, "evil/passwd"); err == nil {
		t.Errorf("symlink escape must be rejected")
	}
}

// fakeBooter is a scriptable Booter used to test the per-session Manager.
type fakeBooter struct {
	id        string
	running   bool
	started   bool
	stopped   bool
	lastPath  string
	lastBytes []byte
	readBytes []byte
	mu        sync.Mutex
}

func (f *fakeBooter) Type() BooterType { return BooterRemote }
func (f *fakeBooter) IsRunning() bool  { f.mu.Lock(); defer f.mu.Unlock(); return f.running }
func (f *fakeBooter) Stop() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	f.running = false
	return nil
}
func (f *fakeBooter) ListSkills(ctx context.Context) ([]skills.SandboxCacheEntry, error) {
	return nil, nil
}
func (f *fakeBooter) Exec(ctx context.Context, cmd string, args []string, workdir string) (string, string, int, error) {
	return "out", "", 0, nil
}
func (f *fakeBooter) ReadFile(ctx context.Context, path string) (string, error) {
	data, err := f.ReadFileBytes(ctx, path)
	return string(data), err
}
func (f *fakeBooter) ReadFileBytes(ctx context.Context, path string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readBytes != nil {
		return append([]byte(nil), f.readBytes...), nil
	}
	return []byte("data"), nil
}
func (f *fakeBooter) WriteFile(ctx context.Context, path, content string) error {
	return f.WriteFileBytes(ctx, path, []byte(content))
}
func (f *fakeBooter) WriteFileBytes(ctx context.Context, path string, content []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastPath = path
	f.lastBytes = append([]byte(nil), content...)
	return nil
}
func (f *fakeBooter) Start(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = true
	f.running = true
	return nil
}

// TestManagerPerSessionSandbox: 每个会话（群/私聊）独立沙盒；同一会话复用；
// 沙盒失效（模拟 Bay "Sandbox not found" 后 booter 被重置）时，操作后丢弃该
// 会话，下一次 EnsureSession 自动拉取新沙盒（对齐 astrbot 行为，无主动健康检测）。
func TestManagerPerSessionSandbox(t *testing.T) {
	var booters []*fakeBooter
	m := NewManager(nil)
	m.SetBooterFactory(func() Booter {
		f := &fakeBooter{id: "b" + string(rune('a'+len(booters)))}
		booters = append(booters, f)
		return f
	})
	ctx := context.Background()

	// 两个不同会话 → 两个独立沙盒实例。
	s1, err := m.EnsureSession(ctx, "g:1")
	if err != nil {
		t.Fatalf("EnsureSession g:1: %v", err)
	}
	s2, err := m.EnsureSession(ctx, "p:2")
	if err != nil {
		t.Fatalf("EnsureSession p:2: %v", err)
	}
	if s1 == s2 {
		t.Fatal("different sessions must get different sandbox booters")
	}
	if len(booters) != 2 {
		t.Fatalf("expected 2 booter instances, got %d", len(booters))
	}

	// 同一会话再次获取 → 复用（不新建）。
	_, err = m.EnsureSession(ctx, "g:1")
	if err != nil {
		t.Fatalf("EnsureSession g:1 again: %v", err)
	}
	if len(booters) != 2 {
		t.Fatalf("reusing a session must not create a new booter, got %d instances", len(booters))
	}

	// 模拟 g:1 的沙盒被 Bay 回收：booter 自我重置 running=false（等价于
	// markDeadIfNeeded 命中 "Sandbox not found"）。EnsureSession 须原地重建
	// （对齐 py get_booter 的 available→shutdown→reboot），Exec 直接成功。
	booters[0].mu.Lock()
	booters[0].running = false
	booters[0].mu.Unlock()

	if _, _, _, err = m.Exec(ctx, "g:1", "sh", []string{"-c", "echo hi"}, SandboxWorkdir); err != nil {
		t.Fatalf("Exec on a dead sandbox must auto-rebuild and succeed: %v", err)
	}
	if len(booters) != 3 {
		t.Fatalf("dead sandbox must auto-pull a new booter, expected 3 instances, got %d", len(booters))
	}
	// 重建后同一实例复用（不再反复拉新）。
	if _, err := m.EnsureSession(ctx, "g:1"); err != nil {
		t.Fatalf("EnsureSession g:1 after rebuild: %v", err)
	}
	if len(booters) != 3 {
		t.Fatalf("rebuilt session must be reused, got %d instances", len(booters))
	}
	// EnsureSession 对死 booter 的原地重建（skill 变更 resync 触达前的兜底路径）。
	booters[2].mu.Lock()
	booters[2].running = false
	booters[2].mu.Unlock()
	if m.IsRunning("g:1") {
		t.Fatal("sanity: dead booter must report not running")
	}
	if _, err := m.EnsureSession(ctx, "g:1"); err != nil {
		t.Fatalf("EnsureSession after second death: %v", err)
	}
	if len(booters) != 4 {
		t.Fatalf("EnsureSession must rebuild dead booter in place, expected 4 instances, got %d", len(booters))
	}
}

// TestManagerWriteFileBytesPreservesBinary: binary payloads (zip header, 0x00,
// 0xff) must reach the booter byte-for-byte instead of being round-tripped
// through a string/JSON text channel.
func TestManagerWriteFileBytesPreservesBinary(t *testing.T) {
	var booters []*fakeBooter
	m := NewManager(nil)
	m.SetBooterFactory(func() Booter {
		f := &fakeBooter{id: "b"}
		booters = append(booters, f)
		return f
	})
	want := []byte{'P', 'K', 0x03, 0x04, 0x00, 0xff, 0xfe, 'z', 'i', 'p'}
	if err := m.WriteFileBytes(context.Background(), "g:1", "report.zip", want); err != nil {
		t.Fatalf("WriteFileBytes: %v", err)
	}
	if len(booters) != 1 {
		t.Fatalf("expected 1 booter, got %d", len(booters))
	}
	booters[0].mu.Lock()
	got, path := booters[0].lastBytes, booters[0].lastPath
	booters[0].mu.Unlock()
	if path != "report.zip" {
		t.Errorf("path = %q, want report.zip", path)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("binary payload corrupted: got %v want %v", got, want)
	}
}
