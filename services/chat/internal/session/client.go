// Package session is chat's client for the two membership reads a channel needs.
//
// Chat stores no membership. A party's members are Session's state and a match's roster is the
// Matchmaker's, and a copy of either would be wrong the moment a party changed or a match was
// re-formed. So a party or match channel is authorised by asking, and the answer is cached for a
// few seconds (internal/chat) rather than written down.
//
// The two reads are on two listeners because two services own the fact. A party's roster is
// Session's (GET /internal/session/parties/{party_id}/roster, which admits session_chat as well
// as the Matchmaker). "Who was in match M" is the Matchmaker's match_player rows — written at
// formation and durable after the party that formed the match has been dissolved — so that read
// is on the Matchmaker's listener (GET /internal/matchmaker/matches/{match_id}/players, admitted
// to chat). Neither is a lookup chat could answer itself, and neither is cached in a table.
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

// The two routes this client reads, each on its own service's configured base URL.
const (
	rosterPrefix       = "/internal/session/parties/"
	rosterSuffix       = "/roster"
	matchPlayersPrefix = "/internal/matchmaker/matches/"
	matchPlayersSuffix = "/players"
)

// maxBody bounds one response. A roster is a party, at most 64 players, so this is generous on
// purpose: the bound is there so a proxy's error page cannot be decoded as a roster.
const maxBody = 64 << 10

// The names the errors carry, so a log line says which deployment is wrong rather than "a
// service". Session is the default because both reads used to be Session's.
const (
	serviceSession    = "session"
	serviceMatchmaker = "matchmaker"
)

// The classes of failure. They are types rather than strings because the caller treats them
// differently: a refusal means the deployed key or route is wrong, an unavailability may come
// right, and the caller fails closed on both — a guessed "yes" is a party's channel open to a
// stranger.
var (
	// ErrRefused is matched by a *RefusedError: the service answered 401/403 or something that
	// is not the contract. It means the configured key is not admitted on that route.
	ErrRefused = errors.New("a service refused the membership read")

	// ErrUnavailable is matched by an *UnavailableError: a transport error, a timeout or a 5xx.
	// The read may well succeed a moment later.
	ErrUnavailable = errors.New("a service is unavailable")
)

// RefusedError is a service's answer that it will not serve this read as it stands. Service names
// which one — Session or the Matchmaker — because the deployment that has to change depends on it.
type RefusedError struct {
	Service string
	Status  int
	Detail  string
}

func (e *RefusedError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("%s refused the membership read (%d)", e.service(), e.Status)
	}
	return fmt.Sprintf("%s refused the membership read (%d): %s", e.service(), e.Status, e.Detail)
}

func (e *RefusedError) Is(target error) bool { return target == ErrRefused }

// service is the name to report, defaulted so the party read's call sites stay one line.
func (e *RefusedError) service() string {
	if e.Service == "" {
		return serviceSession
	}
	return e.Service
}

// UnavailableError is a failure that says nothing about the membership itself.
type UnavailableError struct {
	Service string
	Status  int
	Err     error
}

func (e *UnavailableError) Error() string {
	switch {
	case e.Status != 0:
		return fmt.Sprintf("%s is unavailable (%d)", e.service(), e.Status)
	case e.Err == nil:
		return e.service() + " is unavailable"
	default:
		return e.service() + " is unavailable: " + e.Err.Error()
	}
}

func (e *UnavailableError) Unwrap() error { return e.Err }

func (e *UnavailableError) Is(target error) bool { return target == ErrUnavailable }

func (e *UnavailableError) service() string {
	if e.Service == "" {
		return serviceSession
	}
	return e.Service
}

// Roster is Session's answer: the party, its leader, the player ids of its members, and how
// many there are. It is defined here rather than imported: the two services are separate
// modules on purpose and a shared struct would couple their release cycles for one JSON
// object.
type Roster struct {
	PartyID  string   `json:"party_id"`
	LeaderID string   `json:"leader_id"`
	Players  []string `json:"players"`
	Size     int      `json:"size"`
}

func (r Roster) has(playerID string) bool { return contains(r.Players, playerID) }

// MatchRoster is the Matchmaker's answer: the match and the players it was formed with.
// player_ids is a list even when the match holds nobody, so an empty match is an answer rather
// than a body this client has to guess about.
type MatchRoster struct {
	MatchID string   `json:"match_id"`
	Players []string `json:"player_ids"`
}

