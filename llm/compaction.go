package llm

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/kasuganosora/thinkbot/util/traceid"
)

// ============================================================================
// Context Window 压缩系统
//
// 四层压缩策略：
//
//  1. Pruning（工具输出裁剪）：
//     从最新消息向回扫描，保留最近 PRUNE_PROTECT tokens 的工具输出。
//     保护区内不裁剪；保护区外的旧输出替换为 "[compacted]" 占位符。
//     受保护的工具（如 skill）的输出永不裁剪。
//     仅当可裁剪量 > PRUNE_MINIMUM 时才执行裁剪。
//
//  2. Compaction（对话摘要）：
//     当总 token 超过阈值时，用 LLM 生成旧消息的结构化摘要，
//     保留最近 N 轮完整对话 + 摘要替代旧消息。
//     支持增量摘要：如果已有之前的摘要，则更新而非重新生成。
//
//  3. Error-triggered compaction（错误触发压缩）：
//     当 provider 返回 context overflow 错误时，自动触发压缩流程。
//
//  4. Mid-conversation system message：
//     在对话中插入系统消息（如日期变更提醒），而非修改 system prompt。
// ============================================================================

// Pruning thresholds.
const (
	// PruneMinimum 只有可裁剪量超过此值时才执行裁剪。
	PruneMinimum = 20000

	// PruneProtect 保护区内最近工具输出不被裁剪的 token 数量。
	PruneProtect = 40000

	// DoomLoopThreshold 连续压缩次数上限，防止无限压缩循环。
	DoomLoopThreshold = 3

	// DefaultMaxCompactionsPerRun is the per-run cap on semantic compactions
	// for one subagent. DoomLoopThreshold only counts a streak that fails to
	// shrink the prompt; a run that summarizes successfully, re-reads files,
	// and summarizes again never reaches it. This cap counts every summary
	// in the run and fails the run instead of looping.
	DefaultMaxCompactionsPerRun = 8
)

// ErrCompactionRunLimit is returned when a single run exceeds MaxCompactions.
var ErrCompactionRunLimit = errors.New("compaction circuit breaker: repeated compaction did not converge")

const (
	// DefaultTailTurns 默认保留的最近对话轮数。
	DefaultTailTurns = 2

	// MinPreserveRecentTokens 最少保留的最近消息 token 数。
	MinPreserveRecentTokens = 2000

	// MaxPreserveRecentTokens 最多保留的最近消息 token 数。
	MaxPreserveRecentTokens = 8000
)

// ProtectedTools 是输出永不裁剪的工具名列表。
var ProtectedTools = map[string]bool{
	"skill": true,
}

// CompactionConfig 配置上下文压缩行为。
type CompactionConfig struct {
	// MaxTokens 是模型上下文长度未知时的回退窗口（token）。
	// 0 = 用 fallbackCompactionWindow（64000）。模型 ContextLength 已知时不使用本字段，
	// 触发线改为 ContextLength × TriggerRatio。
	MaxTokens int

	// ReservedTokens 是模型上下文长度未知时的回退预留（token）。
	// 0 = 用 fallbackCompactionReserved（20000）。ContextLength 已知时预留为
	// max(OutputReserve, ContextLength × ReserveRatio)。
	ReservedTokens int

	// TriggerRatio 触发自动压缩的上下文占用比例（0–1）。
	// 0 = 默认 0.75。仅在 ContextLength 已知时生效。
	TriggerRatio float64

	// TriggerCap 压缩触发线的绝对上限（token）。
	//
	// 声明窗口极大的模型（例如 1M）会把 窗口×TriggerRatio 抬到几十万，
	// 而真实单步输入往往只有几万 → 压缩永不触发 → 历史一路累积、每步
	// 全量重发，长任务越跑越慢（实测 19 步 / 单步输入峰值 110k / 触发线 786k）。
	// >0 时触发线取 min(窗口×ratio, TriggerCap)；<=0 表示不封顶，保持旧行为。
	// 由配置键 compaction.trigger_cap 下发，默认 0，便于灰度与回滚。
	TriggerCap int

	// ReserveRatio 为系统提示、工具定义和新回复预留的上下文比例（0–1）。
	// 0 = 默认 0.08。必须小于 TriggerRatio。
	ReserveRatio float64

	// ContextLength 主模型上下文窗口（ModelDef.ContextLength）。运行时注入，不入库。
	// 0 = 未知，回退到 MaxTokens / ReservedTokens。
	ContextLength int

	// OutputReserve 主模型配置的最大输出 token（ModelDef.MaxTokens）。运行时注入。
	// 预留至少要盖住它，否则压缩后仍可能把输出挤爆。
	OutputReserve int

	// TailTokens 压缩时保留的最近 token 数量。
	// 这些最近的消息不会被摘要化。
	// 默认 8000。
	TailTokens int

	// TailTurns 保留的最近完整对话轮数。
	// 默认 2。
	TailTurns int

	// MinMessagesToCompact 触发压缩的最小消息数量。
	// 少于这些消息时不压缩（不值得）。
	// 默认 6。
	MinMessagesToCompact int

	// SummaryMaxTokens 摘要输出上限的「运维封顶」（compaction.summary_max_tokens）。
	// 0（默认）= 跟随模型配置的 maxTokens（主链路 GenerateParams.MaxTokens，即
	// provider 模型配置页的 ModelDef.MaxTokens）；>0 只能压低模型上限，不能抬高。
	// 模型上限未知时回退 DefaultMaxOutputTokens。见 ResolveMaxOutputTokens。
	// 此前默认写死 4096：思考模型（推理 token 计入上限）摘要会被截断。
	SummaryMaxTokens int

	// DisableLightSummary 为 true 时禁用独立快模型（Light）摘要，强制走主链路模型。
	// 零值 false 表示默认启用（由 compaction.summary_use_light 映射为 !SummaryUseLight）。
	DisableLightSummary bool

	// ToolOutputThreshold 单个工具输出的 token 阈值。
	// 超过此值的工具输出在 pruning 阶段会被裁剪。
	// 默认 500。
	ToolOutputThreshold int

	// CompactionPrompt 生成摘要时使用的 system prompt。
	// 为空时使用默认 prompt。
	CompactionPrompt string

	// Auto 是否启用自动压缩。
	// 默认 true。
	Auto bool

	// MaxCompactions is the maximum number of semantic summaries in one run.
	// 0 disables the per-run cap (main-agent sessions, which span many turns).
	// Subagent auto-compact sets DefaultMaxCompactionsPerRun when unset.
	MaxCompactions int
}

