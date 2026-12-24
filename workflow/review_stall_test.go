package workflow

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

func TestClampToolProfile(t *testing.T) {
	cases := []struct {
		name       string
		requested  ToolProfile
		maxAllowed ToolProfile
		want       ToolProfile
	}{
		{"empty_inherits_readonly", "", ProfileReadOnly, ProfileReadOnly},
		{"empty_inherits_edit", "", ProfileEdit, ProfileEdit},
		{"full_clamped_to_readonly", ProfileFull, ProfileReadOnly, ProfileReadOnly},
		{"edit_clamped_to_analysis", ProfileEdit, ProfileAnalysis, ProfileAnalysis},
		{"full_clamped_to_edit", ProfileFull, ProfileEdit, ProfileEdit},
		{"narrower_allowed_edit_to_readonly", ProfileReadOnly, ProfileEdit, ProfileReadOnly},
		{"narrower_allowed_full_to_analysis", ProfileAnalysis, ProfileFull, ProfileAnalysis},
		{"empty_max_allows_requested", ProfileEdit, "", ProfileEdit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clampToolProfile(tc.requested, tc.maxAllowed); got != tc.want {
				t.Fatalf("clampToolProfile(%q, %q) = %q, want %q", tc.requested, tc.maxAllowed, got, tc.want)
			}
		})
	}
}

type staticStreamProvider struct {
	text string
}

func (p *staticStreamProvider) Name() string { return "static" }

func (p *staticStreamProvider) DoGenerate(context.Context, llm.GenerateParams) (*llm.GenerateResult, error) {
	return &llm.GenerateResult{Text: p.text, FinishReason: llm.FinishReasonStop}, nil
}

func (p *staticStreamProvider) DoStream(context.Context, llm.GenerateParams) (*llm.StreamResult, error) {
	ch := make(chan llm.StreamPart, 2)
	ch <- &llm.TextDeltaPart{Text: p.text}
	ch <- &llm.FinishPart{FinishReason: llm.FinishReasonStop}
	close(ch)
	return &llm.StreamResult{Stream: ch}, nil
}

func TestRefineNode_ClampsProfileInheritsScopeAndRejectsNoop(t *testing.T) {
	t.Run("clamps_escalated_profile_and_inherits_scope", func(t *testing.T) {
		prov := &staticStreamProvider{
			text: `<result>{"nodes":[` +
				`{"id":"a","name":"part1","task":"inspect api/handler.go","dependencies":["__UP__"],"toolProfile":"full"},` +
				`{"id":"b","name":"part2","task":"inspect api/router.go","dependencies":["a"],"toolProfile":"readonly"}` +
				`]}</result>`,
		}
		saMgr := subagent.NewSubAgentManager(prov, "mock-model")
		defer saMgr.CloseAll()

		a := NewAnalyzer(saMgr, nil, EngineConfig{}, nil)
		failed := &DAGNode{
			ID:          "n1",
			Name:        "big review",
			Task:        "inspect whole api package",
			ToolProfile: ProfileEdit,
			WriteScope:  []string{"api/"},
		}
		wf := NewWorkflow("wf-refine", "req", []*DAGNode{failed})

		sub, err := a.RefineNode(context.Background(), wf, failed, "split into 2 files")
		if err != nil {
			t.Fatalf("RefineNode failed: %v", err)
		}
		if len(sub) != 2 {
			t.Fatalf("len(sub) = %d, want 2", len(sub))
		}
		if sub[0].ToolProfile != ProfileEdit {
			t.Errorf("sub[0].ToolProfile = %q, want edit (clamped from full)", sub[0].ToolProfile)
		}
		if sub[1].ToolProfile != ProfileReadOnly {
			t.Errorf("sub[1].ToolProfile = %q, want readonly (narrower profile preserved)", sub[1].ToolProfile)
		}
		if len(sub[0].WriteScope) != 1 || sub[0].WriteScope[0] != "api/" {
			t.Errorf("sub[0].WriteScope = %v, want [api/]", sub[0].WriteScope)
		}
	})

	t.Run("rejects_invalid_tool_profile", func(t *testing.T) {
		prov := &staticStreamProvider{
			text: `<result>{"nodes":[{"id":"a","name":"p1","task":"do part 1","dependencies":["__UP__"],"toolProfile":"radonly"},{"id":"b","name":"p2","task":"do part 2","dependencies":["a"]}]}</result>`,
		}
		saMgr := subagent.NewSubAgentManager(prov, "mock-model")
		defer saMgr.CloseAll()

		a := NewAnalyzer(saMgr, nil, EngineConfig{}, nil)
		failed := &DAGNode{ID: "n1", Task: "big task", ToolProfile: ProfileReadOnly}
		wf := NewWorkflow("wf-refine-bad", "req", []*DAGNode{failed})

		if _, err := a.RefineNode(context.Background(), wf, failed, "split"); err == nil {
			t.Fatal("expected error for invalid toolProfile in RefineNode")
		}
	})

	t.Run("rejects_unchanged_single_node_replacement", func(t *testing.T) {
		prov := &staticStreamProvider{
			text: `<result>{"nodes":[{"id":"a","name":"same","task":"Review the entire workflow package and fix every single error found in scheduler.go","dependencies":["__UP__"],"toolProfile":"edit"}]}</result>`,
		}
		saMgr := subagent.NewSubAgentManager(prov, "mock-model")
		defer saMgr.CloseAll()

		a := NewAnalyzer(saMgr, nil, EngineConfig{}, nil)
		failed := &DAGNode{
			ID:          "n1",
			Name:        "orig",
			Task:        "Review the entire workflow package and fix every single error found in scheduler.go",
			ToolProfile: ProfileEdit,
		}
		wf := NewWorkflow("wf-refine-noop", "req", []*DAGNode{failed})

		_, err := a.RefineNode(context.Background(), wf, failed, "try again")
		if err == nil || !strings.Contains(err.Error(), "unchanged single node") {
			t.Fatalf("expected unchanged single node rejection, got: %v", err)
		}
	})
}

