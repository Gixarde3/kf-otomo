// Package allocation is the matchmaker's client for the Allocator's match reservation.
//
// A formed match needs a server before it is a match anyone can play, and the hold on that
// server has to be given back when the match cannot be written. The Allocator serves both
// halves on its internal listener — POST /internal/matches reserves one server for a whole
// match and answers with the descriptor a client connects with, and
// DELETE /internal/allocations/{id} ends the hold — and this package is the only place the
// matchmaker talks to them (design/19 D-M4 and MA-2 name the route; the Allocator's README
// fixes its shapes).
//
// Nothing here knows what a party or a lane is. The caller says how big the match is and which
// transport it is played on, which is all the Allocator's capacity check needs, and gets back
// where the match is played.
package allocation

import (
	"bytes"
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

// The two paths on the matchmaker's configured Allocator URL. Both are the Allocator's internal
// listener, which admits only the matchmaker role on them.
const (
	reservePath     = "/internal/matches"
	allocationsPath = "/internal/allocations/"
)

// The three classes of failure, and why they are types rather than strings. A caller decides
// between them: a no_capacity retry can succeed, a refusal needs a deployment, and an
// unavailability is worth one more attempt now and a return to the queue after that.
var (
	// ErrNoCapacity is matched by a *NoCapacityError: the Allocator answered 503 no_capacity —
	// no free server of that transport had room for the match. The parties stay queued and the
	// lane is attempted again, which is the only thing that can fix it.
	ErrNoCapacity = errors.New("the allocator has no server with capacity")

	// ErrRefused is matched by a *RefusedError: the Allocator answered a 4xx — an unknown
	// transport, a malformed match, a match id already holding a server of a different size.
	// Presenting the same request again changes nothing, so this client does not retry it.
	ErrRefused = errors.New("the allocator refused the reservation")

	// ErrUnavailable is matched by an *UnavailableError: a transport error, a timeout or a 5xx
	// that is not no_capacity. The reservation may well succeed a moment later, so the client
	// retries once.
	ErrUnavailable = errors.New("the allocator is unavailable")
)

// NoCapacityError is the Allocator's 503 no_capacity: the request was understood and there is
// no server to give it. It is separate from UnavailableError because it says something about the
// pool rather than about the Allocator, and an operator reads the two differently.
type NoCapacityError struct {
	Detail string // the code and message the Allocator sent, trimmed; never the key
}

func (e *NoCapacityError) Error() string {
	if e.Detail == "" {
		return "the allocator has no server with capacity (503)"
	}
	return "the allocator has no server with capacity: " + e.Detail
}

// Is makes errors.Is(err, ErrNoCapacity) true for every no_capacity answer.
func (e *NoCapacityError) Is(target error) bool { return target == ErrNoCapacity }

// RefusedError is an answer that says the reservation will not be made as it stands: a 4xx, a
// redirect this client refuses to follow, or an answer whose shape is not the contract.
type RefusedError struct {
	Status int    // the HTTP status
	Code   string // the COM-5 code the Allocator sent, when it sent one
	Detail string // the code and message, trimmed; never the key
}

func (e *RefusedError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("the allocator refused the reservation (%d)", e.Status)
	}
	return fmt.Sprintf("the allocator refused the reservation (%d): %s", e.Status, e.Detail)
}

// Is makes errors.Is(err, ErrRefused) true for every refusal.
func (e *RefusedError) Is(target error) bool { return target == ErrRefused }

// UnavailableError is a failure that says nothing about the request: the connection, the
// timeout, or a 5xx. It is what the retry is for.
type UnavailableError struct {
	Status int   // the HTTP status, 0 for a transport failure
	Err    error // the transport, encoding or timeout error
}

func (e *UnavailableError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("the allocator is unavailable (%d)", e.Status)
	}
	if e.Err == nil {
		return "the allocator is unavailable"
	}
	return "the allocator is unavailable: " + e.Err.Error()
}

