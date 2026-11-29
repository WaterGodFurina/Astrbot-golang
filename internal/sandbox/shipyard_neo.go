// Shipyard Neo (Bay) URL-based sandbox booter.
//
// Ported from astrbot/core/computer/booters/shipyard_neo.py and the
// shipyard_neo SDK. The sandbox connects over HTTP to a Bay endpoint:
//
//	POST /v1/sandboxes                      create sandbox {profile, ttl}
//	GET  /v1/sandboxes/{id}                 poll status until "ready"
//	POST /v1/sandboxes/{id}/shell/exec      {command, cwd, timeout}
//	POST /v1/sandboxes/{id}/python/exec     {code, timeout}
//	GET  /v1/sandboxes/{id}/filesystem/files?path=...
//	PUT  /v1/sandboxes/{id}/filesystem/files {path, content}
//	GET  /v1/sandboxes/{id}/filesystem/directories?path=...
//	GET  /v1/profiles                        profile auto-selection
//
// Auth is a Bearer token; all file paths are relative to /workspace.
package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/WaterGodFurina/Astrbot-golang/internal/log"
	"github.com/WaterGodFurina/Astrbot-golang/internal/skills"
)

var neoLogger = log.GetDefault().WithComponent("SandboxNeo")

// neoReadinessTimeout and neoPollInterval mirror Python's _wait_until_ready.
const (
	neoReadinessTimeout = 180 * time.Second
	neoPollInterval     = 2 * time.Second
)

// ShipyardNeoBooter connects to a Bay (Shipyard Neo) sandbox over HTTP.
type ShipyardNeoBooter struct {
	mu          sync.Mutex
	running     bool
	endpointURL string
	accessToken string
	profile     string
	ttl         int
	// client 用于创建/就绪轮询/文件等短请求（60s 总超时）。
	client *http.Client
	// execClient 用于 shell/python exec：请求体携带 timeout:300 秒，不设总
	// 超时，超时语义完全交给 ctx（与 Manager.Exec 的调用方上下文一致），否则
	// Client.Timeout=60s 会提前掐断运行超过 1 分钟的命令。
	execClient *http.Client
	sandboxID  string
	caps       []string
}

// NewShipyardNeoBooter creates a Bay-backed booter.
// Mirrors ShipyardNeoBooter.__init__(endpoint_url, access_token, profile, ttl).
func NewShipyardNeoBooter(endpointURL, accessToken, profile string, ttl int) *ShipyardNeoBooter {
	if ttl <= 0 {
		ttl = 3600
	}
	return &ShipyardNeoBooter{
		endpointURL: strings.TrimSpace(endpointURL),
		accessToken: strings.TrimSpace(accessToken),
		profile:     strings.TrimSpace(profile),
		ttl:         ttl,
		// 默认 Transport（ProxyFromEnvironment）：内网 Bay 端点（192.168.x.x）
		// 靠 NO_PROXY（应为 CIDR，如 192.168.0.0/16 / 172.16.0.0/12）直连；
		// 外网 Bay 端点走代理。不用 Proxy=nil 硬编码直连，否则外网端点无法走代理。
		client: &http.Client{
			Timeout: 60 * time.Second,
		},
		// execClient 无总超时：Exec 的命令超时由请求体 timeout 字段（300s）与
		// ctx 控制，Client.Timeout 会覆盖整个请求周期，60s 会把长命令掐断。
		execClient: &http.Client{},
	}
}

func (b *ShipyardNeoBooter) Type() BooterType { return BooterRemote }

func (b *ShipyardNeoBooter) IsRunning() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}

// markDeadIfNeeded 反应式检测死沙盒（对齐 astrbot 自动拉取新沙盒行为）：
// 当 Bay 返回 "Sandbox not found"（TTL 到期/会话被删除）时，重置本地 running/
// sandboxID，使下一次 EnsureSession 自动创建一个新沙盒，宿主不做主动健康检测。
func (b *ShipyardNeoBooter) markDeadIfNeeded(err error) {
	if err == nil {
		return
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "sandbox not found") || strings.Contains(s, "\"not_found\"") || strings.Contains(s, "sandbox not_found") {
		b.mu.Lock()
		if b.running {
			b.running = false
			b.sandboxID = ""
			neoLogger.Debug("Shipyard Neo sandbox 已失效（TTL 到期/被删除），重置以便自动拉取新沙盒")
		}
		b.mu.Unlock()
	}
}

