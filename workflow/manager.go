package workflow

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	noop_trace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/internal/interaction"
	"github.com/kasuganosora/thinkbot/secret"
	"github.com/kasuganosora/thinkbot/util/errs"
	"github.com/kasuganosora/thinkbot/util/strutil"
)

// ============================================================================
// Manager — 工作流管理器（统一入口）
//
// 职责：
//   - Submit: 异步创建工作流（分析 → 调度执行），立即返回 workflow_id
//   - GetStatus: 查询工作流状态
//   - ListNodes: 查询节点列表（flat / tree）
//   - Control: 重试节点 / 终止工作流
// ============================================================================

// runningInstance 跟踪一个正在执行的工作流。
type runningInstance struct {
	wf        *Workflow
	scheduler *Scheduler
	cancel    context.CancelFunc
	done      chan struct{}
	// stop is set by Terminate before the scheduler exists (analysis phase)
	// so runScheduler does not start work that should already be finished.
	stop bool
	// forceFailed is set by forceFailStale when the stuck-watchdog already persisted
	// WorkflowFailed and emitted workflow.failed so runScheduler does not double-emit.
	forceFailed bool
}

// Manager 管理所有工作流实例。
type Manager struct {
	repo       *Repository
	analyzer   *Analyzer
	executor   NodeExecutor // node runner; tests may substitute a fake
	ec         EngineConfig
	tracer     trace.Tracer
	tp         trace.TracerProvider
	logger     *zap.SugaredLogger
	emitter    *outbound.EventEmitter // 可为 nil（NoOp 模式）
	eventStore EventStore             // 工作流持久化事件存储（始终非 nil；db==nil 时退化为内存实现）

	mu      sync.RWMutex
	running map[string]*runningInstance

	// onWorkflowCompleted 是工作流进入终态后的回调（由 api 层注入），
	// 用于唤醒 agent 继续后续流程。仅当阻塞等待方（task 工具的 waitForTerminal）
	// 已退出（超时/取消）时才触发，避免与正常阻塞返回路径重复唤醒。
	onWorkflowCompleted func(wf *Workflow)

	// consumeMu 保护 consumed 与 needsContinuation 映射。
	consumeMu sync.Mutex
	// consumed 记录「终态结果已由阻塞等待方交付」或「事件路径已触发续跑」的工作流，
	// 用于两条唤醒路径的去重：谁先标记谁负责唤醒，另一方放弃。
	consumed map[string]bool
	// needsContinuation 标记工作流终态后已注入续跑消息，供前端 status 轮询感知。
	needsContinuation map[string]bool

	// recoverOnce 确保 Recover 只执行一次。
	recoverOnce sync.Once

	// sweeperOnce 确保卡死看门狗只启动一次。
	sweeperOnce sync.Once

	// quotaWatchOnce 确保配额续跑看门狗只启动一次。
	quotaWatchOnce sync.Once

	// lastEventPrune 记录上次按保留期清理 workflow_events 的 UnixNano，限流每小时最多执行一次。
	lastEventPrune atomic.Int64

	// closed 在 Close() 调用后置位，防止全局回调残留执行。
	closed atomic.Bool
	// botID 记录该 Manager 归属的 BotID（多 Bot 场景过滤 interaction.OnResolved 回调）。
	botID string
	// botFilter 可选自定义谓词（如 WorkflowService 兜底引擎仅接管无活跃专属引擎的 BotID）。
	botFilter func(botID string) bool
	// unsubInteraction 取消订阅 interaction.Default().OnResolved，防止 Bot 停止/测试泄漏。
	unsubInteraction func()

	// 原子计数器 — 可观测性指标
	metrics ManagerMetrics
}

// 卡死看门狗相关常量。
const (
	// sweepInterval 看门狗扫描周期。
	sweepInterval = 2 * time.Minute
	// analyzingStaleMaxAge 分析阶段无进展上限（分析总时长上限默认 10min，20min 为兜底）。
	analyzingStaleMaxAge = 20 * time.Minute
	// runningStaleMaxAge 执行阶段无进展上限（节点可能耗时较长，给足余量）。
	runningStaleMaxAge = 3 * time.Hour
	// interruptedStaleMaxAge 中断恢复态无进展上限。
	interruptedStaleMaxAge = 30 * time.Minute
	// awaitingInputStaleMaxAge 挂起等待用户输入的最大保留期（对齐 defaultWorkflowInputTimeoutSecs = 24h）。
	awaitingInputStaleMaxAge = 24 * time.Hour
)

// staleThreshold 返回某状态允许的最大无进展时长；非监控状态返回 0。
// WorkflowPaused 属于合法的无限期人工暂停态，不按无进展判死；WorkflowAwaitingInput 遵循 24 小时过期上限。
func staleThreshold(status WorkflowStatus) time.Duration {
	switch status {
	case WorkflowAnalyzing:
		return analyzingStaleMaxAge
	case WorkflowRunning:
		return runningStaleMaxAge
	case WorkflowInterrupted:
		return interruptedStaleMaxAge
	case WorkflowAwaitingInput:
		return awaitingInputStaleMaxAge
	}
	return 0
}

// ManagerMetrics 是工作流管理器的运行时指标（原子计数器快照）。
type ManagerMetrics struct {
	Submitted     atomic.Int64 // 累计提交
	Completed     atomic.Int64 // 累计成功完成
	Failed        atomic.Int64 // 累计失败
	Terminated    atomic.Int64 // 累计终止
	Running       atomic.Int64 // 当前运行中
	NodeExecuted  atomic.Int64 // 累计节点执行次数
	NodeFailed    atomic.Int64 // 累计节点失败次数
	NodeRetries   atomic.Int64 // 累计节点重试次数（不含首次执行）
	NodeReviews   atomic.Int64 // 累计 Review 迭代次数
	NodeSkipped   atomic.Int64 // 累计节点跳过次数（级联 + 终止）
	PersistErrors atomic.Int64 // 累计持久化失败次数
}

// MetricsSnapshot 是 ManagerMetrics 的只读快照，用于序列化展示。
type MetricsSnapshot struct {
	Submitted     int64 `json:"submitted"`
	Completed     int64 `json:"completed"`
	Failed        int64 `json:"failed"`
	Terminated    int64 `json:"terminated"`
	Running       int64 `json:"running"`
	NodeExecuted  int64 `json:"nodeExecuted"`
	NodeFailed    int64 `json:"nodeFailed"`
	NodeRetries   int64 `json:"nodeRetries"`
	NodeReviews   int64 `json:"nodeReviews"`
	NodeSkipped   int64 `json:"nodeSkipped"`
	PersistErrors int64 `json:"persistErrors"`
}

// NewManager 创建工作流管理器。
func NewManager(repo *Repository, analyzer *Analyzer, executor *Executor, tp trace.TracerProvider, ec EngineConfig, logger *zap.SugaredLogger, bus outbound.EventBus) *Manager {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	if tp == nil {
		tp = noop_trace.NewTracerProvider()
	}
	var nodeExec NodeExecutor
	if executor != nil {
		nodeExec = executor
	}
	mgr := &Manager{
		repo:              repo,
		analyzer:          analyzer,
		executor:          nodeExec,
		ec:                ec,
		tracer:            tp.Tracer("github.com/kasuganosora/thinkbot/workflow/manager"),
		tp:                tp,
		logger:            logger.With("stage", "workflow_manager"),
		emitter:           outbound.NewEventEmitter(bus, ""),
		eventStore:        NewEventStore(repo.DB(), logger),
		running:           make(map[string]*runningInstance),
		consumed:          make(map[string]bool),
		needsContinuation: make(map[string]bool),
	}
	mgr.unsubInteraction = interaction.Default().OnResolved(mgr.onInteractionResolved)
	return mgr
}

// Metrics 返回当前指标快照的只读副本。
func (m *Manager) Metrics() (submitted, completed, failed, terminated, running int64) {
	return m.metrics.Submitted.Load(),
		m.metrics.Completed.Load(),
		m.metrics.Failed.Load(),
		m.metrics.Terminated.Load(),
		m.metrics.Running.Load()
}

// MetricsSnapshot 返回包含所有指标的只读快照。
func (m *Manager) MetricsSnapshot() MetricsSnapshot {
	return MetricsSnapshot{
		Submitted:     m.metrics.Submitted.Load(),
		Completed:     m.metrics.Completed.Load(),
		Failed:        m.metrics.Failed.Load(),
		Terminated:    m.metrics.Terminated.Load(),
		Running:       m.metrics.Running.Load(),
		NodeExecuted:  m.metrics.NodeExecuted.Load(),
		NodeFailed:    m.metrics.NodeFailed.Load(),
		NodeRetries:   m.metrics.NodeRetries.Load(),
		NodeReviews:   m.metrics.NodeReviews.Load(),
		NodeSkipped:   m.metrics.NodeSkipped.Load(),
		PersistErrors: m.metrics.PersistErrors.Load(),
	}
}

// ============================================================================
// Submit — 异步提交
// ============================================================================

// SubmitRequest 是提交工作流的请求参数。
type SubmitRequest struct {
	Requirement string // 用户需求文本
	MaxParallel int    // 最大并行度（可选，默认 3）
	// GoalMode 目标模式：开启后 review 节点在节点级迭代仍不通过时，回退到其 Feedback
	// 目标节点重新执行（注入审查意见），形成「工作→审查→修复→审查」的全局闭环，
	// 直到 review 通过或达到最大迭代轮数。
	GoalMode bool
	// GoalMaxIterations 目标模式最大闭环轮数（0 表示使用引擎默认配置）。
	GoalMaxIterations int
	// BotID / SessionID 工作流来源（哪个 bot、哪个会话提交的）。
	// 可为空（非 web 渠道 / 历史调用），落库后供前端刷新页面时按会话恢复卡片。
	BotID     string
	SessionID string
	// Origin 提交回合的身份（见 Workflow.Origin），可为空。
	Origin *Origin
}

// SubmitResult 是提交工作流的立即返回结果。
type SubmitResult struct {
	WorkflowID string `json:"workflowId"`
	Status     string `json:"status"`
	Message    string `json:"message"`
}

