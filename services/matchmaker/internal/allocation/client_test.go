package allocation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"
)

// key is a service key as this client would be handed one: base64url text, no trailing newline
// test unless one is being made.
const key = "c2VydmljZS1rZXktZm9yLWEtdGVzdC1hbGxvY2F0b3ItY2xpZW50"

// descriptorJSON is the answer a room server's placement produces: a host, a port triple and
// proxied false — none of which the matchmaker models past passing it on.
const descriptorJSON = `{"transport":"photon","region":"eu-1","host":"rooms.eu.example",` +
	`"ports":{"master":5055,"game":5056,"name":5058},"proxied":false}`

// answer is one scripted response: a status and a body. A handler pops them in order, so a test
// that expects a retry scripts two.
type answer struct {
	status int
	body   string
	// delay lets a test make one attempt outlast the client's timeout.
	delay time.Duration
}

// scripted serves answers in order and counts the requests it saw. Anything past the script is a
// 500, so a test that expected one call and got two fails on the count with a clear status. The
// mutex is for the race detector: each request is served on its own goroutine.
func scripted(t *testing.T, answers ...answer) (*httptest.Server, *int32, *[]*http.Request) {
	t.Helper()
	var calls int32
	var mu sync.Mutex
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		n := int(atomic.AddInt32(&calls, 1)) - 1
		if n >= len(answers) {
			http.Error(w, "unscripted", http.StatusInternalServerError)
			return
		}
		a := answers[n]
		if a.delay > 0 {
			time.Sleep(a.delay)
		}
		if a.status == 0 {
			a.status = http.StatusOK
		}
		w.WriteHeader(a.status)
		if a.body != "" {
			_, _ = w.Write([]byte(a.body))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &seen
}

// reservationBody is a complete Allocator answer, with the descriptor given.
func reservationBody(t *testing.T, allocationID string) string {
	t.Helper()
	return `{"allocation_id":"` + allocationID + `","match_id":"` + uuid.New().String() + `",` +
		`"server_id":"room-eu-1","status":"reserved","player_count":8,` +
		`"descriptor":` + descriptorJSON + `,"expires_at":"2026-11-03T12:01:00Z"}`
}

// A reservation is the hold's id plus the descriptor, and the descriptor is kept byte for byte so
// the match row can hold what the Allocator said rather than this service's idea of it.
func TestReserveReturnsTheDescriptor(t *testing.T) {
	allocationID := uuid.New().String()
	srv, calls, seen := scripted(t, answer{status: http.StatusCreated, body: reservationBody(t, allocationID)})
	client := New(srv.URL, key+"\n", 2*time.Second)

	matchID := uuid.New().String()
	res, err := client.Reserve(context.Background(), Request{MatchID: matchID, PlayerCount: 8, Transport: "photon"})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("calls = %d, want 1", *calls)
	}
	req := (*seen)[0]
	if req.Method != http.MethodPost || req.URL.Path != "/internal/matches" {
		t.Fatalf("request = %s %s, want POST /internal/matches", req.Method, req.URL.Path)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+key {
		t.Fatalf("authorization = %q, want the key with no trailing newline", got)
	}

	if res.AllocationID != allocationID || res.ServerID != "room-eu-1" || res.PlayerCount != 8 {
		t.Fatalf("reservation = %+v", res)
	}
	if res.Descriptor.Transport != "photon" || res.Descriptor.Region != "eu-1" ||
		res.Descriptor.Ports == nil || res.Descriptor.Ports.Master != 5055 || res.Descriptor.Proxied {
		t.Fatalf("descriptor = %+v, want the room server's descriptor", res.Descriptor)
	}
	if string(res.DescriptorJSON) != descriptorJSON {
		t.Fatalf("descriptor json = %s, want it verbatim: %s", res.DescriptorJSON, descriptorJSON)
	}
	if res.ExpiresAt.IsZero() {
		t.Fatal("a reservation must report when it expires")
	}
}

// The body this client sends is the Allocator's contract and nothing else: no parties, no roster,
// no fields the route does not read.
func TestReserveSendsTheMatchAndItsSize(t *testing.T) {
	srv, _, seen := scripted(t, answer{status: http.StatusCreated, body: reservationBody(t, uuid.New().String())})
	client := New(srv.URL, key, time.Second)

	matchID := uuid.New().String()
	if _, err := client.Reserve(context.Background(), Request{MatchID: matchID, PlayerCount: 4, Transport: "otomo-udp"}); err != nil {
		t.Fatalf("Reserve: %v", err)
	}

	var body map[string]any
	raw, err := io.ReadAll((*seen)[0].Body)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("body %q: %v", raw, err)
	}
	want := map[string]any{"match_id": matchID, "player_count": float64(4), "transport": "otomo-udp"}
	if len(body) != len(want) {
		t.Fatalf("body = %v, want exactly %v", body, want)
	}
	for k, v := range want {
		if body[k] != v {
			t.Fatalf("body[%q] = %v, want %v", k, body[k], v)
		}
	}
}

