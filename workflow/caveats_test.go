package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/agent/outbound"
)

func TestComputeFinalStatus_CaveatsTable(t *testing.T) {
	tests := []struct {
		name           string
		setup          func() *Workflow
		wantStatus     WorkflowStatus
		wantCount      int
		wantSubstrings []string
	}{
		{
			name: "clean workflow produces no caveats",
			setup: func() *Workflow {
				wf := NewWorkflow("wf-clean", "req", []*DAGNode{{ID: "n1", Name: "ok"}})
				wf.Nodes[0].Status = NodeCompleted
				wf.Nodes[0].Outcome = OutcomeOK
				return wf
			},
			wantStatus: WorkflowCompleted,
			wantCount:  0,
		},
		{
			name: "plan partial only",
			setup: func() *Workflow {
				wf := NewWorkflow("wf-partial-plan", "req", []*DAGNode{{ID: "n1", Name: "ok"}})
				wf.PlanPartial = true
				wf.Nodes[0].Status = NodeCompleted
				return wf
			},
			wantStatus:     WorkflowCompleted,
			wantCount:      1,
			wantSubstrings: []string{"plan_partial:", "partially salvaged"},
		},
		{
			name: "degraded completed partial and noop nodes",
			setup: func() *Workflow {
				wf := NewWorkflow("wf-degraded", "req", []*DAGNode{
					{ID: "n1", Name: "migrate"},
					{ID: "n2", Name: "cleanup"},
				})
				wf.Nodes[0].Status = NodeCompleted
				wf.Nodes[0].Outcome = OutcomePartial
				wf.Nodes[0].OutcomeReason = "only 2 of 4 files updated"
				wf.Nodes[1].Status = NodeCompleted
				wf.Nodes[1].Outcome = OutcomeNoop
				return wf
			},
			wantStatus: WorkflowCompleted,
			wantCount:  2,
			wantSubstrings: []string{
				"degraded_node(n1(migrate)): completed with outcome=partial (only 2 of 4 files updated)",
				"degraded_node(n2(cleanup)): completed with outcome=noop",
			},
		},
		{
			name: "interrupted node only",
			setup: func() *Workflow {
				wf := NewWorkflow("wf-int", "req", []*DAGNode{{ID: "n1", Name: "worker"}})
				wf.Nodes[0].Status = NodeCompleted
				wf.Nodes[0].InterruptedRuns = 2
				return wf
			},
			wantStatus:     WorkflowCompleted,
			wantCount:      1,
			wantSubstrings: []string{"interrupted_node(n1(worker)): interrupted 2 time(s)"},
		},
		{
			name: "destructive and non-destructive write conflicts",
			setup: func() *Workflow {
				wf := NewWorkflow("wf-wc", "req", []*DAGNode{
					{ID: "n1", Name: "a"},
					{ID: "n2", Name: "b"},
				})
				wf.Nodes[0].Status = NodeCompleted
				wf.Nodes[1].Status = NodeCompleted
				wf.WriteConflicts = []WriteConflict{
					{Path: "z.go", NodeIDs: []string{"n2", "n1"}, Destructive: true},
					{Path: "a.go", NodeIDs: []string{"n1", "n2"}, Destructive: false},
				}
				return wf
			},
			wantStatus: WorkflowCompleted,
			wantCount:  2,
			wantSubstrings: []string{
				`write_conflict(non-destructive): path "a.go" modified concurrently by nodes [n1, n2]`,
				`write_conflict(destructive): path "z.go" modified concurrently by nodes [n1, n2]`,
			},
		},
		{
			name: "combined caveats across all four categories",
			setup: func() *Workflow {
				wf := NewWorkflow("wf-all", "req", []*DAGNode{
					{ID: "n1", Name: "step1"},
					{ID: "n2", Name: "step2"},
				})
				wf.PlanPartial = true
				wf.Nodes[0].Status = NodeCompleted
				wf.Nodes[0].Outcome = OutcomePartial
				wf.Nodes[0].OutcomeReason = "capped"
				wf.Nodes[0].InterruptedRuns = 1
				wf.Nodes[1].Status = NodeCompleted
				wf.WriteConflicts = []WriteConflict{
					{Path: "shared.txt", NodeIDs: []string{"n1", "n2"}, Destructive: true},
				}
				return wf
			},
			wantStatus: WorkflowCompleted,
			wantCount:  4,
			wantSubstrings: []string{
				"plan_partial:",
				"degraded_node(n1(step1))",
				"interrupted_node(n1(step1))",
				"write_conflict(destructive)",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wf := tt.setup()
			s := newMockScheduler(wf, &reconcileCaptureExecutor{})
			gotStatus := s.computeFinalStatus()
			if gotStatus != tt.wantStatus {
				t.Fatalf("status=%s, want %s", gotStatus, tt.wantStatus)
			}
			if len(wf.Caveats) != tt.wantCount {
				t.Fatalf("len(Caveats)=%d (%v), want %d", len(wf.Caveats), wf.Caveats, tt.wantCount)
			}
			joined := strings.Join(wf.Caveats, "\n")
			for _, sub := range tt.wantSubstrings {
				if !strings.Contains(joined, sub) {
					t.Errorf("missing expected caveat %q in:\n%s", sub, joined)
				}
			}
		})
	}
}

