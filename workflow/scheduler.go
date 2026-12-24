package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	noop_trace "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/util/errs"
	utilhttp "github.com/kasuganosora/thinkbot/util/http"
	"github.com/kasuganosora/thinkbot/util/retry"
	"github.com/kasuganosora/thinkbot/util/strutil"
	"github.com/kasuganosora/thinkbot/util/traceid"
)

// ============================================================================
// Scheduler — DAG 调度引擎
//
// 核心职责：
//   - 按 DAG 拓扑序调度节点：AND 依赖，所有前置 completed 后才执行
//   - 同层无依赖节点并行执行（semaphore 限流）
//   - 节点执行错误 → 自动重试（MaxRetries 次，指数退避）
//   - Review=true 的节点 → 执行后 Review，不通过则带反馈重执行（MaxIterations 次）
//   - 节点最终失败 → 下游节点级联 Skip
//   - 支持 Terminate 信号中断
// ============================================================================

// NodeExecutor 抽象节点执行逻辑，使 Scheduler 可独立测试。
// *Executor 是默认实现。
type NodeExecutor interface {
	Execute(ctx context.Context, node *DAGNode) (string, error)
	ExecuteWithFeedback(ctx context.Context, node *DAGNode, prevResult, feedback string) (string, error)
	Review(ctx context.Context, node *DAGNode, product string) (*ReviewResult, error)
}

// errGoalFeedback 是目标模式闭环的哨兵错误：review 节点在节点级迭代仍不通过，
// 但工作流开启了 GoalMode 且仍有闭环额度，Scheduler 已将本节点及其 Feedback 目标节点
// 回退为 pending，由主调度循环重新执行。runNode 捕获该错误后不标记失败、不级联跳过，
// 直接返回，让闭环继续。
var errGoalFeedback = errors.New("goal-mode feedback loop")

const (
	// defaultMaxTotalNodeAttempts 单个节点跨多次 Resume / Recover 允许的累计执行尝试硬上限。
	// 仅在用户显式发起单节点 ActionRetry 时归零重授额度。
	defaultMaxTotalNodeAttempts = 12

	// reviewStallMinRunes 启用模糊 bigram 雷同检测的最短反馈 rune 数；
	// 短字符串仅在精确相等时判雷同，避免诸如 "iteration 1 fail" vs "iteration 2 fail" 误判。
	reviewStallMinRunes = 24

	// reviewStallNudge 审查自循环首次检测到相邻意见实质雷同时，注入下轮修订任务的英文破局提示。
	reviewStallNudge = "[Stall Warning] The reviewer reported essentially the same blocking issue as the previous iteration. Stop repeating your previous edit approach: first inspect the actual files or run verification commands to verify the root cause, then apply a targeted fix."
)

// Scheduler 执行单个工作流的 DAG 调度。
type Scheduler struct {
	wf          *Workflow
	executor    NodeExecutor
	repo        *Repository
	ec          EngineConfig
	maxParallel int
	tracer      trace.Tracer
	logger     *zap.SugaredLogger
	emitter    *outbound.EventEmitter // 可为 nil
	eventStore EventStore             // 可为 nil（独立单测模式）
	metrics    *ManagerMetrics        // 可为 nil（测试时）

	// 自愈：失败节点根因诊断 + 局部重分析。nil 表示关闭自愈（测试/轻量场景）。
	analyzer *Analyzer
	// healCache 按 nodeID 缓存诊断结论与细化次数，避免同一节点被反复诊断/无限细化。
	healCache sync.Map // nodeID -> healCacheEntry

	mu            sync.Mutex          // 保护 wf.Nodes、inFlight、inFlightIDs 与 resources 状态读写
	inFlight      int                 // 当前在途节点数（与 resources 同受 mu 保护，原子分配槽位）
	inFlightIDs   map[string]struct{} // 当前已派发尚未 releaseSlot 的节点集合（防重复派发）
	resources     resourceLedger      // 共享工作区读写锁账本（零值可用，受 mu 保护）
	slotFreed     chan struct{}       // 节点结束释放槽位/资源锁后立即唤醒主循环（缓冲 1）
	pauseCh       chan struct{}       // 优雅暂停信号（close to broadcast，不取消在途节点 ctx）
	paused        bool
	awaitCh       chan struct{} // 节点触发 ask_user_input 挂起信号（close to broadcast）
	awaitingInput bool
	abortForSteer bool          // Force=true 的 Steer 中断在途节点时置位：不按 terminated 终结
	terminate     chan struct{} // 终止信号（close to broadcast）
	terminated    bool

	// 上游配额熔断（详见 quota_break.go）。
	// 与 terminate 刻意分开：terminated 语义是「用户主动终止」，会把节点设为 skipped、
	// 最终状态置 terminated；配额熔断则要保留节点为 pending 以便恢复后原地续跑。
	quotaTripped  bool
	quotaResumeAt time.Time
	quotaErr      string
	quotaBreakCh  chan struct{} // 熔断广播（close to broadcast）

	// 手动重试请求
	retryRequests chan string // nodeID

	wg sync.WaitGroup // 等待所有节点 goroutine
}

// SchedulerConfig 是 Scheduler 的配置。
type SchedulerConfig struct {
	MaxParallel int // 最大并行度（默认 3）
}

// NewScheduler 创建调度器。
func NewScheduler(wf *Workflow, executor NodeExecutor, repo *Repository, cfg SchedulerConfig, ec EngineConfig, tp trace.TracerProvider, logger *zap.SugaredLogger, emitter *outbound.EventEmitter, metrics *ManagerMetrics, analyzer *Analyzer) *Scheduler {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	if tp == nil {
		tp = noop_trace.NewTracerProvider()
	}
	if emitter == nil {
		emitter = &outbound.EventEmitter{}
	}
	if metrics == nil {
		metrics = &ManagerMetrics{}
	}
	maxParallel := cfg.MaxParallel
	if maxParallel <= 0 {
		maxParallel = ec.MaxParallel
	}
	if maxParallel <= 0 {
		maxParallel = 3
	}
	return &Scheduler{
		wf:            wf,
		executor:      executor,
		repo:          repo,
		ec:            ec,
		maxParallel:   maxParallel,
		tracer:        tp.Tracer("github.com/kasuganosora/thinkbot/workflow/scheduler"),
		logger:        logger.With("stage", "workflow_scheduler", "workflow_id", wf.ID),
		emitter:       emitter,
		metrics:       metrics,
		analyzer:      analyzer,
		inFlightIDs:   make(map[string]struct{}),
		slotFreed:     make(chan struct{}, 1),
		pauseCh:       make(chan struct{}),
		awaitCh:       make(chan struct{}),
		terminate:     make(chan struct{}),
		quotaBreakCh:  make(chan struct{}),
		retryRequests: make(chan string, 16),
	}
}

// SetEventStore 注入持久化事件存储（由 Manager.runScheduler 装配）。
func (s *Scheduler) SetEventStore(es EventStore) {
	s.eventStore = es
}

