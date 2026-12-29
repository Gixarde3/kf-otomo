package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/matchmaker/internal/metrics"
	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
)

const allocationID = "018f4a3e-1c2d-7abc-8def-0000000a110c"

// fakePlaced records the Allocator ends the handler passes on and answers with parties.
type fakePlaced struct {
	mu      sync.Mutex
	calls   int
	args    [3]string
	parties []string
	err     error
	pool    string
}

func (f *fakePlaced) MatchPool(context.Context, string) (string, error) { return f.pool, nil }

func (f *fakePlaced) EndPlaced(_ context.Context, matchID, allocationID, reason string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.args = [3]string{matchID, allocationID, reason}
	return f.parties, f.err
}

// fakeReturns records which parties were told their match ended.
type fakeReturns struct {
	mu   sync.Mutex
	told []string
	err  error
}

func (f *fakeReturns) MatchReturned(_ context.Context, matchID, partyID, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.told = append(f.told, matchID+"/"+partyID+"/"+reason)
	return f.err
}

// matchServerAs is matchServer behind a stand-in for the internal guard: every request carries
// role as the caller the guard admitted.
func matchServerAs(t *testing.T, d Deps, role servicekey.Role) *httptest.Server {
	t.Helper()
	inner := matchServer(t, d)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.Config.Handler.ServeHTTP(w, r.WithContext(WithCaller(r.Context(), role)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func allocatorEndBody(reason string) string {
	return `{"match_id":"` + matchID + `","allocation_id":"` + allocationID + `","reason":"` + reason + `"}`
}

// The Allocator's end (03-matchmaker §7.5): the formed match is closed on that allocation, each
// party it freed is told, and the answer is 204 with no body. The claim registry is not touched:
// only a game server's end makes a claim due (decision T1).
func TestAllocatorEndClosesTheMatchAndTellsEachParty(t *testing.T) {
	matches := &fakeStore{}
	placed := &fakePlaced{parties: []string{playerA, playerB}}
	returns := &fakeReturns{}
	srv := matchServerAs(t, Deps{Matches: matches, Placed: placed, Returns: returns}, servicekey.RoleAllocator)

	status, body := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", allocatorEndBody("server_dead"))
	if status != http.StatusNoContent || body != nil {
		t.Fatalf("status %d body %v, want 204 and no body", status, body)
	}
	if placed.calls != 1 || placed.args != [3]string{matchID, allocationID, "server_dead"} {
		t.Fatalf("EndPlaced saw %d calls with %v", placed.calls, placed.args)
	}
	want := []string{matchID + "/" + playerA + "/server_dead", matchID + "/" + playerB + "/server_dead"}
	if !slices.Equal(returns.told, want) {
		t.Fatalf("told %v, want %v", returns.told, want)
	}
	if matches.endCalls != 0 {
		t.Fatalf("the Allocator's end reached the claim registry %d times", matches.endCalls)
	}
}

// The end is counted (03-matchmaker §10): one ended match in its pool, and each match.returned
// by whether Session took it. A duplicate that ended nothing counts nothing.
func TestAllocatorEndIsCounted(t *testing.T) {
	series := metrics.New()
	placed := &fakePlaced{parties: []string{playerA, playerB}, pool: "duo"}
	returns := &fakeReturns{err: errors.New("session down")}
	srv := matchServerAs(t, Deps{Matches: &fakeStore{}, Placed: placed, Returns: returns, Series: series}, servicekey.RoleAllocator)

	if status, _ := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", allocatorEndBody("ended")); status != http.StatusNoContent {
		t.Fatalf("status %d, want 204", status)
	}
	placed.parties = nil
	if status, _ := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", allocatorEndBody("ended")); status != http.StatusNoContent {
		t.Fatalf("duplicate: status %d, want 204", status)
	}

	reg := prometheus.NewRegistry()
	reg.MustRegister(series.Collectors()...)
	want := `
# HELP matchmaker_matches_total Matches by result: formed, abandoned before it was written, ended, and queues ended at max_wait.
# TYPE matchmaker_matches_total counter
matchmaker_matches_total{pool="duo",result="ended"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "matchmaker_matches_total"); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(eventsOf(t, reg, metrics.EventReturned, metrics.EventError)); got != 2 {
		t.Fatalf("match.returned errors = %v, want one per party", got)
	}
}

// A duplicate delivery and an unknown match are the same answer as a first delivery, because the
// outbox retries anything else, and they tell nobody.
func TestAllocatorEndIs204WhenNothingEnded(t *testing.T) {
	returns := &fakeReturns{}
	srv := matchServerAs(t, Deps{Matches: &fakeStore{}, Placed: &fakePlaced{}, Returns: returns}, servicekey.RoleAllocator)

	for range 2 {
		if status, body := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", allocatorEndBody("ended")); status != http.StatusNoContent {
			t.Fatalf("status %d (%v), want 204", status, body)
		}
	}
	if len(returns.told) != 0 {
		t.Fatalf("told %v about a match that did not end here", returns.told)
	}
}

// The event is a notice about a fact already committed. A Session that cannot be reached does not
// turn the end into a failure: a retry would find the match ended and tell nobody anyway.
func TestAllocatorEndIs204WhenTellingFails(t *testing.T) {
	placed := &fakePlaced{parties: []string{playerA}}
	srv := matchServerAs(t, Deps{Matches: &fakeStore{}, Placed: placed, Returns: &fakeReturns{err: errors.New("session down")}}, servicekey.RoleAllocator)
	if status, body := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", allocatorEndBody("expired")); status != http.StatusNoContent {
		t.Fatalf("status %d (%v), want 204", status, body)
	}
}

// A store failure is the one answer that is not 204: nothing was ended, so the outbox should try
// again.
func TestAllocatorEndStoreFailureIs500(t *testing.T) {
	placed := &fakePlaced{err: errors.New("database down")}
	srv := matchServerAs(t, Deps{Matches: &fakeStore{}, Placed: placed, Returns: &fakeReturns{}}, servicekey.RoleAllocator)
	if status, _ := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", allocatorEndBody("ended")); status != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", status)
	}
}

// The Allocator's body is checked before anything is ended: it must name the match in the path,
// an allocation, and one of the four reasons the Allocator ends an allocation for.
func TestAllocatorEndRefusesABadBody(t *testing.T) {
	for name, body := range map[string]string{
		"no body":            "",
		"another match":      `{"match_id":"` + playerA + `","allocation_id":"` + allocationID + `","reason":"ended"}`,
		"no allocation":      `{"match_id":"` + matchID + `","reason":"ended"}`,
		"allocation not id":  `{"match_id":"` + matchID + `","allocation_id":"nope","reason":"ended"}`,
		"unknown reason":     allocatorEndBody("released"),
		"no reason":          `{"match_id":"` + matchID + `","allocation_id":"` + allocationID + `"}`,
		"a player list":      `{"match_id":"` + matchID + `","allocation_id":"` + allocationID + `","reason":"ended","player_ids":["` + playerA + `"]}`,
		"two objects":        allocatorEndBody("ended") + allocatorEndBody("ended"),
		"game server's body": `{"player_ids":["` + playerA + `"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			placed := &fakePlaced{}
			srv := matchServerAs(t, Deps{Matches: &fakeStore{}, Placed: placed, Returns: &fakeReturns{}}, servicekey.RoleAllocator)
			status, out := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", body)
			if status != http.StatusBadRequest {
				t.Fatalf("status %d (%v), want 400", status, out)
			}
			if placed.calls != 0 {
				t.Fatal("a refused end reached the store")
			}
		})
	}
}

