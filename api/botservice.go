package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"
	noop_metric "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	noop_trace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/kasuganosora/thinkbot/agent/bot"
	"github.com/kasuganosora/thinkbot/agent/command"
	"github.com/kasuganosora/thinkbot/agent/core"
	"github.com/kasuganosora/thinkbot/agent/engagement"
	"github.com/kasuganosora/thinkbot/agent/heartbeat"
	"github.com/kasuganosora/thinkbot/agent/inbound"
	"github.com/kasuganosora/thinkbot/agent/memory"
	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/agent/outreach"
	"github.com/kasuganosora/thinkbot/agent/pipeline"
	"github.com/kasuganosora/thinkbot/agent/prompt"
	"github.com/kasuganosora/thinkbot/agent/route"
	"github.com/kasuganosora/thinkbot/agent/stages"
	"github.com/kasuganosora/thinkbot/agent/storage"
	agenttools "github.com/kasuganosora/thinkbot/agent/tools"
	"github.com/kasuganosora/thinkbot/agent/tools/selfhost"
	"github.com/kasuganosora/thinkbot/channel/mastodon"
	"github.com/kasuganosora/thinkbot/channel/misskey"
	"github.com/kasuganosora/thinkbot/channel/telegram"
	"github.com/kasuganosora/thinkbot/channel/wecom"
	"github.com/kasuganosora/thinkbot/config"
	"github.com/kasuganosora/thinkbot/cron"
	"github.com/kasuganosora/thinkbot/dao"
	"github.com/kasuganosora/thinkbot/identity"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/mcp"
	"github.com/kasuganosora/thinkbot/sandbox"
	"github.com/kasuganosora/thinkbot/sandbox/channelclient"
	"github.com/kasuganosora/thinkbot/skill"
	"github.com/kasuganosora/thinkbot/subagent"
	"github.com/kasuganosora/thinkbot/toolperm"
	"github.com/kasuganosora/thinkbot/tools"
	"github.com/kasuganosora/thinkbot/util/errs"
	"github.com/kasuganosora/thinkbot/util/idgen"
	"github.com/kasuganosora/thinkbot/workflow"
)

// ============================================================================
// BotService — Bot 定义管理 + 运行时生命周期
//
// 职责：
//   - BotDefinition 的 DB 持久化 CRUD
//   - 运行时 Bot 实例创建（组装 Pipeline + Dispatcher + WebChannel）
//   - 启动/停止/删除 Bot
//   - 管理每个 Bot 的 WebChannel（供 SSE 聊天使用）
// ============================================================================

// containerStartAttempt identifies an accepted start so stale workers cannot
// cancel or change the status of a newer attempt for the same bot.
type containerStartAttempt struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// countBotL0Memory guards bootstrap per bot and tier. Other bots' memories or
// this bot's derived L1/L2/L3 entries must not suppress historical L0 backfill.
func countBotL0Memory(ctx context.Context, db *gorm.DB, botID string) (int64, error) {
	var count int64
	err := memory.OwnedMemoryRows(db.WithContext(ctx).Model(&dao.TieredMemoryModel{}), botID).
		Where("tier = ?", memory.Tier0Working).
		Count(&count).Error
	return count, err
}

// BotService 管理 Bot 定义和运行时实例。
type BotService struct {
	db            *gorm.DB
	store         *config.Store
	mgr           *bot.BotManager
	logger        *zap.SugaredLogger
	tp            trace.TracerProvider
	mp            metric.MeterProvider
	eventBus      outbound.EventBus
	statsRecorder llm.UsageRecorder // 可选，nil 时不记录 token 统计
	// judgeSink LLM 快判结果落库目标。可选，nil 时判定结果用完即弃。
	judgeSink engagement.JudgeRecordSink

	// costState 是**进程级共享**的金钱额度计数器。
	//
	// 不能 per-bot 创建：四堵墙里有两堵是全局维度（"system" 与 "feature:F"），
	// 若每 bot 各持一个 state，全局预算会退化成「每个 bot 各自一份全局预算」，
	// 与计费看板（按 stats_usage_daily 全表聚合）的口径不符，全局限额形同虚设。
	costState *pipeline.CostQuotaState
	costMu    sync.Mutex // costState 惰性初始化的专用锁（避免与 mu 的 bot 实例锁互相死锁）

	mu                 sync.RWMutex
	channels           map[string]*WebChannel             // botID → WebChannel
	botInstances       map[string]*bot.Bot                // botID → running Bot
	toolManagers       map[string]*agenttools.ToolManager // botID → tool manager (for listing)
	dreamingBundles    map[string]*bot.DreamingBundle     // botID → DreamingBundle
	heartbeatBundles   map[string]*heartbeat.Bundle       // botID → HeartbeatBundle
	outreachBundles    map[string]*outreach.Bundle        // botID → OutreachBundle
	userCronSchedulers map[string]*cron.Scheduler         // botID → 用户级 cron 调度器
	cancelFuncs        map[string]context.CancelFunc      // botID → bot context cancel
	closeFuncs         map[string]func()                  // botID → sub-agent managers cleanup
	messageCancels     map[string]context.CancelFunc      // "botID:traceID" → message context cancel
	messageSessions    map[string]string                  // "botID:traceID" → chat session id（供 active/resume 按会话过滤）
	messageInterrupts  map[string]chan string             // "botID:traceID" → 用户中途追加通道（生成中补充）
	messageAppends     map[string]pendingAppends          // "botID:traceID" → 本轮结束仍未被消费的补充（供 Channel 兜底，见 TakeUnconsumedAppends）
	messageStarts      map[string]time.Time               // "botID:traceID" → 本轮开始时刻（供前端显示「已运行多久」，判断挂死）
	// containerStarts tracks in-flight container+agent starts detached from HTTP
	// requests. Image builds can take minutes; the request context must not cancel them.
	containerStarts map[string]containerStartAttempt // botID → accepted async start
	botStarts       map[string]*botStartAttempt      // publication ownership for agent startup

	// wfEngines 保存每个已启动 bot 的**已装配工作区工具**的工作流引擎。
	//
	// 存在意义（2026-08-06 线上事故）：WorkflowService 原先自己 Setup 一个
	// ToolMgr=nil 的引擎来跑 Recover / Sweeper / UI 重试。进程重启后 Recover
	// 接管工作流，节点执行的 SubAgent 拿不到工作区工具 → 产出从 5000~10000字的
	// 真实审查报告退化成 48~117 字的「我将先探索项目结构…」纯计划，
	// 且照样被 review 判 completed（空壳产物混进终态，等于静默丢工作成果）。
	// → WorkflowService 必须优先复用这里的引擎，而不是自建残废实例。
	wfEngines map[string]*workflow.Manager // botID → 已装配 ToolMgr 的工作流引擎
	// llmStages 保存每个已启动 bot 的 *stages.LLMStage，供 HITL REST API 路由 ResumeDeferredApproval。
	llmStages map[string]*stages.LLMStage
	// hitlStore 进程内共享的 HITL 审批持久化存储（懒初始化复用 s.db）。
	hitlStore stages.DeferredApprovalStore

	// chatHistory 用于续跑注入时加载会话历史并落库续跑指令。
	chatHistory *ChatHistoryService

	tokenBudget *pipeline.TokenBudgetState // 共享 token 预算状态（支持空闲自动重置 / 手动重置）

	// permSvc bot 工具权限服务（按 bot 维度控制工具可用性）。
	permSvc *toolperm.Service

	// heartbeatStore 心跳配置/日志存储。由 BotService 持有并共享给 API Server，
	// 保证「运行时执行器写日志」与「HTTP 读写配置」用的是同一把 per-bot 锁。
	heartbeatStore *heartbeat.Store

	// outreachStore / outreachRepo 对人主动开口的配置与承诺仓储，API 与运行时共享。
	outreachStore *outreach.ConfigStore
	outreachRepo  *outreach.Repo

	// memRepos 保存每个已启动 bot 的 SQLite 记忆仓储（含 CompactScope），
	// 供 /compact 等运维命令按需触发记忆压缩。
	memRepos map[string]*storage.SQLiteRepository

	// llmBundles 保存每个已启动 bot 的 LLM Bundle（provider + model），
	// 供 /compact 等命令对聊天历史做 LLM 摘要。
	llmBundles map[string]*bot.LLMBundle
	// llmSlots 是运行中机器人的当前快照槽。停止时摘掉。
	llmSlots map[string]*bot.LLMSlot
	// applyMu 串行化同一个进程里的模型应用，避免两次保存拼出半套快照。
	applyMu sync.Mutex
	// lifeGen 在 StopBot 时加一。失败的启动只在代数没变时把旧实例放回表里。
	lifeGen map[string]uint64
	// handoff 是启动过程中暂时不在 botInstances 里、但还活着的旧实例。StopBot 要能停掉它。
	handoff map[string]*bot.Bot
	// publicFailures 是给渠道的固定失败说明，按 botID:traceID。
	publicFailures map[string]string

	// bindStage 授权码绑定拦截 Stage（Order=3，置于链路最前）。
	// 命中 TB-XXXX-XXXX 授权码时消费并完成跨平台身份绑定、直接回复、中止 Pipeline，
	// 不再流入 LLM。必须在每个 bot 的 pipeline builder 中显式 Add——多 bot 模式下
	// pipeline 用 NewBuilder 显式拼接，不走 pipeline_stages fx 分组，漏加则绑定机制失效。
	bindStage *identity.BindStage
	// bindSvc 身份绑定服务，供命令子系统（如 /chatid）的绑定校验使用。
	bindSvc *identity.BindService
}

// NewBotService 创建 BotService。
func NewBotService(db *gorm.DB, store *config.Store, mgr *bot.BotManager, logger *zap.SugaredLogger, tp trace.TracerProvider, mp metric.MeterProvider, eventBus outbound.EventBus, statsRecorder llm.UsageRecorder, judgeSink engagement.JudgeRecordSink, chatHistory *ChatHistoryService, permSvc *toolperm.Service, bindStage *identity.BindStage, bindSvc *identity.BindService) *BotService {
	if tp == nil {
		tp = noop_trace.NewTracerProvider()
	}
	if mp == nil {
		mp = noop_metric.NewMeterProvider()
	}
	if eventBus == nil {
		eventBus = outbound.NewMemoryEventBus(outbound.DefaultMemoryEventBusConfig(), logger)
	}
	// memory_vec backfill at app init, not only when a bot starts (stopped bots
	// would otherwise leave an emptied index empty). Once per DB.
	storage.StartAppVecBackfill(db, logger)
	if chatHistory != nil && store != nil {
		// compact_context 检查点 TTL：每次加载历史时现读配置，改配置无需重启。
		chatHistory.SetContextCheckpointTTLSource(func() time.Duration {
			return contextCheckpointTTLFromStore(store)
		})
	}
	return &BotService{
		db:                 db,
		store:              store,
		mgr:                mgr,
		logger:             logger.With("component", "bot_service"),
		tp:                 tp,
		mp:                 mp,
		eventBus:           eventBus,
		statsRecorder:      statsRecorder,
		judgeSink:          judgeSink,
		channels:           make(map[string]*WebChannel),
		botInstances:       make(map[string]*bot.Bot),
		dreamingBundles:    make(map[string]*bot.DreamingBundle),
		heartbeatBundles:   make(map[string]*heartbeat.Bundle),
		outreachBundles:    make(map[string]*outreach.Bundle),
		userCronSchedulers: make(map[string]*cron.Scheduler),
		cancelFuncs:        make(map[string]context.CancelFunc),
		closeFuncs:         make(map[string]func()),
		messageCancels:     make(map[string]context.CancelFunc),
		messageSessions:    make(map[string]string),
		messageInterrupts:  make(map[string]chan string),
		messageAppends:     make(map[string]pendingAppends),
		messageStarts:      make(map[string]time.Time),
		containerStarts:    make(map[string]containerStartAttempt),
		wfEngines:          make(map[string]*workflow.Manager),
		llmStages:          make(map[string]*stages.LLMStage),
		chatHistory:        chatHistory,

		memRepos:   make(map[string]*storage.SQLiteRepository),
		llmBundles: make(map[string]*bot.LLMBundle),
		llmSlots:   make(map[string]*bot.LLMSlot),

		// token 预算状态：空闲 1 小时后自动清零，防止预算永久卡死导致 bot 无响应；
		// 也可通过 ResetTokenBudgets() 手动重置。
		tokenBudget:    pipeline.NewTokenBudgetState(time.Hour),
		permSvc:        permSvc,
		toolManagers:   make(map[string]*agenttools.ToolManager),
		heartbeatStore: heartbeat.NewStore("data/heartbeat"),
		outreachStore:  outreach.NewConfigStore("data/outreach"),
		outreachRepo:   outreach.NewRepo(db),
		bindStage:      bindStage,
		bindSvc:        bindSvc,
	}
}

// HeartbeatStore 返回心跳存储，供 API Server 复用同一实例（共享 per-bot 锁）。
func (s *BotService) HeartbeatStore() *heartbeat.Store {
	if s == nil {
		return nil
	}
	return s.heartbeatStore
}

// OutreachStore 返回主动开口配置存储。
func (s *BotService) OutreachStore() *outreach.ConfigStore {
	if s == nil {
		return nil
	}
	return s.outreachStore
}

// OutreachRepo 返回主动开口承诺/对账仓储。
func (s *BotService) OutreachRepo() *outreach.Repo {
	if s == nil {
		return nil
	}
	return s.outreachRepo
}

// --- BotDefinition CRUD ---

// AlignBrowserDisplay moves a running bot's browser onto the shared X display
// before the desktop stream attaches. No-op when the bot is stopped.
func (s *BotService) AlignBrowserDisplay(ctx context.Context, botID string) {
	if s == nil || botID == "" {
		return
	}
	s.mu.RLock()
	b := s.botInstances[botID]
	s.mu.RUnlock()
	if b == nil {
		return
	}
	b.AlignBrowserDisplay(ctx)
}

// RunningBotWorkspaceMgr 返回指定 bot 运行时的工作空间管理器（若 bot 正在运行且已启用）。
// 文件管理 API 借此复用与运行时完全一致的后端（docker 持久容器 / local）。
func (s *BotService) RunningBotWorkspaceMgr(botID string) (*sandbox.BotWorkspaceManager, bool) {
	s.mu.RLock()
	b, ok := s.botInstances[botID]
	s.mu.RUnlock()
	if !ok || b == nil {
		return nil, false
	}
	mgr := b.WorkspaceMgr()
	if mgr == nil {
		return nil, false
	}
	return mgr, true
}

// RunningSoulLoader 返回运行中 bot 的 SoulLoader（未启动或未接线时 ok=false）。
func (s *BotService) RunningSoulLoader(botID string) (*prompt.SoulLoader, bool) {
	s.mu.RLock()
	b, ok := s.botInstances[botID]
	s.mu.RUnlock()
	if !ok || b == nil {
		return nil, false
	}
	loader := b.SoulLoader()
	if loader == nil {
		return nil, false
	}
	return loader, true
}

// RunningSkillManager 返回运行中 bot 的技能管理器。
func (s *BotService) RunningSkillManager(botID string) (*skill.SkillManager, bool) {
	s.mu.RLock()
	b, ok := s.botInstances[botID]
	s.mu.RUnlock()
	if !ok || b == nil {
		return nil, false
	}
	mgr := b.SkillManager()
	if mgr == nil {
		return nil, false
	}
	return mgr, true
}

// RunningUserMCP 返回运行中 bot 的用户 MCP Manager（Admin UI / mcp_server 热挂载共用）。
func (s *BotService) RunningUserMCP(botID string) (*mcp.Manager, bool) {
	s.mu.RLock()
	b, ok := s.botInstances[botID]
	s.mu.RUnlock()
	if !ok || b == nil {
		return nil, false
	}
	mgr := b.UserMCP()
	if mgr == nil {
		return nil, false
	}
	return mgr, true
}

// openSoulLoader 返回该 bot 的 SoulLoader。
// running=true 表示复用了运行中实例，写入后必须 Load() 才能热生效。
// 未启动时按与 bot.go 相同的规则构造：docker 走 workspace volume，local 走宿主路径。
func (s *BotService) openSoulLoader(botID string) (*prompt.SoulLoader, bool, error) {
	if botID == "" {
		return nil, false, errs.BadRequest("bot id is required")
	}
	if loader, ok := s.RunningSoulLoader(botID); ok {
		return loader, true, nil
	}

	mgr, err := s.WorkspaceManagerForBot(botID)
	if err != nil {
		return nil, false, err
	}
	cfg := prompt.DefaultSoulLoaderConfig()
	cfg.BotID = botID
	if mgr.Backend() == "docker" {
		ws, err := mgr.GetOrCreate(botID)
		if err != nil {
			return nil, false, errs.Wrap(err, "bot_service: soul workspace")
		}
		cfg.Store = bot.NewWorkspaceSoulStore(ws, "SOUL.md")
		cfg.Path = "SOUL.md"
	} else {
		cfg.Path = filepath.Join(s.GetWorkspaceBaseDir(), botID, "SOUL.md")
	}
	return prompt.NewSoulLoader(cfg, prompt.NewRegistry()), false, nil
}

// ResolveWorkspace 返回指定 bot 的工作空间兼容层入口（docker/local 都返回）。
//
// 这是终端执行、agent shell/list_files 工具统一的执行出口：调用方只面向
// sandbox.Workspace.Exec / ListDir 等接口，完全不感知底层是 docker 容器还是
// 物理机进程 —— 有 Docker 环境走容器隔离，无则走宿主机本地进程。
//
// 与 botFileWorkspace（api/handler_bot_detail.go，仅 docker 模式返回）不同，
// 本方法在 local 模式下也会返回一个可用的 workspace。
func (s *BotService) ResolveWorkspace(botID string) (sandbox.Workspace, error) {
	if botID == "" {
		return nil, errs.New("bot_service: botID is required")
	}
	mgr, err := s.WorkspaceManagerForBot(botID)
	if err != nil {
		return nil, err
	}
	return mgr.GetOrCreate(botID)
}

// WorkspaceManagerForBot 返回用于该 bot 的工作空间管理器：
// 运行中优先复用运行时管理器（状态一致），否则按当前配置临时构造。
func (s *BotService) WorkspaceManagerForBot(botID string) (*sandbox.BotWorkspaceManager, error) {
	if botID == "" {
		return nil, errs.New("bot_service: botID is required")
	}
	if mgr, ok := s.RunningBotWorkspaceMgr(botID); ok {
		return mgr, nil
	}
	mgr, err := sandbox.NewBotWorkspaceManager(s.GetWorkspaceBaseDir(), s.SandboxConfigForBot(), s.logger)
	if err != nil {
		return nil, errs.Wrap(err, "bot_service: build workspace manager")
	}
	return mgr, nil
}

// SandboxConfigForBot 构造文件管理 API 使用的 sandbox 配置，与运行时保持一致。
// Backend 由 config 决定（默认 auto：有 Docker 则容器隔离，否则 local）。
// 不带 per-bot 内存覆盖，使用系统默认（2G）。
func (s *BotService) SandboxConfigForBot() sandbox.Config {
	return s.sandboxConfigWithMemoryLimit(-1)
}

// sandboxCPULimitOverride 读取 sandbox.cpu_limit 并解析为 docker --cpus 的值。
//
// 返回 (value, configured)：
//   - ("", false)：未配置，沿用 sandbox.DefaultConfig() 的 "1.0"；
//   - ("", true)：显式配置为不限制（0 / - / unlimited），docker run 不加 --cpus；
//   - (v, true)：限制为 v（直接作为 --cpus 参数）。
//
// 注意「不限制」必须能表达成空串，而空串同时又是"未配置"的返回值，
// 故用第二个返回值区分，不能只看 value 是否为空。
func (s *BotService) sandboxCPULimitOverride() (string, bool) {
	return parseSandboxCPULimit(s.store.GetString(config.KeySandboxCPULimit, ""))
}

// parseSandboxCPULimit 把 sandbox.cpu_limit 的原始值解析为 (--cpus 值, 是否已显式配置)。
// 抽成纯函数便于表驱动测试：空串同时是"未配置"与"不限制"的中间形态，靠第二返回值区分。
func parseSandboxCPULimit(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", false
	}
	if v == "0" || v == "-" || strings.EqualFold(v, "unlimited") {
		return "", true
	}
	return v, true
}

// validateSandboxCPULimit 校验 sandbox.cpu_limit 的原始值：允许空（沿用默认）、
// 0/-/unlimited（不限制）或正数字。
//
// 该值会被原样拼进 `docker run --cpus`，写错只会在创建/更新容器时才炸，且失败
// 信息埋在 docker 输出里，很难归因到配置项；故在落库前就拦掉。
func validateSandboxCPULimit(raw string) error {
	v, configured := parseSandboxCPULimit(raw)
	if !configured || v == "" {
		return nil
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
		return errs.BadRequest("sandbox.cpu_limit must be a positive number (e.g. 2), or 0 / - / unlimited for no limit")
	}
	return nil
}

// effectiveSandboxCPULimit also restores the builtin default when the setting is cleared.
func (s *BotService) effectiveSandboxCPULimit() string {
	if limit, configured := s.sandboxCPULimitOverride(); configured {
		return limit
	}
	return sandbox.DefaultConfig().CPULimit
}

