package subagent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kasuganosora/thinkbot/agent/tools"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/util/errs"
	"github.com/kasuganosora/thinkbot/util/log"
	"github.com/kasuganosora/thinkbot/util/traceid"
)

// DefaultMaxConcurrency 是 DelegateMany 的默认并发上限。
// 与单次 spawn 的任务上限（5）对齐，使一次派多任务时真正全并发，
// 而非被旧默认 2 限流成"分批"。可用 SetMaxConcurrency 覆盖，
// 或全局配置 subagent.max_concurrency 覆盖。
const DefaultMaxConcurrency = 5

// ============================================================================
// SubAgentManager — 管理 SubAgent 生命周期
//
// SubAgentManager 让主 Agent 通过工具调用创建和管理 SubAgent。
// 每个被委托的任务在完全隔离的上下文中执行，不会污染主 Agent 的对话历史。
//
// 主要模式：
//   - Delegate（一次性）：创建临时 SubAgent → 执行任务 → 返回结果 → 自动关闭
//   - DelegateMany（并发批量）：同时创建多个 SubAgent 并行执行多个任务
//   - Spawn/Chat/Close（持久化）：创建有状态的 SubAgent → 多轮对话 → 手动关闭
// ============================================================================

// SubAgentManager 管理主 Agent 可调用的 SubAgent 实例。
type SubAgentManager struct {
	// mu 用 RWMutex：toolMgr/baseCtx/defaultToolSteps 属读多写少
	// （SetToolResolver 通常只在装配期写一次，而每次 Delegate 都要读），
	// 读路径用 RLock 可避免与写入构成 data race 又不串行化并发委托。
	mu              sync.RWMutex
	provider        llm.Provider // 从主 Agent 继承
	model           string       // 从主 Agent 继承
	subagents       map[string]*SubAgent
	counter         int64
	defaultOpts     []Option // 所有 SubAgent 默认继承的选项
	delegateTimeout time.Duration

	// 并发控制
	maxConcurrency int // DelegateMany 的最大并发数（0=不限制）

	// toolMgr 是可选的「主 Agent 工具解析器」。非 nil 时，委托创建的子 Agent
	// 会解析主 Agent 在子 Agent 场景下可用的全部工具（exec/读/写/列目录等，
	// 由 scope 自动排除 spawn 防套娃），并注入执行回路使其能像主 Agent 一样
	// 操作工作空间。nil 表示子 Agent 不携带任何工具（纯 LLM，旧行为，如 workflow 分析器）。
	toolMgr *tools.ToolManager
	// baseCtx 是解析子 Agent 工具时的会话上下文模板（通常只填 BotID；
	// IsSubagent 在 resolveTools 时强制置 true）。
	baseCtx tools.ToolSessionContext
	// defaultToolSteps 是带工具回路时的默认最大 LLM 步数预算（0 = 包默认）。
	defaultToolSteps int
}

// SubAgentInfo 描述一个活跃的持久化 SubAgent。
type SubAgentInfo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Turns int    `json:"turns"`
}

// TaskResult 是 DelegateMany 中单个任务的执行结果。
type TaskResult struct {
	Task    string `json:"task"`
	Text    string `json:"text"`
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

// NewSubAgentManager 创建 SubAgent 管理器。
//
// provider 和 model 从主 Agent 的 LLMBundle 继承。
// defaultOpts 是所有 SubAgent 默认继承的配置（如温度、滑动窗口大小）。
func NewSubAgentManager(provider llm.Provider, model string, defaultOpts ...Option) *SubAgentManager {
	return &SubAgentManager{
		provider:        provider,
		model:           model,
		subagents:       make(map[string]*SubAgent),
		defaultOpts:     defaultOpts,
		delegateTimeout: 120 * time.Second,
		maxConcurrency:  DefaultMaxConcurrency,
	}
}

// SetDelegateTimeout 设置 delegate 工具的超时时间。
// 应在 Delegate/DelegateMany 调用前设置。
func (m *SubAgentManager) SetDelegateTimeout(d time.Duration) {
	m.mu.Lock()
	m.delegateTimeout = d
	m.mu.Unlock()
}

// DelegateTimeout 返回当前的委托超时配置。
// 供上层（如 workflow.Setup）与测试校验装配结果——曾因该值被写在条件分支内
// 导致部分引擎实例静默保持 120s 默认值，故需要可断言。
func (m *SubAgentManager) DelegateTimeout() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.delegateTimeout
}

// SetMaxConcurrency 设置 DelegateMany 的最大并发数。
// 应在 DelegateMany 调用前设置。
func (m *SubAgentManager) SetMaxConcurrency(n int) {
	if n > 0 {
		m.mu.Lock()
		m.maxConcurrency = n
		m.mu.Unlock()
	}
}

// SetToolResolver 让委托创建的子 Agent 继承主 Agent 的可用工具（经 scope 过滤，
// 自动排除 spawn 防套娃），从而能操作工作空间（exec/读/写/列目录等）。
// base 通常只填 BotID；解析时 IsSubagent 会被强制置 true。执行期 ctx 带有父回合会话
// 上下文时（spawn），改用父回合身份并与父回合工具取交集，见 resolveToolsWith。
// 不调用本方法（或传 nil toolMgr）则子 Agent 不携带工具（纯 LLM，旧行为）。
func (m *SubAgentManager) SetToolResolver(toolMgr *tools.ToolManager, base tools.ToolSessionContext) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.toolMgr = toolMgr
	m.baseCtx = base
}

