package workflow

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/kasuganosora/thinkbot/llm"
	"github.com/kasuganosora/thinkbot/subagent"
)

func TestValidateCriteriaVerdicts_TableDriven(t *testing.T) {
	baseWF := func() (*Workflow, *DAGNode) {
		n1 := &DAGNode{ID: "n1", Status: NodeCompleted, Outcome: OutcomeOK, Result: "implemented feature"}
		nNoop := &DAGNode{ID: "n_noop", Status: NodeCompleted, Outcome: OutcomeNoop, Result: "nothing to do"}
		nSkip := &DAGNode{ID: "n_skip", Status: NodeSkipped}
		nRev := &DAGNode{ID: "n2", Status: NodeReviewing, Outcome: OutcomeOK, Dependencies: []string{"n1"}}
		wf := &Workflow{
			ID:       "wf-crit",
			GoalMode: true,
			Nodes:    []*DAGNode{n1, nNoop, nSkip, nRev},
			AcceptanceCriteria: []AcceptanceCriterion{
				{ID: "r1", Text: "Feature implemented"},
				{ID: "r2", Text: "Tests pass"},
			},
		}
		wf.RebuildIndex()
		return wf, nRev
	}

	tests := []struct {
		name               string
		product            string
		currentOutcome     NodeOutcome
		verdicts           []CriterionVerdict
		wantValid          bool
		wantOnlyGap        bool
		wantMissingCount   int
		wantUnmetCount     int
		wantInvalidEvCount int
	}{
		{
			name:    "full coverage with real completed upstream and self evidence",
			product: "all tests passed",
			verdicts: []CriterionVerdict{
				{ID: "r1", Status: "satisfied", Evidence: []string{"n1"}},
				{ID: "r2", Status: "satisfied", Evidence: []string{"n2"}},
			},
			wantValid: true,
		},
		{
			name:    "missing r2 coverage triggers citation/coverage gap only",
			product: "all tests passed",
			verdicts: []CriterionVerdict{
				{ID: "r1", Status: "satisfied", Evidence: []string{"n1"}},
			},
			wantValid:        false,
			wantOnlyGap:      true,
			wantMissingCount: 1,
		},
		{
			name:    "fabricated node n99 fails invalid evidence",
			product: "all tests passed",
			verdicts: []CriterionVerdict{
				{ID: "r1", Status: "satisfied", Evidence: []string{"n1"}},
				{ID: "r2", Status: "satisfied", Evidence: []string{"n99"}},
			},
			wantValid:          false,
			wantOnlyGap:        true,
			wantInvalidEvCount: 1,
		},
		{
			name:    "citing noop and skipped nodes fails invalid evidence",
			product: "all tests passed",
			verdicts: []CriterionVerdict{
				{ID: "r1", Status: "satisfied", Evidence: []string{"n_noop"}},
				{ID: "r2", Status: "satisfied", Evidence: []string{"n_skip"}},
			},
			wantValid:          false,
			wantOnlyGap:        true,
			wantInvalidEvCount: 2,
		},
		{
			name:    "unmet criterion is NOT a citation gap and forces rollback",
			product: "tests failed",
			verdicts: []CriterionVerdict{
				{ID: "r1", Status: "satisfied", Evidence: []string{"n1"}},
				{ID: "r2", Status: "unmet", Note: "TestFoo failed"},
			},
			wantValid:      false,
			wantOnlyGap:    false,
			wantUnmetCount: 1,
		},
		{
			name:           "self citation rejected when current node outcome is noop",
			product:        "skipped verification",
			currentOutcome: OutcomeNoop,
			verdicts: []CriterionVerdict{
				{ID: "r1", Status: "satisfied", Evidence: []string{"n1"}},
				{ID: "r2", Status: "satisfied", Evidence: []string{"n2"}},
			},
			wantValid:          false,
			wantOnlyGap:        true,
			wantInvalidEvCount: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wf, cur := baseWF()
			if tc.currentOutcome != "" {
				cur.Outcome = tc.currentOutcome
			}
			got := validateCriteriaVerdicts(wf, cur, tc.product, tc.verdicts)
			if got.Valid != tc.wantValid {
				t.Fatalf("Valid=%v, want %v (missing=%v unmet=%v invalid=%v)",
					got.Valid, tc.wantValid, got.MissingCoverage, got.UnmetCriteria, got.InvalidEvidence)
			}
			if got.OnlyCitationOrCoverageGap() != tc.wantOnlyGap {
				t.Fatalf("OnlyCitationOrCoverageGap=%v, want %v", got.OnlyCitationOrCoverageGap(), tc.wantOnlyGap)
			}
			if len(got.MissingCoverage) != tc.wantMissingCount {
				t.Fatalf("MissingCoverage=%v, want len %d", got.MissingCoverage, tc.wantMissingCount)
			}
			if len(got.UnmetCriteria) != tc.wantUnmetCount {
				t.Fatalf("UnmetCriteria=%v, want len %d", got.UnmetCriteria, tc.wantUnmetCount)
			}
			if len(got.InvalidEvidence) != tc.wantInvalidEvCount {
				t.Fatalf("InvalidEvidence=%v, want len %d", got.InvalidEvidence, tc.wantInvalidEvCount)
			}
		})
	}
}