type stallCaptureExecutor struct {
	mu             sync.Mutex
	feedbacks      []string
	reviewResults  []*ReviewResult
	revIdx         int
	execCalls      atomic.Int32
	execWithFbCall atomic.Int32
}

func (e *stallCaptureExecutor) Execute(_ context.Context, _ *DAGNode) (string, error) {
	e.execCalls.Add(1)
	return "v0", nil
}

func (e *stallCaptureExecutor) ExecuteWithFeedback(_ context.Context, _ *DAGNode, _, feedback string) (string, error) {
	e.execWithFbCall.Add(1)
	e.mu.Lock()
	e.feedbacks = append(e.feedbacks, feedback)
	e.mu.Unlock()
	return "revised", nil
}

func (e *stallCaptureExecutor) Review(_ context.Context, _ *DAGNode, _ string) (*ReviewResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.revIdx < len(e.reviewResults) {
		r := e.reviewResults[e.revIdx]
		e.revIdx++
		return r, nil
	}
	return &ReviewResult{Passed: true}, nil
}

func TestReviewLoop_StallNudgeThenEarlyStop(t *testing.T) {
	wf := NewWorkflow("wf-stall", "req", []*DAGNode{
		{ID: "n1", Name: "fix", Task: "fix handler", Review: true, MaxIterations: 5},
	})
	wf.RebuildIndex()

	repeated := "Unit tests in api/handler_test.go still fail with undefined symbol FooBar; please fix the compile error."
	exec := &stallCaptureExecutor{
		reviewResults: []*ReviewResult{
			{Passed: false, Feedback: repeated},
			{Passed: false, Feedback: repeated + " Check imports too."},
			{Passed: false, Feedback: repeated},
			{Passed: true}, // should never be reached because loop stops early on 3rd identical review
		},
	}
	s := newMockScheduler(wf, exec)

	node, _ := wf.GetNode("n1")
	_, err := s.reviewLoop(context.Background(), node, "v0")
	if !errors.Is(err, errReviewLoopStalled) {
		t.Fatalf("expected errReviewLoopStalled, got %v", err)
	}
	if exec.execWithFbCall.Load() != 2 {
		t.Fatalf("expected 2 ExecuteWithFeedback calls before early stop, got %d", exec.execWithFbCall.Load())
	}
	if strings.Contains(exec.feedbacks[0], "[Stall Warning]") {
		t.Errorf("first feedback should NOT include stall warning: %s", exec.feedbacks[0])
	}
	if !strings.Contains(exec.feedbacks[1], "[Stall Warning]") {
		t.Errorf("second (first repeated) feedback MUST include stall warning: %s", exec.feedbacks[1])
	}
	// Stored ReviewFeedback must stay clean without the injected nudge banner.
	if strings.Contains(node.ReviewFeedback, "[Stall Warning]") {
		t.Errorf("node.ReviewFeedback should stay clean, got: %s", node.ReviewFeedback)
	}
}

func TestReviewLoop_StallRoutesToGoalFeedbackWhenAvailable(t *testing.T) {
	wf := NewWorkflow("wf-stall-goal", "req", []*DAGNode{
		{ID: "work", Name: "work", Task: "write code"},
		{ID: "rev", Name: "rev", Task: "check code", Dependencies: []string{"work"}, Review: true, MaxIterations: 5, Feedback: []string{"work"}},
	})
	wf.GoalMode = true
	wf.GoalMaxIterations = 2
	wf.RebuildIndex()
	work, _ := wf.GetNode("work")
	work.Status = NodeCompleted

	same := "Integration test suite fails because endpoint /api/items returns 404 instead of 200."
	exec := &stallCaptureExecutor{
		reviewResults: []*ReviewResult{
			{Passed: false, Feedback: same},
			{Passed: false, Feedback: same},
			{Passed: false, Feedback: same},
		},
	}
	s := newMockScheduler(wf, exec)
	rev, _ := wf.GetNode("rev")
	_, err := s.reviewLoop(context.Background(), rev, "v0")
	if !errors.Is(err, errGoalFeedback) {
		t.Fatalf("expected errGoalFeedback on stall in GoalMode, got %v", err)
	}
	if wf.GoalIteration != 1 {
		t.Fatalf("expected GoalIteration=1, got %d", wf.GoalIteration)
	}
	if work.Status != NodePending || work.LoopFeedback == "" {
		t.Fatalf("work node should be reset to pending with LoopFeedback, got status=%s fb=%q", work.Status, work.LoopFeedback)
	}
}