// ApplySandboxCPULimit 把当前的 sandbox.cpu_limit 就地应用到该 bot 的运行中容器
// （不重建）。用于「系统配置里改完立刻生效」。
//
// 返回 (needsRecreate, err)：
//   - needsRecreate=true：配置成了「不限制」，docker update 取消不掉已有的
//     --cpus，只能等容器重建；
//   - 未配置该键、或容器不存在（下次创建自然会带上）时返回 (false, nil)。
func (s *BotService) ApplySandboxCPULimit(ctx context.Context, botID string) (bool, error) {
	limit := s.effectiveSandboxCPULimit()
	mgr, err := s.WorkspaceManagerForBot(botID)
	if err != nil {
		return false, err
	}
	if err := mgr.ApplyCPULimit(ctx, botID, limit); err != nil {
		if errors.Is(err, sandbox.ErrLimitNotClearable) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// ApplySandboxCPULimitAll 把 sandbox.cpu_limit 应用到所有已定义的 bot。
// 单个 bot 失败不影响其它：配置已落库，重建容器时一样会生效。
//
// 运行中的 bot 用它自己的运行时 manager（容器句柄带着 OOM 抬升等状态，在线改完
// 要回写进去）；其余 bot 共用一个临时 manager——WorkspaceManagerForBot 会新建
// BotWorkspaceManager，其构造函数顺带触发镜像预热，N 个 bot 各建一个就是 N 次
// 预热。docker update 只按容器名操作，不依赖 manager 的 per-bot 状态。
// SandboxLimitApplyResult distinguishes persistence from live application.
type SandboxLimitApplyResult struct {
	Applied       bool     `json:"applied"`
	NeedsRecreate bool     `json:"needsRecreate"`
	Failed        bool     `json:"failed"`
	FailedBots    []string `json:"failedBots"`
}

func (s *BotService) ApplySandboxCPULimitAll(ctx context.Context) SandboxLimitApplyResult {
	result := SandboxLimitApplyResult{Applied: true, FailedBots: []string{}}
	limit := s.effectiveSandboxCPULimit()
	defs, err := s.ListDefinitions()
	if err != nil {
		s.logger.Warnw("apply sandbox cpu limit: list bots failed", "err", err)
		result.Applied, result.Failed = false, true
		return result
	}
	var shared *sandbox.BotWorkspaceManager
	for _, def := range defs {
		if def.ID == "" {
			continue
		}
		mgr, running := s.RunningBotWorkspaceMgr(def.ID)
		if !running {
			if shared == nil {
				shared, err = s.WorkspaceManagerForBot(def.ID)
				if err != nil {
					s.logger.Warnw("apply sandbox cpu limit: workspace manager unavailable", "err", err)
					result.Applied, result.Failed = false, true
					result.FailedBots = append(result.FailedBots, def.ID)
					continue
				}
			}
			mgr = shared
		}
		if err := mgr.ApplyCPULimit(ctx, def.ID, limit); err != nil {
			result.Applied = false
			if errors.Is(err, sandbox.ErrLimitNotClearable) {
				result.NeedsRecreate = true
			} else {
				result.Failed = true
				result.FailedBots = append(result.FailedBots, def.ID)
				s.logger.Warnw("apply sandbox cpu limit failed", "bot", def.ID, "err", err)
			}
		}
	}
	return result
}

// sandboxConfigWithMemoryLimit 构造基础 sandbox 配置并按 mb 决定内存限制。
//   - mb > 0：限制为该 MB 数（如 "2048m"）。
//   - mb == 0：不限制（docker run 不加 --memory）。
//   - mb < 0：使用系统默认（DefaultConfig 中的 2G）—— 用于无 per-bot 上下文的场景。
func (s *BotService) sandboxConfigWithMemoryLimit(mb int64) sandbox.Config {
	builder := config.NewBuilder(s.store, s.logger)
	cfg := sandbox.DefaultConfig()
	cfg.Timezone = builder.GetTimezone()
	// 全局出口代理：注入 bot 容器后，容器内请求统一走部署侧代理。
	cfg.Proxy = config.GlobalProxy(s.store)
	if img := s.store.GetString(config.KeySandboxImage, ""); img != "" {
		cfg.Image = img
	}
	if backend := s.store.GetString(config.KeySandboxBackend, ""); backend != "" {
		cfg.Backend = backend
	}
	if cpu, configured := s.sandboxCPULimitOverride(); configured {
		cfg.CPULimit = cpu
	}
	// auto 模式下是否强制要求 Docker 可用：避免 DooD 部署探测失败时静默降级 local 裸跑。
	if s.store.GetString(config.KeySandboxRequireDocker, "") == "true" {
		cfg.RequireDocker = true
	}
	// 单条命令硬上限（秒）。默认 0 表示自动 = 卡死阈值 × 3（默认即 15 分钟），
	// 不写死固定时长；设为正整数时显式覆盖。作为卡死看门狗的最终兜底，
	// 避免 go build / go install / golangci-lint run 等耗时命令被无限挂起。
	// 注意：命令默认不再用固定超时一刀切杀掉，真正判定「卡死」的是 StuckTimeout 看门狗。
	if sec := s.store.GetInt(config.KeySandboxTimeout, 0); sec > 0 {
		cfg.Timeout = time.Duration(sec) * time.Second
	}
	// 卡死看门狗阈值（秒）。默认 300（5 分钟）：命令连续无输出超过该时长即判定卡死并终止。
	// 区分「编译慢（持续输出）」与「死锁卡死（无输出）」。
	if sec := s.store.GetInt(config.KeySandboxStuckTimeout, 300); sec > 0 {
		cfg.StuckTimeout = time.Duration(sec) * time.Second
	}
	if mem, ok := sandboxMemoryLimit(mb); ok {
		cfg.MemoryLimit = mem
	}
	s.applySessionConfig(&cfg)
	s.applyChannelConfig(&cfg)
	return cfg
}

// applySessionConfig 读取后台交互式 PTY 会话的可调参数。
// 两条 sandbox.Config 构造路径都必须调用：DefaultMap() 只用于 GET /api/config
// 展示，不写回 Store，光配 ③ 不改④⑤ 参数完全不生效（docs §8）。
func (s *BotService) applySessionConfig(cfg *sandbox.Config) {
	if sec := s.store.GetInt(config.KeySandboxSessionIdleTTL, 0); sec > 0 {
		cfg.Session.IdleTTL = time.Duration(sec) * time.Second
	}
	if n := s.store.GetInt(config.KeySandboxSessionMaxPerBot, 0); n > 0 {
		cfg.Session.MaxPerBot = n
	}
	if n := s.store.GetInt(config.KeySandboxSessionMaxTotal, 0); n > 0 {
		cfg.Session.MaxTotal = n
	}
	if ms := s.store.GetInt(config.KeySandboxSessionHealthWindow, 0); ms > 0 {
		cfg.Session.HealthWindow = time.Duration(ms) * time.Millisecond
	}
	if ms := s.store.GetInt(config.KeySandboxSessionStableWindow, 0); ms > 0 {
		cfg.Session.StableWindow = time.Duration(ms) * time.Millisecond
	}
	if n := s.store.GetInt(config.KeySandboxSessionRawBuffer, 0); n > 0 {
		cfg.Session.RawBufferBytes = n
	}
	if ms := s.store.GetInt(config.KeySandboxSessionAutoUpgradeWindow, 0); ms > 0 {
		cfg.Session.AutoUpgradeWindow = time.Duration(ms) * time.Millisecond
	}
	if ms := s.store.GetInt(config.KeySandboxSessionAutoUpgradeMaxWait, 0); ms > 0 {
		cfg.Session.AutoUpgradeMaxWait = time.Duration(ms) * time.Millisecond
	}
	// UI 上填 0 表示关闭等待；零值在 fillSessionDefaults 里是「未设置」，
	// 故用一个负哨兵区分二者（配置只表达意图，运行时由 sandbox 包解析）。
	if raw, ok := s.store.Get(config.KeySandboxSessionWatchWaitMax); ok {
		if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
			if ms == 0 {
				cfg.Session.WatchWaitMax = -1
			} else {
				cfg.Session.WatchWaitMax = time.Duration(ms) * time.Millisecond
			}
		}
	}
}

// sandboxMemoryLimit 把 per-bot 的 memory_limit_mb 转成 docker --memory 的值。
//
//   - mb > 0：限制为 mb MB，返回 (值, true)；
//   - mb == 0：不限制，返回 ("", true)（docker run 不加 --memory）；
//   - mb < 0：未指定，返回 ("", false)，调用方保留 DefaultConfig 的 2G 默认。
//
// 「不限制」与「未指定」的返回值都是空串，靠第二个返回值区分。
func sandboxMemoryLimit(mb int64) (string, bool) {
	switch {
	case mb > 0:
		return fmt.Sprintf("%dm", mb), true
	case mb == 0:
		return "", true
	default:
		return "", false
	}
}

// applyChannelConfig 填入 channel 服务器密钥与 socket 根目录。
// 密钥优先读 THINKBOT_CHANNEL_SECRET（可不落库），其次 sandbox.channel.secret，最后 auth.jwt_secret。
func (s *BotService) applyChannelConfig(cfg *sandbox.Config) {
	cfg.ChannelSecret = channelclient.SelectSecret(
		os.Getenv(channelclient.EnvSecret),
		s.store.GetString(config.KeySandboxChannelSecret, ""),
		s.store.GetString("auth.jwt_secret", ""),
	)
	if root := os.Getenv(channelclient.EnvSockRoot); root != "" {
		cfg.ChannelSockRoot = root
	}
	if transport := os.Getenv(channelclient.EnvTransport); transport != "" {
		cfg.ChannelTransport = transport
	} else if transport := s.store.GetString(config.KeySandboxChannelTransport, ""); transport != "" {
		cfg.ChannelTransport = transport
	}
}

// GetWorkspaceBaseDir 返回 bot 工作空间根目录。
func (s *BotService) GetWorkspaceBaseDir() string {
	return config.NewBuilder(s.store, s.logger).GetWorkspaceDir()
}

// ListDefinitions 返回所有 Bot 定义。
func (s *BotService) ListDefinitions() ([]dao.BotDefinition, error) {
	var defs []dao.BotDefinition
	if err := s.db.Order("created_at DESC").Find(&defs).Error; err != nil {
		return nil, errs.Wrap(err, "bot_service: list definitions")
	}
	return defs, nil
}

// GetDefinition 返回指定 Bot 定义。
func (s *BotService) GetDefinition(id string) (*dao.BotDefinition, error) {
	var def dao.BotDefinition
	if err := s.db.First(&def, "id = ?", id).Error; err != nil {
		return nil, errs.Wrap(err, "bot_service: get definition")
	}
	return &def, nil
}

// CreateDefinition 创建 Bot 定义。
func (s *BotService) CreateDefinition(def *dao.BotDefinition) error {
	return s.CreateBotDefinition(def, nil)
}

// CreateBotDefinition creates a BotDefinition in a single INSERT statement.
// When explicitTemperature is non-nil, its exact value (including 0) is written
// in that single INSERT instead of falling back to the GORM column default 0.7.
func (s *BotService) CreateBotDefinition(def *dao.BotDefinition, explicitTemperature *float64) error {
	if def.ID == "" {
		return errs.BadRequest("bot id is required")
	}
	if def.Name == "" {
		return errs.BadRequest("bot name is required")
	}
	if def.Status == "" {
		def.Status = dao.BotStatusStopped
	}
	if explicitTemperature == nil || *explicitTemperature != 0 {
		if explicitTemperature != nil {
			def.Temperature = *explicitTemperature
		}
		if err := s.db.Create(def).Error; err != nil {
			return errs.Wrap(err, "bot_service: create definition")
		}
		return nil
	}

	now := time.Now()
	if def.CreatedAt.IsZero() {
		def.CreatedAt = now
	}
	if def.UpdatedAt.IsZero() {
		def.UpdatedAt = now
	}
	stmt := &gorm.Statement{DB: s.db}
	if err := stmt.Parse(def); err != nil {
		return errs.Wrap(err, "bot_service: parse definition schema")
	}
	rv := reflect.ValueOf(def).Elem()
	row := make(map[string]any, len(stmt.Schema.Fields))
	for _, f := range stmt.Schema.Fields {
		if f.DBName == "" || !f.Creatable {
			continue
		}
		if f.DBName == "temperature" {
			row[f.DBName] = 0.0
			def.Temperature = 0.0
			continue
		}
		val, isZero := f.ValueOf(stmt.Context, rv)
		if isZero && f.HasDefaultValue {
			if f.DefaultValueInterface != nil {
				row[f.DBName] = f.DefaultValueInterface
				_ = f.Set(stmt.Context, rv, f.DefaultValueInterface)
			}
			continue
		}
		row[f.DBName] = val
	}
	if err := s.db.Model(&dao.BotDefinition{}).Create(row).Error; err != nil {
		return errs.Wrap(err, "bot_service: create definition")
	}
	return nil
}

// UpdateDefinition 更新 Bot 定义。
func (s *BotService) UpdateDefinition(id string, updates map[string]any) error {
	result := s.db.Model(&dao.BotDefinition{}).Where("id = ?", id).Updates(updates)
	if result.Error != nil {
		return errs.Wrap(result.Error, "bot_service: update definition")
	}
	if result.RowsAffected == 0 {
		return errs.NotFound("bot definition not found")
	}
	return nil
}

// SyncBotCostQuota 把 bot 成本额度实时镜像到 config store，使运行中的 bot 立即生效
// （resolver 经 WithBotReader 读取），无需重启。与 system 成本额度走同一实时通道。
func (s *BotService) SyncBotCostQuota(ctx context.Context, id, raw string) error {
	return s.store.Set(ctx, config.BotCostQuotaKey(id), raw)
}

// wrapCostForBot 给一个 provider 套上金钱额度拦截 + 记账。
//
// StartBot 之外新建 provider 的路径（目前是「手动触发梦境」的按需 bundle）必须调用它：
// 那是真实的 LLM 花费，若用了裸 provider 就等于开了一个绕过全局/本 bot 预算的后门
// ——钱照花、额度不记账、看板也看不到。
func (s *BotService) wrapCostForBot(p llm.Provider, botID string, builder *config.Builder) llm.Provider {
	if p == nil {
		return p
	}
	sysReader := func() (pipeline.SystemCostQuotaConfig, bool) {
		return pipeline.SystemCostQuotaFromStore(s.store)
	}
	botCfg := pipeline.CostQuotaConfig{}
	var def dao.BotDefinition
	if err := s.db.First(&def, "id = ?", botID).Error; err == nil {
		botCfg, _ = pipeline.ParseCostQuotaConfig(def.CostQuota)
	}
	state := s.costQuotaState(sysReader)
	resolver := pipeline.NewCostQuotaResolver(botCfg, sysReader).WithBotReader(func() (pipeline.CostQuotaConfig, bool) {
		raw, ok := s.store.Get(config.BotCostQuotaKey(botID))
		if !ok || raw == "" {
			return pipeline.CostQuotaConfig{}, false
		}
		return pipeline.ParseCostQuotaConfig(raw)
	})

	// bot 未运行时其 bot 维度计数器为空，从 stats 恢复一次，避免「按需触发」绕过 bot 预算；
	// bot 正在运行时内存已有实时数据，恢复反而会覆盖掉尚未落库的部分，故跳过。
	s.mu.RLock()
	_, running := s.botInstances[botID]
	s.mu.RUnlock()
	if !running {
		if err := state.RestoreBotFromStats(context.Background(), s.db, builder.PriceResolver(), botID); err != nil {
			s.logger.Warnw("bot_service: restore bot cost counters for on-demand bundle failed",
				"bot_id", botID, "err", err)
		}
	}

	return llm.NewCostRecordingProvider(p, botID, builder.PriceResolver(),
		func(b, f string) *llm.CostQuotaExceededError { return state.CheckWalls(resolver, b, f) },
		func(b, f string, c float64) { state.RecordCost(b, f, c) })
}

// costQuotaState 返回进程级共享的金钱额度状态（惰性创建）。
//
// 共享是必需的：全局维度（"system" / "feature:F"）必须跨 bot 累加，若 per-bot 各建一个，
// 全局预算会变成「每个 bot 各一份」，与计费看板按全表聚合的显示口径不符。
// period 通过 sysReader 实时读取，改周期无需重启 bot。
func (s *BotService) costQuotaState(sysReader func() (pipeline.SystemCostQuotaConfig, bool)) *pipeline.CostQuotaState {
	s.costMu.Lock()
	defer s.costMu.Unlock()
	if s.costState == nil {
		s.costState = pipeline.NewCostQuotaStateWithPeriodReader(func() string {
			if sys, ok := sysReader(); ok && sys.Period != "" {
				return sys.Period
			}
			return "monthly"
		})
	}
	return s.costState
}

// DeleteDefinition 删除 Bot 定义（如果正在运行则先停止）。
func (s *BotService) DeleteDefinition(id string) error {
	// 先停止运行中的实例
	s.StopBot(id)

	// 清理该 bot 的浏览器 cookie（凭据残留，删除 bot 后不应遗留）。
	if err := s.db.Where("bot_id = ?", id).Delete(&dao.BotBrowserCookie{}).Error; err != nil {
		s.logger.Warnw("delete bot browser cookies failed", "bot_id", id, "err", err)
	}

	if err := s.db.Delete(&dao.BotDefinition{}, "id = ?", id).Error; err != nil {
		return errs.Wrap(err, "bot_service: delete definition")
	}
	return nil
}

// --- 运行时管理 ---

func messageCancelKey(botID, traceID string) string {
	return botID + ":" + traceID
}

// RegisterMessageCancel 注册一条正在执行消息的取消函数（botID+traceID 维度）。
func (s *BotService) RegisterMessageCancel(botID, traceID string, cancel context.CancelFunc) {
	if botID == "" || traceID == "" || cancel == nil {
		return
	}
	key := messageCancelKey(botID, traceID)
	s.mu.Lock()
	s.messageCancels[key] = cancel
	// 只有首次注册才记开始时刻：同一 traceID 重复注册（续跑等）不应把计时清零。
	if _, ok := s.messageStarts[key]; !ok {
		s.messageStarts[key] = time.Now()
	}
	s.mu.Unlock()
}

// RememberMessageSession 记录某条执行中消息所属的会话 ID。
// 供 /api/chat/active 与前端 resume 按会话过滤，避免把 A 会话的 SSE/工具卡画到 B 会话。
// 在 Inject 之前调用即可（OnMessageStart 注册 cancel 时会话映射已就绪）。
func (s *BotService) RememberMessageSession(botID, traceID, sessionID string) {
	if botID == "" || traceID == "" || sessionID == "" {
		return
	}
	key := messageCancelKey(botID, traceID)
	s.mu.Lock()
	s.messageSessions[key] = sessionID
	s.mu.Unlock()
}

// UnregisterMessageCancel 注销一条消息取消函数。
func (s *BotService) UnregisterMessageCancel(botID, traceID string) {
	if botID == "" || traceID == "" {
		return
	}
	key := messageCancelKey(botID, traceID)
	s.mu.Lock()
	delete(s.messageCancels, key)
	delete(s.messageSessions, key)
	delete(s.messageStarts, key)
	s.mu.Unlock()
}

// RegisterMessageInterrupt 注册一条正在执行消息的「用户中途追加」通道。
func (s *BotService) RegisterMessageInterrupt(botID, traceID string, ch chan string) {
	if botID == "" || traceID == "" || ch == nil {
		return
	}
	key := messageCancelKey(botID, traceID)
	s.mu.Lock()
	s.messageInterrupts[key] = ch
	s.mu.Unlock()
}

// UnregisterMessageInterrupt 注销一条消息的「用户中途追加」通道。
//
// ⚠️ 注销前必须把**没被取走**的补充留下来（见 TakeUnconsumedAppends）：
// 「注入成功」不等于「被消费」—— 编排层只在「一步生成结束后」取一次
// （drainInterruptMessages），而那一轮完全可能在这最后一次取用之后才真正结束。
// 实测这个窗口约 0.7s（生成完成 → 出站 → 笔记落库 → OnMessageDone），
// 落进去的补充会被静默丢弃。
func (s *BotService) UnregisterMessageInterrupt(botID, traceID string) {
	if botID == "" || traceID == "" {
		return
	}
	key := messageCancelKey(botID, traceID)
	s.mu.Lock()
	ch := s.messageInterrupts[key]
	delete(s.messageInterrupts, key)
	if ch != nil {
		var left []string
		for {
			select {
			case t := <-ch:
				left = append(left, t)
				continue
			default:
			}
			break
		}
		now := time.Now()
		// Prune leftovers nobody claimed (e.g. web chat has no taker); without
		// this the map grows forever on channels that never call Take.
		for k, v := range s.messageAppends {
			if now.Sub(v.at) > unconsumedAppendTTL {
				delete(s.messageAppends, k)
			}
		}
		if len(left) > 0 {
			if s.messageAppends == nil {
				s.messageAppends = make(map[string]pendingAppends)
			}
			cur := s.messageAppends[key]
			s.messageAppends[key] = pendingAppends{texts: append(cur.texts, left...), at: now}
		}
	}
	s.mu.Unlock()
}

// TakeUnconsumedAppends 取回一条消息上**没被编排层消费**的用户补充。
//
// 供 Channel 层兜底：注入成功后若本轮随即结束，这些补充就没人管了 ——
// 调用方应把它们退化成一次普通的新的入站消息，**绝不能就这么丢掉**。
func (s *BotService) TakeUnconsumedAppends(botID, traceID string) []string {
	if botID == "" || traceID == "" {
		return nil
	}
	key := messageCancelKey(botID, traceID)
	s.mu.Lock()
	v, ok := s.messageAppends[key]
	if ok {
		delete(s.messageAppends, key)
	}
	s.mu.Unlock()
	if ok && time.Since(v.at) > unconsumedAppendTTL {
		return nil
	}
	return v.texts
}

// pendingAppends holds supplements left unconsumed when a turn ended.
type pendingAppends struct {
	texts []string
	at    time.Time
}

// unconsumedAppendTTL bounds how long unclaimed supplements are retained.
// The WeCom watcher polls every few hundred ms, so this is generous.
const unconsumedAppendTTL = 2 * time.Minute

// AppendToMessage 在一条正在执行的消息（botID+traID）生成过程中，把用户
// 中途补充的内容追加进同一轮对话（Claude-CLI 风格的「边思考/边输出边补充」）。
//
// 返回 true 表示成功投递（本轮仍在执行、已被接管）；返回 false 表示本轮已
// 结束或不存在，调用方应退化为一次普通的 /send 新消息。
func (s *BotService) AppendToMessage(botID, traceID, text string) bool {
	if botID == "" || traceID == "" || strings.TrimSpace(text) == "" {
		return false
	}
	key := messageCancelKey(botID, traceID)
	s.mu.Lock()
	ch, ok := s.messageInterrupts[key]
	s.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- text:
		return true
	default:
		// 缓冲已满（极端情况）：丢弃避免阻塞，调用方退化为普通发送。
		s.logger.Warnw("message interrupt channel full, drop append",
			"botID", botID, "traceID", traceID)
		return false
	}
}

// AbortMessage 取消一条正在执行的消息。
// 返回 true 表示找到了对应执行并发起取消，false 表示未命中（可能已结束）。
func (s *BotService) AbortMessage(botID, traceID string) bool {
	if botID == "" || traceID == "" {
		return false
	}
	key := messageCancelKey(botID, traceID)
	s.mu.Lock()
	cancel, ok := s.messageCancels[key]
	if ok {
		delete(s.messageCancels, key)
	}
	s.mu.Unlock()
	if !ok || cancel == nil {
		return false
	}
	cancel()
	return true
}

// IsMessageActive 这条 trace 是否仍在执行（未结束）。
//
// 供 Channel 层判定「本轮还在不在跑」（如企微的打断/补充/终止，见 channel/wecom/turn.go）。
// ⚠️ 不能反过来用「出站是否发过消息」判断：pipeline 完全可能决定不回复（静默），
// 那时根本不会有出站回调，轮次却早就结束了。
func (s *BotService) IsMessageActive(botID, traceID string) bool {
	if botID == "" || traceID == "" {
		return false
	}
	key := messageCancelKey(botID, traceID)
	s.mu.Lock()
	_, ok := s.messageCancels[key]
	s.mu.Unlock()
	return ok
}

// ActiveMessageTraceIDs 返回指定 bot 当前仍在执行（未结束）的消息 traceID 列表。
// 用于前端重连后恢复对「断连但后台仍运行」的任务的订阅与终止能力：
// 用户关页面后后台长任务继续跑，其 cancel 仍注册在 messageCancels 中，直到消息真正完成
// （OnMessageDone 注销）。前端据此知道哪些 traceID 仍可 resume / abort。
func (s *BotService) ActiveMessageTraceIDs(botID string) []string {
	tasks := s.ActiveMessageTasks(botID, "")
	out := make([]string, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, t.TraceID)
	}
	return out
}

// ActiveMessageTask 描述一条仍在执行的消息及其所属会话。
//
// StartedAt / ElapsedMs 供前端显示「已运行多久」——墙钟硬上限默认关闭后
// （defaultLLMHardTimeout=0，编排尽力跑完），Web 是唯一的人工兜底通道：
// 用户靠运行时长判断这一轮是不是挂死了，并就地中止。
type ActiveMessageTask struct {
	TraceID   string `json:"traceId"`
	SessionID string `json:"sessionId,omitempty"`
	StartedAt string `json:"startedAt,omitempty"` // RFC3339；缺失表示未记录到开始时刻
	ElapsedMs int64  `json:"elapsedMs"`
}

// ActiveMessageTasks 返回指定 bot 仍在执行的任务；sessionID 非空时只返回该会话的。
// session 优先取 RememberMessageSession 的内存映射；缺失时回退查 chat_messages，
// 再回退「traceID 本身就是数字会话 ID」（web 工作流续跑）。
func (s *BotService) ActiveMessageTasks(botID, sessionID string) []ActiveMessageTask {
	if botID == "" {
		return nil
	}
	s.mu.Lock()
	prefix := botID + ":"
	traceIDs := make([]string, 0, len(s.messageCancels))
	sessByTrace := make(map[string]string, len(s.messageCancels))
	startByTrace := make(map[string]time.Time, len(s.messageCancels))
	for key := range s.messageCancels {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		tid := strings.TrimPrefix(key, prefix)
		traceIDs = append(traceIDs, tid)
		if sid := s.messageSessions[key]; sid != "" {
			sessByTrace[tid] = sid
		}
		startByTrace[tid] = s.messageStarts[key]
	}
	s.mu.Unlock()
	if len(traceIDs) == 0 {
		return nil
	}

	missing := make([]string, 0)
	for _, tid := range traceIDs {
		if sessByTrace[tid] == "" {
			missing = append(missing, tid)
		}
	}
	if len(missing) > 0 && s.db != nil {
		var rows []dao.ChatMessage
		if err := s.db.Select("trace_id", "session_id").
			Where("bot_id = ? AND trace_id IN ?", botID, missing).
			Find(&rows).Error; err == nil {
			for _, m := range rows {
				if m.TraceID == "" || m.SessionID == "" {
					continue
				}
				if sessByTrace[m.TraceID] == "" {
					sessByTrace[m.TraceID] = m.SessionID
				}
			}
		}
	}
	for _, tid := range missing {
		if sessByTrace[tid] != "" {
			continue
		}
		// web 工作流续跑：traceID == sessionID（数字）
		if _, err := strconv.ParseUint(tid, 10, 64); err == nil {
			sessByTrace[tid] = tid
		}
	}

	out := make([]ActiveMessageTask, 0, len(traceIDs))
	now := time.Now()
	for _, tid := range traceIDs {
		sid := sessByTrace[tid]
		if sessionID != "" && sid != sessionID {
			continue
		}
		task := ActiveMessageTask{TraceID: tid, SessionID: sid}
		if start := startByTrace[tid]; !start.IsZero() {
			task.StartedAt = start.UTC().Format(time.RFC3339)
			task.ElapsedMs = now.Sub(start).Milliseconds()
		}
		out = append(out, task)
	}
	return out
}

// AbortSession 中止指定会话下**所有**仍在执行的消息，返回实际中止的条数。
//
// 存在意义：墙钟硬上限默认关闭后，一轮编排可能长时间不返回；Web 是唯一的人工
// 兜底通道。用户中止时关心的是「这个会话别再跑了」，而不是去认 traceID——
// 按 traceID 逐个 abort 要求前端先查 active 再循环，多一跳。
//
// 边界：归属为空（解析不出会话 ID）的任务按会话过滤时被排除，它们归 AbortBot 管
// （heartbeat / outreach / cron 触发的消息本就不属于任何前端会话，用户在会话列表里
// 看不到它们，只有 bot 级入口能停）。
func (s *BotService) AbortSession(botID, sessionID string) int {
	if botID == "" || sessionID == "" {
		return 0
	}
	// 复用 ActiveMessageTasks 的归属解析（内存映射 → DB 回退 → traceID 即数字
	// sessionID），避免这里另写一套判定而与列表显示不一致。
	tasks := s.ActiveMessageTasks(botID, sessionID)
	n := 0
	for _, t := range tasks {
		if s.AbortMessage(botID, t.TraceID) {
			n++
		}
	}
	if n > 0 {
		s.markSessionsOrphaned(botID)
	}
	return n
}

// markSessionsOrphaned 标记后台交互式会话「agent 回合已终止」。
// 刻意不 kill：后台会话必须脱离 message ctx，否则每轮正常结束都会被
// finishMessageLifecycle 的 cancel 杀掉（docs §3.7）。回收交给会话自身
// readLoop 的进程级 idle TTL，不依赖 agent 再调一次 watch/spawn。
func (s *BotService) markSessionsOrphaned(botID string) {
	s.mu.RLock()
	b := s.botInstances[botID]
	s.mu.RUnlock()
	if b == nil {
		return
	}
	mgr := b.WorkspaceMgr()
	if mgr == nil || mgr.Sessions() == nil {
		return
	}
	if n := mgr.Sessions().MarkOrphaned(botID); n > 0 {
		s.logger.Infow("interactive_session",
			"event", "sessions_orphaned", "botID", botID, "count", n,
			"action", "idle_ttl_reclaims; not killed with the message context")
	}
}

// UnattributedRunning 返回该 bot 下「解析不出会话归属」的在跑任务条数。
//
// heartbeat / outreach / cron / 渠道入站早期注册的回合没有前端会话 ID，
// 会话维度的徽标画不到它们头上，但它们同样会挂住 goroutine。前端据此显示一条
// 「系统任务运行中」并可经 AbortBot 停掉，避免「看得见的都停了、看不见的还在跑」。
func (s *BotService) UnattributedRunning(botID string) int {
	if botID == "" {
		return 0
	}
	// 内存里没记会话的，再按 ActiveMessageTasks 的回退规则（DB / traceID 即会话）确认一次，
	// 能解析出来的不算「无归属」，避免出现两条互相矛盾的入口。
	resolved := make(map[string]bool)
	for _, t := range s.ActiveMessageTasks(botID, "") {
		if t.SessionID != "" {
			resolved[t.TraceID] = true
		}
	}
	prefix := botID + ":"
	cnt := 0
	s.mu.RLock()
	for key := range s.messageCancels {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		if s.messageSessions[key] == "" && !resolved[strings.TrimPrefix(key, prefix)] {
			cnt++
		}
	}
	s.mu.RUnlock()
	return cnt
}

// AbortBot 中止该 bot 下**所有**仍在执行的消息（含解析不出会话归属的），返回中止条数。
//
// 与 AbortSession 的分工：会话维度解决「用户在会话列表里看到的那一轮」，
// bot 维度兜底「没有任何会话归属的系统回合」（heartbeat / outreach / cron），
// 以及用户想一次性收口的场景。
func (s *BotService) AbortBot(botID string) int {
	if botID == "" {
		return 0
	}
	tasks := s.ActiveMessageTasks(botID, "")
	n := 0
	for _, t := range tasks {
		if s.AbortMessage(botID, t.TraceID) {
			n++
		}
	}
	if n > 0 {
		s.markSessionsOrphaned(botID)
	}
	return n
}

// ResetTokenBudgets 重置所有 channel 的 token 预算追踪。
// 当某 channel 累计 token 超过硬限制后，Pipeline 会在每次请求前直接中止，
// 若不重置则该 channel 将永久拒绝新消息。空闲 1 小时会自动清零，但手动重置可立即恢复。
func (s *BotService) ResetTokenBudgets() {
	s.tokenBudget.ResetAll()
}

// publishWorkflowEngine 登记某bot 已装配工作区工具的工作流引擎。
func (s *BotService) publishWorkflowEngine(botID string, mgr *workflow.Manager) {
	if mgr == nil {
		return
	}
	s.mu.Lock()
	s.wfEngines[botID] = mgr
	s.mu.Unlock()
	// 注入终态回调：工作流跑完且阻塞等待方已退出（超时/取消）时，唤醒 agent 续跑。
	mgr.SetOnWorkflowCompleted(s.onWorkflowCompleted)
}

// onWorkflowCompleted 是工作流进入终态后的回调。
//
// 仅当阻塞等待方（task 工具的 waitForTerminal）已退出（超时/取消/历史或外部触发）
// 时才会被 Manager 调用（Manager 已做去重）。此时 agent 回合已结束，需要把工作流
// 结果作为一条系统消息注入原会话，唤醒 agent 继续后续流程——否则长工作流（>18min）
// 超时后 agent 会被告知「别再等」，工作流在后台跑完后无人接手，表现为「跑完了但
// agent 没继续」。
//
// 每个续跑回合分配独立 traceID；前端通过按 sessionId 查询 active tasks
// 找到真实 trace，避免第二次续跑覆盖第一条历史或重放第一轮的完成事件。
func (s *BotService) onWorkflowCompleted(wf *workflow.Workflow) {
	botID := wf.BotID
	sessionID := wf.SessionID
	if botID == "" || sessionID == "" {
		s.logger.Warnw("workflow completed but missing bot/session, skip continuation",
			"workflow_id", wf.ID, "bot_id", botID, "session_id", sessionID)
		return
	}
	// 每次续跑都有自己唯一的消息 ID（绝不复用 sessionID）：ingress 按消息 ID 去重，
	// 复用 sessionID 会让同一会话的第二次续跑被当成重复消息丢掉（2026-09-28 线上实证）。
	// traceID 同样必须每轮唯一，所有渠道都按 trace 幂等保存回复。
	msgID := idgen.New("wfc")
	traceID := msgID
	// 续跑指令本身以 "system" 身份落库（它不是用户说的话）；续跑回合的工具权限则按提交
	// 工作流那一轮的身份评估（见 continuationIdentity）。
	const userID = "system"

	// 按会话加载聊天历史作为上下文，让 agent 续跑时保有完整背景。
	limit := s.store.GetInt(config.KeyChatContextLimit, 20)
	history, err := s.chatHistory.LoadContextBySession(botID, sessionID, limit)
	if err != nil {
		s.logger.Warnw("failed to load context for workflow continuation", "err", err)
		history = nil
	}
	history = s.chatHistory.ApplyContextCheckpoint(traceID, botID, sessionID, history)

	text := workflowContinuationText(wf)

	extraMeta := map[string]any{
		agenttools.ExtraKeyChatSessionID: sessionID,
		// 续跑回合跑完后由 workflow-continuation-ack stage 据此确认续跑（清持久化标记）。
		metaKeyWorkflowContinuation: wf.ID,
	}
	if len(history) > 0 {
		extraMeta["chat_history"] = history
	}

	// 落库续跑指令（作为 user 消息），保证会话连贯、刷新后可回溯。
	if s.chatHistory != nil {
		if err := s.chatHistory.SaveMessage(botID, userID, "user", text, traceID, sessionID); err != nil {
			s.logger.Warnw("failed to save workflow continuation message", "err", err)
		}
	}

	// 按会话来源渠道路由续跑注入：TG 走真实渠道主动推回原会话，
	// web/未知来源退回 WebChannel（落库 + 前端 resume）。
	if err := s.injectWorkflowContinuation(botID, sessionID, msgID, traceID, wf.Origin, text, extraMeta); err != nil {
		s.logger.Warnw("failed to inject workflow continuation", "err", err, "workflow_id", wf.ID)
		return
	}

	// 标记供前端 status 轮询感知，触发 resume 接收流式回复。
	s.mu.RLock()
	mgr := s.wfEngines[botID]
	s.mu.RUnlock()
	if mgr != nil {
		mgr.SetNeedsContinuation(wf.ID, true)
	}

	s.logger.Infow("workflow continuation injected", "workflow_id", wf.ID, "bot_id", botID, "session_id", sessionID,
		"message_id", msgID, "trace_id", traceID, "status", string(wf.Status))
}

// injectWorkflowContinuation 将工作流续跑指令注入到「发起会话的渠道」，
// 使后台长任务（>18min，超过 task 工具 waitForTerminal 上限）跑完后，
// agent 的续跑总结能主动推回用户原会话，而非只落库 web 历史。
//
// 路由规则：
//   - tg（Telegram）：经该 bot 的 Telegram 渠道 Ingress 注入，续跑回复按
//     msg.Source 路由回 Telegram Sender，主动推送到原 chat。
//   - wc（企业微信）：同 tg，走 `aibot_send_msg` 推回原单聊/群聊。
//   - web / 未知来源：保持原有 WebChannel.Inject（前端 SSE resume + 落库）。
//   - mk（Misskey）：sessionID 不含精确回复目标 noteID，错误路由风险高，
//     暂退回 web 兜底（落库、不主动弹），与修复前行为一致，不引入退化。
//
// 返回 error 表示注入失败（渠道不可用等），调用方据此跳过后续标记。
func (s *BotService) injectWorkflowContinuation(botID, sessionID, msgID, traceID string, origin *workflow.Origin, text string, extraMeta map[string]any) error {
	s.RememberMessageSession(botID, traceID, sessionID)
	kind, target := s.resolveSessionRoute(sessionID)

	if kind == "tg" {
		id := continuationIdentity(origin, "telegram", target)
		return s.injectContinuationToTelegram(botID, target, msgID, traceID, id, text, extraMeta)
	}
	// ⚠️ 企业微信必须显式接管：否则续跑总结会退回 web 兜底，
	// 表现为「工作流跑完了但企业微信里什么都没有」（tg 那条路径当年就是为这个病写的）。
	if kind == "wc" {
		id := continuationIdentity(origin, "wecom", target)
		return s.injectContinuationToWecom(botID, target, msgID, traceID, id, text, extraMeta)
	}
	// mk / web / 未知：退回 WebChannel 注入（落库 + 前端 resume）。
	webCh, ok := s.GetWebChannel(botID)
	if !ok {
		return fmt.Errorf("web channel unavailable for bot %q, cannot inject continuation", botID)
	}
	// 只有 web 来源的工作流才继承 web 身份；mk 会话退回 web 渠道注入时平台已不同，
	// 继承原 misskey 用户到 web 平台的规则下可能越权，保持 "system"。
	id := continuationIdentity(origin, "web", "")
	meta := extraMeta
	if id.username != "" {
		meta = maps.Clone(extraMeta)
		meta["username"] = id.username
	}
	// Continuations need the same durable tool/text collector as a user send,
	// even if nobody currently has an HTTP stream open for the session.
	turn := s.prepareChatTurn(webCh, botID, "system", sessionID, traceID)
	err := webCh.InjectWithID(context.Background(), msgID, traceID, id.userID, text, meta)
	if err != nil && turn != nil {
		turn.fail <- err
	}
	return err
}

// metaKeyWorkflowContinuation 标记续跑回合对应的工作流 ID（消息 Metadata）。
const metaKeyWorkflowContinuation = "workflow_continuation_id"

// continuationUser 是续跑回合用于工具权限评估的身份。
type continuationUser struct {
	userID   string
	username string
}

// continuationIdentity 决定续跑回合以谁的身份运行。
//
// 续跑回合是「提交工作流那一轮」的延续，应拿到与原回合相同的工具（exec / web / 浏览器 /
// spawn……），而不是以 "system" 身份只拿到基础工具（2026-09-28 线上：续跑只有 15 个工具）。
// 只有原回合身份存在、平台与注入渠道一致、且（有会话 ID 时）会话也一致才继承；否则回落
// "system"（旧行为）。继承的只是原回合的用户身份，权限仍由 toolperm 按原平台 / 会话 /
// 用户评估，因此不会超过原回合；续跑回合也从不以系统会话身份运行。
func continuationIdentity(origin *workflow.Origin, platform, chatID string) continuationUser {
	const fallback = "system"
	if origin == nil || origin.UserID == "" || origin.ChannelType != platform {
		return continuationUser{userID: fallback}
	}
	if chatID != "" && origin.ChatID != "" && origin.ChatID != chatID {
		return continuationUser{userID: fallback}
	}
	return continuationUser{userID: origin.UserID, username: origin.Username}
}