// CompactionSummaryTarget 描述自动压缩摘要使用的独立模型及其采样与窗口上限。
// Provider 与 Model 必须配套；缺任一个或被 DisableLightSummary 禁用时回退到主链路模型。
type CompactionSummaryTarget struct {
	Provider      Provider
	Model         *Model
	MaxTokens     int
	ContextLength int
	Temperature   *float64
	TopP          *float64
}

// DefaultCompactionConfig 返回默认压缩配置。
// MaxTokens 是压缩模块假定的上下文窗口预算（可用空间 = MaxTokens - ReservedTokens），
// 取比模型真实上限更小的保守值，使压缩更早触发以预留安全余量，避免大输入挤爆输出窗口。
// fallbackCompactionWindow / fallbackCompactionReserved 只在模型上下文长度未知时使用。
const (
	fallbackCompactionWindow   = 64000
	fallbackCompactionReserved = 20000
	DefaultTriggerRatio        = 0.75
	DefaultReserveRatio        = 0.08
	maxPreserveRecentTokensCap = 32000
)

func DefaultCompactionConfig() CompactionConfig {
	return CompactionConfig{
		MaxTokens:            0, // derive from model context length; fallback window if unknown
		ReservedTokens:       0,
		TriggerRatio:         DefaultTriggerRatio,
		TriggerCap:           0, // 0 = 不封顶，保持旧行为；由配置显式开启
		ReserveRatio:         DefaultReserveRatio,
		TailTokens:           8000,
		TailTurns:            DefaultTailTurns,
		MinMessagesToCompact: 6,
		SummaryMaxTokens:     0, // follow the model's configured maxTokens
		ToolOutputThreshold:  500,
		Auto:                 true,
	}
}

// DefaultCompactionConfigPtr 返回 *CompactionConfig 指针（便于直接挂到 LLMConfig.Compaction）。
func DefaultCompactionConfigPtr() *CompactionConfig {
	c := DefaultCompactionConfig()
	return &c
}

// CompactionSystemPrompt 是压缩摘要的系统提示词。
const CompactionSystemPrompt = `You are an anchored context summarization assistant for coding sessions.

Summarize only the conversation history you are given. The newest turns may be kept verbatim outside your summary, so focus on the older context that still matters for continuing the work.

If the prompt includes a <previous-summary> block, treat it as the current anchored summary. Update it with the new history by preserving still-true details, removing stale details, and merging in new facts.

Always follow the exact output structure requested by the user prompt. Keep every section, preserve exact file paths and identifiers when known, and prefer terse bullets over paragraphs.

Do not answer the conversation itself. Do not mention that you are summarizing, compacting, or merging context. Respond in the same language as the conversation.`

// SummaryTemplate 是摘要输出的结构化模板。
const SummaryTemplate = `Output exactly the Markdown structure shown inside <template> and keep the section order unchanged. Do not include the <template> tags in your response.
<template>
## Goal
- [single-sentence task summary]

## Constraints & Preferences
- [user constraints, preferences, specs, or "(none)"]

## Progress
### Done
- [completed work or "(none)"]

### In Progress
- [current work or "(none)"]

### Blocked
- [blockers or "(none)"]

## Key Decisions
- [decision and why, or "(none)"]

## Next Steps
- [ordered next actions or "(none)"]

## Critical Context
- [important technical facts, errors, open questions, or "(none)"]
- Skills & deferred tools state: [which skills/tools were loaded or unloaded (e.g. "skill pdf unloaded, needs reload before reuse"), including state changes made by use_skill load/unload and deferred-tool eviction, or "(none)"]

## Relevant Files
- [file or directory path: why it matters, or "(none)"]
</template>

Rules:
- Keep every section, even when empty.
- Use terse bullets, not prose paragraphs.
- Preserve exact file paths, commands, error strings, and identifiers when known.
- Record the CURRENT skill load/unload state (latest state wins when a skill was loaded then unloaded), so the model knows which skills need reloading after compaction.
- Do not mention the summary process or that context was compacted.`

// Compactor 执行上下文压缩。
type Compactor struct {
	config   CompactionConfig
	cfgFn    func() CompactionConfig              // 非 nil 时每次读取现取（热加载）
	limitSrc func(ctx context.Context) (int, int) // 钉住的上下文长度和输出预留；无钉时由调用方决定

	mu               sync.Mutex
	previousSummary  string // 上次生成的摘要（用于增量更新，跨轮持久）
	compactionCount  int    // 单轮内连续压缩次数（doom loop 预防）；新回合由 ResetDoomLoop 清零
	totalCompactions int    // summaries in this compactor's lifetime; not cleared by ResetDoomLoop
	runLimitErr      error  // set when MaxCompactions is exceeded; read by the orchestrate abort hook
	logger           *zap.SugaredLogger
	policy           *InternalPolicy // reasoning_effort / output cap of the summary calls (nil = none)
}

// SetInternalPolicy sets the per-purpose policy (reasoning_effort, output cap)
// used by the summary calls (PurposeAutoCompact, PurposeSummarizeHead).
// Returns the receiver for chaining.
func (c *Compactor) SetInternalPolicy(p *InternalPolicy) *Compactor {
	c.policy = p
	return c
}

// SetLogger 设置压缩器日志（可选，用于观测压缩触发）。返回 receiver 便于链式调用。
func (c *Compactor) SetLogger(l *zap.SugaredLogger) *Compactor {
	if l == nil {
		l = zap.NewNop().Sugar()
	}
	c.logger = l
	return c
}

// NewCompactor 创建上下文压缩器。MaxTokens / ReservedTokens 为 0 表示按模型窗口百分比解析，
// 不再把 0 当成「整份配置缺失」而套回 64000/20000。
func NewCompactor(config CompactionConfig) *Compactor {
	if config.TailTokens <= 0 {
		config.TailTokens = 8000
	}
	if config.TailTurns <= 0 {
		config.TailTurns = DefaultTailTurns
	}
	if config.MinMessagesToCompact <= 0 {
		config.MinMessagesToCompact = 6
	}
	if config.SummaryMaxTokens < 0 {
		config.SummaryMaxTokens = 0
	}
	if config.ToolOutputThreshold <= 0 {
		config.ToolOutputThreshold = 500
	}
	if config.TriggerRatio <= 0 {
		config.TriggerRatio = DefaultTriggerRatio
	}
	if config.ReserveRatio <= 0 {
		config.ReserveRatio = DefaultReserveRatio
	}
	// 默认 Nop logger：可观测性日志必须能在没显式 SetLogger 的路径上安全写入，
	// 否则每步的 compaction: check 会在 nil logger 上 panic。
	return &Compactor{config: config, logger: zap.NewNop().Sugar()}
}

