package chat_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/chat"
	"github.com/otomo-live/otomo/services/chat/internal/economy"
	"github.com/otomo-live/otomo/services/chat/internal/rules"
	"github.com/otomo-live/otomo/services/chat/internal/session"
	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// These tests drive the real clients against stub servers instead of the fakes in
// service_test.go. That is the difference that matters after a platform change: the decision in
// internal/chat was already tested, but whether a match channel asks the Matchmaker (and not
// Session), on which path, with which key, and what it does when the answer is a 5xx instead of
// a roster — those are properties of the wiring, and a fake answer can hide every one of them.

const (
	matchKey    = "matchmaker-chat-key-for-the-test"
	partyKey    = "session-chat-key-for-the-test"
	economyKey  = "economy-chat-key-for-the-test"
	itemOwned   = "item.attachment.owned"
	itemMissing = "item.attachment.unowned"
)

// recorder is a stub internal listener: it records the path and the Authorization header of every
// call, and answers with one handler.
type recorder struct {
	mu     sync.Mutex
	paths  []string
	auth   []string
	server *httptest.Server
}

func newRecorder(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *recorder {
	t.Helper()
	rec := &recorder{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.paths = append(rec.paths, r.URL.Path)
		rec.auth = append(rec.auth, r.Header.Get("Authorization"))
		rec.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(rec.server.Close)
	return rec
}

// calls is how many requests the stub answered, and a copy of what it saw.
func (r *recorder) calls() ([]string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...), append([]string(nil), r.auth...)
}

// wired builds a Service whose membership and ownership are HTTP clients over the given stubs,
// so one test covers the decision and the request that carries it.
func wired(t *testing.T, membership chat.Membership, ownership chat.Ownership) (*chat.Service, *memStore) {
	t.Helper()
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	st := newMemStore(func() time.Time { return now })
	doc := &rules.Rules{
		MaxLength:         140,
		Attachments:       rules.Attachments{Items: []string{itemOwned, itemMissing}, WithoutText: true},
		RetentionMessages: 500,
		Rate:              rules.Rate{Messages: 50, WindowSeconds: 10, Burst: 50},
		Expiry:            rules.Expiry{PartySeconds: 3600, MatchSeconds: 600},
	}
	// A zero cache TTL disables the membership cache, so every request below is audible to the
	// stub: the point is the request, not the caching (which internal/chat tests separately).
	svc := chat.New(st, membership, ownership, &fakePublisher{}, func() *rules.Rules { return doc }, 0)
	svc.Now = func() time.Time { return now }
	return svc, st
}

// TestMatchChannelAdmitsAMemberAndRefusesAStranger is a match channel's whole audience rule, over
// the wire: the Matchmaker's roster is what decides, the read goes to its match roster route with
// chat's own key, and Session is not asked at all — a match's roster outlives the party that
// formed it, so Session cannot answer.
func TestMatchChannelAdmitsAMemberAndRefusesAStranger(t *testing.T) {
	matchmaker := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"match_id":%q,"player_ids":[%q]}`, matchID, alice)
	})
	var sessionAsked bool
	sessionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessionAsked = true
		t.Errorf("a match channel asked Session at %s; a match's roster is the Matchmaker's", r.URL.Path)
	}))
	defer sessionSrv.Close()

	svc, _ := wired(t, session.Membership{
		Party: session.New(sessionSrv.URL, partyKey, 0),
		Match: session.NewMatchmaker(matchmaker.server.URL, matchKey, 0),
	}, nil)

	ch, err := svc.Resolve(context.Background(), alice, store.KindMatch, matchID, "Match")
	if err != nil {
		t.Fatalf("open a match channel as a player the roster names: %v", err)
	}
	if _, _, err := svc.Send(context.Background(), alice, ch.ID, "gg", "", "k1"); err != nil {
		t.Fatalf("a member's send: %v", err)
	}
	if _, err := svc.Read(context.Background(), bob, ch.ID, 0, 100); err == nil {
		t.Fatal("a player the roster does not name read the match channel")
	} else {
		refusal(t, err, 403, chat.CodeNotAMember)
	}

	wantPath := "/internal/matchmaker/matches/" + matchID + "/players"
	paths, auth := matchmaker.calls()
	if len(paths) != 3 {
		t.Fatalf("the matchmaker saw %d calls (open, send, stranger's read), want 3: %v", len(paths), paths)
	}
	for i := range paths {
		if paths[i] != wantPath {
			t.Errorf("call %d went to %q, want %q", i+1, paths[i], wantPath)
		}
		if auth[i] != "Bearer "+matchKey {
			t.Errorf("call %d presented %q, want the matchmaker key", i+1, auth[i])
		}
	}
	if sessionAsked {
		t.Error("a match channel consulted Session")
	}
}

// TestAttachmentSendAdmitsAnOwnedItemAndRefusesAnUnownedOne is the attachment rule over the wire:
// the declared item the player holds is stored, the declared item the player does not hold is
// refused, and Economy is asked about each one on its ownership route with chat's key.
func TestAttachmentSendAdmitsAnOwnedItemAndRefusesAnUnownedOne(t *testing.T) {
	econ := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		owned := r.URL.Path == "/internal/economy/players/"+alice+"/items/"+itemOwned
		_, _ = fmt.Fprintf(w, `{"player_id":%q,"item_id":%q,"owned":%t}`, alice, r.URL.Path[len("/internal/economy/players/"+alice+"/items/"):], owned)
	})

	svc, st := wired(t, nil, economy.New(econ.server.URL, economyKey, 0))
	ch, err := svc.Resolve(context.Background(), alice, store.KindGlobal, "", "Global")
	if err != nil {
		t.Fatalf("open the global channel: %v", err)
	}

	if _, _, err := svc.Send(context.Background(), alice, ch.ID, "", itemOwned, "k1"); err != nil {
		t.Fatalf("a send carrying an item the player owns: %v", err)
	}
	_, _, err = svc.Send(context.Background(), alice, ch.ID, "", itemMissing, "k2")
	refusal(t, err, 422, chat.CodeAttachmentNotOwned)
	if n := st.appendsTo(); n != 1 {
		t.Errorf("%d messages stored, want 1: the refused attachment must not be written", n)
	}

	want := []string{
		"/internal/economy/players/" + alice + "/items/" + itemOwned,
		"/internal/economy/players/" + alice + "/items/" + itemMissing,
	}
	paths, auth := econ.calls()
	if len(paths) != len(want) {
		t.Fatalf("economy saw %d calls, want %d: %v", len(paths), len(want), paths)
	}
	for i := range want {
		if paths[i] != want[i] {
			t.Errorf("call %d went to %q, want %q", i+1, paths[i], want[i])
		}
		if auth[i] != "Bearer "+economyKey {
			t.Errorf("call %d presented %q, want the economy key", i+1, auth[i])
		}
	}
}

// TestMatchmakerOutageIsUnavailableNotANonMember is the distinction the whole fail-closed rule
// rests on. A 5xx says nothing about who was in the match, so it must not become not_a_member
// (403, a final refusal the player cannot act on) — it is membership_unavailable (503), which an
// adapter can surface as "try again" and which never admits anyone.
func TestMatchmakerOutageIsUnavailableNotANonMember(t *testing.T) {
	matchmaker := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"restarting"}}`))
	})

	svc, st := wired(t, session.Membership{
		Party: session.New("http://session:8081", partyKey, 0),
		Match: session.NewMatchmaker(matchmaker.server.URL, matchKey, 0),
	}, nil)
	// The channel exists — it was opened while the Matchmaker was healthy — so the read reaches
	// the client rather than failing on a missing row.
	if _, _, err := st.EnsureChannel(context.Background(), store.KindMatch, matchID, "Match", time.Hour); err != nil {
		t.Fatalf("seed the match channel: %v", err)
	}

	_, err := svc.Read(context.Background(), alice, store.ChannelID(store.KindMatch, matchID), 0, 100)
	refusal(t, err, 503, chat.CodeMembershipUnavailable)
}

// TestEconomyWithoutTheRouteIsUnavailableNotNotOwned is the same distinction on the attachment
// side: Economy answers owned=false (200) for a player who holds nothing, so a 404 means the
// route is not deployed. Refusing the message as not_owned would blame the player for a
// deployment that is behind, and a 500 would report the sender's request as broken.
func TestEconomyWithoutTheRouteIsUnavailableNotNotOwned(t *testing.T) {
	econ := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("404 page not found"))
	})

	svc, st := wired(t, nil, economy.New(econ.server.URL, economyKey, 0))
	ch, err := svc.Resolve(context.Background(), alice, store.KindGlobal, "", "Global")
	if err != nil {
		t.Fatalf("open the global channel: %v", err)
	}

	_, _, err = svc.Send(context.Background(), alice, ch.ID, "", itemOwned, "k1")
	refusal(t, err, 503, chat.CodeOwnershipUnavailable)
	if n := st.appendsTo(); n != 0 {
		t.Errorf("%d messages stored for an unanswerable ownership read, want 0", n)
	}
}
