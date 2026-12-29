package allocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Router is the Allocator of every region this control plane places in (design/43 §3):
// the local Allocator (ALLOCATOR_URL, the control plane's own region) and, for each region
// enrolled through the fleet, that region's Allocator reached through the fleet service's
// relay (/internal/regions/{region}/allocator, design/43 §6). It has the Client's methods,
// so formation, the ticket route, the roster route and the repair pass use it unchanged:
// a reservation is routed on its Request.Region, and every call about a match on the
// region the match was placed in.
//
// A region the fleet does not list is the local one. A deployment without the fleet never
// builds a Router; it uses its Client, exactly as before.
type Router struct {
	local       *Client
	localRegion string
	fleetURL    string
	key         string
	timeout     time.Duration
	observer    CallObserver

	// Remote reports whether region is one the fleet lists (and so is not local).
	Remote func(region string) bool
	// Remotes lists the fleet's regions, for a call that must ask each (a release or a
	// repair read of a match whose region is not recorded).
	Remotes func() []string
	// RegionOf is the region a match was placed in, from the match record; false when there
	// is none (a formation that never wrote its match).
	RegionOf func(ctx context.Context, matchID string) (string, bool, error)

	mu      sync.Mutex
	clients map[string]*Client
	// placed remembers which region each allocation this process reserved or read lives
	// in, so a release by allocation id goes to the right Allocator.
	placed map[string]string
}

// maxRemembered bounds Router.placed; past it the map starts again (an unknown allocation
// is released by asking every region, which is correct, only slower).
const maxRemembered = 10_000

// NewRouter routes between local, the Allocator of localRegion, and the regions behind the
// fleet service at fleetURL, presenting key to each (the region's Allocator holds the same
// allocator_matchmaker.key).
func NewRouter(local *Client, localRegion, fleetURL, key string, timeout time.Duration) *Router {
	return &Router{
		local: local, localRegion: localRegion, fleetURL: strings.TrimRight(fleetURL, "/"),
		key: key, timeout: timeout, clients: map[string]*Client{}, placed: map[string]string{},
		Remote:  func(string) bool { return false },
		Remotes: func() []string { return nil },
	}
}

// WithObserver counts every region's reservations with o.
func (r *Router) WithObserver(o CallObserver) *Router {
	r.observer = o
	r.local.WithObserver(o)
	return r
}

// For is the client for region, and whether it is remote.
func (r *Router) For(region string) (*Client, bool) {
	if region == "" || region == r.localRegion || !r.Remote(region) {
		return r.local, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.clients[region]
	if c == nil {
		c = New(r.fleetURL+"/internal/regions/"+url.PathEscape(region)+"/allocator", r.key, r.timeout)
		if r.observer != nil {
			c.WithObserver(r.observer)
		}
		r.clients[region] = c
	}
	return c, true
}

func (r *Router) remember(allocationID, region string) {
	if allocationID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.placed) >= maxRemembered {
		r.placed = map[string]string{}
	}
	r.placed[allocationID] = region
}

// Reserve reserves in req.Region. The local region is asked without a region, as a
// single-region deployment asks; a remote one with it, so its Allocator refuses the call
// if the relay ever reached the wrong one.
func (r *Router) Reserve(ctx context.Context, req Request) (Reservation, error) {
	c, remote := r.For(req.Region)
	if !remote {
		req.Region = ""
	}
	res, err := c.Reserve(ctx, req)
	if err == nil {
		region := req.Region
		if !remote {
			region = r.localRegion
		}
		r.remember(res.AllocationID, region)
	}
	return res, err
}

// Release hands an allocation back to the Allocator that holds it. One this process did
// not reserve or read is released everywhere: a release of an allocation an Allocator
// never held is a no-op there.
func (r *Router) Release(ctx context.Context, allocationID string) error {
	r.mu.Lock()
	region, known := r.placed[allocationID]
	r.mu.Unlock()
	if known {
		c, _ := r.For(region)
		return c.Release(ctx, allocationID)
	}
	var errs []error
	if err := r.local.Release(ctx, allocationID); err != nil {
		errs = append(errs, err)
	}
	for _, region := range r.Remotes() {
		c, remote := r.For(region)
		if !remote {
			continue
		}
		if err := c.Release(ctx, allocationID); err != nil {
			errs = append(errs, fmt.Errorf("region %s: %w", region, err))
		}
	}
	return errors.Join(errs...)
}

