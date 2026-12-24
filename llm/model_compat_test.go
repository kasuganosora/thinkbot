package llm

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestCompatForModel_AndNormalizeToolChoice(t *testing.T) {
	cases := []struct {
		modelID          string
		wantDowngrade    bool
		wantOmitPatterns bool
		wantEnsureProps  bool
		wantRetrySchema  bool
	}{
		{"deepseek-reasoner", true, false, true, true},
		{"openrouter/deepseek/deepseek-r1", true, false, true, true},
		{"glm-5", false, false, true, true},
		{"zhipu/glm-4.6", false, false, true, true},
		{"gemini-2.5-pro", false, true, true, true},
		{"google/gemini-2.5-flash", false, true, true, true},
		{"kimi-k2", false, false, true, true},
		{"qwen3-coder", false, false, true, true},
		{"nvidia/nemotron-ultra", false, false, true, true},
		{"gpt-5", false, false, true, true},
	}

	for _, tc := range cases {
		t.Run(tc.modelID, func(t *testing.T) {
			c := CompatForModel(tc.modelID)
			if c.DowngradeRequiredToolChoice != tc.wantDowngrade {
				t.Errorf("DowngradeRequiredToolChoice = %v, want %v", c.DowngradeRequiredToolChoice, tc.wantDowngrade)
			}
			if c.OmitSchemaPatterns != tc.wantOmitPatterns {
				t.Errorf("OmitSchemaPatterns = %v, want %v", c.OmitSchemaPatterns, tc.wantOmitPatterns)
			}
			if c.EnsureObjectProperties != tc.wantEnsureProps {
				t.Errorf("EnsureObjectProperties = %v, want %v", c.EnsureObjectProperties, tc.wantEnsureProps)
			}
			if c.RetryOmitUnsupportedSchema != tc.wantRetrySchema {
				t.Errorf("RetryOmitUnsupportedSchema = %v, want %v", c.RetryOmitUnsupportedSchema, tc.wantRetrySchema)
			}

			gotChoice := NormalizeToolChoice(tc.modelID, "required")
			wantChoice := "required"
			if tc.wantDowngrade {
				wantChoice = "auto"
			}
			if gotChoice != wantChoice {
				t.Errorf("NormalizeToolChoice(%q, required) = %v, want %v", tc.modelID, gotChoice, wantChoice)
			}
		})
	}
}

func TestClassifyProviderHTTPFailure_ToolSchemaRejection_PrivacySafe(t *testing.T) {
	secretMarker := "sk-super-secret-upstream-token-998877"

	cases := []struct {
		name       string
		statusCode int
		body       string
		want       bool
	}{
		{
			name:       "openai_invalid_pattern_400",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"type":"invalid_request_error","param":"tools[0].function.parameters","message":"Invalid schema for function 'search': pattern keyword is not supported ` + secretMarker + `"}}`,
			want:       true,
		},
		{
			name:       "vertex_minlength_400",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"status":"INVALID_ARGUMENT","message":"Invalid JSON payload received. Unknown name \"minLength\" at 'tools[0].function_declarations[0].parameters': Cannot find field. ` + secretMarker + `"}}`,
			want:       true,
		},
		{
			name:       "anthropic_input_schema_422",
			statusCode: http.StatusUnprocessableEntity,
			body:       `{"error":{"type":"invalid_request_error","message":"tools.0.custom.input_schema: unsupported keyword '$schema' in json schema"}}`,
			want:       true,
		},
		{
			name:       "ordinary_context_overflow_400",
			statusCode: http.StatusBadRequest,
			body:       `{"error":{"type":"invalid_request_error","param":"messages","message":"maximum context length exceeded"}}`,
			want:       false,
		},
		{
			name:       "auth_401_with_schema_words",
			statusCode: http.StatusUnauthorized,
			body:       `{"error":{"message":"tools[0].function.parameters invalid schema pattern"}}`,
			want:       false,
		},
		{
			name:       "rate_limit_429",
			statusCode: http.StatusTooManyRequests,
			body:       `{"error":{"message":"rate limit exceeded on tools[0] pattern"}}`,
			want:       false,
		},
		{
			name:       "server_500",
			statusCode: http.StatusInternalServerError,
			body:       `{"error":{"message":"internal error parsing tool schema pattern"}}`,
			want:       false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			le := ClassifyProviderHTTPFailure("openai", tc.statusCode, []byte(tc.body), nil)
			if le.ToolSchemaRejected != tc.want {
				t.Fatalf("ToolSchemaRejected = %v, want %v (err=%v)", le.ToolSchemaRejected, tc.want, le)
			}
			if IsToolSchemaRejectedError(le) != tc.want {
				t.Fatalf("IsToolSchemaRejectedError = %v, want %v", IsToolSchemaRejectedError(le), tc.want)
			}
			// Privacy invariant: upstream free text must NEVER appear in LLMError.Error() or Message or SafeDetail.
			if strings.Contains(le.Error(), secretMarker) || strings.Contains(le.Message, secretMarker) || strings.Contains(le.SafeDetail, secretMarker) {
				t.Fatalf("upstream raw secret leaked into LLMError: %q", le.Error())
			}
		})
	}
}