// injectContinuationToTelegram 经 Telegram 渠道把续跑指令注入编排。
// 关键：续跑消息的 Source 必须设为该 bot 已注册的 Telegram 渠道名
// （replyHandler 路由键 = channel.Name()），Channel 设为原始 chatID（纯数字），
// 这样 agent 续跑产出的回复才会经 Telegram Sender 投回原 chat。
func (s *BotService) injectContinuationToTelegram(botID, chatID, msgID, traceID string, id continuationUser, text string, extraMeta map[string]any) error {
	if chatID == "" {
		return fmt.Errorf("empty telegram chatID for bot %q", botID)
	}
	s.mu.RLock()
	b, ok := s.botInstances[botID]
	s.mu.RUnlock()
	if !ok || b == nil {
		return fmt.Errorf("bot instance unavailable for %q", botID)
	}
	// 取已注册的 Telegram 渠道名（replyHandler 路由键 = channel.Name()）。
	chName := ""
	for _, c := range b.Channels() {
		if c.Type() == "telegram" {
			chName = c.Name()
			break
		}
	}
	if chName == "" {
		return fmt.Errorf("no telegram channel registered for bot %q", botID)
	}

	msg := buildTelegramContinuationMessage(botID, chName, chatID, msgID, traceID, id, text, extraMeta)
	if err := b.Ingress().Receive(context.Background(), msg); err != nil {
		return fmt.Errorf("telegram continuation inject failed: %w", err)
	}
	return nil
}

// injectContinuationToWecom 把续跑总结注入企业微信渠道，经正常出站链路推回原会话。
//
// ⚠️ target 必须是**完整**的会话标识（`wecom:chat:<chatid>` / `wecom:dm:<userid>`）：
// 前缀里编码了 chat_type，只给 id 段会被 `parseTarget` 判成 unrecognized target，
// 消息照样发出去、对端一条都收不到。resolveSessionRoute 已按此返回。
func (s *BotService) injectContinuationToWecom(botID, target, msgID, traceID string, id continuationUser, text string, extraMeta map[string]any) error {
	if target == "" {
		return fmt.Errorf("empty wecom target for bot %q", botID)
	}
	s.mu.RLock()
	b, ok := s.botInstances[botID]
	s.mu.RUnlock()
	if !ok || b == nil {
		return fmt.Errorf("bot instance unavailable for %q", botID)
	}
	chName := ""
	for _, c := range b.Channels() {
		if c.Type() == "wecom" {
			chName = c.Name()
			break
		}
	}
	if chName == "" {
		return fmt.Errorf("no wecom channel registered for bot %q", botID)
	}

	msg := buildWecomContinuationMessage(botID, chName, target, msgID, traceID, id, text, extraMeta)
	if err := b.Ingress().Receive(context.Background(), msg); err != nil {
		return fmt.Errorf("wecom continuation inject failed: %w", err)
	}
	return nil
}

// buildWecomContinuationMessage 构造注入企业微信渠道的续跑消息。
func buildWecomContinuationMessage(botID, chName, target, msgID, traceID string, id continuationUser, text string, extraMeta map[string]any) core.Message {
	metadata := map[string]any{
		"channel_type":   "wecom",
		"source_channel": chName,
		// 出站寻址：企微没有 thread，回复目标就是会话本身（与入站同构）。
		"reply_target": target,
	}
	for k, v := range extraMeta {
		metadata[k] = v
	}
	if id.username != "" {
		metadata["username"] = id.username
	}
	// 同 tg：`__history_managed` 让出站 enricher 把续跑回复落库（否则只发出不进历史）。
	metadata["__history_managed"] = true

	chatType := core.ChatPrivate
	if strings.HasPrefix(target, wecom.PrefixChat) {
		chatType = core.ChatGroup
	}

	return core.Message{
		ID:        msgID,
		TraceID:   traceID,
		BotID:     botID,
		Source:    chName,
		Channel:   target,
		ChatType:  chatType,
		UserID:    id.userID,
		Text:      text,
		Mentioned: true,
		CreatedAt: time.Now(),
		Metadata:  metadata,
	}
}

// buildTelegramContinuationMessage 构造注入 Telegram 渠道的续跑消息。
func buildTelegramContinuationMessage(botID, chName, chatID, msgID, traceID string, id continuationUser, text string, extraMeta map[string]any) core.Message {
	metadata := map[string]any{
		"channel_type":   "telegram",
		"source_channel": chName,
	}
	for k, v := range extraMeta {
		metadata[k] = v
	}
	if id.username != "" {
		metadata["username"] = id.username
	}
	// 续跑消息自带 chat_history，inbound-chat-history enricher 会跳过它，于是出站 enricher
	// 也不会保存续跑回复（2026-09-28 线上：续跑回复发到了 TG 却没进 chat_messages）。
	// 显式标记由会话历史托管，让出站 enricher 把续跑回复落库。
	metadata["__history_managed"] = true

	return core.Message{
		ID:        msgID,
		TraceID:   traceID,
		BotID:     botID,
		Source:    chName,
		Channel:   chatID,
		ChatType:  core.ChatPrivate,
		UserID:    id.userID,
		Text:      text,
		Mentioned: true,
		CreatedAt: time.Now(),
		Metadata:  metadata,
	}
}

// splitSessionChannel 从 sessionID 解析渠道种类与真实会话标识。
// 形如 "tg:76019910" → ("tg", "76019910")；"web:xxx" → ("web", "xxx")；
// "mk:channel:user123" → ("mk", "channel:user123")；无前缀 → ("", sessionID)。
//
// ⚠️ 仅供**旧式字符串 sessionID** 兜底（迁移前的历史数据、测试）。D6 之后渠道会话的
// sessionID 是数字，渠道信息在会话行的 external_key 里 —— 请用 resolveSessionRoute。
func splitSessionChannel(sessionID string) (kind, target string) {
	idx := strings.Index(sessionID, ":")
	if idx < 0 {
		return "", sessionID
	}
	return sessionID[:idx], sessionID[idx+1:]
}

// resolveSessionRoute 判定一个会话该走哪条出站路由，返回 (kind, target)。
//
// D6 之前 sessionID 自带渠道信息（"tg:76017910"），按首个 ":" 切分即可。D6 之后 sessionID
// 是 chat_sessions 的**数字 ID**，渠道信息只存在于会话行的 external_key 里 —— 再按字符串
// 切就永远切不出 "tg"，工作流续跑会**静默退回 web 兜底**（TG 续跑回复发不出去，表现为
// 「工作流跑完了但 Telegram 里什么都没有」）。
// 因此改为：数字 id → 查会话行 → 解析 external_key；查不到或非数字 → 沿用旧切分兜底。
func (s *BotService) resolveSessionRoute(sessionID string) (kind, target string) {
	if s.db != nil {
		if sess, ok, err := dao.LookupSessionByID(s.db, sessionID); err == nil && ok {
			if ch, k, id, parsed := dao.ParseExternalKey(sess.ExternalKey); parsed {
				// ⚠️ timeline 是「站点级旁听」会话，id 段是常量 "global"，不是可投递的
				// 目标地址。放行会让工作流续跑把结果发给 "global" —— 表现为「工作流
				// 跑完了但哪都没收到」，比不可路由更难查。
				if k == dao.KindTimeline {
					return "", sessionID
				}
				// ⚠️ 企业微信的路由目标是**整个 external_key**：前缀编码了 chat_type，
				// 出站 parseTarget 需要完整串，只给 id 段会 unrecognized target。
				// Telegram 相反 —— 它的 Sender 直接吃裸 chatID。
				if ch == dao.ChannelWecom {
					return normalizeChannelKind(ch), sess.ExternalKey
				}
				return normalizeChannelKind(ch), id
			}
			// 会话行存在但没有 external_key（历史 web 会话）：无渠道可路由。
			return "", sessionID
		}
	}
	return splitSessionChannel(sessionID)
}

// normalizeChannelKind 把 external_key 的首段映射回 splitSessionChannel 的旧三值。
// 调用点判定的是 `kind == "tg"`（B25 记录的硬编码），而 external_key 首段是全名
// "telegram" —— 差异收敛在这里，调用点语义不变。
func normalizeChannelKind(channel string) string {
	switch channel {
	case dao.ChannelTelegram:
		return "tg"
	case dao.ChannelMisskey:
		return "mk"
	case dao.ChannelMastodon:
		return "md"
	case dao.ChannelWecom:
		return "wc"
	default:
		return channel
	}
}

// WorkflowEngine 返回一个已装配工作区工具的工作流引擎（无则返回 nil）。
//
// 供 WorkflowService 的 Recover / Sweeper / UI 重试路径复用，避免自建
// ToolMgr=nil 的残废引擎——后者会让节点执行的 SubAgent 碰不到工作区，
// 产出退化成纯计划（2026-08-06 线上事故，详见 wfEngines 字段注释）。
//
// botID 非空时优先精确匹配该 bot 的引擎（工作流已落 BotID，见 workflow.Workflow）；
// 匹配不到（bot 已停止/ 历史工作流没有 BotID）则退回任取一个已装配实例——
// 那仍然远优于用一个碰不到工作区的引擎。
func (s *BotService) WorkflowEngine(botID string) *workflow.Manager {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if botID != "" {
		if mgr := s.wfEngines[botID]; mgr != nil {
			return mgr
		}
	}
	for _, mgr := range s.wfEngines {
		if mgr != nil {
			return mgr
		}
	}
	return nil
}

// WorkflowEngineExact 仅返回精确匹配指定 botID 的已装配工作流引擎；该 bot 未启动时返回 nil。
func (s *BotService) WorkflowEngineExact(botID string) *workflow.Manager {
	if botID == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.wfEngines[botID]
}

// AllWorkflowEngines 返回当前所有在线 bot 的工作流引擎映射浅拷贝（botID -> *workflow.Manager）。
func (s *BotService) AllWorkflowEngines() map[string]*workflow.Manager {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]*workflow.Manager, len(s.wfEngines))
	for id, mgr := range s.wfEngines {
		if mgr != nil {
			out[id] = mgr
		}
	}
	return out
}

// LLMStageExact 返回精确匹配指定 botID 的在线 LLMStage；该 bot 未启动时返回 nil。
func (s *BotService) LLMStageExact(botID string) *stages.LLMStage {
	if botID == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.llmStages[botID]
}

// HITLStore 返回进程内共享的 HITL 延迟审批持久化存储（懒初始化，供 API 查询与校验）。
func (s *BotService) HITLStore() (stages.DeferredApprovalStore, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hitlStore != nil {
		return s.hitlStore, nil
	}
	if s.db == nil {
		return nil, errs.New("hitl: database not configured")
	}
	st, err := stages.NewDeferredApprovalStore(s.db)
	if err != nil {
		return nil, err
	}
	s.hitlStore = st
	return st, nil
}

// 工具调用步数预算的全局默认值。
// soft：常规任务在此内自然收尾；hard：复杂任务持续产生新调用时自动延长至该安全网。
const (
	defaultSoftMaxSteps = 30
	defaultHardMaxSteps = 90 // = defaultSoftMaxSteps * 3
	// defaultLLMHardTimeout 主 Agent 编排回路的墙钟硬上限。
	//
	// 默认 0 = 不启用：编排跑到任务自己收尾为止（尽力完成），不再按墙钟腰斩、
	// 也不再让用户回「继续」来续跑。长任务的时间收口交给**任务内部**各自的
	// 上限（task 工具 taskBlockingMaxTimeout=18min、单步 LLM 客户端超时 ~120s），
	// 而不是砍整轮编排。
	//
	// 仍可用 agent.hard_timeout 配置（秒）>0 显式开启，作为运维逃生口——
	// 仅当处理 ctx 无 deadline 时生效（后台渠道如 Misskey 无客户端可取消），
	// 用于兜底「工具/LLM 流假活不返回」导致的 goroutine 永久挂起。
	// 开启后超时仍不再向用户求确认，只如实说明本轮未完成。
	defaultLLMHardTimeout = 0
)

// effectiveStepBudgets 计算 per-bot 的工具调用步数预算。
//
// MaxSteps(soft)：
//   - <= 0（含未设置）→ 全局默认 defaultSoftMaxSteps(30)。
//
// HardMaxSteps(hard，面向用户「步数限制」设置)：
//   - > 0  → 有限硬上限（用户设置的具体步数）。
//   - == 0 → 不限制（无限）：用户未设上限，Bot 跑到任务完成为止，
//     不会因步数预算耗尽被腰斩。这是默认行为。
//   - < 0  → 内置默认安全网（soft * defaultHardMultiplier），历史/内部语义。
//
// 返回值中 hard==0 表示不限制，交由 loopController 解释为无限。
func effectiveStepBudgets(def *dao.BotDefinition) (soft, hard int) {
	soft = def.MaxSteps
	if soft <= 0 {
		soft = defaultSoftMaxSteps
	}
	hard = def.HardMaxSteps
	switch {
	case hard > 0:
		// 有限硬上限，原样返回
	case hard == 0:
		// 不限制（无限）：返回 0，loopController 会解释为无限
	default: // hard < 0
		hard = soft * 3 // 内置默认安全网（soft × 3）
	}
	if hard > 0 && hard < soft {
		hard = soft
	}
	return soft, hard
}

// effectiveLLMHardTimeout 解析主 Agent 编排回路的墙钟硬上限。
// agent.hard_timeout（秒）> 0 时采用；否则取默认 defaultLLMHardTimeout(0 = 不启用，
// 尽力跑完不腰斩)。是否启用最终由 LLMConfig.HardTimeout>0 决定。
func effectiveLLMHardTimeout(store *config.Store) time.Duration {
	if secs := store.GetInt("agent.hard_timeout", 0); secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return defaultLLMHardTimeout
}

// selfCompactConfig 构造 compact_context（bot 自主上下文压缩）工具配置。均为 bot 启动时读取：
//   - agent.self_compact.enabled=false 关闭；
//   - agent.self_compact.cooldown（秒）覆盖默认 10 分钟冷却（有持久化历史的会话另以最近检查点
//     created_at 推导，重启不清零）；
//   - agent.self_compact.min_tokens / min_messages / min_savings_tokens / min_savings_ratio：
//     收益门槛（默认 8000 / 12 / 4000 / 0.3），不划算时直接 no-op，不调用摘要模型；
//   - 摘要输出上限 = 摘要模型在 provider 模型配置页设置的 maxTokens（ModelDef.MaxTokens，与主链路一致；
//     light 摘要用 LightDef），并收进该模型上下文窗口（ContextLength）。此前摘要调用不读模型配置，
//     未设 summary_max_tokens 时一律发写死的 4096：2026-09-26 glm-5.3（配置 128000）连续 3 次顶满 4096；
//   - agent.self_compact.summary_max_tokens：可选的运维封顶（含推理，默认 0=不封顶），只能压低模型上限；
//     低于模型上限时，被截断会以 2 倍封顶（不超过模型上限）重试一次，仍被截断才作废；
//   - agent.self_compact.summarizer：main（默认）| light，light 使用 bot 的低成本模型（未配置则回退 main）；
//   - agent.self_compact.reasoning_effort：摘要调用的推理强度。空/auto（默认）= bot 本身配置了 reasoning_effort
//     时用 low（bot 已是 none/minimal/low 则沿用），未配置则不发送；provider = 不发送（服务商默认，GLM-5.3 默认 max）；
//     其它值原样透传（如 GLM-5.2 的 none）；
//   - agent.self_compact.failure_backoff（秒）：摘要失败后该会话暂停 compact_context 的时长（默认 300，
//     连续失败翻倍，上限 1h）；同一轮内失败一次后本轮不再允许调用。
//
// 检查点过期（agent.self_compact.checkpoint_ttl，秒）在加载时判定，见 context_checkpoint.go。
func (s *BotService) selfCompactConfig(bundle *bot.LLMBundle, botReasoningEffort string) *stages.SelfCompactConfig {
	if !s.store.GetBool("agent.self_compact.enabled", true) {
		return nil
	}
	cfg := &stages.SelfCompactConfig{
		HistoryMessageIDs: chatHistoryMessageIDs,
	}
	if s.chatHistory != nil {
		cfg.Store = s.chatHistory
		cfg.History = s.chatHistory
	}
	if secs := s.store.GetInt("agent.self_compact.cooldown", 0); secs > 0 {
		cfg.Cooldown = time.Duration(secs) * time.Second
	}
	cfg.MinTokens = s.store.GetInt("agent.self_compact.min_tokens", 0)
	cfg.MinMessages = s.store.GetInt("agent.self_compact.min_messages", 0)
	cfg.MinSavingsTokens = s.store.GetInt("agent.self_compact.min_savings_tokens", 0)
	cfg.MinSavingsRatio = s.store.GetFloat64("agent.self_compact.min_savings_ratio", 0)
	cfg.SummaryMaxTokens = s.store.GetInt("agent.self_compact.summary_max_tokens", 0)
	cfg.SummaryReasoningEffort = strings.TrimSpace(s.store.GetString("agent.self_compact.reasoning_effort", ""))
	if secs := s.store.GetInt("agent.self_compact.failure_backoff", 0); secs > 0 {
		cfg.FailureBackoff = time.Duration(secs) * time.Second
	}
	if strings.EqualFold(strings.TrimSpace(s.store.GetString("agent.self_compact.summarizer", "main")), "light") &&
		bundle != nil && bundle.Light != nil {
		cfg.SummaryProvider = bundle.Light
		cfg.SummaryModel = llm.ChatModel(bundle.LightDef.Model)
		cfg.SummaryModelMaxTokens = bundle.LightDef.MaxTokens
		cfg.SummaryModelContextLength = bundle.LightDef.ContextLength
		cfg.SummaryReasoningFallback = botReasoningEffort
	}
	return cfg
}

// contextCheckpointTTLFromStore 读取 agent.self_compact.checkpoint_ttl（秒）：
// 未配置或 0 → 默认 24h；负数 → 不按时间过期（仍会在被覆盖的消息滑出历史窗口后失效）。
func contextCheckpointTTLFromStore(store *config.Store) time.Duration {
	secs := store.GetInt("agent.self_compact.checkpoint_ttl", 0)
	switch {
	case secs < 0:
		return 0
	case secs == 0:
		return defaultContextCheckpointTTL
	default:
		return time.Duration(secs) * time.Second
	}
}

// compactionConfigFromConfig 将配置模块的会话压缩配置转换为 llm 包的 CompactionConfig。
// 两包字段一一对齐；配置模块的 CompactionConfig 定义在 config 包内以避免 config↔llm
// 循环依赖（与 ToolOutputConfig 同一手法）。
// workflowSummaryTarget picks the light model for workflow subagent summaries.
// A missing light model leaves summaries on the main provider.
func workflowSummaryTarget(ctx context.Context, slot *bot.LLMSlot, bundle *bot.LLMBundle) *llm.CompactionSummaryTarget {
	snap := bot.LLMSnapshotFrom(ctx)
	if snap == nil && slot != nil {
		snap = slot.Current()
	}
	if snap != nil && snap.Light != nil && snap.LightModel != nil && snap.LightDef.Model != "" {
		return &llm.CompactionSummaryTarget{
			Provider:      snap.Light,
			Model:         snap.LightModel,
			MaxTokens:     snap.LightDef.MaxTokens,
			ContextLength: snap.LightDef.ContextLength,
			Temperature:   snap.LightDef.Temperature,
			TopP:          snap.LightDef.TopP,
		}
	}
	if bundle != nil && bundle.Light != nil && bundle.LightDef.Model != "" {
		return &llm.CompactionSummaryTarget{
			Provider:      bundle.Light,
			Model:         llm.ChatModel(bundle.LightDef.Model),
			MaxTokens:     bundle.LightDef.MaxTokens,
			ContextLength: bundle.LightDef.ContextLength,
			Temperature:   bundle.LightDef.Temperature,
			TopP:          bundle.LightDef.TopP,
		}
	}
	return nil
}

func compactionConfigFromConfig(c config.CompactionConfig, contextLength, outputReserve int) *llm.CompactionConfig {
	return &llm.CompactionConfig{
		MaxTokens:            c.MaxTokens,
		ReservedTokens:       c.ReservedTokens,
		TriggerRatio:         c.TriggerRatio,
		TriggerCap:           c.TriggerCap,
		ReserveRatio:         c.ReserveRatio,
		ContextLength:        contextLength,
		OutputReserve:        outputReserve,
		TailTokens:           c.TailTokens,
		TailTurns:            c.TailTurns,
		MinMessagesToCompact: c.MinMessagesToCompact,
		SummaryMaxTokens:     c.SummaryMaxTokens,
		DisableLightSummary:  !c.SummaryUseLight,
		ToolOutputThreshold:  c.ToolOutputThreshold,
		Auto:                 c.Auto,
	}
}

func mainIsMultimodal(ctx context.Context, slot *bot.LLMSlot, bundle *bot.LLMBundle) bool {
	snap := bot.LLMSnapshotFrom(ctx)
	if snap == nil && slot != nil {
		snap = slot.Current()
	}
	if snap != nil {
		return snap.MainDef.Multimodal
	}
	return bundle != nil && bundle.MainSupportsMultimodal()
}

func liveMainLimits(ctx context.Context, slot *bot.LLMSlot, fallback config.ModelDef) (int, int) {
	snap := bot.LLMSnapshotFrom(ctx)
	if snap == nil && slot != nil {
		snap = slot.Current()
	}
	def := fallback
	if snap != nil && snap.MainDef.Model != "" {
		def = snap.MainDef
	}
	return def.ContextLength, def.MaxTokens
}

// publishRereadError separates a failed definition read from a real config change.
// A read failure must not be reported as "configuration changed".
func publishRereadError(readErr error, changed bool) error {
	if readErr != nil {
		return errs.Wrap(readErr, "bot_service: read definition before publish")
	}
	if changed {
		return errs.Conflict("bot configuration changed during startup")
	}
	return nil
}