// Start boots a sandbox on Bay: resolves the profile, creates the sandbox and
// waits until it is ready. Mirrors ShipyardNeoBooter.boot + _wait_until_ready.
// 锁只在短临界区持有（读不可变配置 / 写回就绪状态）：最长 180 秒的就绪轮询
// 在锁外进行，否则同实例的 Exec/ReadFile/WriteFile 会全部阻塞到就绪或超时。
func (b *ShipyardNeoBooter) Start(ctx context.Context) error {
	b.mu.Lock()
	if b.running {
		b.mu.Unlock()
		return nil
	}
	ep := strings.TrimSpace(b.endpointURL)
	token := b.accessToken
	b.mu.Unlock()

	if ep == "" || ep == "__auto__" {
		// Python auto-starts a Bay Docker container here; we require the user
		// to configure the endpoint explicitly.
		return fmt.Errorf("shipyard_neo_endpoint is empty; set the Bay endpoint URL (or configure access token/endpoint) to use the URL-based sandbox")
	}
	ep = strings.TrimSuffix(ep, "/")

	if token == "" {
		token = discoverBayCredentials()
		if token == "" {
			return fmt.Errorf("shipyard_neo_access_token is empty and no Bay credentials.json was found")
		}
		// 尽早写回，使失败清理路径的 delete 请求带正确的鉴权。
		b.mu.Lock()
		b.accessToken = token
		b.mu.Unlock()
	}

	// Resolve the profile: explicit > best from /v1/profiles > python-default.
	profile, err := b.resolveProfile(ctx, ep)
	if err != nil {
		return err
	}

	body := map[string]interface{}{
		"profile": profile,
		"ttl":     b.ttl,
	}
	resp, err := b.post(ctx, ep, "/v1/sandboxes", body)
	if err != nil {
		return fmt.Errorf("create sandbox: %w", err)
	}
	id, _ := resp["id"].(string)
	if id == "" {
		return fmt.Errorf("create sandbox: response missing id: %v", resp)
	}

	// Readiness gate (mirrors _wait_until_ready): poll until "ready".
	deadline := time.Now().Add(neoReadinessTimeout)
	var caps []string
	for {
		info, err := b.get(ctx, ep, "/v1/sandboxes/"+id, nil)
		if err != nil {
			b.delete(ep, id)
			return fmt.Errorf("sandbox %s readiness check failed: %w", id, err)
		}
		status, _ := info["status"].(string)
		if status == "ready" {
			if raw, ok := info["capabilities"].([]interface{}); ok {
				for _, c := range raw {
					if s, ok := c.(string); ok {
						caps = append(caps, s)
					}
				}
			}
			b.mu.Lock()
			b.sandboxID = id
			b.caps = caps
			b.running = true
			b.mu.Unlock()
			neoLogger.Debug("Shipyard Neo sandbox ready: id=%s profile=%s capabilities=%v", id, profile, caps)
			return nil
		}
		if status == "failed" || status == "expired" {
			b.delete(ep, id)
			return fmt.Errorf("sandbox %s reached terminal state: %s", id, status)
		}
		if time.Now().After(deadline) {
			b.delete(ep, id)
			return fmt.Errorf("sandbox %s did not become ready within %s (last status: %s)", id, neoReadinessTimeout, status)
		}
		select {
		case <-ctx.Done():
			b.delete(ep, id)
			return ctx.Err()
		case <-time.After(neoPollInterval):
		}
	}
}

