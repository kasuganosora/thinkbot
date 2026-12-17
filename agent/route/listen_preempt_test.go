package route

import (
	"context"
	"errors"
	"testing"

	"github.com/kasuganosora/thinkbot/agent/core"
	"github.com/kasuganosora/thinkbot/llm"
)

// registerPublicFeeds marks the shared public listening channels. Production
// registers mastodon:timeline and misskey:timeline from the channel packages;
// route tests do not import those packages, so the cases register the same IDs
// plus one synthetic feed to show the rule follows core.IsListenChannel.
func registerPublicFeeds(t *testing.T) {
	t.Helper()
	core.RegisterListenChannel("mastodon:timeline")
	core.RegisterListenChannel("misskey:timeline")
	core.RegisterListenChannel("example:timeline")
}

func publicPost(source, channel, userID, statusID, text, trace string) *core.Envelope {
	return core.NewEnvelope(core.Message{
		ID: statusID, BotID: "bot", Source: source, Channel: channel,
		UserID: userID, Text: text, TraceID: trace,
		Metadata: map[string]any{"reply_target": statusID},
	})
}

func l1Down(int, llm.GenerateParams) (*llm.GenerateResult, error) {
	return nil, errors.New("l1 down")
}

// TestPublicFeedFallbackDoesNotPreemptAnotherPost is the reported failure:
// while post X is still running, post Y on the same public feed must open its
// own execution. Y must not be injected into X, because X's envelope keeps
// reply_target and would publish Y's reply under X.
func TestPublicFeedFallbackDoesNotPreemptAnotherPost(t *testing.T) {
	registerPublicFeeds(t)
	cases := []struct {
		name, source, channel, authorY, statusY string
	}{
		{"mastodon different author", "Mastodon", "mastodon:timeline", "user-b", "status-y"},
		{"misskey different author", "Misskey", "misskey:timeline", "user-b", "status-y"},
		{"synthetic feed different author", "Example", "example:timeline", "user-b", "status-y"},
		{"mastodon same author different status", "Mastodon", "mastodon:timeline", "user-a", "status-z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan string, 1)
			r := testRouter(t, &scriptProvider{reply: l1Down})
			owner := publicPost(tc.source, tc.channel, "user-a", "status-x", "post from A", "trace-x")
			r.Registry().Add(Run{
				ID: "trace-x", BotID: "bot", Key: ConversationKey(owner), TraceID: "trace-x",
				Summary: "post from A", Interrupt: ch,
			})
			incoming := publicPost(tc.source, tc.channel, tc.authorY, tc.statusY, "post from B", "trace-y")
			d := r.Route(context.Background(), incoming)
			if d.Action != ActionOpen {
				t.Fatalf("decision = %+v, want an independent open", d)
			}
			if !r.OwnsReply("trace-y") {
				t.Fatal("post Y was adopted by post X's pipeline")
			}
			select {
			case got := <-ch:
				t.Fatalf("post Y was injected into post X: %q", got)
			default:
			}
		})
	}
}

// TestPublicFeedModelPreemptDoesNotJoinAnotherPost locks the L1 tool path.
// A router model that tries to continue the running feed pipeline must not
// inject this post or give that pipeline the reply stream.
func TestPublicFeedModelPreemptDoesNotJoinAnotherPost(t *testing.T) {
	registerPublicFeeds(t)
	ch := make(chan string, 1)
	var tools []string
	prov := &scriptProvider{reply: func(_ int, params llm.GenerateParams) (*llm.GenerateResult, error) {
		if tools == nil {
			for _, tool := range params.Tools {
				tools = append(tools, tool.Name)
			}
		}
		return &llm.GenerateResult{
			FinishReason: llm.FinishReasonToolCalls,
			ToolCalls: []llm.ToolCall{{
				ToolCallID: "c1", ToolName: ToolPreempt,
				Input: map[string]any{"pipeline_id": "trace-x"},
			}},
		}, nil
	}}
	r := testRouter(t, prov)
	owner := publicPost("Mastodon", "mastodon:timeline", "user-a", "status-x", "post from A", "trace-x")
	r.Registry().Add(Run{
		ID: "trace-x", BotID: "bot", Key: ConversationKey(owner), TraceID: "trace-x",
		Interrupt: ch,
	})
	incoming := publicPost("Mastodon", "mastodon:timeline", "user-b", "status-y", "post from B", "trace-y")
	d := r.Route(context.Background(), incoming)
	if d.Action != ActionOpen {
		t.Fatalf("decision = %+v, want an independent open", d)
	}
	select {
	case got := <-ch:
		t.Fatalf("model preempt injected post Y into post X: %q", got)
	default:
	}
	for _, name := range tools {
		if name == ToolPreempt || name == ToolCancel {
			t.Fatalf("public feed route offered %s; tools=%v", name, tools)
		}
	}
	if len(tools) != 1 || tools[0] != ToolOpen {
		t.Fatalf("public feed tools = %v, want only %s", tools, ToolOpen)
	}
}

