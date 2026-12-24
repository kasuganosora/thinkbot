package workflow

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/trace"
	noop_trace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	agenttools "github.com/kasuganosora/thinkbot/agent/tools"
	"github.com/kasuganosora/thinkbot/config"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
	"github.com/kasuganosora/thinkbot/util/log"
)

// ============================================================================
// Wire — 组合根
//
// 对齐 bot.SetupSkills 模式，提供统一的 Setup 函数。
// 上层（如 agent/bot/bot.go）只需调用 Setup + RegisterTools。
// ============================================================================

// WireConfig 是 Setup 的配置参数。
type WireConfig struct {
	// Provider LLM Provider（从主 Agent 的 LLMBundle 继承）。
	Provider llm.Provider

	// Model 模型名称（如 "glm-5.2"）。
	Model string

	// DB 数据库实例（可为 nil，则使用纯内存模式）。
	DB *gorm.DB

	// Logger 日志器（可为 nil，则使用 noop logger）。
	Logger *zap.SugaredLogger

	// TracerProvider OpenTelemetry TracerProvider（可为 nil，则使用 noop）。
	TracerProvider trace.TracerProvider

	// MaxParallel 默认最大并行度（可选，默认 3）。
	// 已废弃：改由 config.Store 管理，此处保留向后兼容。
	// 当 Store 为 nil 时，MaxParallel > 0 才生效。
	MaxParallel int

	// SAOpts SubAgent 默认选项（可选）。
	SAOpts []subagent.Option

	// Store 全局配置中心（可为 nil，则使用 config.DefaultWorkflowConfig()）。
	Store *config.Store

	// ModelDef 当前工作流使用的主模型定义（来自 LLM bundle 的 MainDef）。
	// 分析器最大输出 token 的唯一来源：直接取模型自身的 MaxTokens，
	// 换模型即自动跟随，不存在第二处配置。
	// 可为空（nil ModelDef）。没有模型上限时不发明一个数字，请求里省略 max_tokens。
	ModelDef *config.ModelDef

	// BindLiveModel 在每次分析/自愈调用开始时读取当前生效模型。
	// 调用方已经钉住快照时保持那一份（进行中的回合不换参数）。
	// 没钉住时钉上当时的最新快照，只覆盖这一次调用，不是整条工作流一个事务。
	// 返回模型 ID 和最大输出。分析器温度不从这里取，它是全局配置。
	BindLiveModel func(ctx context.Context) (context.Context, string, int)

	// InternalPolicy 内部调用策略（可为 nil）：workflow 自愈诊断的 reasoning_effort / 输出封顶。
	InternalPolicy *llm.InternalPolicy

	// EventBus 旁路事件总线（可为 nil，则不发布事件）。
	// Web SSE 订阅端通过 workflow_id 订阅实时进度事件。
	EventBus outbound.EventBus

	// ToolMgr 主 Agent 的工具解析器（可选）。
	// 非 nil 时，workflow 引擎内部的 SubAgent（需求分析 / 节点执行 / 审查）
	// 将继承主 Agent 在 SubAgent 场景下可用的工具（exec / 读 / 写 / 列目录 / 搜索等），
	// 从而能像主 Agent 的 SubAgent 一样操作工作空间——例如「审查并修复代码」类目标模式
	// 任务可真正读取仓库、运行 go build/vet、落地修改，而非只会「缺少源代码」地空谈。
	// 经 scope 自动排除 workflow 与 spawn 工具，不会形成「子 Agent 再触发工作流 / 再 spawn」
	// 的套娃；记忆工具同为 private/group scope，亦被排除，避免工作流污染长期记忆。
	// nil 表示保持旧行为（纯 LLM，无工具），即本修复前的状态。
	ToolMgr *agenttools.ToolManager

	// ToolBotID 解析工具时使用的 BotID，决定内部 SubAgent 操作哪个 bot 的工作空间。
	// 通常传当前 bot 的 id，使其与主 Agent 共用同一 per-bot 沙箱（同一份仓库/目录）。
	ToolBotID string

	// LogFilePath is the application log the self-heal diagnosis should read.
	// Empty uses the path recorded when logging was initialized.
	LogFilePath string

	// CompactionLimits returns the active model's context window and max output.
	// Nil falls back to ModelDef. Used as the subagent compactor's limit source.
	CompactionLimits func(ctx context.Context) (contextLen, outputReserve int)

	// SummaryTarget returns the optional light model for compaction summaries.
	// Nil, or a nil result, keeps summaries on the main model.
	SummaryTarget func(ctx context.Context) *llm.CompactionSummaryTarget

	// ToolChannel 内部 SubAgent 解析工具时使用的平台上下文（决定 toolperm 按哪套
	// 平台规则评估）。为空时默认 "web"——绝大多数 bot 在 web 平台有 `*` 全开规则
	// （SeedWebDefault 惰性播种），工作空间工具（exec/读/写/列目录等）因此被放开，
	// 使「审查并修复代码」类节点能真正操作仓库。
	//
	// 为什么要带平台而非留空：历史上 baseCtx 只带 BotID（platform 为空），toolperm 的
	// Evaluate 在「该平台无规则」分支会拒绝一切敏感工具（命令/文件/联网），于是 workflow
	// 子代理只能拿到基础工具（如 sandbox_health），表现为节点自报「缺少文件系统工具」。
	// 带上 web 平台后，敏感非发言工具按 web 的 `*` 规则放行，同时发帖工具仍被
	// toolperm 的 isSubagent 安全闸拦截（见 toolperm/service.go 的 allow）。
	//
	// 若 bot 的 web 规则刻意收紧密感工具，其 workflow 子代理会随之受限——这符合预期
	// （workflow 应遵守 bot 的工具策略，而非绕过）。
	ToolChannel string

	// SkillCatalog 可选回调：返回当前 bot 已启用技能的轻量摘要目录（供 Analyzer 按白名单为节点绑定技能）。
	// 为 nil 时不向 Analyzer 暴露技能目录，保持向后兼容。
	SkillCatalog func() []WorkflowSkillSummary

	// SkillVerification 可选回调：按技能名列表返回非空的 ## Verification 检查段落
	// （用于 Review 阶段注入到 user prompt 围栏块中，不污染静态 system prompt）。
	SkillVerification func(names []string) map[string]string
}