// HasToolResolver reports whether a ToolManager is configured on this manager so
// delegated subagents run with a tool-calling loop.
func (m *SubAgentManager) HasToolResolver() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.toolMgr != nil
}

// SetDefaultToolSteps 设置带工具执行回路时的默认最大 LLM 步数预算（0 = 包默认）。
// 应在 Delegate/DelegateMany/Spawn 调用前设置。
func (m *SubAgentManager) SetDefaultToolSteps(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaultToolSteps = n
}

// SetAutoCompact 为所有委托/派生的 subagent 默认开启上下文压缩。
// 应在 Delegate/Spawn 前调用（装配期）。实现上把无状态的 WithAutoCompact
// 与 WithReduction 选项追加进 defaultOpts——所有创建站点都经
// mergeOptionLists(defaultOpts, ...) 继承它，且 mergeOptionLists 会拷贝成新切片、
// 不污染原数组。
//
// 同时开启两层防御（二者针对的是不同失控模式，缺一不可）：
//   - WithAutoCompact：每个 subagent 各自 new 一个独立 Compactor
//     （DefaultCompactionConfig），内部 previousSummary/compactionCount 状态互不
//     污染（DelegateMany 并发安全）。它按「对话轮次」切分旧头部做 LLM 摘要，
//     主要服务多轮场景。
//   - WithReduction(DefaultReductionConfig)：in-loop 轻量缩减（按 step 而非轮次
//     裁剪超大/过旧工具结果），这是单轮委托（工作流子 Agent 读大文件→跑命令的
//     循环）context 爆炸的核心防线——语义压缩在单轮下几乎触发不到，而 reducer
//     按 step 工作，真正压住「context 爆炸 → 30min 硬上限」失控流。
//
// enable=false 时为空操作（保持关闭）。
func (m *SubAgentManager) SetAutoCompact(enable bool) {
	if !enable {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaultOpts = append([]Option(nil), append(m.defaultOpts,
		WithAutoCompact(),
		WithReduction(llm.DefaultReductionConfig()),
	)...)
}

// SetCompactionFactory installs the Compactor builder used by auto-compact.
// Each delegated subagent calls fn once so compactors stay isolated.
// The factory should copy the active model's context length and the
// configured trigger cap into CompactionConfig.
func (m *SubAgentManager) SetCompactionFactory(fn func() *llm.Compactor) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaultOpts = append([]Option(nil), append(m.defaultOpts, WithCompactionFactory(fn))...)
}

// SetSummaryTarget installs the optional light-model selector for summaries.
func (m *SubAgentManager) SetSummaryTarget(fn func(context.Context) *llm.CompactionSummaryTarget) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.defaultOpts = append([]Option(nil), append(m.defaultOpts, WithSummaryTarget(fn))...)
}

// resolveTools 解析子 Agent 场景下可用的工具列表（IsSubagent=true）。
// toolMgr 为 nil 时返回 nil（子 Agent 不带工具）。
//
// 并发安全：toolMgr/baseCtx 由 SetToolResolver 在写锁下修改，这里必须先在
// 读锁内快照，再到锁外调用 ResolveTools（外部调用可能耗时，不宜持锁）。
// 早期版本裸读这两个字段，与 SetToolResolver 构成 data race（-race 可复现）。
//
// 注意：本方法自带加锁，**不可**在已持有 m.mu 的路径中调用；
// 持锁路径（如 Spawn）请改用 resolveToolsLocked。
func (m *SubAgentManager) resolveTools(ctx context.Context) ([]llm.Tool, error) {
	m.mu.RLock()
	toolMgr, sctx := m.toolMgr, m.baseCtx
	m.mu.RUnlock()
	return resolveToolsWith(ctx, toolMgr, sctx)
}

// resolveToolsLocked 与 resolveTools 等价，但假定调用方已持有 m.mu（读或写锁），
// 因此自身不再加锁，避免重入死锁。
func (m *SubAgentManager) resolveToolsLocked(ctx context.Context) ([]llm.Tool, error) {
	return resolveToolsWith(ctx, m.toolMgr, m.baseCtx)
}

// resolveToolsWith 是解析逻辑的无状态实现，供加锁/已持锁两个入口复用。
//
// 若 ctx 带有父回合的工具会话上下文（LLMStage 经 tools.ContextWithSessionContext 注入，
// spawn 工具执行时即是），子代理继承父回合的平台 / 会话 / 用户身份 / 系统会话标记做权限
// 评估，再与父回合自身可用的工具取交集：子代理拿到父回合在子代理场景可用的工具，
// 但绝不多于父回合。BotID 以装配期 base 为准（管理器按 bot 隔离）。
// 没有父上下文（如工作流 / 持久 Spawn）时沿用 base（旧行为）。
func resolveToolsWith(ctx context.Context, toolMgr *tools.ToolManager, base tools.ToolSessionContext) ([]llm.Tool, error) {
	if toolMgr == nil {
		return nil, nil
	}
	parent, inherited := tools.SessionContextFromContext(ctx)
	if !inherited || parent.IsSubagent {
		sctx := base
		sctx.IsSubagent = true
		return toolMgr.ResolveTools(ctx, &sctx)
	}
	if base.BotID != "" {
		parent.BotID = base.BotID
	}
	parentTools, err := toolMgr.ResolveTools(ctx, &parent)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(parentTools))
	for _, t := range parentTools {
		allowed[t.Name] = true
	}
	sctx := parent
	sctx.IsSubagent = true
	sctx.InheritedFromParent = true
	subTools, err := toolMgr.ResolveTools(ctx, &sctx)
	if err != nil {
		return nil, err
	}
	out := subTools[:0:0]
	for _, t := range subTools {
		if allowed[t.Name] {
			out = append(out, t)
		}
	}
	return out, nil
}

