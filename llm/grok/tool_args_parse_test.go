package grok

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kasuganosora/thinkbot/llm"
)

func TestGrok_ToolArgumentsParseSites(t *testing.T) {
	cases := []struct {
		name     string
		args     string
		wantErr  bool
		wantPath string
	}{
		{name: "valid", args: `{"path":"a.go"}`, wantPath: "a.go"},
		{name: "empty_args", args: ``},
		{name: "trailing_comma_repaired", args: `{"path":"a.go",}`, wantPath: "a.go"},
		{name: "double_encoded_repaired", args: `"{\"path\":\"a.go\"}"`, wantPath: "a.go"},
		{name: "truncated_string_rejected", args: `{"path":"a.go`, wantErr: true},
		{name: "duplicate_key_rejected", args: `{"path":"a.go","path":"b.go"}`, wantErr: true},
		{name: "malformed_rejected", args: `{broken`, wantErr: true},
	}

	assertCall := func(t *testing.T, tc llm.ToolCall, wantErr bool, wantPath, raw string) {
		t.Helper()
		if tc.RawArguments != raw {
			t.Errorf("RawArguments = %q, want %q", tc.RawArguments, raw)
		}
		if wantErr {
			if tc.ArgsParseError == "" || tc.Input != nil {
				t.Fatalf("want ArgsParseError & nil Input for %q, got err=%q input=%#v", raw, tc.ArgsParseError, tc.Input)
			}
			return
		}
		if tc.ArgsParseError != "" {
			t.Fatalf("unexpected ArgsParseError for %q: %s", raw, tc.ArgsParseError)
		}
		m, ok := tc.Input.(map[string]any)
		if !ok {
			t.Fatalf("Input = %#v, want map[string]any", tc.Input)
		}
		if wantPath != "" && m["path"] != wantPath {
			t.Fatalf("path = %#v, want %q", m["path"], wantPath)
		}
	}

	for _, tc := range cases {
		t.Run("non_stream/"+tc.name, func(t *testing.T) {
			resp := &ChatCompletionResponse{
				ID: "grok-1",
				Choices: []Choice{{
					FinishReason: FinishReasonToolCalls,
					Message: Message{
						Role: RoleAssistant,
						ToolCalls: []ToolCall{{
							ID:   "call_g1",
							Type: "function",
							Function: FunctionCall{
								Name:      "read_file",
								Arguments: tc.args,
							},
						}},
					},
				}},
			}
			got := grokResponseToResult(resp)
			if len(got.ToolCalls) != 1 {
				t.Fatalf("got %d tool calls, want 1", len(got.ToolCalls))
			}
			assertCall(t, got.ToolCalls[0], tc.wantErr, tc.wantPath, tc.args)
		})

		t.Run("stream/"+tc.name, func(t *testing.T) {
			argsJSON, _ := json.Marshal(tc.args)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"id\":\"g1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_gs1\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":%s}}]}}]}\n\n", argsJSON)
				fmt.Fprintf(w, "data: {\"id\":\"g1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
				fmt.Fprintf(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			client := New(WithAPIKey("test"), WithBaseURL(srv.URL))
			sr, err := client.DoStream(context.Background(), llm.GenerateParams{
				Model:    &llm.Model{ID: "grok-test"},
				Messages: []llm.Message{llm.UserMessage("hi")},
			})
			if err != nil {
				t.Fatalf("DoStream: %v", err)
			}
			res, err := sr.ToResult()
			if err != nil {
				t.Fatalf("ToResult: %v", err)
			}
			if len(res.ToolCalls) != 1 {
				t.Fatalf("got %d tool calls, want 1", len(res.ToolCalls))
			}
			assertCall(t, res.ToolCalls[0], tc.wantErr, tc.wantPath, tc.args)
		})
	}
}
