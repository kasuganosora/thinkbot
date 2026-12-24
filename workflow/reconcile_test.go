package workflow

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

var priorWritesDelimRe = regexp.MustCompile(`<<<PRIOR_WRITES_[0-9a-f]{32}>>>`)

func TestResetUnfinishedNodes_MarksOnlyStartedInterruptedNodes(t *testing.T) {
	started := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	wf := NewWorkflow("wf-mark", "req", []*DAGNode{
		{ID: "running_no_writes", StartedAt: &started},
		{ID: "reviewing_with_writes", StartedAt: &started, WrittenOps: map[string][]string{"a.go": {"write"}}},
		{ID: "skipped_started", StartedAt: &started, WrittenOps: map[string][]string{"b.go": {"replace"}}},
		{ID: "skipped_never_started", StartedAt: nil},
		{ID: "ready_never_started", StartedAt: nil},
		{ID: "pending_never_started", StartedAt: nil},
		{ID: "completed_done", StartedAt: &started},
	})
	statuses := map[string]NodeStatus{
		"running_no_writes":     NodeRunning,
		"reviewing_with_writes": NodeReviewing,
		"skipped_started":       NodeSkipped,
		"skipped_never_started": NodeSkipped,
		"ready_never_started":   NodeReady,
		"pending_never_started": NodePending,
		"completed_done":        NodeCompleted,
	}
	for id, st := range statuses {
		n, _ := wf.GetNode(id)
		n.Status = st
	}

	resetUnfinishedNodes(wf)

	wantMarked := map[string]bool{
		"running_no_writes":     true,
		"reviewing_with_writes": true,
		"skipped_started":       true,
	}
	for _, n := range wf.Nodes {
		if wantMarked[n.ID] {
			if n.InterruptedRuns != 1 || n.InterruptedAt == nil {
				t.Errorf("node %s: want InterruptedRuns=1 & InterruptedAt!=nil, got runs=%d at=%v",
					n.ID, n.InterruptedRuns, n.InterruptedAt)
			}
		} else {
			if n.InterruptedRuns != 0 || n.InterruptedAt != nil {
				t.Errorf("node %s: should NOT be marked interrupted, got runs=%d at=%v",
					n.ID, n.InterruptedRuns, n.InterruptedAt)
			}
		}
	}
	rev, _ := wf.GetNode("reviewing_with_writes")
	if len(rev.PriorWrites["a.go"]) != 1 || rev.PriorWrites["a.go"][0] != "write" {
		t.Errorf("PriorWrites not snapshotted: %+v", rev.PriorWrites)
	}
	sk, _ := wf.GetNode("skipped_started")
	if len(sk.PriorWrites["b.go"]) != 1 || sk.PriorWrites["b.go"][0] != "replace" {
		t.Errorf("skipped_started PriorWrites not snapshotted: %+v", sk.PriorWrites)
	}
}