// toolStepsSnapshot 在读锁下读取 defaultToolSteps，避免与 SetDefaultToolSteps 竞态。
func (m *SubAgentManager) toolStepsSnapshot() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.defaultToolSteps
}

// ============================================================================
// 流式委托 + 卡死看门狗
// ============================================================================

const (
	// defaultDelegateStuckTimeout DelegateStream 卡死看门狗默认阈值：
	// 流式 LLM 调用连续无 token 输出超过该时长即判定卡死并终止。默认 180s。
	defaultDelegateStuckTimeout = 180 * time.Second
	// delegateHardTimeoutFactor 硬上限相对卡死阈值的倍数，作为绝对兜底。
	//
	// 关键语义区分（曾踩坑）：卡死看门狗 stuck 是基于「连续无 token 输出的静默时长」，
	// 而硬上限 hard 是「总运行时间」的绝对上限（墙钟）。两者必须不同义：
	//   - 持续吐 token 的 agent 永不会被 stuck 杀掉（哪怕很慢）——这是看门狗的本意；
	//   - 硬上限只作为最后的绝对兜底，拦住「永远在吐 token 但永不结束」的失控流，
	//     防止工作流节点无限挂起。
	//
	// 倍数取较大值（stuck×10）：stuck=3min 时硬上限=30min，给正常慢任务充足余量。
	// 之前用 ×3=9min，会误杀正常在干活的 review 节点（实测 wf-00806b0d n1 节点
	// 持续产出片段却被 9m 墙钟硬上限强制终止）。需要更激进的绝对兜底可调小此倍数，
	// 但务必保证 > 正常单节点最大耗时。
	delegateHardTimeoutFactor = 10
)

// HardTimeoutFor is the watchdog wall-clock cap for a stuck threshold.
// Every caller that describes or enforces that cap must use this function
// so the prompt text and the kill timer cannot drift apart.
func HardTimeoutFor(stuck time.Duration) time.Duration {
	if stuck <= 0 {
		return 0
	}
	return stuck * delegateHardTimeoutFactor
}

const (
	// delegateWatchdogTick 看门狗轮询间隔（上限）。
	//
	// 实际间隔会按卡死阈值收紧为 stuck/2，但不超过此值——默认 stuck=180s 时
	// 5s 精度（约 2.8% 误差）已足够，没必要更频繁地唤醒。
	delegateWatchdogTick = 5 * time.Second
	// delegateMinWatchdogTick 看门狗轮询间隔的下限。
	//
	// 间隔按 stuck/2 收紧后不得小于此值：stuck 配得极小时（如 200ms），
	// 收紧到 100ms 会让看门狗每秒唤醒 10 次，纯属空耗 CPU。
	// 此时宁可牺牲判定精度——stuck 小到这个量级本身就说明配置不合理。
	delegateMinWatchdogTick = 100 * time.Millisecond
	// delegateMaxStartupGrace 首 token 宽限期上限：尚未收到任何 token 时，
	// 启动后不足该时长不判卡死，容忍 LLM「思考」阶段（读长输入 + 推理）无输出。
	// 实际宽限期取 stuckTimeout/2，并受此上限约束。
	delegateMaxStartupGrace = 60 * time.Second
	// delegateLeakGrace 看门狗取消后，等待违规 provider（不响应 ctx 取消、不关闭
	// 流 channel）主动结束的宽限时长。超时则强制停止 drain，避免消费 goroutine 泄漏。
	delegateLeakGrace = 30 * time.Second
)

// computeDelegateManyBounds 计算 DelegateMany 单个子任务的卡死看门狗阈值(stuck)
// 与总运行时长的绝对硬上限(hard)。
//
// 设计要点：
//   - stuck 默认 defaultDelegateStuckTimeout(180s)，**绝不**用 effectiveTimeout/factor
//     推导。旧实现 stuck=effectiveTimeout/10 在默认 120s 管理超时下退化为 12s、bot
//     10min 配置下为 60s，会把任何「单条工具调用耗时 >阈值」的子 Agent 误判卡死杀掉
//     （工具执行期间编排循环不吐流片段，沉默时长=工具执行时长，见 llm/orchestrate.go
//     runTool）。DelegateStream 已固定 180s 默认，此处对齐以避免同类误杀。
//   - hard = stuck * delegateHardTimeoutFactor，作为「总运行时间」的绝对兜底；若
//     effectiveTimeout>0 且 hard 超过它，则收口到 effectiveTimeout（delegateTimeout）。
//   - 保证 stuck <= hard 恒成立（若 effectiveTimeout 极小导致 hard<stuck）。
func computeDelegateManyBounds(stuckTimeout, effectiveTimeout time.Duration) (stuck, hard time.Duration) {
	if stuckTimeout <= 0 {
		stuck = defaultDelegateStuckTimeout
	} else {
		stuck = stuckTimeout
	}
	hard = HardTimeoutFor(stuck)
	if effectiveTimeout > 0 && hard > effectiveTimeout {
		hard = effectiveTimeout
	}
	if stuck > hard {
		stuck = hard
	}
	return stuck, hard
}

