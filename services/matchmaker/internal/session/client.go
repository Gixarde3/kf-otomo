// Package session is the matchmaker's client for Session's internal party roster read.
//
// It exists because the matchmaker must never be told who was in a party by the caller that
// queued it: a queue entry holds no player identity (03 §3), and a request body that named
// players would let a party put someone in a match they never queued for. Session owns
// membership, so formation reads it from Session's `GET
// /internal/session/parties/{party_id}/roster` (design/19 MS-1) — membership only,
// with no presence, so a member whose heartbeat lapsed is still in the match. This package is
// the only place the matchmaker presents `session_matchmaker.key`.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// rosterPrefix and rosterSuffix build the path this client reads, on the matchmaker's
// configured Session URL. It is Session's internal listener, which admits only the
// matchmaker role on this route.
const (
	rosterPrefix = "/internal/session/parties/"
	rosterSuffix = "/roster"
)

// maxRosterBody bounds one response. A party holds at most 64 players, so this is generous;
// the point is that a proxy's error page or a runaway body cannot be decoded as a roster.
const maxRosterBody = 64 << 10

// The classes of failure, and why they are types rather than strings. Formation decides
// between them: a party that does not exist cannot be formed, a refusal needs a deployment,
// and an unavailability is worth one more attempt before the parties go back to the queue.
var (
	// ErrPartyNotFound is matched by a *PartyNotFoundError: Session answered 404, so the
	// party the queue entry names has been dissolved. Presenting the same read again changes
	// nothing.
	ErrPartyNotFound = errors.New("session has no such party")

	// ErrRefused is matched by a *RefusedError: Session answered a 4xx other than 404, or a
	// 200 whose body is not the roster contract. The key or the role is wrong, or the request
	// is; neither is fixed by repeating it.
	ErrRefused = errors.New("session refused the roster read")

	// ErrUnavailable is matched by an *UnavailableError: a transport error, a timeout or a 5xx.
	// The read may well succeed a moment later, so the client retries once.
	ErrUnavailable = errors.New("session is unavailable")
)

// PartyNotFoundError is Session's 404 for a party id it does not hold. It is its own type
// because formation reports it differently from a refusal: the party is gone, so the entry it
// was queued through has no roster to record.
type PartyNotFoundError struct {
	PartyID string
}

func (e *PartyNotFoundError) Error() string {
	return fmt.Sprintf("session has no party %s (404)", e.PartyID)
}

// Is makes errors.Is(err, ErrPartyNotFound) true for every missing party.
func (e *PartyNotFoundError) Is(target error) bool { return target == ErrPartyNotFound }

// RefusedError is Session's answer that it will not serve this read as it stands: a 4xx, a
// redirect this client refuses to follow, or a body that is not the contract.
type RefusedError struct {
	Status int    // the HTTP status, 0 when Session answered something unreadable
	Detail string // the code and message Session sent, trimmed; never the key
}

func (e *RefusedError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("session refused the roster read (%d)", e.Status)
	}
	return fmt.Sprintf("session refused the roster read (%d): %s", e.Status, e.Detail)
}

// Is makes errors.Is(err, ErrRefused) true for every refusal.
func (e *RefusedError) Is(target error) bool { return target == ErrRefused }

// UnavailableError is a failure that says nothing about the party: the connection, the
// timeout, or a 5xx. It is what the retry is for.
type UnavailableError struct {
	Status int   // the HTTP status, 0 for a transport failure
	Err    error // the transport or timeout error
}

func (e *UnavailableError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("session is unavailable (%d)", e.Status)
	}
	return "session is unavailable: " + e.Err.Error()
}

func (e *UnavailableError) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrUnavailable) true for every unavailability.
func (e *UnavailableError) Is(target error) bool { return target == ErrUnavailable }

// defaultTimeout bounds one attempt. A formation waiting on it holds a claim on the lane's
// parties, so the read has to give up quickly enough for the claim to be released and the lane
// tried again, rather than outliving MATCHMAKER_FORMATION_CLAIM_TTL.
const defaultTimeout = 5 * time.Second