// SetConfigSource 设置运行时配置源。之后 ShouldCompact 等每次调用都会现取，
// 使系统配置页对 compaction.* 的修改无需重启 Bot。fn 为 nil 则回到构造时的快照。
// SetLimitSource 在每次压缩时按 ctx 里钉住的快照覆盖上下文长度和输出预留。
// 返回值 <= 0 的字段保持配置源里的值。
func (c *Compactor) SetLimitSource(fn func(ctx context.Context) (contextLen, outputReserve int)) {
	c.mu.Lock()
	c.limitSrc = fn
	c.mu.Unlock()
}

func (c *Compactor) SetConfigSource(fn func() CompactionConfig) {
	c.mu.Lock()
	c.cfgFn = fn
	c.mu.Unlock()
}

func (c *Compactor) liveConfigIn(ctx context.Context) CompactionConfig {
	cfg := c.liveConfig()
	c.mu.Lock()
	fn := c.limitSrc
	c.mu.Unlock()
	if fn == nil || ctx == nil {
		return cfg
	}
	contextLen, outputReserve := fn(ctx)
	if contextLen > 0 {
		cfg.ContextLength = contextLen
	}
	if outputReserve > 0 {
		cfg.OutputReserve = outputReserve
	}
	return cfg
}

func (c *Compactor) liveConfig() CompactionConfig {
	c.mu.Lock()
	fn := c.cfgFn
	base := c.config
	c.mu.Unlock()
	if fn == nil {
		return base
	}
	cfg := fn()
	if cfg.TailTokens <= 0 {
		cfg.TailTokens = base.TailTokens
	}
	if cfg.TailTurns <= 0 {
		cfg.TailTurns = base.TailTurns
	}
	if cfg.MinMessagesToCompact <= 0 {
		cfg.MinMessagesToCompact = base.MinMessagesToCompact
	}
	if cfg.SummaryMaxTokens <= 0 {
		cfg.SummaryMaxTokens = base.SummaryMaxTokens
	}
	if cfg.ToolOutputThreshold <= 0 {
		cfg.ToolOutputThreshold = base.ToolOutputThreshold
	}
	if cfg.TriggerRatio <= 0 {
		cfg.TriggerRatio = base.TriggerRatio
	}
	if cfg.ReserveRatio <= 0 {
		cfg.ReserveRatio = base.ReserveRatio
	}
	if cfg.ContextLength <= 0 {
		cfg.ContextLength = base.ContextLength
	}
	if cfg.OutputReserve <= 0 {
		cfg.OutputReserve = base.OutputReserve
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = base.MaxTokens
	}
	if cfg.ReservedTokens <= 0 {
		cfg.ReservedTokens = base.ReservedTokens
	}
	if cfg.MaxCompactions <= 0 {
		cfg.MaxCompactions = base.MaxCompactions
	}
	return cfg
}

// Config 返回压缩配置。
func (c *Compactor) Config() CompactionConfig {
	return c.liveConfig()
}

// ResolvedBudget 是一次压缩判断用的窗口、预留和触发线。
type ResolvedBudget struct {
	Window   int
	Reserved int
	Trigger  int
	Usable   int
	Ratio    float64
}

// ResolveCompactionBudget 按模型上下文百分比计算触发线。
// ContextLength 已知时忽略绝对 MaxTokens（那是未知窗口时的回退）。
func ResolveCompactionBudget(cfg CompactionConfig) ResolvedBudget {
	ratio := cfg.TriggerRatio
	if ratio <= 0 || ratio > 0.95 {
		ratio = DefaultTriggerRatio
	}
	reserveRatio := cfg.ReserveRatio
	if reserveRatio <= 0 || reserveRatio >= ratio {
		reserveRatio = DefaultReserveRatio
	}
	window := cfg.ContextLength
	reserved := 0
	if window > 0 {
		reserved = int(float64(window) * reserveRatio)
		if cfg.OutputReserve > reserved {
			reserved = cfg.OutputReserve
		}
	} else {
		window = cfg.MaxTokens
		if window <= 0 {
			window = fallbackCompactionWindow
		}
		reserved = cfg.ReservedTokens
		if reserved <= 0 {
			reserved = fallbackCompactionReserved
		}
	}
	if reserved >= window {
		reserved = window / 5
	}
	usable := window - reserved
	trigger := usable
	if cfg.ContextLength > 0 {
		trigger = int(float64(window) * ratio)
		if trigger > usable {
			trigger = usable
		}
	}
	// ⚠️ 绝对上限优先于 TailTokens 下限：cap 是运维显式设的收口线，
	// 但触发线不能低于保留区，否则压缩后立刻又溢出、连着触发 doom loop。
	if cfg.TriggerCap > 0 && trigger > cfg.TriggerCap {
		trigger = cfg.TriggerCap
	}
	if trigger < cfg.TailTokens {
		trigger = cfg.TailTokens
	}
	return ResolvedBudget{Window: window, Reserved: reserved, Trigger: trigger, Usable: usable, Ratio: ratio}
}

// UsableTokens 返回触发压缩的 token 线（模型窗口已知时是窗口 × TriggerRatio）。
func (c *Compactor) UsableTokens() int {
	return ResolveCompactionBudget(c.liveConfig()).Trigger
}

// Budget 返回当前解析后的窗口预算。
func (c *Compactor) Budget() ResolvedBudget {
	return ResolveCompactionBudget(c.liveConfig())
}

func (c *Compactor) budgetIn(ctx context.Context) ResolvedBudget {
	return ResolveCompactionBudget(c.liveConfigIn(ctx))
}

// BudgetFor 按 ctx 里钉住的快照计算窗口。没有钉住时与 Budget 相同。
func (c *Compactor) BudgetFor(ctx context.Context) ResolvedBudget {
	return c.budgetIn(ctx)
}

// IsOverflow 检查参数是否超过触发线。
func (c *Compactor) IsOverflow(params GenerateParams) bool {
	return c.isOverflowIn(context.Background(), params)
}

