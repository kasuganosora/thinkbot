package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/subagent"
)

const (
	// Closed <result> wrapping truncated JSON where leaf node n2 is cut off.
	closedResultTruncatedLeaf = `<result>{"nodes":[{"id":"n1","name":"first","task":"do first","dependencies":[],"review":false},{"id":"n2","name":"leaf","task":"cut off</result>`
	// Closed <result> wrapping truncated JSON where retained node n1 depends on missing/truncated node n2.
	closedResultBrokenDep = `<result>{"nodes":[{"id":"n1","name":"child","task":"use n2","dependencies":["n2"],"review":false},{"id":"n2","name":"parent","task":"cut off</result>`
	// Complete two-node DAG JSON.
	fullTwoNodeDAG = `<result>{"nodes":[{"id":"n1","name":"first","task":"do first","dependencies":[],"review":false},{"id":"n2","name":"second","task":"do second","dependencies":["n1"],"review":false}]}</result>`
)

func TestParseDAGSpec_MarksPartialOnClosedResultTruncation(t *testing.T) {
	spec, err := parseDAGSpec(closedResultTruncatedLeaf)
	if err != nil {
		t.Fatalf("parseDAGSpec unexpected err: %v", err)
	}
	if !spec.Partial {
		t.Fatal("expected spec.Partial=true for closed <result> with truncated leaf node")
	}
	if len(spec.Nodes) != 1 || spec.Nodes[0].ID != "n1" {
		t.Fatalf("expected 1 recovered node n1, got %+v", spec.Nodes)
	}

	fullSpec, err := parseDAGSpec(fullTwoNodeDAG)
	if err != nil {
		t.Fatalf("full parseDAGSpec err: %v", err)
	}
	if fullSpec.Partial {
		t.Fatal("complete DAG must not be marked Partial")
	}

	unclosedFence := "<result>```json\n" + `{"nodes":[{"id":"n1","name":"first","task":"do first","dependencies":[],"review":false}]}` + "</result>"
	fenceSpec, err := parseDAGSpec(unclosedFence)
	if err != nil {
		t.Fatalf("unclosed fence parseDAGSpec err: %v", err)
	}
	if fenceSpec.Partial || len(fenceSpec.Nodes) != 1 || fenceSpec.Nodes[0].ID != "n1" {
		t.Fatalf("unexpected unclosed fence spec: %+v", fenceSpec)
	}
}

func TestAnalyzePlan_RetriesPartialClosedResultAndRecoversFullPlan(t *testing.T) {
	prev := analyzerRetryWait
	analyzerRetryWait = func(int) time.Duration { return 0 }
	t.Cleanup(func() { analyzerRetryWait = prev })

	prov := &reasonRecordingProvider{
		responses: []string{closedResultTruncatedLeaf, fullTwoNodeDAG},
	}
	a := NewAnalyzer(subagent.NewSubAgentManager(prov, "test-model"), nil, EngineConfig{
		AnalyzerMaxTokens:    4096,
		AnalyzerStuckTimeout: 5 * time.Second,
	}, nil)

	res, err := a.AnalyzePlan(context.Background(), "split task", false)
	if err != nil {
		t.Fatalf("AnalyzePlan failed: %v", err)
	}
	if prov.calls != 2 {
		t.Fatalf("expected 2 attempts (retry after partial), got %d", prov.calls)
	}
	if res.Partial {
		t.Fatal("expected res.Partial=false after full plan returned on retry")
	}
	if len(res.Nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %d", len(res.Nodes))
	}
	if len(prov.allText) < 2 || !strings.Contains(prov.allText[1], "partial subset of nodes") {
		t.Fatalf("retry prompt should mention partial JSON recovery:\n%v", prov.allText)
	}
}

func TestAnalyzePlan_AcceptsPartialOnFinalAttemptAndSurfacesFlag(t *testing.T) {
	prev := analyzerRetryWait
	analyzerRetryWait = func(int) time.Duration { return 0 }
	t.Cleanup(func() { analyzerRetryWait = prev })

	prov := &reasonRecordingProvider{
		responses: []string{
			closedResultTruncatedLeaf,
			closedResultTruncatedLeaf,
			closedResultTruncatedLeaf,
			closedResultTruncatedLeaf,
			closedResultTruncatedLeaf,
		},
	}
	saMgr := subagent.NewSubAgentManager(prov, "test-model")
	ec := EngineConfig{
		AnalyzerMaxTokens:    4096,
		AnalyzerStuckTimeout: 5 * time.Second,
		ScheduleInterval:     5 * time.Millisecond,
		MaxParallel:          1,
	}
	a := NewAnalyzer(saMgr, nil, ec, nil)
	repo := NewRepository(nil, nil)
	exec := &reconcileCaptureExecutor{
		onExec: func(n *DAGNode) (string, error) { return "ok", nil },
	}
	m := NewManager(repo, a, nil, nil, ec, nil, nil)
	m.executor = exec

	sub, err := m.Submit(context.Background(), SubmitRequest{Requirement: "do work"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitWorkflowStatus(t, repo, sub.WorkflowID, WorkflowCompleted)

	if prov.calls != 5 {
		t.Fatalf("expected all 5 attempts before accepting partial plan, got %d", prov.calls)
	}
	wf, err := repo.Get(sub.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	if !wf.PlanPartial {
		t.Fatal("expected wf.PlanPartial=true when partial plan accepted on final attempt")
	}
	st, err := m.GetStatus(sub.WorkflowID)
	if err != nil {
		t.Fatal(err)
	}
	if !st.PlanPartial {
		t.Fatal("expected StatusResult.PlanPartial=true")
	}
}

func TestAnalyzePlan_PartialWithDanglingDependencyFailsValidation(t *testing.T) {
	prev := analyzerRetryWait
	analyzerRetryWait = func(int) time.Duration { return 0 }
	t.Cleanup(func() { analyzerRetryWait = prev })

	prov := &reasonRecordingProvider{
		responses: []string{
			closedResultBrokenDep,
			closedResultBrokenDep,
			closedResultBrokenDep,
			closedResultBrokenDep,
			closedResultBrokenDep,
		},
	}
	a := NewAnalyzer(subagent.NewSubAgentManager(prov, "test-model"), nil, EngineConfig{
		AnalyzerMaxTokens:    4096,
		AnalyzerStuckTimeout: 5 * time.Second,
	}, nil)

	if _, err := a.AnalyzePlan(context.Background(), "broken dep", false); err == nil {
		t.Fatal("expected ValidateDAG failure when retained node depends on dropped node")
	}
	if prov.calls != 5 {
		t.Fatalf("expected 5 attempts, got %d", prov.calls)
	}
}

func TestRefineNode_RejectsPartialClosedResult(t *testing.T) {
	prov := &staticTextProvider{text: closedResultTruncatedLeaf}
	a := NewAnalyzer(subagent.NewSubAgentManager(prov, "test-model"), nil, EngineConfig{
		AnalyzerMaxTokens:    4096,
		AnalyzerStuckTimeout: 5 * time.Second,
	}, nil)
	node := &DAGNode{ID: "n1", Name: "big", Task: "big task"}
	wf := &Workflow{Requirement: "req"}

	if _, err := a.RefineNode(context.Background(), wf, node, "split"); err == nil {
		t.Fatal("RefineNode must reject partially truncated subgraph")
	}
}