type verdictFallbackProvider struct {
	mu      sync.Mutex
	calls   int
	prompts []string
}

func (p *verdictFallbackProvider) Name() string { return "mock" }

func (p *verdictFallbackProvider) DoGenerate(_ context.Context, _ llm.GenerateParams) (*llm.GenerateResult, error) {
	return &llm.GenerateResult{Text: "ok"}, nil
}

func (p *verdictFallbackProvider) DoStream(_ context.Context, params llm.GenerateParams) (*llm.StreamResult, error) {
	var sb strings.Builder
	sb.WriteString(params.System)
	for _, m := range params.Messages {
		for _, part := range m.Content {
			switch tp := part.(type) {
			case llm.TextPart:
				sb.WriteString("\n" + tp.Text)
			case *llm.TextPart:
				sb.WriteString("\n" + tp.Text)
			}
		}
	}

	p.mu.Lock()
	p.calls++
	call := p.calls
	p.prompts = append(p.prompts, sb.String())
	p.mu.Unlock()

	ch := make(chan llm.StreamPart, 2)
	if call == 1 {
		// Primary review omits trailing JSON line, triggering reviewVerdictOnly fallback.
		ch <- &llm.TextDeltaPart{Text: "I inspected n1 and ran all tests. Everything builds cleanly and satisfies both r1 and r2."}
	} else {
		// reviewVerdictOnly receives the criteria checklist and returns JSON with criteria in one pass.
		ch <- &llm.TextDeltaPart{Text: `{"passed":true,"criteria":[{"id":"r1","status":"satisfied","evidence":["n1"]},{"id":"r2","status":"satisfied","evidence":["n2"]}],"notes":""}`}
	}
	ch <- &llm.FinishPart{FinishReason: llm.FinishReasonStop}
	close(ch)
	return &llm.StreamResult{Stream: ch}, nil
}

func TestExecutor_ReviewVerdictOnlyPreservesCriteria(t *testing.T) {
	prov := &verdictFallbackProvider{}
	saMgr := subagent.NewSubAgentManager(prov, "mock-model")
	exec := NewExecutor(saMgr, nil, zap.NewNop().Sugar())

	ctx := withReviewCriteria(context.Background(), reviewCriteriaContext{
		Criteria: []AcceptanceCriterion{
			{ID: "r1", Text: "Build passes"},
			{ID: "r2", Text: "Tests pass"},
		},
		EligibleNodeIDs: []string{"n1", "n2"},
	})

	res, err := exec.Review(ctx, &DAGNode{ID: "n2", Name: "Final Acceptance", Task: "Verify all"}, "build and tests passed")
	if err != nil {
		t.Fatalf("Review failed: %v", err)
	}
	if !res.Passed || res.Source != ReviewSourceJSON {
		t.Fatalf("expected passed JSON verdict via reviewVerdictOnly, got %+v", res)
	}
	if len(res.Criteria) != 2 || res.Criteria[0].ID != "r1" || res.Criteria[1].ID != "r2" {
		t.Fatalf("expected 2 criteria verdicts extracted from reviewVerdictOnly, got %+v", res.Criteria)
	}

	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.prompts) != 2 {
		t.Fatalf("expected 2 calls (primary + verdictOnly), got %d", len(prov.prompts))
	}
	if !strings.Contains(prov.prompts[1], "r1: Build passes") || !strings.Contains(prov.prompts[1], `"criteria"`) {
		t.Fatalf("expected reviewVerdictOnly prompt to carry criteria checklist, got:\n%s", prov.prompts[1])
	}
}