// Submit 创建工作流并异步启动分析+执行。
// 立即返回 workflow_id，不等待执行完成。
func (m *Manager) Submit(ctx context.Context, req SubmitRequest) (*SubmitResult, error) {
	ctx, span := m.tracer.Start(ctx, "workflow.manager.submit")
	defer span.End()

	if req.Requirement == "" {
		return nil, errs.New("requirement is empty")
	}

	wfID := GenerateWorkflowID()
	m.metrics.Submitted.Add(1)

	// 创建初始工作流（status=analyzing）
	wf := NewWorkflow(wfID, req.Requirement, nil)
	wf.GoalMode = req.GoalMode
	wf.GoalMaxIterations = req.GoalMaxIterations
	// 记录来源，供前端刷新后按会话恢复卡片、以及排查时定位工作空间。
	wf.BotID = req.BotID
	wf.SessionID = req.SessionID
	wf.Origin = req.Origin
	wf.ConfigFingerprint = m.configFingerprint(wf.GoalMode)

	// 持久化初始状态
	if err := m.repo.Save(wf); err != nil {
		return nil, errs.Wrap(err, "failed to save initial workflow")
	}

	// 发布提交事件
	m.emitWorkflowEvent(ctx, wfID, outbound.EventWorkflowSubmitted, map[string]any{
		"requirement": strutil.Truncate(req.Requirement, 200),
	})

	// 注册运行实例（先注册再启动，避免 goroutine 中 runScheduler 找不到 instance）
	bgCtx, cancel := context.WithCancel(workflowBaseContext(wf))
	done := make(chan struct{})
	inst := &runningInstance{
		wf:     wf,
		cancel: cancel,
		done:   done,
	}
	m.mu.Lock()
	m.running[wfID] = inst
	m.mu.Unlock()

	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				m.logger.Errorw("panic in workflow goroutine",
					"workflow_id", wf.ID, "panic", r)
				wf.Status = WorkflowFailed
				wf.Error = fmt.Sprintf("internal error: %v", r)
				_ = m.repo.Save(wf)
				m.metrics.Failed.Add(1)
				m.emitWorkflowEvent(context.Background(), wf.ID, outbound.EventWorkflowFailed, map[string]any{
					"error": wf.Error,
				})
				m.cleanupRunning(wf.ID)
			}
		}()
		m.analyzeAndRun(bgCtx, wf, req.MaxParallel)
	}()

	return &SubmitResult{
		WorkflowID: wfID,
		Status:     string(WorkflowAnalyzing),
		Message:    "工作流已创建，正在分析需求并分解任务...",
	}, nil
}

// emitWorkflowEvent 发布工作流级事件（workflow_id 作为 TraceID，供 SSE 订阅端筛选）并同步落盘到 EventStore。
func (m *Manager) emitWorkflowEvent(ctx context.Context, wfID string, eventType outbound.EventType, data map[string]any) {
	m.emitter.Emit(ctx, eventType, wfID, data)
	if m.eventStore != nil {
		if _, err := m.eventStore.Append(wfID, eventType, data); err != nil {
			m.logger.Warnw("failed to persist workflow event",
				"workflow_id", wfID, "event_type", eventType, "error", err)
			m.metrics.PersistErrors.Add(1)
		}
	}
}

// SetOnWorkflowCompleted 设置工作流终态回调（api 层注入）。
// 回调仅在「阻塞等待方已退出（超时/取消）」时被触发（Manager 已做去重），
// 用于把工作流结果注入原会话、唤醒 agent 继续后续流程。
func (m *Manager) SetOnWorkflowCompleted(fn func(wf *Workflow)) {
	m.mu.Lock()
	m.onWorkflowCompleted = fn
	m.mu.Unlock()
}

func (m *Manager) completionCallback() func(wf *Workflow) {
	m.mu.RLock()
	fn := m.onWorkflowCompleted
	m.mu.RUnlock()
	return fn
}

// markDelivered 标记某工作流终态已由阻塞等待方（waitForTerminal）交付给 agent。
// 正常路径下调用，使事件路径的 tryDeliverToAgent 跳过，避免重复唤醒。
func (m *Manager) markDelivered(wfID string) {
	m.consumeMu.Lock()
	m.consumed[wfID] = true
	m.consumeMu.Unlock()
}

// resetDelivered 在工作流被 Resume / restartFromNode / Steer 重启时清除已交付去重标记，
// 确保新一轮运行进入终态后仍能正常触发 onWorkflowCompleted 续跑回调。
func (m *Manager) resetDelivered(wfID string) {
	m.consumeMu.Lock()
	delete(m.consumed, wfID)
	m.consumeMu.Unlock()
}

// tryDeliverToAgent 终态后尝试唤醒 agent 续跑。
// 去重：若阻塞等待方已交付（或事件路径已先触发），立即返回；否则标记并调用回调。
func (m *Manager) tryDeliverToAgent(wf *Workflow) {
	m.consumeMu.Lock()
	if m.consumed[wf.ID] {
		m.consumeMu.Unlock()
		return
	}
	m.consumed[wf.ID] = true
	m.consumeMu.Unlock()
	if fn := m.completionCallback(); fn != nil {
		fn(wf)
	}
}

// SetNeedsContinuation 标记工作流终态后已注入续跑消息（供前端 status 轮询感知）。
// 同时持久化到 Workflow.NeedsContinuation，使重启后仍能识别「已注入续跑但未确认回复」
// 的工作流并自动续跑（见 Manager.recoverContinuations）。
func (m *Manager) SetNeedsContinuation(wfID string, v bool) {
	m.consumeMu.Lock()
	if v {
		m.needsContinuation[wfID] = true
	} else {
		delete(m.needsContinuation, wfID)
	}
	m.consumeMu.Unlock()

	// 持久化续跑标记（使用 ExpectedRevision CAS 避免旧终态快照撞上并发重开的工作流）。
	if wf, err := m.repo.Get(wfID); err == nil && (wf.NeedsContinuation != v || v) {
		wf.NeedsContinuation = v
		if v {
			now := time.Now()
			wf.ContinuationInjectedAt = &now
		}
		if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
			m.logger.Warnw("failed to persist needs_continuation flag",
				"workflow_id", wfID, "value", v, "error", err)
		}
	}
}

// ConfirmContinuation 在续跑回合正常跑完后调用：清除持久化的 NeedsContinuation，
// 使之后的重启不再把这个早已续跑过的工作流重新注入会话（2026-09-28 线上：每次部署都会
// 把已完成 / 已失败且早已回复过的工作流再注入一遍）。
// 只清持久化标记，不动前端轮询用的内存标记（前端可能尚未消费它）。
func (m *Manager) ConfirmContinuation(wfID string) {
	if wfID == "" {
		return
	}
	wf, err := m.repo.Get(wfID)
	if err != nil || !wf.NeedsContinuation {
		return
	}
	wf.NeedsContinuation = false
	if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
		m.logger.Warnw("failed to clear needs_continuation after continuation turn",
			"workflow_id", wfID, "error", err)
		return
	}
	m.logger.Infow("workflow continuation confirmed", "workflow_id", wfID)
}

// TriggerContinuation 手动/自动重触发工作流续跑：重新注入续跑消息唤醒 agent。
// 用于「工作流已完成但续跑回复因重启丢失」的恢复，也可由前端 resume 按钮调用。
// 与 runScheduler 终态路径的 tryDeliverToAgent 不同，这里直接调用终态回调（绕过
// m.consumed 去重），因此可被同一生命周期内多次调用——手动触发本就希望重新注入。
// 非终态工作流不可触发（它尚未产出结果，没有可续跑的内容）。
func (m *Manager) TriggerContinuation(wfID string) error {
	wf, err := m.repo.Get(wfID)
	if err != nil {
		return errs.Wrapf(err, "workflow %s not found", wfID)
	}
	if !wf.Status.IsTerminal() {
		return errs.Newf("workflow %s is not terminal (status=%s), cannot continue", wfID, wf.Status)
	}
	fn := m.completionCallback()
	if fn == nil {
		return errs.Newf("workflow engine has no continuation callback (bot not started?)")
	}
	fn(wf)
	// 置位前端可感知的续跑标记（前端 resume 接收流式回复）。
	m.SetNeedsContinuation(wfID, true)
	m.logger.Infow("workflow continuation re-triggered", "workflow_id", wfID)
	return nil
}

// consumeNeedsContinuation 读取并清除续跑标记（前端一次轮询即消费）。
func (m *Manager) consumeNeedsContinuation(wfID string) bool {
	m.consumeMu.Lock()
	defer m.consumeMu.Unlock()
	if m.needsContinuation[wfID] {
		delete(m.needsContinuation, wfID)
		return true
	}
	return false
}

// analyzeAndRun 后台执行：分析需求 → 构建 DAG → 调度执行。
func (m *Manager) analyzeAndRun(ctx context.Context, wf *Workflow, maxParallel int) {
	ctx, span := m.tracer.Start(ctx, "workflow.manager.analyze_and_run")
	defer span.End()

	m.metrics.Running.Add(1)
	defer m.metrics.Running.Add(-1)

	// Phase 1: analyze the requirement.
	// AnalyzerMaxDuration is the wall-clock backstop for the whole phase.
	// Exploration is also step-capped inside the analyzer, so one attempt
	// cannot run an unbounded tool loop. On expiry the error names timeout,
	// parse failure, or budget exhaustion instead of blaming the model service.
	analyzeCtx := ctx
	analyzeCancel := func() {}
	if m.ec.AnalyzerMaxDuration > 0 {
		analyzeCtx, analyzeCancel = context.WithTimeout(ctx, m.ec.AnalyzerMaxDuration)
	}
	defer analyzeCancel()

	// 分析进度回调：每次尝试时更新文案并落库，前端轮询即可看到「第 N 次尝试」等进展，
	// 避免长期停留在静态「分析中…」被误判为卡死。
	onProgress := func(attempt int, phase string) {
		m.mu.Lock()
		if inst, ok := m.running[wf.ID]; ok && inst.stop {
			m.mu.Unlock()
			return
		}
		wf.AnalyzeMessage = phase
		snap := cloneWorkflow(wf)
		m.mu.Unlock()
		_ = m.repo.Save(snap)
	}

	planRes, err := m.analyzer.AnalyzePlan(analyzeCtx, wf.Requirement, wf.GoalMode, onProgress)

	// 无论分析成功与否，都必须清掉分析阶段的进度文案：它只在分析阶段有意义。
	// 残留会让前端把已结束的工作流一直渲染成「正在调用模型分析需求（第 N/5 次尝试）」，
	// 表现为后端 failed 而 UI 永远转圈的假卡死。
	m.mu.Lock()
	wf.ClearAnalyzeMessage()
	m.mu.Unlock()

	if err != nil || ctx.Err() != nil || m.workflowStopRequested(wf.ID) {
		// An explicit terminate canceled the analysis context. Record terminated
		// rather than failed, so a user stop is not reported as an analysis failure.
		if ctx.Err() != nil || m.workflowStopRequested(wf.ID) {
			m.finishAnalysisTerminated(ctx, wf, err)
			return
		}
		// Classify the failure. A phase deadline is a timeout, not proof that
		// the model service is unstable. Parse failures and exploration-budget
		// exhaustion keep their own sentences.
		if analyzeCtx.Err() != nil && !isAnalysisTimeout(err) {
			err = &analysisTimeoutError{limit: m.ec.AnalyzerMaxDuration, cause: err}
		}
		msg := analysisFailureMessage(err, m.ec.AnalyzerMaxDuration)
		m.logger.Errorw("analysis failed", "workflow_id", wf.ID,
			"max_duration", m.ec.AnalyzerMaxDuration.String(), "error", err, "message", msg)
		wf.Status = WorkflowFailed
		wf.Error = msg
		_ = m.repo.Save(wf)
		m.metrics.Failed.Add(1)
		m.emitWorkflowEvent(ctx, wf.ID, outbound.EventWorkflowFailed, map[string]any{
			"error": wf.Error,
		})
		m.cleanupRunning(wf.ID)
		return
	}

	nodes := planRes.Nodes
	// 更新工作流节点 + 初始化状态 + 编译验证 + 重建索引
	for _, n := range nodes {
		n.Status = NodePending
	}
	wf.Nodes = nodes
	wf.PlanPartial = planRes.Partial
	if wf.GoalMode && len(planRes.AcceptanceCriteria) > 0 {
		wf.AcceptanceCriteria = cloneAcceptanceCriteria(planRes.AcceptanceCriteria)
	}
	wf.RebuildIndex()

	// 编译工作流图：校验 DAG + 计算拓扑排序 + 构建邻接索引
	if err := wf.Compile(); err != nil {
		m.logger.Errorw("workflow compilation failed", "workflow_id", wf.ID, "error", err)
		wf.Status = WorkflowFailed
		wf.Error = fmt.Sprintf("DAG 编译失败: %s", err.Error())
		_ = m.repo.Save(wf)
		m.metrics.Failed.Add(1)
		m.emitWorkflowEvent(ctx, wf.ID, outbound.EventWorkflowFailed, map[string]any{
			"error": wf.Error,
		})
		m.cleanupRunning(wf.ID)
		return
	}

	if err := m.repo.Save(wf); err != nil {
		m.logger.Errorw("failed to save analyzed workflow", "error", err)
	}

	// 发布分析完成事件
	analyzedPayload := map[string]any{
		"node_count": len(nodes),
		"nodes":      nodeSummaries(nodes),
	}
	if wf.PlanPartial {
		analyzedPayload["plan_partial"] = true
	}
	m.emitWorkflowEvent(ctx, wf.ID, outbound.EventWorkflowAnalyzed, analyzedPayload)

	// Phase 2: 调度执行
	m.runScheduler(ctx, wf, maxParallel)
}