// Run 阻塞执行工作流直到所有节点到达终态，或被 Pause / Terminate。
// 返回最终的工作流状态。
func (s *Scheduler) Run(ctx context.Context) WorkflowStatus {
	// 把 workflow_id 注入 ctx，使下游 Executor 的日志能关联到具体工作流。
	// （executor 是无状态的，其 logger 不持有 workflow_id）
	ctx = withWorkflowID(ctx, s.wf.ID)

	ctx, span := s.tracer.Start(ctx, "workflow.scheduler.run",
		trace.WithAttributes(
			attribute.String("workflow.id", s.wf.ID),
			attribute.Int("workflow.node_count", len(s.wf.Nodes)),
			attribute.Int("workflow.max_parallel", s.maxParallel),
		))
	defer span.End()

	logger := traceid.WithLoggerFrom(ctx, s.logger)
	logger.Infow("scheduler started", "nodes", len(s.wf.Nodes), "max_parallel", s.maxParallel)

	// Mark the workflow running and normalize node state.
	// A terminate that already landed must not be overwritten with running,
	// and its skipped nodes must not be reset to pending.
	s.mu.Lock()
	stopped := s.terminated || s.wf.Status == WorkflowTerminated
	if !stopped {
		now := time.Now()
		s.wf.StartedAt = &now
		s.wf.Status = WorkflowRunning
		for _, n := range s.wf.Nodes {
			if !n.Status.IsTerminal() && n.Status != NodePending {
				n.Status = NodePending
			}
		}
	}
	s.mu.Unlock()

	// 发布工作流开始执行事件
	if !stopped {
		s.emitNodeEvent(ctx, outbound.EventWorkflowRunning, map[string]any{
			"node_count":   len(s.wf.Nodes),
			"max_parallel": s.maxParallel,
		})
	}

	s.persist()

	// 主调度循环
	tickerInterval := s.ec.ScheduleInterval
	if tickerInterval <= 0 {
		tickerInterval = 200 * time.Millisecond
	}
	ticker := time.NewTicker(tickerInterval)
	defer ticker.Stop()

	for {
		// 检查终止
		if s.isTerminated() {
			s.handleTerminate()
			break
		}

		// 检查优雅暂停或节点主动提问挂起：停止派发新节点，跳出循环等待在途节点自然落盘。
		if s.isPaused() || s.isAwaitingInput() {
			break
		}

		// 配额熔断：一旦运行期间触发，立即收尾（节点已退回 pending 等待恢复，
		// 不应再被主循环挑出来反复执行）。最终态由下方配额分支统一置 interrupted。
		if s.quotaBroken() {
			break
		}

		// 检查是否全部完成
		s.mu.Lock()
		allTerminal := IsAllTerminal(s.wf)
		s.mu.Unlock()
		if allTerminal {
			break
		}

		// 处理手动重试请求
		s.drainRetryRequests()

		// 在同一把锁内原子判定并发槽位与工作区读写锁：
		// 未选中的就绪节点保持 NodePending，绝不提前标记 NodeReady 或占锁等槽位。
		s.mu.Lock()
		var dispatched []*DAGNode
		if !s.terminated && !s.paused && !s.awaitingInput && !s.quotaTripped {
			dispatched = s.dispatchReadyLocked()
		}
		s.mu.Unlock()

		for _, node := range dispatched {
			node := node
			s.wg.Go(func() {
				defer s.releaseSlot(node.ID)
				s.runNode(ctx, node)
			})
		}

		// 等待下一轮检查（任一节点释放槽位/资源锁时会通过 slotFreed 立即唤醒）
		select {
		case <-ctx.Done():
			if !s.isAbortForSteer() {
				s.handleTerminate()
			}
			goto done
		case <-s.terminate:
			s.handleTerminate()
			goto done
		case <-s.pauseCh:
			goto done
		case <-s.awaitCh:
			goto done
		case <-s.slotFreed:
			// 立即尝试派发被阻塞的下一个就绪节点
		case <-ticker.C:
			// 继续循环
		}
	}

done:
	s.wg.Wait()

	// Force=true 的 Steer 取消了 bgCtx：将所有仍在途/被取消的未完成节点通过 PR 3
	// markInterrupted 打标记录 PriorWrites 并退回 NodePending，随后以 WorkflowPaused 收尾。
	if s.isAbortForSteer() && !s.isTerminated() {
		now := time.Now()
		s.mu.Lock()
		for _, n := range s.wf.Nodes {
			if n == nil || n.Status.IsTerminal() {
				continue
			}
			if n.Status == NodeRunning || n.Status == NodeReviewing {
				markInterrupted(n, now)
			}
			n.Status = NodePending
			n.Error = ""
			n.StartedAt = nil
			n.CompletedAt = nil
		}
		s.mu.Unlock()
	}

	// 配额熔断：运行期间触发过 → 整条工作流置 interrupted 并写回恢复时刻，
	// 由 Manager 的配额看门狗到点自动续跑；已完成节点的产物完整保留。
	// 熔断次数耗尽（QuotaBreaks > 上限）→ 按失败收尾。
	var finalStatus WorkflowStatus
	quotaBroken := s.quotaBroken()
	if quotaBroken {
		if s.applyQuotaBreak() {
			finalStatus = WorkflowInterrupted
		} else {
			finalStatus = WorkflowFailed
		}
	} else {
		finalStatus = s.computeFinalStatus()
	}
	s.mu.Lock()
	if quotaBroken && finalStatus != WorkflowInterrupted {
		s.wf.Caveats = computeWorkflowCaveats(s.wf)
	}
	if finalStatus != WorkflowAwaitingInput {
		s.wf.PendingInput = nil
		s.wf.PendingInputQueue = nil
	}
	if finalStatus.IsTerminal() {
		finishedAt := time.Now()
		s.wf.FinishedAt = &finishedAt
	} else {
		s.wf.FinishedAt = nil
	}
	s.wf.Status = finalStatus
	s.mu.Unlock()
	s.persist()

	span.SetAttributes(attribute.String("workflow.final_status", string(finalStatus)))
	logger.Infow("scheduler finished", "status", finalStatus)
	return finalStatus
}

// dispatchReadyLocked 在持有 s.mu 的前提下原子选取可并发执行的就绪节点。
//
// 不变量：
//   - 同时满足 inFlight < maxParallel、未在途且资源锁不冲突时，才分配槽位、登记资源锁并置 NodeReady；
//   - 未选中的节点保持 NodePending；
//   - 若已有写节点被在途锁阻塞，或本轮遍历中写节点因读锁等待，禁止新读节点插队启动（防止写节点饥饿）。
func (s *Scheduler) dispatchReadyLocked() []*DAGNode {
	maxParallel := s.maxParallel
	if maxParallel <= 0 {
		maxParallel = 3
	}
	if s.inFlight >= maxParallel {
		return nil
	}
	ready := ReadyNodes(s.wf)
	if len(ready) == 0 {
		return nil
	}
	if s.inFlightIDs == nil {
		s.inFlightIDs = make(map[string]struct{})
	}
	serialize := !s.ec.DisableWriteSerialization
	dispatched := make([]*DAGNode, 0, len(ready))
	writerWaiting := false
	if serialize && s.resources.activeCount() > 0 {
		for _, node := range ready {
			if _, active := s.inFlightIDs[node.ID]; active {
				continue
			}
			claim := classifyNodeResources(node)
			if claim.isWrite && !s.resources.canAcquire(node.ID, claim) {
				writerWaiting = true
				break
			}
		}
	}

	for _, node := range ready {
		if s.inFlight >= maxParallel {
			break
		}
		if _, active := s.inFlightIDs[node.ID]; active {
			continue
		}
		if serialize {
			claim := classifyNodeResources(node)
			if !claim.isWrite && writerWaiting {
				continue
			}
			if !s.resources.canAcquire(node.ID, claim) {
				if claim.isWrite {
					writerWaiting = true
				}
				continue
			}
			s.resources.acquire(node.ID, claim)
		}
		node.Status = NodeReady
		s.inFlightIDs[node.ID] = struct{}{}
		s.inFlight++
		dispatched = append(dispatched, node)
	}
	return dispatched
}

// releaseSlot 释放节点占用的并发槽位与工作区资源锁，并通知主调度循环立即重试派发。
func (s *Scheduler) releaseSlot(nodeID string) {
	s.mu.Lock()
	s.resources.release(nodeID)
	delete(s.inFlightIDs, nodeID)
	if s.inFlight > 0 {
		s.inFlight--
	}
	s.mu.Unlock()

	if s.slotFreed != nil {
		select {
		case s.slotFreed <- struct{}{}:
		default:
		}
	}
}

