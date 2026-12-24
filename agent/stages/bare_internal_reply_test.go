package stages

import (
	"context"
	"strings"
	"testing"

	"github.com/kasuganosora/thinkbot/agent/core"
	"github.com/kasuganosora/thinkbot/llm"
)

// Multi-step tool-call turns often concatenate:
//   1. a bare user-facing opener,
//   2. one or more closed <internal> reasoning blocks,
//   3. a bare user-facing summary after the last </internal>,
// without wrapping either user-facing span in <public>. The public-reply gate
// must keep that bare text, strip every internal block, and stay fail-closed
// when the only remaining content is private or an internal tag is unclosed.

const (
	bareOpener  = "I'll check the handbook first."
	bareSummary = "Section 3 says the theme is blue, not green."
	bareSecret  = "PRIVATE_NOTE_do_not_leak"
)

func multiStepBareInternalRaw() string {
	return bareOpener + "\n" +
		"<internal>" + bareSecret + " step one</internal>\n" +
		"<internal>" + bareSecret + " step two</internal>\n" +
		bareSummary + "\n@@REPLY_CONTROL@@{\"send\": true}"
}

func TestExtractPublicReply_BareTextAroundClosedInternal(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "opener + closed internal + trailing summary",
			raw:  multiStepBareInternalRaw(),
			want: bareOpener + "\n\n" + bareSummary,
		},
		{
			name: "trailing bare text after closed internal only",
			raw:  "<internal>" + bareSecret + "</internal>Here is the answer.",
			want: "Here is the answer.",
		},
		{
			name: "leading bare text before closed internal only",
			raw:  "Here is the answer.<internal>" + bareSecret + "</internal>",
			want: "Here is the answer.",
		},
		{
			name: "closed malformed internal keeps outside text",
			raw:  "<internal " + bareSecret + "/internal Visible reply after the loose close.",
			want: "Visible reply after the loose close.",
		},
		{
			name: "pure internal-only stays suppressed",
			raw:  "<internal>" + bareSecret + "</internal>",
			want: "",
		},
		{
			name: "pure internal-only with whitespace stays suppressed",
			raw:  "  <internal>" + bareSecret + "</internal>\n\n  ",
			want: "",
		},
		{
			name: "unclosed internal stays fail-closed even with a leading opener",
			raw:  bareOpener + "<internal>" + bareSecret + " never closed",
			want: "",
		},
		{
			name: "unclosed malformed internal stays fail-closed",
			raw:  bareOpener + "<internal " + bareSecret + " never closed",
			want: "",
		},
		{
			name: "closed internal then unclosed internal stays fail-closed",
			raw:  bareOpener + "<internal>ok</internal>" + bareSummary + "<internal>cut off",
			want: "",
		},
		{
			name: "explicit public still wins over surrounding bare text",
			raw:  bareOpener + "<internal>" + bareSecret + "</internal><public>Only this public block.</public>" + bareSummary,
			want: "Only this public block.\n\n" + bareSummary,
		},
		{
			name: "internal plus explicit public uses public only when no trailing bare text",
			raw:  "<internal>" + bareSecret + "</internal><public>Posted reply.</public>",
			want: "Posted reply.",
		},
		{
			name: "private-looking trailing after closed internal is dropped",
			raw:  "<internal>" + bareSecret + "</internal>心里想：这个人又在乱来了，我其实很不想管。",
			want: "",
		},
		{
			name: "real answer kept when a later private-looking span is dropped",
			raw:  bareOpener + "<internal>" + bareSecret + "</internal>心里想：先不说这个。",
			want: bareOpener,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := sharedClean(c.raw)
			if got != c.want {
				t.Fatalf("sharedClean = %q, want %q", got, c.want)
			}
			if strings.Contains(got, bareSecret) || strings.Contains(strings.ToLower(got), "<internal") {
				t.Fatalf("internal content leaked: %q", got)
			}
		})
	}
}

