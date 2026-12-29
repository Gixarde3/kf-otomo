package session

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
	"uuid"
)

// testKey is a key as deploy/scripts/generate-secrets.sh writes one: base64url, no padding. The
// value does not matter to the fake; that it arrives as the bearer token does.
const testKey = "dGVzdC1rZXktZm9yLXRoZS1zZXNzaW9uLWNsaWVudA"

// rosterServer answers every request with handle and counts the calls, so a test can tell a
// refusal (one call) from an unavailability (one retry).
func rosterServer(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func writeRoster(w http.ResponseWriter, partyID string, players ...string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Roster{
		PartyID:  partyID,
		LeaderID: players[0],
		Players:  players,
		Size:     len(players),
		Revision: 3,
	})
}

// The read formation makes: the party's roster on Session's internal route, with this service's
// key, decoded into the five fields.
func TestClientReadsARoster(t *testing.T) {
	partyID := uuid.New().String()
	players := []string{uuid.New().String(), uuid.New().String()}
	var (
		method, path, auth string
	)
	srv, calls := rosterServer(t, func(w http.ResponseWriter, r *http.Request) {
		method, path, auth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		writeRoster(w, partyID, players...)
	})

	c := New(srv.URL, testKey+"\n", time.Second)
	got, err := c.Roster(context.Background(), partyID)
	if err != nil {
		t.Fatalf("Roster: %v", err)
	}
	if method != http.MethodGet {
		t.Fatalf("method = %s, want GET", method)
	}
	if path != "/internal/session/parties/"+partyID+"/roster" {
		t.Fatalf("path = %s, want the roster route for %s", path, partyID)
	}
	if auth != "Bearer "+testKey {
		t.Fatalf("authorization = %q, want the configured key without the trailing newline", auth)
	}
	if got.PartyID != partyID || got.Size != 2 || got.Revision != 3 || got.LeaderID != players[0] {
		t.Fatalf("roster = %+v, want party %s, 2 players, revision 3", got, partyID)
	}
	if len(got.Players) != 2 || got.Players[0] != players[0] || got.Players[1] != players[1] {
		t.Fatalf("players = %v, want %v in Session's order", got.Players, players)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
}

// A dissolved party is its own class: formation must report it as a party that is gone rather
// than as a refusal of the key, and must not spend a retry on it.
func TestClientClassifiesAMissingParty(t *testing.T) {
	partyID := uuid.New().String()
	srv, calls := rosterServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"code":"not_found","message":"no such party"}`)
	})

	_, err := New(srv.URL, testKey, time.Second).Roster(context.Background(), partyID)
	if !errors.Is(err, ErrPartyNotFound) {
		t.Fatalf("error = %v, want ErrPartyNotFound", err)
	}
	if errors.Is(err, ErrRefused) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want it distinct from a refusal and from unavailability", err)
	}
	var missing *PartyNotFoundError
	if !errors.As(err, &missing) || missing.PartyID != partyID {
		t.Fatalf("error = %v, want a *PartyNotFoundError naming %s", err, partyID)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1: a 404 is not retried", n)
	}
}

// A wrong role is a refusal: one request, no retry, and the detail is kept for the log line.
func TestClientRefusesAForbiddenKey(t *testing.T) {
	srv, calls := rosterServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"code":"forbidden","message":"this key is not the matchmaker"}`)
	})

	_, err := New(srv.URL, testKey, time.Second).Roster(context.Background(), uuid.New().String())
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("error = %v, want ErrRefused", err)
	}
	if errors.Is(err, ErrUnavailable) || errors.Is(err, ErrPartyNotFound) {
		t.Fatalf("error = %v, want it distinct from unavailability and from a missing party", err)
	}
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Status != http.StatusForbidden {
		t.Fatalf("error = %v, want a *RefusedError with 403", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1: a 403 is not retried", n)
	}
}

// A Session that does not answer in time is unavailable, and the read is attempted once more
// before the formation gives up and returns its claim.
func TestClientReportsATimeout(t *testing.T) {
	srv, calls := rosterServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Longer than the client's timeout: the client gives up, then tries once more.
		time.Sleep(300 * time.Millisecond)
	})

	_, err := New(srv.URL, testKey, 40*time.Millisecond).Roster(context.Background(), uuid.New().String())
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
	var unavailable *UnavailableError
	if !errors.As(err, &unavailable) || unavailable.Status != 0 {
		t.Fatalf("error = %v, want a transport *UnavailableError", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("requests = %d, want 2: a timeout is retried once", n)
	}
}

// A 5xx says nothing about the party, so it is retried exactly once — and a second 5xx is the
// answer, not a third attempt.
func TestClientRetriesAServerErrorOnce(t *testing.T) {
	partyID := uuid.New().String()
	players := []string{uuid.New().String()}
	var n atomic.Int32
	srv, calls := rosterServer(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		writeRoster(w, partyID, players...)
	})

	got, err := New(srv.URL, testKey, time.Second).Roster(context.Background(), partyID)
	if err != nil {
		t.Fatalf("Roster: %v", err)
	}
	if got.Size != 1 || got.Players[0] != players[0] {
		t.Fatalf("roster = %+v, want the answer to the second attempt", got)
	}
	if c := calls.Load(); c != 2 {
		t.Fatalf("requests = %d, want 2", c)
	}

	always, calls := rosterServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, err = New(always.URL, testKey, time.Second).Roster(context.Background(), partyID)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable after the retry", err)
	}
	if c := calls.Load(); c != 2 {
		t.Fatalf("requests = %d, want 2: one attempt and one retry, never a third", c)
	}
}

// A redirect is refused rather than followed: following it would send the party id and the key
// to a server that is not the one configured.
func TestClientRefusesARedirect(t *testing.T) {
	srv, calls := rosterServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://elsewhere.internal/internal/session/parties/x/roster", http.StatusFound)
	})

	_, err := New(srv.URL, testKey, time.Second).Roster(context.Background(), uuid.New().String())
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("error = %v, want ErrRefused", err)
	}
	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Status != http.StatusFound {
		t.Fatalf("error = %v, want a *RefusedError with 302", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
}

// A 200 that is not a roster is refused, not retried, and not decoded into a party with no
// players that formation would then have to guess about.
func TestClientRefusesABodyThatIsNotARoster(t *testing.T) {
	srv, calls := rosterServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>proxy</html>")
	})

	_, err := New(srv.URL, testKey, time.Second).Roster(context.Background(), uuid.New().String())
	if !errors.Is(err, ErrRefused) {
		t.Fatalf("error = %v, want ErrRefused", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("requests = %d, want 1", n)
	}
}
