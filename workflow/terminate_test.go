package workflow

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/agent/outbound"
	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
	"github.com/kasuganosora/thinkbot/util/errs"
)

type blockingExecutor struct {
	started chan struct{}
	once    sync.Once
}

func (b *blockingExecutor) Execute(ctx context.Context, _ *DAGNode) (string, error) {
	b.once.Do(func() { close(b.started) })
	<-ctx.Done()
	return "", ctx.Err()
}

func (b *blockingExecutor) ExecuteWithFeedback(context.Context, *DAGNode, string, string) (string, error) {
	return "", nil
}

func (b *blockingExecutor) Review(context.Context, *DAGNode, string) (*ReviewResult, error) {
	return &ReviewResult{Passed: true}, nil
}

func TestTerminateCancelsRunningWorkflowAndBlocksRecover(t *testing.T) {
	repo := NewRepository(nil, nil)
	bus := &captureBus{}
	m := NewManager(repo, nil, nil, nil, EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, bus)

	wf := NewWorkflow("wf-term", "do the work", []*DAGNode{{
		ID: "n1", Name: "run", Task: "work", Status: NodePending,
	}})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	wf.Status = WorkflowRunning
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	exec := &blockingExecutor{started: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	sched := NewScheduler(wf, exec, repo, SchedulerConfig{MaxParallel: 1}, m.ec, nil, nil, m.emitter, &m.metrics, nil)
	done := make(chan struct{})
	m.mu.Lock()
	m.running[wf.ID] = &runningInstance{wf: wf, scheduler: sched, cancel: cancel, done: done}
	m.mu.Unlock()
	go func() {
		defer close(done)
		sched.Run(ctx)
	}()

	select {
	case <-exec.started:
	case <-time.After(3 * time.Second):
		t.Fatal("node did not start")
	}
	if err := m.Terminate(wf.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not stop after terminate")
	}
	got, err := repo.Get(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != WorkflowTerminated {
		t.Fatalf("status=%s, want terminated", got.Status)
	}
	if !bus.hasEvent(t, outbound.EventWorkflowTerminated) {
		t.Fatal("missing terminated event")
	}

	if err := m.Terminate(wf.ID); err != nil {
		t.Fatalf("second terminate should be idempotent: %v", err)
	}

	m2 := NewManager(repo, nil, nil, nil, EngineConfig{}, nil, nil)
	res, err := m2.Recover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 0 || res.Resumed != 0 || res.Reanalyzed != 0 {
		t.Fatalf("recover relaunched a terminated workflow: %+v", res)
	}
}

func TestTerminateNotFoundAndConflict(t *testing.T) {
	repo := NewRepository(nil, nil)
	m := NewManager(repo, nil, nil, nil, EngineConfig{}, nil, nil)
	err := m.Terminate("missing")
	if errs.GetCode(err) != 404 {
		t.Fatalf("missing workflow code=%d err=%v", errs.GetCode(err), err)
	}

	wf := NewWorkflow("wf-done", "done", []*DAGNode{{ID: "n1", Status: NodeCompleted}})
	wf.Status = WorkflowCompleted
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}
	err = m.Terminate(wf.ID)
	if errs.GetCode(err) != 409 {
		t.Fatalf("finished workflow code=%d err=%v", errs.GetCode(err), err)
	}
	got, _ := repo.Get(wf.ID)
	if got.Status != WorkflowCompleted {
		t.Fatalf("completed workflow was rewritten to %s", got.Status)
	}
}

func TestTerminateRunningWorkflow_RaceFree(t *testing.T) {
	// Repeatedly race concurrent Manager.Terminate calls against a live Scheduler.Run
	// to verify Manager.Terminate never mutates or marshals the scheduler's live wf pointer.
	for i := 0; i < 20; i++ {
		repo := NewRepository(nil, nil)
		bus := &captureBus{}
		m := NewManager(repo, nil, nil, nil, EngineConfig{ScheduleInterval: 2 * time.Millisecond}, nil, bus)

		wf := NewWorkflow("wf-term-race", "do the work", []*DAGNode{{
			ID: "n1", Name: "run", Task: "work", Status: NodePending,
		}})
		if err := wf.Compile(); err != nil {
			t.Fatal(err)
		}
		wf.Status = WorkflowRunning
		if err := repo.Save(wf); err != nil {
			t.Fatal(err)
		}

		exec := &blockingExecutor{started: make(chan struct{})}
		ctx, cancel := context.WithCancel(context.Background())
		sched := NewScheduler(wf, exec, repo, SchedulerConfig{MaxParallel: 1}, m.ec, nil, nil, m.emitter, &m.metrics, nil)
		done := make(chan struct{})
		m.mu.Lock()
		m.running[wf.ID] = &runningInstance{wf: wf, scheduler: sched, cancel: cancel, done: done}
		m.mu.Unlock()

		go func() {
			defer close(done)
			sched.Run(ctx)
		}()

		select {
		case <-exec.started:
		case <-time.After(3 * time.Second):
			t.Fatalf("iter %d: node did not start", i)
		}

		var wg sync.WaitGroup
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := m.Terminate(wf.ID); err != nil {
					t.Errorf("iter %d: Terminate error: %v", i, err)
				}
			}()
		}
		wg.Wait()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("iter %d: scheduler did not exit", i)
		}

		got, err := repo.Get(wf.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != WorkflowTerminated {
			t.Fatalf("iter %d: status=%s, want terminated", i, got.Status)
		}
	}
}