// watchdogTickFor 按卡死阈值与硬上限共同推导看门狗的轮询间隔。
//
// 曾经固定用 delegateWatchdogTick(5s)，这有一个真实缺陷：**看门狗无法检测比
// 轮询间隔更短的阈值**。stuck=2s 时每 5s 才醒一次，等它醒来流可能早已自行
// 结束，判定形同虚设（TestDelegateMany_ExplicitStuckStillKills 因此长期
// flaky——它设 stuck=2s，能否判定取决于 tick 与流结束的竞速）。
//
// **两个阈值都在同一个 tick 循环里判定**（streamWithWatchdog）：
// 卡死判定看 stuck，硬上限判定看 hard。因此间隔必须同时小于二者。
// 通常 hard = stuck × 10 更宽松，但 computeDelegateManyBounds 会把 hard
// 收口到 effectiveTimeout，届时 hard 可能反而比 stuck 更窄。故取二者较小值。
//
// 取 min/2 保证在较窄的那个窗口内至少醒两次，既能按时判定，又留出一次调度
// 抖动的余量。两端都收口：
//   - 上限 delegateWatchdogTick：阈值很大时（默认 180s）没必要频繁唤醒
//   - 下限 delegateMinWatchdogTick：阈值配得极小时（如 200ms）避免每秒醒
//     十次空耗 CPU。此时宁可牺牲判定精度——小到该量级本身就是配置问题
func watchdogTickFor(stuck, hard time.Duration) time.Duration {
	// 取两个阈值中较窄的那个——间隔必须能同时满足二者的判定精度。
	// 忽略非正值：0 表示该阈值未设置（由调用方回退为默认），不应参与收紧。
	narrowest := stuck
	if hard > 0 && (narrowest <= 0 || hard < narrowest) {
		narrowest = hard
	}

	tick := delegateWatchdogTick
	if half := narrowest / 2; narrowest > 0 && half < tick {
		tick = half
	}
	if tick < delegateMinWatchdogTick {
		tick = delegateMinWatchdogTick
	}
	return tick
}

// Delegate 创建一个临时 SubAgent，执行任务后自动关闭（一次性委托模式）。
//
// 已收敛为 DelegateStream 的薄封装：同样享有卡死看门狗保护，并消除了旧版
// 「context.WithTimeout 一刀切（120s）」的死路径——旧路径遇到慢但活着的子 Agent
// （如处理超长输入）会被强制中断，且工具挂死时也无看门狗探活。
// 如需调整阈值请用 WithStuckTimeout；WithCallTimeout 对本方法不再生效
// （已由卡死看门狗取代，见 DelegateStream 注释）。
func (m *SubAgentManager) Delegate(ctx context.Context, systemPrompt, task string, opts ...Option) (string, error) {
	return m.DelegateStream(ctx, systemPrompt, task, opts...)
}

// DelegateStream 创建临时 SubAgent，流式执行任务，并用卡死看门狗保护。
//
// 与 Delegate（固定超时一刀切）不同，DelegateStream 用「卡死看门狗」判断 LLM 是否真卡死：
//   - 只要 LLM 持续输出 token（哪怕很慢）就不杀——正常处理超长 prompt（如 86 个 lint 问题）
//     不会因固定超时被迫中断；
//   - 只有连续 stuckTimeout 无任何 token（且已过首 token 宽限期）才判定「卡死」并终止；
//   - 硬上限 = stuckTimeout × delegateHardTimeoutFactor（派生，不写死），是「总运行时间」的
//     绝对兜底上限（墙钟），只拦住「永远在吐 token 但永不结束」的失控流；
//     正常持续吐 token 的 agent 不会被 hard 杀掉，只有到达很大的绝对上限才终止
//     （倍数取较大值，避免误杀正常慢任务，见 delegateHardTimeoutFactor）。
//
// 带工具的场景（子 Agent 注入主 Agent 工作空间工具）：同样启用看门狗，但任意流片段
// （含工具调用/结果）都算活跃信号——长 exec 在首尾产生工具片段、且自身有超时保护，
// 不会被误判卡死；只有 LLM 彻底沉默才触发卡死判定。
//
// 参数：
//   - WithStuckTimeout(d)：覆盖卡死阈值（默认 180s）；WithCallTimeout 对本方法无效。
//
// 返回完整文本；被看门狗终止时返回带 stuck/hard 区分的错误。
func (m *SubAgentManager) DelegateStream(ctx context.Context, systemPrompt, task string, opts ...Option) (string, error) {
	// 一次委托里的多步调用共用入口时的快照。下一次委托再读最新快照。
	ctx = llm.PinWork(ctx, m.provider)
	_, _, defaultOpts := m.snapshotConfig()
	allOpts := mergeOptionLists(defaultOpts, systemPrompt, opts...)

	// Inject the parent agent's subagent tools unless the caller opted out.
	// A caller-supplied tool-step budget wins over the manager default so a
	// planner (the workflow analyzer) can cap exploration without shortening
	// every node that shares this manager.
	if !hasSkipTools(opts...) {
		if resolved, err := m.resolveTools(ctx); err == nil && len(resolved) > 0 {
			tools, emptied := applyToolAllowlist(resolved, opts)
			if emptied {
				if l := traceid.L(ctx); l != nil {
					l.Warnw("subagent: tool allowlist filtered out every tool",
						"allowlist", toolAllowlistFrom(opts...), "available", len(resolved))
				}
			}
			allOpts = append(allOpts, delegateToolOptions(opts, tools, m.toolStepsSnapshot())...)
		}
	}

	sa := New(m.provider, m.model, allOpts...)
	defer sa.Close()

	// 带工具：同样走下方统一的卡死看门狗（streamWithWatchdog 把任意流片段视为活跃，
	// 长 exec 在首尾产生工具调用/结果片段、且其自身有 sandbox 超时保护，不会被误判卡死；
	// 只有 LLM 彻底沉默才触发卡死判定）。不再提前返回。

	// 解析卡死阈值（stuck）与硬上限（hard = stuck × factor，派生，不写死）
	stuck := sa.stuckTimeout
	if stuck <= 0 {
		stuck = defaultDelegateStuckTimeout
	}
	hard := HardTimeoutFor(stuck)

	return m.streamWithWatchdog(ctx, sa, task, stuck, hard)
}