// WorkflowSkillSummary 是向工作流 Analyzer 暴露的轻量技能摘要，解耦 workflow 与 skill 包。
type WorkflowSkillSummary struct {
	Name          string
	Description   string
	PlanningNotes string
}

// EngineConfig 是从 config.Store 解析出的引擎运行时配置。
// 由 Setup() 内部创建，传递给 Analyzer / Scheduler / Executor。
type EngineConfig struct {
	MaxParallel         int
	MaxRetries          int
	MaxIterations       int
	RetryInitial        time.Duration
	RetryMax            time.Duration
	ScheduleInterval    time.Duration
	AnalyzerTemperature float64
	AnalyzerMaxTokens   int
	BindLiveModel       func(ctx context.Context) (context.Context, string, int)
	// AnalyzerStuckTimeout 需求分析器流式 LLM 调用的卡死看门狗阈值。
	// 0 表示使用 subagent 包默认（180s）。由 DelegateStream 读取，作为「判卡死」阈值；
	// 硬上限 = 该值 ×10（subagent.delegateHardTimeoutFactor=10，派生不写死）。看门狗判断真卡死而非固定超时。
	AnalyzerStuckTimeout time.Duration
	// AnalyzerMaxDuration 需求分析阶段「整轮总时长上限」。
	// 兜底防止 GLM 退化时分析器无限重试把「分析中」拖成数十分钟黑洞；
	// 超过该时长分析阶段整体失败（明确报错），前端可立即看到结果而非一直转圈。
	AnalyzerMaxDuration time.Duration
	// GoalMaxIterations 目标模式（闭环循环）全局最大迭代轮数。0 表示代码兜底默认 5。
	GoalMaxIterations int
	// DefaultToolProfile 分析器未为节点声明工具档位时使用的默认档位。
	// 空串视为 "full"（不过滤）。非法值在解析时报错，不静默降级。
	// 默认 full 是刻意的：并行节点改代码是核心能力，一刀切降级会废掉它；
	// 配置化是为了日后能在不改码的前提下收紧默认值。
	DefaultToolProfile string
	// InternalPolicy 内部调用策略（workflow_heal 诊断的 reasoning_effort / 输出封顶；nil = 不发）。
	InternalPolicy *llm.InternalPolicy
	// AnalyzerModel 分析器 / 自愈诊断所用模型 ID（用于 reasoning_effort 词表映射）。
	AnalyzerModel string
	// ReviewTimeout is the wall-clock cap for one review iteration.
	// 0 uses the built-in default (30 minutes).
	ReviewTimeout time.Duration
	// LogFilePath is the application log file shown to the self-heal diagnosis.
	// Empty means no log file is configured; the prompt must not invent a path.
	LogFilePath string
	// DisableWriteSerialization disables workspace write-lock serialization when true.
	// Zero value (false) keeps write serialization enabled by default.
	DisableWriteSerialization bool
	// MaxTotalNodeAttempts caps cumulative execution attempts for a single node across
	// resumes/recoveries. 0 uses the built-in default (12).
	MaxTotalNodeAttempts int
	// SkillCatalog returns enabled skill summaries for analyzer node-skill binding.
	SkillCatalog func() []WorkflowSkillSummary
}

