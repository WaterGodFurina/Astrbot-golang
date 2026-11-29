package plugin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	pluginsdk "github.com/WaterGodFurina/Astrbot-go-plugin-sdk/v2"
	grpctransport "github.com/WaterGodFurina/Astrbot-go-plugin-sdk/v2/transport/grpc"
	"github.com/WaterGodFurina/Astrbot-golang/internal/i18n"
	"github.com/WaterGodFurina/Astrbot-golang/internal/log"
	"github.com/WaterGodFurina/Astrbot-golang/internal/pysdk"
	"github.com/WaterGodFurina/Astrbot-golang/internal/toolchain"
	"github.com/hashicorp/go-hclog"
	goplugin "github.com/hashicorp/go-plugin"
	"golang.org/x/mod/module"
)

// logger 供插件运行时与编译相关路径记录日志。
var logger = log.GetDefault().WithComponent("Plugin")

// ErrPluginNotLoaded 是"目标插件当前未运行"的哨兵错误：调用方（闲置休眠
// 清扫、失败插件清理）用 errors.Is 判定该预期状态，避免脆弱的错误字符串
// 比对（曾用 err.Error() == "plugin X not loaded" 与 strings.Contains）。
var ErrPluginNotLoaded = errors.New("plugin not loaded")

// startTimeout bounds the go-plugin handshake; go-plugin itself does not time out the handshake, so Load enforces one. 30s tolerates a slow/loaded host (the Python bridge may spend >15s in dependency_check/bridge_init).
const startTimeout = 30 * time.Second

// startRetryCount / startRetryInterval retry a failed handshake (e.g. the
// shared Python Runtime) automatically: 3 retries, 5s apart.
const (
	startRetryCount    = 3
	startRetryInterval = 5 * time.Second
)

// registerTimeout bounds the first Register RPC: Python plugins lazily pip-install missing dependencies during import (single-digit seconds per package), which the 30s handshake budget cannot absorb on a cold venv.
const registerTimeout = 90 * time.Second

// startInstanceMu serializes startInstance: SDK-side hostPluginID is a process-global that gets clobbered across concurrent Loads, breaking identity isolation between plugins.
var startInstanceMu sync.Mutex

// cleanupTimeout bounds the graceful Cleanup RPC before force-killing.
const cleanupTimeout = 5 * time.Second

// pluginHookRPCTimeout bounds each lifecycle-hook RPC so a hung plugin cannot block Unload/SetEnabled forever and cascade-freeze all manifest operations.
const pluginHookRPCTimeout = 30 * time.Second

// restartBudgetResetWindow resets the crash-restart budget after this idle gap so low-frequency crashes don't get permanently banned (only consecutive/ recent crashes count).
const restartBudgetResetWindow = 10 * time.Minute

// DefaultIdleUnloadMinutes is the single source of truth for the idle-unload threshold applied when sleep is enabled but no threshold is configured yet.
const DefaultIdleUnloadMinutes = 10

type PluginInstance struct {
	ID        string
	Name      string
	Version   string
	Binary    string
	StartedAt time.Time

	// Language is "go" (compiled binary) or "python" (source tree).
	Language string
	// Runtime is the plugin execution mode: ""/"grpc" = isolated subprocess
	// (go-plugin + gRPC, default), "native" = in-process .so/.dll loaded via
	// the Native runtime (no process isolation), "python-shared" = loads into a
	// shared multi-tenant Python Runtime (one process hosts N plugins).
	Runtime string
	// shared 标记本实例运行在共享 Runtime（python-shared）中：其 Client 是
	// Runtime 级共享连接上的 per-plugin 视图，raw 为 nil——teardown 只经
	// ManagePlugin 卸载单插件，绝不 kill 共享进程。
	shared bool
	// DisplayName / ShortDesc are display metadata from the packaged plugin manifest, surfaced to the WebUI.
	DisplayName string
	ShortDesc   string

	// Client is the typed gRPC client (nil while the plugin is idle-sleeping; the tool registry keeps the entry so an LLM tool call can EnsureLoaded to wake).
	Client pluginsdk.PluginClient
	// Meta is the plugin's Register() response snapshot (handlers + config schema); retained while sleeping so handlers can be re-bridged.
	Meta *pluginsdk.PluginInfo

	// toolsMu guards toolsCache/toolsLoaded: the live snapshot of LLM function tools. Registered during start (Context.add_llm_tools) and refreshed via ListTools RPC; a reloaded instance starts empty and re-fetches.
	toolsMu     sync.Mutex
	toolsCache  []pluginsdk.ToolDesc
	toolsLoaded bool
	// toolsRefreshedAtNano timestamps the last RefreshTools success; used by ToolsFreshWithin to skip redundant ListTools RPCs within the TTL.
	toolsRefreshedAtNano atomic.Int64

	mu  sync.Mutex
	raw *goplugin.Client // go-plugin process client
	// pgid is the plugin child-process group id (= direct child pid when Setpgid). Teardown uses it to reclaim the whole tree (incl. re-spawned children), preventing orphans after host exit; 0 = not recorded.
	pgid     int
	stopped  bool // set before intentional kill (suppresses restart)
	restarts int  // consecutive crash-restart count for this instance
	// handshakePort is the go-plugin handshake port (allocated by allocPluginPort); returned on teardown/failed-start to prevent port exhaustion from repeated crash-restarts.
	handshakePort uint
	// lastRestartAt timestamps the last crash-restart for resetBudget's timed decay.
	lastRestartAt time.Time
	failed        error // set when the plugin is marked failed

	// lastActiveNano records the last host→plugin RPC (command/filter/hook/tool) as UnixNano, for idle-unload decisions.
	lastActiveNano atomic.Int64

	// activeRPC counts in-flight host→plugin RPCs (managed by RPCGuard). Idle sweep skips plugins with activeRPC>0 so a running command/tool isn't killed mid-flight.
	activeRPC atomic.Int64

	// owner is the owning SubprocessManager; written back after RefreshTools succeeds for the tool registry.
	owner *SubprocessManager

	// statusMu guards the Python status mirror (板块 5): Python 是 Python 插件
	// 生命周期/健康状态的权威来源，Go 只做镜像（HealthCheck RPC 拉取）。
	statusMu       sync.RWMutex
	pyState        string  // PluginStatus.state（ACTIVE/IDLE/SLEEPING/...）
	pyHealth       string  // PluginStatus.health（NORMAL/DEGRADED/UNHEALTHY/...）
	pyError        string  // PluginStatus.error
	pyLastActivity float64 // PluginStatus.last_activity（Unix 秒）
	pyGeneration   int64   // PluginStatus.generation
	pyStatusSeen   bool    // 是否已成功拉到过状态（区分空镜像）
	// pyNormalSince 是「连续 NORMAL」观察窗口起点（方案第 7 节）：仅在健康
	// 状态为 NORMAL 时推进；一旦 DEGRADED/UNHEALTHY 立即清零，再次 NORMAL
	// 重新计时。零值 = 当前不在连续 NORMAL 窗口内。绝不能用 StartedAt 代替
	// ——插件可能启动成功 5 秒后才崩溃。
	pyNormalSince time.Time
}

// SubprocessManager manages plugin instances across runtimes: isolated child processes (go-plugin + gRPC), the shared multi-tenant Python Runtime, and in-process Native .so plugins. gRPC child processes can be fully terminated so memory + handles are reclaimed by the OS and a crash can't take the host down (crashed plugins restart with backoff); Native plugins share the host address space and are resident for the process lifetime.
type SubprocessManager struct {
	mu        sync.RWMutex
	instances map[string]*PluginInstance
	failures  map[string]error
	// opMu serializes each plugin's lifecycle (Reload/Unload/crash-restart); a sync.Map avoids refcount churn. Entries live forever (≈#plugins seen, tens) — a few bytes each, acceptable.
	opMu sync.Map // map[string]*sync.Mutex

	toolchain *toolchain.Toolchain
	compiler  *Compiler
	dataDir   string
	// logLevels stores per-plugin log-level overrides (data/plugin_log_levels.json).
	logLevels *logLevels
	ctx       context.Context
	cancel    context.CancelFunc
	// gen is the "instance-table generation" marker: Shutdown swaps to a new table and bumps gen; restart discards an instance if its gen != current (table was swapped out under it).
	gen uint64
	// manifestMu serializes the read→edit→write of the plugin manifest file (recordInstall/SetEnabled/BindSource/ReinstallSource/Uninstall) to avoid concurrent lost updates; m.mu instead guards the in-memory instances map.
	manifestMu sync.Mutex
	// manifestCacheMu guards the read-only manifest cache (mtime-invalidated). High-frequency per-plugin readers (repoURLFor/IdleUnload) reuse one parse to avoid N+1 disk reads.
	manifestCacheMu sync.Mutex
	manifestCache   *Manifest
	manifestCacheAt time.Time
	// docMu guards docFetchCache (remote README/CHANGELOG fetch results incl. negative cache). TTL-bounded so GitHub outages don't hard-block the details page, but transient failures retry later.
	docMu         sync.Mutex
	docFetchCache map[string]docCacheEntry

	// nativeRebuildMu guards nativeRebuilds: the async recompile state for
	// Native (.so) plugins whose library failed to load (e.g. after a Go
	// version bump the prebuilt .so is ABI-incompatible). The host never blocks
	// startup/WebUI on the rebuild; the WebUI surfaces the state as a popup.
	nativeRebuildMu sync.Mutex
	nativeRebuilds  map[string]*NativeRebuildStatus

	// githubProxy prefixes git clone URLs for GitHub acceleration (e.g. https://ghfast.top/).
	githubProxy string

	// pipIndex / pipArgs are the PyPI mirror + extra pip args for Python deps (config pypi_index_url / pip_install_arg); empty pipIndex falls back to pysdk.PyPIIndex().
	pipIndex string
	pipArgs  []string

	// pipDepsMode is the host venv deps mode (config python_deps_install_mode: "lazy" core-only, "full" all, "" = unset → lazy). Passed to pysdk venv provisioning.
	pipDepsMode string

	// toolRegMu guards toolRegistry (tool name → plugin id + desc). Idle-unloaded plugins are removed from `instances` but their entries stay — an LLM tool call looks up the registry and EnsureLoads to wake the plugin. Only real unload/disable clears entries.
	toolRegMu    sync.RWMutex
	toolRegistry map[string]toolRegEntry

	// handlerMetaMu guards handlerMeta (plugin id → Register metadata snapshot). Idle-unloaded plugins are removed from `instances` but metadata stays so RebridgePlugins can rebuild their star handlers (commands/filters/hooks); sleeping plugins stay visible to Dashboard + auto-wake on call. Only real unload/disable clears entries.
	handlerMetaMu sync.RWMutex
	handlerMeta   map[string]*pluginsdk.PluginInfo

	// pythonEnv is the resolved Python subprocess env (interpreter + SDK dir); lazily set on first Python plugin start (may create venv + install deps). nil = not yet resolved.
	pythonEnv *pysdk.RuntimeEnv
	// sharedRTMgr 管理 python-shared 共享 Runtime 进程（单进程承载 N 插件）；懒初始化。nil = 尚未使用共享模式。
	sharedRTMgr *PythonRuntimeManager
	// pythonEnvMu only guards pythonEnv (not the full manager lock) because provisioning can take minutes; holding m.mu then would block Get/List/Load/Unload/idle-sweep/restart during first Python plugin boot.
	pythonEnvMu sync.Mutex

	// AutoRestart enables automatic restart of crashed plugins.
	AutoRestart bool
	// MaxRestarts caps total start chances: 1 initial + at most MaxRestarts-1 auto-restarts before marked failed (handleExit trips count >= MaxRestarts counts as failed).
	MaxRestarts int
	// RestartBaseDelay is the base backoff before the first restart (scaled linearly per consecutive crash).
	RestartBaseDelay time.Duration
	// PollInterval is the process-exit polling interval for crash detection.
	PollInterval time.Duration
	// OnInstancesChanged fires after a plugin instance is replaced (e.g. crash-restart) so the host can re-bridge handlers.
	OnInstancesChanged func()
	// MinPort / MaxPort bound the go-plugin handshake listener port range (default 10000-25000); tests use an isolated range to avoid clashing with a live host.
	MinPort int
	MaxPort int

	// idleUnload is the idle auto-unload threshold (0 = disabled); plugins idle past it are auto-unloaded (OS reclaims memory) and lazily re-loaded on next trigger — a process-pool for embedded/low-memory hosts.
	idleUnload   time.Duration
	scanInterval time.Duration // idle sweep interval (default 1m; tests may inject)
	// defaultIdleMinutes 是「开启休眠但未设独立阈值」时回填的默认分钟数
	//（config plugin_unload_timeout_minutes；0 = 用 DefaultIdleUnloadMinutes）。
	// defaultIdleTimeoutMinutes 是 ACTIVE→IDLE 的观察阈值（config
	// plugin_idle_timeout_minutes，0 = 不单独观察，直接按卸载阈值）。
	defaultIdleMinutes        int
	defaultIdleTimeoutMinutes int

	// hostCapabilities is the host-advertised capability set injected via ASTRBOT_HOST_CAPABILITIES into Python subprocesses (platform adapter ids + fixed caps llm/send_message/react/t2i/config/web); queried by plugin-side HostBridge.has().
	hostCapabilities []string

	// sessionWaitMu guards sessionWaitReg (waitID → plugin/umo), written by HostService.RegisterSessionWait and read by SessionWaitStage.
	sessionWaitMu  sync.Mutex
	sessionWaitReg map[string]*sessionWaitEntry

	// bridgeHooksMu guards bridgeHooks (instance id → hook-name set). Registered by the Python SDK botpy/telegram compat layer via HostService.RegisterBridgeHook; dispatched per inbound event via pipeline.dispatchBridgeHooks. Empty = common no-op path.
	bridgeHooksMu sync.RWMutex
	bridgeHooks   map[string]map[string]struct{}
}

// Touch marks the plugin as active (called before/after every RPC into the plugin); drives idle unload decisions.
func (inst *PluginInstance) Touch() {
	inst.lastActiveNano.Store(time.Now().UnixNano())
}

// BackdateIdle 将活跃时间回拨 d（测试专用：模拟"已闲置超过阈值"， 免去真实等待）。
func (inst *PluginInstance) BackdateIdle(d time.Duration) {
	inst.lastActiveNano.Store(time.Now().Add(-d).UnixNano())
}

// RPCGuard marks the start of a host→plugin RPC (Touch + in-flight counter) and returns the end-of-RPC function. 用法：defer inst.RPCGuard()()。闲置清扫 会跳过 activeRPC>0 的插件，确保长时间运行的命令/工具不被误判为空闲。
func (inst *PluginInstance) RPCGuard() func() {
	inst.Touch()
	inst.activeRPC.Add(1)
	return func() { inst.activeRPC.Add(-1) }
}

// RPCGuardPassive 与 RPCGuard 相同，但不刷新活动时间（lastActiveNano）。 用于过滤器/钩子等被动广播：既要防止"执行中被回收"，又不能令被动流量 阻止带 filter/hook 的插件闲置休眠。
func (inst *PluginInstance) RPCGuardPassive() func() {
	inst.activeRPC.Add(1)
	return func() { inst.activeRPC.Add(-1) }
}

// LastActive returns the last activity time (zero if never touched).
func (inst *PluginInstance) LastActive() time.Time {
	return time.Unix(0, inst.lastActiveNano.Load())
}

// IsIdle reports whether the plugin has been inactive for longer than idle.
func (inst *PluginInstance) IsIdle(now time.Time, idle time.Duration) bool {
	last := inst.LastActive()
	return !last.IsZero() && now.Sub(last) > idle
}

// RefreshTools 经 ListTools RPC 拉取插件当前的 LLM 函数工具列表并缓存。 插件工具在实例化阶段注册（Context.add_llm_tools），晚于 Register 的 Meta.Tools 快照——宿主在首次 collectPluginTools 时调用本方法刷新。 RPC 失败时保留旧缓存（nil 则回退 Meta.Tools）。成功后同步更新管理器的 工具注册表（工具名 → 插件），供休眠插件按名唤醒分发。
func (inst *PluginInstance) RefreshTools(ctx context.Context) {
	if inst.Client == nil {
		return
	}
	rpcCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	tools, err := inst.Client.ListTools(rpcCtx)
	cancel()
	if err != nil {
		logger.I18nWarn("插件 %s ListTools 失败: %v", inst.ID, err)
		return
	}
	inst.toolsMu.Lock()
	inst.toolsCache = tools
	inst.toolsLoaded = true
	inst.toolsRefreshedAtNano.Store(time.Now().UnixNano())
	inst.toolsMu.Unlock()
	if m := inst.owner; m != nil {
		m.setPluginTools(inst.ID, tools)
	}
}

// ToolsFreshWithin reports whether the tools list was refreshed by ListTools within dur, so callers can skip redundant refresh RPCs.
func (inst *PluginInstance) ToolsFreshWithin(dur time.Duration) bool {
	last := time.Unix(0, inst.toolsRefreshedAtNano.Load())
	return !last.IsZero() && time.Since(last) < dur
}

// ToolsSnapshot 返回插件当前的 LLM 工具列表：优先使用 ListTools 缓存 （RefreshTools 拉取）；未拉取过则回退 Register 元数据快照（Meta.Tools）。 返回的切片不可修改。
func (inst *PluginInstance) ToolsSnapshot() []pluginsdk.ToolDesc {
	inst.toolsMu.Lock()
	defer inst.toolsMu.Unlock()
	if inst.toolsLoaded && inst.toolsCache != nil {
		return inst.toolsCache
	}
	if inst.Meta != nil {
		return inst.Meta.Tools
	}
	return nil
}

// RefreshStatus 通过 HealthCheck RPC 拉取插件上报的状态（板块 5），写入
// Python 状态镜像。Python 是状态的权威来源，Go 只做镜像。resp.Plugins 中
// 按 plugin_id 匹配本实例（单插件进程 plugins 含自身；共享 Runtime 汇总）。
// 失败静默（镜像保持上次值），不阻断调用方。
func (inst *PluginInstance) RefreshStatus(ctx context.Context) {
	if inst.Client == nil {
		return
	}
	rpcCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	resp, err := inst.Client.HealthCheck(rpcCtx)
	cancel()
	if err != nil {
		logger.I18nWarn("插件 %s HealthCheck 失败: %v", inst.ID, err)
		return
	}
	var matched *pluginsdk.PluginStatus
	for i := range resp.Plugins {
		ps := &resp.Plugins[i]
		// 单插件进程可能不带 plugin_id（空），此时视为自身。共享 Runtime
		// 的 HealthCheck 汇总全部租户，空 plugin_id 的条目归属不明——
		// 回退匹配会造成跨插件状态串扰，仅在非共享（单插件进程）时生效。
		if ps.PluginID == inst.ID || (ps.PluginID == "" && !inst.shared) {
			matched = ps
			break
		}
	}
	if matched == nil {
		return
	}
	inst.statusMu.Lock()
	inst.pyState = matched.State
	inst.pyHealth = matched.Health
	inst.pyError = matched.Error
	inst.pyLastActivity = matched.LastActivity
	inst.pyGeneration = matched.Generation
	inst.pyStatusSeen = true
	// 连续 NORMAL 观察窗口（方案第 7 节）：NORMAL 且尚未计时则开始计时；
	// 任何非 NORMAL 立即清零（下次 NORMAL 重新计时）。用状态拉取结果推进，
	// 而非 StartedAt，避免「启动即 NORMAL」的假恢复。
	inst.pyNormalSince = updateNormalSince(inst.pyNormalSince, matched.Health, time.Now())
	health := inst.pyHealth
	errStr := inst.pyError
	inst.statusMu.Unlock()

	// Runtime 心跳观察（方案第 6 节）：连接存活但心跳停滞 = Runtime 疑似 hang。
	// 只告警不擅自重启（避免误判；进程真实退出由 watchSharedRuntime 处理）。
	if inst.shared {
		if hb := resp.RuntimeHeartbeat; hb > 0 {
			if lag := time.Since(time.Unix(int64(hb), 0)); lag > 90*time.Second {
				logger.I18nWarn("共享 Runtime 心跳停滞 %v（疑似卡死，连接仍存活）", lag.Round(time.Second))
			}
		}
	}

	// 板块 6：Python Watchdog 上报 UNHEALTHY → Go Runtime Manager 立即持久化
	// ISOLATION_PENDING（不能等迁移完成再写——Runtime 随后崩溃会丢失该状态）。
	if health == HealthUnhealthy && inst.owner != nil {
		if err := inst.owner.MarkIsolationPending(inst.ID, errStr); err != nil {
			logger.I18nWarn("插件 %s 持久化隔离状态失败: %v", inst.ID, err)
		} else {
			logger.I18nWarn("插件 %s 上报 UNHEALTHY，已标记 ISOLATION_PENDING", inst.ID)
			// 方案第 4 节：Go Runtime Manager 收到 UNHEALTHY → 迁移到独立
			// python-grpc 进程（复用既有进程隔离，不另建 Worker）。仅对当前
			// 运行在共享 Runtime 的插件执行；迁移后 current=python-grpc、
			// state=ISOLATED。异步执行避免阻塞状态拉取循环。
			if inst.shared {
				go inst.owner.migrateToIsolated(inst.ID)
			}
		}
		return
	}
	// 恢复（方案第 7 节「去隔离」+ 观察窗口）：曾隔离/待恢复、且当前实际运行
	// 在独立 python-grpc 且**连续** NORMAL 达观察窗口的插件，清除隔离标记并
	// 迁回共享 Runtime。必须用「连续 NORMAL 起点」而非 StartedAt：插件可能
	// 启动成功后反复 UNHEALTHY/恢复，StartedAt 计满 5 分钟并不代表这 5 分钟
	// 一直健康。
	if inst.owner != nil && inst.Runtime == "python-grpc" && !inst.shared && health == HealthNormal {
		if _, _, pending := inst.owner.PluginHealthStateOf(inst.ID); pending {
			inst.statusMu.RLock()
			normalSince := inst.pyNormalSince
			inst.statusMu.RUnlock()
			if recoveryWindowElapsed(normalSince, time.Now()) {
				go inst.owner.migrateBackToShared(inst.ID)
			}
		}
	}
}