// runScheduler 创建并运行 Scheduler，更新指标。
// 被 analyzeAndRun（新工作流）和 Recover（恢复工作流）共用。
func (m *Manager) runScheduler(ctx context.Context, wf *Workflow, maxParallel int) {
	ctx, span := m.tracer.Start(ctx, "workflow.manager.run_scheduler")
	defer span.End()

	cfg := SchedulerConfig{MaxParallel: maxParallel}
	scheduler := NewScheduler(wf, m.executor, m.repo, cfg, m.ec, m.tp, m.logger, m.emitter, &m.metrics, m.analyzer)
	scheduler.SetEventStore(m.eventStore)

	m.mu.Lock()
	var myInst *runningInstance
	stop := false
	if inst, ok := m.running[wf.ID]; ok {
		myInst = inst
		inst.scheduler = scheduler
		stop = inst.stop
	}
	m.mu.Unlock()
	if stop || wf.Status == WorkflowTerminated {
		scheduler.Terminate()
	}

	finalStatus := scheduler.Run(ctx)
	m.logger.Infow("workflow finished", "workflow_id", wf.ID, "status", finalStatus)

	m.mu.RLock()
	forceFailed := myInst != nil && myInst.forceFailed
	m.mu.RUnlock()

	if forceFailed {
		m.cleanupRunningInstance(wf.ID, myInst)
		return
	}

	// 发布状态事件
	switch finalStatus {
	case WorkflowCompleted:
		completedPayload := map[string]any{
			"node_count": len(wf.Nodes),
		}
		if len(wf.Caveats) > 0 {
			completedPayload["caveats"] = append([]string(nil), wf.Caveats...)
		}
		m.emitWorkflowEvent(ctx, wf.ID, outbound.EventWorkflowCompleted, completedPayload)
	case WorkflowFailed:
		m.emitWorkflowEvent(ctx, wf.ID, outbound.EventWorkflowFailed, map[string]any{
			"error": wf.Error,
		})
	case WorkflowTerminated:
		m.emitWorkflowEvent(ctx, wf.ID, outbound.EventWorkflowTerminated, nil)
	case WorkflowPaused:
		m.emitWorkflowEvent(ctx, wf.ID, outbound.EventWorkflowPaused, map[string]any{
			"node_count": len(wf.Nodes),
		})
	}

	switch finalStatus {
	case WorkflowCompleted:
		m.metrics.Completed.Add(1)
	case WorkflowFailed:
		m.metrics.Failed.Add(1)
	case WorkflowTerminated:
		// Manager.Terminate already counted a stop that landed before this
		// scheduler existed. Counting again would double the metric.
		if !stop {
			m.metrics.Terminated.Add(1)
		}
	}

	// 唤醒 agent 续跑：仅当工作流真正进入终态时才触发；
	// 非终态退出（paused / interrupted / awaiting_input）绝不误触发续跑，
	// 也绝不提前置位 m.consumed[wf.ID]，确保后续恢复跑完时仍能正常交付。
	if finalStatus.IsTerminal() {
		m.tryDeliverToAgent(wf)
	}

	m.cleanupRunningInstance(wf.ID, myInst)

	// 必须在释放 m.running[wf.ID] 之后再向 interaction 注册问题与发布事件，
	// 避免用户瞬时作答触发 OnResolved -> Resume 时撞上 "already running" 409。
	if finalStatus == WorkflowAwaitingInput && wf.PendingInput != nil {
		m.registerPendingInput(ctx, wf)
	}
}

// ============================================================================
// Recover — 崩溃恢复
// ============================================================================

// RecoveryResult 记录崩溃恢复的结果。
type RecoveryResult struct {
	Total       int      `json:"total"`       // 发现的非终态工作流总数
	Resumed     int      `json:"resumed"`     // 成功恢复调度的工作流数
	Reanalyzed  int      `json:"reanalyzed"`  // 需要重新分析的工作流数
	Failed      int      `json:"failed"`      // 恢复失败的工作流数
	Continued   int      `json:"continued"`   // 自动续跑（重注入续跑消息）的工作流数
	WorkflowIDs []string `json:"workflowIds"` // 涉及的工作流 ID
}

// Recover 扫描数据库中所有非终态工作流（analyzing/running/interrupted），
// 并根据状态执行恢复策略：
//
//   - analyzing 且无节点：重新提交分析（Phase 1 从头开始）
//   - analyzing 且有节点 / running / interrupted：重置中断节点的中间状态，
//     直接从 Phase 2（调度执行）恢复
//
// 应在服务启动时调用一次。
func (m *Manager) Recover(ctx context.Context) (*RecoveryResult, error) {
	// 确保 Recover 只执行一次，避免并发调用导致重复恢复
	var result *RecoveryResult
	var recoverErr error
	m.recoverOnce.Do(func() {
		result, recoverErr = m.recoverWithFilter(ctx, "all", nil)
	})
	return result, recoverErr
}

// RecoverForBot 仅恢复归属指定 botID 的非终态工作流，供多 Bot 环境下按 Bot 引擎精确分派。
func (m *Manager) RecoverForBot(ctx context.Context, botID string) (*RecoveryResult, error) {
	return m.recoverWithFilter(ctx, botID, func(wf *Workflow) bool {
		return wf != nil && wf.BotID == botID
	})
}

// RecoverExcludingBots 仅恢复 BotID 为空的历史工作流。
// 已归属某个 Bot 的工作流必须由该 Bot 自己的引擎恢复，避免跑进其他 Bot 的工作区。
// exclude 保留给调用方传入当前在线 Bot 集合，便于日志与后续扩展；过滤本身只看空 BotID。
func (m *Manager) RecoverExcludingBots(ctx context.Context, exclude map[string]bool) (*RecoveryResult, error) {
	_ = exclude
	return m.recoverWithFilter(ctx, "unowned", func(wf *Workflow) bool {
		return wf != nil && wf.BotID == ""
	})
}

// ============================================================================
// Stuck-watchdog — 进程内卡死工作流看门狗
// ============================================================================

// StartSweeper 启动卡死看门狗（进程级，应在服务启动时调用一次）。
// 周期扫描非终态工作流，将超过无进展阈值（analyzing/running/interrupted 各异）的
// 工作流强制标记失败，避免「分析中/执行中」因 GLM 退化或 goroutine 卡死而永久挂起。
//
// 与 Recover（仅启动时跑一次、且跳过在跑实例）互补：Recover 处理进程崩溃后的恢复，
// Sweeper 处理进程内存活但已卡死、且 Recover 因「在跑」而被跳过的工作流——这正是
// 之前「修了很多遍仍卡住」的盲区：一个在跑但 wedged 的 goroutine 永远不会被回收。
func (m *Manager) StartSweeper(ctx context.Context) {
	m.sweeperOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(sweepInterval)
			defer ticker.Stop()
			m.logger.Infow("workflow stuck-watchdog started", "interval", sweepInterval.String())
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					m.SweepStale(context.Background())
				}
			}
		}()
	})
}

// SweepStale 扫描非终态工作流，将超过无进展阈值者强制失败。
// 供 StartSweeper 周期调用，也可手动触发调试。
func (m *Manager) SweepStale(ctx context.Context) {
	m.SweepStaleForBot(ctx, "")
}

// SweepStaleForBot 扫描归属指定 botID（为空时扫描全部）的非终态与 awaiting_input 工作流并清理卡死/过期项。
func (m *Manager) SweepStaleForBot(ctx context.Context, botID string) {
	wfs, err := m.repo.FindNonTerminal()
	if err != nil {
		m.logger.Warnw("stuck-watchdog: failed to list workflows", "error", err)
		return
	}
	if awaiting, aerr := m.repo.FindByStatus(WorkflowAwaitingInput); aerr == nil && len(awaiting) > 0 {
		wfs = append(wfs, awaiting...)
	}
	m.sweepStaleWorkflows(wfs, func(wf *Workflow) bool {
		return botID == "" || wf.BotID == botID
	})
}

// SweepStaleUnownedOrOffline 扫描空 BotID 以及归属当前未在线 Bot 的卡死工作流。
// 强制失败只更新工作流状态，不在其他 Bot 的工作区里续跑，因此可以由兜底引擎执行。
func (m *Manager) SweepStaleUnownedOrOffline(ctx context.Context, online map[string]bool) {
	wfs, err := m.repo.FindNonTerminal()
	if err != nil {
		m.logger.Warnw("stuck-watchdog: failed to list workflows", "error", err)
		return
	}
	if awaiting, aerr := m.repo.FindByStatus(WorkflowAwaitingInput); aerr == nil && len(awaiting) > 0 {
		wfs = append(wfs, awaiting...)
	}
	m.sweepStaleWorkflows(wfs, func(wf *Workflow) bool {
		if wf.BotID == "" {
			return true
		}
		return online == nil || !online[wf.BotID]
	})
}

