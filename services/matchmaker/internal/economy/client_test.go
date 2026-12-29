package economy_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/economy"
)

const (
	matchID = "018f4a3e-1c2d-7abc-8def-0123456789cd"
	playerA = "018f4a3e-1c2d-7abc-8def-0000000000a1"
	playerB = "018f4a3e-1c2d-7abc-8def-0000000000b2"
	key     = "test-key-not-a-real-service-key"
)

// request is one call the client made.
type request struct {
	method string
	path   string
	auth   string
}

// recorder is an Economy stand-in: it answers with the statuses it is given in order (repeating the
// last one), and remembers every request, so a test can count attempts rather than infer them.
type recorder struct {
	mu       sync.Mutex
	statuses []int
	delay    time.Duration
	requests []request
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.requests = append(r.requests, request{method: req.Method, path: req.URL.Path, auth: req.Header.Get("Authorization")})
	status := http.StatusNoContent
	index := len(r.requests) - 1
	if len(r.statuses) > 0 {
		status = r.statuses[min(index, len(r.statuses)-1)]
	}
	delay := r.delay
	r.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status >= 400 {
		_, _ = w.Write([]byte(`{"error":{"code":"refused","message":"no"}}`))
	}
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.requests)
}

// startEconomy serves rec and returns its URL.
func startEconomy(t *testing.T, rec *recorder) string {
	t.Helper()
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	return srv.URL
}

// decodeBody reads one claim body from r, failing the test if it is not the shape Economy decodes.
func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read the claim body: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("the claim body is not JSON: %v (%s)", err, raw)
	}
	return body
}

// TestObservePostsEconomysBody is the contract with Economy: the path, the bearer key, and the four
// fields its handler decodes, with ended_at as RFC 3339 so its parser accepts it.
func TestObservePostsEconomysBody(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/economy/matches" {
			t.Errorf("request = %s %s, want POST /internal/economy/matches", r.Method, r.URL.Path)
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer "+key {
			t.Errorf("Authorization = %q, want the bearer key", auth)
		}
		got = decodeBody(t, r)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	ended := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	client := economy.New(srv.URL+"/", key, time.Second)
	if err := client.Observe(context.Background(), matchID, []string{playerA, playerB}, ended, "allocator"); err != nil {
		t.Fatalf("Observe: %v", err)
	}

	if got["match_id"] != matchID {
		t.Errorf("match_id = %v", got["match_id"])
	}
	if got["source"] != "allocator" {
		t.Errorf("source = %v", got["source"])
	}
	if got["ended_at"] != "2026-11-02T12:00:00Z" {
		t.Errorf("ended_at = %v, want RFC 3339", got["ended_at"])
	}
	players, _ := got["player_ids"].([]any)
	if len(players) != 2 || players[0] != playerA || players[1] != playerB {
		t.Errorf("player_ids = %v", got["player_ids"])
	}
	if _, extra := got["endedAt"]; extra {
		t.Error("the body carries a field Economy does not decode")
	}
}

// TestObserveRetriesAServerErrorOnce: a 5xx says nothing about the claim, so it is retried — once,
// not in a loop. The retry is the whole difference between a blip and a lost reward.
func TestObserveRetriesAServerErrorOnce(t *testing.T) {
	rec := &recorder{statuses: []int{http.StatusBadGateway, http.StatusNoContent}}
	client := economy.New(startEconomy(t, rec), key, time.Second)
	if err := client.Observe(context.Background(), matchID, []string{playerA}, time.Now(), "allocator"); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if n := rec.count(); n != 2 {
		t.Fatalf("%d attempts, want 2", n)
	}
}

// TestObserveGivesUpAfterOneRetry: two 5xx answers are ErrUnavailable, and there were exactly two
// attempts — the sweep decides when to try again, not this client in a loop.
func TestObserveGivesUpAfterOneRetry(t *testing.T) {
	rec := &recorder{statuses: []int{http.StatusServiceUnavailable}}
	client := economy.New(startEconomy(t, rec), key, time.Second)
	err := client.Observe(context.Background(), matchID, []string{playerA}, time.Now(), "allocator")
	if !errors.Is(err, economy.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	var unavailable *economy.UnavailableError
	if !errors.As(err, &unavailable) || unavailable.Status != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want an UnavailableError carrying the status", err)
	}
	if n := rec.count(); n != 2 {
		t.Fatalf("%d attempts, want 2", n)
	}
}