// compactionSignal 汇总一次判定用到的全部信号，供判定与日志共用，
// 避免「日志里看到的值」和「实际用来判定的值」不是同一份。
type compactionSignal struct {
	estimated     int
	trigger       int
	usage         *Usage
	usageOverflow bool
	overflow      bool
}

// latestStepUsage 取最近一条带用量的 assistant 消息。编排把单步 Usage 挂在
// assistant 消息上（见 orchestrate.go 的 buildStepMessages），这是 provider 报告的
// 真实规模，可在本地估算再次失真时兜底。
func latestStepUsage(messages []Message) *Usage {
	for i := len(messages) - 1; i >= 0; i-- {
		u := messages[i].Usage
		if u == nil {
			continue
		}
		if u.InputTokens > 0 || u.TotalTokens > 0 {
			return u
		}
	}
	return nil
}

func (c *Compactor) compactionSignalIn(ctx context.Context, params GenerateParams) compactionSignal {
	estimated := EstimateParamsTokens(params)
	trigger := c.budgetIn(ctx).Trigger
	usage := latestStepUsage(params.Messages)
	usageOverflow := c.isOverflowByUsageIn(ctx, usage)
	return compactionSignal{
		estimated:     estimated,
		trigger:       trigger,
		usage:         usage,
		usageOverflow: usageOverflow,
		// 估算为主，真实 usage 并联兜底：任一超线就压缩。
		overflow: estimated >= trigger || usageOverflow,
	}
}

func (c *Compactor) isOverflowIn(ctx context.Context, params GenerateParams) bool {
	return c.compactionSignalIn(ctx, params).overflow
}

func (c *Compactor) ShouldCompactIn(ctx context.Context, params GenerateParams) bool {
	if c == nil {
		return false
	}
	cfg := c.liveConfigIn(ctx)
	sig := c.compactionSignalIn(ctx, params)

	skipReason := ""
	switch {
	case !cfg.Auto:
		skipReason = "auto_disabled"
	case c.isDoomLoop():
		skipReason = "doom_loop"
	case len(params.Messages) < cfg.MinMessagesToCompact:
		skipReason = "too_few_messages"
	}
	should := skipReason == "" && sig.overflow

	// 每步一条：让「压缩为什么没触发」在生产 INFO 日志里可直接读到。
	// 旧实现只有 Debugw("compaction: running")，INFO 级别下整条判定链是黑盒。
	if c.logger != nil {
		fields := []any{
			"estimated_tokens", sig.estimated,
			"trigger", sig.trigger,
			"messages", len(params.Messages),
			"usage_overflow", sig.usageOverflow,
			"should_compact", should,
			"compaction_count", c.compactionCountSnapshot(),
			"trace_id", traceid.FromContext(ctx),
		}
		if sig.usage != nil {
			fields = append(fields,
				"usage_input_tokens", sig.usage.InputTokens,
				"usage_total_tokens", sig.usage.TotalTokens)
		}
		if skipReason != "" {
			fields = append(fields, "skip_reason", skipReason)
		}
		c.logger.Infow("compaction: check", fields...)
	}
	return should
}

// IsOverflowByUsage 使用实际 API 返回的 token 用量判断是否溢出。
// 这比估算更准确，因为使用的是 provider 报告的实际 token 数。
func (c *Compactor) IsOverflowByUsage(usage *Usage) bool {
	return c.isOverflowByUsageIn(context.Background(), usage)
}

// isOverflowByUsageIn 与 IsOverflowByUsage 同语义，但触发线按 ctx 里钉住的
// 模型快照解析，保证与同一次判定的 estimated_tokens 用同一个 trigger。
func (c *Compactor) isOverflowByUsageIn(ctx context.Context, usage *Usage) bool {
	if usage == nil {
		return false
	}
	total := usage.TotalTokens
	if total == 0 {
		total = usage.InputTokens + usage.OutputTokens + usage.CachedInputTokens
	}
	return total >= c.budgetIn(ctx).Trigger
}

// ShouldCompact 判断是否需要压缩。
func (c *Compactor) ShouldCompact(params GenerateParams) bool {
	cfg := c.liveConfig()
	if !cfg.Auto {
		return false
	}
	if c.isDoomLoop() {
		return false
	}
	if len(params.Messages) < cfg.MinMessagesToCompact {
		return false
	}
	return c.IsOverflow(params)
}

// isDoomLoop 检查是否陷入了无限压缩循环。
func (c *Compactor) isDoomLoop() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.compactionCount >= DoomLoopThreshold
}

// ResetDoomLoop 重置单轮的 doom-loop 计数。
//
// ⚠️ 调用契约：compactionCount 是**单轮内**「连续压缩却压不下去」的保护计数，
// 不是跨轮累计值。Compactor 按会话跨轮复用（见 stages.LLMStage.getCompactor），
// 而 ShouldCompactIn 在命中 doom-loop 时会直接短路返回 false，压缩流程
// （compactWithTarget）因此再也不会执行、其内部清零也没有机会发生：一旦某轮
// 累计到 DoomLoopThreshold，该会话此后**所有轮次**都会永久禁用压缩，长任务的
// 历史会一路膨胀。调用方必须在每个新回合开始时调用本方法。
//
// previousSummary 是跨轮持久的增量摘要锚点，不在这里重置。
func (c *Compactor) ResetDoomLoop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.compactionCount = 0
}

// errIfCompactionBudgetSpent fails the run once semantic summaries hit MaxCompactions.
// A zero cap keeps the historical unlimited behavior. The consecutive doom-loop
// counter is separate and still resets when a summary actually shrinks the prompt.
func (c *Compactor) errIfCompactionBudgetSpent() error {
	limit := c.liveConfig().MaxCompactions
	if limit <= 0 {
		return nil
	}
	c.mu.Lock()
	n := c.totalCompactions
	c.mu.Unlock()
	if n < limit {
		return nil
	}
	err := fmt.Errorf("%w: %d compactions in this run (limit %d)", ErrCompactionRunLimit, n, limit)
	c.rememberRunLimit(err)
	return err
}

func (c *Compactor) rememberRunLimit(err error) {
	c.mu.Lock()
	if c.runLimitErr == nil {
		c.runLimitErr = err
	}
	c.mu.Unlock()
}

// RunLimitError returns the per-run compaction circuit-breaker error, or nil.
// Orchestrate loops call it after PrepareStep and abort the run when it is set.
func (c *Compactor) RunLimitError() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.runLimitErr
}