// StartBot 从定义创建并启动 Bot 实例。
func (s *BotService) StartBot(ctx context.Context, id string) error {
	def, err := s.GetDefinition(id)
	if err != nil {
		return err
	}

	// 先解析模型。解析失败时不停止正在跑的实例，也不改生效键。
	prepared, err := s.prepareStartupLLM(def)
	if err != nil {
		return err
	}
	if testAfterPrepare != nil {
		testAfterPrepare(id)
	}
	if prepared.material != "" && s.llmMaterial(def) != prepared.material {
		return errs.Conflict("provider configuration changed during startup")
	}

	// 正在跑的实例先留着。新进程准备失败时它和生效键都保持原样。
	s.mu.Lock()
	if _, starting := s.botStarts[id]; starting {
		s.mu.Unlock()
		return errs.Conflict("bot is already starting, please wait")
	}
	if s.lifeGen == nil {
		s.lifeGen = map[string]uint64{}
	}
	if s.handoff == nil {
		s.handoff = map[string]*bot.Bot{}
	}
	gen := s.lifeGen[id]
	oldBot := s.botInstances[id]
	oldSlot := s.llmSlots[id]
	oldCancel := s.cancelFuncs[id]
	oldClose := s.closeFuncs[id]
	s.handoff[id] = oldBot
	attempt := s.reserveBotStartLocked(ctx, id)
	ctx = attempt.ctx
	defer attempt.cancel()
	published := false
	oldStopped := false
	s.mu.Unlock()

	// A stale startup must never remove a newer attempt's placeholder.
	rollback := func() { s.rollbackBotStart(id, attempt) }
	defer func() {
		if published {
			return
		}
		rollback()
		s.mu.Lock()
		delete(s.handoff, id)
		if !oldStopped && s.lifeGen[id] == gen && oldBot != nil && s.botInstances[id] == nil {
			s.botInstances[id] = oldBot
		}
		if oldSlot != nil {
			s.llmSlots[id] = oldSlot
		} else if s.llmSlots[id] != oldSlot {
			delete(s.llmSlots, id)
		}
		s.mu.Unlock()
	}()
	if testFailStart != nil {
		if err := testFailStart(id); err != nil {
			return err
		}
	}

	syncCtx := context.Background()
	builder := config.NewBuilder(s.store, s.logger)
	// 可观测性：没有有效单价的模型既不计费也不限额（成本墙静默空转）。
	if missing := builder.ModelsWithoutPrice(); len(missing) > 0 {
		s.logger.Warnw("bot_service: models without price are NOT counted against the money budget",
			"bot_id", id, "models", missing)
	}
	mainID, lightID, fromDesired := prepared.mainID, prepared.lightID, prepared.fromDesired
	useVision := prepared.visionID
	bundle := prepared.bundle
	slot := bot.NewLLMSlot(nil)

	// 创建共享 Token 配额状态 + 包裹 Provider
	// - TokenQuotaState 由 pipeline 中间件和 QuotaRecordingProvider 共享
	// - QuotaRecordingProvider 拦截所有 LLM 调用（subagent、workflow、memory 等）
	//   通过 context 中的 dimension 自动记账配额
	// - StatsRecordingProvider 拦截所有 LLM 调用，自动记录到 stats_usage_daily
	//   feature 从 context 读取（WithStatsFeature），pipeline stages 通过
	//   WithStatsSkip 跳过以避免双重计数
	quotaState := pipeline.NewTokenQuotaState().WithStatsRecorder(s.statsRecorder)
	// 从 stats_usage_daily 恢复本月已用 token，防止重启后计数器归零绕过限额
	if err := quotaState.RestoreFromStats(syncCtx, s.db, id); err != nil {
		s.logger.Warnw("bot_service: failed to restore quota counters from stats", "bot_id", id, "err", err)
	}
	quotaRecorder := llm.QuotaUsageRecorder(quotaState.AddUsage)

	// 创建共享金钱额度状态 + 包裹 Provider（token↔金钱换算 + 四堵墙拦截）
	// - CostQuotaState 由 CostRecordingProvider 记账（与 token quota 同理，覆盖所有入口）
	// - 拦截强制在 provider 层，故 cron / heartbeat / dreaming 等非用户路径也受约束
	// - CostQuotaMiddleware 仅给用户路径把耗尽转为「友好提示回复」
	costCfg, _ := pipeline.ParseCostQuotaConfig(def.CostQuota)
	sysCostReader := func() (pipeline.SystemCostQuotaConfig, bool) {
		return pipeline.SystemCostQuotaFromStore(s.store)
	}
	// 共享 state：全局维度跨 bot 累加；周期实时读 system.cost_quota.period，改完即时生效。
	costState := s.costQuotaState(sysCostReader)
	// 恢复本周期已花费，防止重启绕过限额。
	// 全局维度（system / feature:F）仅首次启动恢复一次（内部 once 幂等）——
	// 否则每个 bot 启动各恢复一次会把全局花费累加 N 遍。
	if err := costState.RestoreGlobalFromStats(syncCtx, s.db, builder.PriceResolver()); err != nil {
		s.logger.Warnw("bot_service: failed to restore global cost counters from stats", "bot_id", id, "err", err)
	}
	if err := costState.RestoreBotFromStats(syncCtx, s.db, builder.PriceResolver(), id); err != nil {
		s.logger.Warnw("bot_service: failed to restore bot cost counters from stats", "bot_id", id, "err", err)
	}
	// 镜像 bot 成本额度到 config store，使运行时更新（经 UpdateDefinition + SyncBotCostQuota）
	// 无需重启 bot 即生效：resolver 通过 WithBotReader 实时读取，与 system 成本额度同通道。
	if err := s.store.Set(syncCtx, config.BotCostQuotaKey(id), def.CostQuota); err != nil {
		s.logger.Warnw("bot_service: failed to mirror bot cost quota to store", "bot_id", id, "err", err)
	}
	costResolver := pipeline.NewCostQuotaResolver(costCfg, sysCostReader).WithBotReader(func() (pipeline.CostQuotaConfig, bool) {
		raw, ok := s.store.Get(config.BotCostQuotaKey(id))
		if !ok || raw == "" {
			return pipeline.CostQuotaConfig{}, false
		}
		return pipeline.ParseCostQuotaConfig(raw)
	})
	costRecorder := func(botID, feature string, cost float64) { costState.RecordCost(botID, feature, cost) }
	costPreCheck := func(botID, feature string) *llm.CostQuotaExceededError {
		ce := costState.CheckWalls(costResolver, botID, feature)
		if ce != nil {
			// 可观测性：拦截发生在 provider 层，覆盖 cron / heartbeat / dreaming 等
			// 非用户路径——这些路径没有 middleware 兜底打点，若不在此记录，
			// 「功能突然不干活了」将完全无日志可查。
			s.logger.Infow("cost quota blocked LLM call",
				"bot_id", botID,
				"feature", feature,
				"dimension", ce.Dimension,
				"wall_feature", ce.Feature,
				"current", ce.Current,
				"limit", ce.Limit,
				"period", ce.Period)
		}
		return ce
	}
	costPriceFor := builder.PriceResolver()
	wrapCost := func(p llm.Provider) llm.Provider {
		return llm.NewCostRecordingProvider(p, id, costPriceFor, costPreCheck, costRecorder)
	}

	wrapProvider := func(p llm.Provider) llm.Provider {
		if p == nil {
			return nil
		}
		return llm.NewStatsRecordingProvider(
			llm.NewQuotaRecordingProvider(wrapCost(p), quotaRecorder),
			s.statsRecorder, id,
		)
	}
	slot.SetDecorate(func(raw *bot.LLMSnapshot) *bot.LLMSnapshot {
		if raw == nil {
			return nil
		}
		out := *raw
		out.Main = wrapProvider(out.Main)
		out.Light = wrapProvider(out.Light)
		out.Vision = wrapProvider(out.Vision)
		return &out
	})
	slot.PublishRaw(bot.SnapshotFromBundle(bundle))
	// 跟随层在统计外面：热切换改掉的模型、温度和输出上限会被用量记录看到。
	bundle = bot.FollowBundle(slot, bundle)

	// 创建 LLM Stage
	mainModel := &llm.Model{ID: def.LLMMain, Temperature: bundle.MainDef.Temperature}
	if def.Model != "" {
		mainModel.DisplayName = def.Model
	}

	// 温度跟随「主模型」本身（ModelDef.Temperature），由 provider 模型配置页按每模型设置。
	// 不采用 bot 级 temperature（bot_definitions.temperature），遵循「配置跟模型走，不跟 bot 走」：
	// 例如主模型 GLM 无视觉能力、外挂 Grok 当视觉模型时，视觉调用的温度走 Grok 自己的配置。
	// ModelDef.Temperature 经 fillModelDefaults 保证非空（缺省 0.7）。
	temp := bundle.MainDef.Temperature
	// max_tokens 跟随「主模型」本身（ModelDef.MaxTokens），由 provider 模型配置页按每模型设置。
	// 不采用 bot 级 max_tokens（bot_definitions.max_tokens），遵循「配置跟模型走，不跟 bot 走」：
	// 例如主模型 GLM 无视觉能力、外挂 Grok 当视觉模型时，视觉调用走 Grok 自己的 MaxTokens。
	mainMaxTok := bundle.MainDef.MaxTokens
	var maxTok *int
	if mainMaxTok > 0 {
		mt := mainMaxTok
		maxTok = &mt
	}

	// 重复抑制（GLM-5.x 官方推荐）：缺省（DB 未设/迁移未回填）时回退到 0.1/0.05，
	// 根治 agent 长工具链下反复输出相同 token 的退化（日志曾见单日 6 万次
	// repetition collapse）。对所有 OpenAI 兼容提供商通用安全。
	freqPen := def.FrequencyPenalty
	if freqPen <= 0 {
		freqPen = 0.1
	}
	presPen := def.PresencePenalty
	if presPen <= 0 {
		presPen = 0.05
	}

	// MessageBuilder：从 Message.Metadata["chat_history"] 加载历史上下文
	buildMessages := func(ctx context.Context, msg core.Message) []llm.Message {
		// 历史（含上下文检查点生成的摘要条目，见 context_checkpoint.go）。
		// 与 compact_context 的边界映射共用 chatHistoryToLLM，保证逐条对齐。
		messages, _ := chatHistoryToLLM(historyFromMetadata(msg))
		// 心跳等触发源：Text 故意留空（防 L0 污染），真正内容在 InjectContext。
		// 必须 fallback 到它，否则会拼出空 user message → GLM 400 拒收，心跳静默失败。
		content := msg.Text
		if content == "" && msg.InjectContext != "" {
			content = msg.InjectContext
		}
		// 引用回复（如 Telegram 引用上一条消息）：把被引用内容作为引用块前缀，
		// 让模型看到被引用的上文（否则模型只能看到「这句话」，语境断层）。
		if q := buildQuoteBlock(msg.Metadata); q != "" {
			content = q + "\n\n" + content
			if s.logger != nil {
				s.logger.Infow("quoted reply text included in prompt",
					"trace_id", msg.TraceID, "bot_id", msg.BotID, "channel", msg.Channel,
					"reply_to_message_id", msg.Metadata["reply_to_message_id"],
					"quote_len", len([]rune(q)))
			}
		}
		// 主模型支持多模态时，把入站附件（image/audio/video）作为多模态 part 直送主模型，
		// 让模型真正「看到」用户发来的图片等（修复此前 MultimodalStage 未装配、图片静默丢弃的 P1）。
		// 主模型不支持多模态时不附加 part —— 改由已装配的 MultimodalStage 转写为文本，避免 400。
		if mainIsMultimodal(ctx, slot, bundle) {
			if parts := inboundAttachmentsToParts(&msg); len(parts) > 0 {
				imageParts := 0
				for _, p := range parts {
					if _, ok := p.(llm.ImagePart); ok {
						imageParts++
					}
				}
				if s.logger != nil {
					s.logger.Infow("主模型：多模态附件已直送",
						"trace_id", msg.TraceID, "bot_id", msg.BotID, "channel", msg.Channel,
						"parts", len(parts), "image_parts", imageParts)
				}
				userParts := []llm.MessagePart{llm.TextPart{Text: content}}
				userParts = append(userParts, parts...)
				messages = append(messages, llm.Message{Role: llm.MessageRoleUser, Content: userParts})
				return messages
			}
		}
		messages = append(messages, llm.UserMessage(content))
		return messages
	}
	messageBuilder := func(msg core.Message) []llm.Message {
		return buildMessages(context.Background(), msg)
	}

	// 创建 Prompt Registry + Tool Manager
	promptReg := prompt.NewRegistry()
	// Honesty rules are registered as their own section. ToolManager's
	// SetRulesSection is a single slot already occupied by mcp_rules, and
	// registering through it would silently unregister that section.
	promptReg.Register(prompt.Section{
		Name:    "agent_honesty_rules",
		Order:   306,
		Enabled: true,
		Content: `# Honesty About Actions (non-negotiable)

- Your own previous messages are NOT evidence. Only runtime tool results and the system-generated execution records count as proof that something actually ran.
- Never state that an action was completed (changed a file, ran a build or test, generated code, committed, pushed, deployed) unless THIS TURN has a matching successful tool result. If it happened in an earlier turn, say so explicitly instead of implying you just did it.
- If you did not run the action, say plainly that it was not executed and offer to do it. A plausible-sounding status report is worse than an honest "not done".
- Never present a plan, an intention, or an assumption as a finished result.
- Some tools may be missing from your tool list because this bot has not been granted permission for them. If you need one, tell the user to enable it in the bot's tool permission settings. Do NOT bypass a disabled tool by calling its underlying CLI, HTTP endpoint, or helper script through exec/shell — that defeats the permission boundary. Report the missing capability instead.`,
	})
	toolMgr := agenttools.NewToolManager(promptReg, s.store, s.logger)
	// 不生成「工具描述」段落（tool_<name>_desc）：描述已随工具 schema 发给模型，
	// 再渲染进 system prompt 只是逐字重复。system prompt 只放 ToolDef.PromptSection
	// 中真正的使用指引（见 newMainPromptStage）。
	toolMgr.EnableAutoDescribe(false)
	// judge 人格在 bot 创建后才可用（SoulLoader 由 bot.New 装配），先占位，创建后回填。
	var botRef atomic.Pointer[bot.Bot]

	// 接入 bot 维度的工具权限控制（按 platform + userID 过滤）。
	// 设置后取代 legacy ToolPolicyProvider，所有工具解析都走权限表裁决。
	if s.permSvc != nil {
		toolMgr.SetAccessEvaluator(s.permSvc.NewEvaluator())
	}

	// 注册通用工具（web_fetch, calculate, now, web_search 等）
	// 注意：shell 命令执行与文件列举工具（sandbox_exec / sandbox_read_file 等）
	// 由 sandbox 包通过 BotWorkspaceManager 在 Bot 构造时统一注册，这里不再注册。
	if err := tools.RegisterTools(toolMgr, tools.Config{
		TimezoneResolver: builder.GetBotTimezone,
	}); err != nil {
		rollback()
		return errs.Wrap(err, "bot_service: register tools")
	}

	// 注册记忆工具（SQLite 持久化，记忆可跨重启累积）
	//
	// memWindow：动态上下文窗口，记忆块字符上限由 Window.MemoryBudget()*3 派生
	// （随模型上下文窗口自适应），与 context.go / snapshot.renderBlock 口径一致。
	// memCompactor：到达字符预算时对该 scope 做语义合并、归档来源（压缩后入库），
	// 取代简单的截断。repo 通过 SetRepository 注入，打破构造循环依赖。
	// 记忆窗口参数从配置模块读取（memorywindow.*），不再硬编码于
	// agent/memory/window.go 的 DefaultWindowConfig()；用户可在前端「系统配置」页调整。
	// 其中「上下文窗口上限」与「输出预留」跟随主模型（而非全局写死的 GLM 值）：
	// 不同模型上下文窗口/最大输出不同（如 GLM-5.2=1M/128K，小模型远小），全局写死
	// 会让非 GLM 模型算错预算。模型未配置 contextLength / maxTokens 时回退全局默认值。
	mw := builder.GetMemoryWindowConfig()
	ctxTokens := mw.MaxContextTokens
	if bundle.MainDef.ContextLength > 0 {
		ctxTokens = bundle.MainDef.ContextLength
	}
	outReserve := mw.OutputReserve
	if bundle.MainDef.MaxTokens > 0 {
		outReserve = bundle.MainDef.MaxTokens
	}
	memWindow := memory.NewWindow(memory.WindowConfig{
		MaxContextTokens:  ctxTokens,
		ReservedTokens:    mw.ReservedTokens,
		OutputReserve:     outReserve,
		MemoryBudgetRatio: mw.BudgetRatio,
		MaxMemoryTokens:   mw.MaxMemoryTokens,
		CompressThreshold: mw.CompressThreshold,
	})
	memWindow.SetConfigSource(func() memory.WindowConfig {
		live := config.NewBuilder(s.store, s.logger).GetMemoryWindowConfig()
		return memory.WindowConfig{
			MaxContextTokens:  live.MaxContextTokens,
			ReservedTokens:    live.ReservedTokens,
			OutputReserve:     live.OutputReserve,
			MemoryBudgetRatio: live.BudgetRatio,
			MaxMemoryTokens:   live.MaxMemoryTokens,
			CompressThreshold: live.CompressThreshold,
		}
	})
	memWindow.SetTurnLimits(func(ctx context.Context) (int, int) {
		return liveMainLimits(ctx, slot, bundle.MainDef)
	})
	// 内部 LLM 调用（判定 / 压缩摘要 / 记忆去重 / 画像 / 梦境 / 自愈 / 视觉）的
	// per-purpose reasoning_effort 与输出封顶策略：GLM-5.3 不传 reasoning_effort 时按 max 推理，
	// 输出上限又跟随模型 128000，这些调用此前推理不受限（09-26 memory_dedup 32 次产出 242K token）。
	internalPol := newBotInternalPolicy(s.store, s.logger, id, def.ReasoningEffort, bundle)
	internalPol.SetModelAllows(func(model string) bool {
		snap := slot.Current()
		if snap == nil {
			return false
		}
		for _, d := range []config.ModelDef{snap.MainDef, snap.LightDef, snap.VisionDef} {
			if d.Model == model && d.Reasoning {
				return true
			}
		}
		return false
	})
	internalPol.SetBotModel(func() string {
		if snap := slot.Current(); snap != nil && snap.MainDef.Model != "" {
			return snap.MainDef.Model
		}
		return bundle.MainDef.Model
	})
	memCompactor := storage.NewSQLiteCompactor(storage.SQLiteCompactorConfig{
		Provider: bundle.Main,
		Model:    &llm.Model{ID: bundle.MainDef.Model},
		// 聚类合并输出上限跟随主模型配置（此前不发 max_tokens）。
		MaxTokens:              bundle.MainDef.MaxTokens,
		Policy:                 internalPol,
		NeighbourTopK:          s.storeInt(config.KeyMemoryDedupNeighbourK, storage.DefaultDedupNeighbourTopK),
		NeighbourMinSimilarity: s.storeFloat(config.KeyMemoryDedupMinSimilarity, storage.DefaultDedupMinSimilarity),
		MaxSeedsPerRun:         s.storeInt(config.KeyMemoryDedupMaxSeeds, storage.DefaultDedupMaxSeeds),
	}, s.logger)
	memRepo := storage.NewSQLiteRepository(s.db, storage.SQLiteRepositoryConfig{
		BotID:              id,
		Window:             memWindow,
		Compactor:          memCompactor,
		DedupTriggerNew:    s.storeInt(config.KeyMemoryDedupTriggerNew, storage.DefaultDedupTriggerNew),
		DedupCooldown:      time.Duration(s.storeInt(config.KeyMemoryDedupCooldownMin, int(storage.DefaultDedupCooldown/time.Minute))) * time.Minute,
		MaxEntriesPerScope: s.storeInt(config.KeyMemoryMaxEntriesPerScope, storage.DefaultMaxEntriesPerScope),
		Logger:             s.logger,
	})
	memCompactor.SetRepository(memRepo)
	memRepo.StartVecBackfill(s.logger)
	memCfg := memory.DefaultToolConfig(memRepo)
	// 开启跨平台记忆镜像：channel 作用域的记忆会额外写入 bot 全局作用域，
	// 使任意频道的会话都能在召回时看到其他平台的活动（如 web 频道上的「苦力活」）。
	memCfg.BotID = id
	// 按需深度召回只在模型调用 memory search（空 query 或 deep）时跑，
	// 不接入回复前的自动注入。
	memCfg.Recall = memory.DeepRecallConfig{
		Provider:       bundle.Main,
		Model:          &llm.Model{ID: bundle.MainDef.Model},
		Policy:         internalPol,
		ModelMaxTokens: bundle.MainDef.MaxTokens,
	}
	if idx := memRepo.Vec(); idx != nil {
		memCfg.Recall.Vec = idx
	}
	if err := memory.RegisterTools(toolMgr, memCfg); err != nil {
		s.logger.Warnw("failed to register memory tools", "err", err)
	}

	if s.outreachRepo != nil {
		if err := outreach.RegisterTools(toolMgr, outreach.ToolConfig{
			Repo:     s.outreachRepo,
			BotID:    id,
			Location: builder.GetBotTimezoneLocation(id),
		}); err != nil {
			s.logger.Warnw("failed to register remind tool", "err", err)
		}
	}

	// 注册工作流工具
	wfMgr, wfSaMgr := workflow.Setup(workflow.WireConfig{
		Provider:       bundle.Main,
		Model:          bundle.MainDef.Model,
		DB:             s.db,
		Logger:         s.logger,
		TracerProvider: s.tp,
		Store:          s.store,
		ModelDef:       &bundle.MainDef,
		BindLiveModel: func(ctx context.Context) (context.Context, string, int) {
			snap := bot.LLMSnapshotFrom(ctx)
			if snap == nil {
				snap = slot.Current()
				if snap != nil {
					ctx = bot.WithLLMSnapshot(ctx, snap)
				}
			}
			if snap == nil {
				return ctx, "", 0
			}
			return ctx, snap.MainDef.Model, snap.MainDef.MaxTokens
		},
		InternalPolicy: internalPol,
		EventBus:       s.eventBus,
		CompactionLimits: func(ctx context.Context) (int, int) {
			return liveMainLimits(ctx, slot, bundle.MainDef)
		},
		SummaryTarget: func(ctx context.Context) *llm.CompactionSummaryTarget {
			return workflowSummaryTarget(ctx, slot, bundle)
		},
		// 让工作流内部 SubAgent（需求分析/节点执行/审查）继承本 bot 的工作空间工具
		// （exec/读/写/列目录等），使其能像主 Agent 的 SubAgent 一样操作仓库——
		// 例如「审查并修复代码」类目标模式可真正读取源码、运行 go build/vet、落地修改。
		// 经 scope 自动排除 workflow/spawn/记忆工具，不会套娃。
		ToolMgr:   toolMgr,
		ToolBotID: id,
		SkillCatalog: func() []workflow.WorkflowSkillSummary {
			mgr, ok := s.RunningSkillManager(id)
			if !ok || mgr == nil {
				return nil
			}
			names := mgr.EnabledNames()
			out := make([]workflow.WorkflowSkillSummary, 0, len(names))
			for _, name := range names {
				sk, exists := mgr.Get(name)
				if !exists || sk == nil || !sk.Enabled {
					continue
				}
				out = append(out, workflow.WorkflowSkillSummary{
					Name:          sk.Name,
					Description:   sk.Description,
					PlanningNotes: sk.PlanningNotes(),
				})
			}
			return out
		},
		SkillVerification: func(names []string) map[string]string {
			if len(names) == 0 {
				return nil
			}
			mgr, ok := s.RunningSkillManager(id)
			if !ok || mgr == nil {
				return nil
			}
			var checks map[string]string
			for _, name := range names {
				sk, exists := mgr.Get(name)
				if !exists || sk == nil || !sk.Enabled {
					continue
				}
				if v := sk.VerificationChecks(); v != "" {
					if checks == nil {
						checks = make(map[string]string)
					}
					checks[sk.Name] = v
				}
			}
			return checks
		},
	})
	if err := workflow.RegisterTools(toolMgr, wfMgr); err != nil {
		s.logger.Warnw("failed to register workflow tools", "err", err)
	}

	// Wire the callback now, but publish with the ready bot under the startup
	// token. A stopped startup must not replace a newer workflow engine.
	wfMgr.SetOnWorkflowCompleted(s.onWorkflowCompleted)

	// 注册 SubAgent 工具
	// 将当前模型的 MaxTokens 作为默认输出上限注入，避免 SubAgent 写死 4096：
	// 调用方未显式 WithMaxTokens 时，自动跟随模型配置（如 glm-5.2=128K）。
	// 温度 / TopP 同样跟随主模型（ModelDef），不归 bot/全局管。
	saOpts := []subagent.Option{
		subagent.WithMaxTokens(bundle.MainDef.MaxTokens),
		subagent.WithTemperature(*bundle.MainDef.Temperature),
		// 重复抑制（GLM-5.x 推荐）：让 workflow 子代理与主 Agent 一致地抑制退化自旋。
		subagent.WithFrequencyPenalty(freqPen),
		subagent.WithPresencePenalty(presPen),
		// 子 Agent 上下文压缩预算由配置模块（compaction.*）驱动，集中可配、前端可改。
		subagent.WithCompactor(func() *llm.Compactor {
			ctxLen, maxOut := liveMainLimits(context.Background(), slot, bundle.MainDef)
			c := llm.NewCompactor(*compactionConfigFromConfig(builder.GetCompactionConfig(), ctxLen, maxOut))
			c.SetInternalPolicy(internalPol)
			c.SetConfigSource(func() llm.CompactionConfig {
				liveLen, liveMax := liveMainLimits(context.Background(), slot, bundle.MainDef)
				return *compactionConfigFromConfig(config.NewBuilder(s.store, s.logger).GetCompactionConfig(), liveLen, liveMax)
			})
			c.SetLimitSource(func(ctx context.Context) (int, int) {
				return liveMainLimits(ctx, slot, bundle.MainDef)
			})
			return c
		}()),
	}
	if bundle.MainDef.TopP != nil {
		saOpts = append(saOpts, subagent.WithTopP(*bundle.MainDef.TopP))
	}
	saMgr := subagent.NewSubAgentManager(bundle.Main, bundle.MainDef.Model, saOpts...)
	// 让子 Agent 继承主 Agent 在子 Agent 场景可用的工具（exec/读/写/列目录等），
	// 使其能像主 Agent 一样操作工作空间。spawn 工具由 scope 排除防套娃。
	// 这里只给 BotID：spawn 执行时 LLMStage 已把父回合的会话上下文（平台 / 用户 / 会话）
	// 注入 ctx，子代理按父回合身份评估权限并与父回合工具取交集（subagent.resolveToolsWith）。
	// 只带 BotID 会落进「空平台 → 敏感工具默认禁止」，子代理拿不到 exec/浏览器/web/文件。
	saMgr.SetToolResolver(toolMgr, agenttools.ToolSessionContext{BotID: id})
	// 子 Agent 重任务（读大量文件 + 多轮模型推理）常超过默认 120s：放宽到 10 分钟，
	// 避免 context deadline exceeded（日志曾见单次 LLM 调用 ~108s 被 120s 上限杀掉）。
	saMgr.SetDelegateTimeout(10 * time.Minute)
	// 提高子 Agent 并发上限：默认对齐单次 spawn 任务上限（5），避免一次派多任务时
	// 被默认 2 的信号量限流成"分批"。可通过全局配置 subagent.max_concurrency 覆盖。
	saMgr.SetMaxConcurrency(s.store.GetInt("subagent.max_concurrency", subagent.DefaultMaxConcurrency))
	// 默认开启 subagent 上下文压缩：每步前检测 token 溢出并 LLM 摘要旧消息，
	// 根治「context 爆炸 → 卡死看门狗养到 30min 硬上限仍无法收敛」的失控流
	//（如工作流子 Agent 审查超大目录）。压缩失败时自动降级为 prune-only，安全。
	saMgr.SetAutoCompact(true)
	if err := subagent.RegisterTools(toolMgr, saMgr); err != nil {
		s.logger.Warnw("failed to register subagent tools", "err", err)
	}

	// 注册子代理与工作流引擎清理回调，Bot 停止或启动失败回滚时释放监听器、goroutine 和 LLM 连接
	wfCleanup := func() {
		wfMgr.Close()
		wfSaMgr.CloseAll()
		saMgr.CloseAll()
	}
	defer func() {
		if !published {
			wfCleanup()
		}
	}()

	// 计算 per-bot 工具调用步数预算（soft/hard）。DB 中为 0 时回退全局默认。
	// 该值后续同时用于 LLMStage 装配与 AgentConfig.MaxSteps，保证两处一致。
	softSteps, hardSteps := effectiveStepBudgets(def)

	// 回复控制门控（per-bot opt-in）：仅对显式开启的 bot 生效。
	requireReplyControl := builder.Store().GetBool(config.BotReplyControlKey(id), false)
	if requireReplyControl {
		s.logger.Infow("reply control gate enabled", "bot_id", id)
	}

	// 延迟加载工具（defer_loading）：MCP 等"多工具"类工具初始仅暴露名称 +
	// 描述，完整 input schema 经注入的 tool_search 工具或「模型直接引用」按需
	// 加载，节省 token 并减少工具选择错误。按会话隔离（DeferralStore），
	// 同一会话内跨轮持久可用，且不与其它并发会话串扰。
	deferralStore := llm.NewDeferralStore(true).SetLogger(s.logger)

	var lightMaxTok *int
	var lightSamplingTemp, lightTopP *float64
	var lightCtxLen int
	if bundle.Light != nil {
		lightSamplingTemp = bundle.LightDef.Temperature
		lightTopP = bundle.LightDef.TopP
		lightCtxLen = bundle.LightDef.ContextLength
		if bundle.LightDef.MaxTokens > 0 {
			lmt := bundle.LightDef.MaxTokens
			lightMaxTok = &lmt
		}
	}

	llmStage := stages.NewLLMStage(
		"llm",
		bundle.Main,
		stages.LLMConfig{
			SystemPrompt:          "", // 由 PromptStage（Order=97）组装后经 Envelope KV "system.prompt" 注入
			Model:                 mainModel,
			LightProvider:         bundle.Light,
			LightModel:            lightModelFor(bundle),
			LightParamsConfigured: bundle.Light != nil && lightModelFor(bundle) != nil,
			LightTemperature:      lightSamplingTemp,
			LightTopP:             lightTopP,
			LightMaxTokens:        lightMaxTok,
			LightContextLength:    lightCtxLen,
			Temperature:           temp,
			TopP:                  bundle.MainDef.TopP,
			FrequencyPenalty:      &freqPen,
			PresencePenalty:       &presPen,
			MaxTokens:             maxTok,
			ContextLength:         bundle.MainDef.ContextLength,
			ReasoningEffort:       def.ReasoningEffort,
			HeartbeatReasoningEffort: func() string {
				if s.store == nil {
					return ""
				}
				return config.NewBuilder(s.store, s.logger).GetBotReasoning(id)["heartbeat"]
			},
			InternalPolicy:    internalPol,
			MessageBuilder:    messageBuilder,
			MessageBuilderCtx: buildMessages,
			// L1 runs before chat history is attached, so the "task in progress"
			// decision has to be made here (see api.TaskInProgress).
			ForceFullTier: TaskInProgress,
			ToolResolver:  toolMgr,
			// 回复控制门控（per-bot opt-in）：仅对显式开启的 bot 生效，
			// 治理「模型决定不互动却把独白当回复发出」。默认关闭。
			RequireReplyControl: requireReplyControl,
			// 动态步数预算：常规任务在 soft 内自然收尾；复杂任务（如大规模
			// 代码修复）在持续产生新工具调用时自动延长至 hard 安全网，
			// 陷入重复循环则提前停止。详见 llm.loopController。
			MaxSteps:        softSteps,
			HardMaxSteps:    hardSteps,
			StreamPublisher: s.eventBus,
			UsageRecorder:   s.statsRecorder, // 统一记账到 stats
			ReductionConfig: llm.DefaultReductionConfigPtr(),
			// 墙钟硬上限（仅当上游处理 ctx 无 deadline 时生效）：默认 0 = 不启用，
			// 编排尽力跑完不腰斩。仅当运维显式设 agent.hard_timeout（秒）>0 时才
			// 兜底后台渠道（如 Misskey）因工具/LLM 流假活不返回而永久挂起。
			HardTimeout:  effectiveLLMHardTimeout(s.store),
			ToolDeferral: deferralStore,
			// 主链路对话历史自动压缩：修复「长会话退化成混乱调用、任务做不完」根因
			// （此前只有 subagent 接了压缩钩子，主 bot 漏接）。超阈值时 LLM 生成
			// 结构化摘要替代旧消息，按会话隔离、跨轮持久。
			// 压缩预算由配置模块（compaction.*）驱动，集中可配、前端可改。
			Compaction: func() *llm.CompactionConfig {
				liveLen, liveMax := liveMainLimits(context.Background(), slot, bundle.MainDef)
				return compactionConfigFromConfig(builder.GetCompactionConfig(), liveLen, liveMax)
			}(),
			// 自主上下文压缩工具 compact_context：bot 可自行把旧上下文折叠为摘要。
			// 有持久化历史的会话（web / telegram / 工作流续跑）写检查点，后续轮次
			// 加载「摘要 + 边界后的消息」；原始 chat_messages 不删除（可回滚）。
			SelfCompact: s.selfCompactConfig(bundle, def.ReasoningEffort),
		},
		s.tp,
		s.logger,
	)
	llmStage.SetCompactionSource(func() *llm.CompactionConfig {
		liveLen, liveMax := liveMainLimits(context.Background(), slot, bundle.MainDef)
		return compactionConfigFromConfig(config.NewBuilder(s.store, s.logger).GetCompactionConfig(), liveLen, liveMax)
	})
	llmStage.SetCompactionLimits(func(ctx context.Context) (int, int) {
		return liveMainLimits(ctx, slot, bundle.MainDef)
	})
	llmStage.SetHardTimeoutSource(func() time.Duration {
		return effectiveLLMHardTimeout(s.store)
	})

	// HITL 续跑锚点存储：默认接入主库（自动迁移 deferred_approvals 表）。
	// 为 nil 时不持久化（仅记日志），不影响默认路径（默认无 ApprovalHandler）。
	if hitlStore, herr := s.HITLStore(); herr != nil {
		s.logger.Warnw("hitl: init deferred approval store failed", "err", herr)
	} else {
		llmStage.SetDeferredApprovalStore(hitlStore)
	}

	// 用安全中间件包装 LLMStage：
	//   执行顺序（从外到内）：Token 配额(月) → 循环检测 → Token 预算 → LLMStage
	//   TokenQuotaMiddlewareWithState 使用共享的 quotaState，使嵌套 LLM 调用
	//   （subagent、workflow、memory）也能通过 QuotaRecordingProvider 自动记账。
	quotaResolver := pipeline.NewQuotaResolver(s.store)
	// userMessageEventWriter 把摄取到的入站用户消息并行写入持久化事件流
	// （user_message_events 表），使 dreaming 回灌消费事件流而非扫描 chat_messages。
	umeWriter := &userMessageEventWriter{db: s.db}
	// 防偷懒两级级联：一级正则高召回召回，二级 LLM（优先 bundle.Light 便宜快模型）
	// 做语义裁决，把裁判权从僵化词表交还模型。每次召回落库到
	// data/lazy_judgments.jsonl 攒标注语料（旁路、非阻塞）。
	lazyJudgeProvider := bundle.Main
	lazyJudgeModel := bundle.MainDef.Model
	lazyJudgeMaxTokens := bundle.MainDef.MaxTokens
	if bundle.Light != nil {
		lazyJudgeProvider = bundle.Light
		lazyJudgeModel = bundle.LightDef.Model
		lazyJudgeMaxTokens = bundle.LightDef.MaxTokens
	}
	lazyCfg := pipeline.NewLazyResponseConfig()
	lazyCfg.Judge = NewLazyLLMJudge(lazyJudgeProvider, lazyJudgeModel, lazyJudgeMaxTokens, internalPol)
	lazyCfg.Sink = pipeline.NewFileLazyJudgeSink("data/lazy_judgments.jsonl")
	// Reconstruct the previous turn's shell commands from persisted tool_calls
	// so claim reconciliation can accept a truthful reference to earlier work.
	lazyCfg.PriorCommands = func(env *core.Envelope) []string {
		if env == nil {
			return nil
		}
		return LastTurnExecutionCommands(env.Message)
	}

	wrappedLLM := pipeline.WithMiddleware(llmStage,
		// 捕获 LLM 回复为 L0 工作记忆笔记（category=exchange），供 dreaming 巩固。
		// 必须放在最外层：在 LLMStage 产生 ActionReply 之后才补 ActionNote。
		// 同时把用户入站原文并行写入事件流（writer 非 nil 时）。
		stages.NoteCaptureMiddleware("exchange", umeWriter),
		pipeline.VerificationGateMiddleware(pipeline.NewVerificationGateConfig()),
		pipeline.TokenQuotaMiddlewareWithState(quotaResolver, quotaState, s.tp, s.logger),
		// 金钱额度：拦截本身在 CostRecordingProvider（provider 层，覆盖所有入口）。
		// 此处仅把用户路径的耗尽错误转为友好提示回复，不致命。
		pipeline.CostQuotaMiddlewareWithState(costResolver, costState, s.tp, s.logger),
		// 不豁免任何工具：workflow 的 task 已改为「提交即阻塞」，一次调用就等到终态，
		// 因此**重复调用 task 属于真异常**（每次都会新建一个工作流），必须保留循环检测守卫。
		// 历史上豁免的task_status 轮询工具已随阻塞化移除。
		pipeline.LoopDetectionMiddleware(pipeline.NewLoopDetectionConfig()),
		pipeline.LazyResponseMiddleware(lazyCfg),
		pipeline.TokenBudgetMiddlewareWithState(pipeline.NewTokenBudgetConfig().WithStatsRecorder(s.statsRecorder), s.tokenBudget),
	)

	// 创建共享 SelfIDSet——Ingress 和 Engagement 两层防线引用同一份数据。
	// Channel 在 Start 时通过 RegisterSelfUserID 注册自身 ID，
	// 两层防线同时生效，无需时序协调。
	selfIDSet := inbound.NewSelfIDSet()

	// 创建 Engagement Stage（主动参与）
	engCfg := builder.GetEngagementConfig()
	var engagementStage *engagement.EngagementStage
	var burstBuf *engagement.BurstBuffer
	var outreachBreaker *engagement.OutreachBreaker
	if engCfg.Enabled {
		// 构建 LLM Judge（Tier 2 快判）
		var judge engagement.LLMJudge
		if engCfg.LLMJudgeEnabled {
			// 优先使用 Light LLM 做快判（更便宜、更快）
			judgeProvider := bundle.Main
			modelID := bundle.MainDef.Model
			judgeMaxTokens := bundle.MainDef.MaxTokens
			if bundle.Light != nil {
				judgeProvider = bundle.Light
				modelID = bundle.LightDef.Model
				judgeMaxTokens = bundle.LightDef.MaxTokens
			}
			adapter := newLLMJudgeAdapter(judgeProvider, modelID, judgeMaxTokens, internalPol, llm.PurposeEngagementJudge)

			promptCfg := engagement.PromptConfig{
				BotName: def.Name,
				// 简短人格：SOUL.md（+ system_prompt）截断，每次判定时读取，跟随热重载。
				PersonaFunc: func() string { return judgePersona(botRef.Load(), def.SystemPrompt) },
				Interests:   engCfg.Keywords,
			}

			// 模型标识与落库目标一并注入：前者让判定结果可按模型归因
			// （换模型后是变好还是变坏），后者让判定质量可观测。
			judgeOpts := []engagement.JudgeModelOption{
				engagement.WithJudgeModel(modelID),
			}
			if s.judgeSink != nil {
				judgeOpts = append(judgeOpts, engagement.WithJudgeSink(s.judgeSink))
			}

			if engCfg.EngagementThreshold > 0 {
				judge = engagement.NewScoredSimpleJudge(adapter, promptCfg, judgeOpts...)
			} else {
				judge = engagement.NewSimpleJudge(adapter, promptCfg, judgeOpts...)
			}
		}

		// 构建全部 engagement 组件（policy + gate + rateLimit）
		// 使用共享 SelfIDSet 作为自消息检查器：
		// - selfIDSet.Contains 绑定到 Engagement 的 SelfExclusionRule
		// - 同一个 selfIDSet 也注入到 Ingress（通过 BotParams.SelfIDSet）
		// - Channel 在 Start 时注册的 ID 会同时被两层防线感知
		result := engagement.BuildFromConfigSelfChecker(engCfg, selfIDSet.Contains, judge)
		stageCfg := engagement.BuildStageConfig(engCfg)
		engagementStage = engagement.NewEngagementStage(
			"engagement", result.Policy, stageCfg,
			s.tp, s.logger,
		)
		if result.Gate != nil {
			engagementStage = engagementStage.WithTimingGate(result.Gate)
		}
		outreachBreaker = engagement.NewOutreachBreaker(
			engagement.BuildOutreachBreakerConfig(engCfg),
			s.logger,
		)
		outreachBreaker.SetConfigSource(func() engagement.OutreachBreakerConfig {
			return engagement.BuildOutreachBreakerConfig(config.NewBuilder(s.store, s.logger).GetEngagementConfig())
		})
		engagementStage = engagementStage.WithOutreachBreaker(outreachBreaker)
		if engCfg.BurstIntervalSeconds > 0 {
			burstBuf = engagement.NewBurstBuffer(
				time.Duration(engCfg.BurstIntervalSeconds * float64(time.Second)),
			)
		}

		s.logger.Infow("engagement stage enabled",
			"bot_id", id,
			"profile", engCfg.Profile,
			"reply_probability", engCfg.ReplyProbability,
			"llm_judge", engCfg.LLMJudgeEnabled,
			"threshold", engCfg.EngagementThreshold,
			"auto_adjust_freq", engCfg.AutoAdjustFrequency)
	}

	// 潜水检测 enricher：渠道只读（潜水）时标记 envelope，供 LLMStage 切换为
	// 「观察者模式」——正常思考但只写内部学习笔记、绝不发帖。
	// 必须在 LLMStage（Order=100）之前运行；engagement 在 40，本 enricher 放 45。
	lurkEnricher := stages.NewEnricherStage("lurk-detect", func(ctx context.Context, env *core.Envelope) error {
		if env.IsOutreach() {
			return nil
		}
		platform := ""
		if env.Message.Metadata != nil {
			if ct, ok := env.Message.Metadata["channel_type"]; ok {
				if s, ok := ct.(string); ok {
					platform = s
				}
			}
		}
		if platform == "" {
			platform = env.Message.Source
		}
		if platform != "" && s.permSvc != nil && s.permSvc.IsReadOnly(id, platform) {
			env.Set(core.KVLurkMode, true)
		}
		return nil
	}, s.logger)

	// 被动回复 enricher：仅被动回复（被 @ 才回）。
	// 发言模式三态里，① LLM 调工具主动发帖由 misskey_create_* deny 拦截（outbound.go），
	// ③ 心跳主动发帖由 AllowProactivePost 拦截（outbound.go）；唯独 ② Pipeline 产出
	// ActionReply → Channel.Send 这条路径「不经工具层」，且 OutboundGuard 只能拦 mute
	// （看不到「是否被 @」）。因此路径②必须在 LLMStage 产出 ActionReply 之前做门控——
	// 非真人 @ 的消息一律设 KVSuppressReply，复用 llmroute.go 既有的 replySuppressed 出口。
	// 顺序 46，紧接 lurk-detect(45) / engagement(40) 之后，此时 engagement.proactive 已就绪，
	// 可正确识别「engagement 升级的伪提及」（Mentioned=true 但非真人 @）。
	passiveEnricher := stages.NewEnricherStage("passive-speak", func(ctx context.Context, env *core.Envelope) error {
		if env.IsOutreach() {
			return nil
		}
		platform := ""
		if env.Message.Metadata != nil {
			if ct, ok := env.Message.Metadata["channel_type"]; ok {
				if s, ok := ct.(string); ok {
					platform = s
				}
			}
		}
		if platform == "" {
			platform = env.Message.Source
		}
		if platform == "" || s.permSvc == nil {
			return nil
		}
		if s.permSvc.SpeakMode(id, platform) != toolperm.ModePassive {
			return nil
		}
		// 仅「真人显式 @」才允许被动回复；engagement 升级的伪提及视为非真人 @。
		isHumanMention := env.Message.Mentioned && !isEngagementProactive(env)
		if !isHumanMention {
			env.Set(core.KVSuppressReply, true)
			env.Set(core.KVSuppressReplyReason, core.KVSuppressReasonPassive)
		}
		return nil
	}, s.logger)

	// reaction-ack enricher：Misskey/Telegram 反应通知仅供 LLM 感知，硬抑制出站。
	// 与 passive 不同——不论 SpeakMode 为何，反应事件一律不可被 REPLY_CONTROL send:true 覆盖。
	// Order 47，紧接 passive-speak(46)，保证覆盖/锁定 reason 为 reaction_notification。
	reactionAckEnricher := stages.NewEnricherStage("reaction-ack", func(ctx context.Context, env *core.Envelope) error {
		if env.Message.Metadata == nil {
			return nil
		}
		et, _ := env.Message.Metadata["event_type"].(string)
		ackOnly, _ := env.Message.Metadata["ack_only"].(bool)
		if et == "reaction" || ackOnly {
			env.Set(core.KVSuppressReply, true)
			env.Set(core.KVSuppressReplyReason, core.KVSuppressReasonReaction)
		}
		return nil
	}, s.logger)

	// pure-renote enricher：回复目标为「纯 Renote」（无正文的转推）时硬抑制回复。
	// Misskey 拒绝把文本回复挂到纯 Renote 上（API 返回 CANNOT_REPLY_TO_A_PURE_RENOTE），
	// 属物理不可行，故作为硬权限门：不可被模型 REPLY_CONTROL send:true 覆盖（见 IsHardSuppressReason）。
	// handleNote 已对纯 Renote 打 is_pure_renote 标记，这里据此抑制，避免生成注定失败的回复请求。
	// Order 48，紧接 reaction-ack(47)，在 LLMStage(100) 产出 ActionReply 之前锁定 reason。
	pureRenoteEnricher := stages.NewEnricherStage("pure-renote", pureRenoteEnrichFn, s.logger)

	// inbound-chat-history enricher：让 Telegram 等「非 Web」入站也拥有按会话隔离的
	// 对话历史上下文（此前 chat_history 机制只为 Web 接线，导致 tg 单聊/群聊上下文串不起来）。
	// 做法与 Web（handler_chat.go）对齐：入站时按会话加载最近 N 条写入 metadata["chat_history"]
	// （messageBuilder 会渲染成多轮对话），并异步把当前用户消息落库，供后续轮次作为上下文。
	// 群聊整群共享一条历史：sessionID 取该 chat 对应的会话行数字 ID（external_key =
	// telegram:chat:<chatID>），群里所有人近期消息都进入同一历史，
	// bot 被 @ 时才带着群聊语境回复（决策：整群共享一条历史）。
	// 去重：Web 已在注入前自行写好 chat_history，这里直接跳过，避免重复加载/落库。
	// Order 40，在 lurk(45)/recall(90)/LLM(100) 之前完成历史注入。
	inboundHistoryEnricher := stages.NewEnricherStage("inbound-chat-history", func(ctx context.Context, env *core.Envelope) error {
		// Web 等已自行写好 chat_history 的来源跳过
		if _, ok := env.Message.Metadata["chat_history"]; ok {
			return nil
		}
		// 仅处理有正文的渠道消息（反应/心跳等非文本事件不进历史）
		if strings.TrimSpace(env.Message.Text) == "" {
			return nil
		}
		sid, _, ok := s.inboundSessionID(&env.Message)
		if !ok {
			return nil
		}
		env.Message.Metadata[agenttools.ExtraKeyChatSessionID] = sid
		// 供 web /active?sessionId= 过滤：渠道消息也要能按会话 resume，不能串到别的会话 UI
		s.RememberMessageSession(env.Message.BotID, env.Message.TraceID, sid)
		// 标记本消息的历史由本 enricher 托管，出站 enricher 据此只保存渠道回复
		env.Message.Metadata["__history_managed"] = true

		limit := s.store.GetInt(config.KeyChatContextLimit, 20)
		history, err := s.chatHistory.LoadContextBySession(env.Message.BotID, sid, limit)
		if err != nil {
			s.logger.Warnw("inbound chat history load failed", "err", err, "session", sid)
		} else {
			// 应用 compact_context 检查点：摘要 + 边界后的消息（无检查点时原样返回）。
			history = s.chatHistory.ApplyContextCheckpoint(env.Message.TraceID, env.Message.BotID, sid, history)
			if len(history) > 0 {
				env.Message.Metadata["chat_history"] = history
			}
		}

		// 异步落库当前用户消息（顺序：先加载再保存，避免当前消息进入本轮历史造成重复）
		botID := env.Message.BotID
		userID := sid
		text := env.Message.Text
		traceID := env.Message.TraceID
		go func() {
			if err := s.chatHistory.SaveMessage(botID, userID, "user", text, traceID, sid); err != nil {
				s.logger.Warnw("inbound chat history save user failed", "err", err, "session", sid)
			}
		}()
		return nil
	}, s.logger)

	// outbound-chat-history enricher：把本轮 Bot 的 ActionReply 落库到同一会话，
	// 使下一轮对话历史包含 Bot 的回复。仅在 inbound 托管的历史会话上生效
	// （由 __history_managed 标记，Web 等已自行落库的不重复保存）。
	// Order 850，在 LLM(100) 产出 ActionReply 之后、记忆回写(900) 之前。
	outboundHistoryEnricher := stages.NewEnricherStage("outbound-chat-history", func(ctx context.Context, env *core.Envelope) error {
		if _, ok := env.Message.Metadata["__history_managed"]; !ok {
			return nil
		}
		sid, _ := env.Message.Metadata[agenttools.ExtraKeyChatSessionID].(string)
		if sid == "" {
			return nil
		}
		var replyText string
		for _, action := range env.Actions() {
			if action.Type != core.ActionReply {
				continue
			}
			if t, ok := action.Payload.(string); ok && strings.TrimSpace(t) != "" {
				replyText = t
				break
			}
		}
		if replyText == "" {
			return nil
		}
		// 同时落库本轮工具调用（与 Web 相同的 tool_calls 结构），使 Telegram 轮次可审计
		// （此前只存回复文本，compact_context 等工具的完整参数无从追溯）。
		toolCallsJSON := ""
		if v, ok := env.Get("llm.result"); ok {
			if r, ok := v.(*llm.GenerateResult); ok {
				toolCallsJSON = toolCallsJSONFromResult(r)
			}
		}
		if err := s.chatHistory.UpsertAssistantByTrace(
			env.Message.BotID, sid, replyText, env.Message.TraceID, toolCallsJSON, "", sid, false,
		); err != nil {
			s.logger.Warnw("outbound chat history save assistant failed", "err", err, "session", sid)
		}
		return nil
	}, s.logger)

	// 记忆召回 stage：每轮对话前按 [bot, channel, user] 三 scope 检索长期记忆
	// （含潜水学到的经验），注入 system prompt，让 bot 在真人交互时带「实时经验」。
	// memRepo（函数前面 717 行已创建）即 SQLite 仓储（实现 memory.Retriever），
	// 潜水笔记经 MultiStore 代理写入其中，故这里能直接召回。非 nil 时生效；
	// 检索失败属非致命，内部 WARN 跳过。
	//
	// memWindow：函数前部已创建并注入 memRepo，此处复用于召回 stage。
	// 使记忆块字符上限由 Window.MemoryBudget()*3 派生（随模型上下文窗口自适应），
	// 取代此前硬编码的 2200，与 context.go 使用 window 模块的口径一致。
	// 复合召回：L3 画像 → L1 蒸馏 → memory_entries 原始笔记。高价值源排最前，
	// 确保 Snapshot 字符预算截断时画像/项目事实不被丢弃；按内容去重避免重复计权。
	tieredL1 := storage.NewTieredL1Retriever(s.db, id)
	tieredL3 := storage.NewTieredProfileRetriever(s.db, id)
	mergedRecall := storage.NewMergedRetriever(tieredL3, tieredL1, memRepo)
	// 窗口外补充通道专用检索源：额外包含 L0（原始事件层）。
	//
	// 实测（2026-09-24）：本机 importance 最高的一批记忆（0.800，长期偏好/人设事实）
	// 全是 tier=0，而主检索链路只有 L1/L3/memory_entries，这批条目根本不在候选集里
	// ——MinImportance>=0.7 的 414 条与 Recent(1000) 的 1137 条里都没有它们。
	// L0 未升华、噪音大，因此**不并入主通道**（否则碎碎念会灌进 prompt），
	// 只给补充通道用：该通道默认关闭，且只取 importance 达标 + 与当前话题相关的
	// 少数几条，并受单条长度封顶约束。
	//
	// 长期方案不在召回侧：L0 该由 dreaming 升华成 L1，升华后自然走主通道。
	// 这里的 L0 检索器只是升华能力就位前的过渡手段，别在召回侧继续加码。
	tieredL0 := storage.NewTieredL0Retriever(s.db, id)
	mergedBeyond := storage.NewMergedRetriever(tieredL3, tieredL1, tieredL0, memRepo)
	// 相关性召回默认关闭（灰度开关 THINKBOT_MEMORY_RELEVANCE_RECALL）：
	// 主通道每 scope 只取最近 50 条，本机 misskey timeline scope 有 2472 条，
	// 窗口外的历史记忆（含 importance 最高的一批）永远进不了候选集。
	// 开启后由 Snapshot 的相关性通道从更宽窗口补足相关条目。
	recallStage := stages.NewRecallStage("memory-recall", mergedRecall, memWindow, s.logger,
		memory.SnapshotConfig{
			RelevanceRecall:       stages.MemoryRelevanceEnabled(),
			BeyondWindowRetriever: mergedBeyond,
		})

	// 聊天节奏 stage：按「平台 + 会话类型」抑制过度发言。
	// web 平台硬禁用；单聊(private)默认关闭节奏（即时回复）；群聊/频道默认受控。
	// 解析逻辑在 provider 内完成（从 config store 读取按平台配置），保持 stages 包与 api 解耦。
	rhythmProvider := func(platform, chatType string) stages.RhythmPolicy {
		if platform == "web" {
			return stages.RhythmPolicy{Apply: false} // web 永不参与节奏控制
		}
		cfg := s.getBotRhythmConfig(id, platform)
		if cfg == nil || !cfg.Enabled {
			return stages.RhythmPolicy{Apply: false}
		}
		params := selectRhythmParams(cfg, chatType)
		if !params.Enabled {
			return stages.RhythmPolicy{Apply: false}
		}
		// 连续中断需 Interrupt.Enabled 显式开启；关闭时上限传 0（stage 内视为不限），
		// 否则用户在 UI 关掉「连续发言中断」仍会被限制。
		maxConsec := 0
		interruptWindow := 0
		if params.Interrupt.Enabled {
			maxConsec = params.Interrupt.MaxConsecutive
			// 中断计数窗口：优先用 MaxRounds（轮次语义近似秒级窗口不合适），
			// 这里按「限流间隔 × 上限 + 缓冲」推导一个与限流解耦的默认窗口，
			// 保证窗口至少覆盖一轮正常往返，且不随 QuietWait 线性放大沉默。
			interruptWindow = params.Debounce.MaxWait
			if interruptWindow <= 0 {
				interruptWindow = 15
			}
		}
		return stages.RhythmPolicy{
			Apply:           true,
			QuietWait:       params.Debounce.QuietWait,
			SpeakTendency:   params.SpeakTendency,
			MaxConsecutive:  maxConsec,
			InterruptWindow: interruptWindow,
		}
	}
	rhythmStage := stages.NewRhythmStage("chat-rhythm", rhythmProvider, s.logger)

	// 创建心跳子系统（周期性「自主唤醒」，见 docs/heartbeat-redesign.md）。
	// 必须在 pipeline 组装前创建：pipeline 要挂一个极轻量 stage，把「真实外部活动」
	// 回传给心跳频控以重置连续唤醒预算（§9.3）。
	// 真实编排入口（Engine）在 bot.New 内部创建 → 走后置注入 SetRunner。
	hbBundle := heartbeat.NewBundle(heartbeat.BundleConfig{
		BotID:    id,
		Store:    s.heartbeatStore,
		Location: builder.GetBotTimezoneLocation(id),
		Logger:   s.logger,
		// 准入关卡信号源：自上次唤醒以来是否有新消息 / 新记忆条目。
		AdmissionFn: s.newHeartbeatAdmissionFn(id),
		// 枚举本 bot 可主动发帖的真实渠道/会话（供心跳 LLM 决策选择）。
		ChannelLister: s.heartbeatChannelLister(id),
		// 把决策内容发到选定真实渠道（绕过伪频道 "heartbeat" 的 dispatcher）。
		ChannelPoster: s.heartbeatChannelPoster(id),
		// 把决策的内部笔记写入本 bot 长期记忆（DecisionNote 时调用，复用 ActionNote 链路）。
		NoteSaver: s.heartbeatNoteSaver(id),
	})

	outBundle := outreach.NewBundle(outreach.BundleConfig{
		BotID:    id,
		Repo:     s.outreachRepo,
		CfgStore: s.outreachStore,
		Location: builder.GetBotTimezoneLocation(id),
		Logger:   s.logger,
		AllowPost: func(platform string) bool {
			if s.permSvc == nil {
				return true
			}
			return s.permSvc.AllowProactivePost(id, platform)
		},
		Fallback: s.outreachFallback(id),
	})

	// 创建 Pipeline：用声明式 Builder 累积各 Stage，取代此前手写字面量 +
	// 条件 append/prepend 的易漂移写法。每个 Stage 的 Order 即其在链路中的相对位置，
	// Builder.Build() 与 pipeline.New 都会按 Order 排序，顺序由 Order 唯一决定，
	// 与 Add 调用次序无关——新增 Stage 只需加一行 Add/AddIf。
	// 模式词汇见 pipeline.PipelineMode（standard/lurk-only/code），由配置
	// pipeline.mode / bot.<id>.pipeline_mode 驱动（C2-b 接线）。模式通过
	// pipeline.ModeGroups 真正门控 stage/tool 花名册（#4）：engagement/heartbeat/
	// code 各组在 lurk-only 下整体关闭，standard/code 下全部启用；标准模式行为
	// 与旧实现逐字节等价（Order 45/90/95/100 + 可选 5/40 不变）。
	mode := pipeline.ModeStandard
	switch builder.GetPipelineMode(id) {
	case "lurk-only":
		mode = pipeline.ModeLurkOnly
	case "code":
		mode = pipeline.ModeCode
	}
	groups := pipeline.ModeGroups(mode)
	pb := pipeline.NewBuilder().WithMode(mode)
	// 授权码绑定拦截：链路最前（Order=3），命中 TB-XXXX-XXXX 即消费绑定并中止，
	// 不流入 LLM。显式 Add——多 bot 模式 pipeline 不走 pipeline_stages 分组，漏加则失效。
	if s.bindStage != nil {
		pb.Add(3, s.bindStage)
	}
	// 命令拦截 Stage（Order=4，置于链路最前、LLM 之前）：拦截以 / 开头的命令消息，
	// 命中则执行命令并中止 Pipeline（不发 LLM）。仅注册 /chatid 命令——它返回当前
	// 会话/群 ID，供用户在「工具权限」里按群配置；其余内建命令（/clear 等）依赖
	// web 会话，tg/misskey 入站无对应会话，故不注册，避免无效命令暴露。
	// 绑定校验走 bindSvc.ResolveBySource：未绑定 thinkbot 账号者发 /chatid 会被拒绝。
	if s.bindSvc != nil {
		cmdRegistry := command.NewRegistry()
		cmdRegistry.MustRegister(command.NewChatIDHandler())
		cmdBinder := command.BindingCheckerFunc(func(ctx context.Context, source, userID string) bool {
			mapping, err := s.bindSvc.ResolveBySource(ctx, source, userID)
			if err != nil {
				return false
			}
			return mapping != nil
		})
		cmdStage := command.NewCommandStage("command", cmdRegistry, nil, s.tp, s.logger).
			SetBinder(cmdBinder)
		pb.Add(4, cmdStage)
	}
	// 多模态转写 Stage（Order=30）：主模型不支持多模态且配置了 vision 辅助模型时，
	// 把入站图片/音频/视频转写为文本追加到消息（修复 MultimodalStage 此前未装配、图片静默丢弃的 P1）。
	// MainMultimodal 与主模型能力对齐：主模型本身支持多模态时本 Stage 跳过（图片改由 messageBuilder 直送）。
	{
		mmCfg := stages.MultimodalConfig{
			VisionProvider: bundle.Vision,
			VisionModel:    llm.ChatModel(bundle.VisionDef.Model),
			MainMultimodal: bundle.MainSupportsMultimodal(),
			InternalPolicy: internalPol,
		}
		// 视觉模型输出上限跟随其模型配置。阶段始终装上，热切换才能从快照读到后加的视觉模型。
		if bundle.VisionDef.MaxTokens > 0 {
			visionMax := bundle.VisionDef.MaxTokens
			mmCfg.MaxTokens = &visionMax
		}
		pb.Add(30, stages.NewMultimodalStage("multimodal", mmCfg, s.tp, s.logger))
	}
	// 始终开启的核心 stage：潜水资源富化 / 记忆召回 / 节奏门控 / LLM（lurk-only 下走潜水分支）。
	pb.Add(40, inboundHistoryEnricher)
	pb.Add(45, lurkEnricher)
	pb.Add(46, passiveEnricher)
	pb.Add(47, reactionAckEnricher)
	pb.Add(48, pureRenoteEnricher)
	pb.Add(90, recallStage)
	pb.Add(95, rhythmStage)
	// system prompt 组装（SOUL.md / system_prompt / 工具指引 / 技能），写入 "system.prompt" 供 LLMStage 使用。
	pb.Add(promptStageOrder, newMainPromptStage(promptReg, s.tp, s.logger))
	pb.Add(100, wrappedLLM)
	pb.Add(850, outboundHistoryEnricher)
	pb.Add(860, s.workflowContinuationAckStage())
	if (hbBundle != nil && groups[pipeline.GroupHeartbeat]) || outBundle != nil {
		// 心跳频控预算重置 + 主动开口 last-seen。纯内存/一次 upsert，置于链首（Order=5）。
		hb := hbBundle
		ob := outBundle
		pb.Add(5, &core.StageFunc{
			StageName: "heartbeat-activity",
			Fn: func(ctx context.Context, env *core.Envelope) (*core.Envelope, error) {
				if env.Message.Source == core.SourceHeartbeat || env.Message.Source == core.SourceCron || env.IsOutreach() {
					return env, nil
				}
				if env.Message.UserID == "" {
					return env, nil
				}
				if hb != nil && groups[pipeline.GroupHeartbeat] {
					hb.NotifyUserActivity()
				}
				if ob != nil {
					chType := ""
					if env.Message.Metadata != nil {
						if v, ok := env.Message.Metadata["channel_type"].(string); ok {
							chType = v
						}
					}
					chType = outreach.NormalizeChannelType(chType, env.Message.Source)
					ob.NotifyInbound(ctx, env.Message.UserID, chType)
				}
				return env, nil
			},
		})
	}
	// Engagement 放在 LLM 之前（Order=40）——先决定是否参与，再生成回复。
	// lurk-only 下关闭（bot 只学不说，不进入「是否回复」决策）。
	pb.AddIf(engagementStage != nil && groups[pipeline.GroupEngagement], 40, engagementStage)
	p, err := pipeline.New(
		pb.Build(),
		s.tp,
		s.mp,
		s.logger,
	)
	if err != nil {
		rollback()
		return errs.Wrap(err, "bot_service: create pipeline")
	}
	// 注入事件轨迹接收器（append-only，有界内存环）：供可观测性 / HITL 续跑锚点 /
	// 记忆回灌去扫库消费。默认 NoopSink 零开销，此处用有界实现（每 bot 独立，
	// bot 停止后随 Pipeline 一起回收），不影响任何既有语义。
	p.SetSink(core.NewMemorySink(2048))

	// 创建 Dispatcher（bot.New 内部会自动创建 handler 并注册）
	dispatcher := outbound.NewMultiDispatcher(s.logger, s.tp)

	// 创建 WebChannel（始终自动添加）
	webCh := NewWebChannel("web-"+id, id)
	// 挂载 chatHistory，使续跑等无人实时订阅的回复能兜底落库（见 webchannel.Send 的 fallback 路径）。
	webCh.chatHistory = s.chatHistory

	// 从 config store 加载平台配置（前端 BotPlatforms 组件写入）并实例化为 Channel
	// 注意：旧的 DB ChannelDefinition 路径已废弃，统一使用 Platform API 管理
	var platforms []struct {
		ID      string         `json:"id"`
		Type    string         `json:"type"`
		Name    string         `json:"name"`
		Enabled bool           `json:"enabled"`
		Config  map[string]any `json:"config"`
	}
	if raw, ok := s.store.Get("bot." + id + ".detail.platforms"); ok && raw != "" {
		_ = json.Unmarshal([]byte(raw), &platforms)
	}

	allChannels := []bot.Channel{webCh}
	for _, p := range platforms {
		if !p.Enabled {
			continue
		}
		configJSON, _ := json.Marshal(p.Config)
		cd := dao.ChannelDefinition{
			BotID:   id,
			Name:    p.Name,
			Type:    p.Type,
			Config:  string(configJSON),
			Enabled: true,
		}
		ch, err := s.createChannel(cd)
		if err != nil {
			s.logger.Warnw("failed to create platform channel, skipping",
				"platform_id", p.ID, "type", p.Type, "err", err)
			continue
		}
		allChannels = append(allChannels, ch)
		s.logger.Infow("platform channel created", "type", p.Type, "name", p.Name)
	}

	// 注入工作空间文件源：telegram_send_document 等工具经此读取 bot 工作空间文件。
	// telegram 包不依赖 sandbox，经闭包解耦；WorkspaceManagerForBot 会复用运行时
	// 管理器（docker 持久容器 / local 后端语义统一），validatePath 防路径逃逸。
	if tgc := findTelegramChannel(allChannels); tgc != nil {
		tgc.SetFileSource(func(ctx context.Context, bid, path string) ([]byte, error) {
			mgr, err := s.WorkspaceManagerForBot(bid)
			if err != nil {
				return nil, err
			}
			ws, err := mgr.GetOrCreate(bid)
			if err != nil {
				return nil, err
			}
			return ws.ReadFile(ctx, path)
		})
		// 入站文件写入器：把用户发来的大文件/二进制文件落到工作空间 inbound/ 子目录，
		// 模型经 read_file 读取（见 channel/telegram acquireInboundFile）。未启用工作空间时
		// fileSink 为 nil，channel 层回退占位文本。
		tgc.SetFileSink(func(ctx context.Context, bid, filename string, data []byte) (string, error) {
			mgr, err := s.WorkspaceManagerForBot(bid)
			if err != nil {
				return "", err
			}
			ws, err := mgr.GetOrCreate(bid)
			if err != nil {
				return "", err
			}
			rel := filepath.Join("inbound", sanitizeInboundFilename(filename))
			if err := ws.WriteFile(ctx, rel, data); err != nil {
				return "", err
			}
			return rel, nil
		})

		// Private-chat edit streaming: orchestrator liveness + cleaned text/tool
		// deltas (same EventBus feed as WeCom / Web SSE). Groups stay typing-only.
		tgc.SetMessageLiveness(s)
		tgc.SetDeltaSource(func(traceID string) (<-chan telegram.Delta, func()) {
			bus, ok := s.eventBus.(*outbound.MemoryEventBus)
			if !ok || bus == nil || traceID == "" {
				return nil, func() {}
			}
			sub := bus.Subscribe(traceID)
			out := make(chan telegram.Delta, 256)
			done := make(chan struct{})
			var closeOnce sync.Once
			stop := func() {
				closeOnce.Do(func() { close(done) })
				bus.Unsubscribe(sub)
			}
			go func() {
				defer close(out)
				for {
					select {
					case <-done:
						return
					case ev, ok := <-sub.C():
						if !ok {
							return
						}
						d, wanted := toTelegramDelta(ev)
						if !wanted {
							continue
						}
						select {
						case out <- d:
						case <-done:
							return
						default:
							// Drop rather than back-pressure the shared EventBus.
						}
					}
				}
			}()
			return out, stop
		})
	}

	// 企业微信：入站媒体（图片/文件）落到工作空间，模型经 read_file 读取。
	// 不注入的话，大文件只能在正文里留一行占位，模型看不见内容。
	// 只注入 fileSink（不注入 fileSource —— 那是 telegram_send_document 工具用的）。
	if wc := findWecomChannel(allChannels); wc != nil {
		wc.SetFileSink(func(ctx context.Context, bid, filename string, data []byte) (string, error) {
			mgr, err := s.WorkspaceManagerForBot(bid)
			if err != nil {
				return "", err
			}
			ws, err := mgr.GetOrCreate(bid)
			if err != nil {
				return "", err
			}
			rel := filepath.Join("inbound", sanitizeInboundFilename(filename))
			if err := ws.WriteFile(ctx, rel, data); err != nil {
				return "", err
			}
			return rel, nil
		})

		// 轮次控制：bot 正在输出时用户又发话，可以「打断旧轮 / 注入补充 / 文本终止」。
		// 与 web 端同源（POST /api/chat/append、/api/chat/abort 就是这两个方法），
		// 这里只是把同一个出口接给企微 —— 企微没有引用关系也没有中止按钮，
		// 语义只能靠「本轮是否还在跑」来判（见 channel/wecom/turn.go）。
		wc.SetTurnController(s)

		// 增量源（B 档：边生成边把内容推给用户）。
		// 订阅 EventBus 的 llm.text_delta —— 与 Web SSE 推给前端的是同一份，
		// 已过 reply-control 与出站清洗（think/internal/public 块已处理），
		// 可以直接对外发。
		//
		// 另外把 llm.tool_call / llm.tool_result 也转出来（只带工具名）：
		// 工具调用恰好落在「模型在想、还没写出正文」的空窗里，
		// 那是整个一轮里唯一还能给用户看点什么的时间段。
		wc.SetDeltaSource(func(traceID string) (<-chan wecom.Delta, func()) {
			bus, ok := s.eventBus.(*outbound.MemoryEventBus)
			if !ok || bus == nil || traceID == "" {
				return nil, func() {}
			}
			sub := bus.Subscribe(traceID)
			out := make(chan wecom.Delta, 256)
			done := make(chan struct{})
			var closeOnce sync.Once
			stop := func() {
				closeOnce.Do(func() { close(done) })
				bus.Unsubscribe(sub)
			}
			go func() {
				defer close(out)
				for {
					select {
					case <-done:
						return
					case ev, ok := <-sub.C():
						if !ok {
							return
						}
						d, wanted := toWecomDelta(ev)
						if !wanted {
							continue
						}
						select {
						case out <- d:
						case <-done:
							return
						default:
							// 下游消费不过来就丢增量，绝不能反压到 EventBus
							// （那是全链路共享的，堵住会拖慢整个 bot）。
						}
					}
				}
			}()
			return out, stop
		})
	}

	// 注册 Channel 专属工具（每个 Channel 实现 ChannelToolProvider 接口）
	// 通过闭包持有 Channel API 客户端，支持跨 Channel 工具调用
	for _, ch := range allChannels {
		if ctp, ok := ch.(agenttools.ChannelToolProvider); ok {
			defs, err := ctp.ChannelTools(context.Background())
			if err != nil {
				s.logger.Warnw("failed to get channel tools",
					"channel_name", ch.Name(), "channel_type", ch.Type(), "err", err)
				continue
			}
			for _, def := range defs {
				if err := toolMgr.Register(def); err != nil {
					s.logger.Warnw("failed to register channel tool",
						"tool", def.Name, "channel", ch.Name(), "err", err)
				}
			}
			s.logger.Infow("channel tools registered",
				"channel_name", ch.Name(), "channel_type", ch.Type(), "count", len(defs))
		}
		// Dynamic channel tools (e.g. misskey_search_notes hidden while circuit open).
		if tp, ok := ch.(agenttools.ToolProvider); ok {
			toolMgr.AddProvider(tp)
			s.logger.Infow("channel dynamic tool provider registered",
				"channel_name", ch.Name(), "channel_type", ch.Type())
		}
	}

	// 注册自举（self-host）工具：仅当 .env 开启 loader.enabled 时，bot 才能调用
	// loader 的运维接口与源码读写工具，形成「反馈→改码→部署→读日志再修」自举闭环。
	// 工具按需经 config 读取 loader.token 注入鉴权头，凭据不进入 prompt。
	toolMgr.AddProvider(selfhost.NewProvider(s.store, s.logger))

	// 创建梦境巩固子系统（如果配置了）
	var dreamScheduler *cron.Scheduler
	var dreamBundle *bot.DreamingBundle
	dreamCfg := builder.GetDreamingConfig(id)
	if dreamCfg.Enabled {
		loc := builder.GetBotTimezoneLocation(id)
		cronFile := fmt.Sprintf("data/cron/%s_dream.json", id)

		dBundle := bot.NewDreamingBundle(
			memory.DreamConfig{
				Enabled:          dreamCfg.Enabled,
				Schedule:         dreamCfg.Schedule,
				JaccardThreshold: 0.9,
				// 梦境相位跟随主模型上限（ModelDef.MaxTokens），与全局 agent.max_tokens 解耦。
				MaxDreamTokens: bundle.MainDef.MaxTokens,
				Policy:         internalPol,
			},
			bundle.Main,          // 使用 bot 的主 LLM
			bundle.MainDef.Model, // 模型名从 bot 主模型配置读取
			loc,
			s.tp,
			s.logger,
			id,
			cronFile,
			dreamRunRecordPath(id),
			s.db,
		)
		if dBundle != nil {
			dreamScheduler = dBundle.Scheduler
			dreamBundle = dBundle
			s.logger.Infow("dreaming enabled",
				"bot_id", id,
				"schedule", dreamCfg.Schedule)
		}
	}

	// 用户级 cron 调度器：消费 data/cron/<id>_cron.json（与 GetCronManager 同一 store）。
	// 此前该文件仅经 HTTP API 做 CRUD，从无运行中调度器消费 → 用户定时任务永不触发
	// （修复 5300）。现与 dream/heartbeat 同构：建 Scheduler + Executor，注入 Engine 后
	// 随 bot 生命周期启停；Job 到期时把 Prompt 注入真实编排链路执行并投递到 Channel。
	var userCronScheduler *cron.Scheduler
	var userCronExecutor *UserCronExecutor
	{
		cronFile := fmt.Sprintf("data/cron/%s_cron.json", id)
		cronStore := cron.NewStore(cronFile)
		userCronExecutor = NewUserCronExecutor(id, s.logger)
		schedCfg := cron.DefaultSchedulerConfig()
		schedCfg.BotID = id
		schedCfg.Location = builder.GetBotTimezoneLocation(id)
		schedCfg.Name = "user-cron" // 与 heartbeat / dreaming 在日志中区分
		userCronScheduler = cron.NewScheduler(cronStore, userCronExecutor, schedCfg).
			WithUsageRecorder(s.statsRecorder)
		s.logger.Infow("user cron scheduler created", "bot_id", id, "cron_file", cronFile)
	}

	// 创建自适应 Engagement 组件（Bot 自我画像 → 动态参数映射）
	var adaptiveSyncer *engagement.AdaptiveEngagementSyncer

	// 从 config store 读取自适应开关配置
	adaptiveEnabled := s.store.GetBool(config.BotAdaptiveEngagementKey(id, "enabled"), false)
	adaptiveChannels := s.store.GetStringSlice(config.BotAdaptiveEngagementKey(id, "channels"), nil)

	// 从 SOUL.md 解析初始画像
	initialTraits := engagement.ParseSoulProfile("")

	// 创建自适应同步器
	adaptiveSyncer = engagement.NewAdaptiveEngagementSyncer(
		engagement.SyncerConfig{
			BotID:           id,
			InitialTraits:   initialTraits,
			GlobalEnabled:   adaptiveEnabled,
			EnabledChannels: adaptiveChannels,
		},
		s.tp,
		s.logger,
	)

	// 将 BotProfileProfiler 注入 DreamManager（如果启用了梦境）
	if dreamBundle != nil {
		botProfiler := memory.NewBotProfileProfiler(
			memory.BotProfileProfilerConfig{
				Provider: bundle.Main,
				Model:    &llm.Model{ID: bundle.MainDef.Model},
				// Bot 画像抽取上限跟随主模型（ModelDef.MaxTokens）。
				MaxTokens: bundle.MainDef.MaxTokens,
				Policy:    internalPol,
			},
			s.tp,
			s.logger,
		)
		dreamBundle.Manager.SetBotProfiler(botProfiler)
		dreamBundle.BotProfiler = botProfiler

		// 回调：画像更新后同步到 AdaptiveEngagementSyncer
		dreamBundle.Manager.SetOnBotProfileUpdated(func(botID string, result *memory.BotProfileResult) {
			if result == nil {
				return
			}
			if result.Confidence < memory.MinProfileWriteConfidence {
				s.logger.Infow("skip low-confidence bot profile from dreaming (keep SOUL seed)",
					"bot_id", botID, "confidence", result.Confidence)
				return
			}
			adaptiveSyncer.UpdateTraits(engagement.BotProfileTraits{
				EnergyLevel:     result.EnergyLevel,
				Patience:        result.Patience,
				PreferredTopics: result.PreferredTopics,
				Verbosity:       result.Verbosity,
				Personality:     result.Personality,
				Confidence:      result.Confidence,
			})
			s.logger.Infow("adaptive engagement synced from dreaming",
				"bot_id", botID,
				"personality", result.Personality,
				"energy", result.EnergyLevel)
		})

		s.logger.Infow("bot profile profiler wired into dreaming",
			"bot_id", id)
	}

	// 创建 Bot
	botCfg := bot.BotConfig{
		Workers: def.Workers,
		// bot 的 system_prompt 字段：PromptStage 从 Envelope "bot.config" 读取（有 SOUL.md 时
		// 作为 operator_instructions 段落，无 SOUL 时作为身份）。AgentConfig 覆盖见下方。
		SystemPrompt: def.SystemPrompt,
		Model:        def.Model,
	}
	// Bot 温度跟随主模型（ModelDef.Temperature），不采用 bot 级 temperature。
	botCfg.Temperature = bundle.MainDef.Temperature
	// Bot 输出上限跟随主模型（ModelDef.MaxTokens），不采用 bot 级 max_tokens。
	botCfg.MaxTokens = bundle.MainDef.MaxTokens

	// 梦境开启时桥接 NoteHandler 写入到分层存储
	//   NoteHandler → MultiStore → MemoryRepository (检索) + TieredStore (梦境管线)
	var memStore memory.Store
	if dreamBundle != nil {
		tieredAdapter := memory.NewTieredStoreAdapter(dreamBundle.TieredStore)
		// ThinkFilterStore 在写入前清理 <think> 标签
		filtered := memory.NewThinkFilterStore(tieredAdapter)
		repo := memRepo // 复用前面已创建的 SQLite 仓储（同时持有潜水笔记）
		memStore = memory.NewMultiStore(filtered, repo)
	}

	// 历史对话回灌：若分层记忆为空，则把该 bot 的历史消息补灌进 L0，
	// 让 dreaming 能处理此前从未进入记忆系统的历史 backlog。
	//
	// 数据源（根治回灌陷阱）：回灌消费的是「入站用户消息事件流」(user_message_events)，
	// 而非原始 chat_messages 表。运行期由 NoteCaptureMiddleware 直接写入事件流；
	// 历史部分由 SeedUserMessageEvents 一次性幂等补齐（仅当事件流为空时）。
	// 此后清空 tiered/memory 表，重启也因事件流与水位线仍在而跳过回灌，不再扫 chat_messages。
	//
	// 守卫：水位线独立于 tiered_memories 持久化于 config 键
	// bot.<id>.memory.backfill.event_watermark，记录已补灌的最大事件流 id。
	// 一旦 bootstrap 完成，即使后续清空 tiered/memory 表，重启也因水位线仍在而跳过
	// 回灌——测试 spam 不再回潮、无需「三表同清」。要强制重新回灌只需删除该水位线键。
	if dreamBundle != nil && memStore != nil {
		cfg := config.NewBuilder(s.store, s.logger)
		wmKey := config.BotMemoryBackfillEventWatermarkKey(id)
		// 一次性补齐事件流（仅当为空；幂等；独立于 L0 是否为空）。
		// 即使 L0 已存在历史数据，也确保事件流被补齐，使未来的 L0 清空仍能从事件流回灌。
		if seeded, serr := memory.SeedUserMessageEvents(context.Background(), s.db, id, s.logger); serr != nil {
			s.logger.Warnw("memory event stream seed failed", "err", serr, "bot_id", id)
		} else if seeded > 0 {
			s.logger.Infow("memory event stream seeded", "bot_id", id, "seeded", seeded)
		}
		// 仅当 L0 为空时从事件流回灌（bootstrap）。
		if l0Count, err := countBotL0Memory(context.Background(), s.db, id); err == nil && l0Count == 0 {
			sinceID := uint64(s.store.GetInt(wmKey, 0))
			switch {
			case !cfg.GetMemoryBackfillEnabled(id):
				s.logger.Infow("memory backfill skipped (disabled)", "bot_id", id)
			case sinceID > 0:
				s.logger.Infow("memory backfill skipped (already bootstrapped)", "bot_id", id, "watermark", sinceID)
			default:
				// 从事件流回灌 L0（带 id 水位线，增量幂等）。
				n, maxID, berr := memory.BackfillFromChatHistory(
					context.Background(), memStore, memory.NewDBUserMessageSource(s.db), id, 0, s.logger,
				)
				if berr != nil {
					s.logger.Warnw("memory backfill failed", "err", berr, "bot_id", id)
				} else {
					if n > 0 {
						s.logger.Infow("memory backfill completed", "bot_id", id, "written", n, "max_id", maxID)
					}
					// 持久化水位线，阻断未来回灌回潮
					if maxID > 0 {
						if serr := s.store.Set(context.Background(), wmKey, strconv.FormatUint(maxID, 10)); serr != nil {
							s.logger.Warnw("memory backfill watermark persist failed", "err", serr, "bot_id", id)
						}
					}
				}
			}
		}
	}

	// AgentConfig：读取 compaction 等运行时行为配置
	var agentCfg bot.AgentConfig
	// 让 AgentConfig.MaxSteps 与 LLMStage 实际使用的 soft 预算保持一致，
	// 避免该字段长期空洞（此前 DefaultAgentConfig 写死 10，与运行时脱节）。
	agentCfg.MaxSteps = softSteps
	if raw, ok := s.store.Get("bot." + id + ".detail.compaction"); ok && raw != "" {
		var cc struct {
			Enabled   bool `json:"enabled"`
			Threshold int  `json:"threshold"`
			Ratio     int  `json:"ratio"`
		}
		if err := json.Unmarshal([]byte(raw), &cc); err == nil && cc.Enabled {
			enabled := true
			agentCfg.CompactionEnabled = &enabled
		}
	}

	// 持久化工作空间接线：每个 bot 独立目录 {workspaceDir}/{botID}/。
	// 传入 WorkspaceDir 后，bot.New 会创建目录并注册工作空间文件工具。
	// SandboxConfig 留空 Backend 时，bot.New 会用 sandbox.DefaultConfig()（非 docker/local）。
	workspaceDir := builder.GetWorkspaceDir()
	sbCfg := sandbox.DefaultConfig()
	sbCfg.Timezone = builder.GetTimezone()
	// 全局出口代理：注入 bot 容器后，容器内请求统一走部署侧代理。
	sbCfg.Proxy = config.GlobalProxy(s.store)
	// 镜像与后端必须从这个 sbCfg 读取：bot.New 会用它自建 BotWorkspaceManager 并据此
	// docker run（见 agent/bot/bot.go），否则会回落到 DefaultConfig 的内置镜像。
	if img := s.store.GetString(config.KeySandboxImage, ""); img != "" {
		sbCfg.Image = img
	}
	if backend := s.store.GetString(config.KeySandboxBackend, ""); backend != "" {
		sbCfg.Backend = backend
	}
	// CPU 上限必须从这个 sbCfg 读取：bot.New 用它自建 BotWorkspaceManager 并据此
	// docker run（见 agent/bot/bot.go），否则会回落到 DefaultConfig 的 "1.0"。
	if cpu, configured := s.sandboxCPULimitOverride(); configured {
		sbCfg.CPULimit = cpu
	}
	// per-bot 内存限制同理必须在这里读：服务重启后 bot 由 StartBot 自动拉起，
	// 不会再经过 handleStartBotContainer 那条 SetBotMemoryOverride 路径，
	// 否则容器一旦重建就回落到 DefaultConfig 的 2G（编译类任务直接 OOM）。
	if def, derr := s.GetDefinition(id); derr == nil {
		if mem, configured := sandboxMemoryLimit(def.MemoryLimitMB); configured {
			sbCfg.MemoryLimit = mem
		}
	}
	// 浏览器 MCP 服务开关（per-bot，docker 持久容器模式 + 浏览器镜像时启用）。
	sbCfg.BrowserEnabled = s.store.GetBool(config.KeySandboxBrowserEnabled, false)
	// 浏览器出口代理（IP 归部署侧）：空值直连。
	// 未单独配置 sandbox.browser.proxy 时，继承全局出口代理 system.proxy，保证「全站走代理」一致。
	browserProxy := s.store.GetString(config.KeySandboxBrowserProxy, "")
	if browserProxy == "" {
		browserProxy = config.GlobalProxy(s.store)
	}
	sbCfg.BrowserProxy = browserProxy
	// 浏览器 MCP 握手时限。空值用默认 3m；非法值记日志后回退，不挡住 bot 启动。
	if d, err := sandbox.ParseBrowserHandshakeTimeout(s.store.GetString(config.KeySandboxBrowserHandshakeTimeout, "")); err != nil {
		s.logger.Warnw("invalid browser mcp handshake timeout, using default",
			"key", config.KeySandboxBrowserHandshakeTimeout,
			"err", err,
			"default", sandbox.DefaultBrowserHandshakeTimeout.String())
		sbCfg.BrowserHandshakeTimeout = sandbox.DefaultBrowserHandshakeTimeout
	} else {
		sbCfg.BrowserHandshakeTimeout = d
	}
	s.applySessionConfig(&sbCfg)
	s.applyChannelConfig(&sbCfg)

	// 出站只读守卫：Pipeline 自动回复（ActionReply → Channel.Send）不经过工具权限，
	// 因此「只看不发」的潜水bot 必须在出站链路拦。
	// 权限规则按**渠道类型**（misskey/telegram/web）配置，而 Action 只带 Channel 名称，
	// 故在此建立 name → type 的快照映射供守卫查询。
	var outboundGuard outbound.OutboundGuard
	if s.permSvc != nil {
		chanTypes := make(map[string]string, len(allChannels))
		for _, ch := range allChannels {
			chanTypes[ch.Name()] = ch.Type()
		}
		outboundGuard = s.permSvc.NewOutboundGuard(id, func(name string) string {
			return chanTypes[name]
		})
	}

	// 浏览器 cookie 投递/回收桥：把 Web 面板管理的 cookie 在会话前写入容器内状态文件，
	// 并在会话结束（bot 关闭、wrapper 回写）后读回持久化到 DB。bot 不直接依赖 dao，
	// 通过注入的闭包解耦（见 agent/bot/browser.go）。
	browserCookieLoader := func(ctx context.Context) ([]byte, error) {
		var cookies []dao.BotBrowserCookie
		if err := s.db.WithContext(ctx).Where("bot_id = ?", id).Order("domain, name").Find(&cookies).Error; err != nil {
			return nil, errs.Wrap(err, "load browser cookies")
		}
		return json.Marshal(buildStorageState(cookies))
	}
	browserCookieSaver := func(ctx context.Context, stateJSON []byte) error {
		parsed, err := parseBrowserCookieImport(string(stateJSON), "")
		if err != nil {
			return errs.Wrap(err, "parse browser cookies from session")
		}
		// 空结果保护：绝不用空集合触发下面的全量替换，否则一次退化的状态文件
		// （如 close 时浏览器从未启动、saveState 未落盘）会把面板管理的 cookie 全部抹掉。
		if len(parsed) == 0 {
			s.logger.Warnw("browser cookie recover skipped: session state has no cookie", "bot_id", id)
			return nil
		}
		// 以浏览器会话实际产生的 cookie 为准，全量替换该 bot 的 cookie。
		err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Where("bot_id = ?", id).Delete(&dao.BotBrowserCookie{}).Error; err != nil {
				return err
			}
			now := time.Now().UTC()
			for i := range parsed {
				parsed[i].ID = idgen.New("bc")
				parsed[i].BotID = id
				parsed[i].CreatedAt = now
				parsed[i].UpdatedAt = now
			}
			if len(parsed) > 0 {
				if err := tx.Create(&parsed).Error; err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		// 可观测性：只记条数，绝不记 cookie 值（凭据本体）。
		s.logger.Infow("browser cookies recovered from session", "bot_id", id, "count", len(parsed))
		return nil
	}

	// browserCookieStartupRecover 在 bot 启动期、loader 覆盖写状态文件之前调用：
	// 把容器内「上一轮残留」的 cookie 状态文件合并回 DB，修复非优雅关闭（SIGKILL / 崩溃 / OOM）
	// 导致 Close() 未跑、cookie 永不进 DB 的缺口。
	// 采用合并 upsert 而非全量替换：保留 DB 中独有项（如 Web 面板新增/编辑），对文件与 DB
	// 同键项以文件为准更新；优雅重启时文件==DB，此步幂等。空状态文件直接视为成功，避免误报。
	// 冲突键 (bot_id,domain,name,path) 由 DB 唯一索引保证，故用原子 upsert 而非「先查后改」，
	// 避免并发/重试下产生重复行。
	browserCookieStartupRecover := func(ctx context.Context, stateJSON []byte) error {
		parsed, err := parseBrowserCookieImport(string(stateJSON), "")
		if err != nil {
			return errs.Wrap(err, "parse browser cookies from session")
		}
		if len(parsed) == 0 {
			return nil
		}
		now := time.Now().UTC()
		for i := range parsed {
			parsed[i].ID = idgen.New("bc")
			parsed[i].BotID = id
			parsed[i].CreatedAt = now
			parsed[i].UpdatedAt = now
		}
		// 先数一下已存在多少条同键项，用于日志区分 created / updated（仅计数，不读 value）。
		var existed int64
		if err := s.db.WithContext(ctx).Model(&dao.BotBrowserCookie{}).
			Where("bot_id = ?", id).Count(&existed).Error; err != nil {
			return errs.Wrap(err, "count existing browser cookies")
		}
		if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "bot_id"}, {Name: "domain"}, {Name: "name"}, {Name: "path"}},
			DoUpdates: clause.AssignmentColumns([]string{"value", "expires", "http_only", "secure", "same_site", "updated_at"}),
		}).Create(&parsed).Error; err != nil {
			return errs.Wrap(err, "upsert browser cookies from session")
		}
		var total int64
		if err := s.db.WithContext(ctx).Model(&dao.BotBrowserCookie{}).
			Where("bot_id = ?", id).Count(&total).Error; err != nil {
			return errs.Wrap(err, "count browser cookies")
		}
		// 可观测性：只记条数与增量，绝不记 cookie 值（凭据本体）。
		s.logger.Infow("browser cookies recovered at startup",
			"bot_id", id, "from_session", len(parsed), "created", total-existed, "rows_total", total)
		return nil
	}

	// 技能系统：内置 skills/ + 该 Bot 托管 data/skills/{id}，启用状态 per-bot。
	wsBase := s.GetWorkspaceBaseDir()
	managedSkillsDir := filepath.Join(filepath.Dir(wsBase), "skills", id)
	if filepath.Dir(wsBase) == "." || filepath.Dir(wsBase) == "" {
		managedSkillsDir = filepath.Join("data", "skills", id)
	}
	skillMgr, skillErr := bot.SetupSkills(bot.SkillWireConfig{
		BundledDir: "skills",
		ManagedDir: managedSkillsDir,
		Tools:      toolMgr,
		Prompt:     promptReg,
		Store:      skill.NewBotSkillStoreAdapter(s.store, id),
		Logger:     s.logger,
	})
	if skillErr != nil {
		s.logger.Warnw("bot_service: setup skills failed, continuing without skills",
			"bot_id", id, "err", skillErr)
		skillMgr = nil
	}

	botCfg.SystemPrompt = agentCfg.EffectiveSystemPrompt(botCfg)
	l1Provider := bundle.Main
	l1Model := mainModel
	if bundle.Light != nil {
		l1Provider = bundle.Light
		if bundle.LightDef.Model != "" {
			l1Model = llm.ChatModel(bundle.LightDef.Model)
			l1Model.Temperature = bundle.LightDef.Temperature
		}
	}
	l1Router, err := route.New(route.Config{
		Provider: l1Provider,
		Model:    l1Model,
		LiveModel: func(ctx context.Context) *llm.Model {
			snap := bot.LLMSnapshotFrom(ctx)
			if snap == nil && slot != nil {
				snap = slot.Current()
			}
			if snap == nil {
				return nil
			}
			if snap.LightModel != nil {
				return snap.LightModel
			}
			return snap.MainModel
		},
		Logger: s.logger,
		TP:     s.tp,
		MP:     s.mp,
		Cancel: s.AbortMessage,
	})
	if err != nil {
		rollback()
		return errs.Wrap(err, "bot_service: create l1 router")
	}
	b, err := bot.New(bot.BotParams{
		ID:              id,
		Name:            def.Name,
		Config:          botCfg,
		AgentConfig:     agentCfg,
		Pipeline:        p,
		Router:          l1Router,
		Dispatcher:      dispatcher,
		Channels:        allChannels,
		EventBus:        s.eventBus,
		MemoryStore:     memStore,
		OutboundGuard:   outboundGuard,
		Logger:          s.logger,
		TP:              s.tp,
		DreamScheduler:  dreamScheduler,
		SelfIDSet:       selfIDSet,
		PromptRegistry:  promptReg,
		ToolManager:     toolMgr,
		SkillManager:    skillMgr,
		AdaptiveSyncer:  adaptiveSyncer,
		OutreachBreaker: outreachBreaker,
		OnMessageStart: func(botID, traceID string, cancel context.CancelFunc, interruptCh chan string) {
			s.RegisterMessageCancel(botID, traceID, cancel)
			s.RegisterMessageInterrupt(botID, traceID, interruptCh)
		},
		OnMessageDone: func(botID, traceID string) {
			s.UnregisterMessageCancel(botID, traceID)
			s.UnregisterMessageInterrupt(botID, traceID)
			s.notifyChatTurnDone(botID, traceID)
		},
		LLMSlot: slot,
		OnLLMFailure: func(traceID string, err error) {
			s.notePublicFailure(id, traceID, err)
		},
		WorkspaceDir:  workspaceDir,
		SandboxConfig: sbCfg,
		Mode:          mode,

		BrowserCookieLoader:         browserCookieLoader,
		BrowserCookieSaver:          browserCookieSaver,
		BrowserCookieStartupRecover: browserCookieStartupRecover,
	})
	if err != nil {
		rollback()
		return errs.Wrap(err, "bot_service: create bot")
	}
	botRef.Store(b)

	// 心跳后置接线：把真实编排入口（Engine：pipeline + dispatcher 全链路）交给心跳执行器。
	// 必须在 bot.Run 启动 Scheduler 之前完成，否则首次唤醒会以 runner=nil 失败。
	if hbBundle != nil {
		hbBundle.SetRunner(b.Engine())
		s.logger.Infow("heartbeat wired to engine", "bot_id", id)
	}
	if outBundle != nil {
		outBundle.SetRunner(b.Engine())
		s.logger.Infow("outreach wired to engine", "bot_id", id)
	}
	// 用户级 cron 执行器接入真实编排入口（与 heartbeat 同构，须在 Scheduler 启动前完成）。
	if userCronExecutor != nil {
		userCronExecutor.SetRunner(b.Engine())
	}

	// 注入工具输出落盘指针接收器（借鉴 opencode 的 token 优化）：
	// 当工具输出被截断时，把完整原文写入 bot 工作空间的 tool-output 子目录，
	// 主上下文仅留预览+指针+子 agent 委托提示，把深挖代码的代价隔离到独立子 agent 上下文。
	if wm := b.WorkspaceMgr(); wm != nil {
		toolOutCfg := builder.GetToolOutputConfig()
		llmStage.SetToolOutputSource(func() llm.ToolOutputConfig {
			t := config.NewBuilder(s.store, s.logger).GetToolOutputConfig()
			return llm.ToolOutputConfig{MaxLines: t.MaxLines, MaxBytes: t.MaxBytes}
		})
		// 阈值透传到 LLMConfig.ToolOutput（runTool 内零值回退默认；这里传 0 即「用默认」）。
		llmStage.SetToolOutputConfig(llm.ToolOutputConfig{
			MaxLines: toolOutCfg.MaxLines,
			MaxBytes: toolOutCfg.MaxBytes,
		})
		if toolOutCfg.OffloadEnabled && toolOutCfg.OffloadSubdir != "" {
			llmStage.SetToolOutputSink(buildToolOutputOffloadSink(wm, toolOutCfg.OffloadSubdir))
		}
	}

	// 注册 Soul 人格维护工具：让 bot 能读/改写自己的 SOUL.md 并热生效。
	// 仅当该 bot 启用了 SoulLoader（即配置了工作空间人格文件）时注册；
	// 无 SoulLoader 的 bot 注册会无意义（无文件可写），故跳过。
	if b.SoulLoader() != nil {
		if regErr := toolMgr.Register(bot.NewSoulTool(b.SoulLoader())); regErr != nil {
			s.logger.Warnw("failed to register soul tool", "err", regErr)
		}
	}

	// Wire BurstBuffer reenqueue——需要 bot 创建后才能访问 Ingress
	if engagementStage != nil && burstBuf != nil {
		engagementStage.WithBurstBuffer(burstBuf, func(env *core.Envelope) {
			if err := b.Ingress().Receive(context.Background(), env.Message); err != nil {
				s.logger.Warnw("engagement: burst buffer reenqueue failed",
					"message_id", env.Message.ID, "err", err)
			}
		})
	}

	// 接线自适应 Engagement：TimingGate + AdaptiveSyncer
	if engagementStage != nil && engagementStage.TimingGate() != nil {
		gate := engagementStage.TimingGate()

		// 注入动态配置回调 + 开启随机噪声（只在启用自适应时生效）
		if adaptiveSyncer != nil {
			gate.SetDynamicConfig(adaptiveSyncer.GetTimingConfigOverride)
			gate.SetRandomNoiseRate(0.08) // 8% 随机跨界参与，模拟真人灵光乍现
			s.logger.Infow("adaptive engagement: dynamic config wired to timing gate", "bot_id", id)
		}
	}

	// 联动 SoulLoader → AdaptiveSyncer：
	// Bot 内部有 SoulLoader 实时加载 SOUL.md，并接线热重载回调。
	if adaptiveSyncer != nil && b.SoulLoader() != nil && b.SoulLoader().Loaded() {
		soulContent := b.SoulLoader().Content()
		if soulContent != "" {
			realTraits := engagement.ParseSoulProfile(soulContent)
			adaptiveSyncer.UpdateTraits(realTraits)
			s.logger.Infow("adaptive engagement: synced from actual SOUL.md",
				"bot_id", id,
				"personality", realTraits.Personality,
				"energy", realTraits.EnergyLevel,
				"confidence", realTraits.Confidence)
		}

		// 热重载联动：SOUL.md 变更后自动重新解析画像
		b.SoulLoader().SetOnReload(func(content string) {
			traits := engagement.ParseSoulProfile(content)
			adaptiveSyncer.UpdateTraits(traits)
			s.logger.Infow("adaptive engagement: profile updated from SOUL.md hot-reload",
				"bot_id", id,
				"personality", traits.Personality,
				"energy", traits.EnergyLevel)
		})
		s.logger.Infow("adaptive engagement: SoulLoader hot-reload wired", "bot_id", id)
	}

	// 用独立 context 启动 Bot，避免 HTTP 请求结束后 ctx 被取消导致 Bot 立即关闭
	botCtx, botCancel := context.WithCancel(context.Background())

	// 启动心跳调度器（若启用）：在 bot 主循环之前启动，共享 botCtx，
	// 随 bot 停止（ctx 取消）一起收尾；StopBot 再显式 Stop 兜底。
	if hbBundle != nil {
		hbBundle.Start(botCtx)
	}
	if outBundle != nil {
		outBundle.Start(botCtx)
	}
	// 启动用户级 cron 调度器（若已创建）：与心跳同构，共享 botCtx，
	// 消费 data/cron/<id>_cron.json，到点的 Job 经 Executor 注入编排执行（修复 5300）。
	if userCronScheduler != nil {
		userCronScheduler.Start(botCtx)
	}
	// 被动收听 scope（如 misskey:timeline）的每日摘要：本地零点后每 scope 每天一次。
	s.startDailyDigest(botCtx, id, memRepo, bundle, internalPol)

	// 先等旧的 getUpdates 退出，再把 offset 交给新实例。新循环启动前没有第二个请求。
	if oldBot != nil {
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 8*time.Second)
		drainErr := oldBot.DrainPolling(drainCtx)
		drainCancel()
		if drainErr != nil {
			s.resumeOldPolling(id, gen, oldBot)
			rollback()
			return errs.Wrap(drainErr, "bot_service: drain previous polling")
		}
		b.SetPollingOffset(oldBot.PollingOffset())
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.logger.Errorw("bot run panic", "bot_id", id, "err", r)
			}
		}()
		if err := b.Run(botCtx); err != nil {
			s.logger.Errorw("bot run failed", "bot_id", id, "err", err)
		}
	}()

	// 等待 Bot 就绪（带 30s 超时，防止永久挂起）
	// 取消或 StopBot 都会中止本次启动；Ready 后仍须在发布锁内再次校验。
	readyWait := 30 * time.Second
	if testReadyTimeout > 0 {
		readyWait = testReadyTimeout
	}
	readyTimeout := time.NewTimer(readyWait)
	defer readyTimeout.Stop()
	select {
	case <-b.Ready():
	case <-readyTimeout.C:
		botCancel()
		s.stopReplacement(id, gen, b, oldBot)
		rollback()
		return errs.Internal("bot_service: bot startup timeout (30s)")
	case <-ctx.Done():
		botCancel()
		s.stopReplacement(id, gen, b, oldBot)
		rollback()
		return errs.Wrap(ctx.Err(), "bot_service: context cancelled")
	}

	if testBeforeCommit != nil {
		testBeforeCommit(id)
	}
	s.applyMu.Lock()
	defNow, defErr := s.GetDefinition(id)
	visionNow := ""
	if defErr == nil && s.store != nil {
		visionNow = strings.TrimSpace(s.store.GetString(config.BotLLMKey(id, "vision"), ""))
	}
	materialNow := ""
	if defNow != nil {
		materialNow = s.llmMaterial(defNow)
	}
	changed := defErr == nil && (startupDesiredChanged(defNow, visionNow, prepared) || (prepared.material != "" && materialNow != prepared.material))
	if err := publishRereadError(defErr, changed); err != nil {
		s.applyMu.Unlock()
		botCancel()
		s.stopReplacement(id, gen, b, oldBot)
		rollback()
		return err
	}

	err = s.commitEffectivePublication(syncCtx, id, effectiveRow{id: id, main: mainID, light: lightID, vision: useVision}, fromDesired, func() error {
		return s.publishBotStart(id, attempt, func() error {
			if err := s.mgr.Register(b); err != nil {
				return errs.Wrap(err, "bot_service: register bot")
			}
			if s.llmSlots == nil {
				s.llmSlots = map[string]*bot.LLMSlot{}
			}
			s.llmSlots[id] = slot
			s.channels[id] = webCh
			s.botInstances[id] = b
			s.memRepos[id] = memRepo
			s.llmBundles[id] = bundle
			s.toolManagers[id] = toolMgr
			wfMgr.SetBotID(id)
			s.wfEngines[id] = wfMgr
			if s.llmStages == nil {
				s.llmStages = make(map[string]*stages.LLMStage)
			}
			s.llmStages[id] = llmStage

			// HITL 续跑入口：人类确认后，ResumeDeferredApproval 通过此闭包重新编排原始消息。
			// 走完整 Engine 管线（Recall → LLM → 工具），并在 ctx 中携带预批准，使被 defer
			// 的工具直接采用人类决策而非再次挂起。默认路径无 ApprovalHandler，此闭包不会被调用。
			llmStage.SetResumeDispatch(func(ctx context.Context, msg core.Message) (*core.Envelope, error) {
				env := &core.Envelope{Message: msg}
				res, _, err := b.Engine().ProcessSync(ctx, env)
				return res, err
			})
			s.cancelFuncs[id] = botCancel
			s.closeFuncs[id] = wfCleanup
			if dreamBundle != nil {
				s.dreamingBundles[id] = dreamBundle
			}
			if hbBundle != nil {
				s.heartbeatBundles[id] = hbBundle
			}
			if outBundle != nil {
				s.outreachBundles[id] = outBundle
			}
			if userCronScheduler != nil {
				s.userCronSchedulers[id] = userCronScheduler
			}

			// 更新定义状态
			if err := s.db.Model(&dao.BotDefinition{}).Where("id = ?", id).Update("status", dao.BotStatusRunning).Error; err != nil {
				s.logger.Warnw("failed to update bot status to running", "bot_id", id, "err", err)
			}

			return nil
		})
	})
	if err != nil {
		s.applyMu.Unlock()
		botCancel()
		s.stopReplacement(id, gen, b, oldBot)
		rollback()
		return errs.Wrap(err, "bot_service: startup publication cancelled")
	}
	published = true
	s.applyMu.Unlock()
	oldStopped = true
	if oldCancel != nil {
		oldCancel()
	}
	if oldClose != nil {
		oldClose()
	}
	if oldBot != nil {
		oldBot.Stop()
		oldBot.Close()
	}
	s.logger.Infow("bot started", "bot_id", id, "channels", len(allChannels))

	// 该 Bot 上线后接管自己名下尚未结束的工作流。进程启动时的 Recover 只恢复
	// 当时已在线的 Bot 与空 BotID 历史记录，避免把停机 Bot 的工作流派到其他引擎。
	if wfMgr := s.WorkflowEngineExact(id); wfMgr != nil {
		go func(botID string, mgr *workflow.Manager) {
			if _, err := mgr.RecoverForBot(context.Background(), botID); err != nil {
				s.logger.Warnw("workflow recovery failed after bot start", "bot_id", botID, "err", err)
			}
		}(id, wfMgr)
	}

	return nil
}