func TestCaveats_SurfacedInStatusResultEventAndClearedOnResume(t *testing.T) {
	repo := NewRepository(nil, nil)
	bus := &captureBus{}
	ec := EngineConfig{ScheduleInterval: 5 * time.Millisecond, MaxParallel: 1}
	exec := &reconcileCaptureExecutor{
		onExec: func(n *DAGNode) (string, error) { return "done", nil },
	}
	m := NewManager(repo, nil, nil, nil, ec, nil, bus)
	m.executor = exec

	wf := NewWorkflow("wf-cav-e2e", "req", []*DAGNode{{ID: "n1", Name: "worker", Task: "run"}})
	wf.PlanPartial = true
	wf.Nodes[0].InterruptedRuns = 1
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(wf); err != nil {
		t.Fatal(err)
	}

	m.runScheduler(context.Background(), wf, 1)

	st, err := m.GetStatus(wf.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != WorkflowCompleted {
		t.Fatalf("expected completed, got %s", st.Status)
	}
	if len(st.Caveats) != 2 {
		t.Fatalf("expected 2 caveats in StatusResult, got %v", st.Caveats)
	}

	// Verify EventWorkflowCompleted carries caveats payload.
	bus.mu.Lock()
	evs := append([]outbound.Event(nil), bus.events...)
	bus.mu.Unlock()
	foundEvent := false
	for _, ev := range evs {
		if ev.Type != outbound.EventWorkflowCompleted {
			continue
		}
		if raw, ok := ev.Data["caveats"]; ok {
			if list, ok := raw.([]string); ok && len(list) == 2 {
				foundEvent = true
			}
		}
	}
	if !foundEvent {
		t.Fatalf("expected EventWorkflowCompleted to include 2 caveats in payload")
	}

	// Verify Resume clears stale caveats before re-running.
	wf2 := NewWorkflow("wf-cav-resume", "req", []*DAGNode{{ID: "n1", Name: "worker", Task: "run"}})
	wf2.Status = WorkflowFailed
	wf2.Nodes[0].Status = NodeFailed
	wf2.Caveats = []string{"stale_caveat: from prior failed run"}
	if err := wf2.Compile(); err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(wf2); err != nil {
		t.Fatal(err)
	}
	if err := m.Resume(wf2.ID); err != nil {
		t.Fatal(err)
	}
	waitWorkflowStatus(t, repo, wf2.ID, WorkflowCompleted)
	st2, err := m.GetStatus(wf2.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range st2.Caveats {
		if strings.Contains(c, "stale_caveat") {
			t.Fatalf("stale caveat should have been cleared on Resume, got %v", st2.Caveats)
		}
	}
}