// Setup 创建并装配工作流引擎的所有组件。
//
// 反嵌套设计：此函数创建的 SubAgentManager 是 workflow 引擎私有的，
// 不经过主 Agent 的 ToolManager，因此 workflow 内部的 SubAgent 无法
// 访问 workflow 工具，避免无限嵌套。主 Agent 的 ToolManager 通过
// RegisterTools 注册的是工具入口，调用 Submit 后进入异步执行管道，
// 而执行管道内的 SubAgent 是隔离的。
//
// 返回：
//   - *Manager: 工作流管理器（统一入口）
//   - *subagent.SubAgentManager: SubAgent 管理器（调用方需在适当时机调用 CloseAll）
//
// 使用示例：
//
//	wfMgr, saMgr := workflow.Setup(workflow.WireConfig{
//	    Provider:       bundle.Main,
//	    Model:          bundle.MainDef.Model,
//	    DB:             gormDB,
//	    Logger:         logger,
//	    TracerProvider: tp,
//	    Store:          configStore,
//	})
//	defer saMgr.CloseAll()
//	workflow.RegisterTools(toolMgr, wfMgr)
func Setup(cfg WireConfig) (*Manager, *subagent.SubAgentManager) {
	tp := cfg.TracerProvider
	if tp == nil {
		tp = noop_trace.NewTracerProvider()
	}
	// WireConfig 文档承诺 Logger 可为 nil（走 noop），但此前并未兜底——
	// Setup 内多处直接 cfg.Logger.Infow/Warnw，nil 时会 panic。补齐契约。
	if cfg.Logger == nil {
		cfg.Logger = zap.NewNop().Sugar()
	}

	// 从 config.Store 读取引擎配置，Store 为 nil 时使用默认值
	ec := resolveEngineConfig(cfg.Store, cfg.MaxParallel, cfg.ModelDef)
	ec.InternalPolicy = cfg.InternalPolicy
	ec.AnalyzerModel = cfg.Model
	ec.BindLiveModel = cfg.BindLiveModel
	ec.SkillCatalog = cfg.SkillCatalog
	ec.LogFilePath = cfg.LogFilePath
	if ec.LogFilePath == "" {
		ec.LogFilePath = log.ActiveLogFile()
	}

	// 1. SubAgent 管理器
	// 默认输出上限跟随当前模型配置（如 glm-5.2=128K）；analyzer 显式传的 cap 会覆盖此默认。
	saOpts := cfg.SAOpts
	if cfg.ModelDef != nil && cfg.ModelDef.MaxTokens > 0 {
		saOpts = append(saOpts, subagent.WithMaxTokens(cfg.ModelDef.MaxTokens))
	}
	saMgr := subagent.NewSubAgentManager(cfg.Provider, cfg.Model, saOpts...)

	// 代码类任务（读多文件 + go build/vet + 多轮修改）放宽单步预算，
	// 且子 Agent 重任务常超默认 120s，放宽委托超时到 10 分钟（对齐主 Agent 子 Agent）。
	//
	// 这两项**必须无条件执行**（2026-08-04 修复）：
	// 它们原先写在下面的 `if cfg.ToolMgr != nil` 分支内，导致 workflow_service
	// 那个实例（ToolMgr=nil，服务于启动 Recover / Sweeper / UI 重试）保持120s 默认值。
	// 后果：同一条工作流被 Recover 从bot 侧实例接管后，委托超时从 10min骤降到 120s，
	// 线上出现 30 次 elapsed=120.000s 的硬超时。超时预算与「有没有工具」无关。
	saMgr.SetDefaultToolSteps(25)
	saMgr.SetDelegateTimeout(10 * time.Minute)
	// Auto-compact uses the active model's context window and the configured
	// trigger cap. The package default assumes a 64k window and compacts at
	// 44k even on large-context models, which busts the prompt cache and
	// makes exploration re-read files in a loop.
	saMgr.SetAutoCompact(true)
	saMgr.SetCompactionFactory(subagentCompactionFactory(cfg))
	if cfg.SummaryTarget != nil {
		saMgr.SetSummaryTarget(cfg.SummaryTarget)
	}

	// 若提供了主 Agent 工具解析器，让 workflow 内部 SubAgent 继承工作空间工具，
	// 使其能像主 Agent 的 SubAgent 一样读文件、跑命令、改代码（如「审查并修复代码」）。
	// workflow 工具（scope=private/group）与 spawn 工具在 IsSubagent 场景被自动排除，
	// 不会形成套娃；记忆工具同为 private/group，亦被排除，避免工作流污染长期记忆。
	if cfg.ToolMgr != nil {
		// 内部 SubAgent 解析工具时带上平台上下文（默认 web），使其按该平台的 toolperm
		// 规则评估——web 的 `*` 规则放开工作空间工具，节点才能真正 exec/读写。
		// 平台为空会落到「敏感工具默认禁止」分支，导致节点自报「缺少文件系统工具」。
		channel := cfg.ToolChannel
		if channel == "" {
			channel = "web"
		}
		saMgr.SetToolResolver(cfg.ToolMgr, agenttools.ToolSessionContext{BotID: cfg.ToolBotID, Channel: channel})
		cfg.Logger.Debugw("workflow engine: tool resolver attached to internal subagents",
			"botID", cfg.ToolBotID, "channel", channel)
	} else {
		// 静默降级是故障的温床——这次没有日志，排查耗掉了大半天。
		// 内部 SubAgent 拿不到工具时，代码/文件类任务只能产出「计划」而非「结果」，
		// 表现为审查反馈「产物仅包含初步调查计划，并未执行实际任务」。
		cfg.Logger.Warnw("workflow engine: no tool resolver provided, internal subagents cannot touch the workspace",
			"impact", "code/file tasks will only produce plans, not actual results",
			"hint", "pass WireConfig.ToolMgr (see api/botservice.go) or reuse the bot-side engine")
	}

	// 2. 持久化仓储
	repo := NewRepository(cfg.DB, cfg.Logger)

	// 3. 需求分析器
	//
	// 显式记录分析器输出预算：该值过小会导致 DAG JSON 被硬截断（表现为
	// "unexpected end of JSON input" 连续重试失败），而排查时若无日志只能翻 DB。
	maxTokensSource := "model:" + modelDefName(cfg.ModelDef)
	if cfg.ModelDef == nil || cfg.ModelDef.MaxTokens <= 0 {
		maxTokensSource = "code-fallback"
	}
	cfg.Logger.Infow("workflow engine: analyzer configured",
		"max_tokens", ec.AnalyzerMaxTokens,
		"max_tokens_source", maxTokensSource,
		"analyzer_temperature_ignored", ec.AnalyzerTemperature,
		"note", "sampling follows the model config; workflow.analyzer_temperature is deprecated and ignored")
	analyzer := NewAnalyzer(saMgr, tp, ec, cfg.Logger)

	// 4. 节点执行器
	executor := NewExecutor(saMgr, tp, cfg.Logger)
	if cfg.SkillVerification != nil {
		executor.SetSkillVerification(cfg.SkillVerification)
	}

	// 5. 工作流管理器
	manager := NewManager(repo, analyzer, executor, tp, ec, cfg.Logger, cfg.EventBus)
	if cfg.ToolBotID != "" {
		manager.SetBotID(cfg.ToolBotID)
	}

	return manager, saMgr
}