// streamWithWatchdog 在卡死看门狗保护下运行一个 SubAgent 的一次流式任务。
//
// 与 Delegate/DelegateMany 早期用的「context.WithTimeout 一刀切」不同，看门狗区分
// 「慢但活着」与「真卡死」：
//   - 只要流持续产出任意片段（文本/推理 token、工具调用、工具结果）即视为活跃，
//     正常处理超长 prompt 或慢思考模型不会被中断；带工具时，长 exec 在首尾产生工具
//     片段、且其自身有 sandbox 超时保护，也不会被误判卡死；
//   - 仅当连续 stuck 无任何片段输出（且已过首片段宽限期）才判定卡死并终止；
//   - 硬上限 = stuck × delegateHardTimeoutFactor 是「总运行时间」的绝对兜底上限（墙钟），
//     只拦住「永远在吐片段但永不结束」的失控流；正常持续产出的 agent 不会被 hard 杀掉。
//
// DelegateStream 与 DelegateMany 共用此方法，使 spawn 等带工具的子 Agent 也能真正
// 享受看门狗保护，而非被旧的工具分支逻辑绕过。
func (m *SubAgentManager) streamWithWatchdog(ctx context.Context, sa *SubAgent, task string, stuck, hard time.Duration) (string, error) {
	// streamCtx 才是真正传给流的可取消上下文：看门狗触达 killReason 时 cancel()
	// 才能中止底层 LLM/工具流，否则消费者会永远阻塞在 stream.Stream 上。
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stream, err := sa.Stream(streamCtx, task)
	if err != nil {
		// provider 不支持流式（如仅实现 DoGenerate 的后端 / 测试 mock）：
		// 退化到单次生成 + 硬上限超时。无法做「慢但活着」探活，但至少受 hard 兜底，
		// 比原先 120s 一刀切略好；生产（GLM 等支持流式）仍走下方看门狗。
		if strings.Contains(err.Error(), "stream not supported") {
			return m.chatWithHardTimeout(ctx, sa, task, hard)
		}
		return "", errs.Wrapf(err, "subagent stream failed")
	}

	var (
		lastActivity int64 // atomic: 上次收到任意片段的 unix nano
		gotFirst     int32 // atomic: 是否已收到首个片段
		killReason   string
	)
	startTime := time.Now()
	atomic.StoreInt64(&lastActivity, startTime.UnixNano())

	watchdogDone := make(chan struct{})
	go func() {
		defer close(watchdogDone)

		// 轮询间隔按两个阈值中较窄的那个收紧（见 watchdogTickFor）：
		// 固定 5s 会让比 5s 更短的阈值根本检测不到。下面卡死与硬上限
		// 两个判定都受此间隔支配，故二者都要参与推导。
		ticker := time.NewTicker(watchdogTickFor(stuck, hard))
		defer ticker.Stop()
		grace := stuck / 2
		if grace > delegateMaxStartupGrace {
			grace = delegateMaxStartupGrace
		}
		for {
			select {
			case <-streamCtx.Done():
				return
			case <-ticker.C:
				now := time.Now()
				elapsed := now.Sub(startTime)
				// 硬上限 = 总运行时间上限（派生：stuck × factor），作为绝对兜底。
				if elapsed > hard {
					killReason = "hard"
					cancel()
					return
				}
				// 首片段宽限期内不判卡死：LLM 读长输入 + 推理阶段可能长时间无输出
				if atomic.LoadInt32(&gotFirst) == 0 && elapsed < grace {
					continue
				}
				idle := now.Sub(time.Unix(0, atomic.LoadInt64(&lastActivity)))
				if idle > stuck {
					killReason = "stuck"
					cancel()
					return
				}
			}
		}
	}()

	var textBuf strings.Builder
	var streamErr error
	var forceStopped bool
	// 泄漏兜底：看门狗在 hard 上限处 cancel 后，合规 provider 会关闭流 channel，
	// 循环随之退出；但若 provider 忽略 ctx 取消、拒不关闭 channel（非合规实现），
	// 消费 goroutine 会永久阻塞——故在 hard+delegateLeakGrace 处强制停止 drain。
	leakGuard := time.NewTimer(hard + delegateLeakGrace)
	defer leakGuard.Stop()
loop:
	for {
		var part llm.StreamPart
		var ok bool
		select {
		case part, ok = <-stream.Stream:
		case <-leakGuard.C:
			forceStopped = true
			cancel() // 强制中止底层流
			break loop
		}
		if !ok {
			break loop // 流正常结束
		}
		// 任意片段都刷新活跃时间戳：文本/推理 token 与工具调用/结果都算活着，
		// 避免一段较长的 exec（仅在首尾产生工具片段）被误判卡死。
		atomic.StoreInt64(&lastActivity, time.Now().UnixNano())
		atomic.StoreInt32(&gotFirst, 1)
		switch p := part.(type) {
		case *llm.TextDeltaPart:
			textBuf.WriteString(p.Text)
		case *llm.ErrorPart:
			streamErr = p.Error
			cancel() // 流内错误：停止消费，触发看门狗退出
		}
	}
	// 流已正常结束（或已被看门狗取消/泄漏兜底强制停止）：通知看门狗退出，避免其阻塞在 ticker 上。
	cancel()
	<-watchdogDone

	// 非合规 provider 未响应 ctx 取消、拒不关闭流 channel：leakGuard 强制截断 drain。
	// 此时无论看门狗此前是否已因 stuck/hard 取消，都应归因为 provider 泄漏，
	// 给出明确且可排障的错误（而非被 "hard" 兜底信息掩盖根因）。
	if forceStopped {
		killReason = "leak"
		streamErr = errs.Newf("subagent 流未在硬上限后正常关闭（provider 未响应取消），已强制截断 drain")
	}

	// 可观测性：看门狗终止（stuck/hard）是子 Agent 失控的关键失败信号，必须落日志。
	// 否则 DelegateMany 直接调用（无进度回调）时该原因会被吞掉，排障时只见
	// 「failed=1」而看不到为什么被杀。
	if killReason != "" {
		if l := traceid.L(ctx); l != nil {
			l.Warnw("subagent: watchdog killed task",
				"reason", killReason,
				"stuck", stuck.String(),
				"hard", hard.String(),
				"name", sa.name,
				"model", sa.model,
			)
		}
	}

	switch {
	case killReason == "stuck":
		return "", errs.Newf("subagent LLM 卡死：连续 %s 无输出（卡死看门狗终止）", stuck)
	case killReason == "hard":
		return "", errs.Newf("subagent 超过硬上限 %s 被强制终止（看门狗兜底）", hard)
	case killReason == "leak":
		return "", errs.Newf("subagent 流未在硬上限后正常关闭（provider 未响应取消），已强制截断 drain")
	case streamErr != nil:
		return "", errs.Wrapf(streamErr, "subagent stream failed")
	}
	// 父 ctx 已截止或取消时，丢掉已经拼出来的半截文本。
	//
	// 流可以在没有任何 ErrorPart 的情况下关掉：适配器把截止误当成
	// context.Canceled 时不发错误；即便发了，ctx 已经结束的 send() 也会丢掉。
	// 编排循环遇到 ctx.Err() 只是 break，然后正常收尾。审查若把这段文本
	// 交给 heuristic，「全部通过」会被当成审查通过。
	if err := ctx.Err(); err != nil {
		return "", errs.Wrapf(err, "subagent stream aborted")
	}
	// The caller asked to hear when the step guard, not the model, ended the
	// turn. Partial text stays on the error so the caller can still salvage a
	// final answer that landed on the last step.
	if sa.reportToolBudget && stream.LoopStoppedByGuard {
		return "", &ToolBudgetError{Reason: stream.LoopStopReason, Text: textBuf.String()}
	}
	return textBuf.String(), nil
}