// runNode 执行单个节点的完整生命周期：
// 1. 错误重试循环（MaxRetries，指数退避）
// 2. Review 自循环（如果 review=true）
func (s *Scheduler) runNode(ctx context.Context, node *DAGNode) {
	ctx, span := s.tracer.Start(ctx, "workflow.node.run",
		trace.WithAttributes(
			attribute.String("node.id", node.ID),
			attribute.String("node.name", node.Name),
			attribute.Bool("node.review", node.Review),
		))
	defer span.End()

	nodeStart := time.Now()
	logger := traceid.WithLoggerFrom(ctx, s.logger)

	// 并发写冲突检测放在 defer 里，覆盖**所有**出口。
	//
	// 曾经只在成功路径末尾调用，但失败的节点同样可能已经写过文件
	// （executor 记录写操作时特意不区分成败，正是为此）——
	// 而「一个节点改为另一个文件后失败」恰恰是最需要看见的冲突场景。
	// 用 defer 可避免随着出口增多而逐个遗漏。
	defer func() {
		s.detectAndReportWriteConflicts(ctx, node)
	}()

	if s.isStoppedOrAborted() || ctx.Err() != nil {
		return
	}

	s.mu.Lock()
	// 再次检查终止或强制重规划中断状态，防止窗口期内已被接管。
	if s.terminated || s.abortForSteer {
		s.mu.Unlock()
		return
	}
	node.Status = NodeRunning
	startedAt := time.Now()
	node.StartedAt = &startedAt
	s.mu.Unlock()
	s.persist()

	s.metrics.NodeExecuted.Add(1)

	s.emitNodeEvent(ctx, outbound.EventWorkflowNodeStarted, map[string]any{
		"node_id":   node.ID,
		"node_name": node.Name,
		"task":      strutil.Truncate(node.Task, 200),
	})

	// ================================================================
	// Phase 1: 执行 + 错误重试（使用 util/retry，指数退避 + panic recovery）
	// ================================================================
	maxRetries := node.MaxRetries
	if maxRetries <= 0 {
		maxRetries = s.ec.MaxRetries
		if maxRetries <= 0 {
			maxRetries = 2 // 默认重试 2 次
		}
	}

	var result string
	var lastErr error

	// 目标模式闭环或 reviewLoop 提问恢复：若本节点携带修复意见（LoopFeedback），
	// 则带反馈重新执行；保留已有的 node.Result（GoalMode 回退已清空 Result=""，而审查期挂起恢复保留原产出）。
	s.mu.Lock()
	loopFb := node.LoopFeedback
	prevRes := node.Result
	node.LoopFeedback = ""
	s.mu.Unlock()

	retryRes := retry.Do(ctx, "workflow_node_"+node.ID, retry.Config{
		MaxRetries: maxRetries,
		// 配额耗尽（429/403 + 额度用尽特征）在窗口重置前重试必然失败且会加重限流，
		// 立即放弃，交予断路器统一处理；其它错误按默认指数退避重试。
		ShouldRetry: func(attempt int, err error) bool {
			if s.isStoppedOrAborted() {
				return false
			}
			// 确定性失败（额度耗尽 / GLM 1214 上下文超长 / subagent 硬上限被强杀 /
			// 主 Agent 墙钟硬上限）重试必然再次失败，立即放弃交由上层按失败收尾，
			// 避免 3×30m=90min 雪崩把工作流卡在 running。
			return !isNonRetryable(err)
		},
		Backoff: &retry.Backoff{
			Strategy: retry.StrategyExponential,
			Initial:  s.ec.RetryInitial,
			Max:      s.ec.RetryMax,
		},
		// 瞬时限流（非配额耗尽）的 429/5xx 若带 Retry-After 头，按服务端建议延迟等待
		// 再重试，而非盲目指数退避——「遇到 429 等待到对应时间再重试」。
		// 配额耗尽（1308）已被 ShouldRetry 拦掉，不会走到这里。
		GetRetryDelay: utilhttp.StreamGetRetryDelay,
		OnRetry: func(attempt int, err error, wait time.Duration) {
			s.mu.Lock()
			node.RetryCount = attempt
			node.Error = err.Error()
			s.mu.Unlock()
			s.persist()

			s.metrics.NodeRetries.Add(1)

			s.emitNodeEvent(ctx, outbound.EventWorkflowNodeRetrying, map[string]any{
				"node_id":     node.ID,
				"attempt":     attempt,
				"max_retries": maxRetries,
				"error":       err.Error(),
			})

			logger.Warnw("node execution failed, retrying",
				"node_id", node.ID,
				"attempt", attempt,
				"max_retries", maxRetries,
				"wait", wait,
				"error", err)

			span.AddEvent("retry", trace.WithAttributes(
				attribute.Int("attempt", attempt),
				attribute.String("error", err.Error()),
			))
		},
	}, func(ctx context.Context) error {
		if s.isStoppedOrAborted() {
			return errs.New("workflow stopped")
		}
		// 在锁内校验跨 Resume 累计尝试硬上限并读取上游结果、原始任务、中断标记与历史写入，
		// 避免无锁原地修改 node.Task 与并发 persist()/cloneWorkflow 发生 data race，
		// 也避免把大段上下文或对账提示误持久化回 node.Task。
		attemptLimit := s.maxTotalNodeAttempts()
		s.mu.Lock()
		if attemptLimit > 0 && node.TotalAttempts >= attemptLimit {
			attempts := node.TotalAttempts
			s.mu.Unlock()
			return errs.Wrapf(errNodeAttemptBudgetExhausted,
				"node %q reached cumulative attempt limit (%d/%d); retry this node explicitly to reset budget",
				node.ID, attempts, attemptLimit)
		}
		node.TotalAttempts++
		taskContext := BuildUpstreamContext(s.wf, node)
		originalTask := node.Task
		interruptedRuns := node.InterruptedRuns
		var interruptedAt *time.Time
		if node.InterruptedAt != nil {
			t := *node.InterruptedAt
			interruptedAt = &t
		}
		priorWrites := effectivePriorWrites(node)
		s.mu.Unlock()

		reconcileNotice := buildReconciliationNotice(interruptedRuns, interruptedAt, priorWrites, originalTask, taskContext)
		s.mu.Lock()
		goalMaxIter := s.effectiveGoalMaxIterationsLocked()
		finalNotice := buildFinalAttemptNotice(s.wf, node, 0, goalMaxIter)
		nodeAnswers := s.snapshotNodeUserAnswersLocked(node.ID)
		s.mu.Unlock()
		answersNotice := buildUserAnswersNotice(node.ID, nodeAnswers, originalTask, taskContext)
		combinedNotice := joinPromptNotices(reconcileNotice, answersNotice, finalNotice)
		effectiveTask := assembleNodeTask(taskContext, combinedNotice, originalTask)

		execNode := s.nodeExecCopy(node, effectiveTask)
		baseExecCtx, flushed := s.withNodeWriteFlush(s.withNodeOutputReader(ctx), node)
		nodeExecCtx, suspendNode := context.WithCancel(baseExecCtx)
		trap := newNodeInputTrap(suspendNode)
		nodeExecCtx = withNodeUserAnswers(withNodeInputTrap(nodeExecCtx, trap), nodeAnswers)

		var execResult string
		var err error
		if loopFb != "" {
			execResult, err = s.executor.ExecuteWithFeedback(nodeExecCtx, execNode, prevRes, loopFb)
		} else {
			execResult, err = s.executor.Execute(nodeExecCtx, execNode)
		}
		suspendNode()
		if !flushed.Load() {
			s.syncExecNodeWrites(node, execNode)
		}
		// 最优先检查上下文陷阱：ask_user_input 主动取消子 ctx 使 DelegateStream 退出，
		// 绝不能将其当作节点失败或触发重试。
		if trapReq := trap.Request(); trapReq != nil {
			s.suspendNodeForInput(node, trapReq, loopFb, true)
			return errAwaitingUserInput
		}
		if err != nil {
			return err
		}
		result = execResult
		return nil
	})

	if retryRes.Err != nil {
		lastErr = retryRes.Err
	}

	if lastErr != nil {
		// 节点主动发起 ask_user_input 挂起：已退回 pending 并刷新增量写入，不计失败、不级联跳过。
		if errors.Is(lastErr, errAwaitingUserInput) {
			return
		}
		// 如果执行期间被 terminate 或 Force=true 的 Steer 打断：
		//   - terminate: handleTerminate 已设 NodeSkipped，不覆盖；
		//   - abortForSteer: 保持 NodeRunning 交由 Run 收尾统一 markInterrupted 并退回 NodePending，绝不设 NodeFailed 或级联跳过。
		if s.isStoppedOrAborted() {
			return
		}
		// 上游配额耗尽：熔断整条工作流，节点退回 pending 等待恢复，不级联跳过、
		// 不记为 failed（它压根没真正执行过）。
		if isQuotaExhausted(lastErr) {
			s.handleQuotaBreak(ctx, node, lastErr)
			return
		}
		// 所有重试耗尽
		span.RecordError(lastErr)
		span.SetAttributes(
			attribute.String("node.final_status", "failed"),
			attribute.Int64("node.duration_ms", time.Since(nodeStart).Milliseconds()),
		)
		s.metrics.NodeFailed.Add(1)

		// Populate the failure before self-heal. DiagnoseNode reads node.Error,
		// and this assignment used to happen only after trySelfHeal returned,
		// so the diagnosis prompt's Failure Error was empty.
		s.mu.Lock()
		node.Error = lastErr.Error()
		s.mu.Unlock()

		// 自愈：仅对「硬上限强杀」这类歧义失败触发根因诊断 + 局部重分析。
		// 成功接管（细化并动态替换节点）则直接返回——不标记 failed、不级联跳过，
		// 下游节点会自然重连到新子图叶子续跑；不影响其它正常节点。
		if s.trySelfHeal(ctx, node, lastErr) {
			return
		}

		s.mu.Lock()
		node.Status = NodeFailed
		node.Error = lastErr.Error()
		completedAt := time.Now()
		node.CompletedAt = &completedAt
		s.mu.Unlock()
		s.persist()

		s.emitNodeEvent(ctx, outbound.EventWorkflowNodeFailed, map[string]any{
			"node_id":     node.ID,
			"retry_count": node.RetryCount,
			"error":       lastErr.Error(),
		})

		// 级联跳过下游节点
		s.mu.Lock()
		skippedIDs := CascadeSkip(s.wf, node.ID)
		s.mu.Unlock()
		s.persist()

		s.emitCascadeSkipEvent(ctx, node.ID, skippedIDs)
		return
	}

	// 清除执行阶段的错误信息
	s.mu.Lock()
	node.Error = ""
	node.Result = result
	s.mu.Unlock()

	// ================================================================
	// Phase 2: Review 自循环（仅 review=true 的节点）
	// ================================================================
	if node.Review {
		finalResult, err := s.reviewLoop(ctx, node, result)
		if err != nil {
			// 目标模式闭环或节点主动等待用户输入哨兵：节点已退回 pending，不标记失败、不级联跳过。
			if errors.Is(err, errGoalFeedback) || errors.Is(err, errAwaitingUserInput) {
				return
			}
			if s.isStoppedOrAborted() {
				return
			}
			// 上游配额耗尽：熔断整条工作流（审查失败同样不算节点真正执行过）。
			if isQuotaExhausted(err) {
				s.handleQuotaBreak(ctx, node, err)
				return
			}
			span.RecordError(err)
			span.SetAttributes(
				attribute.String("node.final_status", "failed"),
				attribute.Int64("node.duration_ms", time.Since(nodeStart).Milliseconds()),
			)
			s.metrics.NodeFailed.Add(1)
			s.mu.Lock()
			node.Status = NodeFailed
			node.Error = err.Error()
			node.Result = finalResult
			completedAt := time.Now()
			node.CompletedAt = &completedAt
			s.mu.Unlock()
			s.persist()

			// 级联跳过
			s.mu.Lock()
			skippedIDs := CascadeSkip(s.wf, node.ID)
			s.mu.Unlock()
			s.persist()

			s.emitCascadeSkipEvent(ctx, node.ID, skippedIDs)
			return
		}
		result = finalResult
	}

	// 成功完成（如果在此期间被 terminate 或强制重规划中断，不覆盖状态）
	if s.isStoppedOrAborted() {
		return
	}
	span.SetAttributes(
		attribute.String("node.final_status", "completed"),
		attribute.Int64("node.duration_ms", time.Since(nodeStart).Milliseconds()),
	)
	s.mu.Lock()
	node.Status = NodeCompleted
	node.Result = result
	node.Error = ""
	completedAt := time.Now()
	node.CompletedAt = &completedAt
	s.mu.Unlock()
	s.persist()

	s.emitNodeEvent(ctx, outbound.EventWorkflowNodeCompleted, map[string]any{
		"node_id":         node.ID,
		"retry_count":     node.RetryCount,
		"iteration_count": node.IterationCount,
		"result_preview":  strutil.Truncate(result, 500),
	})

	logger.Infow("node completed", "node_id", node.ID,
		"retries", node.RetryCount, "iterations", node.IterationCount)
	// 写冲突检测由函数开头的 defer 统一执行（覆盖所有出口，不只是成功路径）。
}