func (m *Manager) sweepStaleWorkflows(wfs []*Workflow, match func(*Workflow) bool) {
	now := time.Now()
	for _, wf := range wfs {
		if wf == nil || (match != nil && !match(wf)) {
			continue
		}
		// 配额暂停窗口内：不按「无进展」判死。工作流在等上游配额恢复，
		// 由配额续跑看门狗（StartQuotaWatch）到点拉起，强行判死会丢掉已完成的产物。
		if wf.QuotaResumeAt != nil && now.Before(*wf.QuotaResumeAt) {
			continue
		}
		maxAge := staleThreshold(wf.Status)
		if maxAge <= 0 {
			continue
		}
		ref := wf.UpdatedAt
		if wf.Status == WorkflowAwaitingInput && wf.PendingInput != nil && !wf.PendingInput.RequestedAt.IsZero() {
			ref = wf.PendingInput.RequestedAt
		}
		age := now.Sub(ref)
		if age <= maxAge {
			continue
		}
		m.forceFailStale(wf, age)
	}

	// 顺带按保留期清理过期工作流事件（限流每小时最多执行一次），防止 SQLite 长期膨胀。
	if m.eventStore != nil {
		last := m.lastEventPrune.Load()
		if last == 0 || now.Sub(time.Unix(0, last)) >= time.Hour {
			if m.lastEventPrune.CompareAndSwap(last, now.UnixNano()) {
				if err := m.eventStore.PruneOlderThan(now.Add(-defaultEventRetention)); err != nil {
					m.logger.Warnw("stuck-watchdog: failed to prune expired workflow events", "error", err)
				}
			}
		}
	}
}

// ============================================================================
// Quota-watchdog — 配额熔断后的续跑看门狗
// ============================================================================

// quotaWatchInterval 是配额续跑看门狗的扫描周期。
//
// 取 30s 远小于单轮最长等待（hardQuotaWaitCap=12h，但正常情况下尊重服务端给出的
// 真实重置时刻），保证到点后很快续跑；同时避免过于频繁扫描。
// 恢复时刻由熔断器写入 wf.QuotaResumeAt。
const quotaWatchInterval = 30 * time.Second

// quotaHeartbeatMinInterval 是心跳投喂的最小间隔。
//
// 卡死看门狗以 interruptedStaleMaxAge=30min 判定「无进展」，心跳只需保证
// age 稳定小于该阈值即可——无需每轮（30s）都重写整条工作流。取 10min：即便心跳延迟，
// age 也稳定 < 10min+扫描抖动 << 30min，安全余量充足；同时把 5h 等待期内的全量写库
// 从 ~600 次降到 ~30 次。
const quotaHeartbeatMinInterval = 10 * time.Minute

// StartQuotaWatch 启动配额续跑看门狗（进程级，应在服务启动时调用一次）。
//
// 职责（双保险）：
//  1. 对 QuotaResumeAt 仍在未来的 interrupted 工作流**投喂心跳**（刷新 UpdatedAt），
//     避免卡死看门狗 SweepStale 在等待期间（尤其 QuotaResumeAt 刚到期的竞态窗口）把
//     工作流误判为卡死（interruptedStaleMaxAge=30min）而丢弃已完成产物；
//  2. 对 QuotaResumeAt 已到期的工作流拉起续跑（重置 pending 节点、清掉配额错误），
//     让配额恢复后的工作流原地续跑、保留已完成产物。
//
// 与 StartSweeper 互补：Sweeper 把「卡死」的工作流判死，本看门狗把「等配额恢复」的
// 工作流续跑——二者通过 wf.QuotaResumeAt 区分（SweepStale 在窗口内显式跳过 + 心跳投喂）。
func (m *Manager) StartQuotaWatch(ctx context.Context) {
	m.quotaWatchOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(quotaWatchInterval)
			defer ticker.Stop()
			m.logger.Infow("workflow quota-watchdog started", "interval", quotaWatchInterval.String())
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					m.ResumeQuotaInterrupted(context.Background())
				}
			}
		}()
	})
}

// ResumeQuotaInterrupted 扫描并续跑所有「配额窗口已到期」的 interrupted 工作流。
// 供 StartQuotaWatch 周期调用，也可手动触发调试。
func (m *Manager) ResumeQuotaInterrupted(ctx context.Context) {
	m.ResumeQuotaInterruptedForBot(ctx, "")
}

// ResumeQuotaInterruptedForBot 扫描并续跑归属指定 botID（为空时全部）的配额到期工作流。
func (m *Manager) ResumeQuotaInterruptedForBot(ctx context.Context, botID string) {
	m.resumeQuotaInterruptedMatching(func(wf *Workflow) bool {
		return botID == "" || wf.BotID == botID
	}, true)
}

// ResumeQuotaInterruptedEmptyBotID 仅续跑 BotID 为空的历史配额工作流，供兜底引擎处理。
func (m *Manager) ResumeQuotaInterruptedEmptyBotID(ctx context.Context) {
	m.resumeQuotaInterruptedMatching(func(wf *Workflow) bool {
		return wf.BotID == ""
	}, true)
}

// HeartbeatQuotaInterruptedOffline 为归属未在线 Bot 的配额工作流投喂心跳，但不在其他
// Bot 引擎上续跑，避免工作流进入错误的工作区。所属 Bot 重新上线后再由该引擎拉起。
func (m *Manager) HeartbeatQuotaInterruptedOffline(ctx context.Context, online map[string]bool) {
	m.resumeQuotaInterruptedMatching(func(wf *Workflow) bool {
		if wf.BotID == "" {
			return false
		}
		return online == nil || !online[wf.BotID]
	}, false)
}

func (m *Manager) resumeQuotaInterruptedMatching(match func(*Workflow) bool, resumeDue bool) {
	wfs, err := m.repo.FindNonTerminal()
	if err != nil {
		m.logger.Warnw("quota-watchdog: failed to list workflows", "error", err)
		return
	}
	now := time.Now()
	for _, wf := range wfs {
		if wf == nil || (match != nil && !match(wf)) {
			continue
		}
		if wf.Status != WorkflowInterrupted {
			continue
		}
		if wf.QuotaResumeAt == nil {
			// 异常态：interrupted 却无恢复时刻，交回 SweepStale 常规判死处理。
			continue
		}
		if now.Before(*wf.QuotaResumeAt) {
			// 仍在配额等待窗口内：向卡死看门狗（SweepStale）**投喂心跳**——
			// 仅刷新 UpdatedAt，不改动任何业务状态。否则一旦越过 QuotaResumeAt，
			// SweepStale 的 now.Before 保护失效，而 UpdatedAt 仍是几小时前的旧值，
			// age 远超 interruptedStaleMaxAge=30min，工作流会被误判为卡死丢弃产物。
			m.feedQuotaWatchdog(wf)
			continue
		}
		if !resumeDue {
			// 所属 Bot 未在线：到期后继续心跳，等待该 Bot 引擎接管，绝不跨引擎续跑。
			m.feedQuotaWatchdog(wf)
			continue
		}
		// 配额窗口已到期：拉起续跑（resumeQuotaInterrupted 内部 Save 同样刷新 UpdatedAt）。
		m.resumeQuotaInterrupted(wf)
	}
}

// feedQuotaWatchdog 在配额等待期间向卡死看门狗（SweepStale）投喂心跳：仅调用
// SaveWithOptions(ExpectedRevision) 刷新 UpdatedAt，避免旧快照覆写并发 Resume/Terminate 后的状态。
func (m *Manager) feedQuotaWatchdog(wf *Workflow) {
	if time.Since(wf.UpdatedAt) < quotaHeartbeatMinInterval {
		return
	}
	if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
		m.logger.Debugw("quota-watchdog: skipped heartbeat save", "workflow_id", wf.ID, "error", err)
	}
}

// resumeQuotaInterrupted 把单个配额暂停到期的工作流重新拉起调度。
//
// 关键：先原子占位 m.running[wf.ID]，再重载校验与落库，防止与手动 Resume / Steer 并发拉起双调度器。
func (m *Manager) resumeQuotaInterrupted(wf *Workflow) {
	m.mu.Lock()
	if _, ok := m.running[wf.ID]; ok {
		m.mu.Unlock()
		return
	}
	slot := &runningInstance{}
	m.running[wf.ID] = slot
	m.mu.Unlock()

	releaseSlot := func() {
		m.mu.Lock()
		if cur, ok := m.running[wf.ID]; ok && cur == slot {
			delete(m.running, wf.ID)
		}
		m.mu.Unlock()
	}

	latest, err := m.repo.Get(wf.ID)
	if err != nil || latest == nil || latest.Status != WorkflowInterrupted {
		releaseSlot()
		return
	}
	wf = latest

	wf.EnsureIndex()
	if !wf.Compiled() {
		if err := wf.Compile(); err != nil {
			m.logger.Errorw("quota-watchdog: failed to compile, marking failed",
				"workflow_id", wf.ID, "error", err)
			wf.Status = WorkflowFailed
			wf.Error = fmt.Sprintf("DAG 编译失败: %s", err.Error())
			wf.QuotaResumeAt = nil
			if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
				m.logger.Errorw("quota-watchdog: failed to persist failed workflow", "error", err)
			}
			m.metrics.Failed.Add(1)
			releaseSlot()
			return
		}
	}

	// 重置：清掉配额暂停标记、恢复 pending 节点状态。
	m.detectConfigDrift(wf)
	wf.Status = WorkflowRunning
	wf.QuotaResumeAt = nil
	wf.CriteriaVerdicts = nil
	resetCount := 0
	for _, n := range wf.Nodes {
		if n.Status == NodePending {
			if n.Error != "" {
				n.Error = ""
				n.StartedAt = nil
				n.CompletedAt = nil
				resetCount++
			}
		}
	}
	if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
		m.logger.Warnw("quota-watchdog: failed to persist resumed workflow", "workflow_id", wf.ID, "error", err)
		releaseSlot()
		return
	}

	bgCtx, cancel := context.WithCancel(workflowBaseContext(wf))
	done := make(chan struct{})
	m.mu.Lock()
	cur, ok := m.running[wf.ID]
	if !ok || cur != slot {
		m.mu.Unlock()
		cancel()
		return
	}
	if slot.stop {
		markWorkflowTerminated(wf)
		delete(m.running, wf.ID)
		m.mu.Unlock()
		cancel()
		_ = m.repo.Save(wf)
		return
	}
	slot.wf = wf
	slot.cancel = cancel
	slot.done = done
	m.mu.Unlock()

	go func(wf *Workflow) {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				m.logger.Errorw("panic in quota-resume workflow goroutine",
					"workflow_id", wf.ID, "panic", r)
				wf.Status = WorkflowFailed
				wf.Error = fmt.Sprintf("internal error: %v", r)
				_ = m.repo.Save(wf)
				m.metrics.Failed.Add(1)
				m.emitWorkflowEvent(context.Background(), wf.ID, outbound.EventWorkflowFailed, map[string]any{
					"error": wf.Error,
				})
				m.cleanupRunningInstance(wf.ID, slot)
			}
		}()
		m.metrics.Running.Add(1)
		defer m.metrics.Running.Add(-1)
		m.runScheduler(bgCtx, wf, 0)
	}(wf)

	m.logger.Infow("quota-watchdog: resumed workflow for continued execution",
		"workflow_id", wf.ID, "reset_pending", resetCount)
}

