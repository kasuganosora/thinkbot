package mastodon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kasuganosora/thinkbot/agent/core"
	"github.com/kasuganosora/thinkbot/agent/inbound"
)

// receiveOne waits for the next inbound message delivered by handleStatus.
func receiveOne(t *testing.T, ing *inbound.Ingress) core.Message {
	t.Helper()
	select {
	case env := <-ing.C():
		return env.Message
	case <-time.After(2 * time.Second):
		t.Fatal("handleStatus did not deliver a message to ingress")
	}
	return core.Message{}
}

func pureBoostStatus(id string) *Status {
	return &Status{
		ID:         id,
		CreatedAt:  "2026-01-01T00:00:00Z",
		Content:    "",
		Visibility: VisibilityPublic,
		Account:    Account{ID: "acct-booster", Username: "booster", Acct: "booster"},
		Reblog: &Status{
			ID:         id + "-orig",
			Content:    "<p>original post body</p>",
			Visibility: VisibilityPublic,
			Account:    Account{ID: "acct-author", Username: "author", Acct: "author"},
		},
	}
}

func pureRenoteFlag(msg core.Message) bool {
	v, _ := msg.Metadata[core.MetaIsPureRenote].(bool)
	return v
}

// TestTimelinePureBoostKeepsBoostAttribution verifies that a timeline pure
// boost is labeled as a boost of the original author instead of being shown
// as the booster's own post.
func TestTimelinePureBoostKeepsBoostAttribution(t *testing.T) {
	c := newTestChannel()
	ing := testMastodonIngress(t)
	c.ingress = ing

	c.handleStatus(context.Background(), pureBoostStatus("b1"), "timeline", false, "")
	msg := receiveOne(t, ing)

	if !strings.Contains(msg.Text, "[Boost from @author: original post body]") {
		t.Errorf("pure boost text lacks explicit boost attribution: %q", msg.Text)
	}
	if strings.Contains(msg.Text, "[Timeline] @booster: original post body") {
		t.Errorf("pure boost is presented as the booster's own post: %q", msg.Text)
	}
	if !strings.HasPrefix(msg.Text, "[Timeline] @booster: [Boost from @author:") {
		t.Errorf("timeline pure boost should name the booster only as the booster: %q", msg.Text)
	}
	if pure, _ := msg.Metadata["is_pure_reblog"].(bool); !pure {
		t.Errorf("is_pure_reblog = %v, want true", msg.Metadata["is_pure_reblog"])
	}
}

// TestPureBoostOutsideTimelineKeepsBoostAttribution covers a pure boost that
// arrives through a mention notification: attribution must still be explicit.
func TestPureBoostOutsideTimelineKeepsBoostAttribution(t *testing.T) {
	c := newTestChannel()
	ing := testMastodonIngress(t)
	c.ingress = ing

	c.handleStatus(context.Background(), pureBoostStatus("b2"), "mention", true, "n1")
	msg := receiveOne(t, ing)

	if !strings.Contains(msg.Text, "[Boost from @author: original post body]") {
		t.Errorf("pure boost text lacks explicit boost attribution: %q", msg.Text)
	}
	if pureRenoteFlag(msg) {
		t.Errorf("mention-notification pure boost must not be suppressed")
	}
}

// TestTimelinePureBoostSuppressesProactiveReply verifies that a timeline pure
// boost sets the shared pure-renote marker, which the pure-renote enricher
// turns into a hard reply suppression.
func TestTimelinePureBoostSuppressesProactiveReply(t *testing.T) {
	c := newTestChannel()
	ing := testMastodonIngress(t)
	c.ingress = ing

	c.handleStatus(context.Background(), pureBoostStatus("b3"), "timeline", false, "")
	msg := receiveOne(t, ing)

	if !pureRenoteFlag(msg) {
		t.Errorf("timeline pure boost: metadata[%q] = %v, want true", core.MetaIsPureRenote, msg.Metadata[core.MetaIsPureRenote])
	}
}

// TestNonBoostStatusesAreUnaffected checks that ordinary timeline posts,
// direct mentions, replies, and quote boosts keep their previous formatting
// and are never marked for pure-renote suppression.
func TestNonBoostStatusesAreUnaffected(t *testing.T) {
	cases := []struct {
		name       string
		status     *Status
		eventType  string
		mentioned  bool
		wantPrefix string
		wantAbsent string
	}{
		{
			name: "normal timeline post",
			status: &Status{
				ID: "s1", Content: "<p>hello timeline</p>", Visibility: VisibilityPublic,
				Account: Account{ID: "acct-alice", Username: "alice", Acct: "alice"},
			},
			eventType:  "timeline",
			wantPrefix: "[Timeline] @alice: hello timeline",
			wantAbsent: "[Boost from",
		},
		{
			name: "direct mention",
			status: &Status{
				ID: "s2", Content: "<p>hey bot</p>", Visibility: VisibilityPublic,
				Account: Account{ID: "acct-bob", Username: "bob", Acct: "bob"},
			},
			eventType:  "mention",
			mentioned:  true,
			wantPrefix: "hey bot",
			wantAbsent: "[Timeline]",
		},
		{
			name: "normal reply on timeline",
			status: &Status{
				ID: "s3", Content: "<p>a reply</p>", Visibility: VisibilityPublic,
				InReplyToID: "s0",
				Account:     Account{ID: "acct-carol", Username: "carol", Acct: "carol"},
			},
			eventType:  "timeline",
			wantPrefix: "[Timeline] @carol: a reply",
			wantAbsent: "[Boost from",
		},
		{
			name: "quote boost with commentary",
			status: &Status{
				ID: "s4", Content: "<p>my comment</p>", Visibility: VisibilityPublic,
				Account: Account{ID: "acct-booster", Username: "booster", Acct: "booster"},
				Reblog: &Status{
					ID: "s4-orig", Content: "<p>quoted body</p>",
					Account: Account{ID: "acct-author", Username: "author", Acct: "author", DisplayName: "author"},
				},
			},
			eventType:  "timeline",
			wantPrefix: "[Timeline] @booster: [Boost from author: quoted body]\nmy comment",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestChannel()
			ing := testMastodonIngress(t)
			c.ingress = ing

			c.handleStatus(context.Background(), tc.status, tc.eventType, tc.mentioned, "")
			msg := receiveOne(t, ing)

			if !strings.HasPrefix(msg.Text, tc.wantPrefix) {
				t.Errorf("text = %q, want prefix %q", msg.Text, tc.wantPrefix)
			}
			if tc.wantAbsent != "" && strings.Contains(msg.Text, tc.wantAbsent) {
				t.Errorf("text = %q, should not contain %q", msg.Text, tc.wantAbsent)
			}
			if pureRenoteFlag(msg) {
				t.Errorf("metadata[%q] = true, want unset or false", core.MetaIsPureRenote)
			}
		})
	}
}