// StatusMirror 返回状态镜像快照（python_state/python_health/last_activity/
// generation/error），供 ListInfo 展示。seen=false 表示尚未拉到过状态。
func (inst *PluginInstance) StatusMirror() (state, health, errStr string, lastActivity float64, generation int64, seen bool) {
	inst.statusMu.RLock()
	defer inst.statusMu.RUnlock()
	return inst.pyState, inst.pyHealth, inst.pyError, inst.pyLastActivity, inst.pyGeneration, inst.pyStatusSeen
}

// docFetchCacheTTL 是远程文档拉取结果（含负面）的缓存时长。
const docFetchCacheTTL = 5 * time.Minute

// toolRegEntry 是工具注册表条目：工具名 → 所属插件 + 最新描述。
type toolRegEntry struct {
	PluginID string
	Desc     *pluginsdk.ToolDesc
}

// setPluginTools 用插件的最新工具列表整体替换该插件在注册表中的条目 （RefreshTools 成功后调用；同一插件旧工具名被清除）。
func (m *SubprocessManager) setPluginTools(id string, tools []pluginsdk.ToolDesc) {
	m.toolRegMu.Lock()
	defer m.toolRegMu.Unlock()
	if m.toolRegistry == nil {
		m.toolRegistry = make(map[string]toolRegEntry)
	}
	// 先清掉该插件旧条目（工具可能被插件动态增删）
	for name, e := range m.toolRegistry {
		if e.PluginID == id {
			delete(m.toolRegistry, name)
		}
	}
	for i := range tools {
		t := tools[i]
		if t.Name == "" {
			continue
		}
		m.toolRegistry[t.Name] = toolRegEntry{PluginID: id, Desc: &t}
	}
}

// removePluginTools 清除某插件的全部注册表条目（真实卸载/禁用时调用； 闲置休眠保留，保证工具调用能按名唤醒）。
func (m *SubprocessManager) removePluginTools(id string) {
	m.toolRegMu.Lock()
	defer m.toolRegMu.Unlock()
	for name, e := range m.toolRegistry {
		if e.PluginID == id {
			delete(m.toolRegistry, name)
		}
	}
}

// RegisterBridgeHook 幂等注册实例 instID 的一个桥接钩子（botpy/telegram 兼容层经 HostService.RegisterBridgeHook 调用）。注册后宿主管线每收到入站 消息即向该钩子推送序列化事件。
func (m *SubprocessManager) RegisterBridgeHook(instID, hookName string) {
	if m == nil || instID == "" || hookName == "" {
		return
	}
	m.bridgeHooksMu.Lock()
	set := m.bridgeHooks[instID]
	if set == nil {
		set = make(map[string]struct{})
		m.bridgeHooks[instID] = set
	}
	set[hookName] = struct{}{}
	m.bridgeHooksMu.Unlock()
}

// UnregisterBridgeHook 幂等注销实例 instID 的一个桥接钩子；该实例无剩余 钩子时移除其键。
func (m *SubprocessManager) UnregisterBridgeHook(instID, hookName string) {
	if m == nil || instID == "" || hookName == "" {
		return
	}
	m.bridgeHooksMu.Lock()
	if set := m.bridgeHooks[instID]; set != nil {
		delete(set, hookName)
		if len(set) == 0 {
			delete(m.bridgeHooks, instID)
		}
	}
	m.bridgeHooksMu.Unlock()
}

// BridgeHookSnapshot 返回桥接钩子注册表的快照（实例 ID → hook 名切片）。 注册表为空时返回 nil，调用方可据此快速返回，零额外开销。
func (m *SubprocessManager) BridgeHookSnapshot() map[string][]string {
	if m == nil {
		return nil
	}
	m.bridgeHooksMu.RLock()
	defer m.bridgeHooksMu.RUnlock()
	if len(m.bridgeHooks) == 0 {
		return nil
	}
	out := make(map[string][]string, len(m.bridgeHooks))
	for instID, set := range m.bridgeHooks {
		names := make([]string, 0, len(set))
		for name := range set {
			names = append(names, name)
		}
		out[instID] = names
	}
	return out
}

// removePluginBridgeHooks 清除某实例的全部桥接钩子条目（真实卸载/禁用时 调用，防止向已终止进程推送）。
func (m *SubprocessManager) removePluginBridgeHooks(id string) {
	if m == nil || id == "" {
		return
	}
	m.bridgeHooksMu.Lock()
	delete(m.bridgeHooks, id)
	m.bridgeHooksMu.Unlock()
}

// setHandlerMeta 记录插件 id → Register 元数据（startInstance 注册成功时 调用；reload/唤醒/崩溃重启的新实例会覆盖旧条目）。meta 为 nil 时删除。
func (m *SubprocessManager) setHandlerMeta(id string, meta *pluginsdk.PluginInfo) {
	m.handlerMetaMu.Lock()
	defer m.handlerMetaMu.Unlock()
	if meta == nil {
		delete(m.handlerMeta, id)
		return
	}
	m.handlerMeta[id] = meta
}

// removeHandlerMeta 清除某插件的 handler 元数据（真实卸载/禁用时调用； 闲置休眠保留，供 RebridgePlugins 重建休眠插件 handler）。
func (m *SubprocessManager) removeHandlerMeta(id string) {
	m.handlerMetaMu.Lock()
	defer m.handlerMetaMu.Unlock()
	delete(m.handlerMeta, id)
}

// HandlerMetaByID 返回插件 id 的 Register 元数据（含休眠插件），未加载过 或已真实卸载返回 nil。
func (m *SubprocessManager) HandlerMetaByID(id string) *pluginsdk.PluginInfo {
	m.handlerMetaMu.RLock()
	defer m.handlerMetaMu.RUnlock()
	return m.handlerMeta[id]
}

// ToolOwner 返回注册了工具 name 的插件 id（running 或休眠中），未注册返回 ("", false)。
func (m *SubprocessManager) ToolOwner(name string) (string, bool) {
	m.toolRegMu.RLock()
	defer m.toolRegMu.RUnlock()
	e, ok := m.toolRegistry[name]
	if !ok {
		return "", false
	}
	return e.PluginID, true
}

// AllPluginTools 返回全部已注册插件工具（含休眠插件；running 插件的条目 由 RefreshTools 保持最新）。供 collectPluginTools 注入 LLM 工具列表。
func (m *SubprocessManager) AllPluginTools() []toolRegEntry {
	m.toolRegMu.RLock()
	defer m.toolRegMu.RUnlock()
	out := make([]toolRegEntry, 0, len(m.toolRegistry))
	for _, e := range m.toolRegistry {
		out = append(out, e)
	}
	return out
}

// docCacheEntry 是一次远程文档拉取的结果（成功为内容，失败为空串）。
type docCacheEntry struct {
	content string
	ts      time.Time
}

// NewSubprocessManager creates the subprocess plugin manager.
func NewSubprocessManager(tc *toolchain.Toolchain, dataDir string) *SubprocessManager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &SubprocessManager{
		instances:        make(map[string]*PluginInstance),
		failures:         make(map[string]error),
		docFetchCache:    make(map[string]docCacheEntry),
		toolRegistry:     make(map[string]toolRegEntry),
		handlerMeta:      make(map[string]*pluginsdk.PluginInfo),
		sessionWaitReg:   make(map[string]*sessionWaitEntry),
		bridgeHooks:      make(map[string]map[string]struct{}),
		nativeRebuilds:   make(map[string]*NativeRebuildStatus),
		logLevels:        newLogLevels(dataDir),
		toolchain:        tc,
		compiler:         NewCompiler(tc),
		dataDir:          dataDir,
		ctx:              ctx,
		cancel:           cancel,
		AutoRestart:      true,
		MaxRestarts:      5,
		RestartBaseDelay: time.Second,
		PollInterval:     500 * time.Millisecond,
	}
	// 闲置清扫循环常驻运行（每插件独立判定，见 sweepIdlePlugins）： 全局默认阈值可关闭，但带独立分钟配置的插件仍需被周期性扫描。
	go m.idleSweepLoop()
	return m
}

// lockOp acquires the per-plugin lifecycle lock for id and returns a release function. Callers must release via defer. 同 id 的 Reload/Unload/崩溃重启 通过该互斥串行化；不同 id 之间互不阻塞。
func (m *SubprocessManager) lockOp(id string) func() {
	l, _ := m.opMu.LoadOrStore(id, &sync.Mutex{})
	mu := l.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// SetGitHubProxy 设置插件 git clone 的 GitHub 加速地址（config github_proxy）。
func (m *SubprocessManager) SetGitHubProxy(url string) {
	m.githubProxy = url
}

// SetPipConfig 注入 Python 插件依赖安装的 PyPI 镜像（pypi_index_url）与 额外 pip 参数（pip_install_arg）。空 index 回退 pysdk.PyPIIndex()（env/ 默认镜像）；args 按空白拆分为多个参数。
func (m *SubprocessManager) SetPipConfig(indexURL, extraArgs string) {
	m.pipIndex = strings.TrimSpace(indexURL)
	if t := strings.TrimSpace(extraArgs); t != "" {
		m.pipArgs = strings.Fields(t)
	} else {
		m.pipArgs = nil
	}
}

// SetPipDepsMode 注入宿主 venv 依赖分层模式（config python_deps_install_mode："lazy" 核心层 / "full" 全量 / ""=用户未选择过）。 运行期供给与安装期供给共用；lifecycle 启动接线与 dashboard 弹窗持久化后 各调用一次。空值按 pysdk 侧默认（lazy）。
func (m *SubprocessManager) SetPipDepsMode(mode string) {
	m.pipDepsMode = strings.TrimSpace(mode)
}

// SetHostCapabilities 设置宿主向 Python 插件公开的能力集合（平台适配器 ID + 固定能力）。传入的能力在 Python 插件子进程启动时经 ASTRBOT_HOST_CAPABILITIES 环境变量注入，插件侧用 HostBridge.has() 查询。 启动与平台重载后由宿主调用；对已运行中的插件进程，能力在其下次重启 （reload/崩溃重启/闲置唤醒）时生效。
func (m *SubprocessManager) SetHostCapabilities(caps []string) {
	m.mu.Lock()
	m.hostCapabilities = append([]string(nil), caps...)
	m.mu.Unlock()
}

// hostCapabilitiesSnapshot 返回当前宿主能力集合的副本（空 slice = 未设置）。
func (m *SubprocessManager) hostCapabilitiesSnapshot() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]string(nil), m.hostCapabilities...)
}

// SetGoConfig 注入插件编译的 Go 包仓库地址（goproxy）与额外构建参数（goflags）， 转发给内部的 Compiler。
func (m *SubprocessManager) SetGoConfig(goproxy, goflags string) {
	if m.compiler != nil {
		m.compiler.SetGoConfig(goproxy, goflags)
	}
}

