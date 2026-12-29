package api

// Event fan-out across Session copies (design/39-proxy-fleet-and-event-fanout.md §2):
// two copies in one process, sharing the Postgres schema and the Valkey instance and
// nothing else. Each copy has its own Valkey client, its own subscription and its own
// hub, as two containers would. A write handled by copy A must wake a long-poll held on
// copy B promptly, and with B's subscription down the poll must still be answered by
// B's fallback re-reads.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/events"
)

// copyB is the second Session copy: its own Valkey client and hub, the long-poll only.
type copyB struct {
	evts *events.Client
	hub  *events.Hub
	h    *Handlers
}

// newCopyB starts a second copy against the same Valkey. subscribe false leaves its hub
// without a subscription, which is what a copy looks like while Valkey pub/sub is down.
func newCopyB(t *testing.T, subscribe bool) *copyB {
	t.Helper()
	evts, err := events.New(t.Context(), os.Getenv("SESSION_TEST_VALKEY_URL"))
	if err != nil {
		t.Fatalf("events.New for copy B: %v", err)
	}
	t.Cleanup(evts.Close)
	b := &copyB{evts: evts, hub: events.NewHub()}
	b.h = &Handlers{Events: evts, Hub: b.hub, EventHold: 10 * time.Second}
	if subscribe {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			evts.Subscribe(ctx, b.hub, nil)
			close(done)
		}()
		t.Cleanup(func() {
			cancel()
			<-done
		})
		deadline := time.Now().Add(5 * time.Second)
		for !b.hub.Live() {
			if time.Now().After(deadline) {
				t.Fatal("copy B's subscription never went live")
			}
			time.Sleep(time.Millisecond)
		}
	}
	return b
}

// pollOn starts GET /events?after= for player on copy b and returns the channel its
// answer arrives on, once the poll is held.
func (b *copyB) pollOn(t *testing.T, player string, after int64) <-chan *httptest.ResponseRecorder {
	t.Helper()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, PlayerPrefix+"/events?after="+strconv.FormatInt(after, 10), nil)
		req = req.WithContext(auth.WithIdentity(context.Background(), &auth.Identity{Subject: player}))
		rec := httptest.NewRecorder()
		b.h.For(Route{Method: http.MethodGet, Path: PlayerPrefix + "/events"}).ServeHTTP(rec, req)
		done <- rec
	}()
	waitForWaiters(t, b.hub, 1)
	return done
}

// redeemOnA makes owner and guest friends through copy A's handlers, which writes the
// friendship to Postgres and publishes friend.accepted to both players through A.
func redeemOnA(e *inviteEnv, owner, guest string) {
	e.t.Helper()
	inv := e.invite(owner)
	e.expect(e.redeem(guest, inv.Code), http.StatusOK, "")
}

func eventTypes(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("poll = %d %s", rec.Code, rec.Body)
	}
	var evs []events.Event
	if err := json.Unmarshal(rec.Body.Bytes(), &evs); err != nil {
		t.Fatalf("poll body %q: %v", rec.Body, err)
	}
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Type)
	}
	return out
}

// TestAWriteOnCopyAWakesAPollOnCopyB is P2-3's criterion: the publish happens on A, the
// poll is held on B, and B answers within the same bound a single copy meets.
func TestAWriteOnCopyAWakesAPollOnCopyB(t *testing.T) {
	a := newInviteEnv(t)
	b := newCopyB(t, true)
	owner, guest := a.player(), a.player()

	done := b.pollOn(t, owner, 0)
	start := time.Now()
	redeemOnA(a, owner, guest)

	select {
	case rec := <-done:
		if got := eventTypes(t, rec); len(got) != 1 || got[0] != events.TypeFriendAccepted {
			t.Errorf("copy B answered %v, want [%s]", got, events.TypeFriendAccepted)
		}
		if took := time.Since(start); took > 500*time.Millisecond {
			t.Errorf("copy B answered %v after copy A's write, want well under a second", took)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the poll on copy B was never answered")
	}
}

// TestAPollOnCopyBIsAnsweredWithoutPubSub: B has no subscription (Valkey pub/sub down
// for this copy, or not yet resubscribed). The stored stream is still the truth, so B's
// fallback re-read finds A's event within about one FallbackInterval.
func TestAPollOnCopyBIsAnsweredWithoutPubSub(t *testing.T) {
	a := newInviteEnv(t)
	b := newCopyB(t, false)
	owner, guest := a.player(), a.player()

	done := b.pollOn(t, owner, 0)
	start := time.Now()
	redeemOnA(a, owner, guest)

	select {
	case rec := <-done:
		if got := eventTypes(t, rec); len(got) != 1 || got[0] != events.TypeFriendAccepted {
			t.Errorf("copy B answered %v, want [%s]", got, events.TypeFriendAccepted)
		}
		if took := time.Since(start); took > events.FallbackInterval+time.Second {
			t.Errorf("copy B answered %v after copy A's write, want within about %v", took, events.FallbackInterval)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the poll on copy B was never answered without pub/sub")
	}
}
