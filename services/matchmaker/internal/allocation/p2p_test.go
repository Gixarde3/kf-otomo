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

// A p2p_host reservation names every rostered player as a host candidate (design 31 §2);
// every other transport sends no host_candidates at all, so the body is unchanged for them.
func TestReserveSendsHostCandidatesForP2P(t *testing.T) {
	answerBody := `{"allocation_id":"a","match_id":"m","server_id":"room-0123456789abcdef0123456789abcdef","status":"reserved","player_count":2,` +
		`"descriptor":{"transport":"p2p_host","region":"default","endpoint":{"address":"x","port":1},"room":"room-0123456789abcdef0123456789abcdef","host_player_id":"h","proxied":true}}`
	srv, _, seen := scripted(t, answer{status: http.StatusCreated, body: answerBody})
	got, err := New(srv.URL, key, time.Second).Reserve(context.Background(), Request{
		MatchID: uuid.New().String(), PlayerCount: 2, Transport: "p2p_host", HostCandidates: []string{"p1", "p2"},
	})
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if got.Descriptor.HostPlayerID != "h" || got.Descriptor.Room == "" {
		t.Fatalf("descriptor = %+v", got.Descriptor)
	}
	body, _ := io.ReadAll((*seen)[0].Body)
	var sent struct {
		HostCandidates []struct {
			PlayerID string `json:"player_id"`
		} `json:"host_candidates"`
	}
	if err := json.Unmarshal(body, &sent); err != nil || len(sent.HostCandidates) != 2 || sent.HostCandidates[1].PlayerID != "p2" {
		t.Fatalf("body = %s", body)
	}
}

// no_host is a refusal, not a retry: the same members cannot succeed.
func TestReserveNoHostIsARefusal(t *testing.T) {
	srv, calls, _ := scripted(t, answer{status: http.StatusConflict, body: `{"error":{"code":"no_host","message":"x"}}`})
	_, err := New(srv.URL, key, time.Second).Reserve(context.Background(), Request{
		MatchID: uuid.New().String(), PlayerCount: 2, Transport: "p2p_host", HostCandidates: []string{"p1"},
	})
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Code != "no_host" || *calls != 1 {
		t.Fatalf("err = %v after %d calls", err, *calls)
	}
}

func TestTicketWithKeySendsTheKeyAndClassifiesRefusals(t *testing.T) {
	srv, _, seen := scripted(t, answer{status: http.StatusOK, body: `{"allocation_id":"a","ticket":"t","expires_at":"2030-01-01T00:00:00Z"}`})
	if _, err := New(srv.URL, key, time.Second).TicketWithKey(context.Background(), "m", "p", "KEY"); err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll((*seen)[0].Body)
	if string(body) != `{"host_key":"KEY","player_id":"p"}` {
		t.Fatalf("body = %s", body)
	}
	for code, status := range map[string]int{"host_key_required": http.StatusConflict, "not_host": http.StatusForbidden} {
		srv, _, _ := scripted(t, answer{status: status, body: `{"error":{"code":"` + code + `","message":"x"}}`})
		_, err := New(srv.URL, key, time.Second).TicketWithKey(context.Background(), "m", "p", "")
		var refused *RefusedError
		if !errors.As(err, &refused) || refused.Code != code {
			t.Errorf("%s: err = %v", code, err)
		}
	}
}