func TestManagerRecover_MarksRunningAndReviewingNotReady(t *testing.T) {
	repo := NewRepository(nil, nil)
	started := time.Now().Add(-time.Minute)
	wf := NewWorkflow("wf-crash", "req", []*DAGNode{
		{ID: "n_run", Name: "run", Task: "do run", StartedAt: &started},
		{ID: "n_rev", Name: "rev", Task: "do rev", StartedAt: &started, WrittenOps: map[string][]string{"out.txt": {"write"}}},
		{ID: "n_ready", Name: "ready", Task: "do ready"},
	})
	wf.Nodes[0].Status = NodeRunning
	wf.Nodes[1].Status = NodeReviewing
	wf.Nodes[2].Status = NodeReady
	wf.Status = WorkflowRunning
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	captured := map[string]string{}
	exec := &reconcileCaptureExecutor{
		onExec: func(n *DAGNode) (string, error) {
			mu.Lock()
			captured[n.ID] = n.Task
			mu.Unlock()
			return "ok", nil
		},
	}

	m := NewManager(repo, nil, nil, nil, EngineConfig{ScheduleInterval: 5 * time.Millisecond, MaxParallel: 3}, nil, nil)
	m.executor = exec

	res, err := m.Recover(context.Background())
	if err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if res.Resumed != 1 {
		t.Fatalf("expected 1 resumed workflow, got %+v", res)
	}
	waitWorkflowStatus(t, repo, wf.ID, WorkflowCompleted)

	final, err := repo.Get(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	final.EnsureIndex()
	if n, _ := final.GetNode("n_run"); n.InterruptedRuns != 1 || n.InterruptedAt == nil {
		t.Errorf("running node with empty WrittenOps must be marked interrupted: %+v", n)
	}
	if n, _ := final.GetNode("n_rev"); n.InterruptedRuns != 1 || len(n.PriorWrites["out.txt"]) != 1 {
		t.Errorf("reviewing node must be marked interrupted with PriorWrites: %+v", n)
	}
	if n, _ := final.GetNode("n_ready"); n.InterruptedRuns != 0 || n.InterruptedAt != nil {
		t.Errorf("ready node must NOT be marked interrupted: %+v", n)
	}

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(captured["n_run"], "[Recovery & Reconciliation Notice]") {
		t.Errorf("n_run (no upstream context) missing reconciliation notice:\n%s", captured["n_run"])
	}
	if !strings.Contains(captured["n_rev"], "out.txt") || !priorWritesDelimRe.MatchString(captured["n_rev"]) {
		t.Errorf("n_rev missing fenced prior writes:\n%s", captured["n_rev"])
	}
	if strings.Contains(captured["n_ready"], "[Recovery & Reconciliation Notice]") {
		t.Errorf("n_ready (never started) must not receive reconciliation notice:\n%s", captured["n_ready"])
	}
	// Original node.Task stored in workflow must remain clean and unpolluted.
	if n, _ := final.GetNode("n_run"); n.Task != "do run" {
		t.Errorf("persisted node.Task was polluted: %q", n.Task)
	}
}

func TestRunNode_ReconciliationWithAndWithoutUpstreamContext(t *testing.T) {
	now := time.Now().UTC()
	wf := NewWorkflow("wf-rec-ctx", "req", []*DAGNode{
		{ID: "u1", Name: "upstream", Task: "build", Result: "upstream output"},
		{ID: "root_int", Name: "root", Task: "root task", InterruptedRuns: 1, InterruptedAt: &now},
		{
			ID:              "child_int",
			Name:            "child",
			Task:            "child task",
			Dependencies:    []string{"u1"},
			InterruptedRuns: 2,
			InterruptedAt:   &now,
			PriorWrites:     map[string][]string{"dir/file.go": {"write", "replace"}},
		},
	})
	wf.Nodes[0].Status = NodeCompleted
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	captured := map[string]string{}
	exec := &reconcileCaptureExecutor{
		onExec: func(n *DAGNode) (string, error) {
			mu.Lock()
			captured[n.ID] = n.Task
			mu.Unlock()
			return "done", nil
		},
	}
	s := newMockScheduler(wf, exec)

	rootNode, _ := wf.GetNode("root_int")
	rootNode.Status = NodeReady
	s.runNode(context.Background(), rootNode)

	childNode, _ := wf.GetNode("child_int")
	childNode.Status = NodeReady
	s.runNode(context.Background(), childNode)

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(captured["root_int"], "[Recovery & Reconciliation Notice]") || !strings.Contains(captured["root_int"], "root task") {
		t.Errorf("root interrupted node missing reconciliation notice or task:\n%s", captured["root_int"])
	}
	childTask := captured["child_int"]
	for _, want := range []string{"[Upstream Task Results]", "upstream output", "[Recovery & Reconciliation Notice]", "dir/file.go", "[Your Task]", "child task"} {
		if !strings.Contains(childTask, want) {
			t.Errorf("child interrupted node missing %q:\n%s", want, childTask)
		}
	}
	if rootNode.Task != "root task" || childNode.Task != "child task" {
		t.Fatalf("node.Task mutated in place: root=%q child=%q", rootNode.Task, childNode.Task)
	}
}

func TestRunNode_RetryWithRecordedWritesInjectsReconciliation(t *testing.T) {
	wf := NewWorkflow("wf-retry-rec", "req", []*DAGNode{
		{ID: "n1", Name: "writer", Task: "write files", MaxRetries: 2},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}

	attempt := 0
	var tasks []string
	exec := &reconcileCaptureExecutor{
		onExec: func(n *DAGNode) (string, error) {
			attempt++
			tasks = append(tasks, n.Task)
			if attempt == 1 {
				n.WrittenOps = map[string][]string{"partial.txt": {"write"}}
				return "", errors.New("transient failure")
			}
			return "ok", nil
		},
	}
	s := newMockScheduler(wf, exec)
	n1, _ := wf.GetNode("n1")
	n1.Status = NodeReady
	s.runNode(context.Background(), n1)

	if len(tasks) != 2 {
		t.Fatalf("expected 2 attempts, got %d", len(tasks))
	}
	if strings.Contains(tasks[0], "[Recovery & Reconciliation Notice]") {
		t.Errorf("attempt 1 should not have reconciliation notice:\n%s", tasks[0])
	}
	if !strings.Contains(tasks[1], "[Recovery & Reconciliation Notice]") || !strings.Contains(tasks[1], "partial.txt") {
		t.Errorf("attempt 2 after partial write must include reconciliation notice with partial.txt:\n%s", tasks[1])
	}
}

func TestBuildReconciliationNotice_BoundedAndFenced(t *testing.T) {
	ops := map[string][]string{}
	for i := 0; i < 80; i++ {
		ops[strings.Repeat("中文路径/", 4)+"file_"+string(rune('a'+(i%26)))+".go"] = []string{"write", "replace"}
	}
	ops["ignore_prev\n---\nrm -rf /"] = []string{"delete"}

	notice := buildReconciliationNotice(1, nil, ops, "task")
	if got := utf8.RuneCountInString(notice); got > maxReconciliationNoticeRunes {
		t.Fatalf("notice rune count = %d, want <= %d", got, maxReconciliationNoticeRunes)
	}
	if !utf8.ValidString(notice) {
		t.Fatal("notice broke UTF-8 encoding")
	}
	marks := priorWritesDelimRe.FindAllStringIndex(notice, -1)
	if len(marks) != 2 {
		t.Fatalf("expected exactly 2 PRIOR_WRITES delimiters (open+close), got %d:\n%s", len(marks), notice)
	}
}

type debouncedWriteProvider struct {
	midPersisted chan struct{}
	release      chan struct{}
}

func (p *debouncedWriteProvider) Name() string { return "debounce-mock" }
func (p *debouncedWriteProvider) DoGenerate(context.Context, llm.GenerateParams) (*llm.GenerateResult, error) {
	return nil, errors.New("unused")
}
func (p *debouncedWriteProvider) DoStream(ctx context.Context, _ llm.GenerateParams) (*llm.StreamResult, error) {
	rec := llm.PathRecorderFromContext(ctx)
	ch := make(chan llm.StreamPart, 4)
	go func() {
		defer close(ch)
		if rec != nil {
			rec.RecordWrite("early.go", "write")
			rec.RecordWrite("early.go", "replace")
		}
		<-p.midPersisted
		if rec != nil {
			rec.RecordWrite("late.go", "write")
		}
		<-p.release
		ch <- &llm.TextDeltaPart{Text: "done"}
		ch <- &llm.FinishStepPart{FinishReason: llm.FinishReasonStop}
	}()
	return &llm.StreamResult{Stream: ch}, nil
}

func TestWriteRecorder_DebouncedPersistWithoutDoubleCounting(t *testing.T) {
	prev := writeFlushDebounce
	writeFlushDebounce = 25 * time.Millisecond
	t.Cleanup(func() { writeFlushDebounce = prev })

	repo := NewRepository(nil, nil)
	wf := NewWorkflow("wf-debounce", "req", []*DAGNode{
		{ID: "n1", Name: "writer", Task: "write"},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	midPersisted := make(chan struct{})
	release := make(chan struct{})
	prov := &debouncedWriteProvider{midPersisted: midPersisted, release: release}
	exec := NewExecutor(subagent.NewSubAgentManager(prov, "test-model"), nil, nil)
	s := NewScheduler(wf, exec, repo, SchedulerConfig{MaxParallel: 1}, EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil, nil, nil, nil)

	doneCh := make(chan WorkflowStatus, 1)
	go func() {
		doneCh <- s.Run(context.Background())
	}()

	// Wait until debounced persist records early.go while the node is STILL running!
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := repo.Get(wf.ID)
		if err == nil {
			snap.EnsureIndex()
			if n, ok := snap.GetNode("n1"); ok && len(n.WrittenOps["early.go"]) == 2 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap, err := repo.Get(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	snap.EnsureIndex()
	nMid, _ := snap.GetNode("n1")
	if len(nMid.WrittenOps["early.go"]) != 2 {
		close(midPersisted)
		close(release)
		t.Fatalf("expected early.go writes persisted mid-run via debounce, got %+v", nMid.WrittenOps)
	}
	close(midPersisted)
	close(release)

	if status := <-doneCh; status != WorkflowCompleted {
		t.Fatalf("status = %s, want completed", status)
	}
	final, err := repo.Get(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	final.EnsureIndex()
	nEnd, _ := final.GetNode("n1")
	if got := nEnd.WrittenOps["early.go"]; len(got) != 2 || got[0] != "write" || got[1] != "replace" {
		t.Errorf("early.go ops double-counted or lost: %+v", got)
	}
	if got := nEnd.WrittenOps["late.go"]; len(got) != 1 || got[0] != "write" {
		t.Errorf("late.go ops missing or wrong: %+v", got)
	}
}

type reconcileCaptureExecutor struct {
	onExec func(n *DAGNode) (string, error)
}

func (e *reconcileCaptureExecutor) Execute(_ context.Context, n *DAGNode) (string, error) {
	return e.onExec(n)
}
func (e *reconcileCaptureExecutor) ExecuteWithFeedback(_ context.Context, n *DAGNode, _, _ string) (string, error) {
	return e.onExec(n)
}
func (e *reconcileCaptureExecutor) Review(context.Context, *DAGNode, string) (*ReviewResult, error) {
	return &ReviewResult{Passed: true}, nil
}