// nodeExecCopy 在持锁下构造传给 Executor 的浅拷贝，隔离 task 拼接与私有 WrittenOps，
// 避免与并发 persist()/cloneWorkflow 发生数据竞争。
func (s *Scheduler) nodeExecCopy(node *DAGNode, effectiveTask string) *DAGNode {
	s.mu.Lock()
	cp := *node
	cp.WriteScope = append([]string(nil), node.WriteScope...)
	cp.Skills = append([]string(nil), node.Skills...)
	cp.WrittenOps = cloneWrittenOps(node.WrittenOps)
	cp.PriorWrites = cloneWrittenOps(node.PriorWrites)
	s.mu.Unlock()
	cp.Task = effectiveTask
	return &cp
}

// withNodeWriteFlush 为节点执行绑定增量写操作落盘钩子：每当 writeRecorder 防抖刷新
// 或执行收尾 drain 时，持锁将增量写入合并到 node.WrittenOps 并立即 persist()。
func (s *Scheduler) withNodeWriteFlush(ctx context.Context, node *DAGNode) (context.Context, *atomic.Bool) {
	var fired atomic.Bool
	hook := func(delta map[string][]string) {
		if len(delta) == 0 {
			return
		}
		fired.Store(true)
		s.mu.Lock()
		node.WrittenOps = mergeWrittenOps(node.WrittenOps, delta)
		s.mu.Unlock()
		s.persist()
	}
	return withWriteFlushHook(ctx, hook), &fired
}

// withNodeOutputReader 向节点执行/审查上下文注入线程安全的只读工作流节点输出读取器，
// 供 read_node_output 工具分页读取被截断的上游产出。
func (s *Scheduler) withNodeOutputReader(ctx context.Context) context.Context {
	return withNodeOutputReader(ctx, func(nodeID string, offset, limit int) (*NodeOutputPage, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return ReadNodeOutput(s.wf, nodeID, offset, limit)
	})
}

// syncExecNodeWrites 在测试使用自定义 mock NodeExecutor（未经过 writeRecorder/flushHook）
// 且直接改写了 execNode.WrittenOps 时，将其变更安全同步回真实节点。
func (s *Scheduler) syncExecNodeWrites(node, execNode *DAGNode) {
	if execNode == nil || len(execNode.WrittenOps) == 0 {
		return
	}
	s.mu.Lock()
	if len(execNode.WrittenOps) > len(node.WrittenOps) {
		node.WrittenOps = cloneWrittenOps(execNode.WrittenOps)
	}
	s.mu.Unlock()
}

// detectAndReportWriteConflicts 检测并上报本节点与其他节点之间的写路径冲突。
//
// 调用方必须已释放 s.mu（本函数内部会加锁）。
func (s *Scheduler) detectAndReportWriteConflicts(ctx context.Context, node *DAGNode) {
	s.mu.Lock()
	if len(node.WrittenOps) == 0 {
		s.mu.Unlock()
		return
	}
	conflicts := s.wf.detectWriteConflicts()
	s.wf.WriteConflicts = conflicts
	s.mu.Unlock()

	// 只报与本节点相关的冲突，避免每个节点重复播报同一条
	var mine []WriteConflict
	for _, c := range conflicts {
		for _, id := range c.NodeIDs {
			if id == node.ID {
				mine = append(mine, c)
				break
			}
		}
	}
	if len(mine) == 0 {
		return
	}

	for _, c := range mine {
		s.logger.Warnw("concurrent write conflict detected",
			"node_id", node.ID, "path", c.Path,
			"involved_nodes", c.NodeIDs, "destructive", c.Destructive)
		s.emitNodeEvent(ctx, outbound.EventWorkflowWriteConflict, map[string]any{
			"node_id":     node.ID,
			"path":        c.Path,
			"node_ids":    c.NodeIDs,
			"destructive": c.Destructive,
		})
	}
	s.persist()
}

// reviewInfraMaxAttempts 是单次审查在遇到基础设施错误时的最大尝试次数。
// 3 次配合退避足以吃掉常见的模型网关抖动，又不至于把失败无限拖长。
const reviewInfraMaxAttempts = 3

// reviewInfraRetryBaseDelay 是基础设施错误重试的基础退避间隔（指数增长）。
const reviewInfraRetryBaseDelay = 2 * time.Second

// reviewWithInfraRetry 执行一次审查，并对「基础设施类错误」就地重试。
//
// 区分两类错误至关重要（见 review_error.go）：
//   - 基础设施错误（LLM 超时 / 限流 / 网关抖动）：模型没能给出结论 → 重试审查本身。
//   - 其他错误：原样上抛，交由调用方判失败。
//
// 审查「结论为不通过」不走这里——那是正常返回值（ReviewResult.Passed=false），
// 由 reviewLoop 触发带反馈的重新执行。
func (s *Scheduler) reviewWithInfraRetry(ctx context.Context, node *DAGNode, product string, iteration int) (*ReviewResult, error) {
	var lastErr error
	for attempt := 1; attempt <= reviewInfraMaxAttempts; attempt++ {
		if s.isStoppedOrAborted() {
			return nil, errs.New("terminated during review")
		}

		execNode := s.nodeExecCopy(node, node.Task)
		revCtx, flushed := s.withNodeWriteFlush(s.withNodeOutputReader(ctx), node)
		res, err := s.executor.Review(revCtx, execNode, product)
		if !flushed.Load() {
			s.syncExecNodeWrites(node, execNode)
		}
		if err == nil {
			if attempt > 1 {
				s.logger.Infow("review succeeded after infra retry",
					"node_id", node.ID, "iteration", iteration, "attempt", attempt)
			}
			return res, nil
		}
		lastErr = err

		// 非基础设施错误：不重试，立刻上抛。
		if !isReviewInfraError(err) {
			return nil, err
		}
		// 上层 ctx 已结束（终止或整体超时）：继续重试没有意义。
		if ctx.Err() != nil || s.isStoppedOrAborted() {
			return nil, err
		}
		// 已是最后一次尝试：不再等待，直接上抛。
		if attempt == reviewInfraMaxAttempts {
			break
		}

		delay := reviewInfraRetryBaseDelay * time.Duration(1<<(attempt-1))
		s.logger.Warnw("review hit infrastructure error, retrying",
			"node_id", node.ID, "iteration", iteration,
			"attempt", attempt, "max_attempts", reviewInfraMaxAttempts,
			"delay", delay.String(), "err", err)

		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
	}

	s.logger.Errorw("review failed after exhausting infra retries",
		"node_id", node.ID, "iteration", iteration,
		"attempts", reviewInfraMaxAttempts, "err", lastErr)
	return nil, lastErr
}