func TestNodeTotalAttempts_PersistsAcrossResumesAndResetsOnExplicitRetry(t *testing.T) {
	repo := NewRepository(nil, nil)
	wf := NewWorkflow("wf-budget", "req", []*DAGNode{
		{ID: "flaky", Name: "flaky", Task: "fail repeatedly", MaxRetries: 1},
		{ID: "sibling", Name: "sibling", Task: "succeeds cleanly", ToolProfile: ProfileReadOnly},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	wf.Status = WorkflowFailed
	flaky, _ := wf.GetNode("flaky")
	flaky.Status = NodeFailed
	flaky.TotalAttempts = 3
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	var flakyCalls atomic.Int32
	var shouldSucceed atomic.Bool
	exec := &concurrencyTrackingExecutor{
		onExecute: func(_ context.Context, node *DAGNode) (string, error) {
			if node.ID == "flaky" {
				flakyCalls.Add(1)
				if shouldSucceed.Load() {
					return "recovered", nil
				}
				return "", errors.New("transient failure")
			}
			return "sibling-ok", nil
		},
	}

	ec := EngineConfig{
		ScheduleInterval:     5 * time.Millisecond,
		RetryInitial:         time.Millisecond,
		RetryMax:             2 * time.Millisecond,
		MaxTotalNodeAttempts: 4,
	}
	m := NewManager(repo, nil, nil, nil, ec, nil, nil)
	m.executor = exec

	// First Resume: flaky starts at TotalAttempts=3 -> attempt #4 runs and fails, retry sees 4 >= 4 and fast-fails.
	// Meanwhile sibling still completes normally!
	if err := m.Resume(wf.ID); err != nil {
		t.Fatalf("Resume #1: %v", err)
	}
	waitWorkflowStatus(t, repo, wf.ID, WorkflowFailed)

	after1, _ := repo.Get(wf.ID)
	after1.EnsureIndex()
	if after1.ResumeCount != 1 {
		t.Fatalf("ResumeCount = %d, want 1", after1.ResumeCount)
	}
	sib, _ := after1.GetNode("sibling")
	if sib.Status != NodeCompleted {
		t.Fatalf("sibling should complete unaffected by flaky node budget, got %s", sib.Status)
	}
	fl, _ := after1.GetNode("flaky")
	if fl.TotalAttempts != 4 {
		t.Fatalf("flaky.TotalAttempts = %d, want 4", fl.TotalAttempts)
	}
	if flakyCalls.Load() != 1 {
		t.Fatalf("flaky should only invoke LLM once before hitting cap 4, got %d", flakyCalls.Load())
	}

	// Second Resume: flaky is already at 4/4 -> fast-fails immediately with ZERO LLM calls.
	if err := m.Resume(wf.ID); err != nil {
		t.Fatalf("Resume #2: %v", err)
	}
	waitWorkflowStatus(t, repo, wf.ID, WorkflowFailed)
	if flakyCalls.Load() != 1 {
		t.Fatalf("flaky should NOT invoke LLM once attempt budget is exhausted, got %d", flakyCalls.Load())
	}

	// Explicit single-node ActionRetry resets TotalAttempts for flaky and lets it succeed.
	shouldSucceed.Store(true)
	if _, err := m.Control(context.Background(), wf.ID, ControlRequest{
		Action: ActionRetry,
		NodeID: "flaky",
	}); err != nil {
		t.Fatalf("Control ActionRetry: %v", err)
	}
	waitWorkflowStatus(t, repo, wf.ID, WorkflowCompleted)
	if flakyCalls.Load() != 2 {
		t.Fatalf("expected flaky to run after explicit ActionRetry reset, got %d calls", flakyCalls.Load())
	}
}

func TestComputeWorkflowCaveats_HighAttemptNode(t *testing.T) {
	wf := NewWorkflow("wf-cav", "req", []*DAGNode{
		{ID: "n1", Name: "retry-heavy"},
	})
	n1, _ := wf.GetNode("n1")
	n1.Status = NodeCompleted
	n1.TotalAttempts = 5

	caveats := computeWorkflowCaveats(wf)
	if len(caveats) != 1 || !strings.Contains(caveats[0], "high_attempt_node(n1(retry-heavy))") {
		t.Fatalf("unexpected caveats: %v", caveats)
	}
}
