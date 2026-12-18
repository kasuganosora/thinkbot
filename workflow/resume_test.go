package workflow

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/util/errs"
)

// resumeExecutor records the nodes a resumed scheduler actually runs.
// blockID, when set, holds that node until release is closed.
type resumeExecutor struct {
	mu      sync.Mutex
	called  []string
	blockID string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (e *resumeExecutor) Execute(_ context.Context, n *DAGNode) (string, error) {
	e.mu.Lock()
	e.called = append(e.called, n.ID)
	e.mu.Unlock()
	if e.blockID != "" && n != nil && n.ID == e.blockID {
		e.once.Do(func() {
			if e.entered != nil {
				close(e.entered)
			}
		})
		if e.release != nil {
			<-e.release
		}
	}
	if n == nil {
		return "", nil
	}
	return "ran:" + n.ID, nil
}

func (e *resumeExecutor) ExecuteWithFeedback(ctx context.Context, n *DAGNode, _, _ string) (string, error) {
	return e.Execute(ctx, n)
}

func (e *resumeExecutor) Review(context.Context, *DAGNode, string) (*ReviewResult, error) {
	return &ReviewResult{Passed: true}, nil
}

func (e *resumeExecutor) calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.called))
	copy(out, e.called)
	return out
}

func closeOnce(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func waitWorkflowStatus(t *testing.T, repo *Repository, id string, want WorkflowStatus) *Workflow {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last *Workflow
	for time.Now().Before(deadline) {
		got, err := repo.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		last = got
		if got.Status == want {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	status := WorkflowStatus("")
	if last != nil {
		status = last.Status
	}
	t.Fatalf("workflow %s status=%s, want %s", id, status, want)
	return nil
}

func TestResetUnfinishedNodesKeepsCompletedWork(t *testing.T) {
	started := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	finished := started.Add(time.Minute)
	skippedAt := started.Add(2 * time.Minute)
	wf := NewWorkflow("wf-reset", "req", []*DAGNode{
		{ID: "done", Name: "done"},
		{ID: "skip", Name: "skip", Dependencies: []string{"done"}},
		{ID: "fail", Name: "fail"},
		{ID: "run", Name: "run"},
		{ID: "review", Name: "review"},
		{ID: "ready", Name: "ready"},
		{ID: "pend", Name: "pend"},
	})
	done, _ := wf.GetNode("done")
	done.Status = NodeCompleted
	done.Result = "kept-artifact"
	done.Error = ""
	done.RetryCount = 2
	done.IterationCount = 1
	done.StartedAt = &started
	done.CompletedAt = &finished
	done.WrittenOps = map[string][]string{"a.txt": {"write"}}

	skip, _ := wf.GetNode("skip")
	skip.Status = NodeSkipped
	skip.Error = "workflow terminated"
	skip.Result = "partial"
	skip.RetryCount = 3
	skip.IterationCount = 4
	skip.StartedAt = &started
	skip.CompletedAt = &skippedAt

	for _, spec := range []struct {
		id     string
		status NodeStatus
		err    string
	}{
		{"fail", NodeFailed, "boom"},
		{"run", NodeRunning, "workflow terminated"},
		{"review", NodeReviewing, "workflow terminated"},
		{"ready", NodeReady, ""},
	} {
		n, _ := wf.GetNode(spec.id)
		n.Status = spec.status
		n.Error = spec.err
		n.RetryCount = 9
		n.IterationCount = 8
		n.StartedAt = &started
		n.CompletedAt = &finished
	}
	pend, _ := wf.GetNode("pend")
	pend.Status = NodePending
	pend.Error = "quota"
	pend.RetryCount = 1
	pend.IterationCount = 2
	pend.StartedAt = &started

	resetUnfinishedNodes(wf)

	if done.Status != NodeCompleted || done.Result != "kept-artifact" || done.RetryCount != 2 || done.IterationCount != 1 {
		t.Fatalf("completed node changed: status=%s result=%q retry=%d iter=%d", done.Status, done.Result, done.RetryCount, done.IterationCount)
	}
	if done.StartedAt == nil || !done.StartedAt.Equal(started) || done.CompletedAt == nil || !done.CompletedAt.Equal(finished) {
		t.Fatal("completed timestamps were rewritten")
	}
	if len(done.WrittenOps["a.txt"]) != 1 || done.WrittenOps["a.txt"][0] != "write" {
		t.Fatalf("completed artifacts changed: %+v", done.WrittenOps)
	}
	if skip.Result != "partial" {
		t.Fatalf("unfinished result was cleared: %q", skip.Result)
	}
	for _, id := range []string{"skip", "fail", "run", "review", "ready", "pend"} {
		n, _ := wf.GetNode(id)
		if n.Status != NodePending {
			t.Errorf("%s status=%s, want pending", id, n.Status)
		}
		if n.Error != "" || n.RetryCount != 0 || n.IterationCount != 0 || n.StartedAt != nil || n.CompletedAt != nil {
			t.Errorf("%s not cleared: error=%q retry=%d iter=%d started=%v completed=%v",
				id, n.Error, n.RetryCount, n.IterationCount, n.StartedAt, n.CompletedAt)
		}
	}
}

func TestResumeTerminatedPreservesCompletedAndFinishes(t *testing.T) {
	repo := NewRepository(nil, nil)
	release := make(chan struct{})
	entered := make(chan struct{})
	exec := &resumeExecutor{blockID: "n2", entered: entered, release: release}
	t.Cleanup(func() { closeOnce(release) })

	m := NewManager(repo, nil, nil, nil, EngineConfig{ScheduleInterval: 5 * time.Millisecond, MaxParallel: 2}, nil, nil)
	m.executor = exec

	started := time.Date(2026, 4, 2, 8, 0, 0, 0, time.UTC)
	finished := started.Add(time.Minute)
	wf := NewWorkflow("wf-resume", "keep finished work", []*DAGNode{
		{ID: "n1", Name: "done"},
		{ID: "n2", Name: "next", Dependencies: []string{"n1"}},
		{ID: "n3", Name: "later", Dependencies: []string{"n2"}},
		{ID: "n4", Name: "failed-later", Dependencies: []string{"n2"}},
		{ID: "n5", Name: "reviewing-later", Dependencies: []string{"n2"}},
		{ID: "n6", Name: "ready-later", Dependencies: []string{"n2"}},
		{ID: "n7", Name: "running-later", Dependencies: []string{"n2"}},
	})
	n1, _ := wf.GetNode("n1")
	n1.Status = NodeCompleted
	n1.Result = "kept-artifact"
	n1.RetryCount = 2
	n1.IterationCount = 1
	n1.StartedAt = &started
	n1.CompletedAt = &finished
	n1.WrittenOps = map[string][]string{"a.txt": {"write"}}

	n2, _ := wf.GetNode("n2")
	n2.Status = NodeSkipped
	n2.Error = "workflow terminated"
	n2.RetryCount = 3
	n2.IterationCount = 4
	n2.StartedAt = &started
	n2.CompletedAt = &finished

	for _, spec := range []struct {
		id     string
		status NodeStatus
	}{
		{"n3", NodeSkipped},
		{"n4", NodeFailed},
		{"n5", NodeReviewing},
		{"n6", NodeReady},
		{"n7", NodeRunning},
	} {
		n, _ := wf.GetNode(spec.id)
		n.Status = spec.status
		n.Error = "workflow terminated"
		n.Result = "stale-" + spec.id
		n.RetryCount = 5
		n.IterationCount = 6
		n.StartedAt = &started
		n.CompletedAt = &finished
	}
	wf.Status = WorkflowTerminated
	wf.Error = "workflow terminated"
	wf.AnalyzeMessage = "still analyzing"
	doneAt := finished
	wf.FinishedAt = &doneAt
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	if err := m.Resume(wf.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("resumed scheduler did not execute the unfinished node")
	}

	snap, err := repo.Get(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Status != WorkflowRunning {
		t.Fatalf("status=%s, want running before unfinished work completes", snap.Status)
	}
	if snap.Error != "" || snap.FinishedAt != nil || snap.AnalyzeMessage != "" {
		t.Fatalf("workflow error fields not cleared: error=%q finished=%v analyze=%q", snap.Error, snap.FinishedAt, snap.AnalyzeMessage)
	}
	got1, _ := snap.GetNode("n1")
	if got1.Status != NodeCompleted || got1.Result != "kept-artifact" || got1.RetryCount != 2 || got1.IterationCount != 1 {
		t.Fatalf("completed node was rewritten: %+v", got1)
	}
	if got1.StartedAt == nil || !got1.StartedAt.Equal(started) || got1.CompletedAt == nil || !got1.CompletedAt.Equal(finished) {
		t.Fatal("completed timestamps changed while resuming")
	}
	if len(got1.WrittenOps["a.txt"]) != 1 {
		t.Fatalf("completed artifacts changed: %+v", got1.WrittenOps)
	}
	for _, id := range []string{"n3", "n4", "n5", "n6", "n7"} {
		n, ok := snap.GetNode(id)
		if !ok {
			t.Fatalf("missing %s", id)
		}
		if n.Status != NodePending {
			t.Errorf("%s status=%s, want pending while its dependency is still running", id, n.Status)
		}
		if n.Error != "" || n.RetryCount != 0 || n.IterationCount != 0 || n.StartedAt != nil || n.CompletedAt != nil {
			t.Errorf("%s not reset: error=%q retry=%d iter=%d started=%v completed=%v",
				id, n.Error, n.RetryCount, n.IterationCount, n.StartedAt, n.CompletedAt)
		}
		if n.Result != "stale-"+id {
			t.Errorf("%s result=%q, want the previous result preserved until it runs", id, n.Result)
		}
	}

	closeOnce(release)
	final := waitWorkflowStatus(t, repo, wf.ID, WorkflowCompleted)
	final1, _ := final.GetNode("n1")
	if final1.Result != "kept-artifact" || final1.Status != NodeCompleted {
		t.Fatalf("completed node changed after resume finished: status=%s result=%q", final1.Status, final1.Result)
	}
	for _, id := range []string{"n2", "n3", "n4", "n5", "n6", "n7"} {
		n, _ := final.GetNode(id)
		if n.Status != NodeCompleted {
			t.Errorf("%s status=%s, want completed", id, n.Status)
		}
		if n.Result != "ran:"+id {
			t.Errorf("%s result=%q, want ran:%s", id, n.Result, id)
		}
	}
	called := map[string]int{}
	for _, id := range exec.calls() {
		called[id]++
	}
	if _, ok := called["n1"]; ok {
		t.Fatalf("completed node was executed again: %v", exec.calls())
	}
	for _, id := range []string{"n2", "n3", "n4", "n5", "n6", "n7"} {
		if called[id] != 1 {
			t.Errorf("%s executed %d times, want 1; calls=%v", id, called[id], exec.calls())
		}
	}

	if err := m.Resume(wf.ID); errs.GetCode(err) != 409 {
		t.Fatalf("resume after completion code=%d err=%v", errs.GetCode(err), err)
	}
}

func TestResumeConflictAndNotFound(t *testing.T) {
	repo := NewRepository(nil, nil)
	exec := &resumeExecutor{}
	m := NewManager(repo, nil, nil, nil, EngineConfig{}, nil, nil)
	m.executor = exec

	if err := m.Resume("missing"); errs.GetCode(err) != 404 {
		t.Fatalf("missing code=%d err=%v", errs.GetCode(err), err)
	}

	running := NewWorkflow("wf-run", "work", []*DAGNode{{ID: "n1", Name: "n"}})
	running.Status = WorkflowRunning
	n, _ := running.GetNode("n1")
	n.Status = NodeRunning
	n.Error = "in progress"
	if err := repo.Save(running); err != nil {
		t.Fatal(err)
	}
	if err := m.Resume(running.ID); errs.GetCode(err) != 409 {
		t.Fatalf("running code=%d err=%v", errs.GetCode(err), err)
	}
	got, err := repo.Get(running.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != WorkflowRunning {
		t.Fatalf("running workflow rewritten to %s", got.Status)
	}
	gotN, _ := got.GetNode("n1")
	if gotN.Status != NodeRunning || gotN.Error != "in progress" {
		t.Fatalf("running node changed: status=%s error=%q", gotN.Status, gotN.Error)
	}

	analyzing := NewWorkflow("wf-an", "work", []*DAGNode{{ID: "n1", Name: "n"}})
	analyzing.Status = WorkflowAnalyzing
	if err := repo.Save(analyzing); err != nil {
		t.Fatal(err)
	}
	if err := m.Resume(analyzing.ID); errs.GetCode(err) != 409 {
		t.Fatalf("analyzing code=%d err=%v", errs.GetCode(err), err)
	}

	done := NewWorkflow("wf-done", "work", []*DAGNode{{ID: "n1", Name: "n"}})
	done.Status = WorkflowCompleted
	dn, _ := done.GetNode("n1")
	dn.Status = NodeCompleted
	dn.Result = "stay"
	if err := repo.Save(done); err != nil {
		t.Fatal(err)
	}
	if err := m.Resume(done.ID); errs.GetCode(err) != 409 {
		t.Fatalf("completed code=%d err=%v", errs.GetCode(err), err)
	}
	gotDone, _ := repo.Get(done.ID)
	if gotDone.Status != WorkflowCompleted {
		t.Fatalf("completed workflow rewritten to %s", gotDone.Status)
	}

	active := NewWorkflow("wf-active", "work", []*DAGNode{{ID: "n1", Name: "n"}})
	active.Status = WorkflowTerminated
	an, _ := active.GetNode("n1")
	an.Status = NodeSkipped
	an.Error = "workflow terminated"
	if err := repo.Save(active); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.running[active.ID] = &runningInstance{wf: active}
	m.mu.Unlock()
	if err := m.Resume(active.ID); errs.GetCode(err) != 409 {
		t.Fatalf("active scheduler code=%d err=%v", errs.GetCode(err), err)
	}
	gotActive, _ := repo.Get(active.ID)
	if gotActive.Status != WorkflowTerminated {
		t.Fatalf("active terminated workflow rewritten to %s", gotActive.Status)
	}
	if len(exec.calls()) != 0 {
		t.Fatalf("rejected resume executed nodes: %v", exec.calls())
	}
	m.mu.RLock()
	_, leakedRun := m.running[running.ID]
	_, leakedDone := m.running[done.ID]
	m.mu.RUnlock()
	if leakedRun || leakedDone {
		t.Fatal("rejected resume left a scheduler registered")
	}
}

func TestResumeAnalysisTerminatedWithoutNodes(t *testing.T) {
	repo := NewRepository(nil, nil)
	m := NewManager(repo, nil, nil, nil, EngineConfig{}, nil, nil)
	finished := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	wf := NewWorkflow("wf-analysis", "need a plan", nil)
	wf.Status = WorkflowTerminated
	wf.Error = "分析阶段被终止（需求分析未完成）"
	wf.FinishedAt = &finished
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}
	err := m.Resume(wf.ID)
	if err == nil {
		t.Fatal("expected an error when analysis produced no tasks")
	}
	if errs.GetCode(err) != 400 && errs.GetCode(err) != 409 {
		t.Fatalf("code=%d err=%v", errs.GetCode(err), err)
	}
	got, getErr := repo.Get(wf.ID)
	if getErr != nil {
		t.Fatal(getErr)
	}
	if got.Status != WorkflowTerminated || got.Error == "" || got.FinishedAt == nil {
		t.Fatalf("analysis-terminated workflow was rewritten: status=%s error=%q finished=%v", got.Status, got.Error, got.FinishedAt)
	}
	m.mu.RLock()
	_, running := m.running[wf.ID]
	m.mu.RUnlock()
	if running {
		t.Fatal("analysis resume registered a scheduler")
	}
}

func TestResumeConcurrentDoesNotDuplicateScheduler(t *testing.T) {
	repo := NewRepository(nil, nil)
	release := make(chan struct{})
	entered := make(chan struct{})
	exec := &resumeExecutor{blockID: "n1", entered: entered, release: release}
	t.Cleanup(func() { closeOnce(release) })
	m := NewManager(repo, nil, nil, nil, EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil)
	m.executor = exec

	wf := NewWorkflow("wf-race", "work", []*DAGNode{{ID: "n1", Name: "only"}})
	n, _ := wf.GetNode("n1")
	n.Status = NodeSkipped
	n.Error = "workflow terminated"
	wf.Status = WorkflowTerminated
	wf.Error = "workflow terminated"
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	const racers = 8
	var wg sync.WaitGroup
	errsOut := make([]error, racers)
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errsOut[i] = m.Resume(wf.ID)
		}(i)
	}
	close(start)
	wg.Wait()

	ok := 0
	conflict := 0
	for _, err := range errsOut {
		switch {
		case err == nil:
			ok++
		case errs.GetCode(err) == 409:
			conflict++
		default:
			t.Fatalf("unexpected resume error: %v", err)
		}
	}
	if ok != 1 || conflict != racers-1 {
		t.Fatalf("success=%d conflict=%d, want 1 and %d", ok, conflict, racers-1)
	}

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler did not start")
	}
	time.Sleep(150 * time.Millisecond)
	if got := len(exec.calls()); got != 1 {
		t.Fatalf("node executed %d times, want 1", got)
	}
	m.mu.RLock()
	nRunning := len(m.running)
	m.mu.RUnlock()
	if nRunning != 1 {
		t.Fatalf("running instances=%d, want 1", nRunning)
	}

	closeOnce(release)
	waitWorkflowStatus(t, repo, wf.ID, WorkflowCompleted)
}

func TestResumeFailedAndInterrupted(t *testing.T) {
	repo := NewRepository(nil, nil)
	exec := &resumeExecutor{}
	m := NewManager(repo, nil, nil, nil, EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil)
	m.executor = exec

	failed := NewWorkflow("wf-failed", "work", []*DAGNode{
		{ID: "n1", Name: "done"},
		{ID: "n2", Name: "bad", Dependencies: []string{"n1"}},
	})
	n1, _ := failed.GetNode("n1")
	n1.Status = NodeCompleted
	n1.Result = "keep"
	n2, _ := failed.GetNode("n2")
	n2.Status = NodeFailed
	n2.Error = "boom"
	n2.RetryCount = 2
	failed.Status = WorkflowFailed
	failed.Error = "node n2 failed"
	if err := repo.Save(failed); err != nil {
		t.Fatal(err)
	}
	if err := m.Resume(failed.ID); err != nil {
		t.Fatal(err)
	}
	got := waitWorkflowStatus(t, repo, failed.ID, WorkflowCompleted)
	got1, _ := got.GetNode("n1")
	if got1.Result != "keep" {
		t.Fatalf("failed-workflow completed node result=%q", got1.Result)
	}

	resumeAt := time.Now().Add(time.Hour)
	interrupted := NewWorkflow("wf-int", "work", []*DAGNode{{ID: "n1", Name: "wait"}})
	in, _ := interrupted.GetNode("n1")
	in.Status = NodePending
	in.Error = "quota"
	in.RetryCount = 4
	interrupted.Status = WorkflowInterrupted
	interrupted.QuotaResumeAt = &resumeAt
	if err := repo.Save(interrupted); err != nil {
		t.Fatal(err)
	}
	if err := m.Resume(interrupted.ID); err != nil {
		t.Fatal(err)
	}
	final := waitWorkflowStatus(t, repo, interrupted.ID, WorkflowCompleted)
	if final.QuotaResumeAt != nil {
		t.Fatal("explicit resume left the quota pause in place")
	}
	calls := exec.calls()
	seenN1, seenN2 := 0, 0
	for _, id := range calls {
		switch id {
		case "n1":
			seenN1++
		case "n2":
			seenN2++
		}
	}
	// n2 is the failed workflow's unfinished node. n1 is executed only by the
	// interrupted workflow; the failed workflow's completed n1 must not run.
	if seenN2 != 1 || seenN1 != 1 {
		t.Fatalf("executions n1=%d n2=%d, want 1 and 1; calls=%v", seenN1, seenN2, calls)
	}
}