// GoInstall installs a Go module/binary into the toolchain's GOPATH/bin using the bundled (or system) go toolchain — the Go equivalent of "pip install". pkg may include a version suffix (e.g. "github.com/x/y@latest"); an explicit "@latest" is appended when absent. It returns the combined command output.
func (m *SubprocessManager) GoInstall(ctx context.Context, pkg, goproxy string) (string, error) {
	if m.toolchain == nil {
		return "", fmt.Errorf("go 工具链不可用")
	}
	bin, err := m.toolchain.GoBin()
	if err != nil {
		return "", err
	}
	if pkg = strings.TrimSpace(pkg); pkg == "" {
		return "", fmt.Errorf("模块名不能为空")
	}
	if strings.HasPrefix(pkg, "-") {
		return "", fmt.Errorf("非法模块名 %q（不允许以 '-' 开头）", pkg)
	}
	if i := strings.Index(pkg, "@"); i > 0 {
		if err := module.CheckPath(pkg[:i]); err != nil {
			return "", fmt.Errorf("非法模块路径: %w", err)
		}
	}
	if !strings.Contains(pkg, "@") {
		pkg += "@latest"
	}
	extra := map[string]string{}
	if strings.TrimSpace(goproxy) != "" {
		extra["GOPROXY"] = strings.TrimSpace(goproxy)
	}
	cmd := exec.CommandContext(ctx, bin, "install", pkg) // #nosec G204 -- 运行 go install 安装用户指定模块（插件安装核心）; nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
	cmd.Env = m.toolchain.BuildEnv(extra)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// applyGitHubProxy 对 github.com 的 git 源 URL 应用加速前缀（如 ghfast.top）。
func (m *SubprocessManager) applyGitHubProxy(source string) string {
	if m.githubProxy == "" {
		return source
	}
	if strings.HasPrefix(source, "https://github.com/") {
		return strings.TrimRight(m.githubProxy, "/") + "/" + source
	}
	return source
}

// InstallOptions configures InstallFromSource.
type InstallOptions struct {
	// IgnoreRisk skips the static-scan risk gate and installs the plugin even when risky imports are found (user explicitly confirmed on the WebUI).
	IgnoreRisk bool
	// Progress receives toolchain download progress (bytes) during the first plugin build, when the bundled Go has to be downloaded (~150-200MB).
	Progress func(downloaded, total int64)

	// Stage receives human-readable phase changes during install (e.g. "下载 C 编译器 (zig)…" / "下载 Go 工具链…" / "编译插件…") so the WebUI can show what the install is doing while progress bytes are 0.
	Stage func(text string)

	// Install source metadata persisted into the manifest so the WebUI can offer reinstall / change-source. installMethod is one of "market", "repository", "url" or "upload"; registryURL/marketPluginID describe a marketplace binding, repo/downloadURL the actual fetch targets.
	InstallMethod  string
	RegistryURL    string
	RegistryName   string
	MarketPluginID string
	Repo           string
	DownloadURL    string

	// CCChoice carries the user's answer to a cgo C-compiler prompt (one of "gcc" / "clang" / "zig_cc" / "cancel"). It is only meaningful when the plugin declares cgo and the host needs to pick a compiler; empty means no decision has been made yet (→ a CCompilerPromptError is returned).
	CCChoice string

	// PythonRuntimePreference 是 Python 插件的**首选运行方式**（"shared" 共享
	// 进程，推荐 / "grpc" 独立进程；空 = 默认 shared）。仅 Python 插件生效，
	// 写入 manifest.RuntimePreferred。注意：isolated 不是用户选项——它是
	// Watchdog 在故障时把 shared 插件迁移到独立进程后派生的状态。
	PythonRuntimePreference string

	// RuntimeChoice 是运行方式选择弹窗（RuntimePromptPluginRuntime）回传的
	// 原始选择，随插件语言解释：Go → "grpc"/"native"；Python → "shared"/"grpc"。
	// 空 = 用户尚未选择（首次安装会触发弹窗）。与 PythonRuntimePreference /
	// Native 的关系：InstallFromSource 探测语言后按语言把它映射到
	// PythonRuntimePreference（Python）或 Native（Go）。
	RuntimeChoice string

	// PromptRuntime 标记本次安装来自 WebUI 交互路径：首次安装且 RuntimeChoice
	// 为空时返回 RuntimePromptPluginRuntime 让前端弹运行方式选择。测试/插件
	// 反向安装/headless 不设置，静默用默认值。
	PromptRuntime bool

	// ZigCCMirror 是用户在 C 编译器弹窗里选择的 zig cc 下载镜像基地址
	//（github 加速镜像选择同款交互）；空 = 用默认列表（华为云 → 官方）。
	ZigCCMirror string

	// Native 请求以 Native 运行方式安装（进程内 .so/.dll），而非默认的
	// gRPC 子进程。Native 构建必须 CGO（-buildmode=plugin / c-shared），
	// 即使插件本身是纯 Go 也需 C 编译器；构建产物为 .so/.dll。
	Native bool

	// GoChoice carries the user's answer to a Go toolchain/SDK prompt (one of "download" / "cancel"). Empty means no decision has been made yet (→ a RuntimePromptError with Kind RuntimePromptGoSDK is returned when the Go toolchain or the plugin SDK is not resolvable).
	GoChoice string

	// GoMirror carries the user's chosen download mirror base URL for the Go toolchain (one of the mirrors in the prompt response data). Empty means the default/env resolution is used. Applied via toolchain.SetGoMirror before the download.
	GoMirror string

	// PythonChoice carries the user's answer to a Python runtime prompt (one of "download" / "cancel"). Empty means no decision has been made yet (→ a RuntimePromptError with Kind RuntimePromptPython is returned when no usable CPython runtime can be prepared during install).
	PythonChoice string

	// PythonMirror carries the user's chosen download mirror prefix for CPython (one of the mirrors in the prompt response data). Empty means the default/env resolution is used. Applied via pysdk.SetPythonMirror before the download.
	PythonMirror string

	// DepsChoice carries the user's answer to the Python host-deps layering prompt（"lazy" 只预装核心层 / "full" 全量预装）。非空时优先于 SubprocessManager 的 pipDepsMode（config python_deps_install_mode）—— 弹窗选择已经 setConfigData 持久化，本次重发安装直接生效。空表示本次 请求未带选择，回退 config 值；两者皆空且 config 也为空 → 安装路径 返回 RuntimePromptError（code=python_deps_prompt）要求前端先弹窗。
	DepsChoice string
}

// RiskError is returned by InstallFromSource when the static scan found risky imports and IgnoreRisk was not set. The dashboard surfaces it to the WebUI so the user can review the offending code lines.
type RiskError struct {
	Findings []ScanFinding
}

func (e *RiskError) Error() string {
	return fmt.Sprintf("plugin source contains %d risky import(s)", len(e.Findings))
}

// InstallFromSource downloads a plugin's Go source, statically scans it, compiles it with the bundled toolchain and loads it. The compiled artifact and install record are persisted so a restart can reload from cache. source may be a git URL, an archive URL (.zip/.tar.gz/.tgz), or a local directory. When the static scan finds risky imports and IgnoreRisk is not set, a *RiskError with the offending code locations is returned and nothing is installed. When the plugin declares cgo and the host must pick a C compiler, a *CCompilerPromptError is returned so the caller can ask the user and retry with opts.CCChoice set.
//
// 当目标插件（来源推导 id 或 metadata 稳定 id）已安装时，本次调用按"更新"
// 处理而非报错：卸载旧实例后复用既有 staging/.old 提交制换名与失败回滚
// 替换源码（对齐 Python _install_plugin_from_directory 的同名插件替换语义，
// 配置与数据目录保留）。
func (m *SubprocessManager) InstallFromSource(ctx context.Context, id, source string, opts InstallOptions) (*PluginInstance, error) {
	if id == "" {
		return nil, fmt.Errorf("plugin id cannot be empty")
	}
	// 来源推导 id（上传文件名/仓库名）可能在元数据解析后被稳定 id 取代，
	// 先记录；旧实例的实际卸载延后到新源码通过 metadata/astrbot_version
	// 校验之后，避免无效安装包提前打断运行中的旧版本。
	origID := id

	// 优先使用市场提供的 download_url（zip 直链）下载；否则回退 source （git 仓库 URL 走 git clone）。对齐 Python updater：有 download_url 时 直接下载安装包，避免在无 git 环境（如 Termux/Android）下克隆失败。
	fetchSource := source
	if url := strings.TrimSpace(opts.DownloadURL); url != "" && isArchiveURL(url) {
		fetchSource = url
	}
	srcDir, err := m.fetchSource(ctx, id, fetchSource)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(srcDir)

	// Plugin packages must ship metadata.json or metadata.yaml (identity) at their root. Go plugins additionally need main.go; Python plugins need main.py or a package __init__.py. 语言按入口文件判断（main.py/ __init__.py → python，否则 go），不依赖 metadata 声明。
	meta, err := ReadPluginMetadata(srcDir)
	if err != nil {
		return nil, err
	}
	// astrbot_version 兼容校验（对齐 Python StarManager.load：加载即拒）。
	// metadata 的 astrbot_version 是 PEP 440 specifier；不兼容时直接拒绝安装，
	// 错误信息包含当前版本与插件要求的范围。
	if err := CheckAstrbotVersionCompatibility(meta.AstrbotVersion); err != nil {
		return nil, fmt.Errorf("插件 %s: %w", meta.Name, err)
	}
	lang := ResolveLanguage(srcDir)

	// 稳定 id：插件名 + language（PluginIDFromMeta）。来源推导 id（带版本/ commit，如 astrbot-plugin-xxx-4.11.2-<commit>）在更新后变化，导致重装 （不勾清除配置/数据）时数据目录变成全新的。稳定 id 让重装后配置 （按 name）与数据目录（按 id）都能保留。
	if stableID := PluginIDFromMeta(meta, lang); stableID != "" && stableID != id {
		// 稳定 id 命中已装插件不再报"已安装"：本次 URL/上传安装按更新处理
		//（对齐 Python 同名插件替换），旧来源 id 的数据目录迁移到稳定 id，
		// 保证重装后配置/数据都能保留。
		m.migratePluginData(id, stableID)
		id = stableID
	}

	// 运行方式选择（WebUI 首次安装）：语言已由入口文件探测（main.py /
	// __init__.py → python，否则 go）。新装（manifest 无此条目）且未带
	// RuntimeChoice 时返回 RuntimePromptPluginRuntime，让前端弹运行方式选择
	//（Go：gRPC/Native；Python：共享/独立进程）。更新/重装沿用已装首选，不弹。
	// isolated 不是用户选项（Watchdog 派生状态），不在此列出。
	if opts.PromptRuntime && strings.TrimSpace(opts.RuntimeChoice) == "" &&
		m.cachedManifest().Get(id) == nil {
		return nil, &RuntimePromptError{
			Kind:     RuntimePromptPluginRuntime,
			Language: lang,
			PluginID: id,
		}
	}
	// 按语言把 RuntimeChoice 映射到既有字段：Python → PythonRuntimePreference；
	// Go → Native。保持两套语义（安装期选择 vs 进程实际部署）互不混淆。
	if lang == "python" && strings.TrimSpace(opts.RuntimeChoice) != "" {
		opts.PythonRuntimePreference = opts.RuntimeChoice
	} else if strings.TrimSpace(opts.RuntimeChoice) != "" {
		opts.Native = opts.RuntimeChoice == "native"
	}

	// 已装插件（来源 id / 稳定 id 任一命中运行实例）按更新处理：先卸载旧
	// 实例，后续沿用既有 staging/.old 提交制换名与失败回滚；未运行或不曾
	// 安装则跳过，走全新安装。
	if err := m.unloadForUpdate(origID, id); err != nil {
		return nil, err
	}

	if lang == "python" {
		return m.installPythonSource(ctx, id, srcDir, source, meta, opts)
	}
	if err := ensureMainGo(srcDir); err != nil {
		return nil, err
	}

	findings, err := StaticScan(srcDir)
	if err != nil {
		return nil, fmt.Errorf("static scan: %w", err)
	}
	if len(findings) > 0 && !opts.IgnoreRisk {
		return nil, &RiskError{Findings: findings}
	}

	// cgo plugin → resolve the C compiler first (may surface a user prompt).
	// Native 构建（-buildmode=plugin / c-shared）必须 CGO，即使纯 Go 插件也
	// 需要 C 编译器。
	var cc, cxx string
	if meta.RequiresCgo() || opts.Native {
		// Native 安装前置检测：宿主本身未启用 CGO 时，构建出的 .so/.dll
		// 也无法被宿主加载（stdlib plugin 包要求宿主与 .so 同为 cgo 链接）。
		// 在编译前就明确报错，避免用户白等一次完整构建。
		if opts.Native && !nativeHostCGOAvailable {
			return nil, errors.New(i18n.Get("插件 %s: Native（进程内 .so/.dll）运行方式要求宿主以 CGO_ENABLED=1 构建，当前宿主未启用 CGO；请改用 gRPC 运行方式，或安装 CGO 构建的 AstrBot 版本", id))
		}
		cc, cxx, err = ensureCCompiler(ctx, opts)
		if err != nil {
			var promptErr *CCompilerPromptError
			if errors.As(err, &promptErr) {
				return nil, promptErr
			}
			reason := "cgo 插件"
			if opts.Native && !meta.RequiresCgo() {
				reason = "Native 运行方式（需要 CGO）"
			}
			return nil, fmt.Errorf("%s需要 C 编译器: %w", reason, err)
		}
	}

	// Go 工具链/SDK 探测：不可用且用户未决定时返回 RuntimePromptError（前端 弹窗询问是否下载），"download" 自动下载工具链并把 SDK 拉进模块缓存。
	if err := m.ensureGoInstallReady(ctx, opts); err != nil {
		return nil, err
	}

	if opts.Stage != nil {
		opts.Stage("准备编译插件…")
	}
	// 插件本体（源码树）持久化到 data/plugins/<id>：与 Python 插件同布局 （本体/文档/logo 统一位置，按 id = name_language 隔离），后续编译与 文档缓存都从这里取。
	srcDest := filepath.Join(m.dataDir, "plugins", sanitizeID(id))
	staged := srcDest + ".staging"
	old := srcDest + ".old"
	_ = os.RemoveAll(staged)
	if err := copyDir(srcDir, staged); err != nil {
		_ = os.RemoveAll(staged)
		return nil, fmt.Errorf("拷贝插件源码: %w", err)
	}
	// 提交制换名交换：后续 Prepare/Vet/Build/加载全部成功才删除旧版本源码；
	// 任一失败则回滚 dest → old，避免更新失败时上一版本源码被销毁。
	// 交换前先幂等 RemoveAll(old)：上次崩溃残留的 old 非空目录会让
	// os.Rename(srcDest, old) 失败，导致该插件此后永久无法重装。
	if err := os.RemoveAll(old); err != nil {
		_ = os.RemoveAll(staged)
		return nil, fmt.Errorf("清理残留旧版本插件源码 %s: %w", old, err)
	}
	// hadOld 标记本次是否真的暂存了旧版本：全新安装（srcDest 不存在）时 old
	// 不会被创建，回滚/失败路径不得再尝试还原 old，否则每个失败的全新安装都会
	// 打一条 "恢复旧版本...失败: no such file or directory" 的误导性告警。
	hadOld := true
	if err := os.Rename(srcDest, old); err != nil {
		if os.IsNotExist(err) {
			hadOld = false
		} else {
			_ = os.RemoveAll(staged)
			return nil, fmt.Errorf("暂存旧版本插件源码: %w", err)
		}
	}
	if err := os.Rename(staged, srcDest); err != nil {
		// 换名错误不得静默吞掉：尽力回滚旧源码，清理 staged 后上抛。
		if hadOld {
			if rerr := os.Rename(old, srcDest); rerr != nil {
				logger.I18nWarn("回滚旧版本插件源码 %s → %s 失败: %v", old, srcDest, rerr)
			}
		}
		_ = os.RemoveAll(staged)
		return nil, fmt.Errorf("提交新版本插件源码: %w", err)
	}
	commit := false
	defer func() {
		if commit {
			if err := os.RemoveAll(old); err != nil {
				logger.I18nWarn("清理旧版本插件源码 %s 失败: %v", old, err)
			}
			return
		}
		// 回滚：新源码挪回 staged 待清理，旧源码归位（仅当确有旧版本）。
		if err := os.Rename(srcDest, staged); err != nil {
			logger.I18nWarn("回滚新版本插件源码 %s → %s 失败: %v", srcDest, staged, err)
		}
		if hadOld {
			if err := os.Rename(old, srcDest); err != nil {
				logger.I18nWarn("恢复旧版本插件源码 %s → %s 失败: %v", old, srcDest, err)
			}
		}
		_ = os.RemoveAll(staged)
	}()
	if err := m.compiler.Prepare(srcDest, goModuleNameOf(srcDest, meta)); err != nil {
		return nil, fmt.Errorf("prepare module: %w", err)
	}
	_ = m.compiler.Tidy(ctx, srcDest)
	if err := m.compiler.Vet(ctx, srcDest); err != nil {
		return nil, fmt.Errorf("go vet: %w", err)
	}

	if opts.Stage != nil {
		if cc != "" {
			opts.Stage("使用 C 编译器 (cgo) 编译插件…")
		} else {
			opts.Stage("编译插件…")
		}
	}
	artifact := filepath.Join(m.dataDir, "plugins-bin", sanitizeID(id), artifactName(id))
	if opts.Native {
		artifact = filepath.Join(m.dataDir, "plugins-bin", sanitizeID(id), nativeArtifactName(id))
	}
	lineCb := func(line string) {
		line = strings.TrimSpace(line)
		if line == "" {
			return
		}
		if opts.Stage != nil {
			opts.Stage(line)
		}
	}
	if opts.Native {
		if err := m.compiler.BuildNative(ctx, srcDest, artifact, opts.Progress, cc, cxx, lineCb); err != nil {
			return nil, fmt.Errorf("build native plugin %s: %w", id, err)
		}
	} else if err := m.compiler.BuildWithProgressOut(ctx, srcDest, artifact, opts.Progress, cc, cxx, lineCb); err != nil {
		return nil, fmt.Errorf("build plugin %s: %w", id, err)
	}

	// 尾段持 per-plugin 生命周期锁：与 Uninstall 互斥，防止并发"安装+卸载" 时 Uninstall 清理完成后这里又重建 manifest 条目（插件"复活"）。
	unlock := m.lockOp(id)
	defer unlock()

	inst, err := m.loadLocked(ctx, id, artifact, "go", runtimeFromOpts(opts), false)
	if err != nil {
		return nil, err
	}
	commit = true
	// metadata.json is the canonical identity: override the runtime-reported name/version so the WebUI shows the packaged metadata.
	if meta.Name != "" {
		inst.Name = meta.Name
	}
	if meta.Version != "" {
		inst.Version = normalizePluginVersion(meta.Version)
	}
	inst.DisplayName = meta.DisplayName
	inst.ShortDesc = meta.ShortDesc
	// repo 回退：本地/URL 安装时 opts.Repo 为空，用 metadata 声明的 repo （Python 插件 metadata.yaml 必带 repo），避免 WebUI "在GitHub中查看仓库" 按钮指向本地安装路径。
	if opts.Repo == "" && meta.Repo != "" {
		opts.Repo = meta.Repo
	}
	if err := m.recordInstall(inst, source, artifact, opts, meta); err != nil {
		logger.I18nWarn("插件 %s 已安装但 manifest 持久化失败: %v", id, err)
	}
	m.cachePluginDocs(inst.ID, srcDest, meta)
	m.writeMetadataConfig(inst.ID, meta)
	return inst, nil
}

// unloadForUpdate 卸载因安装/更新目标命中的已运行实例，供更新路径在替换
// 源码前调用。ids 允许同时传入来源推导 id 与稳定 id（二者可能不同：来源
// id 在 metadata 解析后被稳定 id 取代的迁移窗口）；空值与重复 id 跳过，
// 未运行的 id 视为无需卸载。Unload 内部持 per-plugin 生命周期锁，不会与
// 并发的崩溃重启交错。
func (m *SubprocessManager) unloadForUpdate(ids ...string) error {
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		if m.Get(id) == nil {
			continue
		}
		if err := m.Unload(id); err != nil {
			return fmt.Errorf("unload plugin %s before update: %w", id, err)
		}
	}
	return nil
}

// installPythonSource installs a Python plugin: copies the source tree into data/plugins/<id> (the "binary" the runtime launches), optionally installs requirements.txt into the Python venv, then loads it.
func (m *SubprocessManager) installPythonSource(ctx context.Context, id, srcDir, source string, meta *PluginMetadata, opts InstallOptions) (*PluginInstance, error) {
	if err := ensurePythonEntry(srcDir); err != nil {
		return nil, err
	}
	if opts.Stage != nil {
		opts.Stage("准备 Python 插件…")
	}
	// Python 宿主依赖分层模式解析（python_deps_install_mode）：用户本次 弹窗选择（DepsChoice，前端随重发请求带回）优先，其次宿主配置现值 （pipDepsMode，lifecycle 启动接线 + dashboard 持久化后同步注入）。 两者皆空说明用户从未选择过 → 返回 RuntimePromptError （Kind=RuntimePromptPythonDeps，code=python_deps_prompt），前端弹窗让 用户选 lazy/full 后写 config 并带 deps_choice 重发安装。放在 venv 供给（pythonRuntimeForInstall → EnsureVenv）之前：首次供给就按用户 选定层级走，避免先全量装完再问。
	depsMode := strings.ToLower(strings.TrimSpace(opts.DepsChoice))
	switch depsMode {
	case "lazy", "full":
		// 用户本次显式选择，优先于配置。
	default:
		depsMode = strings.ToLower(strings.TrimSpace(m.pipDepsMode))
		if depsMode != "lazy" && depsMode != "full" {
			// 用户从未选择过：默认按 lazy 供给，不阻塞（弹窗判定在 dashboard API 层做——只有经 WebUI 的安装请求才该被询问； 测试/插件反向安装/headless 场景静默用默认值，避免因无 UI 应答而失败）。
			depsMode = "lazy"
		}
	}
	// 安装路径先解析 Python 运行时（可能触发下载/venv），运行时无法准备且 用户未决定时返回 RuntimePromptError（前端弹窗询问是否下载 CPython）。 运行期加载（startInstance）保持 pythonRuntime 原行为，不弹窗。
	env, err := m.pythonRuntimeForInstall(opts, depsMode)
	if err != nil {
		return nil, err
	}
	dest := filepath.Join(m.dataDir, "plugins", sanitizeID(id))
	staged := dest + ".staging"
	old := dest + ".old"
	_ = os.RemoveAll(staged)
	if err := copyDir(srcDir, staged); err != nil {
		_ = os.RemoveAll(staged)
		return nil, fmt.Errorf("拷贝 Python 插件源码: %w", err)
	}
	// 提交制换名交换：与 Go 安装路径一致，加载成功才删除旧版本源码； 任一失败回滚 dest → old。
	// 交换前幂等清理崩溃残留的 old，换名错误不静默吞掉（否则残留 old 会让
	// 该插件永久无法重装）。
	if err := os.RemoveAll(old); err != nil {
		_ = os.RemoveAll(staged)
		return nil, fmt.Errorf("清理残留旧版本 Python 插件源码 %s: %w", old, err)
	}
	// hadOld 同 Go 路径：全新安装无旧版本，回滚不得尝试还原 old（否则打误导
	// 告警 "恢复旧版本...失败: no such file or directory"）。
	hadOld := true
	if err := os.Rename(dest, old); err != nil {
		if os.IsNotExist(err) {
			hadOld = false
		} else {
			_ = os.RemoveAll(staged)
			return nil, fmt.Errorf("暂存旧版本 Python 插件源码: %w", err)
		}
	}
	if err := os.Rename(staged, dest); err != nil {
		if hadOld {
			if rerr := os.Rename(old, dest); rerr != nil {
				logger.I18nWarn("回滚旧版本 Python 插件源码 %s → %s 失败: %v", old, dest, rerr)
			}
		}
		_ = os.RemoveAll(staged)
		return nil, fmt.Errorf("提交新版本 Python 插件源码: %w", err)
	}
	commit := false
	defer func() {
		if commit {
			if err := os.RemoveAll(old); err != nil {
				logger.I18nWarn("清理旧版本 Python 插件源码 %s 失败: %v", old, err)
			}
			return
		}
		if err := os.Rename(dest, staged); err != nil {
			logger.I18nWarn("回滚新版本 Python 插件源码 %s → %s 失败: %v", dest, staged, err)
		}
		if hadOld {
			if err := os.Rename(old, dest); err != nil {
				logger.I18nWarn("恢复旧版本 Python 插件源码 %s → %s 失败: %v", old, dest, err)
			}
		}
		_ = os.RemoveAll(staged)
	}()

	// requirements.txt → pip install（使用 Python venv；失败仅告警，插件仍可加载）
	req := filepath.Join(dest, "requirements.txt")
	if _, err := os.Stat(req); err == nil {
		if opts.Stage != nil {
			opts.Stage("安装 Python 依赖 (requirements.txt)…")
		}
		if err := m.pipInstall(ctx, env, dest, req); err != nil {
			logger.I18nWarn("插件 %s 依赖安装失败: %v（插件可能缺少依赖）", id, err)
		}
	}

	unlock := m.lockOp(id)
	defer unlock()

	inst, err := m.loadLocked(ctx, id, dest, "python", "", false)
	if err != nil {
		return nil, err
	}
	commit = true
	if meta.Name != "" {
		inst.Name = meta.Name
	}
	if meta.Version != "" {
		inst.Version = normalizePluginVersion(meta.Version)
	}
	inst.DisplayName = meta.DisplayName
	inst.ShortDesc = meta.ShortDesc
	// repo 回退：本地/URL 安装时 opts.Repo 为空，用 metadata 声明的 repo （Python 插件 metadata.yaml 必带 repo），避免 WebUI "在GitHub中查看仓库" 按钮指向本地安装路径。
	if opts.Repo == "" && meta.Repo != "" {
		opts.Repo = meta.Repo
	}
	if err := m.recordInstall(inst, source, dest, opts, meta); err != nil {
		logger.I18nWarn("插件 %s 已安装但 manifest 持久化失败: %v", id, err)
	}
	m.cachePluginDocs(inst.ID, srcDir, meta)
	m.writeMetadataConfig(inst.ID, meta)
	return inst, nil
}

// ensurePluginRequirements 在启动/加载 Python 插件前，把其 requirements.txt
// 安装进宿主 venv。python-grpc 每次启动前调用、python-shared 每次加入共享
// Runtime 前调用——二者语义一致（都用同一 venv，均做同样的依赖准备）。venv
// 可能刚被重建，重装可避免缺依赖；装过时 pip 命中缓存秒回。失败仅告警不阻断
// （缺依赖插件加载会以清晰 ModuleNotFoundError 暴露）。无 requirements.txt 直接返回。
func (m *SubprocessManager) ensurePluginRequirements(ctx context.Context, pluginDir string) {
	req := filepath.Join(pluginDir, "requirements.txt")
	if _, err := os.Stat(req); err != nil {
		return
	}
	env, err := m.pythonRuntime()
	if err != nil {
		logger.I18nWarn("插件依赖准备：Python 运行时不可用: %v", err)
		return
	}
	if err := m.pipInstall(ctx, env, pluginDir, req); err != nil {
		logger.I18nWarn("插件依赖安装失败: %v（插件可能缺少依赖）", err)
	}
}