// reviewLoop 执行 Review 自循环：
// 反复 Review → 不通过则带反馈重新执行 → 直到通过或超过 MaxIterations。
//
// 流程（maxIter=3 为例）：
//
//	iter 0: review(initialResult) → pass? done : re-execute → result1
//	iter 1: review(result1)       → pass? done : re-execute → result2
//	iter 2: review(result2)       → pass? done : re-execute → result3
//	（循环结束后再 review result3，仍不通过则失败）
//
// 即：共 maxIter 次 review + 最多 maxIter 次 re-execute + 1 次最终 review。
func (s *Scheduler) reviewLoop(ctx context.Context, node *DAGNode, initialResult string) (string, error) {
	maxIter := node.MaxIterations
	if maxIter <= 0 {
		maxIter = s.ec.MaxIterations
		if maxIter <= 0 {
			maxIter = 3 // 默认最多 3 轮迭代
		}
	}

	ctx, span := s.tracer.Start(ctx, "workflow.node.review_loop",
		trace.WithAttributes(
			attribute.String("node.id", node.ID),
			attribute.Int("max_iterations", maxIter),
		))
	defer span.End()

	result := initialResult
	var prevCleanFeedback string
	consecutiveSimilar := 0

	for iter := 0; iter < maxIter; iter++ {
		if s.isStoppedOrAborted() {
			return result, errs.New("terminated during review")
		}

		// 设置 Review 状态
		s.mu.Lock()
		if s.terminated || s.abortForSteer {
			s.mu.Unlock()
			return result, errs.New("terminated during review")
		}
		node.Status = NodeReviewing
		s.mu.Unlock()
		s.persist()

		s.metrics.NodeReviews.Add(1)

		s.emitNodeEvent(ctx, outbound.EventWorkflowNodeReviewing, map[string]any{
			"node_id":   node.ID,
			"iteration": iter + 1,
		})

		// 执行 Review（带基础设施错误重试）
		//
		// 「模型没能给出审查结论」≠「审查结论是不通过」。LLM 超时/限流/网关抖动属于前者，
		// 直接判失败会把好产物连同整个 workflow 一起废掉（下游全部 skipped）。
		// 这里对基础设施类错误就地重试若干次；仍失败才上抛。
		//
		// 整体超时：executor.Review 底层 LLM 调用可能长时间挂起（实测某 review 节点
		// 卡在 reviewing 14+ 分钟），没有整体超时则节点永久停留在 reviewing、scheduler 卡死。
		// 每次 review 迭代单独一个 timeout；超时则 reviewWithInfraRetry 返回 error，
		// 交由下方现有 re-execute / 失败逻辑处理。
		// GoalMode 汇聚终审节点（无下游依赖者）且存在需求级验收清单时，通过 ctx 注入
		// AcceptanceCriteria 与合法可引用证据节点列表，不改动 NodeExecutor.Review 签名。
		s.mu.Lock()
		isGoalSink := s.isGoalSinkReviewNodeLocked(node)
		var baseRC reviewCriteriaContext
		if isGoalSink {
			baseRC = reviewCriteriaContext{
				Criteria:        cloneAcceptanceCriteria(s.wf.AcceptanceCriteria),
				EligibleNodeIDs: eligibleEvidenceNodeIDs(s.wf, node, result),
			}
		}
		s.mu.Unlock()

		reviewCtx, reviewCancel := context.WithTimeout(ctx, s.reviewTimeout())
		if isGoalSink {
			reviewCtx = withReviewCriteria(reviewCtx, baseRC)
		}
		reviewResult, err := s.reviewWithInfraRetry(reviewCtx, node, result, iter+1)
		reviewCancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || reviewCtx.Err() == context.DeadlineExceeded {
				return result, errs.Wrapf(err, "review timed out at iteration %d", iter+1)
			}
			return result, errs.Wrapf(err, "review error at iteration %d", iter+1)
		}

		// 记录 Review 历史，同时落地节点自报的结果类别（Outcome）。
		//
		// Outcome 与 Passed 正交：Passed 是「产物合不合格」，Outcome 是
		// 「做没做成、为什么」。二者都要记，缺一就只能靠猜。
		s.mu.Lock()
		if oc, valid := ParseNodeOutcome(reviewResult.Outcome); valid {
			node.Outcome = oc
			node.OutcomeReason = reviewResult.OutcomeReason
		} else if reviewResult.Outcome != "" {
			// 模型给了无法识别的类别：不静默丢弃——记一条告警，
			// 否则我们会以为节点正常完成，而实际上它报了一个我们没读懂的状态。
			s.logger.Warnw("unrecognized node outcome, treating as ok",
				"node_id", node.ID, "raw_outcome", reviewResult.Outcome)
		}
		blocked := node.Outcome.IsBlocked()
		blockedReason := node.OutcomeReason
		s.mu.Unlock()

		// 确定性需求级验收门控（仅 GoalMode 汇聚终审节点且非 blocked 场景）：
		//   1. 仅存在覆盖缺口或引用缺陷（无 unmet_criterion）时，最多发起 2 次轻量无工具补证修正（不重跑工作节点）；
		//   2. 若存在 unmet_criterion 或 2 次补证后仍不合规，确定性强制覆写 Passed=false 并拼装明确反馈。
		if isGoalSink && !blocked {
			s.mu.Lock()
			val := validateCriteriaVerdicts(s.wf, node, result, reviewResult.Criteria)
			s.mu.Unlock()

			if reviewResult.Passed && val.OnlyCitationOrCoverageGap() {
				for attempt := 1; attempt <= maxCriteriaCorrectionRetries; attempt++ {
					if s.isStoppedOrAborted() {
						return result, errs.New("stopped during criteria correction")
					}
					s.logger.Warnw("review criteria coverage/evidence gap, requesting lightweight correction",
						"node_id", node.ID, "attempt", attempt,
						"missing", val.MissingCoverage, "invalid_evidence", val.InvalidEvidence)

					corrRC := baseRC
					corrRC.EligibleNodeIDs = val.EligibleNodeIDs
					corrRC.CorrectionHint = val.CorrectionPrompt()
					corrRC.PriorVerdicts = cloneCriteriaVerdicts(reviewResult.Criteria)

					corrCtx, corrCancel := context.WithTimeout(ctx, s.reviewTimeout())
					corrCtx = withReviewCriteria(corrCtx, corrRC)
					corrRes, corrErr := s.reviewWithInfraRetry(corrCtx, node, result, iter+1)
					corrCancel()
					if corrErr != nil {
						s.logger.Warnw("criteria correction attempt failed",
							"node_id", node.ID, "attempt", attempt, "error", corrErr)
						break
					}
					reviewResult = corrRes
					s.mu.Lock()
					val = validateCriteriaVerdicts(s.wf, node, result, reviewResult.Criteria)
					s.mu.Unlock()
					if val.Valid || !reviewResult.Passed || !val.OnlyCitationOrCoverageGap() {
						break
					}
				}
			}

			s.mu.Lock()
			if len(reviewResult.Criteria) > 0 {
				s.wf.CriteriaVerdicts = cloneCriteriaVerdicts(reviewResult.Criteria)
			}
			s.mu.Unlock()

			if reviewResult.Passed && !val.Valid {
				s.logger.Warnw("deterministic criteria gate forced review fail",
					"node_id", node.ID,
					"unmet", val.UnmetCriteria,
					"missing", val.MissingCoverage,
					"invalid_evidence", val.InvalidEvidence)
				reviewResult.Passed = false
				gateFeedback := val.FailureFeedback()
				if strings.TrimSpace(reviewResult.Feedback) != "" {
					reviewResult.Feedback = gateFeedback + "\n" + strings.TrimSpace(reviewResult.Feedback)
				} else {
					reviewResult.Feedback = gateFeedback
				}
			}
		}

		s.mu.Lock()
		node.ReviewHistory = append(node.ReviewHistory, ReviewRecord{
			Iteration: iter + 1,
			Passed:    reviewResult.Passed,
			Feedback:  reviewResult.Feedback,
		})
		s.mu.Unlock()
		s.persist()

		// 硬失败（缺工具 / 缺上游数据）：**既不迭代也不重试**，直接收尾。
		//
		// 这两类失败是环境事实而非质量问题——重跑一百次也不会有工具、
		// 也不会有上游数据。继续迭代只会把整条工作流的预算烧光。
		// 返回哨兵错误让 isNonRetryable 生效，从而跳过 retry.Do 的重试。
		if blocked {
			if blockedReason == "" {
				blockedReason = "no reason reported"
			}
			s.logger.Warnw("node blocked, stopping iteration (retrying will not help)",
				"node_id", node.ID, "outcome", string(node.Outcome), "reason", blockedReason)
			s.emitNodeEvent(ctx, outbound.EventWorkflowNodeBlocked, map[string]any{
				"node_id":   node.ID,
				"outcome":   string(node.Outcome),
				"reason":    blockedReason,
				"iteration": iter + 1,
			})
			return result, errs.Wrapf(errForBlocked(node.Outcome),
				"node %q blocked: %s", node.ID, blockedReason)
		}

		if reviewResult.Passed {
			s.logger.Infow("review passed", "node_id", node.ID, "iteration", iter+1)

			// 降级完成（partial / noop）：仍算成功，但要留痕。
			// 用户看到 ✓ 却不知道只做了一半，比看到失败更有害。
			if node.Outcome.IsDegraded() {
				s.logger.Infow("node completed with degraded outcome",
					"node_id", node.ID, "outcome", string(node.Outcome), "reason", node.OutcomeReason)
				s.emitNodeEvent(ctx, outbound.EventWorkflowNodeDegraded, map[string]any{
					"node_id": node.ID,
					"outcome": string(node.Outcome),
					"reason":  node.OutcomeReason,
				})
			}
			return result, nil
		}

		// Review 未通过，准备重新执行
		s.logger.Infow("review failed, re-executing",
			"node_id", node.ID, "iteration", iter+1, "max_iterations", maxIter)

		// 审查意见由 LLM 产出，属不可信内容：它会被回注进下一轮 SubAgent 的 prompt，
		// 而节点 SubAgent 具备完整工作空间工具能力（含 sandbox_exec）。
		// **在写入侧清洗**，一次覆盖两条路径：
		//   1. 本处存进 node.ReviewFeedback → 目标模式闭环时作为 LoopFeedback 回注
		//   2. 下方直接传给 ExecuteWithFeedback
		// 若在读取侧清洗，两条路径要各洗一遍且容易漏；写入侧清洗则天然一致。
		//
		// 清洗信号必须留痕：静默降级会把「反馈被污染」伪装成「审查没给意见」。
		fbClean := sanitizeFeedback(reviewResult.Feedback)
		if len(fbClean.Removed) > 0 || len(fbClean.Injected) > 0 || fbClean.Emptied {
			s.logger.Warnw("review feedback sanitized before storing",
				"node_id", node.ID,
				"removed_invisible", fbClean.Removed,
				"injection_patterns", fbClean.Injected,
				"emptied_after_sanitize", fbClean.Emptied)
		}

		// 原地打转护栏：检查相邻两轮未通过的清洗后意见是否实质雷同。
		//   - 第 1 次连续雷同：向下轮 ExecuteWithFeedback 注入英文破局提示；
		//   - 第 2 次连续雷同（即连续 3 轮卡在同一阻塞问题）：判定原地打转提前止损。
		if isSimilarReviewFeedback(prevCleanFeedback, fbClean.Cleaned) {
			consecutiveSimilar++
		} else {
			consecutiveSimilar = 0
		}
		prevCleanFeedback = fbClean.Cleaned

		if consecutiveSimilar >= 2 {
			s.mu.Lock()
			if s.terminated || s.abortForSteer {
				s.mu.Unlock()
				return result, errs.New("terminated during review")
			}
			node.IterationCount = iter + 1
			node.ReviewFeedback = fbClean.Cleaned
			s.mu.Unlock()
			s.persist()

			s.logger.Warnw("review loop stalled with repeated feedback, stopping early",
				"node_id", node.ID, "iteration", iter+1, "consecutive_similar", consecutiveSimilar)

			if s.wf.GoalMode && len(node.Feedback) > 0 && s.goalCanIterate() {
				feedback := fbClean.Cleaned
				if feedback == "" {
					feedback = "(review stalled with repeated feedback)"
				}
				if s.isStoppedOrAborted() {
					return result, errs.New("stopped during goal feedback")
				}
				if err := s.goalFeedbackReset(ctx, node, feedback); err != nil {
					return result, err
				}
				return result, errGoalFeedback
			}
			return result, errs.Wrapf(errReviewLoopStalled,
				"node %q stalled after %d review iterations with repeated feedback: %s",
				node.ID, iter+1, strutil.Truncate(fbClean.Cleaned, 200))
		}

		s.mu.Lock()
		if s.terminated || s.abortForSteer {
			s.mu.Unlock()
			return result, errs.New("terminated during review")
		}
		node.IterationCount = iter + 1
		node.ReviewFeedback = fbClean.Cleaned
		node.Status = NodeRunning
		s.mu.Unlock()
		s.persist()

		execFeedback := fbClean.Cleaned
		if consecutiveSimilar == 1 {
			if execFeedback != "" {
				execFeedback = reviewStallNudge + "\n\n" + execFeedback
			} else {
				execFeedback = reviewStallNudge
			}
		}

		s.mu.Lock()
		goalMaxIter := s.effectiveGoalMaxIterationsLocked()
		finalNotice := buildFinalAttemptNotice(s.wf, node, maxIter, goalMaxIter)
		nodeAnswers := s.snapshotNodeUserAnswersLocked(node.ID)
		taskForExec := node.Task
		s.mu.Unlock()
		answersNotice := buildUserAnswersNotice(node.ID, nodeAnswers, taskForExec)
		combinedRevNotice := joinPromptNotices(answersNotice, finalNotice)
		if combinedRevNotice != "" {
			taskForExec = assembleNodeTask("", combinedRevNotice, taskForExec)
		}

		// 带反馈重新执行（buildIterationTask 内部会再清洗一次；
		// 清洗幂等，重复无害，且保证任何调用路径都不会漏洗）
		execNode := s.nodeExecCopy(node, taskForExec)
		baseFBCtx, flushed := s.withNodeWriteFlush(s.withNodeOutputReader(ctx), node)
		fbCtx, suspendNode := context.WithCancel(baseFBCtx)
		trap := newNodeInputTrap(suspendNode)
		fbCtx = withNodeUserAnswers(withNodeInputTrap(fbCtx, trap), nodeAnswers)
		newResult, execErr := s.executor.ExecuteWithFeedback(fbCtx, execNode, result, execFeedback)
		suspendNode()
		if !flushed.Load() {
			s.syncExecNodeWrites(node, execNode)
		}
		if trapReq := trap.Request(); trapReq != nil {
			s.suspendNodeForInput(node, trapReq, execFeedback, false)
			return result, errAwaitingUserInput
		}
		if execErr != nil {
			return result, errs.Wrapf(execErr, "re-execution failed at iteration %d", iter+1)
		}
		result = newResult

		s.mu.Lock()
		node.Result = result
		s.mu.Unlock()
	}

	// 目标模式闭环：节点级迭代（MaxIterations）仍不通过，但工作流开启了 GoalMode、
	// 存在 Feedback 回退边、且全局迭代额度未耗尽 → 回退到 Feedback 目标节点重跑，
	// 形成「工作→审查→修复→审查」的全局闭环，而非立即失败。
	if s.wf.GoalMode && len(node.Feedback) > 0 && s.goalCanIterate() {
		feedback := node.ReviewFeedback
		if feedback == "" {
			feedback = "(review failed, no detailed feedback)"
		}
		if s.isStoppedOrAborted() {
			return result, errs.New("stopped during goal feedback")
		}
		if err := s.goalFeedbackReset(ctx, node, feedback); err != nil {
			return result, err
		}
		return result, errGoalFeedback
	}

	// 超过最大迭代次数（且目标模式不可用/额度耗尽）
	feedback := node.ReviewFeedback
	if feedback == "" {
		feedback = "(no feedback)"
	}
	return result, errs.Newf("node %q exceeded max review iterations (%d), last feedback: %s",
		node.ID, maxIter, strutil.Truncate(feedback, 200))
}