func TestSanitizeToolsForModel_NonDestructiveAndPreservesDeferredNil(t *testing.T) {
	origSchema := map[string]any{
		"$schema": "https://json-schema.org/draft/2020-12/schema",
		"type":    "object",
		"properties": map[string]any{
			"query": map[string]any{
				"type":      "string",
				"pattern":   "^[a-z]+$",
				"minLength": 2,
				"maxLength": 64,
				"format":    "uri",
			},
			"nested": map[string]any{
				"type": "object",
			},
		},
	}
	tools := []Tool{
		{Name: "search", Parameters: origSchema},
		{Name: "hidden_deferred", DeferredLoad: true, Parameters: nil},
	}

	sanitized := sanitizeToolsForModel(tools, CompatForModel("gpt-5"), true)
	// Original schema must remain untouched.
	if origProps := origSchema["properties"].(map[string]any); origProps["query"].(map[string]any)["pattern"] != "^[a-z]+$" {
		t.Fatal("sanitizeToolsForModel mutated original schema map in-place")
	}
	if _, has := origSchema["$schema"]; !has {
		t.Fatal("sanitizeToolsForModel deleted $schema from original map")
	}

	// Sanitized copy stripped validation keywords and added missing properties on nested object.
	got := sanitized[0].Parameters.(map[string]any)
	if _, has := got["$schema"]; has {
		t.Error("$schema should be stripped")
	}
	q := got["properties"].(map[string]any)["query"].(map[string]any)
	for _, k := range []string{"pattern", "minLength", "maxLength", "format"} {
		if _, has := q[k]; has {
			t.Errorf("keyword %q should be stripped from query property", k)
		}
	}
	nested := got["properties"].(map[string]any)["nested"].(map[string]any)
	if _, hasProps := nested["properties"]; !hasProps {
		t.Error("nested object schema should have empty properties map added")
	}

	// Deferred placeholder with nil Parameters must stay nil.
	if sanitized[1].Parameters != nil {
		t.Fatalf("deferred tool with nil Parameters should remain nil, got %#v", sanitized[1].Parameters)
	}
}

type schemaRejectingProvider struct {
	mu           sync.Mutex
	calls        int
	seenPatterns []bool
	alwaysReject bool
	toolCallStep bool // emit a tool call on step 0 to test step 1 keeps schemaStripped=true
}

func (p *schemaRejectingProvider) Name() string { return "mock-strict" }

func hasSchemaValidationKeyword(tools []Tool) bool {
	for _, t := range tools {
		m, ok := t.Parameters.(map[string]any)
		if !ok || m == nil {
			continue
		}
		if schemaHasKeyword(m) {
			return true
		}
	}
	return false
}