// forceFailStale 强制终止一个长时间无进展（或 awaiting_input 超过 24h 未获答）的工作流。
func (m *Manager) forceFailStale(wf *Workflow, age time.Duration) {
	prevStatus := wf.Status

	var pendingQIDs []string
	if wf.PendingInput != nil && wf.PendingInput.QuestionID != "" {
		pendingQIDs = append(pendingQIDs, wf.PendingInput.QuestionID)
	}
	for _, qreq := range wf.PendingInputQueue {
		if qreq != nil && qreq.QuestionID != "" {
			pendingQIDs = append(pendingQIDs, qreq.QuestionID)
		}
	}
	wf.PendingInput = nil
	wf.PendingInputQueue = nil

	wf.Status = WorkflowFailed
	if prevStatus == WorkflowAwaitingInput {
		wf.Error = fmt.Sprintf("工作流等待用户输入已超过 %.0f 小时未收到回答，已自动超时关闭。可重新恢复或重新提交。", age.Hours())
	} else {
		wf.Error = fmt.Sprintf("工作流长时间无进展（约 %.0f 分钟无状态更新），已被卡死看门狗自动终止，疑似分析/执行卡死。可重新提交。", age.Minutes())
	}
	now := time.Now()
	wf.FinishedAt = &now
	wf.ClearAnalyzeMessage()

	if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
		m.logger.Warnw("stuck-watchdog: skipped forced-fail save (concurrent update)", "workflow_id", wf.ID, "error", err)
		return
	}

	// CAS 落盘成功后，标记在跑实例为 forceFailed 并取消其 ctx，确保 runScheduler 收尾时不重复发终态事件/计指标/续跑。
	m.mu.Lock()
	if inst, ok := m.running[wf.ID]; ok {
		inst.forceFailed = true
		if inst.scheduler != nil {
			inst.scheduler.Terminate()
		}
		if inst.cancel != nil {
			inst.cancel()
		}
	}
	m.mu.Unlock()

	for _, qid := range pendingQIDs {
		m.cancelPendingInput(qid)
	}

	m.metrics.Failed.Add(1)
	m.emitWorkflowEvent(context.Background(), wf.ID, outbound.EventWorkflowFailed, map[string]any{
		"error":  wf.Error,
		"reason": "stuck_watchdog",
	})
	m.cleanupRunning(wf.ID)
	m.logger.Infow("stuck-watchdog: force-failed stale workflow",
		"workflow_id", wf.ID, "prev_status", string(prevStatus), "age_min", age.Minutes())
}

func (m *Manager) recoverWithFilter(ctx context.Context, scopeLabel string, matchBot func(*Workflow) bool) (*RecoveryResult, error) {
	workflows, err := m.repo.FindNonTerminal()
	if err != nil {
		return nil, errs.Wrap(err, "failed to find non-terminal workflows")
	}

	if matchBot != nil {
		filtered := make([]*Workflow, 0, len(workflows))
		for _, wf := range workflows {
			if wf != nil && matchBot(wf) {
				filtered = append(filtered, wf)
			}
		}
		workflows = filtered
	}

	result := &RecoveryResult{Total: len(workflows)}
	m.logger.Infow("starting crash recovery", "non_terminal_count", len(workflows), "scope", scopeLabel)

	for _, wf := range workflows {
		result.WorkflowIDs = append(result.WorkflowIDs, wf.ID)

		// 配额暂停窗口内：留给配额续跑看门狗到点再拉起。
		if wf.Status == WorkflowInterrupted && wf.QuotaResumeAt != nil && time.Now().Before(*wf.QuotaResumeAt) {
			m.logger.Infow("crash recovery: leaving quota-parked workflow for watchdog",
				"workflow_id", wf.ID, "resume_at", wf.QuotaResumeAt.Format(time.RFC3339))
			continue
		}

		// 先占位再恢复，避免 Bot 启动恢复与进程级 Recover 并发拉起同一条工作流。
		m.mu.Lock()
		if _, isRunning := m.running[wf.ID]; isRunning {
			m.mu.Unlock()
			m.logger.Infow("workflow already running, skipping recovery",
				"workflow_id", wf.ID)
			continue
		}
		claim := &runningInstance{}
		m.running[wf.ID] = claim
		m.mu.Unlock()
		releaseClaim := func() {
			m.mu.Lock()
			if cur, ok := m.running[wf.ID]; ok && cur == claim {
				delete(m.running, wf.ID)
			}
			m.mu.Unlock()
		}

		// 标记为 interrupted（恢复前的中间态）
		prevStatus := wf.Status
		m.detectConfigDrift(wf)
		wf.CriteriaVerdicts = nil
		wf.Status = WorkflowInterrupted
		_ = m.repo.Save(wf)

		if len(wf.Nodes) == 0 {
			// 无节点 = 分析阶段崩溃，重新分析
			m.logger.Infow("recovering: re-analyzing workflow (no nodes)",
				"workflow_id", wf.ID, "prev_status", prevStatus)

			wf.Status = WorkflowAnalyzing
			_ = m.repo.Save(wf)

			bgCtx, cancel := context.WithCancel(workflowBaseContext(wf))
			done := make(chan struct{})
			inst := &runningInstance{
				wf:     wf,
				cancel: cancel,
				done:   done,
			}

			// 先注册再启动，确保 runScheduler 能找到 instance
			m.mu.Lock()
			m.running[wf.ID] = inst
			m.mu.Unlock()

			go func(wf *Workflow, inst *runningInstance) {
				defer close(done)
				defer func() {
					if r := recover(); r != nil {
						m.logger.Errorw("panic in workflow goroutine",
							"workflow_id", wf.ID, "panic", r)
						wf.Status = WorkflowFailed
						wf.Error = fmt.Sprintf("internal error: %v", r)
						_ = m.repo.Save(wf)
						m.metrics.Failed.Add(1)
						m.emitWorkflowEvent(context.Background(), wf.ID, outbound.EventWorkflowFailed, map[string]any{
							"error": wf.Error,
						})
						m.cleanupRunningInstance(wf.ID, inst)
					}
				}()
				m.analyzeAndRun(bgCtx, wf, 0)
			}(wf, inst)

			result.Reanalyzed++
			continue
		}

		// 有节点 = 调度阶段中断，重置中间状态后恢复调度
		m.logger.Infow("recovering: resuming workflow scheduling",
			"workflow_id", wf.ID, "prev_status", prevStatus,
			"node_count", len(wf.Nodes))

		wf.EnsureIndex()
		// 反序列化的 workflow 没有编译缓存，需要重新编译
		if !wf.Compiled() {
			if err := wf.Compile(); err != nil {
				m.logger.Errorw("failed to compile recovered workflow, marking as failed",
					"workflow_id", wf.ID, "error", err)
				wf.Status = WorkflowFailed
				wf.Error = fmt.Sprintf("DAG 编译失败: %s", err.Error())
				_ = m.repo.Save(wf)
				m.metrics.Failed.Add(1)
				result.Failed++
				releaseClaim()
				continue
			}
		}
		resetCount := 0
		now := time.Now()
		for _, n := range wf.Nodes {
			if !n.Status.IsTerminal() && n.Status != NodePending {
				if n.Status == NodeRunning || n.Status == NodeReviewing {
					markInterrupted(n, now)
				}
				n.Status = NodePending
				n.Error = ""
				n.RetryCount = 0
				n.StartedAt = nil
				resetCount++
			}
		}

		m.logger.Infow("reset interrupted nodes to pending",
			"workflow_id", wf.ID, "reset_count", resetCount)

		wf.Status = WorkflowRunning
		if err := m.repo.Save(wf); err != nil {
			m.logger.Errorw("failed to save recovered workflow",
				"workflow_id", wf.ID, "error", err)
			result.Failed++
			releaseClaim()
			continue
		}

		// 恢复调度执行
		bgCtx, cancel := context.WithCancel(workflowBaseContext(wf))
		done := make(chan struct{})
		inst := &runningInstance{
			wf:     wf,
			cancel: cancel,
			done:   done,
		}

		m.mu.Lock()
		m.running[wf.ID] = inst
		m.mu.Unlock()

		go func(wf *Workflow, inst *runningInstance) {
			defer close(done)
			defer func() {
				if r := recover(); r != nil {
					m.logger.Errorw("panic in workflow goroutine",
						"workflow_id", wf.ID, "panic", r)
					wf.Status = WorkflowFailed
					wf.Error = fmt.Sprintf("internal error: %v", r)
					_ = m.repo.Save(wf)
					m.metrics.Failed.Add(1)
					m.emitWorkflowEvent(context.Background(), wf.ID, outbound.EventWorkflowFailed, map[string]any{
						"error": wf.Error,
					})
					m.cleanupRunningInstance(wf.ID, inst)
				}
			}()
			m.metrics.Running.Add(1)
			defer m.metrics.Running.Add(-1)

			m.runScheduler(bgCtx, wf, 0)
		}(wf, inst)

		result.Resumed++
	}

	// 对账 awaiting_input 工作流：清理超过 24h 的过期挂起流，并确保未过期问题已在 interaction 注册。
	m.reconcileAwaitingInputs(ctx, matchBot)

	// 续跑恢复：按同一 matchBot 谓词过滤，避免多 Bot 下重复扫描或跨引擎抢跑续跑回调。
	m.recoverContinuations(ctx, matchBot, result)

	m.logger.Infow("crash recovery complete",
		"scope", scopeLabel,
		"total", result.Total,
		"resumed", result.Resumed,
		"reanalyzed", result.Reanalyzed,
		"failed", result.Failed,
		"continued", result.Continued)

	return result, nil
}

// 启动续跑恢复的约束（幂等）：
//   - maxContinuationRecoveries：同一工作流最多自动重注入一次；
//   - continuationRecoveryMaxAge：续跑注入超过这个时长仍未确认的，不再补注入
//     （停机很久后再把旧结果推给用户只会是噪音，用户可随时用 task_detail 查）。
const (
	maxContinuationRecoveries  = 1
	continuationRecoveryMaxAge = 12 * time.Hour
)

// continuationRecoverySkipReason 判断一个 NeedsContinuation==true 的终态工作流是否应在启动时
// 重新注入续跑；返回非空原因表示跳过（并应清除标记）。
//
// 只有「续跑消息已注入、但续跑回合还没跑完服务就停了」才需要补：续跑回合正常结束时
// ConfirmContinuation 会清掉标记。没有 ContinuationInjectedAt 的是旧语义下的标记
// （旧代码从不清除，已续跑并回复过的工作流也带着它），一律跳过。
func continuationRecoverySkipReason(wf *Workflow, now time.Time) string {
	switch {
	case !wf.Status.IsTerminal():
		return "not_terminal"
	case wf.ContinuationInjectedAt == nil:
		return "legacy_flag"
	case wf.ContinuationRecoveries >= maxContinuationRecoveries:
		return "already_recovered"
	case now.Sub(*wf.ContinuationInjectedAt) > continuationRecoveryMaxAge:
		return "too_old"
	}
	return ""
}

