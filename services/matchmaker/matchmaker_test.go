package main

// The wiring test for placement. formation cannot test this itself: the difference between a
// playable match and a row that never leaves reserving is which Placement runServe puts on the
// worker, and a test that built its own worker would prove nothing about the service. So the test
// builds the worker through the function runServe calls and drives it at a fake Allocator over
// HTTP: if the wiring ever falls back to Unplaced, this fails at the first reservation.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/config"
	"github.com/otomo-live/otomo/services/matchmaker/internal/formation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/rules"
	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// testKey is a key as deploy/scripts/generate-secrets.sh writes one: 32 random bytes, base64url,
// no padding. The value is irrelevant to the Allocator here; what matters is that it is readable.
func testKey(t *testing.T) string {
	t.Helper()
	return base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
}

// writeKey puts a key in a temporary file and returns its path.
func writeKey(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "allocator_matchmaker.key")
	if err := os.WriteFile(path, []byte(testKey(t)+"\n"), 0o600); err != nil {
		t.Fatalf("write the key: %v", err)
	}
	return path
}

// serveConfig is the configuration newWorker needs: what deployment sets, without the database.
func serveConfig(t *testing.T, allocatorURL, keyPath string) config.Config {
	t.Helper()
	return config.Config{
		AllocatorURL:     allocatorURL,
		AllocatorKeyPath: keyPath,
		AllocatorTimeout: time.Second,
		SessionURL:       "http://session:8081",
		SessionKeyPath:   writeKey(t),
		SessionTimeout:   time.Second,
		Region:           "eu-1",
	}
}