// stopReplacement stops the candidate and, when this start was not itself stopped,
// resumes the previous poll loop from the offset DrainPolling left behind.
func (s *BotService) stopReplacement(id string, gen uint64, candidate, previous *bot.Bot) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if candidate != nil {
		_ = candidate.StopAndWait(ctx)
		if previous != nil {
			previous.AdoptNewerOffset(candidate)
		}
		candidate.Close()
	}
	s.resumeOldPolling(id, gen, previous)
}

func (s *BotService) resumeOldPolling(id string, gen uint64, previous *bot.Bot) {
	if previous == nil {
		return
	}
	s.mu.Lock()
	stopped := s.lifeGen[id] != gen
	s.mu.Unlock()
	if stopped {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	_ = previous.ResumePolling(ctx)
}

// handoverConsumers 先结束旧消费者，再启动新的。stop 返回之后才会 start。
func (s *BotService) handoverConsumers(stop, start func()) {
	if stop != nil {
		stop()
	}
	if start != nil {
		start()
	}
}

// StopBot 停止运行中的 Bot。
func (s *BotService) StopBot(id string) {
	s.mu.Lock()
	if s.lifeGen == nil {
		s.lifeGen = map[string]uint64{}
	}
	s.lifeGen[id]++
	held := s.handoff[id]
	delete(s.handoff, id)
	if attempt, ok := s.containerStarts[id]; ok {
		delete(s.containerStarts, id)
		attempt.cancel()
	}
	if attempt, ok := s.botStarts[id]; ok {
		delete(s.botStarts, id)
		attempt.cancel()
	}
	b, exists := s.botInstances[id]
	if b != nil {
		s.mgr.Detach(b)
	}
	delete(s.botInstances, id)
	delete(s.toolManagers, id)
	delete(s.channels, id)
	if cancel, ok := s.cancelFuncs[id]; ok {
		cancel()
		delete(s.cancelFuncs, id)
	}
	if closeFn, ok := s.closeFuncs[id]; ok {
		closeFn()
		delete(s.closeFuncs, id)
	}
	if dreamBundle, ok := s.dreamingBundles[id]; ok {
		dreamBundle.Stop()
		delete(s.dreamingBundles, id)
	}
	if hbBundle, ok := s.heartbeatBundles[id]; ok {
		hbBundle.Stop()
		delete(s.heartbeatBundles, id)
	}
	if ob, ok := s.outreachBundles[id]; ok {
		ob.Stop()
		delete(s.outreachBundles, id)
	}
	if userCronScheduler, ok := s.userCronSchedulers[id]; ok {
		userCronScheduler.Stop()
		delete(s.userCronSchedulers, id)
	}
	// 该 bot 的工作流引擎随 bot 停止而失效（其 SubAgent 管理器已由 closeFuncs 关闭），
	// 必须摘掉，否则 WorkflowService 会复用一个已关闭的引擎。
	delete(s.wfEngines, id)
	delete(s.llmStages, id)
	delete(s.llmSlots, id)
	pendingCancels := make([]context.CancelFunc, 0)
	prefix := id + ":"
	for key, cancel := range s.messageCancels {
		if strings.HasPrefix(key, prefix) {
			pendingCancels = append(pendingCancels, cancel)
			delete(s.messageCancels, key)
			delete(s.messageSessions, key)
			// 一并清掉计时：否则 bot 反复启停会在 messageStarts 里留下永不回收的条目
			// （遍历源是 messageCancels，不影响显示，但长跑进程会缓慢累积）。
			delete(s.messageStarts, key)
		}
	}
	// 无论内存中是否存在 agent 实例，都确保 DB 状态置为 stopped。
	// （容器停止按钮也会调用本方法，需保证「任务状态」与容器状态一致。）
	if err := s.db.Model(&dao.BotDefinition{}).Where("id = ?", id).Update("status", dao.BotStatusStopped).Error; err != nil {
		s.logger.Warnw("failed to update bot status to stopped", "bot_id", id, "err", err)
	}

	s.mu.Unlock()
	for _, cancel := range pendingCancels {
		if cancel != nil {
			cancel()
		}
	}

	if held != nil && held != b {
		held.Stop()
		held.Close()
	}

	// 确定性收口：StopBot 必须关掉该 bot 的全部后台会话进程。
	// b.Close() → workspaceMgr.Close() 也会走到，但这里显式做一次，
	// 避免未来重构 Close 顺序时又漏掉（docs §3.7 / §9）。
	if b != nil {
		if mgr := b.WorkspaceMgr(); mgr != nil && mgr.Sessions() != nil {
			mgr.Sessions().CloseAll(id)
		}
	}

	if !exists || b == nil {
		return
	}

	b.Stop()
	b.Close()

	s.logger.Infow("bot stopped", "bot_id", id)
}

// SetBotStatus 直接更新 Bot 的 DB 状态（不启停 agent 实例，仅修改持久化状态）。
// 供容器启动/停止按钮使用，保证 DB status 与容器实际状态一致。
func (s *BotService) SetBotStatus(id, status string) {
	if err := s.db.Model(&dao.BotDefinition{}).Where("id = ?", id).Update("status", status).Error; err != nil {
		s.logger.Warnw("failed to update bot status", "bot_id", id, "status", status, "err", err)
	}
}

// GetWebChannel 返回指定 Bot 的 WebChannel（供 SSE 聊天使用）。
func (s *BotService) GetWebChannel(botID string) (*WebChannel, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ch, ok := s.channels[botID]
	return ch, ok
}

// IsRunning 返回 Bot 是否正在运行。
func (s *BotService) IsRunning(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.botInstances[id]
	return ok && b != nil
}

// RunningCount 返回当前运行中的 Bot 数量。
func (s *BotService) RunningCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	count := 0
	for _, b := range s.botInstances {
		if b != nil {
			count++
		}
	}
	return count
}