// recoverContinuations 续跑恢复：对「续跑回合被重启打断」的终态工作流重新注入续跑消息（至多一次），
// 其余带标记的工作流（旧语义标记、已恢复过、过旧）只清除标记、不注入。
func (m *Manager) recoverContinuations(_ context.Context, matchBot func(*Workflow) bool, result *RecoveryResult) {
	wfs, err := m.repo.FindNeedingContinuation()
	if err != nil {
		m.logger.Warnw("continuation recovery: failed to scan workflows", "error", err)
		return
	}
	if len(wfs) == 0 {
		return
	}
	now := time.Now()
	for _, wf := range wfs {
		if wf == nil || (matchBot != nil && !matchBot(wf)) {
			continue
		}
		if reason := continuationRecoverySkipReason(wf, now); reason != "" {
			m.logger.Infow("continuation recovery: skipping, clearing flag",
				"workflow_id", wf.ID, "status", wf.Status, "reason", reason, "session_id", wf.SessionID)
			wf.NeedsContinuation = false
			if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
				m.logger.Warnw("continuation recovery: failed to clear needs_continuation flag",
					"workflow_id", wf.ID, "error", err)
			}
			continue
		}
		fn := m.completionCallback()
		if fn == nil {
			m.logger.Warnw("continuation recovery: no continuation callback (bot not started?), skipping",
				"workflow_id", wf.ID)
			continue
		}
		// 先落库恢复计数再注入：即便注入过程中再次崩溃，也不会在下次启动时重复注入。
		wf.ContinuationRecoveries++
		wf.NeedsContinuation = false
		if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
			m.logger.Warnw("continuation recovery: failed to persist recovery count, skipping",
				"workflow_id", wf.ID, "error", err)
			continue
		}
		m.logger.Infow("continuation recovery: re-injecting interrupted continuation",
			"workflow_id", wf.ID, "status", wf.Status, "bot_id", wf.BotID, "session_id", wf.SessionID)
		fn(wf)
		result.Continued++
	}
}

// ============================================================================
// GetStatus — 查询工作流状态
// ============================================================================

// StatusResult 是工作流状态查询结果。
type StatusResult struct {
	ID             string         `json:"id"`
	Status         WorkflowStatus `json:"status"`
	Requirement    string         `json:"requirement"`
	NodeCount      int            `json:"nodeCount"`
	Progress       ProgressInfo   `json:"progress"`
	CreatedAt      string         `json:"createdAt"`
	Error          string         `json:"error,omitempty"`
	AnalyzeMessage string         `json:"analyzeMessage,omitempty"`
	// 目标模式相关（前端展示闭环进度）
	GoalMode          bool `json:"goalMode,omitempty"`
	GoalIteration     int  `json:"goalIteration,omitempty"`
	GoalMaxIterations int  `json:"goalMaxIterations,omitempty"`
	// NeedsContinuation 标记工作流终态后后端已注入续跑消息，前端据此 resume 接收流式回复。
	NeedsContinuation bool `json:"needsContinuation,omitempty"`

	// WriteConflicts 检测到的并发写冲突。
	// 面板走轮询 REST 拿到的是本结构，冲突必须在这里才能被用户看到。
	WriteConflicts []WriteConflict `json:"writeConflicts,omitempty"`

	// PlanPartial 为 true 表示规划阶段仅从闭合 <result> 的残缺 JSON 中部分挽救出节点。
	PlanPartial bool `json:"planPartial,omitempty"`

	// Caveats 终态保留意见清单（残缺规划、降级完成节点、中断恢复、并发写冲突）。
	Caveats []string `json:"caveats,omitempty"`

	// PendingInput 当工作流处于 awaiting_input 时返回当前等待用户回答的问题详情。
	PendingInput *WorkflowInputRequest `json:"pendingInput,omitempty"`

	// AcceptanceCriteria / CriteriaVerdicts GoalMode 需求级验收清单与逐项证据裁决。
	AcceptanceCriteria []AcceptanceCriterion `json:"acceptanceCriteria,omitempty"`
	CriteriaVerdicts   []CriterionVerdict    `json:"criteriaVerdicts,omitempty"`
}