func (e *UnavailableError) Unwrap() error { return e.Err }

// Is makes errors.Is(err, ErrUnavailable) true for every unavailability.
func (e *UnavailableError) Is(target error) bool { return target == ErrUnavailable }

// defaultTimeout bounds one attempt. A formation that is waiting on the Allocator is holding a
// claim on the lane's parties, so a slow Allocator must not hold it for longer than it takes to
// give up: the claim's TTL is the outer bound and this is the inner one.
const defaultTimeout = 5 * time.Second

// retryDelay is how long the single retry waits. The caller has already failed once; a second
// immediate attempt mostly repeats the same connection error.
const retryDelay = 100 * time.Millisecond

// maxBodyBytes bounds what this client reads from one answer, so a proxy's error page cannot be
// buffered whole.
const maxBodyBytes = 64 << 10

// Request is one match reservation: the matchmaker's match id, how many players the match holds
// and the transport it is played on.
//
// PlayerCount is the size the match is reserving for. The Allocator checks a server's capacity
// against it (MA-1 makes a server's capacity its match size), so a match of two parties of four
// reserves an eight-player server whether or not a roster named them.
//
// Transport selects the kind of server the reservation may take. An empty one is the Allocator's
// default, otomo-udp.
type Request struct {
	MatchID     string
	PlayerCount int
	Transport   string
	// HostCandidates are the players who may host a p2p_host match (design 31 §2): the roster,
	// without host profiles until Session publishes them, so the Allocator needs
	// ALLOCATOR_P2P_ALLOW_UNPROFILED to pick from them. Empty for every other transport.
	HostCandidates []string
	// LeaderID is the party leader who wins a host-selection tie (design 31 §2): with candidates
	// that carry no host profile, every one ties, so this is the host. Empty for every other
	// transport, and when the parties name no leader.
	LeaderID string
	// Region is the region the match is to be played in (design/43), sent as the body's
	// region. Empty sends none: the Allocator's own region, as before. A Router routes on it
	// and clears it for the local region.
	Region string
}

// matchBody is the wire body. It is defined here rather than imported: the two services are
// separate modules on purpose, and a shared struct would couple their release cycles for one
// JSON object.
type matchBody struct {
	MatchID        string          `json:"match_id"`
	PlayerCount    int             `json:"player_count"`
	Transport      string          `json:"transport,omitempty"`
	Region         string          `json:"region,omitempty"`
	HostCandidates []hostCandidate `json:"host_candidates,omitempty"`
	LeaderID       string          `json:"leader_id,omitempty"`
}

// hostCandidate is one entry of host_candidates; only the id is known here.
type hostCandidate struct {
	PlayerID string `json:"player_id"`
}

// Descriptor is the Allocator's connection descriptor: where the match is played and how a client
// reaches it (design/22 §2.2).
//
// It is decoded so the caller can read the transport and the region without parsing JSON, while
// Reservation.DescriptorJSON keeps the object as the Allocator sent it. The two shapes are one
// per transport — otomo-udp has Endpoint, a room server has Host and Ports — and both are
// optional so a descriptor states only what its transport has.
type Descriptor struct {
	Transport string   `json:"transport"`
	Region    string   `json:"region,omitempty"`
	Endpoint  *Address `json:"endpoint,omitempty"`
	Host      string   `json:"host,omitempty"`
	Ports     *Ports   `json:"ports,omitempty"`
	Room      string   `json:"room,omitempty"`
	// HostPlayerID is the chosen host of a p2p_host room; each player compares it with its own id.
	HostPlayerID string            `json:"host_player_id,omitempty"`
	Proxied      bool              `json:"proxied"`
	Meta         map[string]string `json:"meta,omitempty"`
}

// Address is an otomo-udp endpoint: the Gameplay Proxy's address and UDP port. ProxyID
// names the registered proxy behind it (design/39 §3) and is absent when the Allocator
// placed the match without its proxy registry.
type Address struct {
	Address string `json:"address"`
	Port    int    `json:"port"`
	ProxyID string `json:"proxy_id,omitempty"`
}