// effectiveGoalMaxIterationsLocked 返回目标模式生效的最大闭环轮数（调用方持有 s.mu）。
func (s *Scheduler) effectiveGoalMaxIterationsLocked() int {
	max := 0
	if s.wf != nil {
		max = s.wf.GoalMaxIterations
	}
	if max <= 0 {
		max = s.ec.GoalMaxIterations
	}
	if max <= 0 {
		max = 5
	}
	return max
}

// goalCanIterate 返回目标模式是否还有闭环额度。优先使用工作流级 GoalMaxIterations，
// 否则回退到引擎默认配置，最后兜底为 5。
func (s *Scheduler) goalCanIterate() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wf.GoalIteration < s.effectiveGoalMaxIterationsLocked()
}

// goalFeedbackReset 执行目标模式闭环的「回退」：
//   - 将 review 节点与它的 Feedback 目标节点重置为 pending（连同清空运行态）；
//   - 把审查意见写入每个目标节点的 LoopFeedback，下一轮执行时作为修复依据注入；
//   - 全局闭环计数 GoalIteration +1。
//
// 调用方（reviewLoop）随后返回 errGoalFeedback，runNode 据此直接返回，
// 主调度循环会重新挑选就绪的目标节点（及其下游 review 节点）执行。
// 注意：Feedback 目标节点的「其它下游」不会被重置——若 review 节点是 DAG 的终点，
// 则其所有下游仅含自身，重置即完整重跑；若目标节点另有其它下游，它们不会看到新结果
// （目标模式的预期用法是 review 节点作为最终检查点）。
func (s *Scheduler) goalFeedbackReset(ctx context.Context, node *DAGNode, feedback string) error {
	s.mu.Lock()
	s.wf.GoalIteration++
	s.wf.CriteriaVerdicts = nil
	goalRound := s.wf.GoalIteration
	loopBack := append([]string(nil), node.Feedback...)

	// 重置 review 节点自身
	node.Status = NodePending
	node.Error = ""
	node.Result = ""
	node.RetryCount = 0
	node.IterationCount = 0
	node.ReviewHistory = nil
	node.ReviewFeedback = ""
	node.CompletedAt = nil

	// 重置 Feedback 目标节点，并写入审查意见
	//
	// 这里不再重复清洗：调用方（reviewLoop）传入的 feedback 取自
	// node.ReviewFeedback，而该字段在写入时**已经过 sanitizeFeedback 清洗**。
	// 清洗是幂等的，重复调用无害但也无必要——真正的保证在写入侧，不在这里。
	// 若将来出现绕过 reviewLoop 直接写 LoopFeedback 的路径，须在该处补清洗。
	for _, fid := range node.Feedback {
		fn, ok := s.wf.GetNode(fid)
		if !ok {
			continue
		}
		fn.Status = NodePending
		fn.Error = ""
		fn.Result = ""
		fn.RetryCount = 0
		fn.IterationCount = 0
		fn.ReviewHistory = nil
		fn.CompletedAt = nil
		fn.LoopFeedback = feedback
	}
	s.mu.Unlock()

	s.persist()

	s.emitNodeEvent(ctx, outbound.EventWorkflowNodeReviewing, map[string]any{
		"node_id":      node.ID,
		"goal_mode":    true,
		"goal_round":   goalRound,
		"loop_back_to": loopBack,
		"feedback":     strutil.Truncate(feedback, 300),
	})
	s.logger.Infow("goal-mode feedback loop",
		"node_id", node.ID, "goal_round", goalRound, "loop_back_to", loopBack)
	return nil
}

