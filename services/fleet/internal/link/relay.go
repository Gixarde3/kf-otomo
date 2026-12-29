// The relay: the control plane's calls into a region's Allocator, and the Allocator's
// callbacks back, carried over the region's outbound link (design/40 §9, design/43 §6).
//
// A region opens no inbound port, so the control plane cannot dial its Allocator. The
// region's agent holds a long poll on /v1/relay/poll instead; a control-plane service
// (the Matchmaker) calls this service's internal listener at
// /internal/regions/{region}/allocator/<an Allocator route>, the call is queued for
// that region, handed to the agent's poll, executed by the agent against its own
// Allocator, and the answer comes back on /v1/relay/respond to the caller still waiting.
// The other direction is inline: the agent posts the Allocator's callback to
// /v1/relay/callback and this service forwards it to the Matchmaker or Session.
//
// Both directions are allow-listed by route, on both ends, and keep the caller's own
// service key: the relay authenticates the region (its certificate) and nothing else, so
// a region can reach only the callback routes, and only with a key those services
// accept, and the control plane can reach only the Allocator routes listed here.
package link

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// RelayHold is how long a poll is held open when nothing is waiting. It is well inside
// the link listener's write timeout (FLEET_WRITE_TIMEOUT, 15 s by default).
const RelayHold = 10 * time.Second

// relayBatch is the most calls one poll hands over.
const relayBatch = 16

// relayPickup is how long a queued call waits for an agent to take it. A call no agent
// took was never executed, so the caller is told the region is unreachable and may act
// on that (the Matchmaker treats it as "nothing was reserved, try elsewhere").
const relayPickup = 3 * time.Second

// relayAnswer bounds the wait for an answer once an agent took the call.
const relayAnswer = 15 * time.Second

// relayPollerFresh is how recently an agent must have polled for its region to count as
// connected: a call for a region nobody polls is refused at once instead of waiting.
const relayPollerFresh = RelayHold + 5*time.Second

// MaxRelayBody bounds a relayed body in either direction.
const MaxRelayBody = 256 << 10

// RelayHeaders are the only request headers a relay carries.
var RelayHeaders = []string{"Authorization", "Content-Type", "X-Request-Id"}

// Route is one allow-listed method and path; a {name} segment matches one segment.
type Route struct {
	Method string
	Path   string
}

// AllocatorRoutes are the Allocator routes the control plane may call in a region:
// what the Matchmaker needs to place a match there, mint its tickets, sign a peer-hosted
// roster, read it back for repair and release it, and list the region's proxies.
var AllocatorRoutes = []Route{
	{http.MethodPost, "/internal/matches"},
	{http.MethodGet, "/internal/matches/{match_id}"},
	{http.MethodPost, "/internal/matches/{match_id}/tickets"},
	{http.MethodGet, "/internal/matches/{match_id}/host"},
	{http.MethodPost, "/internal/matches/{match_id}/roster"},
	{http.MethodDelete, "/internal/allocations/{allocation_id}"},
	{http.MethodGet, "/internal/proxies"},
}

// CallbackRoutes are the control-plane routes a region's Allocator may call back, by
// target service: a match's end to the Matchmaker, a party allocation's end to Session.
var CallbackRoutes = map[string][]Route{
	"matchmaker": {{http.MethodPost, "/internal/matchmaker/matches/{match_id}/ended"}},
	"session":    {{http.MethodPost, "/internal/session/allocations/{allocation_id}/ended"}},
}