func schemaHasKeyword(m map[string]any) bool {
	for k, v := range m {
		if _, bad := stripValidationSchemaKeys[k]; bad {
			return true
		}
		if sub, ok := v.(map[string]any); ok && schemaHasKeyword(sub) {
			return true
		}
	}
	return false
}

func (p *schemaRejectingProvider) DoGenerate(_ context.Context, params GenerateParams) (*GenerateResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	hasBad := hasSchemaValidationKeyword(params.Tools)
	p.seenPatterns = append(p.seenPatterns, hasBad)

	if p.alwaysReject || hasBad {
		return nil, ClassifyProviderHTTPFailure("mock-strict", http.StatusBadRequest,
			[]byte(`{"error":{"type":"invalid_request_error","param":"tools[0].function.parameters","message":"unsupported keyword pattern in tool schema"}}`), nil)
	}
	if p.toolCallStep && len(params.Messages) == 1 {
		return &GenerateResult{
			FinishReason: FinishReasonToolCalls,
			ToolCalls: []ToolCall{{
				ToolCallID: "call-1",
				ToolName:   "echo",
				Input:      map[string]any{"query": "hello"},
			}},
		}, nil
	}
	return &GenerateResult{Text: "generate-ok", FinishReason: FinishReasonStop}, nil
}

func (p *schemaRejectingProvider) DoStream(_ context.Context, params GenerateParams) (*StreamResult, error) {
	p.mu.Lock()
	p.calls++
	hasBad := hasSchemaValidationKeyword(params.Tools)
	p.seenPatterns = append(p.seenPatterns, hasBad)
	alwaysReject := p.alwaysReject
	toolCallStep := p.toolCallStep
	msgCount := len(params.Messages)
	p.mu.Unlock()

	ch := make(chan StreamPart, 4)
	go func() {
		defer close(ch)
		if alwaysReject || hasBad {
			err := ClassifyProviderHTTPFailure("mock-strict", http.StatusBadRequest,
				[]byte(`{"error":{"type":"invalid_request_error","param":"tools[0].function.parameters","message":"unsupported keyword minLength in function.parameters"}}`), nil)
			ch <- &ErrorPart{Error: err}
			return
		}
		if toolCallStep && msgCount == 1 {
			ch <- &StreamToolCallPart{
				ToolCallID: "call-1",
				ToolName:   "echo",
				Input:      map[string]any{"query": "hello"},
			}
			ch <- &FinishStepPart{FinishReason: FinishReasonToolCalls}
			ch <- &FinishPart{FinishReason: FinishReasonToolCalls}
			return
		}
		ch <- &TextDeltaPart{Text: "stream-ok"}
		ch <- &FinishStepPart{FinishReason: FinishReasonStop}
		ch <- &FinishPart{FinishReason: FinishReasonStop}
	}()
	return &StreamResult{Stream: ch}, nil
}

func makeStrictTestTools() []Tool {
	return []Tool{
		{
			Name:        "echo",
			Description: "echo input",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{
						"type":      "string",
						"pattern":   "^[a-z]+$",
						"minLength": 1,
					},
				},
			},
			Execute: func(_ *ToolExecContext, _ any) (any, error) {
				return "echoed", nil
			},
		},
		{
			Name:         "deferred_tool",
			Description:  "deferred tool with strict schema",
			DeferredLoad: true,
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path": map[string]any{
						"type":    "string",
						"pattern": "^/.*$",
					},
				},
			},
			Execute: func(_ *ToolExecContext, _ any) (any, error) {
				return "deferred-ok", nil
			},
		},
	}
}

