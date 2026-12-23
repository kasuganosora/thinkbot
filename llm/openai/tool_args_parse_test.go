package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kasuganosora/thinkbot/llm"
)

func TestOpenAI_ToolArgumentsParseSites(t *testing.T) {
	cases := []struct {
		name     string
		args     string
		wantErr  bool
		wantPath string
	}{
		{name: "valid", args: `{"path":"a.go"}`, wantPath: "a.go"},
		{name: "empty_args", args: ``},
		{name: "trailing_comma_repaired", args: `{"path":"a.go",}`, wantPath: "a.go"},
		{name: "missing_brace_repaired", args: `{"path":"a.go"`, wantPath: "a.go"},
		{name: "double_encoded_repaired", args: `"{\"path\":\"a.go\"}"`, wantPath: "a.go"},
		{name: "malformed_rejected", args: `{not-json`, wantErr: true},
		{name: "truncated_string_rejected", args: `{"path":"a.go`, wantErr: true},
		{name: "duplicate_key_rejected", args: `{"path":"a.go","path":"b.go"}`, wantErr: true},
	}

	assertCall := func(t *testing.T, tc llm.ToolCall, wantErr bool, wantPath, raw string) {
		t.Helper()
		if tc.RawArguments != raw {
			t.Errorf("RawArguments = %q, want %q", tc.RawArguments, raw)
		}
		if wantErr {
			if tc.ArgsParseError == "" {
				t.Fatalf("expected ArgsParseError for %q, got none (input=%#v)", raw, tc.Input)
			}
			if tc.Input != nil {
				t.Fatalf("expected nil Input on parse error, got %#v", tc.Input)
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

	// Sites 1 & 2: Chat Completions non-streaming and streaming.
	for _, tc := range cases {
		t.Run("chat_non_stream/"+tc.name, func(t *testing.T) {
			resp := &ChatCompletionResponse{
				ID: "chat-1",
				Choices: []ChatChoice{{
					FinishReason: "tool_calls",
					Message: ChatMessage{
						Role: RoleAssistant,
						ToolCalls: []ChatToolCall{{
							ID:   "call_1",
							Type: "function",
							Function: ChatFunctionCall{
								Name:      "read_file",
								Arguments: tc.args,
							},
						}},
					},
				}},
			}
			got := chatResponseToResult(resp)
			if len(got.ToolCalls) != 1 {
				t.Fatalf("got %d tool calls, want 1", len(got.ToolCalls))
			}
			assertCall(t, got.ToolCalls[0], tc.wantErr, tc.wantPath, tc.args)
		})

		t.Run("chat_stream/"+tc.name, func(t *testing.T) {
			argsJSON, _ := json.Marshal(tc.args)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_s1\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":%s}}]}}]}\n\n", argsJSON)
				fmt.Fprintf(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
				fmt.Fprintf(w, "data: [DONE]\n\n")
			}))
			defer srv.Close()

			client := New(WithAPIKey("test"), WithBaseURL(srv.URL), WithChatMode())
			sr, err := client.DoStream(context.Background(), llm.GenerateParams{
				Model:    &llm.Model{ID: "gpt-test"},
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

		// Sites 3 & 4: Responses API non-streaming and streaming.
		t.Run("responses_non_stream/"+tc.name, func(t *testing.T) {
			resp := &Response{
				ID:     "resp-1",
				Status: "completed",
				Output: []OutputItem{{
					Type:      TypeFunctionCall,
					CallID:    "call_r1",
					Name:      "read_file",
					Arguments: tc.args,
				}},
			}
			got := openAIResponseToResult(resp, "openai", "gpt-test")
			if len(got.ToolCalls) != 1 {
				t.Fatalf("got %d tool calls, want 1", len(got.ToolCalls))
			}
			assertCall(t, got.ToolCalls[0], tc.wantErr, tc.wantPath, tc.args)
		})

		t.Run("responses_stream/"+tc.name, func(t *testing.T) {
			argsJSON, _ := json.Marshal(tc.args)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"function_call\",\"id\":\"fc_1\",\"call_id\":\"call_rs1\",\"name\":\"read_file\",\"arguments\":%s}}\n\n", argsJSON)
				fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[]}}\n\n")
			}))
			defer srv.Close()

			client := New(WithAPIKey("test"), WithBaseURL(srv.URL))
			sr, err := client.DoStream(context.Background(), llm.GenerateParams{
				Model:    &llm.Model{ID: "gpt-test"},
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