// Allowed reports whether method and target (a path, optionally with a query) match one
// of routes. The path must be clean: no dot segments, no empty segments, no escapes, and
// each {name} segment is 1-64 of [A-Za-z0-9._-].
func Allowed(routes []Route, method, target string) bool {
	path, query, _ := strings.Cut(target, "?")
	if query != "" {
		if _, err := url.ParseQuery(query); err != nil {
			return false
		}
	}
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "%\\") {
		return false
	}
	segs := strings.Split(path[1:], "/")
	for _, rt := range routes {
		if rt.Method != method {
			continue
		}
		want := strings.Split(rt.Path[1:], "/")
		if len(want) != len(segs) {
			continue
		}
		ok := true
		for i, w := range want {
			if strings.HasPrefix(w, "{") {
				ok = ok && safeSegment(segs[i])
			} else {
				ok = ok && w == segs[i]
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func safeSegment(s string) bool {
	if s == "" || len(s) > 64 || s == "." || s == ".." {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// Errors of Hub.Do.
var (
	// ErrRegionUnreachable: no agent of the region took the call, so it was not executed.
	ErrRegionUnreachable = errors.New("the region's agent is not connected")
	// ErrRelayTimeout: an agent took the call and no answer came back in time. The call
	// may have been executed.
	ErrRelayTimeout = errors.New("the region did not answer in time")
	// ErrNotRelayed: the route is not one the relay carries.
	ErrNotRelayed = errors.New("the route is not relayed")
)

// Hub queues the control plane's calls per region and matches the agents' answers to
// them. It lives in one process: the fleet service runs as one copy (design/43 §6).
type Hub struct {
	now func() time.Time

	mu       sync.Mutex
	regions  map[string]*relayQueue
	inflight map[string]*relayCall
}

type relayQueue struct {
	pending  []*relayCall
	wake     chan struct{} // closed and replaced when a call is queued
	lastPoll time.Time
	polling  int
}

type relayCall struct {
	region string
	req    RelayRequest
	taken  chan struct{}
	done   chan RelayResponse
}

// NewHub returns an empty hub; now nil means time.Now.
func NewHub(now func() time.Time) *Hub {
	if now == nil {
		now = time.Now
	}
	return &Hub{now: now, regions: map[string]*relayQueue{}, inflight: map[string]*relayCall{}}
}

func (h *Hub) queue(region string) *relayQueue {
	q := h.regions[region]
	if q == nil {
		q = &relayQueue{wake: make(chan struct{})}
		h.regions[region] = q
	}
	return q
}

// Connected reports whether an agent of region is polling, or polled recently.
func (h *Hub) Connected(region string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := h.regions[region]
	return q != nil && (q.polling > 0 || h.now().Sub(q.lastPoll) < relayPollerFresh)
}

// Do sends one call to region's Allocator and waits for its answer.
func (h *Hub) Do(ctx context.Context, region string, req RelayRequest) (RelayResponse, error) {
	if !Allowed(AllocatorRoutes, req.Method, req.Path) {
		return RelayResponse{}, ErrNotRelayed
	}
	if !h.Connected(region) {
		return RelayResponse{}, ErrRegionUnreachable
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	req.ID = hex.EncodeToString(b[:])
	c := &relayCall{region: region, req: req, taken: make(chan struct{}), done: make(chan RelayResponse, 1)}

	h.mu.Lock()
	q := h.queue(region)
	q.pending = append(q.pending, c)
	h.inflight[req.ID] = c
	close(q.wake)
	q.wake = make(chan struct{})
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.inflight, req.ID)
		h.dropPendingLocked(c)
		h.mu.Unlock()
	}()

	pickup := time.NewTimer(relayPickup)
	defer pickup.Stop()
	select {
	case <-c.taken:
	case <-pickup.C:
		h.mu.Lock()
		taken := h.dropPendingLocked(c)
		h.mu.Unlock()
		if !taken {
			return RelayResponse{}, ErrRegionUnreachable
		}
	case <-ctx.Done():
		return RelayResponse{}, ctx.Err()
	}

	answer := time.NewTimer(relayAnswer)
	defer answer.Stop()
	select {
	case resp := <-c.done:
		return resp, nil
	case <-answer.C:
		return RelayResponse{}, ErrRelayTimeout
	case <-ctx.Done():
		return RelayResponse{}, ctx.Err()
	}
}

// dropPendingLocked removes c from its queue if no agent has taken it, and reports
// whether it had been taken.
func (h *Hub) dropPendingLocked(c *relayCall) bool {
	q := h.regions[c.region]
	if q == nil {
		return true
	}
	for i, p := range q.pending {
		if p == c {
			q.pending = append(q.pending[:i], q.pending[i+1:]...)
			return false
		}
	}
	return true
}

// Poll hands region's agent the calls waiting for it, holding up to hold when none is.
func (h *Hub) Poll(ctx context.Context, region string, hold time.Duration) []RelayRequest {
	timer := time.NewTimer(hold)
	defer timer.Stop()
	h.mu.Lock()
	q := h.queue(region)
	q.polling++
	q.lastPoll = h.now()
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		q.polling--
		q.lastPoll = h.now()
		h.mu.Unlock()
	}()
	for {
		h.mu.Lock()
		if len(q.pending) > 0 {
			n := min(len(q.pending), relayBatch)
			batch := q.pending[:n]
			q.pending = append([]*relayCall(nil), q.pending[n:]...)
			h.mu.Unlock()
			out := make([]RelayRequest, n)
			for i, c := range batch {
				close(c.taken)
				out[i] = c.req
			}
			return out
		}
		wake := q.wake
		h.mu.Unlock()
		select {
		case <-wake:
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// Respond delivers an agent's answer. An answer for an id that is not in flight, or that
// was queued for another region, is dropped: a region can only answer its own calls.
func (h *Hub) Respond(region string, resp RelayResponse) bool {
	h.mu.Lock()
	c := h.inflight[resp.ID]
	if c == nil || c.region != region {
		h.mu.Unlock()
		return false
	}
	delete(h.inflight, resp.ID)
	h.mu.Unlock()
	c.done <- resp
	return true
}

// CopyRelayHeaders keeps the headers a relay carries.
func CopyRelayHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for _, k := range RelayHeaders {
		if v := h.Get(k); v != "" {
			out[k] = v
		}
	}
	return out
}