// resolveProfile mirrors Python's _resolve_profile: user profile > best from
// /v1/profiles (browser preferred, then most capabilities) > python-default.
func (b *ShipyardNeoBooter) resolveProfile(ctx context.Context, ep string) (string, error) {
	if b.profile != "" {
		return b.profile, nil
	}
	resp, err := b.get(ctx, ep, "/v1/profiles", map[string]string{"detail": "true"})
	if err != nil {
		neoLogger.I18nWarn("查询 Bay 配置档失败，回退到 python-default: %v", err)
		return "python-default", nil
	}
	items, _ := resp["items"].([]interface{})
	best := ""
	bestCaps := -1
	bestHasBrowser := false
	for _, it := range items {
		m, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		if id == "" {
			continue
		}
		caps, _ := m["capabilities"].([]interface{})
		hasBrowser := false
		for _, c := range caps {
			if cs, ok := c.(string); ok && cs == "browser" {
				hasBrowser = true
			}
		}
		score := len(caps)
		if best == "" || (hasBrowser && !bestHasBrowser) || (hasBrowser == bestHasBrowser && score > bestCaps) {
			best = id
			bestCaps = score
			bestHasBrowser = hasBrowser
		}
	}
	if best == "" {
		return "python-default", nil
	}
	return best, nil
}

func (b *ShipyardNeoBooter) Stop() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.running {
		return nil
	}
	// Python does not delete the sandbox on normal shutdown; it stays until the
	// Bay TTL cleans it up. Just drop the local reference.
	b.running = false
	neoLogger.Debug("Shipyard Neo sandbox client shut down: id=%s", b.sandboxID)
	return nil
}

// Exec runs a command in the sandbox, mapping the (cmd, args) pair onto the
// Bay shell/python endpoints. Mirrors NeoShellComponent/NeoPythonComponent.
func (b *ShipyardNeoBooter) Exec(ctx context.Context, cmd string, args []string, workdir string) (string, string, int, error) {
	b.mu.Lock()
	running := b.running
	id := b.sandboxID
	ep := b.endpointURL
	b.mu.Unlock()
	if !running || id == "" {
		return "", "", -1, fmt.Errorf("shipyard neo sandbox not running")
	}
	ep = strings.TrimSuffix(strings.TrimSpace(ep), "/")

	// Strip a leading "-c" so both ["-c", body] and [body] call styles work.
	start := 0
	if len(args) > 0 && args[0] == "-c" {
		start = 1
	}
	body := strings.Join(args[start:], " ")

	switch {
	case cmd == "python3" || cmd == "python":
		payload := map[string]interface{}{"code": body, "timeout": 300}
		resp, err := b.execPost(ctx, ep, "/v1/sandboxes/"+id+"/python/exec", payload)
		if err != nil {
			b.markDeadIfNeeded(err)
			return "", "", -1, err
		}
		out, _ := resp["output"].(string)
		errText, _ := resp["error"].(string)
		success, _ := resp["success"].(bool)
		if !success {
			return out, errText, 1, nil
		}
		return out, errText, 0, nil
	default:
		payload := map[string]interface{}{
			"command": body,
			"timeout": 300,
			"cwd":     normalizeNeoCwd(workdir),
		}
		resp, err := b.execPost(ctx, ep, "/v1/sandboxes/"+id+"/shell/exec", payload)
		if err != nil {
			b.markDeadIfNeeded(err)
			return "", "", -1, err
		}
		out, _ := resp["output"].(string)
		errText, _ := resp["error"].(string)
		code := 0
		if ec, ok := resp["exit_code"].(float64); ok {
			code = int(ec)
		} else if success, ok := resp["success"].(bool); ok && !success {
			code = 1
		}
		return out, errText, code, nil
	}
}

