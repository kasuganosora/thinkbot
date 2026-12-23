package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kasuganosora/thinkbot/llm"
)

func TestAnthropic_ToolArgumentsParseSites(t *testing.T) {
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
		// Site 1: non-streaming ContentTypeToolUse.
		t.Run("non_stream/"+tc.name, func(t *testing.T) {
			resp := &MessageResponse{
				ID:         "msg_1",
				StopReason: StopReasonToolUse,
				Content: []ContentBlock{{
					Type:  ContentTypeToolUse,
					ID:    "toolu_1",
					Name:  "read_file",
					Input: json.RawMessage(tc.args),
				}},
			}
			got := anthropicResponseToResult(resp)
			if len(got.ToolCalls) != 1 {
				t.Fatalf("got %d tool calls, want 1", len(got.ToolCalls))
			}
			assertCall(t, got.ToolCalls[0], tc.wantErr, tc.wantPath, tc.args)
		})

		// Site 2: streaming EventContentBlockStop.
		// Site 3: streaming EOF flush without EventContentBlockStop.
		for _, emitBlockStop := range []bool{true, false} {
			mode := "stream_block_stop"
			if !emitBlockStop {
				mode = "stream_eof_flush"
			}
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				partialJSON, _ := json.Marshal(tc.args)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"model\":\"claude-test\",\"usage\":{\"input_tokens\":1}}}\n\n")
					fmt.Fprintf(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_s1\",\"name\":\"read_file\"}}\n\n")
					if tc.args != "" {
						fmt.Fprintf(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", partialJSON)
					}
					if emitBlockStop {
						fmt.Fprintf(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
					}
					fmt.Fprintf(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n")
					fmt.Fprintf(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
				}))
				defer srv.Close()

				client := New(WithAPIKey("test"), WithBaseURL(srv.URL))
				sr, err := client.DoStream(context.Background(), llm.GenerateParams{
					Model:    &llm.Model{ID: "claude-test"},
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
}
