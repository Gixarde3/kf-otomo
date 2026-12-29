package session_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/otomo-live/otomo/services/chat/internal/session"
)

const (
	player = "11111111-1111-4111-8111-111111111111"
	party  = "33333333-3333-4333-8333-333333333333"
	match  = "44444444-4444-4444-8444-444444444444"
	key    = "not-a-real-key-but-never-sent-in-the-clear-in-a-test"
)

// TestInParty is the party membership read: the roster decides, and a 404 is a party that no
// longer exists, which is a "no" rather than an unavailability.
func TestInParty(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		member  bool
		wantErr error
	}{
		{name: "a member", status: http.StatusOK,
			body: `{"party_id":"` + party + `","leader_id":"` + player + `","players":["` + player + `"],"size":1}`, member: true},
		{name: "a stranger", status: http.StatusOK,
			body: `{"party_id":"` + party + `","leader_id":"other","players":["other"],"size":1}`, member: false},
		{name: "a dissolved party", status: http.StatusNotFound,
			body: `{"error":{"code":"not_found","message":"no such party"}}`, member: false},
		{name: "a key Session does not admit", status: http.StatusUnauthorized,
			body: `{"error":{"code":"unauthorized","message":"a service key is required"}}`, wantErr: session.ErrRefused},
		{name: "a role Session does not admit here", status: http.StatusForbidden,
			body: `{"error":{"code":"forbidden","message":"key is not valid for this route"}}`, wantErr: session.ErrRefused},
		{name: "a body that is not a roster", status: http.StatusOK, body: `<html>`, wantErr: session.ErrRefused},
		{name: "Session restarting", status: http.StatusBadGateway, body: ``, wantErr: session.ErrUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if want := "/internal/session/parties/" + party + "/roster"; r.URL.Path != want {
					t.Errorf("path = %q, want %q", r.URL.Path, want)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer "+key {
					t.Errorf("Authorization = %q, want the configured key", got)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			got, err := session.New(srv.URL, key, 0).InParty(context.Background(), player, party)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("InParty: %v", err)
			}
			if got != tc.member {
				t.Errorf("member = %v, want %v", got, tc.member)
			}
		})
	}
}

// TestInMatch is the match membership read, against the Matchmaker rather than Session: the
// roster the Matchmaker formed the match with decides, on its own route, with chat's own key.
func TestInMatch(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		member  bool
		wantErr error
	}{
		{name: "a member", status: http.StatusOK,
			body: `{"match_id":"` + match + `","player_ids":["` + player + `","other"]}`, member: true},
		{name: "a stranger", status: http.StatusOK,
			body: `{"match_id":"` + match + `","player_ids":["other"]}`, member: false},
		{name: "a match with nobody in it", status: http.StatusOK,
			body: `{"match_id":"` + match + `","player_ids":[]}`, member: false},
		{name: "a match the platform never formed", status: http.StatusNotFound,
			body: `{"error":{"code":"not_found","message":"no such match"}}`, member: false},
		{name: "a key the Matchmaker does not admit", status: http.StatusUnauthorized,
			body: `{"error":{"code":"unauthorized","message":"a service key is required"}}`, wantErr: session.ErrRefused},
		{name: "a role the Matchmaker does not admit here", status: http.StatusForbidden,
			body: `{"error":{"code":"forbidden","message":"key is not valid for this route"}}`, wantErr: session.ErrRefused},
		{name: "a body that is not a match roster", status: http.StatusOK, body: `<html>`, wantErr: session.ErrRefused},
		{name: "an answer about another match", status: http.StatusOK,
			body: `{"match_id":"55555555-5555-4555-8555-555555555555","player_ids":["` + player + `"]}`, wantErr: session.ErrRefused},
		{name: "the Matchmaker restarting", status: http.StatusServiceUnavailable, body: ``, wantErr: session.ErrUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if want := "/internal/matchmaker/matches/" + match + "/players"; r.URL.Path != want {
					t.Errorf("path = %q, want %q", r.URL.Path, want)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer "+key {
					t.Errorf("Authorization = %q, want the configured key", got)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			got, err := session.NewMatchmaker(srv.URL, key, 0).InMatch(context.Background(), player, match)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if got {
					t.Error("a failed read reported membership")
				}
				return
			}
			if err != nil {
				t.Fatalf("InMatch: %v", err)
			}
			if got != tc.member {
				t.Errorf("member = %v, want %v", got, tc.member)
			}
		})
	}
}

// TestInMatchAsksTheMatchmaker is the wiring the composite exists for: a match question goes to
// the Matchmaker's listener with chat's matchmaker key, and a party question to Session's with
// the session key. Asking the wrong one is a 401 in production and looks like an outage.
func TestInMatchAsksTheMatchmaker(t *testing.T) {
	var (
		partyCalls, matchCalls int
		partyKey, matchKey     string
	)
	sessionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		partyCalls++
		partyKey = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"party_id":"` + party + `","players":[],"size":0}`))
	}))
	defer sessionSrv.Close()
	matchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		matchCalls++
		matchKey = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"match_id":"` + match + `","player_ids":[]}`))
	}))
	defer matchSrv.Close()

	m := session.Membership{
		Party: session.New(sessionSrv.URL, "session-key", 0),
		Match: session.NewMatchmaker(matchSrv.URL, "matchmaker-key", 0),
	}
	if _, err := m.InMatch(context.Background(), player, match); err != nil {
		t.Fatalf("InMatch: %v", err)
	}
	if matchCalls != 1 || partyCalls != 0 {
		t.Errorf("a match read cost %d matchmaker calls and %d session calls, want 1 and 0", matchCalls, partyCalls)
	}
	if matchKey != "Bearer matchmaker-key" {
		t.Errorf("the match read presented %q, want the matchmaker key", matchKey)
	}
	if _, err := m.InParty(context.Background(), player, party); err != nil {
		t.Fatalf("InParty: %v", err)
	}
	if partyCalls != 1 || partyKey != "Bearer session-key" {
		t.Errorf("a party read cost %d session calls presenting %q, want 1 and the session key", partyCalls, partyKey)
	}
}

// TestMembershipReadsRequireBothIDs: an empty id is a caller's bug, not a request for a whole
// party or match, and it must not become a request for an empty path.
func TestMembershipReadsRequireBothIDs(t *testing.T) {
	c := session.New("http://session:8081", key, 0)
	if _, err := c.InParty(context.Background(), "", party); err == nil {
		t.Error("an empty player id was accepted")
	}
	if _, err := c.InParty(context.Background(), player, ""); err == nil {
		t.Error("an empty party id was accepted")
	}
	m := session.NewMatchmaker("http://matchmaker:8081", key, 0)
	if _, err := m.InMatch(context.Background(), "", match); err == nil {
		t.Error("an empty player id was accepted")
	}
	if _, err := m.InMatch(context.Background(), player, ""); err == nil {
		t.Error("an empty match id was accepted")
	}
}

// TestRedirectIsNotFollowed: a 3xx comes from something between the two services, and following it
// would send the player id and the key to a server that is not the one configured.
func TestRedirectIsNotFollowed(t *testing.T) {
	var followed bool
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	if _, err := session.New(srv.URL, key, 0).InParty(context.Background(), player, party); err == nil {
		t.Fatal("a redirect was accepted as an answer")
	}
	if _, err := session.NewMatchmaker(srv.URL, key, 0).InMatch(context.Background(), player, match); err == nil {
		t.Fatal("a redirect was accepted as an answer")
	}
	if followed {
		t.Error("the redirect was followed")
	}
}