// chatWithHardTimeout 是不支持流式时的退化路径：单次生成 + 硬上限超时。
// 无流片段可探活，故不做「慢但活着」判定，仅以 hard 作为绝对上限兜底。
func (m *SubAgentManager) chatWithHardTimeout(ctx context.Context, sa *SubAgent, task string, hard time.Duration) (string, error) {
	if hard > 0 {
		var c context.CancelFunc
		ctx, c = context.WithTimeout(ctx, hard)
		defer c()
	}
	res, err := sa.Chat(ctx, task)
	if err != nil {
		return "", errs.Wrapf(err, "subagent chat failed")
	}
	return res, nil
}

// 每个任务在独立的 SubAgent 中执行，互不影响。
// 返回每个任务的结果（顺序与输入一致）。
// DelegateProgressHandler 接收 DelegateMany 内每个子 Agent 的生命周期进度通知，
// 用于把「多个子 Agent 并行」的过程实时推到 UI（而非等全部完成后才一次性返回）。
//   - phase: "start"（子 Agent 实际开始执行）/ "done"（完成，res 非 nil）
//   - index/total: 当前第几个 / 总共几个（1-based）
//   - elapsed: 该子 Agent 耗时（start 时为 0）
type DelegateProgressHandler func(phase string, index, total int, task string, elapsed time.Duration, res *TaskResult)

type delegateProgressKey struct{}

// WithDelegateProgress 将进度回调挂到 ctx，DelegateMany 在执行时会按子 Agent 生命周期回调。
// spawn 工具用它把并行进度实时推到前端，解决「spawn 同步阻塞导致看不出并行」的体感问题。
func WithDelegateProgress(ctx context.Context, fn DelegateProgressHandler) context.Context {
	return context.WithValue(ctx, delegateProgressKey{}, fn)
}

func delegateProgressFromCtx(ctx context.Context) DelegateProgressHandler {
	if fn, ok := ctx.Value(delegateProgressKey{}).(DelegateProgressHandler); ok {
		return fn
	}
	return nil
}