// compactionCountSnapshot 供可观测性日志读取当前计数（不修改状态）。
func (c *Compactor) compactionCountSnapshot() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.compactionCount
}

// PruneToolOutputs 裁剪旧的工具输出。
//
// 策略（参照 prune 逻辑）：
//   - 从最新消息向回扫描，累计工具输出的 token 总量
//   - 跳过受保护工具（如 skill）的输出
//   - 跳过最近 2 轮对话内的工具输出
//   - 仅当保护区外可裁剪量 > PruneMinimum 时才执行裁剪
//   - 被裁剪的输出替换为 "[compacted]" 占位符
func (c *Compactor) PruneToolOutputs(messages []Message) []Message {
	if len(messages) == 0 {
		return messages
	}

	result := make([]Message, len(messages))
	copy(result, messages)

	// 从后向前累计 token，确定裁剪边界点
	accumulated := 0
	cutoffIdx := len(result)
	turns := 0

	for i := len(result) - 1; i >= 0; i-- {
		// 计算对话轮次（跳过最近 2 轮）
		if result[i].Role == MessageRoleUser {
			turns++
		}
		if turns < 2 {
			continue // 保护最近 2 轮
		}

		msgTokens := EstimateMessageTokens(result[i])
		accumulated += msgTokens

		if accumulated > PruneProtect {
			cutoffIdx = i + 1
			break
		}
	}

	// 计算保护区外可裁剪的总量
	prunableTokens := 0
	for i := 0; i < cutoffIdx && i < len(result); i++ {
		for _, part := range result[i].Content {
			if tr, ok := part.(ToolResultPart); ok {
				if ProtectedTools[tr.ToolName] {
					continue // 受保护工具跳过
				}
				prunableTokens += EstimatePartResultTokens(tr.Result)
			}
		}
	}

	// 仅当可裁剪量足够大时才裁剪（避免微小裁剪没有意义）
	if prunableTokens <= PruneMinimum {
		return result
	}

	// 执行裁剪
	for i := 0; i < cutoffIdx && i < len(result); i++ {
		result[i] = c.compactMessageToolOutputs(result[i])
	}

	return result
}

// compactMessageToolOutputs 裁剪单条消息中过大的工具输出。
func (c *Compactor) compactMessageToolOutputs(msg Message) Message {
	newParts := make([]MessagePart, 0, len(msg.Content))
	for _, part := range msg.Content {
		if tr, ok := part.(ToolResultPart); ok {
			// 受保护工具不裁剪
			if ProtectedTools[tr.ToolName] {
				newParts = append(newParts, tr)
				continue
			}
			tokens := EstimatePartResultTokens(tr.Result)
			if tokens > c.liveConfig().ToolOutputThreshold {
				originalLen := 0
				if s, ok := tr.Result.(string); ok {
					originalLen = len(s)
				}
				tr.Result = fmt.Sprintf("[compacted: original %d tokens, %d bytes]", tokens, originalLen)
			}
			newParts = append(newParts, tr)
		} else {
			newParts = append(newParts, part)
		}
	}
	return Message{Role: msg.Role, Content: newParts, Usage: msg.Usage}
}

// Compact 执行完整的上下文压缩流程，摘要使用主链路的 provider / model。
func (c *Compactor) Compact(ctx context.Context, params GenerateParams, provider Provider) (GenerateParams, error) {
	return c.compactWithTarget(ctx, params, provider, nil)
}

// compactWithSummaryModel 与 Compact 相同，但允许摘要走另一个模型。
func (c *Compactor) compactWithSummaryModel(ctx context.Context, params GenerateParams, provider Provider, summaryModel *Model) (GenerateParams, error) {
	var target *CompactionSummaryTarget
	if summaryModel != nil {
		target = &CompactionSummaryTarget{Provider: provider, Model: summaryModel}
	}
	return c.compactWithTarget(ctx, params, provider, target)
}

// compactWithTarget 与 Compact 相同，但允许摘要走独立的 target（含各自的采样/输出上限/窗口），
// 并在快模型禁用、窗口不足或报错时自动回退到 mainProvider。
// 主链路返回的 params.Model 不变 —— 压缩不能悄悄把后续编排切到别的模型上。
func (c *Compactor) compactWithTarget(ctx context.Context, params GenerateParams, mainProvider Provider, target *CompactionSummaryTarget) (GenerateParams, error) {
	// doom-loop 计数只在 prune 后仍溢出时增加；prune 成功则清零。

	// Step 1: 裁剪工具输出
	pruned := c.PruneToolOutputs(params.Messages)
	params.Messages = pruned

	if c.logger != nil {
		c.logger.Debugw("compaction: running",
			"messages", len(pruned),
			"est_tokens", EstimateParamsTokens(params),
			"usable_tokens", c.budgetIn(ctx).Trigger,
			"had_summary", c.previousSummary != "")
	}

	if !c.isOverflowIn(ctx, params) {
		c.ResetDoomLoop()
		return params, nil
	}
	if err := c.errIfCompactionBudgetSpent(); err != nil {
		return params, err
	}

	c.mu.Lock()
	c.compactionCount++
	c.totalCompactions++
	c.mu.Unlock()

	// Step 2: 需要摘要压缩
	if mainProvider == nil && (target == nil || target.Provider == nil) {
		return params, nil
	}

	summaryParams, err := c.summarizeMessagesWithTarget(ctx, params, mainProvider, target)
	if err != nil {
		return params, fmt.Errorf("compaction: %w", err)
	}
	if !c.isOverflowIn(ctx, summaryParams) {
		c.ResetDoomLoop()
	}
	return summaryParams, nil
}

// summarizeMessages 使用 LLM 生成旧消息的增量摘要（保留兼容签名供单测与内部调用）。
func (c *Compactor) summarizeMessages(ctx context.Context, params GenerateParams, provider Provider, summaryModel *Model) (GenerateParams, error) {
	var target *CompactionSummaryTarget
	if summaryModel != nil {
		target = &CompactionSummaryTarget{Provider: provider, Model: summaryModel}
	}
	return c.summarizeMessagesWithTarget(ctx, params, provider, target)
}