// TestPublicFeedOverBudgetRefusesInsteadOfBorrowing: the feed-wide pipeline
// cap still applies, but a full cap must drop the new post rather than inject
// it into someone else's reply_target.
func TestPublicFeedOverBudgetRefusesInsteadOfBorrowing(t *testing.T) {
	registerPublicFeeds(t)
	channels := []chan string{make(chan string, 1), make(chan string, 1)}
	prov := &scriptProvider{reply: l1Down}
	r := testRouter(t, prov)
	owner := publicPost("Misskey", "misskey:timeline", "user-a", "status-x", "post from A", "trace-x")
	key := ConversationKey(owner)
	r.Registry().Add(Run{ID: "trace-x", BotID: "bot", Key: key, TraceID: "trace-x", Interrupt: channels[0]})
	r.Registry().Add(Run{ID: "trace-w", BotID: "bot", Key: key, TraceID: "trace-w", Interrupt: channels[1]})
	incoming := publicPost("Misskey", "misskey:timeline", "user-b", "status-y", "post from B", "trace-y")
	d := r.Route(context.Background(), incoming)
	if d.Action != ActionRefuse {
		t.Fatalf("decision = %+v, want refuse when the feed is at the pipeline cap", d)
	}
	for i, ch := range channels {
		select {
		case got := <-ch:
			t.Fatalf("pipeline %d received %q", i, got)
		default:
		}
	}
}

// TestPublicFeedOpenOverBudgetDoesNotPreempt covers the model choosing
// pipeline_open after the feed is already at its pipeline cap. The overflow
// path used to call PreemptLatest; a public post must be refused instead.
func TestPublicFeedOpenOverBudgetDoesNotPreempt(t *testing.T) {
	registerPublicFeeds(t)
	channels := []chan string{make(chan string, 1), make(chan string, 1)}
	prov := &scriptProvider{reply: func(int, llm.GenerateParams) (*llm.GenerateResult, error) {
		return &llm.GenerateResult{
			FinishReason: llm.FinishReasonToolCalls,
			ToolCalls: []llm.ToolCall{{
				ToolCallID: "c1", ToolName: ToolOpen,
				Input: map[string]any{"intent": "task", "model": "default"},
			}},
		}, nil
	}}
	r := testRouter(t, prov)
	owner := publicPost("Mastodon", "mastodon:timeline", "user-a", "status-x", "post from A", "trace-x")
	key := ConversationKey(owner)
	r.Registry().Add(Run{ID: "trace-x", BotID: "bot", Key: key, TraceID: "trace-x", Listen: true, ReplyTarget: "status-x", Interrupt: channels[0]})
	r.Registry().Add(Run{ID: "trace-w", BotID: "bot", Key: key, TraceID: "trace-w", Listen: true, ReplyTarget: "status-w", Interrupt: channels[1]})
	incoming := publicPost("Mastodon", "mastodon:timeline", "user-b", "status-y", "post from B", "trace-y")
	d := r.Route(context.Background(), incoming)
	if d.Action != ActionRefuse {
		t.Fatalf("decision = %+v, want refuse", d)
	}
	for i, ch := range channels {
		select {
		case got := <-ch:
			t.Fatalf("pipeline %d received %q", i, got)
		default:
		}
	}
	if !r.OwnsReply("trace-y") {
		t.Fatal("refused public post must not be adopted by another pipeline")
	}
}

