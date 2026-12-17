package core

import "testing"

func TestIsSharedFeedIgnoresDigestOverride(t *testing.T) {
	RegisterListenChannel("mastodon:timeline")
	SetListenChannelsOverride([]string{})
	t.Cleanup(func() { SetListenChannelsOverride(nil) })
	if IsListenChannel("mastodon:timeline") {
		t.Fatal("empty override disables digest membership")
	}
	if !IsSharedFeed("mastodon:timeline") {
		t.Fatal("registered timeline stays a shared feed")
	}
	SetListenChannelsOverride([]string{"extra:timeline"})
	if !IsSharedFeed("extra:timeline") {
		t.Fatal("override-only feed is shared")
	}
	if !IsSharedFeed("mastodon:timeline") {
		t.Fatal("registered timeline stays shared beside an override")
	}
	if IsSharedFeed("acct-user") {
		t.Fatal("direct channel is not a shared feed")
	}
}