// summarizeMessagesWithTarget 使用 LLM 生成旧消息的增量摘要，支持独立 Light 摘要目标与主模型回退。
func (c *Compactor) summarizeMessagesWithTarget(ctx context.Context, params GenerateParams, mainProvider Provider, target *CompactionSummaryTarget) (GenerateParams, error) {
	messages := params.Messages

	// 按 turn-based 方式确定 head/tail 分割点
	splitIdx := c.selectTailSplit(messages)

	if splitIdx <= 0 {
		// 没有消息可以摘要化（tail 太大或消息太少）
		return params, nil
	}

	oldMessages := messages[:splitIdx]
	tailMessages := messages[splitIdx:]

	// 计算保留区域的 token 预算
	budget := c.preserveRecentBudgetIn(ctx)
	tailTokens := EstimateMessagesTokens(tailMessages)
	if tailTokens > budget {
		// tail 太大，尝试进一步分割
		// 按 token 从后向前重新确定 splitIdx
		splitIdx = c.selectTailSplitByTokens(messages, budget)
		if splitIdx <= 0 || splitIdx >= len(messages) {
			return params, nil
		}
		oldMessages = messages[:splitIdx]
		tailMessages = messages[splitIdx:]
	}

	// 构建摘要提示词
	prompt := c.buildSummaryPrompt(oldMessages)
	summaryMessages := []Message{UserMessage(prompt)}

	cfg := c.liveConfigIn(ctx)
	runSummary := func(prov Provider, model *Model, modelMaxTok, modelCtxLen int, modelTemp, modelTopP *float64) (*GenerateResult, int, error) {
		sp := GenerateParams{
			Model:       model,
			System:      CompactionSystemPrompt,
			Messages:    summaryMessages,
			Temperature: modelTemp,
			TopP:        modelTopP,
		}
		estInput := EstimateParamsTokens(sp)
		mt := ResolveMaxOutputTokens(modelMaxTok, cfg.SummaryMaxTokens, DefaultMaxOutputTokens)
		mt = c.policy.MaxTokens(PurposeAutoCompact, mt, DefaultMaxOutputTokens)
		mt = FitOutputToContext(mt, modelCtxLen, estInput, 1024)
		sp.MaxTokens = &mt
		// Without an explicit effort GLM-5.3 reasons at "max" (unbounded with a
		// 128k limit); the policy picks a low effort where the provider accepts it.
		c.policy.Apply(PurposeAutoCompact, &sp)
		callCtx := WithKeptParams(ctx, KeptParams{MaxTokens: true, ReasoningEffort: true})
		res, err := prov.DoGenerate(callCtx, sp)
		return res, mt, err
	}

	useTarget := target != nil && target.Provider != nil && target.Model != nil && !cfg.DisableLightSummary
	canFallbackToMain := mainProvider != nil && (!useTarget || mainProvider != target.Provider || params.Model == nil || params.Model.ID != target.Model.ID)
	if useTarget && mainProvider == target.Provider && params.Model != nil && params.Model.ID == target.Model.ID &&
		target.MaxTokens == 0 && target.ContextLength == 0 && target.Temperature == nil && target.TopP == nil {
		useTarget = false
	}

	if useTarget && target.ContextLength > 0 && canFallbackToMain {
		estInput := EstimateParamsTokens(GenerateParams{
			System:   CompactionSystemPrompt,
			Messages: summaryMessages,
		})
		if estInput+outputContextMargin > target.ContextLength {
			if c.logger != nil {
				c.logger.Warnw("compaction: summary prompt exceeds light model context window, falling back to main model",
					"light_model", target.Model.ID,
					"est_input_tokens", estInput,
					"light_context_length", target.ContextLength)
			}
			useTarget = false
		}
	}

	var (
		result    *GenerateResult
		maxTokens int
		err       error
	)
	if useTarget {
		result, maxTokens, err = runSummary(
			target.Provider, target.Model,
			target.MaxTokens, target.ContextLength,
			target.Temperature, target.TopP,
		)
		if err != nil && ctx.Err() == nil && canFallbackToMain {
			if c.logger != nil {
				c.logger.Warnw("compaction: light model summary failed, retrying with main model",
					"light_model", target.Model.ID, "err", err)
			}
			result, maxTokens, err = runSummary(
				mainProvider, params.Model,
				maxTokensOf(params.MaxTokens), cfg.ContextLength,
				params.Temperature, params.TopP,
			)
		} else if err == nil && result.FinishReason == FinishReasonLength && ctx.Err() == nil && canFallbackToMain && maxTokensOf(params.MaxTokens) > maxTokens {
			if c.logger != nil {
				c.logger.Warnw("compaction: light model summary hit output limit, retrying with main model",
					"light_model", target.Model.ID, "light_max_tokens", maxTokens)
			}
			result, maxTokens, err = runSummary(
				mainProvider, params.Model,
				maxTokensOf(params.MaxTokens), cfg.ContextLength,
				params.Temperature, params.TopP,
			)
		}
	} else {
		if mainProvider == nil {
			return params, nil
		}
		result, maxTokens, err = runSummary(
			mainProvider, params.Model,
			maxTokensOf(params.MaxTokens), cfg.ContextLength,
			params.Temperature, params.TopP,
		)
	}
	if err != nil {
		return params, fmt.Errorf("summarize: %w", err)
	}
	// A cut-off summary would silently drop context and become the anchor for
	// later incremental summaries: keep the uncompacted messages instead.
	if result.FinishReason == FinishReasonLength {
		if c.logger != nil {
			c.logger.Warnw("compaction: summary cut off by the output limit, messages left unchanged",
				"max_tokens", maxTokens, "output_tokens", result.Usage.OutputTokens)
		}
		return params, nil
	}

	summary := AttachSandboxPaths(result.Text, oldMessages)
	if strings.TrimSpace(stripFileOps(summary)) == "" && strings.TrimSpace(result.Text) == "" {
		return params, nil
	}

	if c.logger != nil {
		c.logger.Infow("compaction: summarized",
			"old_messages", len(oldMessages),
			"tail_messages", len(tailMessages),
			"summary_len", len(summary))
	}

	// 保存摘要供下次增量更新
	c.mu.Lock()
	c.previousSummary = summary
	c.mu.Unlock()

	// 构建压缩后的消息列表：摘要消息 + tail 消息
	compactedMessages := make([]Message, 0, 1+len(tailMessages))

	// 添加摘要作为系统上下文消息
	compactedMessages = append(compactedMessages, ConversationSummaryMessage(summary))

	// 保留最近的完整消息
	compactedMessages = append(compactedMessages, tailMessages...)

	params.Messages = compactedMessages
	return params, nil
}

