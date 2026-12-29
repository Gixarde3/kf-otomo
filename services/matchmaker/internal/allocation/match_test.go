package allocation

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"
	"uuid"
)

// heldBody is the Allocator's GET /internal/matches/{match_id} answer for one allocation.
func heldBody(allocationID, matchID, status, endReason string) string {
	reason := "null"
	if endReason != "" {
		reason = `"` + endReason + `"`
	}
	return `{"allocation_id":"` + allocationID + `","party_id":null,"match_id":"` + matchID + `",` +
		`"server_id":"gs-01","status":"` + status + `","end_reason":` + reason + `,"player_ids":null,` +
		`"player_count":4,"leader_id":null,"created_at":"2026-11-04T10:00:00Z",` +
		`"expires_at":"2026-11-04T10:01:00Z","ended_at":null}`
}

// Match reads what the Allocator holds for a match: the allocation, its status and why it ended,
// asked on the match's own path with the key. It is the repair pass's question (03-matchmaker
// §7.4, R20).
func TestMatchReadsWhatTheAllocatorHolds(t *testing.T) {
	allocationID, matchID := uuid.New().String(), uuid.New().String()
	srv, calls, seen := scripted(t,
		answer{body: heldBody(allocationID, matchID, "reserved", "")},
		answer{body: heldBody(allocationID, matchID, "ended", "server_dead")},
	)
	client := New(srv.URL, key, time.Second)

	held, err := client.Match(context.Background(), matchID)
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	req := (*seen)[0]
	if req.Method != http.MethodGet || req.URL.Path != "/internal/matches/"+matchID {
		t.Fatalf("request = %s %s, want GET /internal/matches/%s", req.Method, req.URL.Path, matchID)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+key {
		t.Fatalf("authorization = %q, want the key", got)
	}
	if held.AllocationID != allocationID || held.Status != "reserved" || held.EndReason != "" || !held.Live() {
		t.Fatalf("held = %+v, want the live reservation", held)
	}

	held, err = client.Match(context.Background(), matchID)
	if err != nil {
		t.Fatalf("Match: %v", err)
	}
	if held.Status != "ended" || held.EndReason != "server_dead" || held.Live() {
		t.Fatalf("held = %+v, want ended for server_dead", held)
	}
	if *calls != 2 {
		t.Fatalf("calls = %d, want 2", *calls)
	}
}

// A 404 is the Allocator saying it never held anything for the match, which is an answer and not
// a failure: the repair pass resolves its check on it. A 5xx is retried once and then reported as
// unavailable; a 4xx other than 404 is not retried.
func TestMatchClassifiesItsAnswers(t *testing.T) {
	matchID := uuid.New().String()

	srv, calls, _ := scripted(t, answer{status: http.StatusNotFound, body: `{"error":{"code":"not_found","message":"no such match"}}`})
	if _, err := New(srv.URL, key, time.Second).Match(context.Background(), matchID); !errors.Is(err, ErrNotHeld) {
		t.Fatalf("404: err = %v, want ErrNotHeld", err)
	}
	if *calls != 1 {
		t.Fatalf("404: calls = %d, want 1", *calls)
	}

	srv, calls, _ = scripted(t, answer{status: http.StatusInternalServerError}, answer{status: http.StatusBadGateway})
	if _, err := New(srv.URL, key, time.Second).Match(context.Background(), matchID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("5xx: err = %v, want ErrUnavailable", err)
	}
	if *calls != 2 {
		t.Fatalf("5xx: calls = %d, want one retry", *calls)
	}

	srv, calls, _ = scripted(t, answer{status: http.StatusForbidden, body: `{"error":{"code":"forbidden","message":"no"}}`})
	if _, err := New(srv.URL, key, time.Second).Match(context.Background(), matchID); !errors.Is(err, ErrRefused) {
		t.Fatalf("403: err = %v, want ErrRefused", err)
	}
	if *calls != 1 {
		t.Fatalf("403: calls = %d, want no retry", *calls)
	}

	srv, _, _ = scripted(t, answer{body: `{"status":"reserved"}`})
	if _, err := New(srv.URL, key, time.Second).Match(context.Background(), matchID); err == nil || errors.Is(err, ErrNotHeld) {
		t.Fatalf("an answer with no allocation id: err = %v, want a failure that is not ErrNotHeld", err)
	}

	if _, err := New(srv.URL, key, time.Second).Match(context.Background(), ""); err == nil {
		t.Fatal("an empty match id was sent")
	}
}

// observed records every call an observer is told about.
type observed struct {
	mu      sync.Mutex
	results []string
	took    []time.Duration
}

func (o *observed) AllocatorCall(result string, took time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.results = append(o.results, result)
	o.took = append(o.took, took)
}

// Every reservation call is counted by what it answered (03-matchmaker §10,
// matchmaker_allocator_calls_total): a 201 is created, a 200 the same match again, a 503
// no_capacity is no_capacity, and anything else is an error. A retried call is two calls.
func TestReserveTellsItsObserverWhatEachCallAnswered(t *testing.T) {
	noCapacity := `{"error":{"code":"no_capacity","message":"full"}}`
	srv, _, _ := scripted(t,
		answer{status: http.StatusCreated, body: reservationBody(t, uuid.New().String())},
		answer{status: http.StatusOK, body: reservationBody(t, uuid.New().String())},
		answer{status: http.StatusServiceUnavailable, body: noCapacity},
		answer{status: http.StatusServiceUnavailable, body: noCapacity},
		answer{status: http.StatusInternalServerError},
		answer{status: http.StatusCreated, body: reservationBody(t, uuid.New().String())},
		answer{status: http.StatusBadRequest, body: `{"error":{"code":"unknown_transport","message":"no"}}`},
	)
	obs := &observed{}
	client := New(srv.URL, key, time.Second).WithObserver(obs)
	reserve := func() error {
		_, err := client.Reserve(context.Background(), Request{MatchID: uuid.New().String(), PlayerCount: 2})
		return err
	}

	if err := reserve(); err != nil {
		t.Fatalf("created: %v", err)
	}
	if err := reserve(); err != nil {
		t.Fatalf("existing: %v", err)
	}
	if err := reserve(); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("no capacity: %v", err)
	}
	if err := reserve(); err != nil {
		t.Fatalf("error then created: %v", err)
	}
	if err := reserve(); !errors.Is(err, ErrRefused) {
		t.Fatalf("refused: %v", err)
	}

	want := []string{ResultCreated, ResultExisting, ResultNoCapacity, ResultNoCapacity, ResultError, ResultCreated, ResultError}
	obs.mu.Lock()
	defer obs.mu.Unlock()
	if len(obs.results) != len(want) {
		t.Fatalf("observed %v, want %v", obs.results, want)
	}
	for i := range want {
		if obs.results[i] != want[i] {
			t.Fatalf("observed %v, want %v", obs.results, want)
		}
		if obs.took[i] <= 0 {
			t.Fatalf("call %d took %v, want a positive duration", i, obs.took[i])
		}
	}
}