// ============================================================================
// 终止与重试控制
// ============================================================================

// Terminate signals the scheduler to stop and marks the workflow terminated
// so a later persist cannot leave it recoverable.
func (s *Scheduler) Terminate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.terminated {
		s.terminated = true
		close(s.terminate)
	}
	s.markTerminatedLocked()
}

// terminateAndSnapshot stops the scheduler, marks the workflow terminated under
// s.mu, and returns a deep-cloned snapshot safe for callers to persist or read
// without racing against Scheduler.Run.
func (s *Scheduler) terminateAndSnapshot() *Workflow {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.terminated {
		s.terminated = true
		close(s.terminate)
	}
	s.markTerminatedLocked()
	return cloneWorkflow(s.wf)
}

// markTerminatedLocked records the terminal status and skips unfinished nodes.
// Caller holds s.mu.
func (s *Scheduler) markTerminatedLocked() {
	if s.wf == nil {
		return
	}
	if !s.wf.Status.IsTerminal() {
		s.wf.Status = WorkflowTerminated
	}
	if s.wf.Status == WorkflowTerminated && s.wf.Error == "" {
		s.wf.Error = "workflow terminated"
	}
	s.wf.PendingInput = nil
	s.wf.PendingInputQueue = nil
	if s.wf.FinishedAt == nil {
		now := time.Now()
		s.wf.FinishedAt = &now
	}
	for _, n := range s.wf.Nodes {
		if n == nil || n.Status.IsTerminal() {
			continue
		}
		n.Status = NodeSkipped
		n.Error = "workflow terminated"
		now := time.Now()
		n.CompletedAt = &now
	}
}

// RequestRetry 请求手动重试指定节点（将其从终态恢复为 pending）。
// 只有 Failed 或 Skipped 的节点可以被重试。
func (s *Scheduler) RequestRetry(nodeID string) error {
	s.mu.Lock()
	node, ok := s.wf.GetNode(nodeID)
	if !ok {
		s.mu.Unlock()
		return errs.Newf("node %q not found", nodeID)
	}
	if node.Status != NodeFailed && node.Status != NodeSkipped {
		s.mu.Unlock()
		return errs.Newf("node %q is in status %s, only failed/skipped nodes can be retried", nodeID, node.Status)
	}

	// 重置节点状态（显式单节点 ActionRetry 同时归零跨 Resume 累计尝试额度与旧验收裁决）
	s.wf.CriteriaVerdicts = nil
	node.Status = NodePending
	node.Error = ""
	node.Result = ""
	node.RetryCount = 0
	node.IterationCount = 0
	node.TotalAttempts = 0
	node.ReviewFeedback = ""
	node.ReviewHistory = nil
	node.CompletedAt = nil

	// 同时取消下游被级联跳过的节点
	s.unskipDependents(nodeID)
	s.mu.Unlock()
	s.persist()

	s.logger.Infow("node retry requested", "node_id", nodeID)
	return nil
}

// maxTotalNodeAttempts 返回单个节点跨恢复的累计尝试硬上限（<= 0 时使用默认值 12）。
func (s *Scheduler) maxTotalNodeAttempts() int {
	if s.ec.MaxTotalNodeAttempts > 0 {
		return s.ec.MaxTotalNodeAttempts
	}
	return defaultMaxTotalNodeAttempts
}

// isSimilarReviewFeedback 判断两轮清洗后的审查未通过意见是否实质雷同。
// 精确相等直接判雷同；对于长度 >= reviewStallMinRunes 的意见使用中文友好的 bigramOverlap。
func isSimilarReviewFeedback(prev, cur string) bool {
	prev = strings.TrimSpace(prev)
	cur = strings.TrimSpace(cur)
	if prev == "" || cur == "" {
		return false
	}
	if prev == cur {
		return true
	}
	if utf8.RuneCountInString(prev) < reviewStallMinRunes || utf8.RuneCountInString(cur) < reviewStallMinRunes {
		return false
	}
	return bigramOverlap(prev, cur) >= gradeLoopSimilarity
}

// unskipDependents 将因指定节点失败而被跳过的下游节点恢复为 pending。
func (s *Scheduler) unskipDependents(nodeID string) {
	s.unskipDependentsDepth(nodeID, 0)
}

// unskipDependentsDepth 带递归深度保护的 unskipDependents 实现。
func (s *Scheduler) unskipDependentsDepth(nodeID string, depth int) {
	if depth > 1000 {
		s.logger.Warnw("unskipDependents recursion depth exceeded limit",
			"node_id", nodeID, "depth", depth)
		return
	}
	for _, n := range s.wf.Nodes {
		if n.Status != NodeSkipped {
			continue
		}
		for _, dep := range n.Dependencies {
			if dep == nodeID {
				// 检查该节点是否还依赖其他失败/跳过的节点
				allDepsOk := true
				for _, d := range n.Dependencies {
					depNode, ok := s.wf.GetNode(d)
					if !ok || depNode.Status == NodeFailed || depNode.Status == NodeSkipped {
						allDepsOk = false
						break
					}
				}
				if allDepsOk {
					n.Status = NodePending
					n.Error = ""
					s.unskipDependentsDepth(n.ID, depth+1) // 递归恢复
				}
				break
			}
		}
	}
}

// ============================================================================
// 内部辅助
// ============================================================================

func (s *Scheduler) isTerminated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminated
}

func (s *Scheduler) isStoppedOrAborted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.terminated || s.abortForSteer
}

func (s *Scheduler) handleTerminate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.terminated {
		s.terminated = true
		if s.terminate != nil {
			close(s.terminate)
		}
	}
	if s.wf != nil {
		s.wf.PendingInput = nil
		s.wf.PendingInputQueue = nil
	}
	for _, n := range s.wf.Nodes {
		if !n.Status.IsTerminal() {
			n.Status = NodeSkipped
			n.Error = "workflow terminated"
			now := time.Now()
			n.CompletedAt = &now
			s.metrics.NodeSkipped.Add(1)
		}
	}
}

func (s *Scheduler) drainRetryRequests() {
	for {
		select {
		case nodeID := <-s.retryRequests:
			if err := s.RequestRetry(nodeID); err != nil {
				s.logger.Warnw("failed to process retry request",
					"node_id", nodeID, "error", err)
			}
		default:
			return
		}
	}
}

func (s *Scheduler) persist() {
	if s.repo == nil {
		return
	}
	// 在锁内克隆快照，避免序列化过程中其他 goroutine 并发修改 wf.Nodes
	s.mu.Lock()
	snapshot := cloneWorkflow(s.wf)
	s.mu.Unlock()
	if err := s.repo.Save(snapshot); err != nil {
		if errors.Is(err, ErrTerminalOverwrite) {
			s.logger.Debugw("skipped stale scheduler persist after terminal state", "error", err)
			return
		}
		s.logger.Errorw("failed to persist workflow state", "error", err)
		s.metrics.PersistErrors.Add(1)
	}
}