// selectTailSplit 按 turn-based 方式确定 head/tail 分割点。
// 返回 head 的结束索引（即 tail 的起始索引）。
//
// 保留最近 TailTurns 轮完整对话（用户消息开始的一轮）。
func (c *Compactor) selectTailSplit(messages []Message) int {
	limit := c.liveConfig().TailTurns
	if limit <= 0 {
		return len(messages) // 全部保留
	}

	turnCount := 0
	splitIdx := len(messages)

	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == MessageRoleUser {
			turnCount++
			if turnCount >= limit {
				splitIdx = i
				break
			}
		}
	}

	if splitIdx == len(messages) {
		return len(messages)
	}
	return nearestSafeBoundary(messages, splitIdx)
}

// selectTailSplitByTokens 按 token 预算确定分割点。
// 从后向前累计 token，直到超过 budget 为止。
func (c *Compactor) selectTailSplitByTokens(messages []Message, budget int) int {
	accumulated := 0
	for i := len(messages) - 1; i >= 0; i-- {
		msgTokens := EstimateMessageTokens(messages[i])
		if accumulated+msgTokens > budget {
			return nearestSafeBoundary(messages, i+1)
		}
		accumulated += msgTokens
	}
	return 0
}

// preserveRecentBudget 计算保留最近消息的 token 预算。
// 默认为可用空间的 25%，下限 2000；上限随窗口放大，但不超过 32000。
func (c *Compactor) preserveRecentBudget() int {
	return c.preserveRecentBudgetIn(context.Background())
}

func (c *Compactor) preserveRecentBudgetIn(ctx context.Context) int {
	b := c.budgetIn(ctx)
	budget := b.Usable / 4
	cap := MaxPreserveRecentTokens
	if scaled := b.Window / 25; scaled > cap {
		cap = scaled
	}
	if cap > maxPreserveRecentTokensCap {
		cap = maxPreserveRecentTokensCap
	}
	return min(cap, max(MinPreserveRecentTokens, budget))
}

// buildSummaryPrompt 构建摘要请求的用户提示词。
//
// 如果有之前的摘要，指令 LLM 更新它；否则创建新摘要。
// 使用结构化 Markdown 模板确保摘要质量。
func (c *Compactor) buildSummaryPrompt(oldMessages []Message) string {
	var sb strings.Builder

	// 将旧消息格式化为文本
	sb.WriteString("Conversation to summarize:\n\n")
	for _, msg := range oldMessages {
		role := string(msg.Role)
		text := TextFromParts(msg.Content)
		if text == "" {
			continue
		}
		fmt.Fprintf(&sb, "[%s]: %s\n\n", role, text)
	}

	sb.WriteString("\n---\n\n")

	// 检查是否有之前的摘要（增量更新）
	c.mu.Lock()
	prevSummary := c.previousSummary
	c.mu.Unlock()

	if prevSummary != "" {
		sb.WriteString("Update the anchored summary below using the conversation history above.\n")
		sb.WriteString("Preserve still-true details, remove stale details, and merge in the new facts.\n")
		sb.WriteString("<previous-summary>\n")
		sb.WriteString(prevSummary)
		sb.WriteString("\n</previous-summary>\n\n")
	} else {
		sb.WriteString("Create a new anchored summary from the conversation history.\n\n")
	}

	sb.WriteString(SummaryTemplate)
	return sb.String()
}

// ============================================================================
// Context Overflow 错误检测
// ============================================================================