// StartAll 从 DB 加载并启动状态为 running 或 starting 的 Bot。
// starting 表示用户已要求启动（例如重建容器），但上次请求在镜像构建中超时，
// 进程重启后必须继续拉起，否则频道永久静默。
func (s *BotService) StartAll(ctx context.Context) error {
	var defs []dao.BotDefinition
	if err := s.db.Where("status IN ?", []string{dao.BotStatusRunning, dao.BotStatusStarting}).Find(&defs).Error; err != nil {
		return errs.Wrap(err, "bot_service: load running bots")
	}

	for _, def := range defs {
		if err := s.StartBot(ctx, def.ID); err != nil {
			s.logger.Errorw("failed to start bot on boot",
				"bot_id", def.ID, "status", def.Status, "err", err)
			continue
		}
	}

	if len(defs) > 0 {
		s.logger.Infow("started bots from DB", "count", len(defs))
	}
	return nil
}

// containerStartTimeout covers a cold builtin image build (chromium + openbox).
const containerStartTimeout = 30 * time.Minute

// BeginContainerStart marks the bot as starting and returns a detached context
// for the long-running ensure+StartBot work. If a start is already in flight,
// already is true and ctx is nil.
func (s *BotService) BeginContainerStart(botID string) (ctx context.Context, already bool) {
	if s == nil || botID == "" {
		return nil, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.containerStarts == nil {
		s.containerStarts = make(map[string]containerStartAttempt)
	}
	if _, ok := s.containerStarts[botID]; ok {
		return nil, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), containerStartTimeout)
	s.SetBotStatus(botID, dao.BotStatusStarting)
	s.containerStarts[botID] = containerStartAttempt{ctx: ctx, cancel: cancel}
	return ctx, false
}