// matchClient is the client for the region matchID was placed in, or nil when no match
// record names one.
func (r *Router) matchClient(ctx context.Context, matchID string) (*Client, string, error) {
	if r.RegionOf == nil {
		return r.local, r.localRegion, nil
	}
	region, found, err := r.RegionOf(ctx, matchID)
	if err != nil {
		return nil, "", &UnavailableError{Err: fmt.Errorf("read the region of match %s: %w", matchID, err)}
	}
	if !found {
		return nil, "", nil
	}
	c, remote := r.For(region)
	if !remote {
		region = r.localRegion
	}
	return c, region, nil
}

// Match reads what a match holds from the Allocator of its region. A match with no record
// (a formation that never wrote it) is asked of every region, local first: the answer is
// the first that held it, live ones before ended ones.
func (r *Router) Match(ctx context.Context, matchID string) (Held, error) {
	c, region, err := r.matchClient(ctx, matchID)
	if err != nil {
		return Held{}, err
	}
	if c != nil {
		held, err := c.Match(ctx, matchID)
		if err == nil {
			r.remember(held.AllocationID, region)
		}
		return held, err
	}
	type answer struct {
		region string
		held   Held
	}
	var (
		found   []answer
		lastErr error
	)
	regionsToAsk := append([]string{r.localRegion}, r.Remotes()...)
	for _, region := range regionsToAsk {
		c, remote := r.For(region)
		if region != r.localRegion && !remote {
			continue
		}
		held, err := c.Match(ctx, matchID)
		switch {
		case errors.Is(err, ErrNotHeld):
			continue
		case err != nil:
			lastErr = err
			continue
		}
		found = append(found, answer{region, held})
	}
	for _, a := range found {
		if a.held.Live() {
			r.remember(a.held.AllocationID, a.region)
			return a.held, nil
		}
	}
	if len(found) > 0 {
		r.remember(found[0].held.AllocationID, found[0].region)
		return found[0].held, nil
	}
	if lastErr != nil {
		// A region that could not be asked might hold it: that is not "never held".
		return Held{}, lastErr
	}
	return Held{}, fmt.Errorf("match %s: %w", matchID, ErrNotHeld)
}

// Ticket mints a ticket from the Allocator of the match's region.
func (r *Router) Ticket(ctx context.Context, matchID, playerID string) (Ticket, error) {
	return r.TicketWithKey(ctx, matchID, playerID, "")
}

// TicketWithKey mints a ticket, or a host claim, from the Allocator of the match's region.
func (r *Router) TicketWithKey(ctx context.Context, matchID, playerID, hostKey string) (Ticket, error) {
	c, _, err := r.matchClient(ctx, matchID)
	if err != nil {
		return Ticket{}, err
	}
	if c == nil {
		c = r.local
	}
	return c.TicketWithKey(ctx, matchID, playerID, hostKey)
}

// SignRoster has the Allocator of the match's region sign its roster.
func (r *Router) SignRoster(ctx context.Context, matchID string, members []RosterMember) (json.RawMessage, error) {
	c, _, err := r.matchClient(ctx, matchID)
	if err != nil {
		return nil, err
	}
	if c == nil {
		c = r.local
	}
	return c.SignRoster(ctx, matchID, members)
}

// Proxy is one Gameplay Proxy as GET /internal/proxies lists it: what a latency probe is
// sent to, and whether it can take players.
type Proxy struct {
	ProxyID     string `json:"proxy_id"`
	Region      string `json:"region"`
	Address     string `json:"address"`
	Port        int    `json:"port"`
	Sessions    int    `json:"sessions"`
	Assigned    int    `json:"assigned"`
	MaxSessions int    `json:"max_sessions"`
	Healthy     bool   `json:"healthy"`
	Draining    bool   `json:"draining"`
}

// HasRoom reports whether the proxy is healthy and below its session limit.
func (p Proxy) HasRoom() bool {
	return p.Healthy && !p.Draining && max(p.Sessions, p.Assigned) < p.MaxSessions
}

// Proxies lists the proxies registered with this Allocator in region ("" for every
// region), least loaded first (design/39 §3.6).
func (c *Client) Proxies(ctx context.Context, region string) ([]Proxy, error) {
	u := c.baseURL + "/internal/proxies"
	if region != "" {
		u += "?region=" + url.QueryEscape(region)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, &UnavailableError{Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &UnavailableError{Err: err}
	}
	defer drainClose(resp)
	if resp.StatusCode != http.StatusOK {
		code, detail := errorDetail(resp)
		if resp.StatusCode >= 500 {
			return nil, &UnavailableError{Status: resp.StatusCode}
		}
		return nil, &RefusedError{Status: resp.StatusCode, Code: code, Detail: detail}
	}
	var body struct {
		Proxies []Proxy `json:"proxies"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&body); err != nil {
		return nil, &UnavailableError{Status: resp.StatusCode, Err: err}
	}
	return body.Proxies, nil
}