// emitNodeEvent 发布节点级事件（透传 ctx 保持 trace 链路）并同步落盘到 EventStore。
func (s *Scheduler) emitNodeEvent(ctx context.Context, eventType outbound.EventType, data map[string]any) {
	s.emitter.Emit(ctx, eventType, s.wf.ID, data)
	if s.eventStore != nil {
		if _, err := s.eventStore.Append(s.wf.ID, eventType, data); err != nil {
			s.logger.Warnw("failed to persist workflow node event",
				"workflow_id", s.wf.ID, "event_type", eventType, "error", err)
			if s.metrics != nil {
				s.metrics.PersistErrors.Add(1)
			}
		}
	}
}

// emitCascadeSkipEvent 发布级联跳过事件。直接使用 CascadeSkip 返回的 skippedIDs，
// 避免通过字符串匹配过滤节点。
func (s *Scheduler) emitCascadeSkipEvent(ctx context.Context, failedNodeID string, skippedIDs []string) {
	if len(skippedIDs) > 0 {
		s.emitNodeEvent(ctx, outbound.EventWorkflowNodeSkipped, map[string]any{
			"caused_by":   failedNodeID,
			"skipped_ids": skippedIDs,
		})
	}
}

// reviewTimeout 返回单次 Review 迭代的整体超时。executor.Review 的底层 LLM
// 调用可能长时间挂起，没有整体超时则节点永久停留在 reviewing、scheduler 卡死。
// 每个 review 迭代单独一个 timeout（见 reviewLoop 对 reviewWithInfraRetry 的包裹）。
func (s *Scheduler) reviewTimeout() time.Duration {
	if s.ec.ReviewTimeout > 0 {
		return s.ec.ReviewTimeout
	}
	return time.Duration(configReviewTimeoutMS()) * time.Millisecond
}

// configReviewTimeoutMS is the built-in review deadline when the engine
// config did not set one. Kept aligned with config.defaultReviewTimeoutMS.
func configReviewTimeoutMS() int {
	return 1800000
}

// Pause 请求优雅暂停调度：停止派发新节点，不取消在途节点 ctx，等待其自然落盘。
func (s *Scheduler) Pause() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminated || s.paused {
		return
	}
	s.paused = true
	if s.pauseCh != nil {
		close(s.pauseCh)
	}
}

// AbortForSteer 在 Force=true 的 Steer 前置位：随后由调用方取消 bgCtx 立即打断在途节点，
// 但收尾时归类为 WorkflowPaused（复用 PR 3 markInterrupted 打标）而非 WorkflowTerminated。
func (s *Scheduler) AbortForSteer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminated {
		return
	}
	s.abortForSteer = true
	if !s.paused {
		s.paused = true
		if s.pauseCh != nil {
			close(s.pauseCh)
		}
	}
}

func (s *Scheduler) isPaused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

func (s *Scheduler) isAbortForSteer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.abortForSteer
}

func (s *Scheduler) computeFinalStatus() WorkflowStatus {
	s.mu.Lock()
	defer s.mu.Unlock()

	// 直接读取 s.terminated 字段，不能调用 s.isTerminated()（会再次 Lock 导致死锁）
	if s.terminated {
		s.wf.Caveats = computeWorkflowCaveats(s.wf)
		return WorkflowTerminated
	}

	hasFailed := false
	allCompleted := true
	allTerminal := true
	for _, n := range s.wf.Nodes {
		if !n.Status.IsTerminal() {
			allTerminal = false
		}
		if n.Status == NodeFailed {
			// 软失败（outcome=ok，已放行下游）不算工作流失败：它本质是「做完了但质量/
			// 状态被上层判定为放行」，不应把整条工作流拖入 failed 终态。硬失败（缺工具/
			// 缺上游数据等 blocked 类 outcome）仍要算 hasFailed。
			if n.Outcome != OutcomeOK {
				hasFailed = true
			}
		}
		if n.Status != NodeCompleted && n.Status != NodeSkipped {
			allCompleted = false
		}
	}

	// 节点主动发起 ask_user_input 挂起，且仍有未完成（pending）节点时，返回 WorkflowAwaitingInput。
	if s.awaitingInput && !allTerminal {
		return WorkflowAwaitingInput
	}

	// 若暂停期间所有节点恰好都已自然到达终态，按真实终态收尾；
	// 只要仍有未完成（pending）节点且处于暂停态，就返回 WorkflowPaused。
	if s.paused && !allTerminal {
		return WorkflowPaused
	}

	s.wf.Caveats = computeWorkflowCaveats(s.wf)
	if hasFailed {
		return WorkflowFailed
	}
	if allCompleted {
		return WorkflowCompleted
	}
	return WorkflowFailed
}

// isGoalSinkReviewNodeLocked 判断当前节点是否为 GoalMode 下携带需求级验收清单的最终汇聚终审节点
// （无任何下游依赖节点，且图中其余所有节点均已到达终态，避免多汇点 DAG 中早完成的分支抢先做全局验收）。调用方须持 s.mu。
func (s *Scheduler) isGoalSinkReviewNodeLocked(node *DAGNode) bool {
	if s.wf == nil || node == nil || !s.wf.GoalMode || len(s.wf.AcceptanceCriteria) == 0 {
		return false
	}
	if s.wf.compiled && len(s.wf.reverseAdj[node.ID]) > 0 {
		return false
	}
	for _, other := range s.wf.Nodes {
		if other == nil || other.ID == node.ID {
			continue
		}
		if !s.wf.compiled {
			for _, dep := range other.Dependencies {
				if dep == node.ID {
					return false
				}
			}
		}
		if !other.Status.IsTerminal() {
			return false
		}
	}
	return true
}

// isAwaitingInput 判断调度器是否已因节点触发 ask_user_input 进入挂起等待状态。
func (s *Scheduler) isAwaitingInput() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.awaitingInput
}

// snapshotNodeUserAnswersLocked 返回指定节点已归档的用户回答快照（调用方须持 s.mu）。
func (s *Scheduler) snapshotNodeUserAnswersLocked(nodeID string) []WorkflowUserAnswer {
	if s.wf == nil || len(s.wf.UserAnswers) == 0 {
		return nil
	}
	var out []WorkflowUserAnswer
	for _, a := range s.wf.UserAnswers {
		if a.NodeID == nodeID {
			cp := a
			if len(a.Selected) > 0 {
				cp.Selected = append([]string(nil), a.Selected...)
			}
			out = append(out, cp)
		}
	}
	return out
}

// suspendNodeForInput 在节点触发 ask_user_input 陷阱后，将增量写入去重刷入 PriorWrites、
// 把节点无损退回 NodePending（仅在 Phase 1 刚递增 TotalAttempts 时回退计数），并通知调度器暂停派发新节点。
func (s *Scheduler) suspendNodeForInput(node *DAGNode, req *WorkflowInputRequest, savedLoopFb string, decrementAttempt bool) {
	if node == nil || req == nil {
		return
	}
	s.mu.Lock()
	if !s.terminated && !s.abortForSteer {
		if decrementAttempt && node.TotalAttempts > 0 {
			node.TotalAttempts--
		}
		if len(node.WrittenOps) > 0 {
			node.PriorWrites = mergeUniqueWrittenOps(node.PriorWrites, node.WrittenOps)
		}
		if savedLoopFb != "" && node.LoopFeedback == "" {
			node.LoopFeedback = savedLoopFb
		}
		node.Status = NodePending
		node.Error = ""
		node.StartedAt = nil
		node.CompletedAt = nil

		cp := cloneInputRequest(req)
		cp.NodeID = node.ID
		cp.NodeName = node.Name
		if cp.QuestionID == "" {
			cp.QuestionID = generateInputQuestionID(s.wf.ID, node.ID)
		}
		if cp.RequestedAt.IsZero() {
			cp.RequestedAt = time.Now()
		}
		if !s.awaitingInput {
			s.awaitingInput = true
			s.wf.PendingInput = cp
			close(s.awaitCh)
		} else {
			s.wf.PendingInputQueue = append(s.wf.PendingInputQueue, cp)
		}
	}
	s.mu.Unlock()
	s.persist()
}

// SubmitRetry 向调度器提交手动重试请求（线程安全）。
func (s *Scheduler) SubmitRetry(nodeID string) {
	select {
	case s.retryRequests <- nodeID:
	default:
		s.logger.Warnw("retry request channel full, dropping", "node_id", nodeID)
	}
}

// String 返回调度器的可读描述。
func (s *Scheduler) String() string {
	return fmt.Sprintf("Scheduler(wf=%s, parallel=%d)", s.wf.ID, s.maxParallel)
}