// FinishContainerStart only finalizes the matching accepted start. Failures,
// timeout and panic become retryable; a cancelled old worker cannot touch a restart.
func (s *BotService) FinishContainerStart(botID string, ctx context.Context, running bool) {
	if s == nil || botID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	attempt, ok := s.containerStarts[botID]
	if !ok || attempt.ctx != ctx {
		return
	}
	delete(s.containerStarts, botID)
	status := dao.BotStatusStopped
	if running {
		status = dao.BotStatusRunning
	}
	if err := s.db.Model(&dao.BotDefinition{}).Where("id = ? AND status = ?", botID, dao.BotStatusStarting).Update("status", status).Error; err != nil {
		s.logger.Warnw("failed to finalize container start", "bot_id", botID, "err", err)
	}
	attempt.cancel()
}

// CancelContainerStart aborts an in-flight async start (intentional stop).
func (s *BotService) CancelContainerStart(botID string) {
	if s == nil || botID == "" {
		return
	}
	s.mu.Lock()
	attempt, ok := s.containerStarts[botID]
	if ok {
		delete(s.containerStarts, botID)
	}
	s.mu.Unlock()
	if ok && attempt.cancel != nil {
		attempt.cancel()
	}
}

// HasContainerStart reports whether an async container start is in flight.
func (s *BotService) HasContainerStart(botID string) bool {
	if s == nil || botID == "" {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.containerStarts[botID]
	return ok
}

// BotIntentStatus returns the persisted bot status (stopped/starting/running).
func (s *BotService) BotIntentStatus(botID string) string {
	if s == nil || botID == "" {
		return dao.BotStatusStopped
	}
	var def dao.BotDefinition
	if err := s.db.Select("status").Where("id = ?", botID).First(&def).Error; err != nil {
		return dao.BotStatusStopped
	}
	return def.Status
}

// GetBotInfo 返回 Bot 信息。
func (s *BotService) GetBotInfo(id string) (*bot.BotInfo, error) {
	for _, info := range s.mgr.Info() {
		if info.ID == id {
			return &info, nil
		}
	}
	return nil, fmt.Errorf("bot %q not found or not running", id)
}

// ListBotTools 返回某 Bot 已注册的全部工具列表（名称+描述+分类），
// 用于工具权限管理页面的工具名自动补全。
// 若 Bot 未在运行，返回空列表而非错误（管理页面仍可用）。
//
// 包含动态 ToolProvider 提供的工具（MCP / 浏览器等）：这些工具在
// ResolveTools 中同样会过 toolperm 评估，若管理界面看不到它们，
// 管理员就无法为其配置允许/禁止规则。
func (s *BotService) ListBotTools(ctx context.Context, botID string) []agenttools.ToolInfo {
	s.mu.RLock()
	tm, ok := s.toolManagers[botID]
	s.mu.RUnlock()
	if !ok {
		return nil
	}
	return tm.ListAllTools(ctx)
}

// --- ChannelDefinition CRUD ---

// ListChannelDefinitions 返回指定 Bot 的所有 Channel 定义。
func (s *BotService) ListChannelDefinitions(botID string) ([]dao.ChannelDefinition, error) {
	var defs []dao.ChannelDefinition
	if err := s.db.Where("bot_id = ?", botID).Order("created_at ASC").Find(&defs).Error; err != nil {
		return nil, errs.Wrap(err, "bot_service: list channel definitions")
	}
	return defs, nil
}

// ListEnabledChannelDefinitions 返回指定 Bot 已启用的 Channel 定义。
func (s *BotService) ListEnabledChannelDefinitions(botID string) ([]dao.ChannelDefinition, error) {
	var defs []dao.ChannelDefinition
	if err := s.db.Where("bot_id = ? AND enabled = ?", botID, true).Order("created_at ASC").Find(&defs).Error; err != nil {
		return nil, errs.Wrap(err, "bot_service: list enabled channel definitions")
	}
	return defs, nil
}

// CreateChannelDefinition 创建 Channel 定义。
func (s *BotService) CreateChannelDefinition(botID, name, channelType, configJSON string) (*dao.ChannelDefinition, error) {
	def := &dao.ChannelDefinition{
		BotID:   botID,
		Name:    name,
		Type:    channelType,
		Config:  configJSON,
		Enabled: true,
	}
	if err := s.db.Create(def).Error; err != nil {
		return nil, errs.Wrap(err, "bot_service: create channel definition")
	}
	return def, nil
}

// UpdateChannelDefinition 更新 Channel 定义。
func (s *BotService) UpdateChannelDefinition(botID, channelID string, req UpdateChannelReq) (*dao.ChannelDefinition, error) {
	var def dao.ChannelDefinition
	if err := s.db.Where("id = ? AND bot_id = ?", channelID, botID).First(&def).Error; err != nil {
		return nil, errs.NotFound("channel definition not found")
	}

	updates := map[string]any{}
	if req.Name != nil {
		updates["name"] = *req.Name
	}
	if req.Config != nil {
		updates["config"] = *req.Config
	}
	if req.Enabled != nil {
		updates["enabled"] = *req.Enabled
	}

	if len(updates) > 0 {
		if err := s.db.Model(&def).Updates(updates).Error; err != nil {
			return nil, errs.Wrap(err, "bot_service: update channel definition")
		}
		// 重新查询以获取更新后的值（Updates(map) 不会回写结构体字段）
		if err := s.db.Where("id = ? AND bot_id = ?", channelID, botID).First(&def).Error; err != nil {
			return nil, errs.Wrap(err, "bot_service: reload channel definition after update")
		}
	}

	// 如果 Bot 正在运行且 Channel 配置变更，提示需重启
	if s.IsRunning(botID) {
		s.logger.Infow("channel definition updated, bot restart recommended", "bot_id", botID, "channel_id", channelID)
	}

	return &def, nil
}

// DeleteChannelDefinition 删除 Channel 定义。
func (s *BotService) DeleteChannelDefinition(botID, channelID string) error {
	result := s.db.Where("id = ? AND bot_id = ?", channelID, botID).Delete(&dao.ChannelDefinition{})
	if result.Error != nil {
		return errs.Wrap(result.Error, "bot_service: delete channel definition")
	}
	if result.RowsAffected == 0 {
		return errs.NotFound("channel definition not found")
	}
	return nil
}

// --- Channel 工厂 ---

// createChannel 根据 ChannelDefinition 创建 Channel 实例。
func (s *BotService) createChannel(def dao.ChannelDefinition) (bot.Channel, error) {
	switch def.Type {
	case "telegram":
		return s.createTelegramChannel(def)
	case "misskey":
		return s.createMisskeyChannel(def)
	case "mastodon":
		return s.createMastodonChannel(def)
	case "wecom":
		return s.createWecomChannel(def)
	default:
		return nil, fmt.Errorf("unsupported channel type: %s", def.Type)
	}
}

// findWecomChannel 返回 channels 中的第一个企业微信 Channel（无则 nil）。
// 用于向其注入入站文件写入器（大文件落到 bot 工作空间，供 read_file 读取）。
func findWecomChannel(channels []bot.Channel) *wecom.WeComChannel {
	for _, ch := range channels {
		if wc, ok := ch.(*wecom.WeComChannel); ok {
			return wc
		}
	}
	return nil
}

// findTelegramChannel 返回 channels 中的第一个 Telegram Channel（无则 nil）。
// 用于向其注入工作空间文件源等可选能力。
func findTelegramChannel(channels []bot.Channel) *telegram.TelegramChannel {
	for _, ch := range channels {
		if tgc, ok := ch.(*telegram.TelegramChannel); ok {
			return tgc
		}
	}
	return nil
}

// createTelegramChannel 从 ChannelDefinition 创建 Telegram Channel。
func (s *BotService) createTelegramChannel(def dao.ChannelDefinition) (bot.Channel, error) {
	var raw map[string]any
	if def.Config != "" && def.Config != "{}" {
		if err := json.Unmarshal([]byte(def.Config), &raw); err != nil {
			return nil, fmt.Errorf("invalid telegram config JSON: %w", err)
		}
	}

	cfg := telegram.Config{}
	if v, ok := raw["token"]; ok {
		if s, ok := v.(string); ok {
			cfg.Token = s
		}
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("telegram channel: token is required")
	}
	if v, ok := raw["pollTimeout"]; ok {
		cfg.PollTimeout = toInt(v)
	}
	if v, ok := raw["apiBaseUrl"]; ok {
		if s, ok := v.(string); ok {
			cfg.APIBaseURL = s
		}
	}
	if v, ok := raw["parseMode"]; ok {
		if s, ok := v.(string); ok {
			cfg.ParseMode = s
		}
	}
	if v, ok := raw["allowedUpdates"]; ok {
		if s, ok := v.(string); ok && s != "" {
			cfg.AllowedUpdates = strings.Split(s, ",")
		}
	}
	// Private-chat placeholder + editMessageText streaming (default on).
	// Groups/supergroups ignore this and stay typing-only.
	cfg.StreamReply = true
	if v, ok := raw["streamReply"]; ok {
		if b, isBool := v.(bool); isBool {
			cfg.StreamReply = b
		}
	}

	return telegram.NewChannel(def.Name, def.BotID, cfg), nil
}

// createMisskeyChannel 从 ChannelDefinition 创建 Misskey Channel。
func (s *BotService) createMisskeyChannel(def dao.ChannelDefinition) (bot.Channel, error) {
	var raw map[string]any
	if def.Config != "" && def.Config != "{}" {
		if err := json.Unmarshal([]byte(def.Config), &raw); err != nil {
			return nil, fmt.Errorf("invalid misskey config JSON: %w", err)
		}
	}

	cfg := misskey.Config{}
	if v, ok := raw["host"]; ok {
		if s, ok := v.(string); ok {
			cfg.Host = s
		}
	}
	if cfg.Host == "" {
		return nil, fmt.Errorf("misskey channel: host is required")
	}
	if v, ok := raw["token"]; ok {
		if s, ok := v.(string); ok {
			cfg.Token = s
		}
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("misskey channel: token is required")
	}
	// 订阅的 timeline 频道（homeTimeline/localTimeline/hybridTimeline/globalTimeline，可多选）。
	if v, ok := raw["timelineChannels"]; ok {
		if arr, ok := v.([]any); ok {
			for _, item := range arr {
				if s, ok := item.(string); ok && s != "" {
					cfg.TimelineChannels = append(cfg.TimelineChannels, s)
				}
			}
		}
	}

	return misskey.NewChannel(def.Name, def.BotID, cfg), nil
}

// createMastodonChannel 从 ChannelDefinition 创建 Mastodon Channel。
//
// 配置字段与 api/channel_registry.go 的 Mastodon schema 对应：
// server（实例 URL）/ token（OAuth access token）/ streams（订阅的公共时间线流）。
func (s *BotService) createMastodonChannel(def dao.ChannelDefinition) (bot.Channel, error) {
	var raw map[string]any
	if def.Config != "" && def.Config != "{}" {
		if err := json.Unmarshal([]byte(def.Config), &raw); err != nil {
			return nil, fmt.Errorf("invalid mastodon config JSON: %w", err)
		}
	}

	cfg := mastodon.Config{}
	if v, ok := raw["server"]; ok {
		if s, ok := v.(string); ok {
			cfg.Server = s
		}
	}
	if cfg.Server == "" {
		return nil, fmt.Errorf("mastodon channel: server is required")
	}
	if v, ok := raw["token"]; ok {
		if s, ok := v.(string); ok {
			cfg.Token = s
		}
	}
	if cfg.Token == "" {
		return nil, fmt.Errorf("mastodon channel: token is required")
	}
	// 订阅的公共时间线流（user/public/public:local/public:remote/direct，可多选）。
	// 通知流 user:notification 由 Channel 内部强制订阅，不接受配置——那是 @提及的唯一入口。
	if v, ok := raw["streams"]; ok {
		if arr, ok := v.([]any); ok {
			for _, item := range arr {
				if s, ok := item.(string); ok && s != "" {
					cfg.Streams = append(cfg.Streams, s)
				}
			}
		}
	}
	// 回复上下文解析默认开启：Mastodon 的 streaming 事件不内联父帖，
	// 关掉会让 bot 看不到「别人在回复什么」。
	cfg.ResolveReplyContext = true
	if v, ok := raw["resolveReplyContext"]; ok {
		if b, ok := v.(bool); ok {
			cfg.ResolveReplyContext = b
		}
	}

	return mastodon.NewChannel(def.Name, def.BotID, cfg), nil
}

// createWecomChannel 从 ChannelDefinition 创建企业微信 Channel。
//
// 配置字段与 api/channel_registry.go 的 wecom schema 对应：
// robotId（BotID）/ secret（长连接密钥）/ botName（群内显示名）/ endpoint（可选覆盖）。
func (s *BotService) createWecomChannel(def dao.ChannelDefinition) (bot.Channel, error) {
	var raw map[string]any
	if def.Config != "" && def.Config != "{}" {
		if err := json.Unmarshal([]byte(def.Config), &raw); err != nil {
			return nil, fmt.Errorf("invalid wecom config JSON: %w", err)
		}
	}

	cfg := wecom.Config{}
	if v, ok := raw["robotId"]; ok {
		if s, ok := v.(string); ok {
			cfg.RobotID = s
		}
	}
	if cfg.RobotID == "" {
		return nil, fmt.Errorf("wecom channel: robotId is required")
	}
	if v, ok := raw["secret"]; ok {
		if s, ok := v.(string); ok {
			cfg.Secret = s
		}
	}
	if cfg.Secret == "" {
		return nil, fmt.Errorf("wecom channel: secret is required")
	}
	if v, ok := raw["botName"]; ok {
		if s, ok := v.(string); ok {
			cfg.BotName = s
		}
	}
	if v, ok := raw["endpoint"]; ok {
		if s, ok := v.(string); ok {
			cfg.Endpoint = s
		}
	}
	if v, ok := raw["allowCustomEndpoint"].(bool); ok {
		cfg.AllowCustomEndpoint = v
	}
	// captionWindowMs：「文字 + 文件」合并窗口（毫秒）。
	// 0 / 缺省 = 用 channel 默认（3s）；<0 = 关闭合并（接受双回复、零延迟）。
	if v, ok := raw["captionWindowMs"]; ok {
		if n := toInt(v); n != 0 {
			cfg.CaptionWindow = time.Duration(n) * time.Millisecond
		}
	}
	// 流式回复：先推「正在思考…」，出结果后原位替换（docs §9.2.9）。
	// 关掉则回到整段 aibot_send_msg。任何一步失败都会自动回退，不会丢消息。
	if v, ok := raw["streamReply"]; ok {
		if b, isBool := v.(bool); isBool {
			cfg.StreamReply = b
		}
	}
	if v, ok := raw["placeholderDelayMs"]; ok {
		if n := toInt(v); n > 0 {
			cfg.PlaceholderDelay = time.Duration(n) * time.Millisecond
		}
	}
	// 占位刷新间隔（毫秒）。0/缺省 = 5s；<0 关闭刷新。
	if v, ok := raw["placeholderRefreshMs"]; ok {
		if n := toInt(v); n != 0 {
			cfg.PlaceholderRefresh = time.Duration(n) * time.Millisecond
		}
	}
	// 边生成边推送的间隔（毫秒）。0/缺省 = 2s；<0 关闭增量推送
	// （只剩「正在思考…」+ 最终替换 —— 用户全程盲等，出结果才知道方向对不对）。
	if v, ok := raw["streamDeltaIntervalMs"]; ok {
		if n := toInt(v); n != 0 {
			cfg.StreamDeltaInterval = time.Duration(n) * time.Millisecond
		}
	}
	// 工具活动行（只显示工具名）。缺省 = 开：它填补的正是「在想但还没写正文」的空窗。
	if v, ok := raw["streamToolActivity"]; ok {
		if b, isBool := v.(bool); isBool {
			cfg.StreamToolActivity = b
		}
	} else {
		cfg.StreamToolActivity = true
	}
	// 轮次策略：bot 忙时新消息「打断旧轮」还是「注入当前轮」。
	// 非法值一律回退到默认（restart），不报错 —— 这只是体验开关，不是功能开关。
	if v, ok := raw["interruptPolicy"]; ok {
		if s, isStr := v.(string); isStr {
			switch strings.ToLower(strings.TrimSpace(s)) {
			case wecom.InterruptRestart, wecom.InterruptAppend:
				cfg.InterruptPolicy = strings.ToLower(strings.TrimSpace(s))
			}
		}
	}
	// 额外终止指令（在默认值之外追加，整句完全匹配才生效）。
	if v, ok := raw["stopCommands"]; ok {
		switch arr := v.(type) {
		case []any:
			for _, item := range arr {
				if s, isStr := item.(string); isStr && strings.TrimSpace(s) != "" {
					cfg.StopCommands = append(cfg.StopCommands, s)
				}
			}
		case []string:
			cfg.StopCommands = append(cfg.StopCommands, arr...)
		case string:
			// 表单里是逗号分隔的单行文本（registry 没有 list 类型）。
			for _, s := range strings.Split(arr, ",") {
				if s = strings.TrimSpace(s); s != "" {
					cfg.StopCommands = append(cfg.StopCommands, s)
				}
			}
		}
	}
	// 额外放行的媒体下载域名（逃生口：企微换桶名时不用等发版）。
	if v, ok := raw["mediaAllowedHosts"]; ok {
		switch arr := v.(type) {
		case []any:
			for _, item := range arr {
				if s, isStr := item.(string); isStr && strings.TrimSpace(s) != "" {
					cfg.MediaAllowedHosts = append(cfg.MediaAllowedHosts, strings.TrimSpace(s))
				}
			}
		case []string:
			for _, s := range arr {
				if s = strings.TrimSpace(s); s != "" {
					cfg.MediaAllowedHosts = append(cfg.MediaAllowedHosts, s)
				}
			}
		case string:
			// 表单里是逗号分隔的单行文本（registry 没有 list 类型）。
			for _, s := range strings.Split(arr, ",") {
				if s = strings.TrimSpace(s); s != "" {
					cfg.MediaAllowedHosts = append(cfg.MediaAllowedHosts, s)
				}
			}
		}
	}

	return wecom.NewChannel(def.Name, def.BotID, cfg), nil
}

// toTelegramDelta 把一条 EventBus 事件翻译成 Telegram 私聊增量。
//
// 与 toWecomDelta 同构：工具只取名字，不带参数/返回值（外部渠道）。
func toTelegramDelta(ev outbound.Event) (telegram.Delta, bool) {
	switch ev.Type {
	case outbound.EventLLMTextDelta:
		t, _ := ev.Data["text"].(string)
		if t == "" {
			return telegram.Delta{}, false
		}
		return telegram.Delta{Kind: telegram.DeltaText, Text: t}, true
	case outbound.EventLLMToolCall:
		name, _ := ev.Data["tool"].(string)
		if name == "" {
			return telegram.Delta{}, false
		}
		id, _ := ev.Data["toolCallId"].(string)
		return telegram.Delta{Kind: telegram.DeltaToolStart, ID: id, Text: name}, true
	case outbound.EventLLMToolResult:
		name, _ := ev.Data["tool"].(string)
		if name == "" {
			return telegram.Delta{}, false
		}
		id, _ := ev.Data["toolCallId"].(string)
		msg, _ := ev.Data["error"].(string)
		return telegram.Delta{Kind: telegram.DeltaToolDone, ID: id, Text: name, Failed: msg != ""}, true
	}
	return telegram.Delta{}, false
}

// toWecomDelta 把一条 EventBus 事件翻译成企微增量。
//
// ⚠️ 工具只取**名字**：input / output 里可能有绝对路径、命令行、URL，
// 企微是外部渠道，带上就等于把内部信息写进聊天记录。
func toWecomDelta(ev outbound.Event) (wecom.Delta, bool) {
	switch ev.Type {
	case outbound.EventLLMTextDelta:
		t, _ := ev.Data["text"].(string)
		if t == "" {
			return wecom.Delta{}, false
		}
		return wecom.Delta{Kind: wecom.DeltaText, Text: t}, true
	case outbound.EventLLMToolCall:
		name, _ := ev.Data["tool"].(string)
		if name == "" {
			return wecom.Delta{}, false
		}
		id, _ := ev.Data["toolCallId"].(string)
		return wecom.Delta{Kind: wecom.DeltaToolStart, ID: id, Text: name}, true
	case outbound.EventLLMToolResult:
		name, _ := ev.Data["tool"].(string)
		if name == "" {
			return wecom.Delta{}, false
		}
		id, _ := ev.Data["toolCallId"].(string)
		msg, _ := ev.Data["error"].(string)
		return wecom.Delta{Kind: wecom.DeltaToolDone, ID: id, Text: name, Failed: msg != ""}, true
	}
	return wecom.Delta{}, false
}

// toInt 将 interface{} 安全转换为 int。
func toInt(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case string:
		if i, err := strconv.Atoi(n); err == nil {
			return i
		}
	}
	return 0
}

