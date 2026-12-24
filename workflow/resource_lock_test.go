package workflow

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/config"
)

func TestNormalizeWriteScopes_EscapePathsCollapseToGlobal(t *testing.T) {
	cases := []struct {
		name         string
		in           []string
		wantGlobal   bool
		wantPrefixes []string
	}{
		{name: "empty", in: nil, wantGlobal: true},
		{name: "blank", in: []string{"  "}, wantGlobal: true},
		{name: "dot", in: []string{"."}, wantGlobal: true},
		{name: "dot_slash", in: []string{"./"}, wantGlobal: true},
		{name: "root_slash", in: []string{"/"}, wantGlobal: true},
		{name: "star", in: []string{"*"}, wantGlobal: true},
		{name: "parent_escape", in: []string{"../other"}, wantGlobal: true},
		{name: "windows_escape", in: []string{`..\other`}, wantGlobal: true},
		{name: "nested_parent_escape", in: []string{"a/../../b"}, wantGlobal: true},
		{name: "mixed_with_escape", in: []string{"api/", "../etc"}, wantGlobal: true},
		{name: "single_dir", in: []string{"./api/"}, wantGlobal: false, wantPrefixes: []string{"api"}},
		{name: "windows_sep", in: []string{`web\components\`}, wantGlobal: false, wantPrefixes: []string{"web/components"}},
		{name: "prune_redundant_child", in: []string{"api/v2", "api/", "web"}, wantGlobal: false, wantPrefixes: []string{"api", "web"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			global, prefixes := normalizeWriteScopes(tc.in)
			if global != tc.wantGlobal {
				t.Fatalf("normalizeWriteScopes(%v) global = %v, want %v (prefixes=%v)", tc.in, global, tc.wantGlobal, prefixes)
			}
			if !tc.wantGlobal {
				if len(prefixes) != len(tc.wantPrefixes) {
					t.Fatalf("prefixes = %v, want %v", prefixes, tc.wantPrefixes)
				}
				for i := range prefixes {
					if prefixes[i] != tc.wantPrefixes[i] {
						t.Fatalf("prefixes[%d] = %q, want %q", i, prefixes[i], tc.wantPrefixes[i])
					}
				}
			}
		})
	}
}

func TestClaimsConflict_Matrix(t *testing.T) {
	read := classifyNodeResources(&DAGNode{ID: "r", ToolProfile: ProfileReadOnly})
	analysis := classifyNodeResources(&DAGNode{ID: "a", ToolProfile: ProfileAnalysis})
	writeGlobal := classifyNodeResources(&DAGNode{ID: "wg", ToolProfile: ProfileEdit})
	writeDefault := classifyNodeResources(&DAGNode{ID: "wd"})
	writeAPI := classifyNodeResources(&DAGNode{ID: "wa", ToolProfile: ProfileEdit, WriteScope: []string{"api/"}})
	writeAPIV2 := classifyNodeResources(&DAGNode{ID: "wa2", ToolProfile: ProfileEdit, WriteScope: []string{"api/v2"}})
	writeWeb := classifyNodeResources(&DAGNode{ID: "ww", ToolProfile: ProfileEdit, WriteScope: []string{"web/"}})
	writeAPISibling := classifyNodeResources(&DAGNode{ID: "was", ToolProfile: ProfileEdit, WriteScope: []string{"api_v2/"}})
	readWithScope := classifyNodeResources(&DAGNode{ID: "rws", ToolProfile: ProfileReadOnly, WriteScope: []string{"docs/"}})

	if claimsConflict(read, analysis) {
		t.Error("readonly and analysis should not conflict")
	}
	if !claimsConflict(read, writeGlobal) || !claimsConflict(read, writeAPI) {
		t.Error("read must conflict with both global and scoped writes")
	}
	if !claimsConflict(writeGlobal, writeDefault) || !claimsConflict(writeGlobal, writeAPI) {
		t.Error("global write must conflict with any write")
	}
	if !claimsConflict(writeAPI, writeAPIV2) {
		t.Error("parent/child directory scopes must conflict")
	}
	if claimsConflict(writeAPI, writeWeb) {
		t.Error("disjoint directory scopes api/ and web/ must not conflict")
	}
	if claimsConflict(writeAPI, writeAPISibling) {
		t.Error("sibling directory prefix api/ vs api_v2/ must not conflict")
	}
	if !readWithScope.isWrite {
		t.Error("explicit WriteScope must classify node as write even if profile is readonly")
	}
}

type concurrencyTrackingExecutor struct {
	delay     time.Duration
	cur       atomic.Int32
	peak      atomic.Int32
	onExecute func(ctx context.Context, node *DAGNode) (string, error)
}

func (e *concurrencyTrackingExecutor) Execute(ctx context.Context, node *DAGNode) (string, error) {
	now := e.cur.Add(1)
	for {
		prev := e.peak.Load()
		if now <= prev || e.peak.CompareAndSwap(prev, now) {
			break
		}
	}
	defer e.cur.Add(-1)

	if e.onExecute != nil {
		return e.onExecute(ctx, node)
	}
	if e.delay > 0 {
		select {
		case <-time.After(e.delay):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return "ok:" + node.ID, nil
}

func (e *concurrencyTrackingExecutor) ExecuteWithFeedback(ctx context.Context, node *DAGNode, _, _ string) (string, error) {
	return e.Execute(ctx, node)
}

func (e *concurrencyTrackingExecutor) Review(context.Context, *DAGNode, string) (*ReviewResult, error) {
	return &ReviewResult{Passed: true}, nil
}

func TestScheduler_ReadOnlyNodesRunConcurrently(t *testing.T) {
	wf := NewWorkflow("wf-ro", "read parallel", []*DAGNode{
		{ID: "r1", Name: "r1", ToolProfile: ProfileReadOnly},
		{ID: "r2", Name: "r2", ToolProfile: ProfileAnalysis},
		{ID: "r3", Name: "r3", ToolProfile: ProfileReadOnly},
	})
	if err := wf.Compile(); err != nil {
		t.Fatalf("compile: %v", err)
	}

	exec := &concurrencyTrackingExecutor{delay: 50 * time.Millisecond}
	s := NewScheduler(wf, exec, nil, SchedulerConfig{MaxParallel: 3},
		EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil, nil, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if status := s.Run(ctx); status != WorkflowCompleted {
		t.Fatalf("status = %s, want completed", status)
	}
	if exec.peak.Load() < 2 {
		t.Fatalf("readonly/analysis peak concurrency = %d, want >= 2", exec.peak.Load())
	}
	if s.inFlight != 0 || s.resources.activeCount() != 0 {
		t.Fatalf("leaked slot/lock: inFlight=%d active=%d", s.inFlight, s.resources.activeCount())
	}
}

func TestScheduler_DefaultWriteNodesSerialized(t *testing.T) {
	wf := NewWorkflow("wf-wr", "write serial", []*DAGNode{
		{ID: "w1", Name: "w1", ToolProfile: ProfileEdit},
		{ID: "w2", Name: "w2", ToolProfile: ProfileFull},
		{ID: "w3", Name: "w3"}, // empty profile defaults to global write
	})
	if err := wf.Compile(); err != nil {
		t.Fatalf("compile: %v", err)
	}

	exec := &concurrencyTrackingExecutor{delay: 30 * time.Millisecond}
	s := NewScheduler(wf, exec, nil, SchedulerConfig{MaxParallel: 3},
		EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil, nil, nil, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if status := s.Run(ctx); status != WorkflowCompleted {
		t.Fatalf("status = %s, want completed", status)
	}
	if exec.peak.Load() != 1 {
		t.Fatalf("global write nodes peak concurrency = %d, want 1", exec.peak.Load())
	}
	if s.inFlight != 0 || s.resources.activeCount() != 0 {
		t.Fatalf("leaked slot/lock: inFlight=%d active=%d", s.inFlight, s.resources.activeCount())
	}
}

func TestScheduler_DisjointWriteScopesParallel_OverlappingAndEscapeSerial(t *testing.T) {
	t.Run("disjoint_parallel", func(t *testing.T) {
		wf := NewWorkflow("wf-disjoint", "disjoint writes", []*DAGNode{
			{ID: "w1", ToolProfile: ProfileEdit, WriteScope: []string{"api/"}},
			{ID: "w2", ToolProfile: ProfileEdit, WriteScope: []string{"web/"}},
		})
		if err := wf.Compile(); err != nil {
			t.Fatal(err)
		}
		exec := &concurrencyTrackingExecutor{delay: 50 * time.Millisecond}
		s := NewScheduler(wf, exec, nil, SchedulerConfig{MaxParallel: 3},
			EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil, nil, nil, nil)

		if status := s.Run(context.Background()); status != WorkflowCompleted {
			t.Fatalf("status = %s, want completed", status)
		}
		if exec.peak.Load() < 2 {
			t.Fatalf("disjoint write scopes peak concurrency = %d, want >= 2", exec.peak.Load())
		}
	})

	t.Run("overlapping_serial", func(t *testing.T) {
		wf := NewWorkflow("wf-overlap", "overlapping writes", []*DAGNode{
			{ID: "w1", ToolProfile: ProfileEdit, WriteScope: []string{"api"}},
			{ID: "w2", ToolProfile: ProfileEdit, WriteScope: []string{"api/v2"}},
		})
		if err := wf.Compile(); err != nil {
			t.Fatal(err)
		}
		exec := &concurrencyTrackingExecutor{delay: 30 * time.Millisecond}
		s := NewScheduler(wf, exec, nil, SchedulerConfig{MaxParallel: 3},
			EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil, nil, nil, nil)

		if status := s.Run(context.Background()); status != WorkflowCompleted {
			t.Fatalf("status = %s, want completed", status)
		}
		if exec.peak.Load() != 1 {
			t.Fatalf("overlapping write scopes peak concurrency = %d, want 1", exec.peak.Load())
		}
	})

	t.Run("escape_scope_serial", func(t *testing.T) {
		wf := NewWorkflow("wf-escape", "escape scope", []*DAGNode{
			{ID: "w1", ToolProfile: ProfileEdit, WriteScope: []string{"../outside"}},
			{ID: "w2", ToolProfile: ProfileEdit, WriteScope: []string{"web/"}},
		})
		if err := wf.Compile(); err != nil {
			t.Fatal(err)
		}
		exec := &concurrencyTrackingExecutor{delay: 30 * time.Millisecond}
		s := NewScheduler(wf, exec, nil, SchedulerConfig{MaxParallel: 3},
			EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil, nil, nil, nil)

		if status := s.Run(context.Background()); status != WorkflowCompleted {
			t.Fatalf("status = %s, want completed", status)
		}
		if exec.peak.Load() != 1 {
			t.Fatalf("escaped write scope must serialize globally, peak = %d", exec.peak.Load())
		}
	})
}

func TestScheduler_WriterStarvationPrevented(t *testing.T) {
	// Ready order: r1 (read) -> w1 (write) -> r2 (read).
	// When r1 is dispatched in the first tick, w1 cannot acquire because r1 holds a read lock.
	// writerWaiting must prevent r2 from jumping ahead of w1, so w1 starts BEFORE r2.
	wf := NewWorkflow("wf-fair", "writer fairness", []*DAGNode{
		{ID: "r1", ToolProfile: ProfileReadOnly},
		{ID: "w1", ToolProfile: ProfileEdit},
		{ID: "r2", ToolProfile: ProfileReadOnly},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var startOrder []string
	exec := &concurrencyTrackingExecutor{
		onExecute: func(_ context.Context, node *DAGNode) (string, error) {
			mu.Lock()
			startOrder = append(startOrder, node.ID)
			mu.Unlock()
			time.Sleep(25 * time.Millisecond)
			return "ok", nil
		},
	}
	s := NewScheduler(wf, exec, nil, SchedulerConfig{MaxParallel: 3},
		EngineConfig{ScheduleInterval: 5 * time.Millisecond}, nil, nil, nil, nil, nil)

	if status := s.Run(context.Background()); status != WorkflowCompleted {
		t.Fatalf("status = %s, want completed", status)
	}

	want := []string{"r1", "w1", "r2"}
	if len(startOrder) != len(want) {
		t.Fatalf("startOrder = %v, want %v", startOrder, want)
	}
	for i := range want {
		if startOrder[i] != want[i] {
			t.Fatalf("startOrder = %v, want %v (reader r2 must not jump ahead of waiting writer w1)", startOrder, want)
		}
	}
}

func TestScheduler_SlotAndLockReleasedOnFailureAndTerminate(t *testing.T) {
	wf := NewWorkflow("wf-fail", "release on fail", []*DAGNode{
		{ID: "w1", ToolProfile: ProfileEdit, MaxRetries: 0},
		{ID: "w2", ToolProfile: ProfileEdit},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}

	exec := &concurrencyTrackingExecutor{
		onExecute: func(_ context.Context, node *DAGNode) (string, error) {
			if node.ID == "w1" {
				return "", errors.New("boom")
			}
			return "ok", nil
		},
	}
	s := NewScheduler(wf, exec, nil, SchedulerConfig{MaxParallel: 2},
		EngineConfig{ScheduleInterval: 5 * time.Millisecond, RetryInitial: time.Millisecond, RetryMax: 2 * time.Millisecond},
		nil, nil, nil, nil, nil)

	status := s.Run(context.Background())
	if status != WorkflowFailed {
		t.Fatalf("status = %s, want failed", status)
	}
	w2, _ := wf.GetNode("w2")
	if w2.Status != NodeCompleted {
		t.Fatalf("independent sibling w2 should still acquire released write lock and complete, got %s", w2.Status)
	}
	if s.inFlight != 0 || s.resources.activeCount() != 0 {
		t.Fatalf("leaked slot/lock after failure: inFlight=%d active=%d", s.inFlight, s.resources.activeCount())
	}
}

func TestScheduler_DisableWriteSerializationAllowsParallelWrites(t *testing.T) {
	wf := NewWorkflow("wf-off", "disabled serialization", []*DAGNode{
		{ID: "w1", ToolProfile: ProfileEdit},
		{ID: "w2", ToolProfile: ProfileEdit},
		{ID: "w3", ToolProfile: ProfileEdit},
	})
	if err := wf.Compile(); err != nil {
		t.Fatal(err)
	}

	exec := &concurrencyTrackingExecutor{delay: 50 * time.Millisecond}
	s := NewScheduler(wf, exec, nil, SchedulerConfig{MaxParallel: 3},
		EngineConfig{ScheduleInterval: 5 * time.Millisecond, DisableWriteSerialization: true},
		nil, nil, nil, nil, nil)

	if status := s.Run(context.Background()); status != WorkflowCompleted {
		t.Fatalf("status = %s, want completed", status)
	}
	if exec.peak.Load() < 2 {
		t.Fatalf("expected parallel writes when DisableWriteSerialization=true, peak = %d", exec.peak.Load())
	}
}

func TestConfig_SerializeWritesDefaultAndOverride(t *testing.T) {
	if config.DefaultMap()[config.KeyWorkflowSerializeWrites] != "true" {
		t.Fatalf("DefaultMap[%s] = %q, want true", config.KeyWorkflowSerializeWrites, config.DefaultMap()[config.KeyWorkflowSerializeWrites])
	}
	store := config.NewStore(nil)
	ecDefault := resolveEngineConfig(store, 0, nil)
	if ecDefault.DisableWriteSerialization {
		t.Fatal("write serialization should be enabled by default")
	}

	store.SetTemporary(config.KeyWorkflowSerializeWrites, "false")
	ecOff := resolveEngineConfig(store, 0, nil)
	if !ecOff.DisableWriteSerialization {
		t.Fatal("workflow.serialize_writes=false should set DisableWriteSerialization=true")
	}
}