// The worker serve runs reserves through the Allocator, with the key from the configured file, and
// writes what it is answered into the formation — rather than the reserving match Unplaced leaves.
func TestNewWorkerPlacesMatchesThroughTheAllocator(t *testing.T) {
	var (
		mu     sync.Mutex
		seen   []*http.Request
		bodies []map[string]any
	)
	allocated := uuid.New().String()
	const descriptor = `{"transport":"photon","region":"eu-1","host":"rooms.eu.example",` +
		`"ports":{"master":5055,"game":5056,"name":5058},"proxied":false}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, r)
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"allocation_id":"`+allocated+`","match_id":"`+body["match_id"].(string)+`",`+
			`"server_id":"room-eu-1","status":"reserved","player_count":8,`+
			`"descriptor":`+descriptor+`,"expires_at":"2026-11-03T12:01:00Z"}`)
	}))
	defer srv.Close()

	keyPath := writeKey(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	series := metrics.New()
	worker, err := newWorker(serveConfig(t, srv.URL, keyPath), nil, nil, nil, formation.NewMetrics(), series, log)
	if err != nil {
		t.Fatalf("newWorker: %v", err)
	}

	// The check that the wiring is the real placement: Unplaced would answer here and reserve
	// nothing, so a worker built with it would never reach the fake Allocator below.
	if _, ok := worker.Placement.(formation.Placer); !ok {
		t.Fatalf("Placement is %T, want the allocator-backed formation.Placer", worker.Placement)
	}

	matchID := uuid.New().String()
	placement, err := worker.Placement.Reserve(context.Background(), formation.ReserveRequest{
		MatchID:   matchID,
		Transport: "photon",
		Parties:   []formation.Party{{PartySize: 4}, {PartySize: 4}},
	})
	if err != nil {
		t.Fatalf("Reserve through the worker's placement: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 {
		t.Fatalf("allocator requests = %d, want 1", len(seen))
	}
	if seen[0].URL.Path != "/internal/matches" {
		t.Fatalf("path = %s, want /internal/matches", seen[0].URL.Path)
	}
	if got := seen[0].Header.Get("Authorization"); got != "Bearer "+testKey(t) {
		t.Fatalf("authorization = %q, want the key from %s", got, keyPath)
	}
	if bodies[0]["match_id"] != matchID || bodies[0]["player_count"] != float64(8) || bodies[0]["transport"] != "photon" {
		t.Fatalf("body = %v, want match %s, 8 players, transport photon", bodies[0], matchID)
	}
	if placement.AllocationID != allocated || placement.Transport != "photon" || placement.Region != "eu-1" {
		t.Fatalf("placement = %+v, want the reservation and its descriptor", placement)
	}
	if !strings.Contains(string(placement.Descriptor), `"host":"rooms.eu.example"`) {
		t.Fatalf("descriptor = %s, want the descriptor the allocator sent", placement.Descriptor)
	}

	// The §10 series are the service's own: the worker writes them, and the reservation it just
	// made is counted as created (03-matchmaker §10, matchmaker_allocator_calls_total).
	if worker.Series != series {
		t.Fatal("the worker does not write the series the service registers")
	}
	reg := prometheus.NewRegistry()
	reg.MustRegister(series.Collectors()...)
	if n, err := testutil.GatherAndCount(reg, "matchmaker_allocator_calls_seconds"); err != nil || n != 1 {
		t.Fatalf("allocator call timings = %d, %v; want the one call", n, err)
	}
	want := `
# HELP matchmaker_allocator_calls_total Reservation calls to the Allocator by result (created, existing, no_capacity, error), retries included.
# TYPE matchmaker_allocator_calls_total counter
matchmaker_allocator_calls_total{result="created"} 1
matchmaker_allocator_calls_total{result="error"} 0
matchmaker_allocator_calls_total{result="existing"} 0
matchmaker_allocator_calls_total{result="no_capacity"} 0
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "matchmaker_allocator_calls_total"); err != nil {
		t.Fatal(err)
	}
}

// The repair pass serve runs works from the service's own store, asks the Allocator through the
// matchmaker's key, tells parties through Session, and runs on the configured timings.
func TestNewRepairIsWiredToTheService(t *testing.T) {
	cfg := serveConfig(t, "http://allocator:8080", writeKey(t))
	cfg.RepairInterval, cfg.RepairMinAge = 7*time.Second, 2*time.Minute
	db := &store.DB{}
	allocator := allocation.New(cfg.AllocatorURL, testKey(t), time.Second)
	sessions := session.New(cfg.SessionURL, testKey(t), time.Second)
	series := metrics.New()

	w := newRepair(cfg, db, allocator, sessions, series, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if w.Store != db || w.Allocator != allocator || w.Returns != sessions || w.Metrics != series {
		t.Fatalf("repair worker = %+v, want the service's store, allocator, session client and series", w)
	}
	if w.Interval != 7*time.Second || w.MinAge != 2*time.Minute {
		t.Fatalf("timings = %v %v, want the configured 7s and 2m", w.Interval, w.MinAge)
	}
}

// A missing key file stops the start. If this returned a worker, the service would boot healthy and
// fail every reservation with a 401 the Allocator sends.
func TestNewWorkerRefusesAMissingAllocatorKey(t *testing.T) {
	cfg := serveConfig(t, "http://allocator:8080", filepath.Join(t.TempDir(), "absent.key"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	worker, err := newWorker(cfg, nil, nil, nil, formation.NewMetrics(), nil, log)
	if err == nil {
		t.Fatalf("newWorker returned a worker (%+v) with no key file", worker)
	}
	if !strings.Contains(err.Error(), "allocator key") {
		t.Fatalf("error = %v, want it to name the allocator key", err)
	}
}

// The timeout half of the wiring (R15): the worker serve builds tells a timed-out party's members
// through Session's event route, with the key from the configured file, and forms against the
// rules it was handed rather than any policy of its own.
func TestNewWorkerTellsTimedOutPartiesThroughSession(t *testing.T) {
	partyID := uuid.New().String()
	players := []string{uuid.New().String(), uuid.New().String()}
	var (
		mu     sync.Mutex
		events []map[string]any
		moves  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"party_id":"`+partyID+`","leader_id":"`+players[0]+`",`+
				`"players":["`+players[0]+`","`+players[1]+`"],"size":2,"revision":9}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/state") {
			var move map[string]any
			_ = json.NewDecoder(r.Body).Decode(&move)
			mu.Lock()
			moves = append(moves, r.URL.Path+" "+move["from"].(string)+">"+move["to"].(string))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		events = append(events, map[string]any{"path": r.URL.Path, "auth": r.Header.Get("Authorization"), "body": body})
		mu.Unlock()
		_, _ = io.WriteString(w, `{"seq":1}`)
	}))
	defer srv.Close()

	cfg := serveConfig(t, "http://allocator:8080", writeKey(t))
	cfg.SessionURL = srv.URL
	loaded := &rules.Rules{DefaultPool: "default"}
	worker, err := newWorker(cfg, nil, nil, func() *rules.Rules { return loaded }, formation.NewMetrics(), nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newWorker: %v", err)
	}
	if worker.Rules == nil || worker.Rules() != loaded {
		t.Fatal("the worker does not form against the rules it was handed")
	}
	timeouts, ok := worker.Timeouts.(formation.SessionTimeouts)
	if !ok {
		t.Fatalf("Timeouts is %T, want the Session-backed formation.SessionTimeouts", worker.Timeouts)
	}
	if err := timeouts.TimedOut(context.Background(), partyID); err != nil {
		t.Fatalf("TimedOut: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(moves) != 1 || moves[0] != "/internal/session/parties/"+partyID+"/state queued>forming" {
		t.Fatalf("moves = %v, want the party moved queued > forming once", moves)
	}
	if len(events) != 2 {
		t.Fatalf("events = %d, want one per member", len(events))
	}
	for i, ev := range events {
		body := ev["body"].(map[string]any)
		payload := body["payload"].(map[string]any)
		if ev["path"] != "/internal/session/events" || ev["auth"] != "Bearer "+testKey(t) ||
			body["player_id"] != players[i] || body["type"] != "match.failed" ||
			payload["reason"] != "timeout" || payload["party_id"] != partyID || payload["revision"] != float64(9) {
			t.Fatalf("event %d = %v, want match.failed{timeout} for %s at revision 9", i, ev, players[i])
		}
	}
}

// The roster half of the wiring: the worker serve builds reads players from Session, with the key
// from the configured file, rather than shipping NoRoster. A regression to NoRoster would fail
// here at the type assert, and one to a hand-built client would fail at the fake Session.
func TestNewWorkerReadsRostersThroughSession(t *testing.T) {
	partyID := uuid.New().String()
	players := []string{uuid.New().String(), uuid.New().String()}
	var (
		mu    sync.Mutex
		paths []string
		auth  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		auth = append(auth, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"party_id":"`+partyID+`","leader_id":"`+players[0]+`",`+
			`"players":["`+players[0]+`","`+players[1]+`"],"size":2,"revision":4}`)
	}))
	defer srv.Close()

	cfg := serveConfig(t, "http://allocator:8080", writeKey(t))
	cfg.SessionURL = srv.URL
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	worker, err := newWorker(cfg, nil, nil, nil, formation.NewMetrics(), nil, log)
	if err != nil {
		t.Fatalf("newWorker: %v", err)
	}

	// The check that the wiring is the real roster: NoRoster names nobody, and a worker built with
	// it records no match_player rows in production.
	roster, ok := worker.Roster.(formation.SessionRoster)
	if !ok {
		t.Fatalf("Roster is %T, want the Session-backed formation.SessionRoster", worker.Roster)
	}
	got, err := roster.Players(context.Background(), partyID)
	if err != nil {
		t.Fatalf("Players through the worker's roster: %v", err)
	}
	if len(got) != 2 || got[0] != players[0] || got[1] != players[1] {
		t.Fatalf("players = %v, want %v", got, players)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 1 || paths[0] != "/internal/session/parties/"+partyID+"/roster" {
		t.Fatalf("session paths = %v, want the roster route for %s", paths, partyID)
	}
	if auth[0] != "Bearer "+testKey(t) {
		t.Fatalf("authorization = %q, want the key from the configured file", auth[0])
	}
}