// --- 子系统访问器 ---

// dreamRunRecordPath 返回指定 Bot 的梦境「最近一次运行」记录文件路径。
//
// 必须使用稳定路径：按需构建 bundle（bot 未运行）时 cron 文件会走临时目录，
// 但运行记录不能跟着走临时目录，否则 bot 未运行时运行状态页读不到历史。
// 与 cron 文件同目录，命名上紧邻 <botID>_dream.json，便于对照排查。
func dreamRunRecordPath(botID string) string {
	return fmt.Sprintf("data/cron/%s_dream_lastrun.json", botID)
}

// GetDreamingBundle 返回指定 Bot 的梦境巩固子系统（如果已启用）。
func (s *BotService) GetDreamingBundle(botID string) (*bot.DreamingBundle, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	bundle, ok := s.dreamingBundles[botID]
	return bundle, ok
}

// BuildDreamingBundleOnDemand 在 Bot 未启动的情况下按需构建梦境 bundle，
// 供「手动触发梦境」接口调试使用。返回 (nil, nil) 表示该 Bot 未启用 dreaming。
//
// 为维护单一事实来源，本方法与 StartBot 共用相同的构建逻辑
// （config.Builder + bot.CreateLLMBundle + bot.NewDreamingBundle）。
// cron 文件使用临时路径，避免为一次性触发创建持久 cron job。
// 调用方在完成触发后应调用 bundle.Stop() 释放资源（通常由 defer 处理）。
func (s *BotService) BuildDreamingBundleOnDemand(botID string) (*bot.DreamingBundle, error) {
	builder := config.NewBuilder(s.store, s.logger)
	dreamCfg := builder.GetDreamingConfig(botID)
	if !dreamCfg.Enabled {
		return nil, nil
	}

	llmBundle, err := bot.CreateLLMBundle(builder, botID)
	if err != nil {
		return nil, errs.Wrap(err, "build dreaming bundle: create llm bundle")
	}

	// 手动触发同样要过金钱额度：这里是真实的 LLM 花费，不能因为走「调试入口」
	// 就绕过预算。与 StartBot 共用进程级共享 state（全局维度跨 bot 累加、口径一致）。
	llmBundle.Main = s.wrapCostForBot(llmBundle.Main, botID, builder)
	// 还要进 token 统计（stats_usage_daily）：成本墙的「已用额度」是从 stats
	// 恢复的（RestoreBotFromStats / RestoreGlobalFromStats），只包 cost 不包 stats
	// 会让手动触发与定时任务的花费不进看板，也不参与下次恢复 —— 预算墙看到的
	// 已用金额会偏小，等于花了一笔墙看不见的钱。
	if s.statsRecorder != nil {
		llmBundle.Main = llm.NewStatsRecordingProvider(llmBundle.Main, s.statsRecorder, botID)
	}

	loc := builder.GetBotTimezoneLocation(botID)

	// 与定时路径一致的内部调用策略（reasoning_effort / 输出封顶）。
	botEffort := ""
	if def, derr := s.GetDefinition(botID); derr == nil && def != nil {
		botEffort = def.ReasoningEffort
	}
	internalPol := newBotInternalPolicy(s.store, s.logger, botID, botEffort, llmBundle)

	// 临时 cron 文件路径：一次性触发不应污染 data/cron/<botID>_dream.json
	cronFile := filepath.Join(os.TempDir(), "dream_trigger_"+botID+".json")
	dBundle := bot.NewDreamingBundle(
		memory.DreamConfig{
			Enabled:          dreamCfg.Enabled,
			Schedule:         dreamCfg.Schedule,
			JaccardThreshold: 0.9,
			// 与定时路径（StartBot）一致：跟随主模型配置的 maxTokens，不再写死 10000。
			MaxDreamTokens: llmBundle.MainDef.MaxTokens,
			Policy:         internalPol,
		},
		llmBundle.Main,
		llmBundle.MainDef.Model,
		loc,
		s.tp,
		s.logger,
		botID,
		cronFile,
		dreamRunRecordPath(botID),
		s.db,
	)
	if dBundle == nil {
		return nil, fmt.Errorf("dreaming bundle construction failed for bot %s", botID)
	}

	// 注入 Bot 自我画像提取器（仅用于画像蒸馏，不影响触发流程）
	botProfiler := memory.NewBotProfileProfiler(
		memory.BotProfileProfilerConfig{
			Provider: llmBundle.Main,
			Model:    &llm.Model{ID: llmBundle.MainDef.Model},
			// 与定时路径一致：跟随主模型 maxTokens（此前缺省退回 8192）。
			MaxTokens: llmBundle.MainDef.MaxTokens,
			Policy:    internalPol,
		},
		s.tp,
		s.logger,
	)
	dBundle.Manager.SetBotProfiler(botProfiler)
	dBundle.BotProfiler = botProfiler
	dBundle.Manager.SetOnBotProfileUpdated(func(bid string, result *memory.BotProfileResult) {
		if result == nil {
			return
		}
		s.logger.Infow("dreaming on-demand profile updated", "bot_id", bid, "personality", result.Personality)
	})
	return dBundle, nil
}

// GetCronManager 为指定 Bot 创建 cron.Manager（从 cron store 文件加载）。
func (s *BotService) GetCronManager(botID string) *cron.Manager {
	builder := config.NewBuilder(s.store, s.logger)
	loc := builder.GetBotTimezoneLocation(botID)
	cronFile := fmt.Sprintf("data/cron/%s_cron.json", botID)
	store := cron.NewStore(cronFile)
	return cron.NewManager(store, loc).WithLogger(s.logger)
}

// CreateLLMProvider 从配置创建 LLM Provider（用于 workflow 等全局子系统）。
// 选择第一个配置了 LLM 的 Bot 作为 provider 来源。
func (s *BotService) CreateLLMProvider() (llm.Provider, string, *config.ModelDef, error) {
	builder := config.NewBuilder(s.store, s.logger)
	defs, err := s.ListDefinitions()
	if err != nil {
		return nil, "", nil, errs.Wrap(err, "list definitions for LLM")
	}
	for _, def := range defs {
		bundle, err := bot.CreateLLMBundle(builder, def.ID)
		if err != nil {
			continue
		}
		md := bundle.MainDef
		return bundle.Main, bundle.MainDef.Model, &md, nil
	}
	return nil, "", nil, errs.New("no LLM provider available — configure at least one bot with an LLM")
}

// GetMemoryRepo 返回指定 bot 的 SQLite 记忆仓储（含 CompactScope 压缩能力）。
// bot 未运行时返回 (nil, false)。
func (s *BotService) GetMemoryRepo(botID string) (*storage.SQLiteRepository, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.memRepos[botID]
	return r, ok
}

// GetLLMBundle 返回指定 bot 的 LLM Bundle（provider + model），
// 供 /compact 等命令对聊天历史做 LLM 摘要。bot 未运行时返回 (nil, false)。
// LLMForJob 钉住当前快照，供一次手动压缩或通知使用。
// 这次任务里的调用保持这份参数；下一次任务再读最新快照。
func (s *BotService) LLMForJob(ctx context.Context, botID string) (context.Context, *bot.LLMBundle, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.RLock()
	b, ok := s.llmBundles[botID]
	slot := s.llmSlots[botID]
	s.mu.RUnlock()
	if !ok || b == nil {
		return ctx, nil, false
	}
	snap := bot.LLMSnapshotFrom(ctx)
	if snap == nil && slot != nil {
		snap = slot.Current()
		if snap != nil {
			ctx = bot.WithLLMSnapshot(ctx, snap)
		}
	}
	if snap == nil {
		return ctx, b, true
	}
	cp := *b
	cp.MainDef = snap.MainDef
	cp.LightDef = snap.LightDef
	cp.VisionDef = snap.VisionDef
	return ctx, &cp, true
}

func (s *BotService) GetLLMBundle(botID string) (*bot.LLMBundle, bool) {
	s.mu.RLock()
	b, ok := s.llmBundles[botID]
	slot := s.llmSlots[botID]
	s.mu.RUnlock()
	if !ok || b == nil {
		return nil, false
	}
	snap := bot.LLMSnapshotFrom(context.Background())
	if snap == nil && slot != nil {
		snap = slot.Current()
	}
	if snap == nil {
		return b, true
	}
	cp := *b
	cp.MainDef = snap.MainDef
	cp.LightDef = snap.LightDef
	cp.VisionDef = snap.VisionDef
	return &cp, true
}

// EventBus 返回事件总线。
func (s *BotService) EventBus() outbound.EventBus {
	return s.eventBus
}

// ============================================================================
// 工具输出落盘指针（借鉴 opencode 的 token 优化）
// ============================================================================

// maxOffloadFiles 单个 bot 的落盘目录文件数上限。超过则清理最旧的若干，
// 避免长期运行无限增长（落盘文件是一次性中间产物，过期即无用）。
const maxOffloadFiles = 200

// buildToolOutputOffloadSink 构造落盘指针接收器：把完整工具输出经 sandbox 写入
// bot 工作空间（docker 模式写入容器内 volume 的 /data/<subdir>/<id>.txt，local 模式
// 写入宿主目录），返回工作空间相对路径。子 agent（spawn 派生的 sub-agent）的 read
// 工具同样在 sandbox 内执行，据此相对路径即可读到——从而把深挖代码的完整 dump
// 隔离在子 agent 上下文，主上下文只留预览+指针。任何失败都返回 error，由截断层
// fail-safe 退化成纯 head+tail 截断。
func buildToolOutputOffloadSink(wm *sandbox.BotWorkspaceManager, subdir string) llm.ToolOutputOffloadSink {
	var mu sync.Mutex // 串行化同 bot 的落盘 + 清理，避免并行工具调用竞争同一目录。
	return func(botID, toolCallID string, content []byte) (string, error) {
		// 工具调用 ID 由模型下发，可能含路径分隔符或 ".."，必须净化避免穿越出 subdir。
		fname := filepath.Base(toolCallID)
		if fname == "" || fname == "." || fname == string(os.PathSeparator) {
			return "", fmt.Errorf("invalid toolCallID for offload: %q", toolCallID)
		}
		rel := filepath.Join(subdir, fname+".txt")
		mu.Lock()
		defer mu.Unlock()
		// 经 sandbox 写入：docker 模式落到容器内 named volume（/data），local 模式落宿主目录。
		// 主进程不直接操作系统隔离的文件系统，子 agent 的 read 才能在同一 sandbox 内读到。
		if err := wm.WriteToolOutput(botID, rel, content); err != nil {
			return "", err
		}
		wm.PruneToolOutput(botID, subdir, maxOffloadFiles)
		return rel, nil
	}
}

// ============================================================================
// userMessageEventWriter — 入站用户消息事件流写入器
// ============================================================================

// userMessageEventWriter 实现 stages.UserMessageEventWriter：把摄取到的入站用户消息
// 写入 user_message_events 表，作为 dreaming 回灌（backfill）的权威数据源，
// 取代此前直接扫 chat_messages 的做法（根治回灌陷阱）。
type userMessageEventWriter struct {
	db *gorm.DB
}

// WriteUserMessageEvent 将一条已摄取的入站用户消息持久化到事件流。
func (w *userMessageEventWriter) WriteUserMessageEvent(ctx context.Context, msg stages.CapturedUserMessage) error {
	if w.db == nil {
		return nil
	}
	rec := dao.UserMessageEvent{
		BotID:     msg.BotID,
		Channel:   msg.Channel,
		UserID:    msg.UserID,
		MessageID: msg.MessageID,
		Content:   msg.Content,
		CreatedAt: time.Now(),
	}
	return w.db.WithContext(ctx).Create(&rec).Error
}

// isEngagementProactive 判定当前 envelope 是否由 engagement 子系统升级而来的
// 「伪提及」（Mentioned=true 但 bot 是主动决定参与，而非真人显式 @）。
// 被动回复门控必须排除这类情况——engagement 主动插话不属于「被 @ 回复」。
func isEngagementProactive(env *core.Envelope) bool {
	if v, ok := env.Get("engagement.proactive"); ok {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return false
}

// pureRenoteEnrichFn 是 pure-renote enricher 的逻辑体：入站消息被标记为纯 Renote 时，
// 设硬权限抑制（不可被模型 REPLY_CONTROL send:true 覆盖），避免对纯 Renote 发起注定失败的回复。
// 抽成包级函数便于单测（见 pure_renote_enricher_test.go）。
func pureRenoteEnrichFn(ctx context.Context, env *core.Envelope) error {
	if env.Message.Metadata == nil {
		return nil
	}
	if isPure, _ := env.Message.Metadata[core.MetaIsPureRenote].(bool); isPure {
		env.Set(core.KVSuppressReply, true)
		env.Set(core.KVSuppressReplyReason, core.KVSuppressReasonPureRenote)
	}
	return nil
}

// inboundSessionID 为一条入站消息派生其「会话历史」session ID 与会话类型。
//
// 返回 (数字会话 id, session_kind, ok)。Misskey 公开 timeline 旁听返回 ok=false
// （不建会话、不落库）；只有被 @ / 被回复 / 私信才建 per-user 会话。
//
// 覆盖 Telegram 与 Misskey 两个外部渠道；其它来源（Web 已自行处理 / 心跳 / cron /
// 反应）返回 ok=false 跳过。
//
// ⚠️ D6 变更（2026-09-29）：返回值从字符串 `"tg:<chatID>"` 改为 **chat_sessions 的数字 ID**。
//
// 原因：字符串 id 下 `chat_sessions` 里根本没有对应行（实测 364 条全是孤儿），于是
// Web 列表列不出、`touchSessionAfterSave` 因非数字直接 return（last_msg_at /
// message_count / 自动标题永不更新）、`handleDeleteSession` 按数字 id 删消息删不干净。
//
// 会话行按 external_key 查/建（dao.ResolveSession），与 backfill 迁移共用同一唯一键
// —— 迁移已跑则命中同一行，迁移没跑也收敛到同一行。
//
// ⚠️ 解析失败时**必须**返回 ok=false，绝不回退成旧的字符串 id：
// 存量已迁成数字 id，落回字符串会造出新的孤儿会话，且 Bot 从此读不到历史
// （LoadContextBySession 按数字 id 查）——宁可本轮不注入历史，也不能污染会话身份。
func (s *BotService) inboundSessionID(msg *core.Message) (string, string, bool) {
	if msg.BotID == "" || msg.Channel == "" {
		return "", "", false
	}

	var key, kind, status string
	switch ct, _ := msg.Metadata["channel_type"].(string); ct {
	case "telegram":
		// 一个 chat（私聊或群聊）即一个会话：私聊的 chatID 即对话双方，
		// 群聊的 chatID 对全群共享，从而「整群共享一条历史」。
		key, kind = dao.TelegramChatKey(msg.Channel), dao.TelegramSessionKind(msg.Channel)
	case "misskey":
		key, kind, status = misskeySessionTarget(msg)
	case "mastodon":
		key, kind, status = mastodonSessionTarget(msg)
	case "wecom":
		key, kind, status = wecomSessionTarget(msg)
	default:
		return "", "", false
	}
	if key == "" || kind == "" {
		return "", "", false
	}

	sess, err := dao.ResolveSessionWithStatus(s.db, msg.BotID, key, kind, "", status)
	if err != nil {
		if s.logger != nil {
			s.logger.Errorw("resolve inbound session failed, skip chat history",
				"bot", msg.BotID, "channel", msg.Channel, "trace", msg.TraceID, "err", err)
		}
		return "", "", false
	}
	return strconv.FormatUint(sess.ID, 10), kind, true
}

// misskeySessionTarget 判定 Misskey 入站消息的会话归属。
//
// `msg.Channel` 由 `misskeyIngressChannelID` 产出，只有两种取值：
//   - `misskey:timeline`：未被 @ 的公开时间线广播（旁听）→ **不建会话**
//   - `<userID>`：被 @ / 被回复 / 私信 → 按对端用户聚合
//
// ⚠️ timeline 旁听**跳过**（返回空 key）：它是互不相识的人的公开广播（实测占入站
// 75%+），既不能当多轮对话喂给 LLM（跨用户串扰），也不值得为旁听流量建会话/落库。
// Bot 仍可对 timeline 事件做 lurk/即时反应；只是没有 chat_sessions / chat_messages。
// S2 若要做 fork reclaim，应在「有人回复 Bot 出站 note」时再建 thread，而不是先囤
// 全部 timeline。
//
// ⚠️ 被 @ / 被回复目前也按 userID 聚合（`misskey:dm:<uid>`）而非 thread：thread 需要
// `ResolveThreadRoot` + 入站 fork（I7 / D12），属 S2。S2 上线后这部分会再切成
// `misskey:thread:<root>`，届时按 external_key 迁移即可（一次 UPDATE，无歧义）。
func misskeySessionTarget(msg *core.Message) (key, kind, status string) {
	if msg.Channel == "misskey:timeline" {
		return "", "", ""
	}
	return dao.MisskeyDMKey(msg.Channel), dao.KindDirect, ""
}

// mastodonSessionTarget 判定 Mastodon 入站消息的会话归属。
//
// 与 misskeySessionTarget 完全对等：`msg.Channel` 由 `mastodonIngressChannelID`
// 产出，只有两种取值——
//   - `mastodon:timeline`：未被 @ 的公开时间线广播（旁听）→ **不建会话**
//   - `<accountID>`：被 @ / 被回复 / direct 私信 → 按对端账号聚合
func mastodonSessionTarget(msg *core.Message) (key, kind, status string) {
	if msg.Channel == "mastodon:timeline" {
		return "", "", ""
	}
	return dao.MastodonDMKey(msg.Channel), dao.KindDirect, ""
}

// wecomSessionTarget 判定企业微信入站消息的会话归属。
//
// msg.Channel 由 channel/wecom 产出，只有两种取值：
//   - `wecom:chat:<chatid>`：群聊 → 整群共享一条历史（与 Telegram 群聊同构）
//   - `wecom:dm:<userid>`：单聊 → 按对端用户聚合
//
// ⚠️ 群聊走 KindGroup 而不是 KindDirect：群里多个人在跟同一个机器人说话，
// 按群聚合才是对的模型（Telegram 就是这么做的）；按人聚合会让 bot 看不见别人说过什么。
// ⚠️ 没有「旁听/不建会话」的分支：企业微信没有公开时间线，收到的每条消息都是
// 有人在对机器人说话，全部建会话。
//
// ⚠️ 前缀用 wecom.PrefixChat 而不是字面量：同一批前缀还承担着出站寻址，
// 两处各写一份会在改动时静默分裂会话（external_key 变了 → 历史读不到）。
func wecomSessionTarget(msg *core.Message) (key, kind, status string) {
	if strings.HasPrefix(msg.Channel, wecom.PrefixChat) {
		return msg.Channel, dao.KindGroup, ""
	}
	return msg.Channel, dao.KindDirect, ""
}

// buildQuoteBlock 把「引用回复」中被引用的上文渲染成引用块前缀。
// Telegram 渠道在 metadata 写入 reply_to_text（被引用原文）与 reply_to_from（被引用者昵称）。
// 用于让模型看到被引用的上文——否则模型只看到当前这句话，语境断层（问题：引用回复看不到内容）。
func buildQuoteBlock(meta map[string]any) string {
	if meta == nil {
		return ""
	}
	rt, _ := meta["reply_to_text"].(string)
	rt = strings.TrimSpace(rt)
	if rt == "" {
		return ""
	}
	if from, _ := meta["reply_to_from"].(string); from != "" {
		return fmt.Sprintf("[引用 %s 的消息]\n%s", from, rt)
	}
	return fmt.Sprintf("[引用消息]\n%s", rt)
}

// inboundAttachmentsToParts 把入站消息里的多模态附件转为 llm 多模态 part，
// 供「支持多模态的主模型」直接消费：image → ImagePart，audio/video → FilePart。
// 非多模态类型（file）不在此转换——文件类由 channel 层写工作空间并给路径，
// 模型经 read_file 读取（见 channel/telegram acquireInboundFile）。
func inboundAttachmentsToParts(msg *core.Message) []llm.MessagePart {
	var parts []llm.MessagePart
	for _, att := range core.GetAttachments(msg) {
		if !core.IsMultimodalType(att.Type) {
			continue
		}
		uri := att.DataURI()
		if uri == "" {
			continue
		}
		if core.IsImageType(att.Type) {
			parts = append(parts, llm.ImagePart{Image: uri, MediaType: att.MimeType})
		} else {
			// audio / video 作为 FilePart 透传（部分 provider 支持内联媒体）
			parts = append(parts, llm.FilePart{Data: uri, MediaType: att.MimeType, Filename: att.Filename})
		}
	}
	return parts
}

// sanitizeInboundFilename 把入站文件名规整为安全的工作空间文件名：
// 去掉路径分隔与父目录逃逸、过滤不可打印字符、限制长度。validatePath 会再做一次防逃逸校验。
func sanitizeInboundFilename(name string) string {
	base := filepath.Base(name)
	if base == "" || base == "." || base == string(filepath.Separator) {
		base = "file"
	}
	// 去掉路径分隔（防 ../ 逃逸；validatePath 也会再校验）
	base = strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(base)
	var b strings.Builder
	for _, r := range base {
		if r > 0x1f && r != 0x7f {
			b.WriteRune(r)
		}
	}
	clean := b.String()
	if clean == "" {
		clean = "file"
	}
	const maxLen = 120
	if len(clean) > maxLen {
		ext := filepath.Ext(clean)
		clean = clean[:maxLen-len(ext)] + ext
	}
	return clean
}

// workflowContinuationAckStage 在续跑回合跑完后确认续跑：清除工作流持久化的 NeedsContinuation，
// 使之后的重启不再把早已续跑过的工作流重新注入（见 workflow.Manager.recoverContinuations）。
// ctx 已取消（停机打断）时不确认，重启后仍可补注入一次。
func (s *BotService) workflowContinuationAckStage() core.Stage {
	return &core.StageFunc{
		StageName: "workflow-continuation-ack",
		Fn: func(ctx context.Context, env *core.Envelope) (*core.Envelope, error) {
			if env == nil || env.Message.Metadata == nil {
				return env, nil
			}
			wfID, _ := env.Message.Metadata[metaKeyWorkflowContinuation].(string)
			if wfID == "" || ctx.Err() != nil {
				return env, nil
			}
			if mgr := s.WorkflowEngine(env.Message.BotID); mgr != nil {
				mgr.ConfirmContinuation(wfID)
			}
			return env, nil
		},
	}
}

// truncateRunesStr 按 rune 截断并追加省略号。
func truncateRunesStr(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// workflowContinuationText 生成注入会话的续跑指令文本。
func workflowContinuationText(wf *workflow.Workflow) string {
	done := 0
	for _, n := range wf.Nodes {
		if n.Status == workflow.NodeCompleted {
			done++
		}
	}
	text := fmt.Sprintf(
		"System notice: workflow %s previously submitted via the task tool has completed (%d total nodes, %d completed). ",
		wf.ID, len(wf.Nodes), done,
	)
	if wf.Status != workflow.WorkflowCompleted {
		// 失败 / 终止的工作流不能说成「已执行完成」，否则 agent 会向用户报喜。
		text = fmt.Sprintf(
			"System notice: workflow %s previously submitted via the task tool has finished but did NOT succeed (status: %s, %d total nodes, %d completed). ",
			wf.ID, wf.Status, len(wf.Nodes), done,
		)
		if e := strings.TrimSpace(wf.Error); e != "" {
			text += "Error: " + truncateRunesStr(e, 300) + ". "
		}
		text += fmt.Sprintf(
			"Original user requirement: %s. Inspect each node's actual output and failure reason with task_detail, "+
				"and report honestly to the user what succeeded and what failed; do NOT claim the task is completed. "+
				"Reply in Chinese (中文) by default — if the user's original requirement is in another language, match theirs.",
			wf.Requirement,
		)
	} else if wf.GoalMode {
		// GoalMode 工作流已自主把任务执行完，续跑只需汇报产出，切勿重跑任务——
		// 否则 agent 会重新实现整个需求，撞上 LLM stage 15 分钟硬超时（墙钟上限），
		// 导致回复永不落库（2026-09-02 线上实证：wf-d4778e9bf34a2004f3cea7e1 续跑
		// 跑满 15 分钟被 orchestrate hard-timeout 掐死，session 9 始终无回复）。
		text += fmt.Sprintf(
			"This workflow autonomously completed the user's requirement in GoalMode: %s. "+
				"Based directly on the actual outputs of its nodes, give the user a concise summary "+
				"(what was done, which files/paths hold the key deliverables, and any remaining items); do NOT re-execute the task. "+
				"Reply in Chinese (中文) by default — if the user's original requirement is in another language, match theirs.",
			wf.Requirement,
		)
	} else {
		text += fmt.Sprintf(
			"Based on the actual outputs of the workflow nodes, continue fulfilling the user's original requirement: %s. "+
				"If the requirement is already satisfied by the workflow results, give the user a concise summary; if further steps are needed, proceed directly. "+
				"Reply in Chinese (中文) by default — if the user's original requirement is in another language, match theirs.",
			wf.Requirement,
		)
	}

	if len(wf.Caveats) > 0 {
		text += " Caveats (must be reported honestly to the user, do not omit them): " +
			strings.Join(wf.Caveats, "; ") + "."
	} else if wf.PlanPartial {
		text += " Warning: the workflow DAG was partially salvaged from truncated analyzer output on the final attempt; some originally planned steps may be missing—verify completeness and mention this caveat to the user."
	}

	return text
}

// storeInt reads an int setting (def when the store is absent or unset).
func (s *BotService) storeInt(key string, def int) int {
	if s.store == nil {
		return def
	}
	return s.store.GetInt(key, def)
}

// storeFloat reads a float setting (def when the store is absent or unset).
func (s *BotService) storeFloat(key string, def float64) float64 {
	if s.store == nil {
		return def
	}
	return s.store.GetFloat64(key, def)
}

// startDailyDigest runs the daily digest of passive listen scopes for a bot.
func (s *BotService) startDailyDigest(ctx context.Context, botID string, repo *storage.SQLiteRepository, bundle *bot.LLMBundle, pol *llm.InternalPolicy) {
	if repo == nil || bundle == nil || bundle.Main == nil {
		return
	}
	var loc *time.Location
	if s.store != nil {
		b := config.NewBuilder(s.store, s.logger)
		// not GetBotTimezoneLocation: its fallback is time.Local (UTC in the container)
		loc = storage.DigestLocation(b.GetBotTimezone(botID))
		switch v := strings.TrimSpace(s.store.GetString(config.KeyMemoryListenScopes, "")); v {
		case "":
			core.SetListenChannelsOverride(nil)
		case "none":
			core.SetListenChannelsOverride([]string{})
		default:
			core.SetListenChannelsOverride(strings.Split(v, ","))
		}
	}
	if len(core.ListenChannels()) == 0 {
		return
	}
	d := storage.NewDailyDigester(repo, storage.DailyDigestConfig{
		Provider:      bundle.Main,
		Model:         &llm.Model{ID: bundle.MainDef.Model},
		BotID:         botID,
		Location:      loc,
		MaxChars:      s.storeInt(config.KeyMemoryDigestMaxChars, storage.DefaultDigestMaxChars),
		MaxInputChars: s.storeInt(config.KeyMemoryDigestMaxInputChars, storage.DefaultDigestMaxInputChars),
		BacklogDays:   s.storeInt(config.KeyMemoryDigestBacklogDays, storage.DefaultDigestBacklogDays),
		MaxTokens:     bundle.MainDef.MaxTokens,
		Policy:        pol,
	}, s.logger)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.logger.Errorw("daily digest panic", "bot_id", botID, "err", r)
			}
		}()
		d.Run(ctx, 15*time.Minute)
	}()
}

// lightModelFor is the model id of the bot's light provider, when one is configured.
func lightModelFor(bundle *bot.LLMBundle) *llm.Model {
	if bundle == nil || bundle.Light == nil || bundle.LightDef.Model == "" {
		return nil
	}
	return llm.ChatModel(bundle.LightDef.Model)
}