// TestObserveDoesNotRetryARefusal: a 401, a 403, a 400 or a redirect this client refuses to follow
// all mean the claim will not be accepted as it stands. Presenting it again in the same call only
// delays the report; the sweep will try again later, after somebody has looked.
func TestObserveDoesNotRetryARefusal(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			rec := &recorder{statuses: []int{status, http.StatusNoContent}}
			client := economy.New(startEconomy(t, rec), key, time.Second)
			err := client.Observe(context.Background(), matchID, []string{playerA}, time.Now(), "allocator")
			if !errors.Is(err, economy.ErrRefused) {
				t.Fatalf("err = %v, want ErrRefused", err)
			}
			if errors.Is(err, economy.ErrUnavailable) {
				t.Fatalf("err = %v, and it also reads as unavailable", err)
			}
			var refused *economy.RefusedError
			if !errors.As(err, &refused) || refused.Status != status {
				t.Fatalf("err = %v, want a RefusedError with status %d", err, status)
			}
			if n := rec.count(); n != 1 {
				t.Fatalf("%d attempts, want 1: a refusal must not be retried", n)
			}
		})
	}
}

// TestObserveReportsATimeoutAsUnavailable: the client has a timeout, so a hung Economy is a failure
// the sweep retries rather than a request that holds the sweep's row lock for ever.
func TestObserveReportsATimeoutAsUnavailable(t *testing.T) {
	rec := &recorder{delay: 250 * time.Millisecond}
	client := economy.New(startEconomy(t, rec), key, 20*time.Millisecond)
	started := time.Now()
	err := client.Observe(context.Background(), matchID, []string{playerA}, time.Now(), "allocator")
	if !errors.Is(err, economy.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("Observe took %v: the timeout did not bound it", elapsed)
	}
}

// TestObserveReportsAnUnreachableEconomyAsUnavailable is the other transport case: nothing listening
// at all, which is what a restarting container looks like.
func TestObserveReportsAnUnreachableEconomyAsUnavailable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	client := economy.New(url, key, time.Second)
	if err := client.Observe(context.Background(), matchID, []string{playerA}, time.Now(), "allocator"); !errors.Is(err, economy.ErrUnavailable) {
		t.Fatalf("err = %v, want ErrUnavailable", err)
	}
}

// TestObserveRefusesAClaimThatIsNotOne: these never reach the network, so a bug in the sweep is a
// local error rather than a 400 from Economy that names nothing.
func TestObserveRefusesAClaimThatIsNotOne(t *testing.T) {
	rec := &recorder{}
	client := economy.New(startEconomy(t, rec), key, time.Second)
	for name, call := range map[string]struct {
		matchID string
		players []string
		source  string
	}{
		"no match":  {"", []string{playerA}, "allocator"},
		"no source": {matchID, []string{playerA}, ""},
		"no player": {matchID, nil, "allocator"},
		"empty id":  {matchID, []string{playerA, ""}, "allocator"},
	} {
		if err := client.Observe(context.Background(), call.matchID, call.players, time.Now(), call.source); err == nil {
			t.Errorf("%s: Observe accepted it", name)
		}
	}
	if n := rec.count(); n != 0 {
		t.Fatalf("%d requests sent for claims that are not claims, want 0", n)
	}
}

// TestErrorClassesAreDistinct guards the distinction the sweep relies on: a refusal and an
// unavailability must not both answer both questions, or a caller branches on nothing.
func TestErrorClassesAreDistinct(t *testing.T) {
	refused := error(&economy.RefusedError{Status: http.StatusForbidden})
	unavailable := error(&economy.UnavailableError{Status: http.StatusBadGateway})
	if !errors.Is(refused, economy.ErrRefused) || errors.Is(refused, economy.ErrUnavailable) {
		t.Fatalf("a refusal matches the wrong classes: %v", refused)
	}
	if !errors.Is(unavailable, economy.ErrUnavailable) || errors.Is(unavailable, economy.ErrRefused) {
		t.Fatalf("an unavailability matches the wrong classes: %v", unavailable)
	}
	if strings.Contains(refused.Error(), key) || strings.Contains(unavailable.Error(), key) {
		t.Fatal("an error message carries the service key")
	}
}
