package workflow

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/util/errs"
)

// Resume continues a stopped workflow without re-running nodes that already
// completed. terminated, failed, and interrupted workflows are eligible.
// Running, analyzing, and completed workflows return 409. An unknown id
// returns 404.
//
// A workflow that was terminated during analysis, before any nodes were
// created, returns 400. There is no DAG to continue, so the requirement has
// to be submitted again.
//
// Unfinished nodes (skipped, failed, running, reviewing, ready, and pending)
// return to pending with a cleared error, cleared timestamps, and zeroed
// retry and iteration counts. Completed nodes, including their results and
// artifacts, are left untouched. The updated workflow is persisted before a
// scheduler starts. A concurrent Resume or an already-active scheduler returns
// 409 and does not start a second scheduler.
func (m *Manager) Resume(wfID string) error {
	if strings.TrimSpace(wfID) == "" {
		return errs.BadRequest("workflow id is required")
	}

	// Reserve the running slot before loading so two resumes cannot both pass
	// the idle check and start two schedulers.
	m.mu.Lock()
	if _, ok := m.running[wfID]; ok {
		m.mu.Unlock()
		return errs.Conflict(fmt.Sprintf("workflow %s is already running", wfID))
	}
	inst := &runningInstance{}
	m.running[wfID] = inst
	m.mu.Unlock()

	abandon := func(err error) error {
		m.mu.Lock()
		if cur, ok := m.running[wfID]; ok && cur == inst {
			delete(m.running, wfID)
		}
		m.mu.Unlock()
		return err
	}

	wf, err := m.repo.Get(wfID)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not found") {
			return abandon(errs.NotFound(fmt.Sprintf("workflow %s not found", wfID)))
		}
		return abandon(err)
	}

	switch wf.Status {
	case WorkflowTerminated, WorkflowFailed, WorkflowInterrupted, WorkflowPaused:
	case WorkflowAwaitingInput:
		if wf.PendingInput != nil {
			return abandon(errs.Conflict(fmt.Sprintf("workflow %s is awaiting user input; submit an answer first", wfID)))
		}
	default:
		return abandon(errs.Conflict(fmt.Sprintf("workflow %s is already %s", wfID, wf.Status)))
	}

	if len(wf.Nodes) == 0 {
		return abandon(errs.BadRequest("workflow was terminated during analysis before any tasks were created; submit the requirement again"))
	}

	wf.EnsureIndex()
	if !wf.Compiled() {
		if err := wf.Compile(); err != nil {
			return abandon(errs.Wrapf(err, "failed to compile workflow for resume"))
		}
	}

	reset := resetUnfinishedNodes(wf)
	wf.ResumeCount++
	m.detectConfigDrift(wf)
	m.resetDelivered(wfID)
	wf.Status = WorkflowRunning
	wf.Error = ""
	wf.FinishedAt = nil
	wf.Caveats = nil
	wf.CriteriaVerdicts = nil
	wf.ClearAnalyzeMessage()
	// An explicit resume cancels a quota pause. The scheduler parks the
	// workflow again if the next model call is still rate-limited.
	wf.QuotaResumeAt = nil

	if err := m.repo.SaveWithOptions(wf, SaveOptions{AllowReopen: true}); err != nil {
		return abandon(errs.Wrap(err, "failed to persist workflow before resume"))
	}

	bgCtx, cancel := context.WithCancel(workflowBaseContext(wf))
	done := make(chan struct{})

	m.mu.Lock()
	cur, ok := m.running[wfID]
	if !ok || cur != inst {
		m.mu.Unlock()
		cancel()
		return errs.Conflict(fmt.Sprintf("workflow %s is already running", wfID))
	}
	// Terminate may have marked this reservation while the record was being
	// prepared. Do not start a scheduler. Persist terminated again so the
	// running snapshot saved above cannot be left without a live scheduler.
	if inst.stop {
		markWorkflowTerminated(wf)
		delete(m.running, wfID)
		m.mu.Unlock()
		cancel()
		if err := m.repo.Save(wf); err != nil {
			return errs.Wrap(err, "failed to persist workflow after resume was stopped")
		}
		return errs.Conflict(fmt.Sprintf("workflow %s is already running", wfID))
	}
	inst.wf = wf
	inst.cancel = cancel
	inst.done = done
	m.mu.Unlock()

	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				m.logger.Errorw("panic in resume workflow goroutine",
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
		m.metrics.Running.Add(1)
		defer m.metrics.Running.Add(-1)
		m.runScheduler(bgCtx, wf, 0)
	}()

	m.logger.Infow("resumed workflow", "workflow_id", wf.ID, "reset_nodes", reset)
	return nil
}

// resetUnfinishedNodes returns every node that is not completed to pending.
// Results and artifacts already stored on those nodes are kept; the scheduler
// overwrites a result only when that node runs again. Completed nodes are not
// modified. The returned count is the number of nodes reset.
func resetUnfinishedNodes(wf *Workflow) int {
	if wf == nil {
		return 0
	}
	now := time.Now()
	reset := 0
	for _, n := range wf.Nodes {
		if n == nil || n.Status == NodeCompleted {
			continue
		}
		// 仅对确实启动过且被打断的节点打标（running/reviewing，或 Terminate 期间带 StartedAt
		// 被标为 skipped 的节点）；从未启动的 ready / 未启动 skipped 不打标。
		// 必须在下方清空 StartedAt 之前调用。
		if n.Status == NodeRunning || n.Status == NodeReviewing || (n.Status == NodeSkipped && n.StartedAt != nil) {
			markInterrupted(n, now)
		}
		n.Status = NodePending
		n.Error = ""
		n.StartedAt = nil
		n.CompletedAt = nil
		n.RetryCount = 0
		n.IterationCount = 0
		reset++
	}
	return reset
}
