package workflow

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/internal/interaction"
	"github.com/kasuganosora/thinkbot/subagent"
)

func TestPause_DrainsInFlightSkipsDeliveryBlocksRecoverAndResumesToComplete(t *testing.T) {
	repo := NewRepository(nil, nil)
	bus := &captureBus{}
	ec := EngineConfig{
		ScheduleInterval: 5 * time.Millisecond,
		MaxParallel:      1,
	}
	m := NewManager(repo, nil, nil, nil, ec, nil, bus)

	wf := NewWorkflow("wf-pause-1", "two step task", []*DAGNode{
		{ID: "n1", Name: "first", Task: "step 1"},
		{ID: "n2", Name: "second", Task: "step 2", Dependencies: []string{"n1"}},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	wf.Status = WorkflowInterrupted
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	n1Started := make(chan struct{})
	n1Release := make(chan struct{})
	var n2Runs atomic.Int32
	exec := &concurrencyTrackingExecutor{
		onExecute: func(_ context.Context, node *DAGNode) (string, error) {
			if node.ID == "n1" {
				close(n1Started)
				<-n1Release
				return "n1-done", nil
			}
			n2Runs.Add(1)
			return "n2-done", nil
		},
	}
	m.executor = exec

	var deliveredCount atomic.Int32
	m.SetOnWorkflowCompleted(func(_ *Workflow) {
		deliveredCount.Add(1)
	})

	if err := m.Resume(wf.ID); err != nil {
		t.Fatalf("initial Resume: %v", err)
	}
	<-n1Started

	// Pause while n1 is in-flight: must NOT kill n1, must NOT dispatch n2.
	if err := m.Pause(wf.ID); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	close(n1Release)

	waitWorkflowStatus(t, repo, wf.ID, WorkflowPaused)
	if n2Runs.Load() != 0 {
		t.Fatalf("n2 must NOT run after Pause, got %d runs", n2Runs.Load())
	}
	if deliveredCount.Load() != 0 {
		t.Fatalf("onWorkflowCompleted must NOT fire on non-terminal WorkflowPaused, got %d", deliveredCount.Load())
	}

	pausedSnap, _ := repo.Get(wf.ID)
	pausedSnap.EnsureIndex()
	if n1, _ := pausedSnap.GetNode("n1"); n1.Status != NodeCompleted {
		t.Fatalf("in-flight n1 should drain to completed, got %s", n1.Status)
	}
	if n2, _ := pausedSnap.GetNode("n2"); n2.Status != NodePending {
		t.Fatalf("n2 should stay pending while paused, got %s", n2.Status)
	}

	// waitForTerminal must return immediately with paused hint and WITHOUT markDelivered.
	waitRes, err := waitForTerminal(context.Background(), m, wf.ID, 10*time.Second, nil)
	if err != nil {
		t.Fatalf("waitForTerminal on paused: %v", err)
	}
	if waitRes.Status != WorkflowPaused || !strings.Contains(waitRes.Hint, "paused") {
		t.Fatalf("unexpected waitForTerminal result on paused: %+v", waitRes)
	}

	// Crash Recover must NOT auto-start a user-paused workflow!
	mRestart := NewManager(repo, nil, nil, nil, ec, nil, bus)
	mRestart.executor = exec
	recRes, err := mRestart.Recover(context.Background())
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if recRes.Resumed != 0 || recRes.Reanalyzed != 0 {
		t.Fatalf("Recover must NOT auto-start paused workflow, got %+v", recRes)
	}

	// ActiveGoalModeForSession matches paused goal-mode workflows.
	pausedSnap.GoalMode = true
	pausedSnap.BotID = "bot-p"
	pausedSnap.SessionID = "sess-p"
	_ = repo.Save(pausedSnap)
	if active := m.ActiveGoalModeForSession("bot-p", "sess-p"); active == nil || active.ID != wf.ID {
		t.Fatalf("ActiveGoalModeForSession should match paused goal-mode workflow, got %+v", active)
	}

	// Resume from paused -> runs n2 -> completes AND fires onWorkflowCompleted!
	if err := m.Resume(wf.ID); err != nil {
		t.Fatalf("Resume from paused: %v", err)
	}
	waitWorkflowStatus(t, repo, wf.ID, WorkflowCompleted)
	if n2Runs.Load() != 1 {
		t.Fatalf("n2 should run exactly once after resume, got %d", n2Runs.Load())
	}

	deadline := time.Now().Add(2 * time.Second)
	for deliveredCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if deliveredCount.Load() != 1 {
		t.Fatalf("onWorkflowCompleted should fire once after resuming to completion, got %d", deliveredCount.Load())
	}

	// Verify workflow.paused event was emitted.
	bus.mu.Lock()
	sawPausedEvent := false
	for _, ev := range bus.events {
		if ev.Type == outbound.EventWorkflowPaused {
			sawPausedEvent = true
			break
		}
	}
	bus.mu.Unlock()
	if !sawPausedEvent {
		t.Error("expected EventWorkflowPaused on event bus")
	}
}

func TestSteer_PreservesCompletedNodesReplansRemainingAndRollsBackOnInvalidPlan(t *testing.T) {
	repo := NewRepository(nil, nil)
	bus := &captureBus{}

	replanProv := &staticStreamProvider{
		text: `<result>{"nodes":[` +
			`{"id":"n2_new","name":"new-step","task":"follow steered direction","dependencies":["n1"],"toolProfile":"readonly"}` +
			`]}</result>`,
	}
	saMgr := subagent.NewSubAgentManager(replanProv, "mock-model")
	defer saMgr.CloseAll()

	ec := EngineConfig{ScheduleInterval: 5 * time.Millisecond, MaxParallel: 2}
	analyzer := NewAnalyzer(saMgr, nil, ec, nil)
	m := NewManager(repo, analyzer, nil, nil, ec, nil, bus)

	wf := NewWorkflow("wf-steer-1", "original requirement", []*DAGNode{
		{ID: "n1", Name: "done-step", Task: "step 1"},
		{ID: "n2_old", Name: "old-step", Task: "old step 2", Dependencies: []string{"n1"}},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	n1, _ := wf.GetNode("n1")
	n1.Status = NodeCompleted
	n1.Result = "step 1 output"
	wf.Status = WorkflowPaused
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var executedIDs []string
	m.executor = &concurrencyTrackingExecutor{
		onExecute: func(_ context.Context, node *DAGNode) (string, error) {
			mu.Lock()
			executedIDs = append(executedIDs, node.ID)
			mu.Unlock()
			return "ran:" + node.ID, nil
		},
	}

	// 1. Invalid replan (collides with completed node ID "n1") must fail safely without corrupting wf.
	replanProv.text = `<result>{"nodes":[{"id":"n1","name":"dup","task":"collide","dependencies":[]}]}</result>`
	if _, err := m.Steer(context.Background(), wf.ID, SteerRequest{Message: "bad collision"}); err == nil {
		t.Fatal("expected error when replanned node collides with completed node ID")
	}
	stillPaused, _ := repo.Get(wf.ID)
	if stillPaused.Status != WorkflowPaused || len(stillPaused.Nodes) != 2 {
		t.Fatalf("failed steer must leave workflow intact: status=%s nodes=%d", stillPaused.Status, len(stillPaused.Nodes))
	}

	// 2. Partial/truncated JSON replan must ALSO be rejected safely.
	replanProv.text = `<result>{"nodes":[{"id":"n2_new","name":"ok","task":"good","dependencies":["n1"]},{"id":"broken`
	if _, err := m.Steer(context.Background(), wf.ID, SteerRequest{Message: "partial json"}); err == nil {
		t.Fatal("expected error on truncated partial replan JSON")
	}

	// 3. Valid replan freezes n1 (never re-run!), replaces n2_old with n2_new, runs to completion.
	replanProv.text = `<result>{"nodes":[{"id":"n2_new","name":"new-step","task":"use postgres instead","dependencies":["n1"],"toolProfile":"readonly"}]}</result>`
	res, err := m.Steer(context.Background(), wf.ID, SteerRequest{Message: "switch storage to postgres"})
	if err != nil {
		t.Fatalf("valid Steer failed: %v", err)
	}
	if res.PreservedNodes != 1 || res.NewNodes != 1 || res.TotalNodes != 2 {
		t.Fatalf("unexpected SteerResult: %+v", res)
	}

	waitWorkflowStatus(t, repo, wf.ID, WorkflowCompleted)

	mu.Lock()
	gotIDs := append([]string(nil), executedIDs...)
	mu.Unlock()
	if len(gotIDs) != 1 || gotIDs[0] != "n2_new" {
		t.Fatalf("only n2_new should execute (frozen n1 must not re-run), got %v", gotIDs)
	}

	final, _ := repo.Get(wf.ID)
	if len(final.SteerNotes) != 1 || !strings.Contains(final.SteerNotes[0], "postgres") {
		t.Fatalf("SteerNotes = %v, want note containing postgres", final.SteerNotes)
	}
}

func TestSteer_ForceAbortWithoutPrematureFailedDelivery(t *testing.T) {
	repo := NewRepository(nil, nil)
	bus := &captureBus{}

	replanProv := &staticStreamProvider{
		text: `<result>{"nodes":[{"id":"n2_replanned","name":"replanned","task":"new work","dependencies":["n1"],"toolProfile":"readonly"}]}</result>`,
	}
	saMgr := subagent.NewSubAgentManager(replanProv, "mock-model")
	defer saMgr.CloseAll()

	ec := EngineConfig{ScheduleInterval: 5 * time.Millisecond, MaxParallel: 2}
	analyzer := NewAnalyzer(saMgr, nil, ec, nil)
	m := NewManager(repo, analyzer, nil, nil, ec, nil, bus)
	defer m.Close()

	var deliveredStatuses []WorkflowStatus
	var delivMu sync.Mutex
	m.SetOnWorkflowCompleted(func(wf *Workflow) {
		delivMu.Lock()
		deliveredStatuses = append(deliveredStatuses, wf.Status)
		delivMu.Unlock()
	})

	wf := NewWorkflow("wf-force-steer", "force steer test", []*DAGNode{
		{ID: "n1", Name: "done", Task: "step 1"},
		{ID: "n2_slow", Name: "slow", Task: "step 2", Dependencies: []string{"n1"}},
		{ID: "n3_down", Name: "down", Task: "step 3", Dependencies: []string{"n2_slow"}},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	n1, _ := wf.GetNode("n1")
	n1.Status = NodeCompleted
	n1.Result = "ok"
	wf.Status = WorkflowPaused
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	inFlightStarted := make(chan struct{})
	m.executor = &concurrencyTrackingExecutor{
		onExecute: func(ctx context.Context, node *DAGNode) (string, error) {
			if node.ID == "n2_slow" {
				node.WrittenOps = map[string][]string{"pkg/a.go": {"write"}}
				close(inFlightStarted)
				<-ctx.Done()
				return "", ctx.Err()
			}
			return "ran:" + node.ID, nil
		},
	}

	if err := m.Resume(wf.ID); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	<-inFlightStarted

	if _, err := m.Steer(context.Background(), wf.ID, SteerRequest{
		Message: "abort slow node and do lightweight check",
		Force:   true,
	}); err != nil {
		t.Fatalf("Steer(Force: true) failed: %v", err)
	}

	waitWorkflowStatus(t, repo, wf.ID, WorkflowCompleted)

	// Ensure Force=true abort NEVER emitted EventWorkflowFailed or prematurely delivered WorkflowFailed!
	bus.mu.Lock()
	for _, ev := range bus.events {
		if ev.Type == outbound.EventWorkflowFailed {
			bus.mu.Unlock()
			t.Fatalf("Steer(Force: true) must not emit EventWorkflowFailed while aborting in-flight node")
		}
	}
	bus.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for {
		delivMu.Lock()
		n := len(deliveredStatuses)
		delivMu.Unlock()
		if n > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	delivMu.Lock()
	defer delivMu.Unlock()
	if len(deliveredStatuses) != 1 || deliveredStatuses[0] != WorkflowCompleted {
		t.Fatalf("expected exactly 1 final completed delivery, got %v", deliveredStatuses)
	}
}

func TestSteer_FromAwaitingInputSucceedsAndCancelsQuestion(t *testing.T) {
	repo := NewRepository(nil, nil)
	replanProv := &staticStreamProvider{
		text: `<result>{"nodes":[{"id":"n1_new","name":"direct","task":"proceed with default","dependencies":[],"toolProfile":"readonly"}]}</result>`,
	}
	saMgr := subagent.NewSubAgentManager(replanProv, "mock-model")
	defer saMgr.CloseAll()

	ec := EngineConfig{ScheduleInterval: 5 * time.Millisecond}
	analyzer := NewAnalyzer(saMgr, nil, ec, nil)
	m := NewManager(repo, analyzer, nil, nil, ec, nil, nil)
	m.executor = &mockExecutor{execResult: "done"}
	defer m.Close()

	qID := "wfi_steer_await_q1"
	wf := NewWorkflow("wf-steer-await", "ambiguous deploy", []*DAGNode{{ID: "n1", Name: "ask"}})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	wf.Status = WorkflowAwaitingInput
	wf.PendingInput = &WorkflowInputRequest{
		QuestionID: qID,
		NodeID:     "n1",
		Question:   "Which cluster?",
	}
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}
	m.registerPendingInput(context.Background(), wf)

	res, err := m.Steer(context.Background(), wf.ID, SteerRequest{Message: "use staging cluster without asking"})
	if err != nil {
		t.Fatalf("Steer from awaiting_input failed: %v", err)
	}
	if res.NewNodes != 1 {
		t.Fatalf("unexpected SteerResult: %+v", res)
	}
	if _, err := interaction.Default().Lookup(qID); err == nil {
		t.Fatalf("expected pending interaction %s canceled after Steer", qID)
	}
	waitWorkflowStatus(t, repo, wf.ID, WorkflowCompleted)
}

func TestScheduler_ExternalContextCancelReturnsTerminated(t *testing.T) {
	wf := NewWorkflow("wf-ext-cancel", "external cancel", []*DAGNode{
		{ID: "n1", Name: "slow"},
		{ID: "n2", Name: "next", Dependencies: []string{"n1"}},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	exec := &concurrencyTrackingExecutor{
		onExecute: func(ctx context.Context, _ *DAGNode) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	s := NewScheduler(wf, exec, nil, SchedulerConfig{MaxParallel: 1},
		EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil, nil, nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan WorkflowStatus, 1)
	go func() {
		done <- s.Run(ctx)
	}()

	<-started
	cancel()
	got := <-done
	if got != WorkflowTerminated {
		t.Fatalf("Scheduler.Run after external ctx cancel = %s, want terminated", got)
	}
}