// A missing Session key stops the start, like the Allocator's: the worker cannot read a roster, so
// every formation would fail after claiming its parties.
func TestNewWorkerRefusesAMissingSessionKey(t *testing.T) {
	cfg := serveConfig(t, "http://allocator:8080", writeKey(t))
	cfg.SessionKeyPath = filepath.Join(t.TempDir(), "absent.key")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	worker, err := newWorker(cfg, nil, nil, nil, formation.NewMetrics(), nil, log)
	if err == nil {
		t.Fatalf("newWorker returned a worker (%+v) with no session key file", worker)
	}
	if !strings.Contains(err.Error(), "session key") {
		t.Fatalf("error = %v, want it to name the session key", err)
	}
}

// The Allocator's end is wired to the formed matches and to Session: without either, its callback
// would answer 500 forever or free parties nobody is told about.
func TestInternalDepsWireTheAllocatorsEnd(t *testing.T) {
	db := &store.DB{}
	sessions := session.New("http://session:8081", testKey(t), time.Second)
	series := metrics.New()
	d := internalDeps(nil, db, sessions, series, nil)
	if placed, ok := d.Placed.(*store.DB); !ok || placed != db {
		t.Fatalf("Placed is %T, want the service's database", d.Placed)
	}
	if returns, ok := d.Returns.(*session.Client); !ok || returns != sessions {
		t.Fatalf("Returns is %T, want the service's Session client", d.Returns)
	}
	// The end it counts is counted on the series the service registers (03-matchmaker §10).
	if d.Series != series {
		t.Fatal("the Allocator's end does not count on the service's series")
	}
}