type criteriaGateMockExecutor struct {
	mu           sync.Mutex
	execCounts   map[string]int
	fbCounts     map[string]int
	reviewCalls  int
	reviewFn     func(ctx context.Context, call int, node *DAGNode, product string) *ReviewResult
	seenFeedback []string
}

func (m *criteriaGateMockExecutor) Execute(_ context.Context, node *DAGNode) (string, error) {
	m.mu.Lock()
	m.execCounts[node.ID]++
	m.mu.Unlock()
	return "output of " + node.ID, nil
}

func (m *criteriaGateMockExecutor) ExecuteWithFeedback(_ context.Context, node *DAGNode, _, feedback string) (string, error) {
	m.mu.Lock()
	m.fbCounts[node.ID]++
	m.seenFeedback = append(m.seenFeedback, node.ID+":"+feedback)
	m.mu.Unlock()
	return "revised output of " + node.ID, nil
}

func (m *criteriaGateMockExecutor) Review(ctx context.Context, node *DAGNode, product string) (*ReviewResult, error) {
	m.mu.Lock()
	m.reviewCalls++
	call := m.reviewCalls
	m.mu.Unlock()
	return m.reviewFn(ctx, call, node, product), nil
}

func TestScheduler_CriteriaLightweightCorrectionDoesNotRerunWorkNode(t *testing.T) {
	log := zap.NewNop().Sugar()
	repo := NewRepository(nil, log)
	exec := &criteriaGateMockExecutor{
		execCounts: make(map[string]int),
		fbCounts:   make(map[string]int),
	}
	var sawCorrectionHint atomic.Bool
	exec.reviewFn = func(ctx context.Context, call int, _ *DAGNode, _ string) *ReviewResult {
		rc, ok := reviewCriteriaFromContext(ctx)
		if !ok {
			t.Errorf("expected reviewCriteriaContext injected on GoalMode sink review node")
		}
		if call == 1 {
			// Missing r2 citation -> should trigger lightweight correction, NOT work-node re-exec.
			return &ReviewResult{
				Passed: true,
				Criteria: []CriterionVerdict{
					{ID: "r1", Status: "satisfied", Evidence: []string{"n1"}},
				},
			}
		}
		if strings.TrimSpace(rc.CorrectionHint) != "" {
			sawCorrectionHint.Store(true)
		}
		return &ReviewResult{
			Passed: true,
			Criteria: []CriterionVerdict{
				{ID: "r1", Status: "satisfied", Evidence: []string{"n1"}},
				{ID: "r2", Status: "satisfied", Evidence: []string{"n2"}},
			},
		}
	}

	wf := NewWorkflow("wf-crit-corr", "Build and test", []*DAGNode{
		{ID: "n1", Name: "Build", Task: "Build code"},
		{ID: "n2", Name: "Accept", Task: "Verify", Dependencies: []string{"n1"}, Review: true, Feedback: []string{"n1"}, MaxIterations: 1},
	})
	wf.GoalMode = true
	wf.AcceptanceCriteria = []AcceptanceCriterion{
		{ID: "r1", Text: "Code compiles"},
		{ID: "r2", Text: "Tests pass"},
	}
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	sched := NewScheduler(wf, exec, repo, SchedulerConfig{MaxParallel: 2}, EngineConfig{ScheduleInterval: 10 * time.Millisecond}, nil, log, nil, nil, nil)
	if st := sched.Run(context.Background()); st != WorkflowCompleted {
		t.Fatalf("status=%s, want completed", st)
	}
	if !sawCorrectionHint.Load() {
		t.Fatalf("expected second review call to receive CorrectionHint")
	}
	if exec.execCounts["n1"] != 1 || exec.fbCounts["n1"] != 0 {
		t.Fatalf("work node n1 must NOT be re-executed during citation correction: exec=%d fb=%d",
			exec.execCounts["n1"], exec.fbCounts["n1"])
	}
	if exec.reviewCalls != 2 {
		t.Fatalf("expected 2 review calls (1 initial + 1 correction), got %d", exec.reviewCalls)
	}

	// Verify StatusResult exposes AcceptanceCriteria and CriteriaVerdicts.
	mgr := NewManager(repo, nil, nil, nil, EngineConfig{}, log, nil)
	defer mgr.Close()
	st, err := mgr.GetStatus(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.AcceptanceCriteria) != 2 || len(st.CriteriaVerdicts) != 2 {
		t.Fatalf("expected criteria exposed on StatusResult, got ac=%+v cv=%+v", st.AcceptanceCriteria, st.CriteriaVerdicts)
	}
}