func (r MatchRoster) has(playerID string) bool { return contains(r.Players, playerID) }

func contains(ids []string, id string) bool {
	for _, p := range ids {
		if p == id {
			return true
		}
	}
	return false
}

// defaultTimeout bounds one attempt. It is short because a send is waiting on it: a chat
// message that takes five seconds to be authorised has already failed as a chat message.
const defaultTimeout = 2 * time.Second

// endpoint is one internal listener a membership read goes to: where it is, the key presented
// there, and the client that carries them.
//
// Redirects are not followed: neither service answers one, so a 3xx comes from something in
// between, and following it would send the player id and the key to a server that is not the
// one configured.
type endpoint struct {
	baseURL string
	key     string
	http    *http.Client
}

func newEndpoint(baseURL, key string, timeout time.Duration) endpoint {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return endpoint{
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

// Client reads party membership from Session's internal listener.
type Client struct {
	ep endpoint
}

// New returns a client reading from baseURL with the service key key. The key is the file's
// text (a base64url string), sent as the bearer token; surrounding whitespace is trimmed,
// because a trailing newline is not a valid header value and would fail every call. A
// timeout of zero or less means defaultTimeout.
func New(baseURL, key string, timeout time.Duration) *Client {
	return &Client{ep: newEndpoint(baseURL, key, timeout)}
}

// InParty reports whether playerID is one of partyID's members, read from the party's
// roster.
//
// A 404 is a party that no longer exists, which is a "no": the party has been dissolved, so
// nobody is in it. That is the one case where a missing subject is a definite answer rather
// than an unavailability.
func (c *Client) InParty(ctx context.Context, playerID, partyID string) (bool, error) {
	if playerID == "" {
		return false, errors.New("read party membership: player id is required")
	}
	if partyID == "" {
		return false, errors.New("read party membership: party id is required")
	}
	path := rosterPrefix + url.PathEscape(partyID) + rosterSuffix
	body, status, err := c.ep.get(ctx, path)
	if err != nil {
		return false, err
	}
	switch status {
	case http.StatusOK:
		var roster Roster
		if err := json.Unmarshal(body, &roster); err != nil {
			return false, &RefusedError{Status: status, Detail: "the body is not a roster: " + err.Error()}
		}
		return roster.has(playerID), nil
	case http.StatusNotFound:
		return false, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		// A key that Session does not admit on the roster route: a deployment fault, and
		// never a reason to let the player in.
		return false, &RefusedError{Status: status, Detail: detail(body)}
	default:
		if status >= 500 {
			return false, &UnavailableError{Status: status}
		}
		return false, &RefusedError{Status: status, Detail: detail(body)}
	}
}

// Matchmaker reads match membership from the Matchmaker's internal listener. It is a separate
// client from Client because it is a separate service: a match's roster outlives the party that
// formed it, so the question is the Matchmaker's to answer, on its own listener, with the key
// chat holds for it (matchmaker_chat).
type Matchmaker struct {
	ep endpoint
}

// NewMatchmaker returns a client reading from baseURL with the service key key, with the same
// key and timeout contract as New.
func NewMatchmaker(baseURL, key string, timeout time.Duration) *Matchmaker {
	return &Matchmaker{ep: newEndpoint(baseURL, key, timeout)}
}

// InMatch reports whether playerID was one of matchID's players, read from the Matchmaker's
// match roster.
//
// A 404 is a match this instance never formed. It is a "no" rather than a refusal: the scope
// the channel names has no roster, so nobody was in it — the same answer a dissolved party
// gets. Anything else that is not a roster is a refusal or an unavailability, and the caller
// fails closed on both, because "the Matchmaker could not answer" must never read as "yes".
func (m *Matchmaker) InMatch(ctx context.Context, playerID, matchID string) (bool, error) {
	if playerID == "" {
		return false, errors.New("read match membership: player id is required")
	}
	if matchID == "" {
		return false, errors.New("read match membership: match id is required")
	}
	path := matchPlayersPrefix + url.PathEscape(matchID) + matchPlayersSuffix
	body, status, err := m.ep.get(ctx, path)
	if err != nil {
		return false, err
	}
	switch status {
	case http.StatusOK:
		var roster MatchRoster
		if err := json.Unmarshal(body, &roster); err != nil {
			return false, &RefusedError{Service: serviceMatchmaker, Status: status, Detail: "the body is not a match roster: " + err.Error()}
		}
		// An answer about a different match is not an answer to this question: admitting it
		// would let one match's roster authorise another's channel.
		if roster.MatchID != "" && roster.MatchID != matchID {
			return false, &RefusedError{Service: serviceMatchmaker, Status: status,
				Detail: fmt.Sprintf("the answer names match %q, not %q", roster.MatchID, matchID)}
		}
		return roster.has(playerID), nil
	case http.StatusNotFound:
		return false, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		// chat's key is not admitted on the match roster: the platform's answer is either
		// missing or admits another role, and the player must not be let in on a guess.
		return false, &RefusedError{Service: serviceMatchmaker, Status: status, Detail: detail(body)}
	default:
		if status >= 500 {
			return false, &UnavailableError{Service: serviceMatchmaker, Status: status}
		}
		return false, &RefusedError{Service: serviceMatchmaker, Status: status, Detail: detail(body)}
	}
}

// Membership answers both of chat's membership questions, each from the service that owns it:
// party membership from Session (Party) and match membership from the Matchmaker (Match). It is
// what internal/chat holds, so that package authorises through one interface without either
// client knowing the other exists. Both fields must be set.
type Membership struct {
	Party *Client
	Match *Matchmaker
}

// InParty reports whether playerID is one of partyID's members.
func (m Membership) InParty(ctx context.Context, playerID, partyID string) (bool, error) {
	return m.Party.InParty(ctx, playerID, partyID)
}

// InMatch reports whether playerID was one of matchID's players.
func (m Membership) InMatch(ctx context.Context, playerID, matchID string) (bool, error) {
	return m.Match.InMatch(ctx, playerID, matchID)
}

// get performs one request on one endpoint and returns the body and status.
func (e endpoint) get(ctx context.Context, path string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.baseURL+path, nil)
	if err != nil {
		return nil, 0, &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+e.key)

	resp, err := e.http.Do(req)
	if err != nil {
		return nil, 0, &UnavailableError{Err: err}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, 0, &UnavailableError{Status: resp.StatusCode, Err: err}
	}
	return body, resp.StatusCode, nil
}

// detail is the front of a service's error body, for a log line. It carries a code and a
// message and never a key; the limit keeps a proxy's HTML error page out of the log.
func detail(body []byte) string {
	const limit = 512
	if len(body) > limit {
		body = body[:limit]
	}
	return strings.TrimSpace(string(body))
}

// ageSuffix is the per-player age state read on Session's internal listener (design/41),
// admitted to session_chat.key.
const (
	agePrefix = "/internal/session/players/"
	ageSuffix = "/age"
)

// AgeState is Session's answer about one player's age and consent.
type AgeState struct {
	PlayerID   string `json:"player_id"`
	AgeState   string `json:"age_state"`
	Restricted bool   `json:"restricted"`
}

// Age answers chat's age-gate question from Session: whether a player is restricted, which is a
// minor without consent, and, when UnknownRestricted is set (CHAT_AGE_UNKNOWN_RESTRICTED), a
// player whose age the game has not recorded too.
type Age struct {
	Client            *Client
	UnknownRestricted bool
}

// Restricted implements chat.AgeGate.
func (a Age) Restricted(ctx context.Context, playerID string) (bool, error) {
	st, err := a.Client.AgeState(ctx, playerID)
	if err != nil {
		return false, err
	}
	if st.Restricted {
		return true, nil
	}
	return a.UnknownRestricted && st.AgeState != "minor" && st.AgeState != "verified_adult", nil
}

// AgeState reads one player's age state. A player Session has no row for is answered as
// "unknown" by Session itself (200), so every status but 200 is a failure here and the caller
// fails closed on it.
func (c *Client) AgeState(ctx context.Context, playerID string) (AgeState, error) {
	if playerID == "" {
		return AgeState{}, errors.New("read age state: player id is required")
	}
	body, status, err := c.ep.get(ctx, agePrefix+url.PathEscape(playerID)+ageSuffix)
	if err != nil {
		return AgeState{}, err
	}
	switch {
	case status == http.StatusOK:
		var st AgeState
		if err := json.Unmarshal(body, &st); err != nil || st.AgeState == "" {
			return AgeState{}, &RefusedError{Status: status, Detail: "the body is not an age state"}
		}
		return st, nil
	case status >= 500:
		return AgeState{}, &UnavailableError{Status: status}
	default:
		return AgeState{}, &RefusedError{Status: status, Detail: detail(body)}
	}
}
