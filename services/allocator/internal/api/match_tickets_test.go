package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
)

const (
	ticketPlayer   = "aaaaaaaa-0000-4000-8000-000000000001"
	matchTicketURL = matchesPath + "/" + matchID + "/tickets"
)

// A player's ticket for a match is minted on the match's live allocation and server, with
// the player as its subject (03-matchmaker R21: minted per request, never stored). The
// Allocator does not hold a match's players, so who is in the match is the Matchmaker's
// word, which its key vouches for.
func TestMatchTicketIsMintedOnTheLiveAllocation(t *testing.T) {
	var asked string
	store := &fakeMatchStore{ticketTarget: func(_ context.Context, id string) (string, string, error) {
		asked = id
		return routeAllocationID, "gs-alpha", nil
	}}
	h := newMatchHarness(t, store)
	var issued [3]string
	h.issuer.issue = func(playerID, allocationID, serverID string) (string, time.Time, error) {
		issued = [3]string{playerID, allocationID, serverID}
		return "signed", time.Date(2030, 1, 1, 0, 1, 0, 0, time.UTC), nil
	}

	status, body := h.do(t, http.MethodPost, matchTicketURL, servicekey.RoleMatchmaker,
		`{"player_id":"AAAAAAAA-0000-4000-8000-000000000001"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}
	if asked != matchID {
		t.Errorf("target asked for %q, want the match in the path", asked)
	}
	if issued != [3]string{ticketPlayer, routeAllocationID, "gs-alpha"} {
		t.Errorf("issued for %v, want the lower-cased player on the live allocation and its server", issued)
	}
	var got struct {
		AllocationID string    `json:"allocation_id"`
		Ticket       string    `json:"ticket"`
		ExpiresAt    time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("body: %v (%s)", err, body)
	}
	if got.AllocationID != routeAllocationID || got.Ticket != "signed" || got.ExpiresAt.IsZero() {
		t.Errorf("answer = %+v", got)
	}
}

// Each refusal has its own answer, and a refused request mints nothing.
func TestMatchTicketRefusals(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		body   string
		err    error
		status int
		code   string
	}{
		{"match id not a UUID", matchesPath + "/nope/tickets", `{"player_id":"` + ticketPlayer + `"}`, nil, http.StatusBadRequest, "invalid_request"},
		{"player id not a UUID", matchTicketURL, `{"player_id":"nope"}`, nil, http.StatusBadRequest, "invalid_request"},
		{"an unknown field", matchTicketURL, `{"player_id":"` + ticketPlayer + `","players":[]}`, nil, http.StatusBadRequest, "invalid_request"},
		{"no allocation for the match", matchTicketURL, `{"player_id":"` + ticketPlayer + `"}`, pool.ErrNotFound, http.StatusNotFound, "not_found"},
		{"the match's allocation ended", matchTicketURL, `{"player_id":"` + ticketPlayer + `"}`, pool.ErrAllocationEnded, http.StatusConflict, "allocation_ended"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := &fakeMatchStore{ticketTarget: func(context.Context, string) (string, string, error) {
				return "", "", c.err
			}}
			h := newMatchHarness(t, store)
			minted := false
			h.issuer.issue = func(string, string, string) (string, time.Time, error) {
				minted = true
				return "x", time.Now(), nil
			}
			status, body := h.do(t, http.MethodPost, c.path, servicekey.RoleMatchmaker, c.body)
			var env struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			_ = json.Unmarshal([]byte(body), &env)
			if status != c.status || env.Error.Code != c.code {
				t.Errorf("status %d code %q, want %d %q (%s)", status, env.Error.Code, c.status, c.code, body)
			}
			if minted {
				t.Error("a refused request minted a ticket")
			}
		})
	}
}

// GET /internal/matches/{match_id} answers the allocation the store names for the match in the
// path, as the allocation read does, and a match the Allocator never held is 404 not_found
// (03-matchmaker §7.4): the Matchmaker's repair tells "gone" from "never there" by it.
func TestMatchReadAnswersTheMatchesAllocation(t *testing.T) {
	ended := "server_dead"
	var asked string
	store := &fakeMatchStore{allocation: func(_ context.Context, id string) (pool.AllocationInfo, error) {
		asked = id
		m := matchID
		return pool.AllocationInfo{AllocationID: routeAllocationID, MatchID: &m, ServerID: "gs-alpha",
			Status: "ended", EndReason: &ended}, nil
	}}
	h := newMatchHarness(t, store)

	status, body := h.do(t, http.MethodGet, matchesPath+"/"+matchID, servicekey.RoleMatchmaker, "")
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}
	if asked != matchID {
		t.Errorf("store asked for %q, want the match in the path", asked)
	}
	var got struct {
		AllocationID string  `json:"allocation_id"`
		MatchID      string  `json:"match_id"`
		Status       string  `json:"status"`
		EndReason    *string `json:"end_reason"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("body: %v (%s)", err, body)
	}
	if got.AllocationID != routeAllocationID || got.MatchID != matchID || got.Status != "ended" ||
		got.EndReason == nil || *got.EndReason != ended {
		t.Errorf("answer = %+v (%s)", got, body)
	}

	cases := []struct {
		name   string
		path   string
		err    error
		status int
		code   string
	}{
		{"match id not a UUID", matchesPath + "/nope", nil, http.StatusBadRequest, "invalid_request"},
		{"never held", matchesPath + "/" + matchID, pool.ErrNotFound, http.StatusNotFound, "not_found"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newMatchHarness(t, &fakeMatchStore{allocation: func(context.Context, string) (pool.AllocationInfo, error) {
				return pool.AllocationInfo{}, c.err
			}})
			status, body := h.do(t, http.MethodGet, c.path, servicekey.RoleMatchmaker, "")
			var env struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			_ = json.Unmarshal([]byte(body), &env)
			if status != c.status || env.Error.Code != c.code {
				t.Errorf("status %d code %q, want %d %q (%s)", status, env.Error.Code, c.status, c.code, body)
			}
		})
	}

	for _, role := range []servicekey.Role{servicekey.RoleSession, servicekey.RoleGameServer, servicekey.RoleProxy} {
		if status, body := h.do(t, http.MethodGet, matchesPath+"/"+matchID, role, ""); status != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403 (%s)", role, status, body)
		}
	}
}

// Only the Matchmaker may ask: Session's key mints party tickets, never a match's.
func TestMatchTicketIsTheMatchmakersOnly(t *testing.T) {
	h := newMatchHarness(t, &fakeMatchStore{})
	for _, role := range []servicekey.Role{servicekey.RoleSession, servicekey.RoleGameServer, servicekey.RoleProxy} {
		if status, body := h.do(t, http.MethodPost, matchTicketURL, role, `{"player_id":"`+ticketPlayer+`"}`); status != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403 (%s)", role, status, body)
		}
	}
}