func TestScheduler_CriteriaUnmetForcesGoalModeRollback(t *testing.T) {
	log := zap.NewNop().Sugar()
	repo := NewRepository(nil, log)
	exec := &criteriaGateMockExecutor{
		execCounts: make(map[string]int),
		fbCounts:   make(map[string]int),
	}
	exec.reviewFn = func(ctx context.Context, call int, _ *DAGNode, _ string) *ReviewResult {
		if rc, ok := reviewCriteriaFromContext(ctx); ok && strings.TrimSpace(rc.CorrectionHint) != "" {
			t.Errorf("unmet criterion must NOT trigger citation-correction retry")
		}
		if call == 1 {
			// Model erroneously returns passed=true while marking r2 unmet -> deterministic gate flips to false!
			return &ReviewResult{
				Passed: true,
				Criteria: []CriterionVerdict{
					{ID: "r1", Status: "satisfied", Evidence: []string{"n1"}},
					{ID: "r2", Status: "unmet", Note: "missing 404 test"},
				},
			}
		}
		// After GoalMode rollback & n1 fix, both criteria are satisfied.
		return &ReviewResult{
			Passed: true,
			Criteria: []CriterionVerdict{
				{ID: "r1", Status: "satisfied", Evidence: []string{"n1"}},
				{ID: "r2", Status: "satisfied", Evidence: []string{"n1", "n2"}},
			},
		}
	}

	wf := NewWorkflow("wf-crit-rollback", "Build API", []*DAGNode{
		{ID: "n1", Name: "Implement", Task: "Write handler"},
		{ID: "n2", Name: "Verify", Task: "Run tests", Dependencies: []string{"n1"}, Review: true, Feedback: []string{"n1"}, MaxIterations: 1},
	})
	wf.GoalMode = true
	wf.GoalMaxIterations = 3
	wf.AcceptanceCriteria = []AcceptanceCriterion{
		{ID: "r1", Text: "Handler returns 200"},
		{ID: "r2", Text: "Handler returns 404 for unknown ID"},
	}
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	sched := NewScheduler(wf, exec, repo, SchedulerConfig{MaxParallel: 2}, EngineConfig{ScheduleInterval: 10 * time.Millisecond}, nil, log, nil, nil, nil)
	if st := sched.Run(context.Background()); st != WorkflowCompleted {
		t.Fatalf("status=%s, want completed after GoalMode rollback", st)
	}
	if wf.GoalIteration != 1 {
		t.Fatalf("expected GoalIteration=1 after unmet-forced rollback, got %d", wf.GoalIteration)
	}
	if exec.execCounts["n1"] != 1 || exec.fbCounts["n1"] != 1 {
		t.Fatalf("expected n1 executed once initially and once via GoalMode rollback feedback: exec=%d fb=%d",
			exec.execCounts["n1"], exec.fbCounts["n1"])
	}
	foundR2Feedback := false
	for _, fb := range exec.seenFeedback {
		if strings.HasPrefix(fb, "n1:") && strings.Contains(fb, "r2") {
			foundR2Feedback = true
			break
		}
	}
	if !foundR2Feedback {
		t.Fatalf("expected n1 GoalMode rollback feedback to mention unmet criterion r2, got %v", exec.seenFeedback)
	}
}

func TestNormalizeAndMergeAcceptanceCriteria(t *testing.T) {
	got := normalizeAcceptanceCriteria([]any{
		" First requirement ",
		"",
		"first requirement", // duplicate case-insensitive
		map[string]any{"text": "Second requirement"},
	}, 1)
	if len(got) != 2 || got[0].ID != "r1" || got[1].ID != "r2" || got[1].Text != "Second requirement" {
		t.Fatalf("unexpected normalized criteria: %+v", got)
	}

	merged := mergeAcceptanceCriteria(got, []AcceptanceCriterion{
		{ID: "r3", Text: "Second requirement"}, // duplicate
		{ID: "r4", Text: "Third requirement"},
	})
	if len(merged) != 3 || merged[2].ID != "r3" || merged[2].Text != "Third requirement" {
		t.Fatalf("unexpected merged criteria: %+v", merged)
	}
}