// resolveEngineConfig 从 config.Store 构建 EngineConfig。
// store 为 nil 时使用全部默认值；maxParallelFallback > 0 时覆盖 MaxParallel（向后兼容）。
// modelDef 提供当前模型定义，用于推导分析器最大输出 token（见 engineConfigFromWorkflowConfig）。
func resolveEngineConfig(store *config.Store, maxParallelFallback int, modelDef *config.ModelDef) EngineConfig {
	if store == nil {
		ec := engineConfigFromWorkflowConfig(config.DefaultWorkflowConfig(), modelDef)
		if maxParallelFallback > 0 {
			ec.MaxParallel = maxParallelFallback
		}
		return ec
	}

	wc := config.NewBuilder(store, nil).GetWorkflowConfig()
	ec := engineConfigFromWorkflowConfig(wc, modelDef)
	if maxParallelFallback > 0 {
		ec.MaxParallel = maxParallelFallback
	}
	return ec
}

// analyzerMaxTokens 推导分析器最大输出 token。
//
// 单一来源：bot 所选模型的 MaxTokens（provider.<x>.models[].maxTokens
// → ModelDef.MaxTokens）。此前另有 workflow.analyzer_max_tokens 独立旋钮，
// 且优先级高于模型能力，被播种成 8192 后把 glm-5.2（128K）压到 8192，
// 导致 DAG JSON 被截断——两套配置各说各话，故取消独立旋钮。
// 换模型时预算自动跟随，无需再改第二处配置。
// modelDefName 返回模型名，用于日志标注预算来源。
func modelDefName(modelDef *config.ModelDef) string {
	if modelDef == nil || modelDef.Model == "" {
		return "unknown"
	}
	return modelDef.Model
}