// ProgressInfo 是工作流进度信息。
//
// Degraded / Blocked **不从** Completed / Failed 里扣除——那两个字段维持
// 「调度层面是否跑完」的语义，新增的两个描述「结果性质」。
// 前端据此可显示「3 完成（其中 1 降级）」，而不必改动既有进度条逻辑。
type ProgressInfo struct {
	Pending   int `json:"pending"`
	Running   int `json:"running"`
	Reviewing int `json:"reviewing"`
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`

	// Degraded 已完成但结果降级（partial / noop）的节点数。
	Degraded int `json:"degraded"`
	// Blocked 因缺工具 / 缺上游数据而无法完成的节点数。
	// 这类节点重跑无用，单独计数便于一眼看出「失败是环境问题还是质量问题」。
	Blocked int `json:"blocked"`
}

// GetStatus 查询工作流状态。
func (m *Manager) GetStatus(wfID string) (*StatusResult, error) {
	wf, err := m.repo.Get(wfID)
	if err != nil {
		return nil, err
	}

	wf.EnsureIndex()

	progress := ProgressInfo{}
	for _, n := range wf.Nodes {
		switch n.Status {
		case NodePending, NodeReady:
			progress.Pending++
		case NodeRunning:
			progress.Running++
		case NodeReviewing:
			progress.Reviewing++
		case NodeCompleted:
			progress.Completed++
			// 降级与受阻**不**从 Completed 里扣除：它们确实跑完了，
			// 单独计数的目的是让「3 完成」这类汇总不再掩盖质量差异。
			// 前端可据此显示「3 完成（其中 1 降级）」。
			switch {
			case n.Outcome.IsBlocked():
				progress.Blocked++
			case n.Outcome.IsDegraded():
				progress.Degraded++
			}
		case NodeFailed:
			progress.Failed++
			// 缺工具/缺数据的失败归入 Blocked，使「为什么失败」在汇总里可见
			if n.Outcome.IsBlocked() {
				progress.Blocked++
			}
		case NodeSkipped:
			progress.Skipped++
		}
	}

	createdAt := ""
	if !wf.CreatedAt.IsZero() {
		createdAt = wf.CreatedAt.Format("2006-01-02 15:04:05")
	}

	return &StatusResult{
		ID:                wf.ID,
		Status:            wf.Status,
		Requirement:       wf.Requirement,
		NodeCount:         len(wf.Nodes),
		Progress:          progress,
		CreatedAt:         createdAt,
		Error:             wf.Error,
		AnalyzeMessage:    wf.AnalyzeMessage,
		GoalMode:          wf.GoalMode,
		GoalIteration:     wf.GoalIteration,
		GoalMaxIterations: wf.GoalMaxIterations,
		NeedsContinuation: m.consumeNeedsContinuation(wf.ID),

		// 并发写冲突：默认并行 3 节点共享同一工作区且无文件锁，
		// 冲突必须能在详情接口看到，否则用户面对「结果莫名不对」毫无头绪。
		WriteConflicts:     wf.WriteConflicts,
		PlanPartial:        wf.PlanPartial,
		Caveats:            append([]string(nil), wf.Caveats...),
		PendingInput:       cloneInputRequest(wf.PendingInput),
		AcceptanceCriteria: cloneAcceptanceCriteria(wf.AcceptanceCriteria),
		CriteriaVerdicts:   cloneCriteriaVerdicts(wf.CriteriaVerdicts),
	}, nil
}

// ============================================================================
// ListNodes — 查询节点列表
// ============================================================================

// ListNodesResult 是节点列表查询结果。
type ListNodesResult struct {
	WorkflowID string         `json:"workflowId"`
	Status     WorkflowStatus `json:"status"`
	Format     string         `json:"format"` // "flat" or "tree"
	Flat       []NodeFlat     `json:"flat,omitempty"`
	Tree       []*TreeNode    `json:"tree,omitempty"`
}

// ListNodes 查询工作流节点列表。
// format: "flat"（平铺）或 "tree"（树状）。
func (m *Manager) ListNodes(wfID, format string) (*ListNodesResult, error) {
	wf, err := m.repo.Get(wfID)
	if err != nil {
		return nil, err
	}

	wf.EnsureIndex()

	result := &ListNodesResult{
		WorkflowID: wfID,
		Status:     wf.Status,
		Format:     format,
	}

	switch format {
	case "tree":
		result.Tree = BuildTree(wf)
	default: // flat 或其他值
		result.Format = "flat"
		result.Flat = make([]NodeFlat, 0, len(wf.Nodes))
		for _, n := range wf.Nodes {
			result.Flat = append(result.Flat, n.ToFlat())
		}
	}

	return result, nil
}

// workflowStopRequested reports a Terminate that arrived before the scheduler existed.
func (m *Manager) workflowStopRequested(wfID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	inst := m.running[wfID]
	return inst != nil && inst.stop
}

// finishAnalysisTerminated records a user terminate that interrupted analysis.
// The HTTP handler may already have persisted the status; this keeps the
// goroutine from later marking the workflow failed.
func (m *Manager) finishAnalysisTerminated(ctx context.Context, wf *Workflow, cause error) {
	m.logger.Infow("analysis terminated", "workflow_id", wf.ID, "error", cause)
	alreadyRequested := m.workflowStopRequested(wf.ID)
	if wf.Status != WorkflowTerminated {
		wf.Status = WorkflowTerminated
		if wf.Error == "" {
			wf.Error = "分析阶段被终止（需求分析未完成）"
		}
		now := time.Now()
		wf.FinishedAt = &now
		_ = m.repo.Save(wf)
		if !alreadyRequested {
			m.metrics.Terminated.Add(1)
		}
	}
	if !alreadyRequested {
		m.emitWorkflowEvent(ctx, wf.ID, outbound.EventWorkflowTerminated, map[string]any{
			"error": wf.Error,
		})
	}
	m.cleanupRunning(wf.ID)
}

// Terminate cancels a running workflow immediately: the scheduler context,
// in-flight subagents, and any not-yet-started analysis. The persisted status
// is terminated, which Recover will not relaunch.
//
// Already-terminated workflows succeed without another write. A workflow that
// already finished as completed or failed returns a conflict.
func (m *Manager) Terminate(wfID string) error {
	if strings.TrimSpace(wfID) == "" {
		return errs.BadRequest("workflow id is required")
	}
	wf, err := m.repo.Get(wfID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			return errs.NotFound(fmt.Sprintf("workflow %s not found", wfID))
		}
		return err
	}
	if wf.Status == WorkflowTerminated {
		return nil
	}
	if wf.Status.IsTerminal() {
		return errs.Conflict(fmt.Sprintf("workflow %s is already %s", wfID, wf.Status))
	}

	var pendingQIDs []string
	if wf.PendingInput != nil && wf.PendingInput.QuestionID != "" {
		pendingQIDs = append(pendingQIDs, wf.PendingInput.QuestionID)
	}
	for _, qreq := range wf.PendingInputQueue {
		if qreq != nil && qreq.QuestionID != "" {
			pendingQIDs = append(pendingQIDs, qreq.QuestionID)
		}
	}

	m.mu.Lock()
	inst := m.running[wfID]
	var (
		sched  *Scheduler
		cancel context.CancelFunc
	)
	if inst != nil {
		inst.stop = true
		sched = inst.scheduler
		cancel = inst.cancel
	}
	m.mu.Unlock()

	schedulerRunning := sched != nil
	if schedulerRunning {
		// Take a deep-cloned snapshot under the scheduler's mutex so we never
		// pass the live s.wf pointer into m.repo.Save (which mutates UpdatedAt
		// and JSON-marshals concurrently with Scheduler.Run).
		wf = sched.terminateAndSnapshot()
	}
	if cancel != nil {
		cancel()
	}

	// When no scheduler owns the workflow yet (analyzing phase or orphaned DB
	// row), mark the private copy loaded from m.repo.Get so a crash cannot
	// revive it without touching inst.wf concurrently.
	if wf.PendingInput != nil && wf.PendingInput.QuestionID != "" {
		pendingQIDs = append(pendingQIDs, wf.PendingInput.QuestionID)
	}
	for _, qreq := range wf.PendingInputQueue {
		if qreq != nil && qreq.QuestionID != "" {
			pendingQIDs = append(pendingQIDs, qreq.QuestionID)
		}
	}
	wf.PendingInput = nil
	wf.PendingInputQueue = nil
	if !schedulerRunning {
		markWorkflowTerminated(wf)
	}
	if err := m.repo.Save(wf); err != nil {
		return errs.Wrap(err, "failed to persist terminated workflow")
	}
	for _, qid := range pendingQIDs {
		m.cancelPendingInput(qid)
	}
	m.emitWorkflowEvent(context.Background(), wfID, outbound.EventWorkflowTerminated, map[string]any{
		"error": wf.Error,
	})
	// A live scheduler records the metric when its run returns. Analysis and
	// orphaned rows have no such return, so count them here.
	if !schedulerRunning {
		m.metrics.Terminated.Add(1)
	}
	return nil
}

// markWorkflowTerminated sets the terminal status and skips unfinished nodes.
// Used when no scheduler lock is held.
func markWorkflowTerminated(wf *Workflow) {
	if wf == nil {
		return
	}
	if !wf.Status.IsTerminal() {
		wf.Status = WorkflowTerminated
	}
	if wf.Error == "" {
		wf.Error = "workflow terminated"
	}
	wf.PendingInput = nil
	wf.PendingInputQueue = nil
	now := time.Now()
	if wf.FinishedAt == nil {
		wf.FinishedAt = &now
	}
	for _, n := range wf.Nodes {
		if n == nil || n.Status.IsTerminal() {
			continue
		}
		n.Status = NodeSkipped
		n.Error = "workflow terminated"
		t := now
		n.CompletedAt = &t
	}
}

// ============================================================================
// Control — 流程控制（重试 / 终止）
// ============================================================================

// ControlAction 是控制操作的类型。
type ControlAction string

const (
	ActionRetry     ControlAction = "retry"
	ActionPause     ControlAction = "pause"
	ActionResume    ControlAction = "resume"
	ActionSteer     ControlAction = "steer"
	ActionAnswer    ControlAction = "answer"
	ActionTerminate ControlAction = "terminate"
)

// ControlRequest 是控制操作请求。
type ControlRequest struct {
	Action      ControlAction `json:"action"`                // "retry", "pause", "resume", "steer", "answer", or "terminate"
	NodeID      string        `json:"nodeId,omitempty"`      // retry 时指定节点 ID
	Message     string        `json:"message,omitempty"`     // steer 时的纠偏指导文案，或 answer 时的用户自由文本回答
	SelectedIDs []string      `json:"selectedIds,omitempty"` // answer 时选中的选项 ID 列表
	Force       bool          `json:"force,omitempty"`       // steer 时是否立即取消在途节点（默认 false 优雅等待）
}

// ControlResult 是控制操作结果。
type ControlResult struct {
	WorkflowID string `json:"workflowId"`
	Action     string `json:"action"`
	Success    bool   `json:"success"`
	Message    string `json:"message"`
}

// Control 执行流程控制操作。
func (m *Manager) Control(ctx context.Context, wfID string, req ControlRequest) (*ControlResult, error) {
	_, span := m.tracer.Start(ctx, "workflow.manager.control",
		trace.WithAttributes(attribute.String("workflow.id", wfID)))
	defer span.End()

	m.mu.RLock()
	_, ok := m.running[wfID]
	m.mu.RUnlock()

	// 验证工作流存在
	wf, err := m.repo.Get(wfID)
	if err != nil {
		return nil, err
	}
	wf.EnsureIndex()

	switch req.Action {
	case ActionPause:
		if err := m.Pause(wfID); err != nil {
			return nil, err
		}
		return &ControlResult{
			WorkflowID: wfID,
			Action:     string(ActionPause),
			Success:    true,
			Message:    "暂停信号已发送，正在等待在途节点自然完成后暂停...",
		}, nil

	case ActionResume:
		if err := m.Resume(wfID); err != nil {
			return nil, err
		}
		return &ControlResult{
			WorkflowID: wfID,
			Action:     string(ActionResume),
			Success:    true,
			Message:    "工作流已恢复执行",
		}, nil

	case ActionSteer:
		res, err := m.Steer(ctx, wfID, SteerRequest{
			Message: req.Message,
			Force:   req.Force,
		})
		if err != nil {
			return nil, err
		}
		return &ControlResult{
			WorkflowID: wfID,
			Action:     string(ActionSteer),
			Success:    true,
			Message:    res.Message,
		}, nil

	case ActionAnswer:
		ansRes, err := m.AnswerInput(wfID, AnswerInputRequest{
			SelectedIDs: req.SelectedIDs,
			FreeText:    req.Message,
			Via:         "web",
		})
		if err != nil {
			return nil, err
		}
		msg := "已提交用户回答并恢复工作流执行"
		if !ansRes.Resumed {
			msg = "已记录当前回答，仍有并行节点待补充回答（见最新 pendingInput）"
		}
		return &ControlResult{
			WorkflowID: wfID,
			Action:     string(ActionAnswer),
			Success:    true,
			Message:    msg,
		}, nil

	case ActionTerminate:
		// During analysis the bot has not produced any sub-tasks yet. Stopping here
		// is usually a false alarm (for example treating a slow first token as a stall).
		// Refuse the agent-tool terminate and let analysis finish. Once the workflow
		// is running it can be stopped normally. The HTTP Terminate endpoint does not use this guard.
		if ok && wf.Status == WorkflowAnalyzing {
			return nil, errs.New("任务仍在分析中，暂不能终止；请等待分析完成（进入 running）后再终止，或修正需求后重新提交")
		}
		if err := m.Terminate(wfID); err != nil {
			return nil, err
		}
		return &ControlResult{
			WorkflowID: wfID,
			Action:     "terminate",
			Success:    true,
			Message:    "终止信号已发送，正在停止所有未完成的节点...",
		}, nil

	case ActionRetry:
		if req.NodeID == "" {
			return nil, errs.New("nodeId is required for retry action")
		}
		if _, exists := wf.GetNode(req.NodeID); !exists {
			return nil, errs.Newf("node %q not found in workflow %q", req.NodeID, wfID)
		}

		// 二次核验 m.running[wfID]：若在 m.repo.Get 期间原调度器恰好已收尾退出，自动回落到 restartFromNode。
		m.mu.RLock()
		curInst, stillRunning := m.running[wfID]
		var scheduler *Scheduler
		if stillRunning && curInst != nil {
			scheduler = curInst.scheduler
		}
		m.mu.RUnlock()
		if stillRunning {
			if scheduler != nil {
				scheduler.SubmitRetry(req.NodeID)
				return &ControlResult{
					WorkflowID: wfID,
					Action:     "retry",
					Success:    true,
					Message:    fmt.Sprintf("节点 %s 的重试请求已提交", req.NodeID),
				}, nil
			}
			// 已注册实例但 scheduler 尚未创建（analyzing 阶段）：此时还没有节点可重试。
			return nil, errs.New("任务仍在分析中，暂无可重试的子任务")
		}

		if ok {
			if latestWF, lerr := m.repo.Get(wfID); lerr == nil && latestWF != nil {
				latestWF.EnsureIndex()
				wf = latestWF
			}
		}

		return m.restartFromNode(wf, req.NodeID)

	default:
		return nil, errs.Newf("unknown action: %s (use 'retry', 'pause', 'resume', 'steer', 'answer', or 'terminate')", req.Action)
	}
}

// ============================================================================
// 内部辅助
// ============================================================================

// resetForRetry 把目标节点及被级联跳过的下游节点重置为pending，返回复活的下游数量。
//
// 抽成独立函数是为了让「重置了哪些状态」可以被单独验证——一旦调度 goroutine 起来，
// 它会立刻改写这些字段，测试再去断言就变成和后台抢时序。
//
// 已 completed 的节点**刻意不动**：重试一个失败节点不该让前面成功的工作重跑，
// 那会白烧大量模型调用。
func resetForRetry(wf *Workflow, nodeID string) int {
	revived := 0
	for _, n := range wf.Nodes {
		switch {
		case n.ID == nodeID:
			n.Status = NodePending
			n.Error = ""
			n.RetryCount = 0
			n.IterationCount = 0
			n.TotalAttempts = 0
			n.StartedAt = nil
			n.CompletedAt = nil
		case n.Status == NodeSkipped:
			// 级联跳过的下游必须复活，否则目标节点跑完后它们仍是终态，
			// 调度器会直接收尾，整个重试等于白做。
			n.Status = NodePending
			n.Error = ""
			n.RetryCount = 0
			n.StartedAt = nil
			n.CompletedAt = nil
			revived++
		}
	}
	return revived
}

// restartFromNode 对已停止运行的工作流重新拉起调度，从指定节点续跑。
func (m *Manager) restartFromNode(wf *Workflow, nodeID string) (*ControlResult, error) {
	if _, exists := wf.GetNode(nodeID); !exists {
		return nil, errs.Newf("node %q not found in workflow %q", nodeID, wf.ID)
	}

	// 原子占位，防止连点两次重试或与并发 Resume 同时拉起双调度器。
	m.mu.Lock()
	if _, alreadyRunning := m.running[wf.ID]; alreadyRunning {
		m.mu.Unlock()
		return nil, errs.New("工作流已在运行中，无需重启调度")
	}
	slot := &runningInstance{}
	m.running[wf.ID] = slot
	m.mu.Unlock()

	abandon := func(err error) (*ControlResult, error) {
		m.mu.Lock()
		if cur, ok := m.running[wf.ID]; ok && cur == slot {
			delete(m.running, wf.ID)
		}
		m.mu.Unlock()
		return nil, err
	}

	wf.EnsureIndex()
	// 反序列化得到的 workflow 没有编译缓存，调度前必须重新编译。
	if !wf.Compiled() {
		if err := wf.Compile(); err != nil {
			return abandon(errs.Wrapf(err, "DAG 编译失败，无法重试"))
		}
	}

	var pendingQIDs []string
	if wf.PendingInput != nil && wf.PendingInput.QuestionID != "" {
		pendingQIDs = append(pendingQIDs, wf.PendingInput.QuestionID)
	}
	for _, qreq := range wf.PendingInputQueue {
		if qreq != nil && qreq.QuestionID != "" {
			pendingQIDs = append(pendingQIDs, qreq.QuestionID)
		}
	}

	// 重置目标节点及被级联跳过的下游。
	revived := resetForRetry(wf, nodeID)
	m.detectConfigDrift(wf)
	m.resetDelivered(wf.ID)

	wf.Status = WorkflowRunning
	wf.Error = ""
	wf.FinishedAt = nil
	wf.Caveats = nil
	wf.CriteriaVerdicts = nil
	wf.PendingInput = nil
	wf.PendingInputQueue = nil
	if err := m.repo.SaveWithOptions(wf, SaveOptions{AllowReopen: true}); err != nil {
		return abandon(errs.Wrapf(err, "failed to persist workflow before retry"))
	}
	for _, qid := range pendingQIDs {
		m.cancelPendingInput(qid)
	}

	bgCtx, cancel := context.WithCancel(workflowBaseContext(wf))
	done := make(chan struct{})

	m.mu.Lock()
	cur, ok := m.running[wf.ID]
	if !ok || cur != slot {
		m.mu.Unlock()
		cancel()
		return nil, errs.New("工作流已在运行中，无需重启调度")
	}
	if slot.stop {
		markWorkflowTerminated(wf)
		delete(m.running, wf.ID)
		m.mu.Unlock()
		cancel()
		_ = m.repo.Save(wf)
		return nil, errs.Conflict(fmt.Sprintf("workflow %s was terminated", wf.ID))
	}
	slot.wf = wf
	slot.cancel = cancel
	slot.done = done
	m.mu.Unlock()

	go func(wf *Workflow) {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				m.logger.Errorw("panic in retry workflow goroutine",
					"workflow_id", wf.ID, "panic", r)
				wf.Status = WorkflowFailed
				wf.Error = fmt.Sprintf("internal error: %v", r)
				_ = m.repo.Save(wf)
				m.metrics.Failed.Add(1)
				m.emitWorkflowEvent(context.Background(), wf.ID, outbound.EventWorkflowFailed, map[string]any{
					"error": wf.Error,
				})
				m.cleanupRunningInstance(wf.ID, slot)
			}
		}()
		m.metrics.Running.Add(1)
		defer m.metrics.Running.Add(-1)

		m.runScheduler(bgCtx, wf, 0)
	}(wf)

	m.logger.Infow("restarted terminal workflow for node retry",
		"workflow_id", wf.ID, "node_id", nodeID, "revived_skipped", revived)

	msg := fmt.Sprintf("已重新启动任务并重试节点 %s", nodeID)
	if revived > 0 {
		msg += fmt.Sprintf("（同时恢复 %d 个此前被跳过的子任务）", revived)
	}
	return &ControlResult{
		WorkflowID: wf.ID,
		Action:     "retry",
		Success:    true,
		Message:    msg,
	}, nil
}

func (m *Manager) cleanupRunning(wfID string) {
	m.cleanupRunningInstance(wfID, nil)
}

func (m *Manager) cleanupRunningInstance(wfID string, expected *runningInstance) {
	removed := false
	m.mu.Lock()
	if cur, ok := m.running[wfID]; ok && (expected == nil || cur == expected) {
		delete(m.running, wfID)
		removed = true
	}
	m.mu.Unlock()
	if removed || expected == nil {
		m.consumeMu.Lock()
		delete(m.consumed, wfID)
		m.consumeMu.Unlock()
	}
}

// GetWorkflow 获取工作流领域对象（内部使用）。
func (m *Manager) GetWorkflow(wfID string) (*Workflow, error) {
	return m.repo.Get(wfID)
}

// ListEvents 按单调游标（afterSeq）增量查询指定工作流的持久化事件轨迹。
// 当工作流不存在时返回 errs.NotFound（对应 HTTP 404）。
func (m *Manager) ListEvents(wfID string, afterSeq int64, limit int) (*EventListResult, error) {
	wfID = strings.TrimSpace(wfID)
	if wfID == "" {
		return nil, errs.BadRequest("workflow id is required")
	}
	if _, err := m.repo.Get(wfID); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			return nil, errs.NotFound(fmt.Sprintf("workflow %s not found", wfID))
		}
		return nil, err
	}
	if m.eventStore == nil {
		return &EventListResult{
			WorkflowID: wfID,
			Events:     []PersistedWorkflowEvent{},
			NextSeq:    afterSeq,
			HasMore:    false,
		}, nil
	}
	events, hasMore, err := m.eventStore.ListAfter(wfID, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	if events == nil {
		events = []PersistedWorkflowEvent{}
	}
	nextSeq := afterSeq
	if len(events) > 0 {
		nextSeq = events[len(events)-1].Seq
	}
	return &EventListResult{
		WorkflowID: wfID,
		Events:     events,
		NextSeq:    nextSeq,
		HasMore:    hasMore,
	}, nil
}

// ListWorkflows 列出最近的工作流（按创建时间降序）。
func (m *Manager) ListWorkflows(limit int) []*Workflow {
	result, err := m.repo.List(limit)
	if err != nil {
		m.logger.Errorw("failed to list workflows", "error", err)
	}
	return result
}

// sessionWorkflowScanLimit 是按会话查找工作流时扫描的最近工作流条数。
// 工作流以 JSON blob 存储，botId/sessionId 不是独立列，无法下推到 SQL，
// 只能取最近 N 条在内存里过滤。取 200 足够覆盖「当前会话最近一条」的场景，
// 又不至于把整表读进内存。
const sessionWorkflowScanLimit = 200

// LatestWorkflowForSession 返回指定 bot + 会话最近提交的一条工作流（没有则返回 nil）。
//
// 用途：前端刷新页面后 `activeWorkflowId` 会丢失（它只能从实时 SSE 事件里拿到），
// 工作流卡片随之消失，而工作流本身仍在后台运行。前端载入会话后调用本查询把卡片恢复出来。
//
// sessionID 为空时只按 botID 匹配 —— 非 web渠道提交的工作流没有会话概念。
// 历史工作流没有这两个字段，会被直接跳过（不会误配到别的会话）。
func (m *Manager) LatestWorkflowForSession(botID, sessionID string) *Workflow {
	if botID == "" {
		return nil
	}
	all, err := m.repo.List(sessionWorkflowScanLimit)
	if err != nil {
		m.logger.Errorw("failed to list workflows for session lookup", "error", err)
		return nil
	}
	// repo.List 已按 created_at 降序，第一个命中的就是最近的一条。
	for _, wf := range all {
		if wf == nil || wf.BotID != botID {
			continue
		}
		if sessionID != "" && wf.SessionID != sessionID {
			continue
		}
		return wf
	}
	return nil
}

// ActiveGoalModeForSession 返回指定 bot + 会话当前正在运行（running）且开启目标模式
// 的一条工作流（没有则返回 nil）。
//
// 用途：task 工具提交前的护栏。目标模式工作流是长时后台任务，用户在它运行期间发来的
// 新消息（询问进度 / 追加要求）常被模型误当成新需求再次调用 task，开出一个重复任务
// （2026-09-08 实证：tg 用户问「完成了吗」被误开第二个 readme 维护工作流）。本查询让
// task 工具在已有 running+goalMode 工作流时拒绝重复提交，逼迫模型改为对话回复或调
// task_detail 查进度，而不是又开一个活。
//
// 扫描最近 sessionWorkflowScanLimit 条，按 created_at 降序取第一个命中的运行中的目标模式工作流。
func (m *Manager) ActiveGoalModeForSession(botID, sessionID string) *Workflow {
	if botID == "" {
		return nil
	}
	all, err := m.repo.List(sessionWorkflowScanLimit)
	if err != nil {
		m.logger.Errorw("failed to list workflows for active goal-mode lookup", "error", err)
		return nil
	}
	for _, wf := range all {
		if wf == nil || wf.BotID != botID {
			continue
		}
		if sessionID != "" && wf.SessionID != sessionID {
			continue
		}
		switch wf.Status {
		case WorkflowAnalyzing, WorkflowRunning, WorkflowPaused, WorkflowAwaitingInput:
			if wf.GoalMode {
				return wf
			}
		}
	}
	return nil
}

// DissociateSessionWorkflows 解除指定会话下所有工作流的会话关联（把 SessionID 置空）。
//
// 用途：配合 `/clear` 命令——清空会话聊天上下文时，工作流卡片也应一起消失，
// 否则前端刷新页面后 `GET /api/session-workflow` 会按旧的 SessionID 把卡片恢复回来。
//
// 仅置空 SessionID，不终止工作流本身（仍在后台运行，只是不再绑定到这个会话）。
// 终态工作流置空后永久不再关联；运行中的工作流若后续被调度器再次落库，可能重新带上
// SessionID（属边缘情况，/clear 的语义是清「聊天上下文」，不保证杀掉后台任务）。
//
// 返回被解除关联的工作流数量。
func (m *Manager) DissociateSessionWorkflows(botID, sessionID string) (int, error) {
	if botID == "" || sessionID == "" {
		return 0, nil
	}
	all, err := m.repo.List(sessionWorkflowScanLimit)
	if err != nil {
		return 0, errs.Wrap(err, "failed to list workflows for dissociation")
	}
	count := 0
	for _, wf := range all {
		if wf == nil || wf.BotID != botID || wf.SessionID != sessionID {
			continue
		}
		wf.SessionID = ""
		if err := m.repo.SaveWithOptions(wf, SaveOptions{ExpectedRevision: wf.Revision}); err != nil {
			m.logger.Warnw("failed to dissociate workflow from session",
				"workflow_id", wf.ID, "session_id", sessionID, "error", err)
			continue
		}
		count++
	}
	return count, nil
}

// nodeSummaries 生成节点的摘要信息（用于事件 payload）。
func nodeSummaries(nodes []*DAGNode) []map[string]any {
	result := make([]map[string]any, len(nodes))
	for i, n := range nodes {
		result[i] = map[string]any{
			"id":           n.ID,
			"name":         n.Name,
			"dependencies": n.Dependencies,
			"review":       n.Review,
		}
	}
	return result
}

// WaitDone 阻塞等待指定工作流执行完成（主要用于测试）。
func (m *Manager) WaitDone(wfID string) {
	m.mu.RLock()
	inst, ok := m.running[wfID]
	m.mu.RUnlock()
	if !ok {
		return
	}
	<-inst.done
}

// workflowBaseContext 是工作流后台调度的根 context。
//
// 调度跑在脱离请求生命周期的 goroutine 里（必须用 Background，否则提交请求一结束
// 整条工作流就被取消），但不能丢掉「属于哪个 bot」：节点里的工具调用要按 bot
// 还原密钥占位符，归属丢失时只能看到全局条目，本 bot 登记的密钥会失效。
func workflowBaseContext(wf *Workflow) context.Context {
	ctx := context.Background()
	if wf != nil {
		ctx = secret.WithBot(ctx, wf.BotID)
	}
	return ctx
}