// retryDelay is how long the single retry waits. The caller has already failed once; a second
// immediate attempt mostly repeats the same connection error.
const retryDelay = 100 * time.Millisecond

// Roster is Session's answer: the party, its leader, the player ids of its members in the
// party's own order (longest-standing first), how many there are, and the revision they were
// read at. It is defined here rather than imported: the two services are separate modules on
// purpose, and a shared struct would couple their release cycles for the sake of one JSON
// object.
type Roster struct {
	PartyID  string   `json:"party_id"`
	LeaderID string   `json:"leader_id"`
	Players  []string `json:"players"`
	Size     int      `json:"size"`
	Revision int      `json:"revision"`
}

// Client reads party rosters from Session's internal listener.
type Client struct {
	baseURL string
	key     string
	http    *http.Client
}

// New returns a client reading from baseURL with the service key key. The key is the file's
// text (a base64url string), sent as the bearer token; surrounding whitespace is trimmed,
// because a trailing newline is not a valid header value and would fail every call. A timeout
// of zero or less means defaultTimeout.
//
// Redirects are not followed. Session never answers one, so a 3xx comes from something in
// between, and following it would send the party id and the key to a server that is not the one
// configured — whose 200 would then be read as a roster.
func New(baseURL, key string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		key:     strings.TrimSpace(key),
		http: &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// Roster reads one party's members.
//
// It answers a roster only on Session's 200. Every other outcome is an error, because a match
// written without the players its party holds would authorise a claim for nobody and a repair
// from nothing. A transport error, a timeout or a 5xx is retried exactly once; a 4xx is not,
// because a wrong key or a dissolved party needs a deployment or a decision, not another
// request.
func (c *Client) Roster(ctx context.Context, partyID string) (Roster, error) {
	if partyID == "" {
		return Roster{}, errors.New("read a roster: party id is required")
	}

	var lastErr error
	for attempt := range 2 {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return Roster{}, fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
			case <-time.After(retryDelay):
			}
		}
		got, err := c.get(ctx, partyID)
		if err == nil {
			return got, nil
		}
		lastErr = err
		if !errors.Is(err, ErrUnavailable) {
			return Roster{}, err
		}
	}
	return Roster{}, lastErr
}

// get is one attempt: build the request, send it, and classify the answer.
func (c *Client) get(ctx context.Context, partyID string) (Roster, error) {
	target := c.baseURL + rosterPrefix + url.PathEscape(partyID) + rosterSuffix
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return Roster{}, &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)

	resp, err := c.http.Do(req)
	if err != nil {
		// A refusal of the connection, not of the read: DNS, connection refused, a timeout.
		return Roster{}, &UnavailableError{Err: err}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	switch {
	case resp.StatusCode == http.StatusOK:
		var got Roster
		dec := json.NewDecoder(io.LimitReader(resp.Body, maxRosterBody))
		if err := dec.Decode(&got); err != nil {
			// A 200 that is not a roster is not a roster. Retrying would re-read the same
			// disagreement, so it is a refusal rather than an unavailability.
			return Roster{}, &RefusedError{Status: resp.StatusCode, Detail: "the body is not a roster: " + err.Error()}
		}
		return got, nil
	case resp.StatusCode == http.StatusNotFound:
		return Roster{}, &PartyNotFoundError{PartyID: partyID}
	case resp.StatusCode >= 500:
		// 502 from a proxy in front of a restarting Session, or Session's own 500: the party is
		// not the problem and the moment is.
		return Roster{}, &UnavailableError{Status: resp.StatusCode}
	default:
		// 401/403, a redirect this client refused to follow, a 2xx that is not the contract.
		return Roster{}, &RefusedError{Status: resp.StatusCode, Detail: detail(resp)}
	}
}

// detail reads the front of Session's error body for a log line. The body carries a code and a
// message and never a key; the limit keeps a proxy's HTML error page out of the log.
func detail(resp *http.Response) string {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return strings.TrimSpace(string(raw))
}