// pipInstall runs `pip install -r requirements.txt` inside the plugin's source directory so relative dependencies resolve; the pip index honors ASTRBOT_PYPI_INDEX (or PIP_INDEX_URL). All paths are made absolute because the subprocess cwd differs from the host's. ctx 约束整个 pip 子进程：上层 超时（崩溃重启 30s / SetEnabled 60s / dashboard 10min）可终止 pip，内置 5 分钟上限防止网络缓慢时无限重试拖住 startInstance 串行化窗口。
func (m *SubprocessManager) pipInstall(ctx context.Context, env *pysdk.RuntimeEnv, pluginDir, req string) error {
	if abs, err := filepath.Abs(req); err == nil {
		req = abs
	}
	if abs, err := filepath.Abs(pluginDir); err == nil {
		pluginDir = abs
	}
	args := []string{"-m", "pip", "install", "--disable-pip-version-check", "-q", "-r", req}
	// config pip_install_arg（额外参数）→ 追加；config pypi_index_url 或默认镜像。
	if len(m.pipArgs) > 0 {
		args = append(args, m.pipArgs...)
	}
	index := m.pipIndex
	if index == "" {
		index = pysdk.PyPIIndex()
	}
	args = append(args, "-i", index)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.Command(env.PythonBin, args...) // #nosec G204 -- pip 安装插件依赖（参数来自插件配置）; nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
	cmd.Dir = pluginDir
	cmd.Env = pysdk.PipEnv()
	// 进程组隔离（对齐 pysdk installHostDeps 的 setupPipCmd + killPipCmd）：
	// pip 的 build isolation 会再拉起编译子进程，超时必须杀整组，否则直接
	// 子进程被杀而孙进程变孤儿继续占用 CPU/文件锁。
	setupChildProcess(cmd)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	logger.Debug("pip install: %s %s", env.PythonBin, strings.Join(args, " "))
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 pip: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		// 超时/上层取消：SIGTERM → 宽限 → SIGKILL 杀整个进程组；Windows
		// （killProcessGroup 无组语义返回 false）回退杀直接子进程；等 Wait
		// 回收避免僵尸。
		if !killProcessGroup(&PluginInstance{pgid: cmd.Process.Pid}) {
			_ = cmd.Process.Kill()
		}
		<-done
		err = ctx.Err()
	}
	// pip 过程输出统一走 DEBUG（正常安装时的下载/构建细节；失败时错误信息 已包含输出）。
	if out := strings.TrimSpace(buf.String()); len(out) > 0 {
		logger.Debug("pip install 输出: %s", out)
		if err != nil {
			return fmt.Errorf("%v: %s", err, out)
		}
	}
	if err != nil {
		return err
	}
	return nil
}

// ensurePythonEntry guards the requirement that Python plugin packages have a loadable entry (main.py or a package __init__.py).
func ensurePythonEntry(srcDir string) error {
	if _, err := os.Stat(filepath.Join(srcDir, "main.py")); err == nil {
		return nil
	}
	if _, err := os.Stat(filepath.Join(srcDir, "__init__.py")); err == nil {
		return nil
	}
	return fmt.Errorf("python 插件源码缺少 main.py 或 __init__.py 入口")
}

// cachePluginDocs copies the plugin's README.md, CHANGELOG.md and logo image from the fetched source into its 本体目录（data/plugins/<id>，与源码同目录） so the WebUI readme/changelog endpoints and the plugin logo endpoint can serve them (mirrors Python's plugin_dir/README.md lookup).
func (m *SubprocessManager) cachePluginDocs(id, srcDir string, meta *PluginMetadata) {
	dir := filepath.Join(m.dataDir, "plugins", sanitizeID(id))
	_ = os.MkdirAll(dir, 0o755) // #nosec G301 -- 插件文档缓存目录（WebUI 需读取）
	for _, src := range []string{"README.md", "readme.md", "CHANGELOG.md", "changelog.md"} {
		content, err := os.ReadFile(filepath.Join(srcDir, src)) // #nosec G304 -- 读取插件源码内固定文件名文档
		if err != nil {
			continue
		}
		dst := filepath.Join(dir, src)
		// #nosec G306 -- 文档缓存非常规敏感信息
		if err := os.WriteFile(dst, content, 0o644); err != nil {
			logger.I18nWarn("缓存插件 %s 的文档 %s 失败: %v", id, src, err)
		}
	}
	// Logo：metadata 声明的 logo_path 优先，其次根目录常见文件名 （Python AstrBot 插件惯例 logo.png）。文件拷入 plugins/<name>/ 目录， 由 dashboard /api/v1/plugins/logo 端点提供。
	candidates := []string{}
	if meta != nil && strings.TrimSpace(meta.LogoPath) != "" {
		candidates = append(candidates, strings.TrimSpace(meta.LogoPath))
	}
	candidates = append(candidates, []string{"logo.png", "logo.jpg", "logo.jpeg", "logo.gif", "icon.png"}...)
	for _, rel := range candidates {
		if rel == "" || strings.Contains(rel, "..") || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") {
			continue
		}
		content, err := os.ReadFile(filepath.Join(srcDir, filepath.FromSlash(rel))) // #nosec G304 -- rel 已过滤 "../" 与绝对路径
		if err != nil {
			continue
		}
		base := filepath.Base(rel)
		// #nosec G306 -- Logo 缓存非常规敏感信息
		if err := os.WriteFile(filepath.Join(dir, base), content, 0o644); err != nil {
			logger.I18nWarn("缓存插件 %s 的 Logo %s 失败: %v", id, rel, err)
			continue
		}
		break
	}
}

// PluginLogoFile returns the cached logo file path for a plugin id ("" when the plugin has no cached logo). The dashboard logo endpoint uses it.
func (m *SubprocessManager) PluginLogoFile(id string) string {
	dir := filepath.Join(m.dataDir, "plugins", sanitizeID(id))
	for _, n := range []string{"logo.png", "logo.jpg", "logo.jpeg", "logo.gif", "icon.png"} {
		p := filepath.Join(dir, n)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

// recordInstall upserts the plugin into the persisted install manifest. meta 是安装时的打包元数据（metadata.json/yaml），其中的展示/对齐字段 （Author/SupportPlatforms/AstrbotVersion/I18n/Pages/LogoPath）一并持久化， 供 ListInfo 直接读取而无需每次重新读盘解析。
func (m *SubprocessManager) recordInstall(inst *PluginInstance, source, artifact string, opts InstallOptions, meta *PluginMetadata) error {
	// 串行化 manifest 的读→改→写，防止并发 Install/SetEnabled 互相覆盖丢条目。
	m.manifestMu.Lock()
	defer m.manifestMu.Unlock()
	man, err := LoadManifest(m.manifestPath())
	if err != nil {
		return err
	}
	// 打包元数据对齐字段（Author/SupportPlatforms/AstrbotVersion/I18n/Pages/ LogoPath）安装时持久化，供 ListInfo 直接读取；meta 为空（异常路径）时 留空，条目仍可写入。
	var metaAuthor string
	var metaSupportPlatforms []string
	var metaAstrbotVersion string
	var metaI18n map[string]map[string]string
	var metaPages []interface{}
	var metaLogoPath string
	if meta != nil {
		metaAuthor = meta.Author
		metaSupportPlatforms = meta.SupportPlatforms
		metaAstrbotVersion = meta.AstrbotVersion
		metaI18n = meta.I18n
		metaPages = meta.Pages
		metaLogoPath = meta.LogoPath
	}
	// 板块 6：更新检测——旧条目版本**或内容指纹**与本次不同（或曾标记隔离）
	// 时，新条目进入 RECOVERY_PENDING，不继承旧故障状态（v1.3.0 不应继续沿用
	// v1.2.0 的 ISOLATED）；下次加载先尝试 python-shared，观察窗口内正常 →
	// NORMAL。内容指纹覆盖「版本号没变但文件被修改」（开发模式/git 提交）。
	prev := man.Get(inst.ID)
	newHash := contentFingerprint(artifact)
	changed := prev != nil && (prev.Version != inst.Version ||
		(prev.SourceHash != "" && newHash != "" && prev.SourceHash != newHash))
	newHealth := ""
	if changed && (prev.IsolationRequired || prev.HealthState != "") {
		newHealth = HealthRecoveryPending
	}
	// Python 首选运行方式（安装期选择）：shared 共享进程（默认）/ grpc 独立
	// 进程。isolated 不是用户选项，不在此写入。**更新时未显式选择则保留原
	// 首选**（否则 grpc 偏好会被重置为 shared）。
	pythonPreferred := ""
	if inst.Language == "python" {
		choice := strings.TrimSpace(opts.PythonRuntimePreference)
		switch choice {
		case "grpc", "python-grpc", "python-isolated", "isolated":
			pythonPreferred = "grpc"
		case "shared", "python-shared":
			pythonPreferred = "shared"
		default:
			// 未显式选择：更新保留原首选，全新安装默认 shared。
			if prev != nil && prev.RuntimePreferred != "" {
				pythonPreferred = pluginPreferredRuntime(prev)
			} else {
				pythonPreferred = "shared"
			}
		}
	}
	man.Upsert(ManifestEntry{
		ID:               inst.ID,
		Name:             inst.Name,
		Version:          inst.Version,
		Source:           source,
		Binary:           artifact,
		Enabled:          true,
		Language:         inst.Language,
		Runtime:          runtimeFromOpts(opts),
		DisplayName:      inst.DisplayName,
		ShortDesc:        inst.ShortDesc,
		InstallMethod:    opts.InstallMethod,
		RegistryURL:      opts.RegistryURL,
		RegistryName:     opts.RegistryName,
		MarketPluginID:   opts.MarketPluginID,
		Repo:             opts.Repo,
		DownloadURL:      opts.DownloadURL,
		Author:           metaAuthor,
		SupportPlatforms: metaSupportPlatforms,
		AstrbotVersion:   metaAstrbotVersion,
		I18n:             metaI18n,
		Pages:            metaPages,
		LogoPath:         metaLogoPath,
		// 更新后进入 RECOVERY_PENDING（其余情况空，表示新装/NORMAL）。
		HealthState: newHealth,
		// 内容身份指纹（版本 + 源码/二进制哈希），更新后据此判断是否需重新评估。
		SourceHash: newHash,
		// Python 首选运行方式（shared/grpc）与实际当前方式。
		RuntimePreferred: pythonPreferred,
		RuntimeCurrent:   pythonPreferredCurrent(pythonPreferred),
		// 新装插件默认常驻（不开启休眠），独立分钟数 0 = 未设置；「关闭→开启」翻转时由后端落 DefaultIdleUnloadMinutes。
		IdleUnload:        false,
		IdleUnloadMinutes: 0,
		ConfigDir:         filepath.Join("plugins_config", sanitizeID(inst.ID)),
		DataDir:           filepath.Join("plugins_data", sanitizeID(inst.ID)),
		DocsDir:           filepath.Join("plugins", sanitizeID(inst.ID)),
	})
	return m.saveManifest(man)
}

// contentFingerprint 计算插件内容身份指纹（方案「甚至可以不单纯依赖版本号」）：
// 对文件取大小+内容的 sha256；对目录按相对路径排序后逐个文件哈希再汇总。
// 用于识别「版本号没变但文件被修改」的更新。计算失败（不可读）返回 ""，调用方
// 按"无指纹"处理（不误判为变更）。
// pythonPreferredCurrent 把 Python 首选运行方式映射为安装时预期的当前方式
// （shared → python-shared；grpc → python-grpc）。实际以加载为准，这里仅用于
// 安装后未加载阶段的展示。
func pythonPreferredCurrent(preferred string) string {
	if preferred == "grpc" {
		return "python-grpc"
	}
	return "python-shared"
}

func contentFingerprint(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	h := sha256.New()
	if !info.IsDir() {
		b, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		h.Write(b)
		return hex.EncodeToString(h.Sum(nil))
	}
	var files []string
	_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if name == "__pycache__" || name == "node_modules" || name == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if ext := filepath.Ext(p); ext == ".pyc" || ext == ".pyo" {
			return nil
		}
		rel, rerr := filepath.Rel(path, p)
		if rerr != nil {
			return nil
		}
		files = append(files, rel)
		return nil
	})
	sort.Strings(files)
	for _, rel := range files {
		h.Write([]byte(rel))
		h.Write([]byte{0})
		b, err := os.ReadFile(filepath.Join(path, rel))
		if err != nil {
			continue
		}
		h.Write(b)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// manifestPath returns the persisted install manifest location.
func (m *SubprocessManager) manifestPath() string {
	return filepath.Join(m.dataDir, "plugins-manifest.json")
}

// saveManifest 保存 manifest 并强制使只读缓存失效：mtime 为粗粒度时间戳（同毫秒写读会 Equal），仅靠 mtime 判失效存在「写后读到陈旧缓存」竞态。
func (m *SubprocessManager) saveManifest(man *Manifest) error {
	if err := man.Save(m.manifestPath()); err != nil {
		return err
	}
	m.manifestCacheMu.Lock()
	m.manifestCache, m.manifestCacheAt = nil, time.Time{}
	m.manifestCacheMu.Unlock()
	return nil
}

// cachedManifest 返回 manifest 的只读缓存（mtime 失效：文件变化即重读）。 解析失败时返回空 manifest（调用方按"无插件"处理），与 ListInfo 容错一致。
func (m *SubprocessManager) cachedManifest() *Manifest {
	m.manifestCacheMu.Lock()
	defer m.manifestCacheMu.Unlock()
	if info, err := os.Stat(m.manifestPath()); err == nil {
		if m.manifestCache != nil && m.manifestCacheAt.Equal(info.ModTime()) {
			return m.manifestCache
		}
		if man, err := LoadManifest(m.manifestPath()); err == nil {
			m.manifestCache, m.manifestCacheAt = man, info.ModTime()
			return man
		}
	}
	return &Manifest{Version: 1}
}

// installedAstrbotVersion 返回 manifest 中该插件持久化的 astrbot_version
// spec（PEP 440；未安装/旧条目无此字段时返回 ""）。加载路径据此做兼容校验。
func (m *SubprocessManager) installedAstrbotVersion(id string) string {
	if m == nil || id == "" {
		return ""
	}
	if e := m.cachedManifest().Get(id); e != nil {
		return strings.TrimSpace(e.AstrbotVersion)
	}
	return ""
}

// Load launches a compiled plugin binary (or Python source tree) as a child process and registers it under id. Already-loaded ids return the existing instance. It holds the per-plugin lifecycle lock so a concurrent Uninstall cannot unload/remove the plugin in the middle of its registration window.
func (m *SubprocessManager) Load(ctx context.Context, id, binary string) (*PluginInstance, error) {
	return m.LoadLang(ctx, id, binary, "")
}

// LoadLang is Load with an explicit language ("go" / "python"; empty means "go").
func (m *SubprocessManager) LoadLang(ctx context.Context, id, binary, language string) (*PluginInstance, error) {
	return m.loadLang(ctx, id, binary, language, false)
}

// loadLang 是 LoadLang 的内部实现；wake=true 表示本次加载是闲置休眠后的
// 唤醒（EnsureLoaded），而非首次安装/启用。唤醒不广播 on_plugin_loaded，
// 否则插件每次被唤醒都会向全体重播一次"新插件加载"，与 Python 本体只在
// 真正加载时触发一次的生命周期语义不符。
func (m *SubprocessManager) loadLang(ctx context.Context, id, binary, language string, wake bool) (*PluginInstance, error) {
	if id == "" {
		return nil, fmt.Errorf("plugin id cannot be empty")
	}
	if language == "" {
		language = "go"
	}
	unlock := m.lockOp(id)
	defer unlock()
	return m.loadLocked(ctx, id, binary, language, "", wake)
}

// loadLocked is Load's body; the caller must hold the per-plugin lifecycle lock for id (m.lockOp). runtimeHint 为安装/调用方显式指定的运行方式（"native"/"grpc"/""）；空串时从 manifest 读取。
func (m *SubprocessManager) loadLocked(ctx context.Context, id, binary, language, runtimeHint string, wake bool) (*PluginInstance, error) {
	m.mu.RLock()
	if inst, ok := m.instances[id]; ok {
		m.mu.RUnlock()
		return inst, nil
	}
	m.mu.RUnlock()

	rt := runtimeHint
	if rt == "" {
		rt = m.pluginRuntime(id)
	}

	var inst *PluginInstance
	var err error
	if rt == "native" {
		inst, err = m.loadNativeInstance(ctx, id, binary)
		if err != nil {
			return nil, err
		}
	} else {
		inst, err = m.startInstance(ctx, id, binary, language)
		if err != nil {
			return nil, err
		}
	}
	// 统一补齐实例的宿主侧登记（gRPC 路径在 dispensePlugin 里做，Native 路径
	// 之前遗漏，导致 Native 插件的命令/工具都进不了管线）：
	inst.owner = m
	if inst.Meta != nil {
		// config schema 缓存，供插件禁用后仍能渲染配置对话框。
		m.cacheConfigSchema(inst.ID, inst.Meta)
		// handler 元数据：RegisteredPlugins 据此把命令/过滤器/钩子桥接进 star 管线。
		m.setHandlerMeta(id, inst.Meta)
		// Register 快照里的 LLM 工具：先入注册表；插件在实例化阶段动态注册的
		// 工具由首次 RefreshTools 回写（依赖 inst.owner）。
		if len(inst.Meta.Tools) > 0 {
			m.setPluginTools(id, inst.Meta.Tools)
		}
	}

	m.mu.Lock()
	if existing, ok := m.instances[id]; ok {
		m.mu.Unlock()
		go m.teardownInstance(inst)
		return existing, nil
	}
	delete(m.failures, id)
	m.instances[id] = inst
	m.mu.Unlock()

	if inst.Runtime != "native" {
		m.startWatch(inst)
	} else {
		// Native 无子进程可 watch（§7/§13），不启动进程退出 watcher。
		logger.Debug("插件 %s 为 Native 运行方式，跳过进程退出 watcher", id)
	}
	logger.I18nInfo("插件 %s 已从 %s 加载 (v%s)", id, inst.Binary, inst.Version)
	if !wake {
		// 通知所有已加载插件：新插件加载完成（on_plugin_loaded）。仅真正
		// 加载时广播；闲置唤醒（wake=true）不重播，保持与 Python 本体
		// "加载事件一次性"语义一致。
		m.TriggerHookPayload(ctx, pluginsdk.EventOnPluginLoaded, pluginLoadedPayload(inst))
	}
	return inst, nil
}

// pluginLoadedPayload 构造 on_plugin_loaded 的可还原 metadata：对齐 Python
// 本体传入的 StarMetadata 最少字段（name/version/desc/author）。payload 同时
// 保留历史键 plugin_name（Go SDK payloadString 优先读取它）。
// 注意：data/python-sdk 的 dispatch 目前对 on_plugin_loaded 不解析 payload
// （payload 恒为 None），此处仅补齐宿主侧字段，无需（也不应）改动 Python SDK。
func pluginLoadedPayload(inst *PluginInstance) map[string]string {
	payload := map[string]string{"plugin_name": inst.Name}
	if inst.Meta != nil {
		if inst.Meta.Name != "" {
			payload["name"] = inst.Meta.Name
		}
		payload["version"] = inst.Meta.Version
		payload["description"] = inst.Meta.Description
		payload["author"] = inst.Meta.Author
	}
	if payload["name"] == "" {
		payload["name"] = inst.Name
	}
	if payload["version"] == "" {
		payload["version"] = inst.Version
	}
	return payload
}

// Reload restarts a plugin with zero downtime: start the new process first, swap it in, then stop the old one. The per-plugin lifecycle lock serializes it against concurrent crash-restarts and unloads so no instance is orphaned.
func (m *SubprocessManager) Reload(ctx context.Context, id string) error {
	unlock := m.lockOp(id)
	defer unlock()

	m.mu.RLock()
	old, ok := m.instances[id]
	m.mu.RUnlock()
	if !ok {
		return fmt.Errorf("plugin %s: %w", id, ErrPluginNotLoaded)
	}

	// Native 插件进程内常驻、不可 kill/重新加载 .so（§13.1）：重载仅做
	// 轻量重注册（Command/Filter 等可安全注销/注册的功能），触发宿主
	// re-bridge；不重启插件服务，也不二次 plugin.Open。
	if old.Runtime == "native" {
		logger.I18nWarn("插件 %s 为 Native 运行方式：重载仅重新注册指令/过滤器等，不重新加载动态库", id)
		if m.OnInstancesChanged != nil {
			m.OnInstancesChanged()
		}
		return nil
	}

	newInst, err := m.startInstance(ctx, id, old.Binary, old.Language)
	if err != nil {
		return fmt.Errorf("reload plugin %s: %w", id, err)
	}

	// 防御性身份比对：锁内理论上不会被并发覆盖，但防止未来改动遗漏。
	m.mu.Lock()
	if cur, ok := m.instances[id]; !ok || cur != old {
		m.mu.Unlock()
		go m.teardownInstance(newInst)
		return fmt.Errorf("plugin %s changed while reloading", id)
	}
	m.instances[id] = newInst
	delete(m.failures, id)
	m.mu.Unlock()

	old.mu.Lock()
	old.stopped = true
	old.mu.Unlock()
	go m.teardownInstance(old)

	m.startWatch(newInst)
	logger.I18nInfo("插件 %s 已重载 (v%s)", id, newInst.Version)
	return nil
}

// Unload stops a plugin process; the OS fully reclaims its resources. The per-plugin lifecycle lock blocks a concurrent crash-restart in its start window, so the plugin cannot "come back" after being disabled.
func (m *SubprocessManager) Unload(id string) error {
	unlock := m.lockOp(id)
	defer unlock()
	return m.unloadCoreLocked(id, true)
}

// UnloadIdle stops an idle-sleeping plugin process but KEEPS its star-pipeline handlers registered: the handlers lazily re-load the plugin on the next triggered call (resolveActive → EnsureLoaded), so a sleeping plugin always wakes up. 手动卸载/禁用走 Unload（notifyChanged 移除 handler）。
func (m *SubprocessManager) UnloadIdle(id string) error {
	unlock := m.lockOp(id)
	defer unlock()
	return m.unloadCoreLocked(id, false)
}

// unloadCoreLocked is Unload/UnloadIdle's body; the caller must hold the per-plugin lifecycle lock for id (m.lockOp). notify=true fires OnInstancesChanged so the host re-bridges (removes) the handlers; false keeps them for lazy reload.
func (m *SubprocessManager) unloadCoreLocked(id string, notify bool) error {
	m.mu.Lock()
	inst, ok := m.instances[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("plugin %s: %w", id, ErrPluginNotLoaded)
	}
	delete(m.instances, id)
	m.mu.Unlock()

	// 休眠（notify=false）：插件只是进程回收、马上可能被唤醒——跳过 on_plugin_unloaded 广播。其余插件把"休眠"当"卸载"会做错误的清理 （如清缓存/移出列表），唤醒后又对不上状态。唤醒链路不依赖该事件。
	if notify {
		m.TriggerHookPayload(context.Background(), pluginsdk.EventOnPluginUnloaded, map[string]string{"plugin_name": inst.Name})
	}

	inst.mu.Lock()
	inst.stopped = true
	inst.mu.Unlock()
	m.teardownInstance(inst)
	if notify {
		// 真实卸载/禁用：工具注册表条目与 handler 元数据一并清除（休眠则 保留，前者供按名唤醒、后者供 Rebridge 重建休眠插件 handler）。
		m.removePluginTools(id)
		m.removeHandlerMeta(id)
		m.removePluginBridgeHooks(id)
		logger.I18nInfo("插件 %s 已卸载", id)
		m.notifyChanged()
	} else {
		// 休眠日志的唯一权威点（锁内、且确认实例真实存在并已停）：附带闲置
		// 时长。sweep/unloadIdleChecked 不再各自重复打印。
		logger.I18nInfo("插件 %s 已闲置 %v，自动休眠（内存已回收，下次触发时自动唤醒）",
			id, time.Since(inst.LastActive()).Round(time.Second))
	}
	// 会话等待注销后移：休眠路径不注销——插件唤醒后 Python 侧虽重建不了 旧 SessionWaiter 状态，但保留宿主条目没有意义且会向死进程推送； 休眠的真正防线在 sweep 侧：有活跃 SessionWait 的插件根本不参与 休眠（见 sweepIdlePlugins），因此走到这里的休眠实例无活跃等待， 注销是安全的清理。真实卸载必须注销（进程永久消失）。
	m.unregisterPluginWaits(inst.Name)
	return nil
}

// Get returns the running instance for id, or nil.
func (m *SubprocessManager) Get(id string) *PluginInstance {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.instances[id]
}

// SetIdleTimeouts 注入全局休眠/卸载默认阈值（config
// plugin_idle_timeout_minutes / plugin_unload_timeout_minutes）。
// unloadMinutes 作为「开启休眠但未设独立阈值」时的默认值；idleMinutes 作为
// ACTIVE→IDLE 的观察阈值（0 = 不单独观察）。均 0 时回退既有行为。
func (m *SubprocessManager) SetIdleTimeouts(idleMinutes, unloadMinutes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if idleMinutes < 0 {
		idleMinutes = 0
	}
	if unloadMinutes < 0 {
		unloadMinutes = 0
	}
	m.defaultIdleTimeoutMinutes = idleMinutes
	m.defaultIdleMinutes = unloadMinutes
}

// defaultIdleUnloadMinutes 返回「开启休眠」时回填的默认卸载分钟数：
// config 配置优先，未配置回退 DefaultIdleUnloadMinutes。
func (m *SubprocessManager) defaultIdleUnloadMinutes() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.defaultIdleMinutes > 0 {
		return m.defaultIdleMinutes
	}
	return DefaultIdleUnloadMinutes
}

// SetIdleUnload enables the idle-unload sweep: plugin processes with no RPC activity for longer than idle are unloaded so the OS reclaims their memory (lazy reload happens on the next triggered call via EnsureLoaded). idle <= 0 disables the sweep. Cross-platform: works with any plugin process (Go binary / Python interpreter) since it only manages process lifecycles.
func (m *SubprocessManager) SetIdleUnload(idle time.Duration) {
	// 休眠为单插件独立控制：全局阈值仅作兼容性保留字段（IdleUnloadEnabled/ IdleUnloadMinutes 报告），不再驱动清扫。清扫循环自 NewSubprocessManager 常驻运行（见 idleSweepLoop），此处不重复启动。
	m.mu.Lock()
	m.idleUnload = idle
	m.mu.Unlock()
}

// IdleUnloadEnabled reports whether the idle-unload sweep is enabled (global switch), consumed by the WebUI behavior page.
func (m *SubprocessManager) IdleUnloadEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.idleUnload > 0
}

