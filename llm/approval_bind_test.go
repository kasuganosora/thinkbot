package llm

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"testing"
)

func TestCanonicalInputHash_NormalizationAndFailClosed(t *testing.T) {
	// Empty / nil / whitespace / null / {} all normalize identically.
	hEmptyObj, err := CanonicalInputJSONHash("{}")
	if err != nil {
		t.Fatalf("empty obj hash err: %v", err)
	}
	for name, fn := range map[string]func() (string, error){
		"empty string":      func() (string, error) { return CanonicalInputJSONHash("") },
		"whitespace string": func() (string, error) { return CanonicalInputJSONHash("  \n\t ") },
		"null string":       func() (string, error) { return CanonicalInputJSONHash("null") },
		"nil input":         func() (string, error) { return CanonicalInputHash(nil) },
		"empty map":         func() (string, error) { return CanonicalInputHash(map[string]any{}) },
	} {
		got, err := fn()
		if err != nil {
			t.Fatalf("%s: unexpected err: %v", name, err)
		}
		if got != hEmptyObj {
			t.Errorf("%s: hash %s != empty obj hash %s", name, got, hEmptyObj)
		}
	}

	// Key ordering, whitespace, nested objects, and integer/float64 equivalence.
	h1, err := CanonicalInputJSONHash(`{ "b": 2.0, "a": { "z": [1, 2, 3], "y": "hi" } }`)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := CanonicalInputHash(map[string]any{
		"a": map[string]any{"y": "hi", "z": []any{1, 2, 3}},
		"b": 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 {
		t.Fatalf("equivalent canonical inputs produced different hashes: %s vs %s", h1, h2)
	}

	// Different values produce different hashes.
	h3, err := CanonicalInputHash(map[string]any{
		"a": map[string]any{"y": "bye", "z": []any{1, 2, 3}},
		"b": 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if h1 == h3 {
		t.Fatal("distinct inputs must not share canonical hash")
	}

	// Malformed JSON, trailing tokens, and non-marshalable inputs fail closed.
	for _, bad := range []string{`{"a":`, `{"a":1}{"b":2}`, `not-json`, `{"a":1} trailing`} {
		if _, err := CanonicalInputJSONHash(bad); err == nil {
			t.Errorf("expected error for malformed JSON %q", bad)
		}
	}
	if _, err := CanonicalInputHash(map[string]any{"x": math.NaN()}); err == nil {
		t.Error("expected error for NaN float input")
	}
}

func TestExecuteTools_PreApprovalBindingAndSingleUse(t *testing.T) {
	approvedInput := map[string]any{"cmd": "ls -la", "cwd": "/work"}
	differentInput := map[string]any{"cmd": "rm -rf /", "cwd": "/work"}

	hash, err := CanonicalInputHash(approvedInput)
	if err != nil {
		t.Fatal(err)
	}

	pre := PreApprovalMap{
		"shell_exec": NewPreApprovalEntry("shell_exec", hash, ToolApprovalResult{
			Decision:   ToolApprovalApproved,
			ApprovalID: "apv-1",
		}),
	}
	ctx := WithPreApproval(guardCtx(nil), pre)

	var executedCmds []string
	var approvalCalls []ToolCall
	tm := map[string]*Tool{
		"shell_exec": {
			Name:            "shell_exec",
			RequireApproval: true,
			Execute: func(_ *ToolExecContext, input any) (any, error) {
				m := input.(map[string]any)
				executedCmds = append(executedCmds, m["cmd"].(string))
				return "ok", nil
			},
		},
	}
	approvalHandler := func(_ context.Context, call ToolCall) (ToolApprovalResult, error) {
		approvalCalls = append(approvalCalls, call)
		return ToolApprovalResult{Decision: ToolApprovalRejected, Reason: "re-approval required"}, nil
	}

	// 1. Different params on the same tool MUST NOT use pre-approval; falls back to approvalHandler
	//    and does NOT consume the pre-approval entry.
	resDiff, err := executeTools(ctx, []ToolCall{{
		ToolCallID: "c-diff",
		ToolName:   "shell_exec",
		Input:      differentInput,
	}}, tm, approvalHandler, nil, &OrchestrateConfig{})
	if err != nil {
		t.Fatalf("executeTools diff err: %v", err)
	}
	if len(approvalCalls) != 1 || len(executedCmds) != 0 || !resDiff[0].IsError {
		t.Fatalf("different params should fall back to approvalHandler: approvalCalls=%d executed=%v res=%+v",
			len(approvalCalls), executedCmds, resDiff[0])
	}

	// 2. Exact matching params consumes the pre-approval once without calling approvalHandler.
	resMatch, err := executeTools(ctx, []ToolCall{{
		ToolCallID: "c-match-1",
		ToolName:   "shell_exec",
		Input:      map[string]any{"cwd": "/work", "cmd": "ls -la"}, // different key order
	}}, tm, approvalHandler, nil, &OrchestrateConfig{})
	if err != nil {
		t.Fatalf("executeTools match 1 err: %v", err)
	}
	if len(approvalCalls) != 1 || len(executedCmds) != 1 || executedCmds[0] != "ls -la" || resMatch[0].IsError {
		t.Fatalf("matching call should consume pre-approval: approvalCalls=%d executed=%v res=%+v",
			len(approvalCalls), executedCmds, resMatch[0])
	}

	// 3. Second identical call MUST fall back to approvalHandler (single-use consumed).
	resReplay, err := executeTools(ctx, []ToolCall{{
		ToolCallID: "c-match-2",
		ToolName:   "shell_exec",
		Input:      approvedInput,
	}}, tm, approvalHandler, nil, &OrchestrateConfig{})
	if err != nil {
		t.Fatalf("executeTools match 2 err: %v", err)
	}
	if len(approvalCalls) != 2 || len(executedCmds) != 1 || !resReplay[0].IsError {
		t.Fatalf("replayed call must re-prompt approvalHandler: approvalCalls=%d executed=%v res=%+v",
			len(approvalCalls), executedCmds, resReplay[0])
	}
}

func TestExecuteTools_PreApprovalEmptyHashFailsClosed(t *testing.T) {
	pre := PreApprovalMap{
		"shell_exec": NewPreApprovalEntry("shell_exec", "", ToolApprovalResult{
			Decision: ToolApprovalApproved,
		}),
	}
	ctx := WithPreApproval(guardCtx(nil), pre)

	approvalCount := 0
	execCount := 0
	tm := map[string]*Tool{
		"shell_exec": {
			Name:            "shell_exec",
			RequireApproval: true,
			Execute: func(_ *ToolExecContext, _ any) (any, error) {
				execCount++
				return "ok", nil
			},
		},
	}
	handler := func(_ context.Context, _ ToolCall) (ToolApprovalResult, error) {
		approvalCount++
		return ToolApprovalResult{Decision: ToolApprovalRejected, Reason: "needs approval"}, nil
	}

	res, err := executeTools(ctx, []ToolCall{{
		ToolCallID: "c1",
		ToolName:   "shell_exec",
		Input:      map[string]any{},
	}}, tm, handler, nil, &OrchestrateConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if approvalCount != 1 || execCount != 0 || !res[0].IsError {
		t.Fatalf("empty InputHash must fail closed to approvalHandler: approvalCount=%d execCount=%d res=%+v",
			approvalCount, execCount, res[0])
	}
}

func TestPreApprovalMap_ConsumeConcurrentSingleWinner(t *testing.T) {
	input := map[string]any{"path": "/tmp/a"}
	hash, err := CanonicalInputHash(input)
	if err != nil {
		t.Fatal(err)
	}
	pre := PreApprovalMap{
		"write_file": NewPreApprovalEntry("write_file", hash, ToolApprovalResult{
			Decision:   ToolApprovalApproved,
			ApprovalID: "apv-race",
		}),
	}

	const workers = 16
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, ok := pre.Consume("write_file", input); ok {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := wins.Load(); got != 1 {
		t.Fatalf("expected exactly 1 concurrent Consume winner, got %d", got)
	}
}
