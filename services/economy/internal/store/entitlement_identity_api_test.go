package store_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/players"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// This lives in the store tests' binary on purpose: it needs the shared test database, and the
// packages that use it must not run against it at the same time.

// fakeSession is Session's per-player read: it knows the ids in `known`, answers 404
// player_not_found for the rest, and can be told to fail.
type fakeSession struct {
	known  map[string]bool
	status int // when non-zero, every request answers it
	srv    *httptest.Server
	asked  int
	gotKey string
}

func newFakeSession(t *testing.T) *fakeSession {
	t.Helper()
	s := &fakeSession{known: map[string]bool{}}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.asked++
		s.gotKey = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		if s.status != 0 {
			w.WriteHeader(s.status)
			_, _ = w.Write([]byte(`{"error":{"code":"internal_error"}}`))
			return
		}
		if s.known[r.URL.Path[len("/internal/session/players/"):]] {
			_, _ = w.Write([]byte(`{"player_id":"x"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"player_not_found","message":"no such player"}}`))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// TestMintOverRealStoreAndRealSessionClient is the whole player-validity path but for Session's own
// handler: the route, the real store on Postgres and the real HTTP client against a server that
// speaks Session's contract. (Session's side of the contract, the key admission, is covered in
// services/session.)
func TestMintOverRealStoreAndRealSessionClient(t *testing.T) {
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	set, err := rules.LoadEnvWithEntitlements("coin", "", `{"match.default":[{"currency":"coin","amount":100}]}`, "",
		`{"daily.box":{"mint_limit":{"count":1,"window":"24h"},"classes":["match.default"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	sess := newFakeSession(t)
	keyPath := filepath.Join(t.TempDir(), "session_economy.key")
	if err := os.WriteFile(keyPath, []byte("a-session-economy-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	checker, err := players.New(sess.srv.URL, keyPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ledger := store.NewLedger(db, func() *rules.Set { return set }, nil)
	ent := store.NewEntitlements(db, func() *rules.Set { return set }, ledger).WithPlayers(checker)
	h := api.CreateEntitlement(api.Deps{Entitlements: ent})

	post := func(player uuid.UUID, extra string) *httptest.ResponseRecorder {
		return postEntitlement(h, `{"player_id":"`+player.String()+`","kind":"daily.box","rule":"match.default"`+extra+`}`)
	}
	rows := func() int {
		var n int
		if err := db.Pool.QueryRow(ctx, `SELECT count(*)::int FROM entitlement`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// A made-up id: 404, and no row.
	if rec := post(uuid.New(), ""); rec.Code != http.StatusNotFound || errCode(t, rec) != "player_not_found" {
		t.Fatalf("made-up player: %d %s", rec.Code, rec.Body.String())
	}
	if rows() != 0 {
		t.Fatal("a row was recorded for a player identity does not know")
	}

	real := uuid.New()
	sess.known[real.String()] = true
	if rec := post(real, `,"key":"k-1"`); rec.Code != http.StatusOK {
		t.Fatalf("known player: %d %s", rec.Code, rec.Body.String())
	}
	if sess.gotKey != "Bearer a-session-economy-key" {
		t.Errorf("session saw Authorization %q", sess.gotKey)
	}
	// The guards run behind the identity check: same player, second mint in the window.
	if rec := post(real, `,"key":"k-2"`); rec.Code != http.StatusTooManyRequests || errCode(t, rec) != "mint_limited" {
		t.Fatalf("second mint: %d %s", rec.Code, rec.Body.String())
	}
	if rows() != 1 {
		t.Fatalf("%d rows, want 1", rows())
	}

	// Session down: 503 and nothing minted, even for a player it knew a moment ago.
	sess.status = http.StatusInternalServerError
	other := uuid.New()
	sess.known[other.String()] = true
	if rec := post(other, ""); rec.Code != http.StatusServiceUnavailable || errCode(t, rec) != "identity_unavailable" {
		t.Fatalf("session 500: %d %s", rec.Code, rec.Body.String())
	}
	sess.srv.Close()
	if rec := post(other, ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("session unreachable: %d %s", rec.Code, rec.Body.String())
	}
	if rows() != 1 {
		t.Fatalf("%d rows after session failures, want still 1", rows())
	}
}

func postEntitlement(h http.HandlerFunc, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, api.InternalPrefix+"/entitlements", strings.NewReader(body)))
	return rec
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return body.Error.Code
}
