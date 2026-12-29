package fanout_test

import (
	"testing"

	"github.com/otomo-live/otomo/services/chat/internal/fanout"
)

// TestTopic is the one thing an adapter and this service must agree on without asking each other:
// a message in channel X is published on chat.X. The channel id is derived from the kind and the
// scope, so a party's topic is chat.party:<party id> and the global one is chat.global.
func TestTopic(t *testing.T) {
	for _, tc := range []struct{ channel, want string }{
		{"global", "chat.global"},
		{"party:33333333-3333-4333-8333-333333333333", "chat.party:33333333-3333-4333-8333-333333333333"},
		{"match:44444444-4444-4444-8444-444444444444", "chat.match:44444444-4444-4444-8444-444444444444"},
	} {
		if got := fanout.Topic(tc.channel); got != tc.want {
			t.Errorf("Topic(%q) = %q, want %q", tc.channel, got, tc.want)
		}
	}
}