func (m *SubAgentManager) DelegateMany(ctx context.Context, systemPrompt string, tasks []string, opts ...Option) []TaskResult {
	ctx = llm.PinWork(ctx, m.provider)
	// 快照配置（线程安全）
	timeout, maxConc, defaultOpts := m.snapshotConfig()

	// 预计算合并选项（WithCallTimeout 可能覆盖默认超时）
	allOpts := mergeOptionLists(defaultOpts, systemPrompt, opts...)

	// 注入主 Agent 在子 Agent 场景可用的工具（如有），使其能操作工作空间。
	// 但若调用方显式要求跳过工具（如 Analyzer 纯 LLM 任务），则不注入。
	// 未跳过时按 WithToolAllowlist 的白名单收敛（空白名单 = 不过滤）。
	if !hasSkipTools(opts...) {
		if resolved, err := m.resolveTools(ctx); err == nil && len(resolved) > 0 {
			tools, emptied := applyToolAllowlist(resolved, opts)
			if emptied {
				if l := traceid.L(ctx); l != nil {
					l.Warnw("subagent: tool allowlist filtered out every tool",
						"allowlist", toolAllowlistFrom(opts...), "available", len(resolved))
				}
			}
			allOpts = append(allOpts, delegateToolOptions(opts, tools, m.toolStepsSnapshot())...)
		}
	}

	// 创建临时实例提取 callTimeout
	dummy := New(m.provider, m.model, allOpts...)
	effectiveTimeout := timeout
	if dummy.callTimeout > 0 {
		effectiveTimeout = dummy.callTimeout
	}
	dummy.Close()

	results := make([]TaskResult, len(tasks))

	var sem chan struct{}
	if maxConc > 0 {
		sem = make(chan struct{}, maxConc)
	}
	var wg sync.WaitGroup

	for i, task := range tasks {
		wg.Add(1)
		go func(idx int, t string) {
			defer wg.Done()
			if sem != nil {
				sem <- struct{}{}
				defer func() { <-sem }()
			}

			// 进度：子 Agent 实际开始执行（信号量放行后，真正并发起跑）
			if ph := delegateProgressFromCtx(ctx); ph != nil {
				ph("start", idx+1, len(tasks), t, 0, nil)
			}
			startAt := time.Now()

			// 每个 SubAgent 有独立的超时上下文。
			// 子 Agent 执行 ctx 直接继承传入的 ctx（即消息级 ctx / msgCtx）：
			//   - 用户点击 stop（handleChatAbort → AbortMessage）会取消 msgCtx，从而精确
			//     终止正在跑的子 Agent；
			//   - 客户端断连不再取消 msgCtx（handler 断连分支已不再调用 AbortMessage，
			//     Bot 在独立 botCtx 运行），因此关页面不会腰斩后台长任务。
			// 子 Agent 仍受自身 effectiveTimeout（delegateTimeout）+ 卡死看门狗兜底，
			// 临时 SubAgent 执行完自动 Close，不会永久泄漏。
			taskCtx := ctx
			if effectiveTimeout > 0 {
				var cancel context.CancelFunc
				taskCtx, cancel = context.WithTimeout(ctx, effectiveTimeout)
				defer cancel()
			}

			sa := New(m.provider, m.model, allOpts...)
			defer sa.Close()

			// 卡死看门狗（与 DelegateStream 同一套语义）：慢但活着不杀，只有彻底
			// 沉默超过 stuck 才终止，hard 作总运行时长的绝对兜底。
			// stuck 默认 defaultDelegateStuckTimeout(180s)，**绝不**用
			// effectiveTimeout/factor 推导——旧实现 stuck=effectiveTimeout/10
			// 在默认 120s 管理超时下退化为 12s、bot 10min 配置下为 60s，会把任何
			// 「单条工具调用 >阈值」的子 Agent 误判卡死杀掉（看门狗自己成了杀手）。
			stuck, hard := computeDelegateManyBounds(sa.stuckTimeout, effectiveTimeout)

			reply, err := m.streamWithWatchdog(taskCtx, sa, t, stuck, hard)
			res := TaskResult{Task: t, Text: reply, Success: err == nil}
			if err != nil {
				res.Error = err.Error()
			}
			// 服务端审计日志：即便无进度回调（非 spawn 直接调用 DelegateMany），
			// 也能在日志里看到每个子 Agent 的成败与耗时，便于排障。
			if l := traceid.L(ctx); l != nil {
				if res.Success {
					l.Infow("subagent: task done",
						"index", idx+1, "total", len(tasks),
						"elapsed", time.Since(startAt).String(), "task", t)
				} else {
					l.Warnw("subagent: task failed",
						"index", idx+1, "total", len(tasks),
						"elapsed", time.Since(startAt).String(),
						"error", res.Error, "task", t)
				}
			}
			// 进度：子 Agent 完成，推实时结果，让前端看见「多个在并行、逐个完成」
			if ph := delegateProgressFromCtx(ctx); ph != nil {
				ph("done", idx+1, len(tasks), t, time.Since(startAt), &res)
			}
			results[idx] = res
		}(i, task)
	}

	wg.Wait()

	// 服务端汇总日志：即使是非 spawn 直接调用 DelegateMany（无进度回调）时，
	// 也能在日志里看到本轮并发执行的整体成败，便于排障。
	if l := traceid.L(ctx); l != nil {
		ok, fail := 0, 0
		for _, r := range results {
			if r.Success {
				ok++
			} else {
				fail++
			}
		}
		l.Infow("subagent: delegate many complete",
			"total", len(results), "success", ok, "failed", fail, "max_concurrency", maxConc)
	}

	return results
}