func TestOutputCleanStream_BareTextAroundClosedInternalParity(t *testing.T) {
	raws := []string{
		multiStepBareInternalRaw(),
		"<internal>" + bareSecret + "</internal>Here is the answer.",
		"Here is the answer.<internal>" + bareSecret + "</internal>",
		"<internal>" + bareSecret + "</internal>",
		bareOpener + "<internal>" + bareSecret + " never closed",
		bareOpener + "<internal " + bareSecret + " never closed",
		"<internal " + bareSecret + "/internal Visible reply after the loose close.",
	}
	for _, raw := range raws {
		want := sharedClean(raw)
		unclosed := strings.Contains(raw, "never closed")
		for _, chunks := range allChunkings(raw) {
			got, outs := streamClean(chunks, true)
			if !unclosed && got != want {
				t.Fatalf("raw=%q chunks=%q\n got %q\nwant %q", raw, chunks, got, want)
			}
			if unclosed && want != "" {
				t.Fatalf("unclosed internal must extract empty, got %q", want)
			}
			for _, o := range outs {
				if strings.Contains(o, bareSecret) {
					t.Fatalf("stream delta leaked private content %q (raw=%q)", o, raw)
				}
			}
		}
	}
}

func TestProcess_MultiStepBareInternalReplyDelivered(t *testing.T) {
	chunks := []string{
		bareOpener,
		"<internal>" + bareSecret + " step one</internal>",
		"<internal>" + bareSecret + " step two</internal>",
		bareSummary,
		"\n@@REPLY_CONTROL@@{\"send\": true}",
	}
	want := bareOpener + "\n\n" + bareSummary

	for _, source := range []string{"telegram", "web"} {
		t.Run(source, func(t *testing.T) {
			pub := &recordingPublisher{}
			cfg := LLMConfig{
				RequireReplyControl: true,
				MessageBuilder: func(msg core.Message) []llm.Message {
					return []llm.Message{llm.UserMessage(msg.Text)}
				},
			}
			if source == "web" {
				cfg.StreamPublisher = pub
			}
			stage := NewLLMStage("llm", &chunkStreamProvider{chunks: chunks}, cfg, nil, nil)
			env := core.NewEnvelope(core.Message{
				ID: "bare-internal-1", TraceID: "t-bare-1", BotID: "b1",
				Text: "which section is the blue theme?", Source: source,
				Channel: source, UserID: "demo-user", ChatType: core.ChatPrivate,
			})
			out, err := stage.Process(context.Background(), env)
			if err != nil {
				t.Fatalf("Process: %v", err)
			}
			replies := replyActions(out)
			if len(replies) != 1 {
				t.Fatalf("want 1 reply action, got %d", len(replies))
			}
			payload, _ := replies[0].Payload.(string)
			if payload != want {
				t.Fatalf("payload = %q, want %q", payload, want)
			}
			if strings.Contains(payload, bareSecret) {
				t.Fatalf("internal content leaked into payload: %q", payload)
			}
			if source == "web" {
				if streamed := strings.Join(pub.deltas, ""); streamed != payload {
					t.Fatalf("streamed %q != payload %q", streamed, payload)
				}
			}
		})
	}
}

func TestProcess_InternalOnlySendTrueStillSuppressed(t *testing.T) {
	stage := newRCStage("<internal>" + bareSecret + "</internal>\n@@REPLY_CONTROL@@{\"send\": true}")
	env := core.NewEnvelope(core.Message{
		ID: "internal-only-1", Text: "hello", Source: "web",
		Channel: "web", UserID: "demo-user", ChatType: core.ChatPrivate,
	})
	out, err := stage.Process(context.Background(), env)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got := replyActions(out); len(got) != 0 {
		t.Fatalf("internal-only output must stay suppressed, got %d actions: %+v", len(got), got)
	}
}

func TestProcess_UnclosedInternalSendTrueStillSuppressed(t *testing.T) {
	stage := newRCStage(bareOpener + "<internal>" + bareSecret + " truncated\n@@REPLY_CONTROL@@{\"send\": true}")
	env := core.NewEnvelope(core.Message{
		ID: "unclosed-internal-1", Text: "hello", Source: "web",
		Channel: "web", UserID: "demo-user", ChatType: core.ChatPrivate,
	})
	out, err := stage.Process(context.Background(), env)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if got := replyActions(out); len(got) != 0 {
		payload, _ := got[0].Payload.(string)
		t.Fatalf("unclosed internal must stay fail-closed, got payload %q", payload)
	}
}