// A 500 says nothing about the request, so it is retried exactly once and the second answer is the
// one returned.
func TestReserveRetriesOnceOnAServerError(t *testing.T) {
	srv, calls, _ := scripted(t,
		answer{status: http.StatusInternalServerError, body: `{"error":{"code":"internal_error","message":"boom"}}`},
		answer{status: http.StatusCreated, body: reservationBody(t, uuid.New().String())},
	)
	client := New(srv.URL, key, 2*time.Second)

	if _, err := client.Reserve(context.Background(), Request{MatchID: uuid.New().String(), PlayerCount: 2}); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if *calls != 2 {
		t.Fatalf("calls = %d, want exactly one retry", *calls)
	}
}

// A 503 no_capacity is the pool's answer, not the request's, and it is distinguishable from the
// other ways the Allocator can fail — the caller retries the queue and logs the rest.
func TestReserveReportsNoCapacity(t *testing.T) {
	body := `{"error":{"code":"no_capacity","message":"no free game server of that transport has enough capacity"}}`
	// Both attempts answer the same thing: a pool that is full is full for the retry too, and the
	// class the caller sees is what the last attempt said.
	srv, calls, _ := scripted(t,
		answer{status: http.StatusServiceUnavailable, body: body},
		answer{status: http.StatusServiceUnavailable, body: body},
	)
	client := New(srv.URL, key, time.Second)

	_, err := client.Reserve(context.Background(), Request{MatchID: uuid.New().String(), PlayerCount: 8})
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("error = %v, want ErrNoCapacity", err)
	}
	if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrRefused) {
		t.Fatalf("error = %v, want only the no_capacity class", err)
	}
	if !strings.Contains(err.Error(), "no_capacity") {
		t.Fatalf("error %q does not carry the Allocator's code", err)
	}
	// no_capacity is a 5xx, so it gets the same single retry as any other 5xx.
	if *calls != 2 {
		t.Fatalf("calls = %d, want the one retry a 5xx gets", *calls)
	}
}

// A 4xx is the request's fault: an unknown transport, a malformed id, a match that already holds a
// server of another size. Repeating it changes nothing, so it is not repeated.
func TestReserveDoesNotRetryARefusal(t *testing.T) {
	body := `{"error":{"code":"unknown_transport","message":"transport bogus is not one this allocator serves"}}`
	srv, calls, _ := scripted(t, answer{status: http.StatusBadRequest, body: body})
	client := New(srv.URL, key, time.Second)

	_, err := client.Reserve(context.Background(), Request{MatchID: uuid.New().String(), PlayerCount: 2, Transport: "bogus"})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("error = %v, want ErrRefused", err)
	}
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Status != http.StatusBadRequest || refused.Code != "unknown_transport" {
		t.Fatalf("error = %#v, want a 400 with the unknown_transport code", err)
	}
	if *calls != 1 {
		t.Fatalf("calls = %d, want a refusal to be tried once", *calls)
	}
}

// A 409 match_conflict is a 4xx too: the same match id is already holding a server of another size
// or transport, which is a bug in this service and not something a retry can settle.
func TestReserveReportsAConflictAsARefusal(t *testing.T) {
	body := `{"error":{"code":"match_conflict","message":"match already holds a server for a different size or transport"}}`
	srv, calls, _ := scripted(t, answer{status: http.StatusConflict, body: body})
	client := New(srv.URL, key, time.Second)

	_, err := client.Reserve(context.Background(), Request{MatchID: uuid.New().String(), PlayerCount: 2})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("error = %v, want ErrRefused", err)
	}
	if *calls != 1 {
		t.Fatalf("calls = %d, want one attempt", *calls)
	}
}

// A timeout is unavailability, retried once: the first attempt was cut off at the client, so the
// second may well answer.
func TestReserveReportsATimeout(t *testing.T) {
	srv, calls, _ := scripted(t, answer{status: http.StatusOK, body: reservationBody(t, uuid.New().String()), delay: 300 * time.Millisecond})
	client := New(srv.URL, key, 30*time.Millisecond)

	start := time.Now()
	_, err := client.Reserve(context.Background(), Request{MatchID: uuid.New().String(), PlayerCount: 2})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
	if *calls != 2 {
		t.Fatalf("calls = %d, want two attempts of a timed-out client", *calls)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("a timed-out reservation took %v", elapsed)
	}
}

// An Allocator that is not listening at all is unavailability, not a refusal.
func TestReserveReportsAnUnreachableAllocator(t *testing.T) {
	srv, _, _ := scripted(t)
	url := srv.URL
	srv.Close()

	client := New(url, key, 200*time.Millisecond)
	_, err := client.Reserve(context.Background(), Request{MatchID: uuid.New().String(), PlayerCount: 2})
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
}

