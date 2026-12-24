package llm

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/kasuganosora/thinkbot/secret"
)

func TestParseToolArguments(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		wantErr   bool
		checkFunc func(t *testing.T, got any)
	}{
		{
			name: "empty_returns_empty_object",
			raw:  "",
			checkFunc: func(t *testing.T, got any) {
				m, ok := got.(map[string]any)
				if !ok || len(m) != 0 {
					t.Fatalf("got %#v, want empty map", got)
				}
			},
		},
		{
			name: "whitespace_returns_empty_object",
			raw:  "   \n\t ",
			checkFunc: func(t *testing.T, got any) {
				m, ok := got.(map[string]any)
				if !ok || len(m) != 0 {
					t.Fatalf("got %#v, want empty map", got)
				}
			},
		},
		{
			name: "valid_object",
			raw:  `{"path":"a.go","lines":[1,2]}`,
			checkFunc: func(t *testing.T, got any) {
				m, ok := got.(map[string]any)
				if !ok || m["path"] != "a.go" {
					t.Fatalf("unexpected result: %#v", got)
				}
			},
		},
		{
			name: "valid_non_object_preserved",
			raw:  `[1, "two"]`,
			checkFunc: func(t *testing.T, got any) {
				arr, ok := got.([]any)
				if !ok || len(arr) != 2 {
					t.Fatalf("unexpected array: %#v", got)
				}
			},
		},
		{
			name: "plain_string_preserved",
			raw:  `"just a string"`,
			checkFunc: func(t *testing.T, got any) {
				if got != "just a string" {
					t.Fatalf("got %#v, want plain string", got)
				}
			},
		},
		{
			name: "repair_trailing_comma_object_and_array",
			raw:  `{"a": 1, "b": [1, 2, ], }`,
			checkFunc: func(t *testing.T, got any) {
				m, ok := got.(map[string]any)
				if !ok || m["a"] != float64(1) {
					t.Fatalf("unexpected repaired map: %#v", got)
				}
			},
		},
		{
			name: "comma_inside_string_untouched",
			raw:  `{"msg": "hello,}"}`,
			checkFunc: func(t *testing.T, got any) {
				m, ok := got.(map[string]any)
				if !ok || m["msg"] != "hello,}" {
					t.Fatalf("string corrupted: %#v", got)
				}
			},
		},
		{
			name: "repair_missing_closing_brace",
			raw:  `{"path": "a.go", "nested": {"x": [1, 2`,
			checkFunc: func(t *testing.T, got any) {
				m, ok := got.(map[string]any)
				if !ok || m["path"] != "a.go" {
					t.Fatalf("unexpected repaired nested map: %#v", got)
				}
			},
		},
		{
			name: "repair_double_encoded_object",
			raw:  `"{\"cmd\":\"ls -la\",\"timeout\":10}"`,
			checkFunc: func(t *testing.T, got any) {
				m, ok := got.(map[string]any)
				if !ok || m["cmd"] != "ls -la" || m["timeout"] != float64(10) {
					t.Fatalf("double-encoded object not unwrapped: %#v", got)
				}
			},
		},
		{
			name:    "reject_duplicate_key_top_level",
			raw:     `{"a": 1, "a": 2}`,
			wantErr: true,
		},
		{
			name:    "reject_duplicate_key_nested",
			raw:     `{"outer": {"k": "v1", "k": "v2"}}`,
			wantErr: true,
		},
		{
			name:    "reject_duplicate_key_with_trailing_comma",
			raw:     `{"a": 1, "a": 2,}`,
			wantErr: true,
		},
		{
			name:    "reject_duplicate_key_double_encoded",
			raw:     `"{\"a\":1,\"a\":2}"`,
			wantErr: true,
		},
		{
			name:    "reject_truncated_string_value",
			raw:     `{"cmd": "echo hello`,
			wantErr: true,
		},
		{
			name:    "reject_truncated_after_colon",
			raw:     `{"cmd":`,
			wantErr: true,
		},
		{
			name:    "reject_truncated_after_comma",
			raw:     `{"a": 1,`,
			wantErr: true,
		},
		{
			name:    "reject_truncated_keyword",
			raw:     `{"flag": tru`,
			wantErr: true,
		},
		{
			name:    "reject_mismatched_brackets",
			raw:     `{"a": [1}`,
			wantErr: true,
		},
		{
			name:    "reject_malformed_garbage",
			raw:     `not json at all`,
			wantErr: true,
		},
		{
			name: "null_returns_empty_object",
			raw:  `null`,
			checkFunc: func(t *testing.T, got any) {
				m, ok := got.(map[string]any)
				if !ok || m == nil || len(m) != 0 {
					t.Fatalf("got %#v, want non-nil empty map", got)
				}
			},
		},
		{
			name: "empty_double_encoded_returns_empty_object",
			raw:  `""`,
			checkFunc: func(t *testing.T, got any) {
				m, ok := got.(map[string]any)
				if !ok || m == nil || len(m) != 0 {
					t.Fatalf("got %#v, want non-nil empty map", got)
				}
			},
		},
		{
			name:    "reject_malformed_double_encoded_object",
			raw:     `"{\"cmd\": \"echo hi"`,
			wantErr: true,
		},
		{
			name:    "reject_double_encoded_array",
			raw:     `"[1,2]"`,
			wantErr: true,
		},
		{
			name:    "reject_double_encoded_empty_array",
			raw:     `"[]"`,
			wantErr: true,
		},
		{
			name:    "reject_double_encoded_number",
			raw:     `"42"`,
			wantErr: true,
		},
		{
			name:    "reject_double_encoded_bool",
			raw:     `"true"`,
			wantErr: true,
		},
		{
			name:    "reject_double_encoded_string",
			raw:     `"\"hello\""`,
			wantErr: true,
		},
		{
			name:    "reject_double_encoded_null",
			raw:     `"null"`,
			wantErr: true,
		},
		{
			name:    "reject_trailing_junk",
			raw:     `{"a": 1} {"b": 2}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseToolArguments(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseToolArguments(%q) succeeded with %#v, want error", tt.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseToolArguments(%q) error = %v", tt.raw, err)
			}
			if tt.checkFunc != nil {
				tt.checkFunc(t, got)
			}
		})
	}
}

func TestExecuteTools_ArgsParseErrorRefusesExecutionAndRedacts(t *testing.T) {
	v, err := secret.New("")
	if err != nil {
		t.Fatal(err)
	}
	const secretVal = "sk-topsecret-token-99999"
	if err := v.Register("bot-1", "api.key", secretVal, ""); err != nil {
		t.Fatal(err)
	}
	prev := secret.Default()
	secret.SetDefault(v)
	t.Cleanup(func() { secret.SetDefault(prev) })

	ctx := guardCtx(nil)
	executed := 0
	approvalCalls := 0
	tm := map[string]*Tool{
		"run_cmd": {
			Name:            "run_cmd",
			RequireApproval: true,
			Execute: func(_ *ToolExecContext, _ any) (any, error) {
				executed++
				return "ran", nil
			},
		},
	}
	approvalHandler := func(_ context.Context, _ ToolCall) (ToolApprovalResult, error) {
		approvalCalls++
		return ToolApprovalResult{Decision: ToolApprovalApproved}, nil
	}

	longPrefix := `{"token": "` + secretVal + `", "msg": "` + strings.Repeat("中文", 130)
	_, rawArgs, parseErr := ParseToolCallArgs(longPrefix)
	if parseErr == "" {
		t.Fatal("expected parse error for truncated string")
	}
	badCall := ToolCall{
		ToolCallID:     "c1",
		ToolName:       "run_cmd",
		Input:          nil,
		RawArguments:   rawArgs,
		ArgsParseError: parseErr,
	}

	// Attempt 1: refused before approval/execution, secret redacted, valid UTF-8 snippet.
	res1, err := executeTools(ctx, []ToolCall{badCall}, tm, approvalHandler, nil, &OrchestrateConfig{})
	if err != nil {
		t.Fatalf("executeTools attempt 1: %v", err)
	}
	if executed != 0 || approvalCalls != 0 {
		t.Fatalf("malformed call must not run or prompt approval: executed=%d approval=%d", executed, approvalCalls)
	}
	msg1 := resultText(res1[0])
	if !res1[0].IsError || !strings.Contains(msg1, "invalid JSON arguments") {
		t.Fatalf("expected explicit parse error message, got: %q", msg1)
	}
	if strings.Contains(msg1, secretVal) {
		t.Fatalf("raw secret leaked in parse error message: %q", msg1)
	}
	if !strings.Contains(msg1, "{{secret:api.key}}") {
		t.Fatalf("expected vault placeholder in redacted snippet: %q", msg1)
	}
	if !utf8.ValidString(msg1) {
		t.Fatalf("truncated snippet corrupted UTF-8: %q", msg1)
	}

	// Attempt 2 (different bad payload): hits per-tool parse-error cap (2) and disables tool via tool_guard.
	badCall2 := ToolCall{
		ToolCallID:     "c2",
		ToolName:       "run_cmd",
		RawArguments:   `{"a":1,"a":2}`,
		ArgsParseError: "duplicate JSON object key: \"a\"",
	}
	res2, err := executeTools(ctx, []ToolCall{badCall2}, tm, approvalHandler, nil, &OrchestrateConfig{})
	if err != nil {
		t.Fatalf("executeTools attempt 2: %v", err)
	}
	if !strings.Contains(resultText(res2[0]), "disabled for the rest of this turn") {
		t.Fatalf("2nd parse error should trigger tool_guard disable notice: %q", resultText(res2[0]))
	}

	// Attempt 3 (even with valid JSON): blocked by tool_guard without running or asking approval.
	goodCall := ToolCall{ToolCallID: "c3", ToolName: "run_cmd", Input: map[string]any{"cmd": "ls"}}
	res3, err := executeTools(ctx, []ToolCall{goodCall}, tm, approvalHandler, nil, &OrchestrateConfig{})
	if err != nil {
		t.Fatalf("executeTools attempt 3: %v", err)
	}
	if executed != 0 || approvalCalls != 0 || !res3[0].IsError || !strings.Contains(resultText(res3[0]), "disabled for the rest of this turn") {
		t.Fatalf("3rd call should be blocked by tool_guard (exec=%d appr=%d): %#v", executed, approvalCalls, res3[0])
	}
}

func TestExecuteTools_ValidCallResetsParseErrorStreak(t *testing.T) {
	ctx := guardCtx(nil)
	runs := 0
	tm := guardTools(map[string]func(any) (any, error){
		"edit": func(any) (any, error) { runs++; return "ok", nil },
	})
	bad := ToolCall{ToolCallID: "c1", ToolName: "edit", RawArguments: `{bad`, ArgsParseError: "syntax error"}
	good := ToolCall{ToolCallID: "c2", ToolName: "edit", Input: map[string]any{"x": 1}}

	runStep(t, ctx, tm, bad)
	r := runStep(t, ctx, tm, good)
	if r[0].IsError || runs != 1 {
		t.Fatalf("valid call after 1 parse error should run: %#v (runs=%d)", r[0], runs)
	}
	// Another single parse error after a valid call must NOT immediately disable the tool.
	r2 := runStep(t, ctx, tm, bad)
	if strings.Contains(resultText(r2[0]), "disabled for the rest of this turn") {
		t.Fatalf("streak should have reset after valid call: %q", resultText(r2[0]))
	}
	r3 := runStep(t, ctx, tm, good)
	if r3[0].IsError || runs != 2 {
		t.Fatalf("valid call after single parse error should still run: %#v (runs=%d)", r3[0], runs)
	}
}

func TestBuildStepMessages_ReplaysEmptyObjectOnParseError(t *testing.T) {
	msgs := buildStepMessages("", "", nil, []ToolCall{{
		ToolCallID:     "c1",
		ToolName:       "exec",
		Input:          nil,
		RawArguments:   `{"cmd":`,
		ArgsParseError: "unexpected EOF",
	}}, []ToolResultPart{{
		ToolCallID: "c1",
		ToolName:   "exec",
		Result:     "error",
		IsError:    true,
	}}, nil)
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	tcp, ok := msgs[0].Content[0].(ToolCallPart)
	if !ok {
		t.Fatalf("expected ToolCallPart, got %T", msgs[0].Content[0])
	}
	m, ok := tcp.Input.(map[string]any)
	if !ok || len(m) != 0 {
		t.Fatalf("replayed Input = %#v, want empty map[string]any{}", tcp.Input)
	}
}

type streamParseErrProvider struct {
	step int
}

func (p *streamParseErrProvider) Name() string { return "stream-parse-err-mock" }
func (p *streamParseErrProvider) DoGenerate(context.Context, GenerateParams) (*GenerateResult, error) {
	return &GenerateResult{Text: "unused"}, nil
}
func (p *streamParseErrProvider) DoStream(_ context.Context, _ GenerateParams) (*StreamResult, error) {
	p.step++
	step := p.step
	ch := make(chan StreamPart, 4)
	go func() {
		defer close(ch)
		if step == 1 {
			input, rawArgs, parseErr := ParseToolCallArgs(`{"a":1,"a":2}`)
			ch <- &StreamToolCallPart{
				ToolCallID:     "call_dup",
				ToolName:       "write_file",
				Input:          input,
				RawArguments:   rawArgs,
				ArgsParseError: parseErr,
			}
			ch <- &FinishStepPart{FinishReason: FinishReasonToolCalls}
			return
		}
		ch <- &TextDeltaPart{Text: "fixed"}
		ch <- &FinishStepPart{FinishReason: FinishReasonStop}
	}()
	return &StreamResult{Stream: ch}, nil
}

func TestOrchestrateStream_PropagatesArgsParseError(t *testing.T) {
	executed := 0
	sr, err := OrchestrateStream(context.Background(), &streamParseErrProvider{}, &OrchestrateConfig{
		MaxSteps: 3,
		Params: GenerateParams{
			Messages: []Message{UserMessage("write")},
			Tools: []Tool{{
				Name: "write_file",
				Execute: func(_ *ToolExecContext, _ any) (any, error) {
					executed++
					return "ok", nil
				},
			}},
		},
	})
	if err != nil {
		t.Fatalf("OrchestrateStream: %v", err)
	}
	text, err := sr.Text()
	if err != nil {
		t.Fatalf("sr.Text: %v", err)
	}
	if executed != 0 {
		t.Fatalf("tool must not execute on streaming ArgsParseError, executed=%d", executed)
	}
	if text != "fixed" {
		t.Fatalf("got text %q, want %q", text, "fixed")
	}
	if len(sr.Steps) < 1 || len(sr.Steps[0].ToolCalls) != 1 || sr.Steps[0].ToolCalls[0].ArgsParseError == "" {
		t.Fatalf("expected ArgsParseError preserved on step 0 tool call: %+v", sr.Steps)
	}
}