// Spawn 创建一个持久化 SubAgent，返回其 ID。
// 该 SubAgent 会维护自己的对话上下文，适合需要多轮交互的场景。
func (m *SubAgentManager) Spawn(systemPrompt, name string, opts ...Option) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	id := fmt.Sprintf("sa-%d", atomic.AddInt64(&m.counter, 1))

	allOpts := make([]Option, 0, len(m.defaultOpts)+len(opts)+2)
	allOpts = append(allOpts, m.defaultOpts...)
	allOpts = append(allOpts, WithID(id))
	if name != "" {
		allOpts = append(allOpts, WithName(name))
	}
	if systemPrompt != "" {
		allOpts = append(allOpts, WithSystemPrompt(systemPrompt))
	}
	allOpts = append(allOpts, opts...)

	// 注入主 Agent 在子 Agent 场景可用的工具（如有），使其能操作工作空间。
	// 与 Delegate 系保持一致：调用方显式 WithSkipTools() 时不注入工具。
	// Spawn 已持有 m.mu 写锁，故使用 resolveToolsLocked 避免重入死锁。
	if !hasSkipTools(opts...) {
		if resolved, err := m.resolveToolsLocked(context.Background()); err == nil && len(resolved) > 0 {
			tools, emptied := applyToolAllowlist(resolved, opts)
			if emptied {
				// Spawn 持锁路径传的是 Background ctx，traceid.L 取不到日志器，
				// 退化为全局 logger（与 traceid.WithLoggerFrom 的兜底一致）。
				// emptied 是配置错误级信号，不能静默丢弃。
				if l := log.Logger; l != nil {
					l.Warnw("subagent: tool allowlist filtered out every tool",
						"allowlist", toolAllowlistFrom(opts...), "available", len(resolved))
				}
			}
			allOpts = append(allOpts, WithTools(tools...), WithToolSteps(m.defaultToolSteps))
		}
	}

	sa := New(m.provider, m.model, allOpts...)
	m.subagents[id] = sa
	return id, nil
}

// Chat 向持久化 SubAgent 发送消息并返回回复。
//
// 防御：若传入 ctx 无截止时间，则套一层 chatTimeout 墙钟硬上限（默认 10min，
// 可经 WithChatTimeout 覆盖）。持久 subagent 的 Chat 此前无任何超时/看门狗，
// 一旦工具挂死或 LLM 假活会无限阻塞调用方 goroutine——这是与 DelegateMany
// 同类但更隐蔽的卡死隐患，现统一由硬上限兜底。
func (m *SubAgentManager) Chat(ctx context.Context, id, message string) (string, int, error) {
	m.mu.Lock()
	sa, ok := m.subagents[id]
	m.mu.Unlock()
	if !ok {
		return "", 0, fmt.Errorf("subagent %q not found", id)
	}

	chatCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && sa.chatTimeout > 0 {
		var cancel context.CancelFunc
		chatCtx, cancel = context.WithTimeout(ctx, sa.chatTimeout)
		defer cancel()
	}

	reply, err := sa.Chat(chatCtx, message)
	if err != nil {
		return "", 0, err
	}
	return reply, sa.TurnCount(), nil
}

// Close 关闭并移除一个持久化 SubAgent。
func (m *SubAgentManager) Close(id string) error {
	m.mu.Lock()
	sa, ok := m.subagents[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("subagent %q not found", id)
	}
	delete(m.subagents, id)
	m.mu.Unlock()

	sa.Close()
	return nil
}

// List 返回所有活跃的持久化 SubAgent 信息。
func (m *SubAgentManager) List() []SubAgentInfo {
	m.mu.Lock()
	// 快照 SubAgent 引用，避免持 m.mu 时获取 sa.mu 造成锁层级依赖
	ids := make([]string, 0, len(m.subagents))
	agents := make([]*SubAgent, 0, len(m.subagents))
	for id, sa := range m.subagents {
		ids = append(ids, id)
		agents = append(agents, sa)
	}
	m.mu.Unlock()

	result := make([]SubAgentInfo, 0, len(agents))
	for i, sa := range agents {
		result = append(result, SubAgentInfo{
			ID:    ids[i],
			Name:  sa.Name(),
			Turns: sa.TurnCount(),
		})
	}
	return result
}

// CloseAll 关闭所有持久化 SubAgent。
func (m *SubAgentManager) CloseAll() {
	m.mu.Lock()
	for id, sa := range m.subagents {
		sa.Close()
		delete(m.subagents, id)
	}
	m.mu.Unlock()
}

// snapshotConfig 返回当前配置的安全快照（线程安全）。
func (m *SubAgentManager) snapshotConfig() (timeout time.Duration, maxConc int, defaultOpts []Option) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.delegateTimeout, m.maxConcurrency, m.defaultOpts
}

// mergeOptionLists 合并默认选项、系统提示词和额外选项。
func mergeOptionLists(defaultOpts []Option, systemPrompt string, opts ...Option) []Option {
	allOpts := make([]Option, 0, len(defaultOpts)+len(opts)+1)
	allOpts = append(allOpts, defaultOpts...)
	if systemPrompt != "" {
		allOpts = append(allOpts, WithSystemPrompt(systemPrompt))
	}
	allOpts = append(allOpts, opts...)
	return allOpts
}

// hasSkipTools 检查选项列表中是否包含 WithSkipTools()。
// 用于 Delegate/DelegateStream/DelegateMany 在注入工具前判断调用方是否要求跳过工具。
func hasSkipTools(opts ...Option) bool {
	for _, opt := range opts {
		// 创建临时探测实例：仅应用当前 option，检查 skipTools 标志
		probe := &SubAgent{}
		opt(probe)
		if probe.skipTools {
			return true
		}
	}
	return false
}