type blockingAnalyzeProvider struct {
	started chan struct{}
	once    sync.Once
}

func (p *blockingAnalyzeProvider) Name() string { return "blocking-analyze" }

func (p *blockingAnalyzeProvider) DoGenerate(ctx context.Context, _ llm.GenerateParams) (*llm.GenerateResult, error) {
	p.once.Do(func() { close(p.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *blockingAnalyzeProvider) DoStream(ctx context.Context, _ llm.GenerateParams) (*llm.StreamResult, error) {
	p.once.Do(func() { close(p.started) })
	ch := make(chan llm.StreamPart, 1)
	go func() {
		defer close(ch)
		<-ctx.Done()
		ch <- &llm.ErrorPart{Error: ctx.Err()}
	}()
	return &llm.StreamResult{Stream: ch}, nil
}

func TestTerminateDuringAnalysis_RaceFree(t *testing.T) {
	repo := NewRepository(nil, nil)
	bus := &captureBus{}
	prov := &blockingAnalyzeProvider{started: make(chan struct{})}
	ec := EngineConfig{
		AnalyzerMaxTokens:    4096,
		AnalyzerStuckTimeout: 5 * time.Second,
		ScheduleInterval:     5 * time.Millisecond,
	}
	analyzer := NewAnalyzer(subagent.NewSubAgentManager(prov, "test-model"), nil, ec, nil)
	m := NewManager(repo, analyzer, nil, nil, ec, nil, bus)

	sub, err := m.Submit(context.Background(), SubmitRequest{Requirement: "analyze me"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	select {
	case <-prov.started:
	case <-time.After(3 * time.Second):
		t.Fatal("analyzer did not start")
	}

	if err := m.Terminate(sub.WorkflowID); err != nil {
		t.Fatalf("Terminate during analysis: %v", err)
	}

	// Wait for background analyzeAndRun goroutine to finish cleanup.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.RLock()
		_, active := m.running[sub.WorkflowID]
		m.mu.RUnlock()
		if !active {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	got, err := repo.Get(sub.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != WorkflowTerminated {
		t.Fatalf("status=%s, want terminated", got.Status)
	}
	if count := m.metrics.Terminated.Load(); count != 1 {
		t.Fatalf("Terminated metric=%d, want 1 (must not double-count)", count)
	}
	if !bus.hasEvent(t, outbound.EventWorkflowTerminated) {
		t.Fatal("missing EventWorkflowTerminated")
	}
}
