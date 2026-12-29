package fanout_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/fanout"
)

func TestChannelOfTopic(t *testing.T) {
	for topic, want := range map[string]string{
		"chat.global":                   "global",
		"chat.party:abc":                "party:abc",
		"chat.typing.party:abc":         "party:abc",
		"chat.typing.global":            "global",
		fanout.TypingTopic("match:m-1"): "match:m-1",
	} {
		got, kind, ok := fanout.ChannelOfTopic(topic)
		wantKind := fanout.WakeMessages
		if strings.HasPrefix(topic, fanout.TypingTopicPrefix) {
			wantKind = fanout.WakeTyping
		}
		if !ok || got != want || kind != wantKind {
			t.Errorf("ChannelOfTopic(%q) = %q, %v, %v; want %q, %v", topic, got, kind, ok, want, wantKind)
		}
	}
	for _, topic := range []string{"", "chat.", "chat.typing.", "other.global"} {
		if got, _, ok := fanout.ChannelOfTopic(topic); ok {
			t.Errorf("ChannelOfTopic(%q) = %q, want none", topic, got)
		}
	}
}

func TestHubWakesOnlyTheChannelsWaiters(t *testing.T) {
	hub := fanout.NewHub()
	a, cancelA := hub.Watch("party:a")
	b, cancelB := hub.Watch("party:b")
	defer cancelB()

	hub.Notify("party:a")
	hub.Notify("party:a") // a second wake coalesces into the one already pending
	select {
	case <-a:
	default:
		t.Fatal("the waiter on party:a was not woken")
	}
	select {
	case <-a:
		t.Error("two notifications queued two wakes")
	default:
	}
	select {
	case <-b:
		t.Error("a notification for party:a woke party:b")
	default:
	}

	cancelA()
	if hub.Waiters("party:a") != 0 {
		t.Error("a cancelled registration is still held")
	}
	hub.Notify("party:a") // nobody waiting: harmless
}

func TestMemoryTyping(t *testing.T) {
	now := time.Unix(1000, 0)
	hub := fanout.NewHub()
	m := &fanout.Memory{Hub: hub, Now: func() time.Time { return now }}
	ctx := context.Background()
	wake, cancel := hub.Watch("c")
	defer cancel()

	_ = m.Set(ctx, "c", "p2", true, 5*time.Second)
	_ = m.Set(ctx, "c", "p1", true, 5*time.Second)
	select {
	case <-wake:
	default:
		t.Error("a new typer did not notify")
	}
	got, _ := m.Active(ctx, "c")
	if len(got) != 2 || got[0].Player != "p1" || got[1].Player != "p2" {
		t.Errorf("active %+v", got)
	}

	// A refresh is not a change: nothing is announced.
	select { // (drain the wake the two new typers left)
	case <-wake:
	default:
	}
	_ = m.Set(ctx, "c", "p1", true, 5*time.Second)
	select {
	case <-wake:
		t.Error("a refresh notified")
	default:
	}

	_ = m.Set(ctx, "c", "p1", false, 0)
	select {
	case <-wake:
	default:
		t.Error("a stop did not notify")
	}
	now = now.Add(6 * time.Second)
	if got, _ := m.Active(ctx, "c"); len(got) != 0 {
		t.Errorf("expired entries are still active: %+v", got)
	}
}

// TestValkeyTyping runs the real implementation against a Valkey the operator points at. It is
// skipped without CHAT_TEST_VALKEY_URL: CI for this service opens no Valkey.
func TestValkeyTyping(t *testing.T) {
	url := os.Getenv("CHAT_TEST_VALKEY_URL")
	if url == "" {
		t.Skip("CHAT_TEST_VALKEY_URL is unset")
	}
	v, err := fanout.New(url)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	hub := fanout.NewHub()
	go v.Subscribe(ctx, hub, nil)
	wake, cancel := hub.Watch("party:typing-test")
	defer cancel()
	time.Sleep(300 * time.Millisecond) // let the subscription establish

	if err := v.Set(ctx, "party:typing-test", "p1", true, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	case <-time.After(2 * time.Second):
		t.Error("the typing notification did not reach the hub")
	}
	got, err := v.Active(ctx, "party:typing-test")
	if err != nil || len(got) != 1 || got[0].Player != "p1" {
		t.Fatalf("active %+v, %v", got, err)
	}
	if err := v.Set(ctx, "party:typing-test", "p1", false, 0); err != nil {
		t.Fatal(err)
	}
	if got, _ := v.Active(ctx, "party:typing-test"); len(got) != 0 {
		t.Errorf("after stop: %+v", got)
	}
}

func TestHubMergesWakeKinds(t *testing.T) {
	hub := fanout.NewHub()
	wake, cancel := hub.Watch("c")
	defer cancel()

	hub.NotifyTyping("c")
	if got := <-wake; got != fanout.WakeTyping {
		t.Errorf("a typing notification woke as %v", got)
	}
	hub.NotifyTyping("c")
	hub.Notify("c") // a message wake must survive a pending typing wake
	if got := <-wake; got != fanout.WakeMessages|fanout.WakeTyping {
		t.Errorf("merged wake = %v", got)
	}
}