// IdleUnloadMinutes returns the configured idle threshold in minutes (0 = disabled), consumed by the WebUI behavior page.
func (m *SubprocessManager) IdleUnloadMinutes() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return int(m.idleUnload / time.Minute)
}

// SetPluginIdleUnload marks whether a plugin may be idle-unloaded (allow = true re-allows idle sleep; false keeps it resident). Persisted in the manifest so the setting survives restarts.
func (m *SubprocessManager) SetPluginIdleUnload(id string, allow bool) error {
	m.manifestMu.Lock()
	defer m.manifestMu.Unlock()
	man, err := LoadManifest(m.manifestPath())
	if err != nil {
		return err
	}
	e := man.Get(id)
	if e == nil {
		return fmt.Errorf("插件 %s 未安装", id)
	}
	if e.Runtime == "native" {
		// Native 插件进程内常驻、不可 kill/休眠，禁止开启闲置休眠（§7）。
		if allow {
			return fmt.Errorf("Native 插件不支持闲置休眠（进程内常驻，无法 kill/唤醒）")
		}
	}
	wasAllow := e.IdleUnload
	e.IdleUnload = allow
	// 仅「关闭→开启」翻转且从未设阈值时落默认值：否则清扫按 minutes<=0 视为常驻（开了但永不休眠）；已是开启态则尊重用户显式设的 0（常驻）。
	if allow && !wasAllow && e.IdleUnloadMinutes <= 0 {
		e.IdleUnloadMinutes = m.defaultIdleUnloadMinutes()
	}
	if err := m.saveManifest(man); err != nil {
		return err
	}
	if allow {
		logger.I18nInfo("插件 %s 已允许闲置自动休眠", id)
	} else {
		logger.I18nInfo("插件 %s 已设置为常驻（不参与闲置自动休眠）", id)
	}
	return nil
}

// PluginIdleUnload reports whether the plugin is allowed to idle-unload.
func (m *SubprocessManager) PluginIdleUnload(id string) bool {
	if e := m.cachedManifest().Get(id); e != nil {
		// Native 插件进程内常驻，永不参与闲置休眠（§7）。
		if e.Runtime == "native" {
			return false
		}
		return e.IdleUnload
	}
	return false
}

// PluginIdleUnloadMinutes returns the plugin's own idle timeout in minutes (0 = no threshold; sweep treats the plugin as resident — enabling sleep via SetPluginIdleUnload backfills DefaultIdleUnloadMinutes).
func (m *SubprocessManager) PluginIdleUnloadMinutes(id string) int {
	if e := m.cachedManifest().Get(id); e != nil {
		return e.IdleUnloadMinutes
	}
	return 0
}

// SetPluginIdleUnloadMinutes sets the plugin's own idle timeout in minutes (0 = resident; the enable-transition in SetPluginIdleUnload backfills DefaultIdleUnloadMinutes). Persisted in the manifest.
func (m *SubprocessManager) SetPluginIdleUnloadMinutes(id string, minutes int) error {
	m.manifestMu.Lock()
	defer m.manifestMu.Unlock()
	man, err := LoadManifest(m.manifestPath())
	if err != nil {
		return err
	}
	e := man.Get(id)
	if e == nil {
		return fmt.Errorf("插件 %s 未安装", id)
	}
	e.IdleUnloadMinutes = minutes
	if err := m.saveManifest(man); err != nil {
		return err
	}
	return nil
}

// SetPluginIdleWakeMode sets how a sleeping plugin is woken up: "hook_and_command"（过滤器/钩子触发也懒加载唤醒）或 "command_only" （仅插件指令/工具唤醒，默认）。空串视为默认。Persisted in the manifest.
func (m *SubprocessManager) SetPluginIdleWakeMode(id, mode string) error {
	switch mode {
	case "hook_and_command", "command_only", "":
	default:
		return fmt.Errorf("无效的唤醒方式 %q（可选 hook_and_command / command_only）", mode)
	}
	m.manifestMu.Lock()
	defer m.manifestMu.Unlock()
	man, err := LoadManifest(m.manifestPath())
	if err != nil {
		return err
	}
	e := man.Get(id)
	if e == nil {
		return fmt.Errorf("插件 %s 未安装", id)
	}
	e.IdleWakeMode = mode
	if err := m.saveManifest(man); err != nil {
		return err
	}
	if mode == "hook_and_command" {
		logger.I18nInfo("插件 %s 休眠唤醒方式已设置为过滤器/钩子+指令唤醒（被动事件可唤醒）", id)
	} else {
		logger.I18nInfo("插件 %s 休眠唤醒方式已设置为仅插件唤醒（休眠期间不响应被动事件）", id)
	}
	return nil
}

// PluginIdleWakeMode returns the plugin's idle wake mode ("" = 默认 command_only). See SetPluginIdleWakeMode.
func (m *SubprocessManager) PluginIdleWakeMode(id string) string {
	if e := m.cachedManifest().Get(id); e != nil {
		return e.IdleWakeMode
	}
	return ""
}

// idleSweepLoop periodically unloads idle plugin processes.
func (m *SubprocessManager) idleSweepLoop() {
	interval := m.scanInterval
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			// 休眠为单插件独立控制：无全局开关，循环常驻运行，仅对 开启休眠且配置有效独立分钟数的插件执行清扫。
			m.sweepIdlePlugins()
			// 板块 5：同一周期拉取各插件的 Python 状态镜像（HealthCheck RPC），
			// 保持 Go 侧镜像与 Python 权威状态一致。
			m.refreshAllStatus()
		}
	}
}

// refreshAllStatus 周期性拉取所有已加载实例的 Python 状态镜像（板块 5）。
func (m *SubprocessManager) refreshAllStatus() {
	m.mu.RLock()
	insts := make([]*PluginInstance, 0, len(m.instances))
	for _, inst := range m.instances {
		insts = append(insts, inst)
	}
	m.mu.RUnlock()
	for _, inst := range insts {
		inst.RefreshStatus(m.ctx)
	}
}

// RefreshStatusNow 立即拉取一次全部实例的状态镜像（供 WebUI 触发/测试）。
func (m *SubprocessManager) RefreshStatusNow() {
	m.refreshAllStatus()
}

// SweepIdle immediately runs the idle-unload sweep once (also invoked by the background loop). Exported for tests and dashboard-triggered sweeps.
func (m *SubprocessManager) SweepIdle() {
	m.sweepIdlePlugins()
}

// sweepIdlePlugins unloads every loaded plugin that has been idle longer than the configured threshold. Unload marks the instance stopped (no crash restart) and triggers OnInstancesChanged so the host re-bridges handlers.
func (m *SubprocessManager) sweepIdlePlugins() {
	m.mu.RLock()
	insts := make([]*PluginInstance, 0, len(m.instances))
	for _, inst := range m.instances {
		insts = append(insts, inst)
	}
	m.mu.RUnlock()

	// 一次构建插件休眠规则表（manifest 只读一遍），避免逐插件重读磁盘。
	type rule struct {
		allow   bool
		minutes int
	}
	byID := map[string]rule{}
	if man, err := LoadManifest(m.manifestPath()); err == nil {
		for i := range man.Plugins {
			byID[man.Plugins[i].ID] = rule{man.Plugins[i].IdleUnload, man.Plugins[i].IdleUnloadMinutes}
		}
	}
	// 活跃会话等待集合：等待用户回复（如 listen_music"1 选歌"）的插件 不参与休眠——休眠会杀子进程、丢 Python 侧 SessionWaiter 状态并注销 宿主条目，用户回复将石沉大海。等待自带超时，超时后插件自然恢复 休眠资格，不影响休眠策略长期目标。
	waitingPlugins := map[string]bool{}
	m.sessionWaitMu.Lock()
	for _, e := range m.sessionWaitReg {
		waitingPlugins[e.pluginName] = true
	}
	m.sessionWaitMu.Unlock()

	now := time.Now()
	for _, inst := range insts {
		// Native 插件进程内常驻、不可 kill/休眠（Go plugin 不可卸载，见 §7）。
		if inst.Runtime == "native" {
			continue
		}
		// 进行中的 RPC 不判闲：避免正在执行命令/工具的插件被回收。
		if inst.activeRPC.Load() > 0 {
			continue
		}
		if waitingPlugins[inst.Name] || waitingPlugins[inst.ID] {
			continue // 有活跃会话等待：本轮不休眠
		}
		r, ok := byID[inst.ID]
		if !ok || !r.allow {
			continue // 常驻插件（IdleUnload=false）不参与清扫
		}
		// 单插件独立控制：仅用插件自身分钟数，禁止全局回退。未设独立阈值则不休眠。
		if r.minutes <= 0 {
			continue
		}
		timeout := time.Duration(r.minutes) * time.Minute
		if !inst.IsIdle(now, timeout) {
			continue
		}
		// 防"旧 timer 误杀新实例"：确认注册表里仍是同一个实例且仍闲置， 避免刚被 Lazy Load 唤醒的实例被上一轮清扫捕获的旧指针连带卸载。
		m.mu.RLock()
		cur, ok := m.instances[inst.ID]
		idle := ok && cur == inst && cur.activeRPC.Load() == 0 && cur.IsIdle(now, timeout)
		m.mu.RUnlock()
		if !idle {
			continue
		}
		if _, err := m.unloadIdleChecked(inst.ID, timeout); err != nil && !errors.Is(err, ErrPluginNotLoaded) {
			logger.I18nWarn("闲置休眠插件 %s 失败: %v", inst.ID, err)
		}
	}
}

// unloadIdleChecked 在 per-plugin 生命周期锁内重验"仍是快照中的同一实例、 无进行中 RPC、且按当前时间仍闲置"后才休眠——封死 sweep 双重检查与 UnloadIdle 拿锁之间被 EnsureLoaded 唤醒的竞态窗口（否则刚唤醒、正在 服务的实例会被锁内拿到并直接停掉，触发进程泄漏与 RPC 打到死实例）。 返回 unloaded 表示本次是否真正执行了休眠（未运行/进行中 RPC/已不再闲置 均为 false）；休眠日志只在 unloadCoreLocked 锁内权威点打印一次。
func (m *SubprocessManager) unloadIdleChecked(id string, timeout time.Duration) (unloaded bool, err error) {
	unlock := m.lockOp(id)
	defer unlock()
	m.mu.RLock()
	inst, ok := m.instances[id]
	m.mu.RUnlock()
	if !ok {
		return false, fmt.Errorf("plugin %s: %w", id, ErrPluginNotLoaded)
	}
	if inst.activeRPC.Load() > 0 {
		return false, nil // 进行中 RPC：跳过本轮
	}
	// 用当前时间重验（新唤醒实例 lastActive=唤醒时刻 > sweep 快照 now， 必然不满足闲置 → 跳过）。
	if !inst.IsIdle(time.Now(), timeout) {
		return false, nil
	}
	if err := m.unloadCoreLocked(id, false); err != nil {
		return false, err
	}
	return true, nil
}

// EnsureLoaded returns the running instance for id, lazily re-loading it from the manifest when it was previously unloaded (idle sweep or manual unload). This is the lazy-load half of the process-pool lifecycle: a triggered plugin that is not running is brought back on demand. On success it fires OnInstancesChanged so the host re-bridges the handlers.
func (m *SubprocessManager) EnsureLoaded(ctx context.Context, id string) (*PluginInstance, error) {
	if inst := m.Get(id); inst != nil {
		return inst, nil
	}
	man, err := LoadManifest(m.manifestPath())
	if err != nil {
		return nil, fmt.Errorf("读取插件清单: %w", err)
	}
	e := man.Get(id)
	if e == nil || !e.Enabled {
		return nil, fmt.Errorf("插件 %s 未安装或已被禁用", id)
	}
	lang := e.Language
	if lang == "" {
		lang = "go"
	}
	inst, err := m.loadLang(ctx, id, e.Binary, lang, true)
	if err != nil {
		return nil, fmt.Errorf("唤醒插件 %s: %w", id, err)
	}
	// 注意：不触发 OnInstancesChanged——闲置休眠保留着 star handler， 调用方（resolveActive）直接用返回的新实例 RPC，handler 无需重建； 避免在 handler 执行中并发重建 handler 表。
	return inst, nil
}

// List returns all running plugin instances.
func (m *SubprocessManager) List() []*PluginInstance {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*PluginInstance, 0, len(m.instances))
	for _, inst := range m.instances {
		out = append(out, inst)
	}
	return out
}

// RegisteredPlugins 返回所有已加载过（含闲置休眠）的插件：运行中的返回 真实实例；休眠插件返回仅含 ID+Meta 的占位实例（Client 为 nil，由 star handler 经 resolveActive 懒加载唤醒，不依赖 inst.Client）。供 RebridgePlugins 一次性重建全部插件 handler，保证休眠插件指令/过滤器/钩子 在任意一次 Rebridge（启用/卸载/重载其它插件）后依然注册。
func (m *SubprocessManager) RegisteredPlugins() []*PluginInstance {
	m.mu.RLock()
	running := make(map[string]*PluginInstance, len(m.instances))
	for id, inst := range m.instances {
		running[id] = inst
	}
	m.mu.RUnlock()

	m.handlerMetaMu.RLock()
	ids := make([]string, 0, len(m.handlerMeta))
	for id := range m.handlerMeta {
		ids = append(ids, id)
	}
	m.handlerMetaMu.RUnlock()

	out := make([]*PluginInstance, 0, len(ids))
	for _, id := range ids {
		if inst, ok := running[id]; ok {
			out = append(out, inst)
			continue
		}
		meta := m.HandlerMetaByID(id)
		if meta == nil {
			continue
		}
		out = append(out, &PluginInstance{
			ID:   id,
			Name: meta.Name,
			Meta: meta,
		})
	}
	return out
}