// ReadFile reads a text file from the sandbox workspace (paths relative to /workspace).
func (b *ShipyardNeoBooter) ReadFile(ctx context.Context, path string) (string, error) {
	data, err := b.ReadFileBytes(ctx, path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ReadFileBytes downloads raw bytes from the sandbox via the binary download
// endpoint (GET /filesystem/download). The JSON read endpoint returns the file
// as a string field, which corrupts non-UTF-8 data (zip/images).
func (b *ShipyardNeoBooter) ReadFileBytes(ctx context.Context, path string) ([]byte, error) {
	b.mu.Lock()
	running := b.running
	id := b.sandboxID
	ep := b.endpointURL
	b.mu.Unlock()
	if !running || id == "" {
		return nil, fmt.Errorf("shipyard neo sandbox not running")
	}
	ep = strings.TrimSuffix(strings.TrimSpace(ep), "/")
	data, err := b.do(ctx, b.client, ep, http.MethodGet, "/v1/sandboxes/"+id+"/filesystem/download", nil, map[string]string{"path": normalizeNeoPath(path)}, "")
	if err != nil {
		b.markDeadIfNeeded(err)
		return nil, err
	}
	return data, nil
}

// WriteFile writes text content into the sandbox workspace.
func (b *ShipyardNeoBooter) WriteFile(ctx context.Context, path, content string) error {
	// PUT /filesystem/files 把 content 当 JSON 字符串，非法 UTF-8 字节会被
	// encoding/json 替换成 U+FFFD（zip/图片等二进制因此损坏）。检测到非文本
	// 内容时改走 multipart 上传，避免调用方误用文本通道。
	if !utf8.ValidString(content) {
		return b.WriteFileBytes(ctx, path, []byte(content))
	}
	b.mu.Lock()
	running := b.running
	id := b.sandboxID
	ep := b.endpointURL
	b.mu.Unlock()
	if !running || id == "" {
		return fmt.Errorf("shipyard neo sandbox not running")
	}
	ep = strings.TrimSuffix(strings.TrimSpace(ep), "/")
	body := map[string]interface{}{"path": normalizeNeoPath(path), "content": content}
	_, err := b.put(ctx, ep, "/v1/sandboxes/"+id+"/filesystem/files", body)
	if err != nil {
		b.markDeadIfNeeded(err)
	}
	return err
}

// WriteFileBytes uploads arbitrary binary content into the sandbox workspace
// via Bay's multipart endpoint (POST /filesystem/upload), which carries the
// file as raw bytes instead of a JSON string. Used for zip/images and any file
// that is not guaranteed to be valid UTF-8.
func (b *ShipyardNeoBooter) WriteFileBytes(ctx context.Context, path string, content []byte) error {
	b.mu.Lock()
	running := b.running
	id := b.sandboxID
	ep := b.endpointURL
	b.mu.Unlock()
	if !running || id == "" {
		return fmt.Errorf("shipyard neo sandbox not running")
	}
	ep = strings.TrimSuffix(strings.TrimSpace(ep), "/")
	rel := normalizeNeoPath(path)

	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("path", rel); err != nil {
		return err
	}
	fw, err := w.CreateFormFile("file", pathpkg.Base(rel))
	if err != nil {
		return err
	}
	if _, err := fw.Write(content); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}

	// 大文件上传可能超过短请求客户端的 60s 总超时；用无总超时的 execClient，
	// 由调用方 ctx（工具超时/会话超时）决定上限。
	_, err = b.do(ctx, b.execClient, ep, http.MethodPost, "/v1/sandboxes/"+id+"/filesystem/upload", &buf, nil, w.FormDataContentType())
	if err != nil {
		b.markDeadIfNeeded(err)
	}
	return err
}

// normalizeNeoPath converts a sandbox filesystem path into the Bay-relative
// form. The Bay filesystem API only accepts paths relative to /workspace
// (an absolute path like /workspace/x returns "path must be a relative path").
// 宿主侧工具（sandboxResolvePath）与 ListSkills 可能传入绝对路径，这里统一
// 去掉 /workspace 前缀与开头的斜杠。
func normalizeNeoPath(path string) string {
	p := strings.TrimSpace(path)
	p = strings.TrimPrefix(p, SandboxWorkdir)
	p = strings.TrimPrefix(p, "/")
	return p
}

// ListSkills discovers SKILL.md files under /workspace/skills via a shell find.
func (b *ShipyardNeoBooter) ListSkills(ctx context.Context) ([]skills.SandboxCacheEntry, error) {
	out, errText, code, err := b.Exec(ctx, "sh", []string{"-c", "find /workspace/skills -name SKILL.md -o -name skill.md 2>/dev/null"}, SandboxWorkdir)
	if err != nil || code != 0 {
		return nil, fmt.Errorf("list sandbox skills: %s%s", out, errText)
	}
	var entries []skills.SandboxCacheEntry
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		dir := filepath.Base(filepath.Dir(line))
		content, err := b.ReadFile(ctx, line)
		if err != nil {
			continue
		}
		entries = append(entries, skills.SandboxCacheEntry{
			Name:        dir,
			Description: skills.ParseFrontmatterDescription(content),
			Path:        strings.ReplaceAll(line, "\\", "/"),
		})
	}
	return entries, nil
}