func analyzerMaxTokens(modelDef *config.ModelDef) int {
	if modelDef != nil && modelDef.MaxTokens > 0 {
		return modelDef.MaxTokens
	}
	// 没有模型配置时省略字段，不用一个写死的预算盖过提供商自己的默认值。
	return 0
}

func engineConfigFromWorkflowConfig(wc config.WorkflowConfig, modelDef *config.ModelDef) EngineConfig {
	return EngineConfig{
		MaxParallel:          wc.MaxParallel,
		MaxRetries:           wc.MaxRetries,
		MaxIterations:        wc.MaxIterations,
		RetryInitial:         time.Duration(wc.RetryInitialMS) * time.Millisecond,
		RetryMax:             time.Duration(wc.RetryMaxMS) * time.Millisecond,
		ScheduleInterval:     time.Duration(wc.ScheduleIntervalMS) * time.Millisecond,
		AnalyzerTemperature:  wc.AnalyzerTemperature,
		AnalyzerMaxTokens:    analyzerMaxTokens(modelDef),
		AnalyzerStuckTimeout: time.Duration(wc.AnalyzerStuckTimeoutMS) * time.Millisecond,
		AnalyzerMaxDuration:  time.Duration(wc.AnalyzerMaxDurationMS) * time.Millisecond,
		GoalMaxIterations:    wc.GoalMaxIterations,
		ReviewTimeout:             time.Duration(wc.ReviewTimeoutMS) * time.Millisecond,
		DefaultToolProfile:        wc.DefaultToolProfile,
		DisableWriteSerialization: wc.DisableWriteSerialization,
	}
}