// Clients returns the RPC client of every running plugin (for the star bridge).
func (m *SubprocessManager) Clients() map[string]pluginsdk.PluginClient {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]pluginsdk.PluginClient, len(m.instances))
	for id, inst := range m.instances {
		out[id] = inst.Client
	}
	return out
}

// Failed returns plugins that crashed too many times and were taken down.
func (m *SubprocessManager) Failed() map[string]error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]error, len(m.failures))
	for id, err := range m.failures {
		out[id] = err
	}
	return out
}

// Shutdown stops the manager and all plugin processes. Safe to call once at application exit.
func (m *SubprocessManager) Shutdown() {
	m.cancel()
	m.mu.Lock()
	insts := make([]*PluginInstance, 0, len(m.instances))
	for _, inst := range m.instances {
		insts = append(insts, inst)
	}
	m.instances = make(map[string]*PluginInstance)
	// 代际自增：在途 restart 写回 map 前会对比 gen，发现表已被换掉则丢弃 新实例并 teardown，避免实例落入无人回收的新表。
	m.gen++
	m.mu.Unlock()
	m.toolRegMu.Lock()
	m.toolRegistry = make(map[string]toolRegEntry)
	m.toolRegMu.Unlock()
	m.bridgeHooksMu.Lock()
	m.bridgeHooks = make(map[string]map[string]struct{})
	m.bridgeHooksMu.Unlock()

	for _, inst := range insts {
		inst.mu.Lock()
		inst.stopped = true
		inst.mu.Unlock()
		m.teardownInstance(inst)
	}
	// 停共享 Runtime 进程（在实例 teardown 之后）：共享实例的 teardown 只经
	// ManagePlugin 卸载单插件、绝不 kill 共享进程（它不在 instances 表里，由
	// PythonRuntimeManager 独立管理）——不在此处显式停止，Windows/macOS 会
	// 泄漏孤儿 Python 进程，且共享进程的握手端口段永不归还。放在实例卸载后
	// 可让 Cleanup/UnloadPlugin RPC 先优雅完成。幂等（shutdownOnce），未用过
	// 共享模式时（sharedRTMgr==nil）为空操作。
	if srtm := m.sharedRuntimeManagerIfAny(); srtm != nil {
		srtm.Shutdown()
	}
	logger.I18nInfo("子进程插件管理器已关闭 (%d 个插件已停止)", len(insts))
}

// SetAutoRestart enables/disables automatic crash restarts. 保持导出字段为普通 bool 以便现有调用方直接赋值（如测试），读写统一走 m.mu 加锁同步，避免与 handleExit 的读取产生数据竞争。
func (m *SubprocessManager) SetAutoRestart(enabled bool) {
	m.mu.Lock()
	m.AutoRestart = enabled
	m.mu.Unlock()
}

// startInstance launches one plugin subprocess (compiled Go binary or Python source tree) and performs the handshake + first Register call. On any failure the process is killed and resources released. It holds startInstanceMu for its whole lifetime so the SDK-side process-global go-plugin 握手端口全局分配器：为每个插件实例分配独占单端口。 背景：go-plugin 默认端口范围（10000-25000）下多个插件进程会尝试绑定同一 起始端口，而 gRPC 的 SO_REUSEPORT 允许双绑 → 宿主连接可能被内核路由到 错误的插件进程（Register 元数据串台，如 box 返回 meme_manager）。分配器 必须是进程级全局（不能 per-manager），否则并发实例/测试管理器会重复分配。
var (
	globalPortMu   sync.Mutex
	globalPortUsed = map[int]struct{}{}
)

// allocPluginPort 分配一个握手端口区间起点：从 base 起向上扫描第一个未使用端口 p，返回 [p, p+15]。base<=0 时用 go-plugin 默认起始值 10000；limit<=0 或 >65535 时取 65535。扫描要求 p+15 <= limit，保证整个返回区间落在 [base, limit] 内，不会越过配置的 MaxPort 上界。 除进程内已分配记录外，还会检测端口 p 当前是否被监听（孤儿插件进程、其他 服务的残留监听），占用则跳过——否则 SO_REUSEPORT 双绑会让宿主连接被 内核路由到错误的进程（Register 元数据串台）。 端口耗尽（区间放不下）时返回 0,0，调用方应停止启动并上报错误。
//
// 返回 16 端口小区间而非单端口：宿主探测 p 空闲与子进程真正 bind p 之间存在时间窗
// （上一个实例的僵尸子进程尚未完全释放端口、Windows 动态端口瞬占等），单端口方案
// 会让子进程 "Couldn't bind plugin TCP listener" 直接失败（Windows CI 实测根因）。
// 子进程侧（hashicorp plugin.Serve 与 Python 桥）本就在 [min,max] 内逐个尝试并把
// 实际端口写进握手行，故放宽区间即获得瞬来自愈能力，仍保留独占区间防串台。
func allocPluginPort(base, limit int) (uint, uint) {
	globalPortMu.Lock()
	defer globalPortMu.Unlock()
	if base <= 0 {
		base = 10000
	}
	if limit <= 0 || limit > 65535 {
		limit = 65535
	}
	for p := base; p+15 <= limit; p++ {
		if _, used := globalPortUsed[p]; !used && !portInUse(p) {
			max := p + 15 // 循环条件保证 max <= limit <= 65535
			// 整个区间登记为已用：避免相邻分配区间重叠导致子进程在区间内
			// 互相抢端口（防串台语义保持）。
			for q := p; q <= max; q++ {
				globalPortUsed[q] = struct{}{}
			}
			return uint(p), uint(max) // #nosec G115 -- 端口从 base(≥1) 起向上扫描，int→uint 不溢出
		}
	}
	return 0, 0
}

// waitExeHandleReleased Windows 上被终止的子进程 exe 文件句柄释放有毫秒~秒级
// 滞后（TerminateProcess 异步 + 杀软/索引器扫新文件），测试的 t.TempDir 清理
// 会撞 "Access is denied" 假红。轮询写打开探测直到句柄放开或超时。非 Windows/
// 路径不存在时快速返回。
func waitExeHandleReleased(abs string) {
	if runtime.GOOS != "windows" || abs == "" {
		return
	}
	deadline := time.Now().Add(8 * time.Second)
	for {
		f, err := os.OpenFile(abs, os.O_WRONLY, 0)
		if err != nil {
			if time.Now().After(deadline) {
				return
			}
			time.Sleep(100 * time.Millisecond)
			continue
		}
		_ = f.Close()
		return
	}
}

// releasePluginPort 归还握手端口区间起点（实例 teardown/启动失败时调用；0 = 未分配， 直接忽略）。按与 allocPluginPort 相同的推导归还 [p, p+15] 整个区间，可被后续插件重新使用。
func releasePluginPort(p uint) {
	if p == 0 {
		return
	}
	globalPortMu.Lock()
	for q := int(p); q <= min(int(p)+15, 65535); q++ {
		delete(globalPortUsed, q)
	}
	globalPortMu.Unlock()
}

// portInUse 探测 127.0.0.1:p 是否已被监听（绑定成功=空闲；失败=被占）。
func portInUse(p int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
	if err != nil {
		return true
	}
	_ = l.Close()
	return false
}

// allocPortRange 在配置的 [MinPort, MaxPort] 内分配（测试/显式端口范围场景）。
// MaxPort 作为真正的上界：分配区间必须整段落下，放不下即耗尽返回 0,0。
func (m *SubprocessManager) allocPortRange() (uint, uint) {
	return allocPluginPort(m.MinPort, m.MaxPort)
}

// allocPortRangeDefault 从默认起始端口（10000）起分配（生产默认）。
func (m *SubprocessManager) allocPortRangeDefault() (uint, uint) {
	return allocPluginPort(0, 0)
}

// hostPluginID cannot be clobbered by a concurrently loading plugin.
func (m *SubprocessManager) startInstance(ctx context.Context, id, binary, language string) (*PluginInstance, error) {
	startInstanceMu.Lock()
	defer startInstanceMu.Unlock()

	// astrbot_version 兼容校验（对齐 Python 加载即拒）：所有加载路径
	//（首次加载 / 启用 / 重启恢复 / 闲置唤醒 / 崩溃重启 / Reload）最终都汇聚
	// 到 startInstance，从 manifest 读取安装时持久化的 spec 做校验；不满足则
	// 拒绝启动并给出明确错误。新装插件此时尚未 recordInstall（entry 不存在
	// 或为旧条目），其 metadata 已在 InstallFromSource 校验。
	if spec := m.installedAstrbotVersion(id); spec != "" {
		if err := CheckAstrbotVersionCompatibility(spec); err != nil {
			return nil, fmt.Errorf("插件 %s 与当前 AstrBot 版本不兼容，已拒绝加载: %w", id, err)
		}
	}

	abs, err := filepath.Abs(binary)
	if err != nil {
		return nil, fmt.Errorf("resolve binary: %w", err)
	}
	if info, err := os.Stat(abs); err != nil || (info.IsDir() && language != "python") {
		return nil, fmt.Errorf("plugin binary not found: %s", abs)
	}

	// 插件子进程工作目录设为统一数据根目录 data/plugins_data/<id>，插件写相对 路径的运行时数据（修仙存档、表情库等）自动落盘于此，便于管理/备份/卸载。
	pluginDataRoot := m.pluginDataRoot(id)
	// cmd.Dir 必须是绝对路径：Go fork 子进程先 chdir(cmd.Dir) 再 execve，相对 路径会相对宿主进程 cwd 解析（宿主 cwd 不稳即错位），且相对 PythonBin 会 按此 cwd 二次解析。与 pythonRuntime 返回的绝对 PythonBin 一起兜底。
	if abs, err := filepath.Abs(pluginDataRoot); err == nil {
		pluginDataRoot = abs
	}
	// #nosec G301 -- 插件数据目录（用户态）
	if err := os.MkdirAll(pluginDataRoot, 0o755); err != nil {
		return nil, fmt.Errorf("create plugin data dir: %w", err)
	}

	// Python 插件：python3 -m astrbot._bridge.server <源码目录>
	if language == "python" {
		// 运行方式分流（方案第 2 节）：manifest 标记 python-shared 的插件接入
		// 共享 Runtime（单进程多租户）；python-grpc / python-isolated 走既有
		// 一插件一进程路径（isoalted 复用 grpc 进程边界）。
		depsConflict := false
		if m.pluginWantsSharedRuntime(id) {
			inst, err := m.startSharedInstance(ctx, id, abs)
			if err == nil {
				return inst, nil
			}
			if !errors.Is(err, errSharedDepsConflict) {
				return nil, err
			}
			// 依赖版本冲突：拒绝加入共享 Runtime，回退独立 python-grpc 进程
			//（方案第 9 节）。shared 与 grpc 共用同一 venv，冲突时以独立进程
			// 边界隔离运行状态，避免污染整个共享进程。
			depsConflict = true
			logger.I18nWarn("插件 %s 与共享 Runtime 依赖冲突，回退独立 python-grpc 进程: %v", id, err)
		}
		env, err := m.pythonRuntime()
		if err != nil {
			return nil, fmt.Errorf("python runtime: %w", err)
		}
		// venv 可能刚被重建（缓存失效/外部清理）：宿主基础依赖重装后，插件 自身 requirements.txt 不会自动重装。每次启动前若源码目录有 requirements.txt 则尝试安装——装过时 pip 命中缓存秒回，开销可忽略； 缺依赖插件也能加载（加载失败会清晰报 ModuleNotFoundError 而非 挂死）。失败仅告警，不阻止启动（与安装路径 installPythonSource 一致）。共享 Runtime 路径（startSharedInstance）做同样准备（方案第 9 节语义一致）。
		//
		// 依赖冲突回退：**跳过**安装，避免把冲突版本装进共享 venv 覆盖共享
		// Runtime 成员已依赖的包（方案第 9 节：不允许为强行运行而覆盖/降级/
		// 升级他人已依赖的包）。缺依赖插件会以清晰 ModuleNotFoundError 暴露，
		// 真正需要独立依赖环境的插件应等待 per-plugin venv（后续项）。
		if depsConflict {
			logger.I18nWarn("插件 %s 因依赖冲突回退独立进程：跳过 requirements 安装，避免覆盖共享 Runtime 已装依赖", id)
		} else {
			m.ensurePluginRequirements(ctx, abs)
		}
		buildCmd := func() *exec.Cmd {
			cmd := exec.Command(env.PythonBin, "-m", "astrbot._bridge.server", abs) // #nosec G204 -- 启动插件进程（插件系统核心）; nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
			cmd.Dir = pluginDataRoot
			cmd.Env = env.Env(abs, m.dataDir)
			// 宿主能力注入：Python 插件经 HostBridge.has() 查询宿主公开了哪些 平台/能力（ASTRBOT_HOST_CAPABILITIES）。未设置能力（空集）时不注入 变量，插件侧容错为空集。
			if caps := m.hostCapabilitiesSnapshot(); len(caps) > 0 {
				cmd.Env = append(cmd.Env, "ASTRBOT_HOST_CAPABILITIES="+strings.Join(caps, ","))
			}
			// per-plugin 日志级别：Python 桥启动时经 ASTRBOT_PLUGIN_LOG_LEVEL 设置 root logger 过滤级别（对齐 Python effective = 覆盖 || 全局）。
			if lvl := m.logLevels.EffectivePluginLogLevel(id); lvl != "" {
				cmd.Env = append(cmd.Env, "ASTRBOT_PLUGIN_LOG_LEVEL="+lvl)
			}
			return cmd
		}
		// Python 插件的 stderr 走 [ASTRBOT] 协议解析器（go-plugin 逐行转发 到 cfg.Stderr）：启动失败时能把 go-plugin 笼统的握手错误提升为 phase 化的清晰错误。Go 插件保持 go-plugin 默认行为（parser=nil）。
		inst, err := m.dispensePluginRetry(ctx, id, abs, language, buildCmd, newAstrbotStartupParser)
		if err != nil {
			return nil, err
		}
		// 标记当前实际运行方式为独立 python-grpc 进程（shared 实例在
		// startSharedInstance 里标 "python-shared"）。此前该字段为零值 ""，
		// RefreshStatus 的迁回判定（inst.Runtime == "python-grpc"）永不成立，
		// 被隔离的插件即使持续健康也无法迁回共享 Runtime。
		inst.Runtime = "python-grpc"
		return inst, nil
	}

	buildCmd := func() *exec.Cmd {
		cmd := exec.Command(abs) // #nosec G204 -- 启动 Go 插件可执行文件（插件系统核心）; nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command
		cmd.Dir = pluginDataRoot
		return cmd
	}
	// Go 插件同样接 stderr 采集器：握手失败（Windows CI 上"Unrecognized remote plugin
	// message"空尾串）时可回吐子进程真实输出定位根因；无 [ASTRBOT] 协议行时按原文诊断。
	return m.dispensePluginRetry(ctx, id, abs, language, buildCmd, newAstrbotStartupParser)
}

// loadNativeInstance loads a Go plugin shared library in-process (Native
// runtime) and calls it directly: plugin.Open -> exported entry -> in-process
// PluginService. No subprocess, no gRPC, no protobuf-RPC, no rendezvous.
//
// 锁契约：仅在 plugin.Open + entry（OnLoad/SDK 全局写入窗口）内短持
// startInstanceMu；Register 等慢步骤在全局锁外，由调用方 loadLocked 的
// per-plugin lockOp(id) 串行。见函数内注释。
//
// 生命周期：Native 插件与本进程共享地址空间，不能被 kill / 卸载 / 闲置休眠
// （§8/§9/§10）；更新、禁用、卸载、重载均需重启 AstrBot。
func (m *SubprocessManager) loadNativeInstance(ctx context.Context, id, libPath string) (*PluginInstance, error) {
	// CGO 前置检测：宿主以 CGO_ENABLED=0 构建时 stdlib `plugin` 包是返回
	// "plugin: not implemented" 的桩，错误晦涩难懂。这里在 Open 之前按 i18n
	// 键（plugin.native.cgo_disabled，zh_CN/en_US locale 均已登记）返回清晰
	// 错误，提示换用 gRPC 运行方式或安装 CGO 版宿主。检测读的是编译期常量，
	// 无竞态；plugin.Open 真正失败时仍返回原始错误兜底。
	if !nativeHostCGOAvailable {
		return nil, errors.New(i18n.Get("插件 %s: Native（进程内 .so/.dll）运行方式要求宿主以 CGO_ENABLED=1 构建，当前宿主未启用 CGO；请改用 gRPC 运行方式，或安装 CGO 构建的 AstrBot 版本", id))
	}

	if spec := m.installedAstrbotVersion(id); spec != "" {
		if err := CheckAstrbotVersionCompatibility(spec); err != nil {
			return nil, fmt.Errorf("插件 %s 与当前 AstrBot 版本不兼容，已拒绝加载: %w", id, err)
		}
	}
	abs, err := filepath.Abs(libPath)
	if err != nil {
		return nil, fmt.Errorf("resolve plugin path: %w", err)
	}
	if info, err := os.Stat(abs); err != nil || info.IsDir() {
		return nil, fmt.Errorf("plugin library not found: %s", abs)
	}

	// 短临界区（对齐旧 rendezvous 架构的 "Setenv → entry 串行窗口"）：只在
	// 持有 startInstanceMu 期间执行 plugin.Open + entry。entry 内部会跑
	// OnLoad（任意第三方代码，可能秒级耗时）并经 native.Serve 写 SDK 进程级
	// 全局 hostCallerFn——这是必须串行的真实窗口。此前整个函数（含最长
	// registerTimeout=90s 的 Register）全程持锁，一个 native 插件卡顿会阻塞
	// 所有其他插件的启动。
	//
	// 残余限制（SDK v2.0.4 侧全局，宿主无法根除）：native.Serve 写
	// hostCallerFn 不持 SDK 的 bindMu，与已加载插件的在途反向调用存在理论
	// 竞态；SDK 侧 NativeClient.enter() 已按调用串行化绑定，本临界区进一步
	// 串行化了唯一的裸写点，实际风险收敛到最小。
	startInstanceMu.Lock()
	client, cleanup, err := openNativePlugin(abs, id)
	startInstanceMu.Unlock()
	if err != nil {
		return nil, err
	}

	// Register 在全局锁外执行：NativeClient.Register 经 SDK bindMu 串行化
	// 全局重绑定，进程内直调无握手；同一插件的并发加载由调用方 loadLocked
	// 持有的 per-plugin lockOp(id) 互斥，跨插件不再互相阻塞。
	regCtx, cancel := context.WithTimeout(ctx, registerTimeout)
	defer cancel()
	meta, err := client.Register(regCtx)
	if err != nil {
		if cleanup != nil {
			_ = cleanup()
		}
		return nil, fmt.Errorf("native plugin %s register: %w", id, err)
	}

	inst := &PluginInstance{
		ID:        id,
		Name:      meta.Name,
		Version:   meta.Version,
		Binary:    abs,
		StartedAt: time.Now(),
		Language:  "go",
		Runtime:   "native",
		Client:    client,
		Meta:      &meta,
	}
	return inst, nil
}

// pluginRuntime 返回插件 manifest 中记录的运行方式（"grpc" 缺省）。
func (m *SubprocessManager) pluginRuntime(id string) string {
	if man, err := LoadManifest(m.manifestPath()); err == nil {
		if e := man.Get(id); e != nil {
			if e.Runtime == "native" {
				return "native"
			}
		}
	}
	return "grpc"
}

// runtimeFromOpts 返回安装请求对应的运行方式（"native" 或 "grpc" 缺省）。
func runtimeFromOpts(opts InstallOptions) string {
	if opts.Native {
		return "native"
	}
	return "grpc"
}

// pythonRuntime resolves (once) the Python subprocess environment: SDK extraction + venv/grpcio preparation + (optionally) downloading a bundled Python when the system has none. The first Python plugin load may take a while (download / venv creation + pip install). 供给模式取宿主配置 （pipDepsMode：lazy 核心层 / full 全量 / 空按 pysdk 默认 lazy）。
func (m *SubprocessManager) pythonRuntime() (*pysdk.RuntimeEnv, error) {
	return m.pythonRuntimeWithStage(nil, m.pipDepsMode)
}