// TestPublicFeedStaysIsolatedWhenDigestScopesChange: memory.listen_scopes can
// hide a timeline from the daily digest, or add a feed the adapters did not
// register. Neither change may let one post preempt another on that feed.
func TestPublicFeedStaysIsolatedWhenDigestScopesChange(t *testing.T) {
	registerPublicFeeds(t)
	t.Cleanup(func() { core.SetListenChannelsOverride(nil) })

	t.Run("digest disabled", func(t *testing.T) {
		core.SetListenChannelsOverride([]string{})
		if core.IsListenChannel("mastodon:timeline") {
			t.Fatal("setup: empty override disables digest listen scopes")
		}
		assertFeedOpensIndependently(t, "Mastodon", "mastodon:timeline")
	})
	t.Run("operator added feed", func(t *testing.T) {
		core.SetListenChannelsOverride([]string{"extra:timeline"})
		assertFeedOpensIndependently(t, "Extra", "extra:timeline")
	})
}

func assertFeedOpensIndependently(t *testing.T, source, channel string) {
	t.Helper()
	ch := make(chan string, 1)
	r := testRouter(t, &scriptProvider{reply: l1Down})
	owner := publicPost(source, channel, "user-a", "status-x", "post from A", "trace-x")
	// Match BeginL2: the running pipeline is marked from the same turn identity
	// the router will use for the next post.
	ownerTurn := TurnOf(owner)
	r.Registry().Add(Run{
		ID: "trace-x", BotID: "bot", Key: ConversationKey(owner), TraceID: "trace-x",
		Listen: ownerTurn.Listen, ReplyTarget: ownerTurn.ReplyTarget, Interrupt: ch,
	})
	incoming := publicPost(source, channel, "user-b", "status-y", "post from B", "trace-y")
	d := r.Route(context.Background(), incoming)
	if d.Action != ActionOpen {
		t.Fatalf("decision = %+v, want an independent open", d)
	}
	select {
	case got := <-ch:
		t.Fatalf("injected %q", got)
	default:
	}
}

// TestBeginL2MarksPublicPostSoItCannotBePreempted locks the registration
// path: a feed post that entered execution through BeginL2 rejects a later
// preempt even when the caller does not repeat the listen flag.
func TestBeginL2MarksPublicPostSoItCannotBePreempted(t *testing.T) {
	registerPublicFeeds(t)
	r := testRouter(t, &scriptProvider{reply: l1Down})
	owner := publicPost("Misskey", "misskey:timeline", "user-a", "status-x", "post from A", "trace-x")
	interrupt := make(chan string, 1)
	ctx := core.WithInterruptChannel(context.Background(), interrupt)
	finish := r.BeginL2(ctx, owner)
	defer finish()
	if _, err := r.Registry().PreemptLatest(ConversationKey(owner), "trace-y", "post from B", Turn{}); err == nil {
		t.Fatal("BeginL2 must mark a public post so a later preempt cannot join it")
	}
	select {
	case got := <-interrupt:
		t.Fatalf("injected %q", got)
	default:
	}
}

// TestDirectChatFallbackStillPreempts keeps 1:1 follow-ups on the running
// pipeline. Those messages share a chat, and a different per-note reply_target
// must not disable preemption.
func TestDirectChatFallbackStillPreempts(t *testing.T) {
	registerPublicFeeds(t)
	ch := make(chan string, 1)
	r := testRouter(t, &scriptProvider{reply: l1Down})
	owner := core.NewEnvelope(core.Message{
		ID: "note-a", BotID: "bot", Source: "Mastodon", Channel: "acct-user",
		UserID: "acct-user", Text: "first", TraceID: "trace-a",
		Metadata: map[string]any{"reply_target": "note-a"},
	})
	r.Registry().Add(Run{
		ID: "trace-a", BotID: "bot", Key: ConversationKey(owner), TraceID: "trace-a",
		Interrupt: ch,
	})
	next := core.NewEnvelope(core.Message{
		ID: "note-b", BotID: "bot", Source: "Mastodon", Channel: "acct-user",
		UserID: "acct-user", Text: "second thought", TraceID: "trace-b",
		Metadata: map[string]any{"reply_target": "note-b"},
	})
	d := r.Route(context.Background(), next)
	if d.Action != ActionPreempt || d.Target != "trace-a" {
		t.Fatalf("direct follow-up should preempt, got %+v", d)
	}
	select {
	case got := <-ch:
		if got != "second thought" {
			t.Fatalf("injected %q", got)
		}
	default:
		t.Fatal("direct follow-up was not injected")
	}
}