// The player routes serve with the service's own Session client for both the roster and the
// party's moves, its Allocator client for a reconnecting player's credential, and the wait
// override formation uses. Without States the queue and Session would disagree; without Tickets a
// reconnect would be a 500.
func TestPlayerDepsWireSessionAndTheAllocator(t *testing.T) {
	sessions := session.New("http://session:8081", testKey(t), time.Second)
	allocator := allocation.New("http://allocator:8080", testKey(t), time.Second)
	queue := &store.Queue{DB: &store.DB{}}
	cfg := config.Config{QueueMaxWait: 20 * time.Second}
	loaded := &rules.Rules{DefaultPool: "default"}

	d := playerDeps(cfg, queue, sessions, allocator, func() *rules.Rules { return loaded })
	if d.Queue != queue || d.Rules == nil || d.Rules() != loaded || d.MaxWait != 20*time.Second {
		t.Fatalf("deps = %+v, want the service's queue, rules and wait override", d)
	}
	if got, ok := d.Roster.(*session.Client); !ok || got != sessions {
		t.Fatalf("Roster is %T, want the service's Session client", d.Roster)
	}
	if got, ok := d.States.(*session.Client); !ok || got != sessions {
		t.Fatalf("States is %T, want the service's Session client", d.States)
	}
	if got, ok := d.Tickets.(*allocation.Client); !ok || got != allocator {
		t.Fatalf("Tickets is %T, want the service's Allocator client", d.Tickets)
	}
}

// The worker serve builds moves a written match's parties into it through Session.
func TestNewWorkerMovesMatchedPartiesThroughSession(t *testing.T) {
	worker, err := newWorker(serveConfig(t, "http://allocator:8080", writeKey(t)), nil, nil, nil, formation.NewMetrics(), nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newWorker: %v", err)
	}
	found, ok := worker.Found.(formation.SessionMatches)
	if !ok || found.Client == nil {
		t.Fatalf("Found is %T (%+v), want the Session-backed formation.SessionMatches", worker.Found, worker.Found)
	}
}