// A 201 whose body this client cannot read is retried — the route is idempotent per match id, so
// the retry asks for the same match and gets the same allocation — and a descriptor that is not
// there at all is the two services disagreeing, which no retry fixes.
func TestReserveRefusesAnAnswerWithNoDescriptor(t *testing.T) {
	body := `{"allocation_id":"` + uuid.New().String() + `","match_id":"` + uuid.New().String() + `","status":"reserved"}`
	srv, calls, _ := scripted(t, answer{status: http.StatusCreated, body: body})
	client := New(srv.URL, key, time.Second)

	_, err := client.Reserve(context.Background(), Request{MatchID: uuid.New().String(), PlayerCount: 2})
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("error = %v, want ErrRefused", err)
	}
	if *calls != 1 {
		t.Fatalf("calls = %d, want one attempt", *calls)
	}
}

// An impossible request never becomes a request: no match id, or a size the Allocator's schema
// would refuse, is a bug in this service and not a 400 to be discovered over the network.
func TestReserveRefusesAnImpossibleRequestWithoutSending(t *testing.T) {
	srv, calls, _ := scripted(t)
	client := New(srv.URL, key, time.Second)

	for _, req := range []Request{
		{PlayerCount: 2},
		{MatchID: uuid.New().String(), PlayerCount: 0},
		{MatchID: uuid.New().String(), PlayerCount: 65},
	} {
		if _, err := client.Reserve(context.Background(), req); err == nil {
			t.Fatalf("Reserve(%+v) was accepted", req)
		}
	}
	if *calls != 0 {
		t.Fatalf("calls = %d, want no request for a request that cannot be made", *calls)
	}
}

// Releasing is the delete on the allocation the reservation returned, with the same key.
func TestReleaseEndsTheHold(t *testing.T) {
	srv, calls, seen := scripted(t, answer{status: http.StatusNoContent})
	client := New(srv.URL, key, time.Second)

	allocationID := uuid.New().String()
	if err := client.Release(context.Background(), allocationID); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("calls = %d, want 1", *calls)
	}
	req := (*seen)[0]
	if req.Method != http.MethodDelete || req.URL.Path != "/internal/allocations/"+allocationID {
		t.Fatalf("request = %s %s", req.Method, req.URL.Path)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+key {
		t.Fatalf("authorization = %q", got)
	}
}

// A hold that already ended is the state the caller wanted: 204, and a delete of an id the
// Allocator never had (404) is the same answer rather than an error that would be retried forever.
func TestReleaseTreatsAnAlreadyEndedHoldAsDone(t *testing.T) {
	srv, _, _ := scripted(t, answer{status: http.StatusNotFound, body: `{"error":{"code":"not_found","message":"allocation not found"}}`})
	client := New(srv.URL, key, time.Second)

	if err := client.Release(context.Background(), uuid.New().String()); err != nil {
		t.Fatalf("Release of an unknown allocation = %v, want nil", err)
	}
}

// A release that failed on the server is worth one more attempt: a server that was restarting
// during the first is answering by the second, and the delete is idempotent either way.
func TestReleaseRetriesOnceOnAServerError(t *testing.T) {
	srv, calls, _ := scripted(t,
		answer{status: http.StatusBadGateway},
		answer{status: http.StatusNoContent},
	)
	client := New(srv.URL, key, time.Second)

	if err := client.Release(context.Background(), uuid.New().String()); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if *calls != 2 {
		t.Fatalf("calls = %d, want one retry", *calls)
	}
}

// A release the Allocator refuses is reported, so the caller can log the allocation id an operator
// needs to find the server.
func TestReleaseReportsARefusal(t *testing.T) {
	srv, calls, _ := scripted(t, answer{status: http.StatusBadRequest, body: `{"error":{"code":"invalid_request","message":"allocation_id must be a UUID"}}`})
	client := New(srv.URL, key, time.Second)

	err := client.Release(context.Background(), "not-a-uuid")
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("error = %v, want ErrRefused", err)
	}
	if *calls != 1 {
		t.Fatalf("calls = %d, want one attempt", *calls)
	}
}

// An empty id is refused here: the Allocator would answer 400 to it, and a request that can only
// fail is not worth sending on a path that is already handling an error.
func TestReleaseRefusesAnEmptyID(t *testing.T) {
	srv, calls, _ := scripted(t)
	client := New(srv.URL, key, time.Second)

	if err := client.Release(context.Background(), ""); err == nil {
		t.Fatal("Release(\"\") was accepted")
	}
	if *calls != 0 {
		t.Fatalf("calls = %d, want none", *calls)
	}
}