// Ports is a room server's port triple: a client needs all three to join.
type Ports struct {
	Master int `json:"master"`
	Game   int `json:"game"`
	Name   int `json:"name"`
}

// Reservation is the Allocator's answer: the hold's identity, the match it is for, and the
// descriptor to hand to a client.
type Reservation struct {
	AllocationID string
	// MatchID is echoed by the Allocator. It is not used as a key anywhere in this service — the
	// match id formation generated is the one the match is written under — but a caller can compare
	// the two when a bug is suspected.
	MatchID     string
	ServerID    string
	Status      string
	PlayerCount int
	ExpiresAt   time.Time
	Descriptor  Descriptor
	// DescriptorJSON is the descriptor exactly as the Allocator sent it, so the match row can keep
	// it byte for byte and a later player-facing API can hand it to a client without this service
	// having to model every transport's fields.
	DescriptorJSON json.RawMessage
}

// matchResponse mirrors the Allocator's POST /internal/matches answer.
type matchResponse struct {
	AllocationID string          `json:"allocation_id"`
	MatchID      string          `json:"match_id"`
	ServerID     string          `json:"server_id"`
	Status       string          `json:"status"`
	PlayerCount  int             `json:"player_count"`
	Descriptor   json.RawMessage `json:"descriptor"`
	ExpiresAt    time.Time       `json:"expires_at"`
}

// errorEnvelope is the COM-5 body every Allocator refusal uses.
type errorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// codeNoCapacity is the Allocator's code for a 503 that a retry can fix.
const codeNoCapacity = "no_capacity"

// maxPlayerCount is the schema's ceiling on match.player_count and the Allocator's on
// player_count. A larger request is refused here rather than turned into a 400.
const maxPlayerCount = 64

// The results a reservation call is counted under (03-matchmaker §10,
// matchmaker_allocator_calls_total). A refusal is an error here: the label says what the
// Allocator did with the call, and a refused call reserved nothing.
const (
	ResultCreated    = "created"
	ResultExisting   = "existing"
	ResultNoCapacity = "no_capacity"
	ResultError      = "error"
)

// CallObserver is told about every reservation call this client makes, retries included: what
// the Allocator answered and how long the call took.
type CallObserver interface {
	AllocatorCall(result string, took time.Duration)
}

// Client reserves servers for matches on the Allocator's internal listener.
type Client struct {
	baseURL  string
	key      string
	http     *http.Client
	observer CallObserver
}

// WithObserver sets who is told about each reservation call, and returns the client.
func (c *Client) WithObserver(o CallObserver) *Client {
	c.observer = o
	return c
}

// observe tells the observer about one reservation call, when there is one.
func (c *Client) observe(err error, created bool, took time.Duration) {
	if c.observer == nil {
		return
	}
	result := ResultError
	switch {
	case err == nil && created:
		result = ResultCreated
	case err == nil:
		result = ResultExisting
	case errors.Is(err, ErrNoCapacity):
		result = ResultNoCapacity
	}
	c.observer.AllocatorCall(result, took)
}

// New returns a client reserving on baseURL with the service key key. The key is the file's text
// (a base64url string), sent as the bearer token; surrounding whitespace is trimmed, because a
// trailing newline is not a valid header value and would fail every call. A timeout of zero or
// less means defaultTimeout.
//
// Redirects are not followed. The Allocator never answers one, so a 3xx comes from something in
// between, and following it would send the match, the key and then a DELETE to a server that is
// not the one configured.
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