// A game server keeps #203's contract on the same path: the Allocator's body is not one it may
// send, and its end goes to the claim registry, never to the formed match.
func TestAGameServerCannotSendTheAllocatorsEnd(t *testing.T) {
	matches := &fakeStore{}
	placed := &fakePlaced{parties: []string{playerA}}
	srv := matchServerAs(t, Deps{Matches: matches, Placed: placed, Returns: &fakeReturns{}}, servicekey.RoleGameServer)

	if status, out := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", allocatorEndBody("ended")); status != http.StatusBadRequest {
		t.Fatalf("status %d (%v), want 400", status, out)
	}
	if status, out := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", ""); status != http.StatusOK {
		t.Fatalf("a game server's own end: status %d (%v), want 200", status, out)
	}
	if placed.calls != 0 || matches.endCalls != 1 {
		t.Fatalf("formed-match ends %d, claim ends %d; want 0 and 1", placed.calls, matches.endCalls)
	}
}

// A server built without the formed-match store refuses the Allocator's end rather than answering
// 204 for an end it did not record.
func TestAllocatorEndWithoutAStoreIs500(t *testing.T) {
	srv := matchServerAs(t, Deps{Matches: &fakeStore{}}, servicekey.RoleAllocator)
	if status, _ := post(t, srv.URL+InternalPrefix+"/matches/"+matchID+"/ended", allocatorEndBody("ended")); status != http.StatusInternalServerError {
		t.Fatalf("status %d, want 500", status)
	}
}

// eventsOf reads matchmaker_events_total{type,result} from a gathered registry as a gauge-like
// collector testutil.ToFloat64 can read.
func eventsOf(t *testing.T, reg *prometheus.Registry, typ, result string) prometheus.Collector {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "matchmaker_events_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["type"] == typ && labels["result"] == result {
				g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "x"})
				g.Set(m.GetCounter().GetValue())
				return g
			}
		}
	}
	t.Fatalf("no matchmaker_events_total{type=%q,result=%q}", typ, result)
	return nil
}