// normalizeNeoCwd converts a workdir into a Bay-relative path. Bay treats cwd
// as relative to /workspace, so "/workspace" and "/workspace/x" become "." and
// "x".
func normalizeNeoCwd(workdir string) string {
	wd := strings.TrimSpace(workdir)
	wd = strings.TrimPrefix(wd, SandboxWorkdir)
	wd = strings.TrimPrefix(wd, "/")
	if wd == "" {
		return "."
	}
	return wd
}

// ---- Bay HTTP helpers ----

func (b *ShipyardNeoBooter) do(ctx context.Context, client *http.Client, ep, method, path string, body interface{}, params map[string]string, contentType string) ([]byte, error) {
	var rdr io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			rdr = bytes.NewReader(v)
		case io.Reader:
			rdr = v
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				return nil, err
			}
			rdr = bytes.NewReader(raw)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, ep+path, rdr)
	if err != nil {
		return nil, err
	}
	// 锁内取 token 快照：Start 可能并发发现并写回 accessToken，直接读会与
	// b.mu 保护的写形成数据竞争（`go test -race` 可复现）。
	b.mu.Lock()
	token := b.accessToken
	b.mu.Unlock()
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	q := req.URL.Query()
	for k, v := range params {
		q.Set(k, v)
	}
	req.URL.RawQuery = q.Encode()

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("bay HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, nil
}

func (b *ShipyardNeoBooter) get(ctx context.Context, ep, path string, params map[string]string) (map[string]interface{}, error) {
	data, err := b.do(ctx, b.client, ep, http.MethodGet, path, nil, params, "")
	if err != nil {
		return nil, err
	}
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (b *ShipyardNeoBooter) post(ctx context.Context, ep, path string, body interface{}) (map[string]interface{}, error) {
	data, err := b.do(ctx, b.client, ep, http.MethodPost, path, body, nil, "application/json")
	if err != nil {
		return nil, err
	}
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// execPost issues a POST on the exec client (no overall timeout; cancellation
// follows ctx), used by the shell/python exec endpoints whose commands may run
// up to the request's timeout field (300s).
func (b *ShipyardNeoBooter) execPost(ctx context.Context, ep, path string, body interface{}) (map[string]interface{}, error) {
	data, err := b.do(ctx, b.execClient, ep, http.MethodPost, path, body, nil, "application/json")
	if err != nil {
		return nil, err
	}
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (b *ShipyardNeoBooter) put(ctx context.Context, ep, path string, body interface{}) (map[string]interface{}, error) {
	data, err := b.do(ctx, b.client, ep, http.MethodPut, path, body, nil, "application/json")
	if err != nil {
		return nil, err
	}
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (b *ShipyardNeoBooter) delete(ep, id string) {
	// Use an independent short-timeout context: callers may pass a ctx that is
	// already canceled (e.g. the failure paths in Start), which would make the
	// DELETE fail instantly and leak the remote sandbox until Bay's TTL.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = b.do(ctx, b.client, ep, http.MethodDelete, "/v1/sandboxes/"+id, nil, nil, "")
}

// discoverBayCredentials mirrors _discover_bay_credentials: it looks for a Bay
// api_key in credentials.json under BAY_DATA_DIR, the working directory, or
// ./data.
func discoverBayCredentials() string {
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(os.Getenv("BAY_DATA_DIR"), "credentials.json"),
		filepath.Join(home, ".config", "bay", "credentials.json"),
		"credentials.json",
		filepath.Join("data", "credentials.json"),
	}
	for _, p := range candidates {
		if p == "" {
			continue
		}
		// #nosec G304 -- p is one of a fixed list of local credential paths.
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var m map[string]interface{}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		if key, ok := m["api_key"].(string); ok && key != "" {
			return key
		}
	}
	return ""
}

// Capabilities returns the sandbox profile capability list detected at boot (e.g. "browser").
func (b *ShipyardNeoBooter) Capabilities() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.caps))
	copy(out, b.caps)
	return out
}