// pythonRuntimeWithStage is pythonRuntime with a stage callback surfaced to the WebUI install dialog (e.g. "下载 Python 解释器…") and an explicit deps layering mode（安装路径用 InstallOptions.DepsChoice 解析出的模式覆盖）。
func (m *SubprocessManager) pythonRuntimeWithStage(stage func(string), depsMode string) (*pysdk.RuntimeEnv, error) {
	m.pythonEnvMu.Lock()
	defer m.pythonEnvMu.Unlock()
	if m.pythonEnv != nil {
		// 缓存校验：venv/解释器可能被外部清理（如 ~/.cache 被系统回收、 用户手动删除），缓存命中但解释器/SDK 目录已不存在时丢弃缓存 重新准备——否则插件闲置休眠后唤醒（EnsureLoaded → startInstance） 会拿一个不存在的解释器启动子进程（"python-venv-xxx/bin/python 路径不存在"），LLM 工具调用（executePluginTool）随之失败。
		if pythonEnvUsable(m.pythonEnv) {
			return m.pythonEnv, nil
		}
		logger.I18nWarn("Python 运行时缓存失效（解释器/SDK 目录不存在），重新准备…")
		m.pythonEnv = nil
	}
	// 宿主 venv 基础依赖安装（pysdk 内部 pip）也用 config 的 PyPI 镜像； 依赖分层模式（lazy 核心层 / full 全量）随之透传给 venv 供给。
	pysdk.SetPyPIIndex(m.pipIndex)
	env, err := pysdk.PrepareRuntimeWithDepsMode(m.dataDir, stage, depsMode)
	if err != nil {
		return nil, err
	}
	m.pythonEnv = env
	return env, nil
}

// pythonEnvUsable 校验缓存的 Python 运行时仍可用：解释器文件与 SDK 目录 必须存在。只做轻量 stat 检查（不跑 import 探测），覆盖 venv 缓存被外部 清理的场景；不通过时调用方丢弃缓存走 PrepareRuntimeWithStage 全量重建 （EnsureVenv 会重建 venv 并重装宿主依赖）。
func pythonEnvUsable(env *pysdk.RuntimeEnv) bool {
	if env == nil {
		return false
	}
	info, err := os.Stat(env.PythonBin)
	if err != nil || info.IsDir() {
		return false
	}
	if sdk, err := os.Stat(env.SDKDir); err != nil || !sdk.IsDir() {
		return false
	}
	return true
}

// dispensePlugin runs the go-plugin handshake against a prepared command. stderrParser is non-nil for Python plugins: their stderr lines are routed through the [ASTRBOT] protocol parser and phase-aware startup errors.
// dispenseHandshake 完成 go-plugin 握手并返回 (raw, pc, pid, minp)。单插件
// （python-grpc）与共享 Runtime（python-shared）两条路径共用：前者随后
// Register + 构建 PluginInstance；后者作为共享进程句柄。
func (m *SubprocessManager) dispenseHandshake(ctx context.Context, id, abs, language string, cmd *exec.Cmd, stderrParser *astrbotStartupParser) (*goplugin.Client, pluginsdk.PluginClient, int, uint, error) {
	// 进程组隔离（Linux 附加 Pdeathsig）：宿主死亡/退出时内核自动回收插件， teardown 时按组杀整棵进程树（见 process_*.go）。
	setupChildProcess(cmd)
	cfg := &goplugin.ClientConfig{
		HandshakeConfig:  grpctransport.Handshake,
		Plugins:          grpctransport.PluginMap,
		Cmd:              cmd,
		AllowedProtocols: []goplugin.Protocol{goplugin.ProtocolGRPC},
		Managed:          true,
		// 与 go-plugin 默认 logger 一致（DefaultOutput/Name=plugin），套一层 过滤器吞掉 Python SDK 保活空包（channel=INVALID）的告警刷屏。 级别用 Debug：go-plugin 的 Trace 会在 SDK stdio 保活流下每秒打 一条 "waiting for stdio data"（每收到一条 stdio 数据一条）， 多插件时彻底刷屏，且 Trace 信息无排障价值。
		Logger: stdioFilterLogger{Logger: hclog.New(&hclog.LoggerOptions{
			Output: hclog.DefaultOutput,
			Level:  hclog.Debug,
			Name:   "plugin",
		})},
	}
	if stderrParser != nil {
		stderrParser.lang = language
		cfg.Stderr = stderrParser
	}
	// 每个插件分配独占握手端口（见 portAllocMu 注释）：避免 SO_REUSEPORT 同端口双绑导致宿主连接路由到错误的插件进程。
	var minp, maxp uint
	if m.MaxPort > 0 && m.MinPort > 0 {
		minp, maxp = m.allocPortRange()
	} else {
		minp, maxp = m.allocPortRangeDefault()
	}
	if minp == 0 {
		return nil, nil, 0, 0, m.wrapStartError(stderrParser, fmt.Errorf("start plugin %s: 无可分配握手端口", id))
	}
	cfg.MinPort, cfg.MaxPort = minp, maxp
	raw := goplugin.NewClient(cfg)

	// go-plugin's handshake has no built-in timeout; enforce one.
	type dispenseResult struct {
		pc  pluginsdk.PluginClient
		pid int // direct child pid once the process has started (0 = not started)
		err error
	}
	resCh := make(chan dispenseResult, 1)
	go func() {
		// 绑定当前插件身份：go-plugin Dispense 时宿主 accept HostService，
		// SDK 据此刻的当前 id 给 per-connection hostServiceServer 绑定两个身份：
		//   - connKey = 此处的 manifest id：管理鉴权键（SetPluginAdminList/
		//     hostAdminAuthorized 按 manifest id 精确匹配），Register 后也不会被改写；
		//   - pluginID（注册名）：Register 后由 BindHostServiceName 更新，仅用于
		//     GetConfig/SetConfig 的配置归属校验。
		// manifest id 由宿主分配、插件无法自报，故注册名重名无法冒充管理员（p11）。
		pluginsdk.SetCurrentHostPluginID(id)
		defer pluginsdk.SetCurrentHostPluginID("")
		var pid int
		proto, err := raw.Client()
		if cmd.Process != nil {
			pid = cmd.Process.Pid
		}
		if err != nil {
			resCh <- dispenseResult{pid: pid, err: err}
			return
		}
		rpcClient, err := proto.Dispense("plugin_service")
		if err != nil {
			resCh <- dispenseResult{pid: pid, err: err}
			return
		}
		pc, ok := rpcClient.(*grpctransport.Client)
		if !ok {
			resCh <- dispenseResult{pid: pid, err: fmt.Errorf("unexpected plugin client type %T", rpcClient)}
			return
		}
		resCh <- dispenseResult{pc: pc, pid: pid}
	}()

	var pc pluginsdk.PluginClient
	var pid int
	select {
	case res := <-resCh:
		if res.err != nil {
			raw.Kill()
			releasePluginPort(minp)
			// 握手失败时直接子进程可能已退出（killProcessGroup 对 ESRCH 视为 完成），但 Python 桥可能已拉起子进程：按组回收兜底。
			killProcessGroup(&PluginInstance{pgid: res.pid})
			waitExeHandleReleased(abs)
			return nil, nil, 0, 0, m.wrapStartError(stderrParser, fmt.Errorf("start plugin %s: %w", id, res.err))
		}
		pc = res.pc
		pid = res.pid
	case <-time.After(startTimeout):
		// 杀进程先让 dispense goroutine 结束，再取回可能已创建的 pluginsdk.PluginClient（持有 gRPC conn + HostService server）并关闭， 避免反复 Load 泄漏连接与 goroutine。
		raw.Kill()
		releasePluginPort(minp)
		res := <-resCh
		killProcessGroup(&PluginInstance{pgid: res.pid})
		if res.pc != nil {
			_ = res.pc.Close()
		}
		waitExeHandleReleased(abs)
		return nil, nil, 0, 0, m.wrapStartError(stderrParser, fmt.Errorf("start plugin %s: handshake timed out after %v", id, startTimeout))
	case <-m.ctx.Done():
		raw.Kill()
		releasePluginPort(minp)
		res := <-resCh
		killProcessGroup(&PluginInstance{pgid: res.pid})
		if res.pc != nil {
			_ = res.pc.Close()
		}
		waitExeHandleReleased(abs)
		return nil, nil, 0, 0, m.wrapStartError(stderrParser, fmt.Errorf("start plugin %s: manager shutting down", id))
	}
	return raw, pc, pid, minp, nil
}

func (m *SubprocessManager) dispensePlugin(ctx context.Context, id, abs, language string, cmd *exec.Cmd, stderrParser *astrbotStartupParser) (*PluginInstance, error) {
	raw, pc, pid, minp, err := m.dispenseHandshake(ctx, id, abs, language, cmd, stderrParser)
	if err != nil {
		return nil, err
	}

	regCtx, cancel := context.WithTimeout(ctx, registerTimeout)
	defer cancel()
	meta, err := pc.Register(regCtx)
	if err != nil {
		_ = pc.Close()
		raw.Kill()
		releasePluginPort(minp)
		killProcessGroup(&PluginInstance{pgid: pid})
		waitExeHandleReleased(abs)
		return nil, m.wrapStartError(stderrParser, fmt.Errorf("plugin %s Register: %w", id, err))
	}
	logger.I18nInfo("startInstance %s: Register meta name=%q version=%q (pid=%d)", id,
		meta.Name, meta.Version, cmd.Process.Pid)
	// 用 Register 返回的注册名更新 HostService 连接的"配置归属"身份（accept
	// 时只绑定 manifest id，name 与 id 可能不同）。之后插件 GetConfig/SetConfig
	// 传的 name 与注册名一致，配置归属校验才能通过。
	// 注意：BindHostServiceName 只改注册名，不改 connKey——管理鉴权始终以 accept
	// 时绑定的 manifest id 为准，注册名不得反过来覆盖鉴权键（p11）。
	if meta.Name != "" {
		pluginsdk.BindHostServiceName(id, meta.Name)
	}

	inst := &PluginInstance{
		ID:            id,
		Name:          meta.Name,
		Version:       normalizePluginVersion(meta.Version),
		Binary:        abs,
		Language:      language,
		Client:        pc,
		Meta:          &meta,
		raw:           raw,
		pgid:          pid, // Setpgid 后进程组 id = 直接子进程 pid
		handshakePort: minp,
		StartedAt:     time.Now(),
		owner:         m,
	}
	// 登记 handler 元数据：休眠后实例被移出 instances 表，但元数据保留， 供 RebridgePlugins 重建休眠插件的 star handler（命令/过滤器/钩子）。
	m.setHandlerMeta(id, &meta)
	inst.Touch() // 新加载实例视为活跃，避免被闲置清扫立刻回收
	// Register 快照里的工具（Go 插件在 Register 元数据中声明）先入注册表； Python 插件工具晚于 Register 注册，由首次 RefreshTools 回写。
	if len(meta.Tools) > 0 {
		m.setPluginTools(id, meta.Tools)
	}
	return inst, nil
}

// dispensePluginRetry starts an independent plugin process (python-grpc / Go)
// and retries the handshake+Register up to startRetryCount times, 5s apart.
// buildCmd must return a fresh exec.Cmd on every attempt: a failed go-plugin
// client kills its process, so the previous cmd cannot be reused. newParser is
// invoked per attempt so each failure carries its own stderr diagnostics.
func (m *SubprocessManager) dispensePluginRetry(ctx context.Context, id, abs, language string, buildCmd func() *exec.Cmd, newParser func() *astrbotStartupParser) (*PluginInstance, error) {
	var inst *PluginInstance
	var lastErr error
	for attempt := 0; attempt <= startRetryCount; attempt++ {
		if attempt > 0 {
			logger.I18nWarn("插件 %s 启动失败，%v 后重试 (%d/%d): %v",
				id, startRetryInterval, attempt, startRetryCount, lastErr)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(startRetryInterval):
			}
		}
		inst, lastErr = m.dispensePlugin(ctx, id, abs, language, buildCmd(), newParser())
		if lastErr == nil {
			return inst, nil
		}
	}
	return nil, lastErr
}

// wrapStartError 提升 Python 插件启动失败的错误：若 stderr 的 [ASTRBOT] 协议捕获了 STARTUP_ERROR 行，则把 go-plugin 笼统的握手错误替换为 phase 化的清晰错误（原始 go-plugin 错误拼接在后）。没有捕获到 STARTUP_ERROR（或 parser 为 nil，即 Go 插件）时原样返回。
func (m *SubprocessManager) wrapStartError(parser *astrbotStartupParser, err error) error {
	if parser == nil || err == nil {
		return err
	}
	// go-plugin 在 Kill 时已排空 stderr 管道，STARTUP_ERROR 行通常已落地； 给 1s 兜底等 stderr 转发协程完成，避免竞态丢掉错误行。
	se := parser.WaitError(1 * time.Second)
	kind := "Python"
	switch strings.ToLower(parser.lang) {
	case "go":
		kind = "Go"
	}
	if se == nil {
		// 无 [ASTRBOT] 协议错误（Go 插件或早退的 Python）：回吐子进程 stderr 尾部，
		// 否则 Windows 上只剩 "Unrecognized remote plugin message:" 无线索。
		if tail := parser.Tail(); tail != "" {
			return fmt.Errorf("%s 插件启动失败（go-plugin 原始错误: %v）；子进程 stderr 尾部:\n%s", kind, err, tail)
		}
		return err
	}
	return fmt.Errorf("%s 插件启动失败: phase=%s plugin=%s error=%s（go-plugin 原始错误: %v）",
		kind, se.Phase, se.Plugin, se.Error, err)
}

// startWatch polls the child process for exit and triggers crash handling.
func (m *SubprocessManager) startWatch(inst *PluginInstance) {
	go func() {
		ticker := time.NewTicker(m.PollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-ticker.C:
				inst.mu.Lock()
				stopped := inst.stopped
				raw := inst.raw
				inst.mu.Unlock()
				// 已被主动卸载/禁用：进程退出前 watcher 直接结束，避免每个 正常卸载的实例残留一个常驻 ticker goroutine。
				if stopped {
					return
				}
				if raw == nil {
					return
				}
				if raw.Exited() {
					m.handleExit(inst)
					return
				}
			}
		}
	}()
}

// handleExit processes an unexpected process exit, deciding whether to restart or mark the plugin failed.
func (m *SubprocessManager) handleExit(inst *PluginInstance) {
	inst.mu.Lock()
	if inst.stopped {
		inst.mu.Unlock()
		return
	}
	// 重启预算基于时间衰减：距上次崩溃超过 restartBudgetResetWindow 则清零 预算，低频偶发崩溃不会被永久停用（只惩罚连续/近期崩溃）。
	if !inst.lastRestartAt.IsZero() && time.Since(inst.lastRestartAt) > restartBudgetResetWindow {
		inst.restarts = 0
	}
	inst.restarts++
	inst.lastRestartAt = time.Now()
	count := inst.restarts
	inst.mu.Unlock()

	m.mu.RLock()
	_, loaded := m.instances[inst.ID]
	autoRestart := m.AutoRestart
	maxRestarts := m.MaxRestarts
	m.mu.RUnlock()
	if !loaded {
		return
	}

	if !autoRestart {
		m.markFailed(inst, fmt.Errorf("plugin %s exited unexpectedly (auto-restart disabled)", inst.ID))
		return
	}
	// count >= maxRestarts: 第 maxRestarts 次崩溃即停用，插件总共获得 maxRestarts 次启动机会（1 次初始 + maxRestarts-1 次重启）。 restarts 预算跨实例传递（restart 里 newInst.restarts = inst.restarts）， 因此计数语义在重启后保持一致。
	if count >= maxRestarts {
		m.markFailed(inst, fmt.Errorf("plugin %s exited unexpectedly %d time(s)", inst.ID, count))
		return
	}

	delay := m.RestartBaseDelay * time.Duration(count)
	logger.I18nWarn("插件 %s 意外退出，将在 %v 后重启 (尝试 %d/%d)",
		inst.ID, delay, count, maxRestarts)
	select {
	case <-time.After(delay):
	case <-m.ctx.Done():
		return
	}

	// 退避窗口内用户可能 Unload/禁用/卸载：持 per-id 生命周期锁重查， 插件已被停止、管理器已关闭或 map 里已不是本实例时不再拉起， 避免"禁用后自己活了"与对已卸载插件做幽灵重启。
	unlock := m.lockOp(inst.ID)
	defer unlock()

	inst.mu.Lock()
	stopped := inst.stopped
	inst.mu.Unlock()
	if stopped || m.ctx.Err() != nil {
		return
	}
	m.mu.RLock()
	cur, ok := m.instances[inst.ID]
	m.mu.RUnlock()
	if !ok || cur != inst {
		return
	}
	m.restart(inst)
}

// restart starts a fresh instance for the same id/binary, seeding the restart budget so a permanently-crashing plugin eventually trips MaxRestarts. It must be called with the per-plugin lifecycle lock held (see handleExit).
func (m *SubprocessManager) restart(inst *PluginInstance) {
	// 防御性身份/上下文复查：与 handleExit 的复查一致，防止并发路径遗漏。
	m.mu.RLock()
	cur, ok := m.instances[inst.ID]
	gen := m.gen
	m.mu.RUnlock()
	if !ok || cur != inst {
		return
	}
	if m.ctx.Err() != nil {
		return
	}

	ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
	defer cancel()

	newInst, err := m.startInstance(ctx, inst.ID, inst.Binary, inst.Language)
	if err != nil {
		m.markFailed(inst, fmt.Errorf("restart plugin %s: %w", inst.ID, err))
		return
	}
	inst.mu.Lock()
	newInst.restarts = inst.restarts
	newInst.lastRestartAt = inst.lastRestartAt
	inst.mu.Unlock()

	m.mu.Lock()
	// 写回前再查一次管理器是否已关闭（Shutdown 竞态），关闭则丢弃新实例。 gen 对比兜底：若 Shutdown 已换过实例表（m.gen 自增），本实例属于旧代际， 写入新表无人回收，直接丢弃并 teardown。
	if m.ctx.Err() != nil || gen != m.gen {
		m.mu.Unlock()
		go m.teardownInstance(newInst)
		return
	}
	m.instances[inst.ID] = newInst
	m.mu.Unlock()

	inst.mu.Lock()
	inst.stopped = true
	inst.mu.Unlock()
	go m.teardownInstance(inst)

	m.startWatch(newInst)
	logger.I18nInfo("插件 %s 已重启 (v%s)", inst.ID, newInst.Version)
	m.notifyChanged()
}