// Reserve holds one server for the whole match and answers with where it is played.
//
// It answers nil error only on the Allocator's 201 (new) or 200 (the same match, size and
// transport again — the route is idempotent per match id, which is what makes a retry safe).
//
// The retry is one attempt, once, and only for a failure that says nothing about the request: a
// transport error, a timeout, a 5xx. A 4xx is not retried — an unknown transport or a malformed
// match id needs a deployment, and repeating it here would only delay the lane's next attempt.
// A 503 no_capacity is a 5xx and gets the same one retry: a pool that is momentarily between
// servers can have one a hundred milliseconds later, and a pool that is genuinely full answers
// the same both times.
func (c *Client) Reserve(ctx context.Context, req Request) (Reservation, error) {
	if req.MatchID == "" {
		return Reservation{}, errors.New("reserve a match: match id is required")
	}
	if req.PlayerCount < 1 || req.PlayerCount > maxPlayerCount {
		return Reservation{}, fmt.Errorf("reserve a match: player count must be 1 to %d, got %d", maxPlayerCount, req.PlayerCount)
	}

	// The wire shape has the same fields as Request and different json names, so the conversion is
	// the encoding step: the caller's struct never reaches the wire as it is.
	body := matchBody{MatchID: req.MatchID, PlayerCount: req.PlayerCount, Transport: req.Transport, Region: req.Region, LeaderID: req.LeaderID}
	for _, id := range req.HostCandidates {
		body.HostCandidates = append(body.HostCandidates, hostCandidate{PlayerID: id})
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Reservation{}, fmt.Errorf("reserve a match: encode: %w", err)
	}

	var lastErr error
	for attempt := range 2 {
		if attempt > 0 {
			if err := pause(ctx); err != nil {
				return Reservation{}, err
			}
		}
		start := time.Now()
		reservation, created, err := c.postMatch(ctx, payload)
		c.observe(err, created, time.Since(start))
		if err == nil {
			return reservation, nil
		}
		lastErr = err
		if !retryable(err) {
			return Reservation{}, err
		}
	}
	return Reservation{}, lastErr
}

// postMatch is one attempt: build the request, send it, and classify the answer.
func (c *Client) postMatch(ctx context.Context, payload []byte) (Reservation, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+reservePath, bytes.NewReader(payload))
	if err != nil {
		return Reservation{}, false, &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key)

	resp, err := c.http.Do(req)
	if err != nil {
		// A refusal of the connection, not of the reservation: DNS, connection refused, a timeout.
		return Reservation{}, false, &UnavailableError{Err: err}
	}
	defer drainClose(resp)

	switch {
	case resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK:
		var body matchResponse
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&body); err != nil {
			// The Allocator did reserve something; it is the answer this client cannot read. The
			// route is idempotent per match id, so the retry asks for the same match and gets the
			// same allocation rather than a second server. If the second answer is unreadable too,
			// the hold is left to expire on its own — the one case where capacity is lost without
			// this service being able to release it.
			return Reservation{}, false, &UnavailableError{Status: resp.StatusCode, Err: fmt.Errorf("read the answer: %w", err)}
		}
		if body.AllocationID == "" || len(body.Descriptor) == 0 {
			// A 201 without an id or a descriptor is the two services disagreeing about the
			// contract, not a reservation anyone can use.
			return Reservation{}, false, &RefusedError{Status: resp.StatusCode, Detail: "the answer carries no allocation_id or no descriptor"}
		}
		var descriptor Descriptor
		if err := json.Unmarshal(body.Descriptor, &descriptor); err != nil {
			return Reservation{}, false, &RefusedError{Status: resp.StatusCode, Detail: "the descriptor is not an object: " + err.Error()}
		}
		return Reservation{
			AllocationID:   body.AllocationID,
			MatchID:        body.MatchID,
			ServerID:       body.ServerID,
			Status:         body.Status,
			PlayerCount:    body.PlayerCount,
			ExpiresAt:      body.ExpiresAt,
			Descriptor:     descriptor,
			DescriptorJSON: body.Descriptor,
		}, resp.StatusCode == http.StatusCreated, nil

	case resp.StatusCode == http.StatusServiceUnavailable:
		code, detail := errorDetail(resp)
		if code == codeNoCapacity {
			return Reservation{}, false, &NoCapacityError{Detail: detail}
		}
		// A 503 this build does not recognise is still the Allocator saying "not now".
		return Reservation{}, false, &UnavailableError{Status: resp.StatusCode}

	case resp.StatusCode >= 500:
		return Reservation{}, false, &UnavailableError{Status: resp.StatusCode}

	default:
		// 4xx, and anything else that is not a reservation: a redirect this client refused to
		// follow, or a status the contract does not produce. None of them is fixed by repeating.
		code, detail := errorDetail(resp)
		return Reservation{}, false, &RefusedError{Status: resp.StatusCode, Code: code, Detail: detail}
	}
}