func TestOrchestrateGenerate_ToolSchemaRetryOnceAndStickyAcrossSteps(t *testing.T) {
	prov := &schemaRejectingProvider{toolCallStep: true}
	td := NewToolDeferral(true)

	res, err := OrchestrateGenerate(context.Background(), prov, &OrchestrateConfig{
		Params: GenerateParams{
			Model:    &Model{ID: "gpt-5"},
			Messages: []Message{UserMessage("hi")},
			Tools:    makeStrictTestTools(),
		},
		MaxSteps:     4,
		ToolDeferral: td,
	})
	if err != nil {
		t.Fatalf("OrchestrateGenerate failed: %v", err)
	}
	if res.Text != "generate-ok" {
		t.Fatalf("res.Text = %q, want generate-ok", res.Text)
	}
	// Call 1 (step 0 initial): hasBad=true -> 400
	// Call 2 (step 0 retry): hasBad=false -> tool call
	// Call 3 (step 1): schemaStripped stays true even after td.View() -> hasBad=false -> final text!
	if len(prov.seenPatterns) != 3 || !prov.seenPatterns[0] || prov.seenPatterns[1] || prov.seenPatterns[2] {
		t.Fatalf("unexpected seenPatterns across calls: %v", prov.seenPatterns)
	}
}

func TestOrchestrateStream_ToolSchemaRetrySilentNoErrorPartLeaked(t *testing.T) {
	prov := &schemaRejectingProvider{toolCallStep: true}
	td := NewToolDeferral(true)

	sr, err := OrchestrateStream(context.Background(), prov, &OrchestrateConfig{
		Params: GenerateParams{
			Model:    &Model{ID: "gpt-5"},
			Messages: []Message{UserMessage("hi")},
			Tools:    makeStrictTestTools(),
		},
		MaxSteps:     4,
		ToolDeferral: td,
	})
	if err != nil {
		t.Fatalf("OrchestrateStream start error: %v", err)
	}

	var gotText strings.Builder
	var gotErrors []error
	for part := range sr.Stream {
		switch p := part.(type) {
		case *TextDeltaPart:
			gotText.WriteString(p.Text)
		case *ErrorPart:
			gotErrors = append(gotErrors, p.Error)
		}
	}
	if len(gotErrors) != 0 {
		t.Fatalf("outer stream consumer must not see intermediate ErrorPart on silent retry, got: %v", gotErrors)
	}
	if gotText.String() != "stream-ok" {
		t.Fatalf("gotText = %q, want stream-ok", gotText.String())
	}
	if len(prov.seenPatterns) != 3 || !prov.seenPatterns[0] || prov.seenPatterns[1] || prov.seenPatterns[2] {
		t.Fatalf("unexpected stream seenPatterns across calls: %v", prov.seenPatterns)
	}
}

func TestOrchestrateStream_SchemaStillRejectedDoesNotLoop(t *testing.T) {
	prov := &schemaRejectingProvider{alwaysReject: true}
	sr, err := OrchestrateStream(context.Background(), prov, &OrchestrateConfig{
		Params: GenerateParams{
			Model:    &Model{ID: "gpt-5"},
			Messages: []Message{UserMessage("hi")},
			Tools:    makeStrictTestTools(),
		},
		MaxSteps: 3,
	})
	if err != nil {
		t.Fatalf("OrchestrateStream start error: %v", err)
	}

	var errCount int
	for part := range sr.Stream {
		if _, ok := part.(*ErrorPart); ok {
			errCount++
		}
	}
	if errCount != 1 {
		t.Fatalf("expected exactly 1 ErrorPart when retry also fails, got %d", errCount)
	}
	if prov.calls != 2 {
		t.Fatalf("expected exactly 2 provider calls (initial + 1 retry), got %d", prov.calls)
	}
}

type preOutputLifecycleRejectProvider struct {
	calls int
}