// contextOverflowPatterns 匹配各 provider 的 context overflow 错误消息。
var contextOverflowPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)prompt is too long`),
	regexp.MustCompile(`(?i)input is too long for requested model`),
	regexp.MustCompile(`(?i)exceeds the context window`),
	regexp.MustCompile(`(?i)input token count.*exceeds the maximum`),
	regexp.MustCompile(`(?i)maximum prompt length is \d+`),
	regexp.MustCompile(`(?i)reduce the length of the messages`),
	regexp.MustCompile(`(?i)maximum context length is \d+ tokens`),
	regexp.MustCompile(`(?i)exceeds the limit of \d+`),
	regexp.MustCompile(`(?i)exceeds the available context size`),
	regexp.MustCompile(`(?i)greater than the context length`),
	regexp.MustCompile(`(?i)context window exceeds limit`),
	regexp.MustCompile(`(?i)exceeded model token limit`),
	regexp.MustCompile(`(?i)context[_ ]length[_ ]exceeded`),
	regexp.MustCompile(`(?i)request entity too large`),
	regexp.MustCompile(`(?i)context length is only \d+ tokens`),
	regexp.MustCompile(`(?i)input length.*exceeds.*context length`),
	regexp.MustCompile(`(?i)prompt too long; exceeded (?:max )?context length`),
	regexp.MustCompile(`(?i)too large for model with \d+ maximum context length`),
	regexp.MustCompile(`(?i)model_context_window_exceeded`),
}

// statusOverflowPattern 匹配 400/413 状态码（无 body 时）。
var statusOverflowPattern = regexp.MustCompile(`(?i)^4(00|13)\s*(status code)?\s*\(no body\)`)

// IsContextOverflow 检查错误消息是否表示 context overflow。
func IsContextOverflow(message string) bool {
	if message == "" {
		return false
	}
	for _, p := range contextOverflowPatterns {
		if p.MatchString(message) {
			return true
		}
	}
	return statusOverflowPattern.MatchString(message)
}

// IsContextOverflowError 检查 error 是否为 context overflow。
// 支持 *LLMError（通过 Reason 或 Message）和原始 error。
func IsContextOverflowError(err error) bool {
	if err == nil {
		return false
	}

	// 检查是否为 *LLMError
	if llmErr, ok := AsLLMError(err); ok {
		if llmErr.Reason == ErrorReasonContextOverflow {
			return true
		}
		return IsContextOverflow(llmErr.Message)
	}

	// 检查原始错误消息
	return IsContextOverflow(err.Error())
}

// ============================================================================
// Mid-Conversation System Message（中间对话系统消息）
// ============================================================================

// MidConversationMessage 是在对话中间插入的系统消息。
type MidConversationMessage struct {
	// Type 消息类型标识（如 "date_change"、"context_update"）。
	Type string
	// Content 消息内容。
	Content string
	// Timestamp 插入时间。
	Timestamp time.Time
}

// NewDateChangeMessage 创建日期变更提醒消息。
func NewDateChangeMessage(currentDate string) MidConversationMessage {
	return MidConversationMessage{
		Type:      "date_change",
		Content:   fmt.Sprintf("[System Note] The current date is now %s. Please use this as reference for any date-related queries.", currentDate),
		Timestamp: time.Now(),
	}
}

// ToMessage 将 MidConversationMessage 转换为 LLM Message。
func (m MidConversationMessage) ToMessage() Message {
	return SystemMessage(m.Content)
}

// InsertMidConversationMessages 在消息列表末尾插入中间对话系统消息。
// 用于在每轮对话前注入日期变更、上下文更新等信息。
func InsertMidConversationMessages(messages []Message, midMsgs ...MidConversationMessage) []Message {
	if len(midMsgs) == 0 {
		return messages
	}
	result := make([]Message, 0, len(messages)+len(midMsgs))
	result = append(result, messages...)
	for _, m := range midMsgs {
		result = append(result, m.ToMessage())
	}
	return result
}

// SummarizeHead 将给定的一组旧消息（通常是滑窗溢出要丢弃的最早整轮）压缩为
// 一段结构化摘要文本，供 ContextManager 在消息数超过滑窗上限时，用单条摘要消息
// 替代删除这些整轮，避免纯删除导致早期上下文永久丢失（持久 subagent 多轮对话场景）。
//
// 与 Compact 的区别：
//   - 只做「摘要生成」，不裁剪工具输出、不保护 tail；
//   - 不维护全局 previousSummary 增量状态（每次独立摘要传入的 head），因此可安全
//     嵌入 ContextManager 的裁剪流程，而不会污染主 Agent 的增量锚定摘要；
//   - model 指定摘要所用 LLM 模型（通常与 subagent 同模型）。
//
// modelMaxTokens is the configured output limit of model (ModelDef.MaxTokens;
// 0 = unknown). A cut-off summary is returned as an error so callers fall back
// to their non-summary path.
func (c *Compactor) SummarizeHead(ctx context.Context, provider Provider, model string, head []Message, modelMaxTokens int) (string, error) {
	if len(head) == 0 {
		return "", nil
	}
	if provider == nil {
		return "", fmt.Errorf("compactor: no provider for head summarization")
	}
	prompt := c.buildSummaryPrompt(head)
	maxTokens := ResolveMaxOutputTokens(modelMaxTokens, c.liveConfig().SummaryMaxTokens, DefaultMaxOutputTokens)
	maxTokens = c.policy.MaxTokens(PurposeSummarizeHead, maxTokens, DefaultMaxOutputTokens)
	params := GenerateParams{
		Model:     ChatModel(model),
		System:    CompactionSystemPrompt,
		Messages:  []Message{UserMessage(prompt)},
		MaxTokens: &maxTokens,
	}
	c.policy.Apply(PurposeSummarizeHead, &params)
	result, err := provider.DoGenerate(ctx, params)
	if err != nil {
		return "", err
	}
	if result.FinishReason == FinishReasonLength {
		return "", fmt.Errorf("compactor: head summary cut off by the output limit (max_tokens %d)", maxTokens)
	}
	return AttachSandboxPaths(result.Text, head), nil
}

// ============================================================================
// PrepareStep hook：自动上下文压缩
// ============================================================================

// CompactionPrepareStep 返回一个 PrepareStep hook 函数。
// 在 OrchestrateStream/OrchestrateGenerate 的每一步之前自动执行上下文压缩。
//
// 使用方式：
//
//	cfg := &llm.OrchestrateConfig{
//	    Params: params,
//	    MaxSteps: 10,
//	    PrepareStep: llm.CompactionPrepareStep(compactor),
//	}
//	result, err := llm.OrchestrateStream(ctx, provider, cfg)
func CompactionPrepareStep(compactor *Compactor) func(*GenerateParams) *GenerateParams {
	return func(params *GenerateParams) *GenerateParams {
		if compactor == nil {
			return nil
		}
		if !compactor.ShouldCompact(*params) {
			return nil
		}

		// 无 LLM provider 的 prune-only 模式
		pruned := compactor.PruneToolOutputs(params.Messages)
		newParams := *params
		newParams.Messages = pruned
		return &newParams
	}
}

// CompactionPrepareStepWithProvider 返回一个带 LLM 摘要能力的 PrepareStep hook。
func CompactionPrepareStepWithProvider(compactor *Compactor, provider Provider) func(context.Context) func(*GenerateParams) *GenerateParams {
	return CompactionPrepareStepWithProviderAndModel(compactor, provider, nil)
}

// CompactionPrepareStepWithProviderAndModel 与上面相同，但摘要走独立的快模型。
//
// 压缩一旦开始频繁触发，每次摘要都是一次完整生成；用主模型（尤其是慢的推理模型）
// 做摘要会把省下来的时间又吃回去。summaryModel 只作用于摘要请求，主链路模型不变。
// ⚠️ provider 与 summaryModel 必须配套：调用方要么两个都给，要么都留主链路的。
func CompactionPrepareStepWithProviderAndModel(compactor *Compactor, provider Provider, summaryModel *Model) func(context.Context) func(*GenerateParams) *GenerateParams {
	var target *CompactionSummaryTarget
	if summaryModel != nil {
		target = &CompactionSummaryTarget{Provider: provider, Model: summaryModel}
	}
	return CompactionPrepareStepWithTarget(compactor, provider, target)
}

// CompactionPrepareStepWithTarget 与 CompactionPrepareStepWithProvider 相同，
// 但允许摘要优先走独立的快模型（target，携带自身的采样/输出上限/上下文窗口），
// 并在快模型未就绪、被配置关闭、上下文窗口不足或调用失败时自动回退到 mainProvider。
func CompactionPrepareStepWithTarget(compactor *Compactor, mainProvider Provider, target *CompactionSummaryTarget) func(context.Context) func(*GenerateParams) *GenerateParams {
	return func(ctx context.Context) func(*GenerateParams) *GenerateParams {
		return func(params *GenerateParams) *GenerateParams {
			if compactor == nil || !compactor.ShouldCompactIn(ctx, *params) {
				return nil
			}

			newParams, err := compactor.compactWithTarget(ctx, *params, mainProvider, target)
			if errors.Is(err, ErrCompactionRunLimit) {
				// The run is not converging. Leave the error on the compactor
				// so the orchestrate loop can abort instead of summarizing forever.
				return nil
			}
			if err != nil {
				// 压缩失败，降级为 prune-only
				newParams = *params
				newParams.Messages = compactor.PruneToolOutputs(params.Messages)
			}
			return &newParams
		}
	}
}