// Release ends a reservation and returns its server to the pool.
//
// It is the other half of Reserve and is meant to be called when a reservation was made but the
// match it was made for will not be written — a lost claim, a database error, a crash the caller
// survived. A 204 and a 404 both answer nil: the Allocator answers 204 for an allocation that
// already ended, and a 404 means there is no such hold to end, which is the state the caller
// wanted. A retried release is therefore a no-op, which is what makes the one retry safe.
//
// An empty id answers an error rather than sending a request that can only be a 400.
func (c *Client) Release(ctx context.Context, allocationID string) error {
	if allocationID == "" {
		return errors.New("release an allocation: allocation id is required")
	}
	var lastErr error
	for attempt := range 2 {
		if attempt > 0 {
			if err := pause(ctx); err != nil {
				return err
			}
		}
		err := c.delete(ctx, allocationID)
		if err == nil {
			return nil
		}
		lastErr = err
		if !retryable(err) {
			return err
		}
	}
	return lastErr
}

// delete is one release attempt.
func (c *Client) delete(ctx context.Context, allocationID string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete,
		c.baseURL+allocationsPath+url.PathEscape(allocationID), nil)
	if err != nil {
		return &UnavailableError{Err: fmt.Errorf("build the request: %w", err)}
	}
	req.Header.Set("Authorization", "Bearer "+c.key)

	resp, err := c.http.Do(req)
	if err != nil {
		return &UnavailableError{Err: err}
	}
	defer drainClose(resp)

	switch {
	case resp.StatusCode == http.StatusNoContent, resp.StatusCode == http.StatusNotFound:
		return nil
	case resp.StatusCode >= 500:
		return &UnavailableError{Status: resp.StatusCode}
	default:
		code, detail := errorDetail(resp)
		return &RefusedError{Status: resp.StatusCode, Code: code, Detail: detail}
	}
}

// retryable reports whether a failure is worth one more attempt: one that says nothing about the
// request itself. no_capacity belongs here because it is the pool's state, not the request's.
func retryable(err error) bool {
	return errors.Is(err, ErrUnavailable) || errors.Is(err, ErrNoCapacity)
}

// pause waits out retryDelay, or gives up when the context ends first. It answers an
// UnavailableError rather than ctx.Err() so a caller that only distinguishes the three classes of
// failure still reads a cancelled formation as "the Allocator was not reached".
func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return &UnavailableError{Err: ctx.Err()}
	case <-time.After(retryDelay):
		return nil
	}
}

// errorDetail reads the front of an error body: the COM-5 code and message when the body is one,
// the raw text when it is not. The limit keeps a proxy's HTML error page out of the log line.
func errorDetail(resp *http.Response) (code, detail string) {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	trimmed := strings.TrimSpace(string(raw))
	var envelope errorEnvelope
	if err := json.Unmarshal([]byte(trimmed), &envelope); err == nil && envelope.Error.Code != "" {
		code = envelope.Error.Code
		if envelope.Error.Message != "" {
			return code, code + ": " + envelope.Error.Message
		}
	}
	return code, trimmed
}

// drainClose empties and closes the body so the connection can be reused.
func drainClose(resp *http.Response) {
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}