func (p *preOutputLifecycleRejectProvider) Name() string { return "mock-lifecycle-reject" }
func (p *preOutputLifecycleRejectProvider) DoGenerate(context.Context, GenerateParams) (*GenerateResult, error) {
	return nil, nil
}
func (p *preOutputLifecycleRejectProvider) DoStream(_ context.Context, _ GenerateParams) (*StreamResult, error) {
	p.calls++
	call := p.calls
	ch := make(chan StreamPart, 8)
	go func() {
		defer close(ch)
		ch <- &StartPart{}
		ch <- &StartStepPart{}
		if call == 1 {
			err := ClassifyProviderHTTPFailure("mock-lifecycle-reject", http.StatusBadRequest,
				[]byte(`{"error":{"type":"invalid_request_error","param":"tools[0].function.parameters","message":"unsupported keyword additionalProperties in function.parameters"}}`), nil)
			ch <- &ErrorPart{Error: err}
			return
		}
		ch <- &TextDeltaPart{Text: "clean"}
		ch <- &FinishStepPart{FinishReason: FinishReasonStop}
		ch <- &FinishPart{FinishReason: FinishReasonStop}
	}()
	return &StreamResult{Stream: ch}, nil
}

func TestOrchestrateStream_PreOutputLifecyclePartsNotDuplicatedOnSchemaRetry(t *testing.T) {
	prov := &preOutputLifecycleRejectProvider{}
	sr, err := OrchestrateStream(context.Background(), prov, &OrchestrateConfig{
		Params: GenerateParams{
			Model:    &Model{ID: "gpt-5"},
			Messages: []Message{UserMessage("hi")},
			Tools:    makeStrictTestTools(),
		},
		MaxSteps: 2,
	})
	if err != nil {
		t.Fatalf("OrchestrateStream start error: %v", err)
	}
	var startParts, startSteps int
	for part := range sr.Stream {
		switch part.(type) {
		case *StartPart:
			startParts++
		case *StartStepPart:
			startSteps++
		}
	}
	if startParts != 1 || startSteps != 1 {
		t.Fatalf("expected 1 StartPart and 1 StartStepPart after silent schema retry, got start=%d startStep=%d", startParts, startSteps)
	}
}

type midStreamErrorAfterToolProvider struct{}

func (p *midStreamErrorAfterToolProvider) Name() string { return "mock-midstream-err" }
func (p *midStreamErrorAfterToolProvider) DoGenerate(context.Context, GenerateParams) (*GenerateResult, error) {
	return nil, nil
}
func (p *midStreamErrorAfterToolProvider) DoStream(context.Context, GenerateParams) (*StreamResult, error) {
	ch := make(chan StreamPart, 6)
	go func() {
		defer close(ch)
		ch <- &StreamToolCallPart{
			ToolCallID: "c1",
			ToolName:   "echo",
			Input:      map[string]any{"query": "boom"},
		}
		ch <- &ErrorPart{Error: ClassifyProviderHTTPFailure("mock-midstream-err", http.StatusBadGateway, []byte(`{"error":"upstream reset"}`), nil)}
	}()
	return &StreamResult{Stream: ch}, nil
}

func TestOrchestrateStream_InBandErrorStopsBeforeToolExecution(t *testing.T) {
	toolRuns := 0
	tools := makeStrictTestTools()
	tools[0].Execute = func(_ *ToolExecContext, _ any) (any, error) {
		toolRuns++
		return "ran", nil
	}
	sr, err := OrchestrateStream(context.Background(), &midStreamErrorAfterToolProvider{}, &OrchestrateConfig{
		Params: GenerateParams{
			Model:    &Model{ID: "gpt-5"},
			Messages: []Message{UserMessage("hi")},
			Tools:    tools,
		},
		MaxSteps: 3,
	})
	if err != nil {
		t.Fatalf("OrchestrateStream start error: %v", err)
	}
	var sawErr bool
	for part := range sr.Stream {
		if _, ok := part.(*ErrorPart); ok {
			sawErr = true
		}
	}
	if !sawErr {
		t.Fatal("expected ErrorPart from mid-stream failure")
	}
	if toolRuns != 0 {
		t.Fatalf("must not execute flushed tool calls after fatal mid-stream ErrorPart, ran %d times", toolRuns)
	}
}