// sandboxPath returns the per-sandbox API base after liveness guard.
func (b *ShipyardNeoBooter) sandboxPath() (string, error) {
	b.mu.Lock()
	running, id, ep := b.running, b.sandboxID, b.endpointURL
	b.mu.Unlock()
	if !running || id == "" {
		return "", fmt.Errorf("shipyard neo sandbox not running")
	}
	return strings.TrimSuffix(strings.TrimSpace(ep), "/") + "/v1/sandboxes/" + id, nil
}

// BrowserExec runs one browser automation command (Gull runtime). Mirrors SDK BrowserCapability.exec.
func (b *ShipyardNeoBooter) BrowserExec(ctx context.Context, body map[string]interface{}, timeoutSec int) (string, error) {
	base, err := b.sandboxPath()
	if err != nil {
		return "", err
	}
	data, err := b.do(ctx, b.execClient, base, http.MethodPost, "/browser/exec", body, nil, "application/json")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// BrowserExecBatch runs ordered browser commands in one round-trip. Mirrors SDK BrowserCapability.exec_batch.
func (b *ShipyardNeoBooter) BrowserExecBatch(ctx context.Context, body map[string]interface{}) (string, error) {
	base, err := b.sandboxPath()
	if err != nil {
		return "", err
	}
	data, err := b.do(ctx, b.execClient, base, http.MethodPost, "/browser/exec_batch", body, nil, "application/json")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// BrowserRunSkill replays a released browser skill in this sandbox. Mirrors SDK BrowserCapability.run_skill.
func (b *ShipyardNeoBooter) BrowserRunSkill(ctx context.Context, skillKey string, body map[string]interface{}) (string, error) {
	base, err := b.sandboxPath()
	if err != nil {
		return "", err
	}
	data, err := b.do(ctx, b.execClient, base, http.MethodPost, "/browser/skills/"+url.PathEscape(skillKey)+"/run", body, nil, "application/json")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// GetExecutionHistory lists sandbox execution records. Mirrors SDK Sandbox.get_execution_history.
func (b *ShipyardNeoBooter) GetExecutionHistory(ctx context.Context, params map[string]string) (string, error) {
	base, err := b.sandboxPath()
	if err != nil {
		return "", err
	}
	data, err := b.do(ctx, b.client, base, http.MethodGet, "/history", nil, params, "")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// GetExecution reads one execution history record by id. Mirrors SDK Sandbox.get_execution.
func (b *ShipyardNeoBooter) GetExecution(ctx context.Context, executionID string) (string, error) {
	base, err := b.sandboxPath()
	if err != nil {
		return "", err
	}
	data, err := b.do(ctx, b.client, base, http.MethodGet, "/history/"+url.PathEscape(executionID), nil, nil, "")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// AnnotateExecution patches description/tags/notes on one execution record. Mirrors SDK Sandbox.annotate_execution.
func (b *ShipyardNeoBooter) AnnotateExecution(ctx context.Context, executionID string, body map[string]interface{}) (string, error) {
	base, err := b.sandboxPath()
	if err != nil {
		return "", err
	}
	data, err := b.do(ctx, b.client, base, http.MethodPatch, "/history/"+url.PathEscape(executionID), body, nil, "application/json")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ensure ShipyardNeoBooter implements Booter.
var _ Booter = (*ShipyardNeoBooter)(nil)