// subagentCompactionFactory builds an isolated compactor for each workflow subagent.
// ContextLength and TriggerCap come from the active model and compaction config.
// MaxCompactions fails a run that keeps summarizing without converging.
func subagentCompactionFactory(cfg WireConfig) func() *llm.Compactor {
	return func() *llm.Compactor {
		contextLen, outputReserve := modelContextLimits(cfg, context.Background())
		cc := loadCompactionConfig(cfg)
		c := llm.NewCompactor(subagentCompactionConfig(cc, contextLen, outputReserve))
		if cfg.Logger != nil {
			c.SetLogger(cfg.Logger.With("stage", "workflow_subagent_compaction"))
		}
		if cfg.InternalPolicy != nil {
			c.SetInternalPolicy(cfg.InternalPolicy)
		}
		c.SetConfigSource(func() llm.CompactionConfig {
			liveLen, liveOut := modelContextLimits(cfg, context.Background())
			return subagentCompactionConfig(loadCompactionConfig(cfg), liveLen, liveOut)
		})
		if cfg.CompactionLimits != nil {
			limits := cfg.CompactionLimits
			c.SetLimitSource(func(ctx context.Context) (int, int) {
				return limits(ctx)
			})
		}
		return c
	}
}

func loadCompactionConfig(cfg WireConfig) config.CompactionConfig {
	if cfg.Store == nil {
		return config.DefaultCompactionConfig()
	}
	return config.NewBuilder(cfg.Store, cfg.Logger).GetCompactionConfig()
}

func modelContextLimits(cfg WireConfig, ctx context.Context) (int, int) {
	if cfg.CompactionLimits != nil {
		if contextLen, outputReserve := cfg.CompactionLimits(ctx); contextLen > 0 || outputReserve > 0 {
			return contextLen, outputReserve
		}
	}
	if cfg.ModelDef == nil {
		return 0, 0
	}
	return cfg.ModelDef.ContextLength, cfg.ModelDef.MaxTokens
}

// subagentCompactionConfig maps stored compaction settings onto the LLM compactor
// and pins the active model's context window. MaxPerRun <= 0 uses the built-in
// per-run circuit breaker.
func subagentCompactionConfig(cc config.CompactionConfig, contextLen, outputReserve int) llm.CompactionConfig {
	maxRun := cc.MaxPerRun
	if maxRun <= 0 {
		maxRun = llm.DefaultMaxCompactionsPerRun
	}
	return llm.CompactionConfig{
		MaxTokens:            cc.MaxTokens,
		ReservedTokens:       cc.ReservedTokens,
		TriggerRatio:         cc.TriggerRatio,
		TriggerCap:           cc.TriggerCap,
		ReserveRatio:         cc.ReserveRatio,
		ContextLength:        contextLen,
		OutputReserve:        outputReserve,
		TailTokens:           cc.TailTokens,
		TailTurns:            cc.TailTurns,
		MinMessagesToCompact: cc.MinMessagesToCompact,
		SummaryMaxTokens:     cc.SummaryMaxTokens,
		DisableLightSummary:  !cc.SummaryUseLight,
		ToolOutputThreshold:  cc.ToolOutputThreshold,
		Auto:                 cc.Auto,
		MaxCompactions:       maxRun,
	}
}