// LoadInstalled loads all enabled plugins from the persisted install manifest (their cached compiled binaries). Called at startup.
func (m *SubprocessManager) LoadInstalled(ctx context.Context) {
	// 旧布局一次性迁移：plugins-src/<id> → plugins/<id>（Python 源码本体）、 plugins_config/<name> → plugins_config/<id>（配置按实例 id 隔离）、 plugins/<name> 文档并入 plugins/<id>。
	m.migratePluginLayout()

	man, err := LoadManifest(m.manifestPath())
	if err != nil {
		logger.I18nWarn("LoadInstalled: manifest 损坏（%v），已备份至 %s.corrupt 并重置", err, m.manifestPath())
		_ = os.Rename(m.manifestPath(), m.manifestPath()+".corrupt")
		man = &Manifest{Version: 1}
	}
	loaded := 0
	for _, e := range man.Plugins {
		if !e.Enabled {
			continue
		}
		lang := e.Language
		if lang == "" {
			lang = "go"
		}
		if _, err := m.LoadLang(ctx, e.ID, e.Binary, lang); err != nil {
			// 启动兜底：旧 SDK 编译的二进制 Register 协议不匹配（Host P1=2 vs SDK=0）。Go 插件有本地源码则就地重编译自愈；失败/无源码则明确 告警并提示走 WebUI 重新安装。
			if isProtocolMismatchErr(err) && lang == "go" {
				var rerr error
				if rerr = m.rebuildGoPluginFromSource(ctx, e.ID, e.Binary); rerr == nil {
					var lerr error
					if _, lerr = m.LoadLang(ctx, e.ID, e.Binary, lang); lerr == nil {
						loaded++
						logger.I18nInfo("插件 %s 已自动重编译并加载（对齐当前 SDK 协议）", e.ID)
						continue
					}
					logger.I18nWarn("插件 %s 重编译成功但重新加载失败: %v", e.ID, lerr)
					continue
				}
				logger.I18nWarn("插件 %s 协议不匹配且自动重编译失败（无本地源码或工具链不可用），请于 WebUI 重新安装: %v", e.ID, rerr)
				continue
			}
			// Native（.so）插件加载失败且疑似 ABI / Go 版本不兼容：不阻塞
			// 启动，后台异步重编译源码到原路径（Go 版本升级后自愈），状态经
			// ListInfo.native_rebuild 暴露给 WebUI 弹窗提醒用户。
			if e.Runtime == "native" && isNativeABIMismatchErr(err) {
				m.scheduleNativeRebuild(e.ID, e.Binary, err)
				continue
			}
			logger.I18nWarn("加载已安装插件 %s 失败: %v", e.ID, err)
			continue
		}
		loaded++
	}
	if len(man.Plugins) > 0 {
		logger.I18nInfo("已从 manifest 加载 %d/%d 个已安装子进程插件", loaded, len(man.Plugins))
	}
	// 一次性迁移：旧版本会把打包元数据混入 config.json，启动时对全部已安装 插件执行剥离（元数据归位独立文件、config 只留真实配置项）。
	m.migrateLegacyMetadataConfigs(man)
}

// isProtocolMismatchErr reports whether a plugin load error comes from the SDK Register protocol-version negotiation (old compiled binary vs current Host P1), which the startup loader can self-heal by recompiling from source.
func isProtocolMismatchErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "protocol version mismatch")
}

// rebuildGoPluginFromSource 就地重编译已安装 Go 插件的本地源码到原产物路径， 用于旧 SDK 编译二进制 Register 协议不匹配（Host P1=2 vs SDK=0）的启动自愈。 只执行 Prepare/Vet/Build（跳过 StaticScan 风险门：安装时已扫描过）；源码 缺失或工具链不可用时返回错误，由调用方告警并提示走 WebUI 重新安装。
func (m *SubprocessManager) rebuildGoPluginFromSource(ctx context.Context, id, artifact string) error {
	srcDest := filepath.Join(m.dataDir, "plugins", sanitizeID(id))
	if err := ensureMainGo(srcDest); err != nil {
		return fmt.Errorf("本地源码缺失（%s）: %w", srcDest, err)
	}
	if err := m.compiler.Prepare(srcDest, goModuleNameOf(srcDest, nil)); err != nil {
		return fmt.Errorf("prepare module: %w", err)
	}
	_ = m.compiler.Tidy(ctx, srcDest)
	if err := m.compiler.Vet(ctx, srcDest); err != nil {
		return fmt.Errorf("go vet: %w", err)
	}
	absArtifact := artifact
	if a, err := filepath.Abs(artifact); err == nil {
		absArtifact = a
	}
	if err := os.MkdirAll(filepath.Dir(absArtifact), 0o755); err != nil {
		return fmt.Errorf("创建产物目录: %w", err)
	}
	if err := m.compiler.Build(ctx, srcDest, absArtifact); err != nil {
		return fmt.Errorf("build: %w", err)
	}
	return nil
}

// migrateLegacyMetadataConfigs strips packaged-metadata keys from every installed plugin's config.json (moving them into the standalone metadata.json file) so the WebUI config dialog and the on-disk config only ever carry real config items.
func (m *SubprocessManager) migrateLegacyMetadataConfigs(man *Manifest) {
	if man == nil {
		return
	}
	for _, e := range man.Plugins {
		if e.ID == "" {
			continue
		}
		_ = m.LoadConfig(e.ID)
	}
}

// migratePluginLayout 把旧版目录布局迁移到"统一 plugins/ + 按实例 id （name_language）分键"的新布局： plugins-src/<id>      → plugins/<id>        （Python 源码本体） plugins_config/<name> → plugins_config/<id> （配置/元数据/schema，Go/Python 隔离） plugins/<name>        → 并入 plugins/<id>   （旧文档缓存） 同时更新 manifest 的 Binary（plugins-src 前缀）与 ConfigDir/DocsDir/DataDir 足迹字段。幂等：新旧路径相同或目标已存在时跳过。
func (m *SubprocessManager) migratePluginLayout() {
	man, err := LoadManifest(m.manifestPath())
	if err != nil || man == nil {
		return
	}
	changed := false
	for i, e := range man.Plugins {
		sid := sanitizeID(e.ID)
		if sid == "" {
			continue
		}
		// 1) Python 源码：plugins-src/<id> → plugins/<id>
		oldSrc := filepath.Join(m.dataDir, "plugins-src", sid)
		newSrc := filepath.Join(m.dataDir, "plugins", sid)
		if _, err := os.Stat(oldSrc); err == nil {
			_ = os.MkdirAll(filepath.Dir(newSrc), 0o755) // #nosec G301 -- 迁移建目录
			if _, err := os.Stat(newSrc); err == nil {
				// 目标已被旧文档缓存目录占位：源码合并进去（源码文件优先）， 再删旧源码目录——绝不能直接删源码。
				if err := copyDirMerge(oldSrc, newSrc); err != nil {
					logger.I18nWarn("迁移插件 %s 源码合并失败: %v", e.ID, err)
				}
				_ = os.RemoveAll(oldSrc)
			} else {
				if rerr := os.Rename(oldSrc, newSrc); rerr == nil {
					logger.I18nInfo("迁移插件 %s 源码: plugins-src → plugins", e.ID)
				}
			}
			changed = true
		}
		// 2) 配置：plugins_config/<name> → plugins_config/<id>
		oldCfg := filepath.Join(m.dataDir, "plugins_config", sanitizePluginName(e.Name))
		newCfg := filepath.Join(m.dataDir, "plugins_config", sid)
		if oldCfg != newCfg {
			if _, err := os.Stat(oldCfg); err == nil {
				if _, err := os.Stat(newCfg); err != nil {
					if rerr := os.Rename(oldCfg, newCfg); rerr == nil {
						logger.I18nInfo("迁移插件 %s 配置: %s → %s", e.ID, oldCfg, newCfg)
					}
				} else {
					_ = os.RemoveAll(oldCfg)
				}
				changed = true
			}
		}
		// 3) 旧文档缓存 plugins/<name>：并入 plugins/<id>（源码树自带 README）
		oldDocs := filepath.Join(m.dataDir, "plugins", sanitizePluginName(e.Name))
		if oldDocs != newSrc {
			if _, err := os.Stat(oldDocs); err == nil {
				if _, err := os.Stat(newSrc); err != nil {
					if rerr := os.Rename(oldDocs, newSrc); rerr == nil {
						logger.I18nInfo("迁移插件 %s 文档缓存: plugins/<name> → plugins/<id>", e.ID)
					} else {
						_ = os.RemoveAll(oldDocs)
					}
				} else {
					// 源码目录已存在（如 Python 源码刚迁移过来）：把缺失的 文档文件拷入（不覆盖源码树内同名文件），再删旧目录。
					copyMissingDocs(oldDocs, newSrc)
					_ = os.RemoveAll(oldDocs)
				}
				changed = true
			}
		}
		// 4) legacy id 归一化：id → sanitizePluginName(name)_language。 语言经插件入口文件推断（main.py/__init__.py → python，否则 go）， 不猜路径。稳定 id 让同名 Go/Python 插件的本体/配置/数据完全隔离； 目标 id 已被占用（真冲突）时跳过，不合并两个插件。
		lang := e.Language
		if lang != "go" && lang != "python" {
			srcProbe := filepath.Join(m.dataDir, "plugins", sid)
			if _, err := os.Stat(filepath.Join(srcProbe, "main.py")); err == nil {
				lang = "python"
			} else if _, err := os.Stat(filepath.Join(srcProbe, "__init__.py")); err == nil {
				lang = "python"
			} else {
				lang = "go"
			}
		}
		name := e.Name
		if name == "" {
			name = e.ID
		}
		stableID := sanitizePluginName(name) + "_" + lang
		if stableID != e.ID {
			if man.Get(stableID) == nil {
				// 移动四个目录（本体/二进制/配置/数据），旧路径不存在则跳过。
				moved := m.movePluginDir(filepath.Join("plugins", sid), filepath.Join("plugins", sanitizeID(stableID)))
				m.movePluginDir(filepath.Join("plugins-bin", sid), filepath.Join("plugins-bin", sanitizeID(stableID)))
				m.movePluginDir(filepath.Join("plugins_config", sid), filepath.Join("plugins_config", sanitizeID(stableID)))
				m.movePluginDir(filepath.Join("plugins_data", sid), filepath.Join("plugins_data", sanitizeID(stableID)))
				if moved {
					logger.I18nInfo("插件 %s 归一化为稳定 id %s（语言 %s）", e.ID, stableID, lang)
				}
				oldID := e.ID
				e.ID = stableID
				e.Language = lang
				sid = sanitizeID(stableID)
				e.Binary = rewritePluginIDPath(e.Binary, oldID, stableID)
				// 立即写回：不依赖第 5 步条件（Binary 无旧 id 路径段且足迹 已等于新 id 时第 5 步不触发，ID 变更会丢失并重复迁移）。
				man.Plugins[i] = e
				changed = true
			} else {
				logger.I18nWarn("插件 %s 归一化 id 冲突（%s 已存在），保留原 id", e.ID, stableID)
			}
		} else if e.Language != lang {
			e.Language = lang
			changed = true
		}
		// 5) manifest 足迹与 Binary 路径更新（按最终 id）。
		newBinary := e.Binary
		newBinary = strings.Replace(newBinary, "plugins-src", "plugins", 1)
		if newBinary != e.Binary || e.ConfigDir != filepath.Join("plugins_config", sid) ||
			e.DocsDir != filepath.Join("plugins", sid) || e.DataDir != filepath.Join("plugins_data", sid) {
			e.Binary = newBinary
			e.ConfigDir = filepath.Join("plugins_config", sid)
			e.DocsDir = filepath.Join("plugins", sid)
			e.DataDir = filepath.Join("plugins_data", sid)
			man.Plugins[i] = e
			changed = true
		}
	}
	if changed {
		_ = m.saveManifest(man)
	}
	// 清理已空的旧目录（Rename 后 plugins-src 应为空；若有残余仅删空目录）。
	_ = os.Remove(filepath.Join(m.dataDir, "plugins-src"))
}

// movePluginDir moves a dataDir-relative directory (old → new), creating the parent as needed. Reports whether anything moved.
func (m *SubprocessManager) movePluginDir(oldSub, newSub string) bool {
	old := filepath.Join(m.dataDir, filepath.FromSlash(oldSub))
	new := filepath.Join(m.dataDir, filepath.FromSlash(newSub))
	if old == new {
		return false
	}
	if _, err := os.Stat(old); err != nil {
		return false
	}
	if _, err := os.Stat(new); err == nil {
		_ = os.RemoveAll(old)
		return true
	}
	_ = os.MkdirAll(filepath.Dir(new), 0o755) // #nosec G301 -- 迁移建目录
	if err := os.Rename(old, new); err != nil {
		logger.I18nWarn("迁移目录 %s → %s 失败: %v", old, new, err)
		return false
	}
	return true
}

// rewritePluginIDPath rewrites a manifest-recorded path whose <oldID> path SEGMENT became <newID> (e.g. "data/plugins-bin/box/box-linux-amd64" → "data/plugins-bin/box_go/box-linux-amd64"). 只匹配完整路径段（前后为 / 或串首尾），避免把以 id 为前缀的产物文件名（box-linux-amd64）一并改写 （磁盘上的文件并未改名，只是目录被移动）。
func rewritePluginIDPath(path, oldID, newID string) string {
	if path == "" {
		return path
	}
	out := path
	for _, seg := range []string{oldID, sanitizeID(oldID)} {
		if seg == "" {
			continue
		}
		// 分隔符同时认 / 与 \：Windows 上 filepath.Join 写入 manifest 的路径用 \，
		// 仅匹配 / 会让旧 id 路径段永不改写（TestMigratePluginLayout Windows 红）。
		re := regexp.MustCompile(`(^|[/\\])` + regexp.QuoteMeta(seg) + `([/\\]|$)`)
		out = re.ReplaceAllString(out, "${1}"+newID+"${2}")
	}
	return out
}

// copyMissingDocs copies doc files (README.md/logo 等) from src into dst, skipping files that already exist in dst. 用于旧文档缓存目录并入源码目录 （源码树内同名文件优先保留）。
func copyMissingDocs(src, dst string) {
	entries, err := os.ReadDir(src)
	if err != nil {
		return
	}
	_ = os.MkdirAll(dst, 0o755) // #nosec G301 -- 文档缓存目录
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !isDocFileName(name) {
			continue
		}
		target := filepath.Join(dst, name)
		if _, err := os.Stat(target); err == nil {
			continue
		}
		// #nosec G304 -- 读取旧文档缓存目录内固定文件名
		if data, err := os.ReadFile(filepath.Join(src, name)); err == nil {
			// #nosec G306 -- 文档缓存非常规敏感信息
			_ = os.WriteFile(target, data, 0o644)
		}
	}
}

// isDocFileName reports whether the file is a cached plugin doc/logo name （旧文档缓存目录只放这些文件）。
func isDocFileName(name string) bool {
	switch strings.ToLower(name) {
	case "readme.md", "changelog.md", "logo.png", "logo.jpg", "logo.jpeg", "logo.gif", "icon.png", "config_schema.json":
		return true
	}
	return false
}

// TriggerHook fires payload-less lifecycle hooks (e.g. "startup"/"shutdown") on all running plugins via RPC.
func (m *SubprocessManager) TriggerHook(ctx context.Context, event string) {
	m.TriggerHookPayload(ctx, event, nil)
}

// TriggerHookPayload fires lifecycle hooks (e.g. "startup"/"shutdown", "on_astrbot_loaded", "on_plugin_loaded", "on_plugin_unloaded", "on_platform_loaded") on all running plugins via RPC, attaching a JSON payload for payload-carrying events (nil for event-only hooks). Each RPC runs under a bounded timeout so one hung plugin cannot block the whole broadcast. 仅向"已实例化"的插件推送：推送前经 HealthCheck 探测（Python 侧返回 ok=实例化完成）。实例化失败/进行中的插件被跳过——否则 Python 侧 _wait_instanced 等待会让 RPC 卡到 30s 超时（DeadlineExceeded 噪音）， 且向未就绪插件推送生命周期钩子无意义。
func (m *SubprocessManager) TriggerHookPayload(ctx context.Context, event string, payload any) {
	for _, inst := range m.List() {
		if inst.Client == nil || inst.Meta == nil {
			continue
		}
		// 实例就绪探测：仅 RUNNING 实例接收生命周期钩子。探测失败 （进程重启中/连接断开）与未就绪（ok=false）都跳过——这是 实例化失败/进行中的预期状态，不视为错误。
		hctx, hcancel := context.WithTimeout(context.Background(), 5*time.Second)
		hresp, herr := inst.Client.HealthCheck(hctx)
		hcancel()
		if herr != nil || !hresp.OK {
			logger.Debug("跳过生命周期钩子推送（%s）：插件 %s 未就绪（实例化失败或进行中）", event, inst.ID)
			continue
		}
		for _, h := range inst.Meta.Hooks {
			if h.Event != event {
				continue
			}
			hookCtx := ctx
			if hookCtx == nil {
				hookCtx = context.Background()
			}
			rpcCtx, cancel := context.WithTimeout(hookCtx, pluginHookRPCTimeout)
			_, err := inst.Client.HandleHookWithPayload(rpcCtx, h.Name, &pluginsdk.Event{}, nil, payload)
			cancel()
			if err != nil {
				logger.I18nWarn("钩子 %s (%s) 在插件 %s 上执行失败: %v", h.Name, h.Event, inst.ID, err)
			}
		}
	}
}

// notifyChanged invokes the OnInstancesChanged callback, if set.
func (m *SubprocessManager) notifyChanged() {
	if m.OnInstancesChanged != nil {
		m.OnInstancesChanged()
	}
}

// markFailed removes a plugin from the running set and records the failure.
func (m *SubprocessManager) markFailed(inst *PluginInstance, err error) {
	logger.Error("Plugin %s marked failed: %v", inst.ID, err)
	m.mu.Lock()
	if cur, ok := m.instances[inst.ID]; ok && cur == inst {
		delete(m.instances, inst.ID)
	}
	m.failures[inst.ID] = err
	m.mu.Unlock()

	inst.mu.Lock()
	inst.stopped = true
	inst.failed = err
	inst.mu.Unlock()

	// Release the process and RPC client resources.
	go m.teardownInstance(inst)

	// 插件已永久失效：注销其全部会话等待（子进程已死，残留条目只会 反复推送失败）。
	m.unregisterPluginWaits(inst.Name)

	// 通知宿主清理 star 注册表里的命令/过滤器/钩子闭包，否则残留 handler 会继续对已关闭的 conn 发 RPC。
	m.notifyChanged()
}

// needMemoryReclaim throttles forced GC + OS memory return: at most once per 30s and only when the Go heap is non-trivial, so a plugin crash-restart loop cannot churn.
func needMemoryReclaim() bool {
	lastReclaimMu.Lock()
	defer lastReclaimMu.Unlock()
	if time.Since(lastReclaimAt) < 30*time.Second {
		return false
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	if ms.HeapAlloc < 8<<20 {
		return false
	}
	lastReclaimAt = time.Now()
	return true
}

var (
	lastReclaimMu sync.Mutex
	lastReclaimAt time.Time
)

// teardownInstance gracefully asks the plugin to clean up, kills the process (its whole process group, so anything the plugin spawned dies too), then releases the RPC client (gRPC conn + HostService server) so repeated reloads do not leak connections/goroutines. Safe to call multiple times.
func (m *SubprocessManager) teardownInstance(inst *PluginInstance) {
	if inst == nil {
		return
	}
	// Native 插件进程内常驻：没有可 kill 的子进程，也不可卸载动态库。
	// 仅做逻辑停止：跑 Cleanup + 关闭 gRPC Client（插件服务 goroutine 与
	// .so/.dll 仍驻留本进程，RSS 无法保证回收，见 §13）。彻底移除需重启。
	if inst.Runtime == "native" {
		if inst.Client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			_ = inst.Client.Cleanup(ctx)
			cancel()
			_ = inst.Client.Close()
		}
		return
	}
	// 共享 Runtime（python-shared）：只经 ManagePlugin 卸载单插件，不 close
	// 共享连接、不 kill 共享进程（方案第 8 节）。Client 是共享连接视图
	// （ownsConn=false），Close 本身也不会关闭底层连接。
	if inst.shared {
		m.sharedInstanceTeardown(inst)
		return
	}
	if inst.raw == nil {
		return
	}
	if !inst.raw.Exited() {
		if inst.Client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			_ = inst.Client.Cleanup(ctx)
			cancel()
		}
	}
	// 先按进程组回收（SIGTERM → 宽限 → SIGKILL，含 Python 桥再拉起的 子进程）；killProcessGroup 返回 false（未记录 pgid / 非 unix 平台） 或进程已被组信号杀死后，raw.Kill() 兜底回收直接子进程并完成 go-plugin 的簿记（reap）。顺序不可反：raw.Kill() 只杀直接子进程， 先组杀保证整棵进程树被回收。
	killProcessGroup(inst)
	inst.raw.Kill()
	waitExeHandleReleased(inst.Binary)
	if inst.Client != nil {
		_ = inst.Client.Close()
	}
	// 归还握手端口：实例进程已回收，端口不再被占用，可被后续插件复用。
	releasePluginPort(inst.handshakePort)
	// 归还 Go 堆给 OS：插件子进程被杀后其内存已由 OS 回收，但宿主 Go 运行时 默认不会把释放的对象还给系统（RSS 只涨不降）。这里强制 GC + 归还， 解决"插件禁用/重载后运存不释放"。
	if needMemoryReclaim() {
		runtime.GC()
		debug.FreeOSMemory()
	}
}
