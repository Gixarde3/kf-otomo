package allocation

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"
	"uuid"
)

// A player's ticket for a match is asked for by match, with this service's key and the
// player as the body, and comes back with the allocation it was signed for.
func TestTicketAsksForOnePlayersTicket(t *testing.T) {
	matchID, playerID, allocationID := uuid.New().String(), uuid.New().String(), uuid.New().String()
	srv, calls, seen := scripted(t, answer{status: http.StatusOK,
		body: `{"allocation_id":"` + allocationID + `","ticket":"signed","expires_at":"2030-01-01T00:01:00Z"}`})

	got, err := New(srv.URL, key, time.Second).Ticket(context.Background(), matchID, playerID)
	if err != nil {
		t.Fatalf("Ticket: %v", err)
	}
	if got.AllocationID != allocationID || got.Value != "signed" || !got.ExpiresAt.Equal(time.Date(2030, 1, 1, 0, 1, 0, 0, time.UTC)) {
		t.Fatalf("ticket = %+v", got)
	}
	if *calls != 1 {
		t.Fatalf("calls = %d, want 1", *calls)
	}
	r := (*seen)[0]
	if r.Method != http.MethodPost || r.URL.Path != "/internal/matches/"+matchID+"/tickets" || r.Header.Get("Authorization") != "Bearer "+key {
		t.Fatalf("request = %s %s %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
	}
	body, _ := io.ReadAll(r.Body)
	var sent map[string]string
	if err := json.Unmarshal(body, &sent); err != nil || len(sent) != 1 || sent["player_id"] != playerID {
		t.Fatalf("body = %s, want exactly {player_id}", body)
	}
}

// An allocation that has ended is its own class, because it means the match is over rather
// than that the Allocator failed; an Allocator that never held the match is the same answer.
func TestTicketClassifiesAnEndedMatch(t *testing.T) {
	for _, a := range []answer{
		{status: http.StatusConflict, body: `{"error":{"code":"allocation_ended","message":"x"}}`},
		{status: http.StatusNotFound, body: `{"error":{"code":"not_found","message":"x"}}`},
	} {
		srv, _, _ := scripted(t, a)
		_, err := New(srv.URL, key, time.Second).Ticket(context.Background(), uuid.New().String(), uuid.New().String())
		if !errors.Is(err, ErrMatchOver) {
			t.Errorf("%d: err = %v, want ErrMatchOver", a.status, err)
		}
	}
}

// A server error is retried once and then reported as unavailable, as a reservation's is.
func TestTicketRetriesAServerErrorOnce(t *testing.T) {
	srv, calls, _ := scripted(t, answer{status: http.StatusBadGateway}, answer{status: http.StatusBadGateway})
	_, err := New(srv.URL, key, time.Second).Ticket(context.Background(), uuid.New().String(), uuid.New().String())
	if !errors.Is(err, ErrUnavailable) || *calls != 2 {
		t.Fatalf("err = %v after %d calls, want ErrUnavailable after 2", err, *calls)
	}
}
