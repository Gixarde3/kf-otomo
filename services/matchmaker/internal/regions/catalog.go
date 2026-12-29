package regions

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
)

// Target is one latency-probe target: a Gameplay Proxy's public address and port.
type Target struct {
	Address string `json:"address"`
	Port    int    `json:"port"`
	ProxyID string `json:"proxy_id,omitempty"`
}

// RegionTargets is one region's probe targets.
type RegionTargets struct {
	Region  string   `json:"region"`
	Targets []Target `json:"targets"`
}

// maxTargets is how many proxies of a region a client is asked to probe.
const maxTargets = 3

// fullFor is how long a region whose placement failed is left out of the policy.
const fullFor = 15 * time.Second

// remoteRegion is one fleet region as GET /internal/regions describes it.
type remoteRegion struct {
	Region  string             `json:"region"`
	Online  bool               `json:"online"`
	Relay   bool               `json:"relay"`
	Proxies []allocation.Proxy `json:"proxies"`
}

// Catalog is the regions this control plane can place in (design/43 §3, §5): its own (the
// local Allocator's) and, with the fleet, every enrolled region whose agent is connected.
// It is refreshed in the background; every read answers the last good view.
type Catalog struct {
	local      string
	fleetURL   string
	http       *http.Client
	localProxy func(ctx context.Context) ([]allocation.Proxy, error)
	widen      time.Duration
	maxLatency int
	now        func() time.Time
	log        *slog.Logger

	mu           sync.Mutex
	localProxies []allocation.Proxy
	remote       map[string]remoteRegion
	full         map[string]time.Time
}

// CatalogConfig configures a Catalog.
type CatalogConfig struct {
	// Local is the control plane's own region (MATCHMAKER_REGION), the default region.
	Local string
	// FleetURL is the fleet service's internal listener (MATCHMAKER_FLEET_URL). Empty: one
	// region, and the policy is not region-aware.
	FleetURL string
	// LocalProxies lists the local Allocator's proxies (its GET /internal/proxies).
	LocalProxies func(ctx context.Context) ([]allocation.Proxy, error)
	WidenAfter   time.Duration
	MaxLatency   int
	Timeout      time.Duration
	Now          func() time.Time
	Logger       *slog.Logger
}

// NewCatalog returns an empty catalogue; Refresh or Run fills it.
func NewCatalog(cfg CatalogConfig) *Catalog {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	return &Catalog{
		local: cfg.Local, fleetURL: strings.TrimRight(cfg.FleetURL, "/"), localProxy: cfg.LocalProxies,
		widen: cfg.WidenAfter, maxLatency: cfg.MaxLatency, now: cfg.Now, log: cfg.Logger,
		http:   &http.Client{Timeout: cfg.Timeout},
		remote: map[string]remoteRegion{}, full: map[string]time.Time{},
	}
}

// Fleet reports whether the catalogue spans more than the local region.
func (c *Catalog) Fleet() bool { return c.fleetURL != "" }

// Local is the default region.
func (c *Catalog) Local() string { return c.local }

// Run refreshes the catalogue every interval until ctx ends.
func (c *Catalog) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := c.Refresh(ctx); err != nil && ctx.Err() == nil {
			// Without the fleet the catalogue only feeds the probe-target route, so a failure
			// there is worth a debug line, not a warning every interval.
			level := slog.LevelDebug
			if c.fleetURL != "" {
				level = slog.LevelWarn
			}
			c.log.Log(ctx, level, "cannot refresh the region catalogue; the last one stays in force", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Refresh reads the local proxies and, with the fleet, the fleet's regions. A source that
// fails keeps its last answer.
func (c *Catalog) Refresh(ctx context.Context) error {
	var errs []string
	if c.localProxy != nil {
		if list, err := c.localProxy(ctx); err != nil {
			errs = append(errs, "local proxies: "+err.Error())
		} else {
			c.mu.Lock()
			c.localProxies = list
			c.mu.Unlock()
		}
	}
	if c.fleetURL != "" {
		if remote, err := c.readFleet(ctx); err != nil {
			errs = append(errs, "fleet regions: "+err.Error())
		} else {
			c.mu.Lock()
			c.remote = remote
			c.mu.Unlock()
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func (c *Catalog) readFleet(ctx context.Context) (map[string]remoteRegion, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.fleetURL+"/internal/regions", nil)
	if err != nil {
		return nil, err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /internal/regions answered %d", res.StatusCode)
	}
	var body struct {
		Regions []remoteRegion `json:"regions"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err != nil {
		return nil, err
	}
	out := map[string]remoteRegion{}
	for _, r := range body.Regions {
		if r.Region != "" && r.Region != c.local {
			out[r.Region] = r
		}
	}
	return out, nil
}

// SetRemote replaces the fleet regions (tests).
func (c *Catalog) SetRemote(regions map[string][]allocation.Proxy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.remote = map[string]remoteRegion{}
	for r, p := range regions {
		c.remote[r] = remoteRegion{Region: r, Online: true, Relay: true, Proxies: p}
	}
}

// Remote reports whether region is a fleet region (connected or not).
func (c *Catalog) Remote(region string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.remote[region]
	return ok
}

// Remotes lists the fleet regions.
func (c *Catalog) Remotes() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.remote))
	for r := range c.remote {
		out = append(out, r)
	}
	slices.Sort(out)
	return out
}

// Known reports whether a client may report a latency for region.
func (c *Catalog) Known(region string) bool { return region == c.local || c.Remote(region) }

// Unplaceable leaves region out of the policy for a while: its last placement found no
// capacity, or could not reach its Allocator.
func (c *Catalog) Unplaceable(region string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.full[region] = c.now().Add(fullFor)
}

func hasRoom(proxies []allocation.Proxy) bool {
	if len(proxies) == 0 {
		return true // no registered proxy: the Allocator's unbound path
	}
	return slices.ContainsFunc(proxies, allocation.Proxy.HasRoom)
}

// Policy is the region policy now. Without the fleet it is not region-aware.
func (c *Catalog) Policy() Policy {
	p := Policy{Default: c.local, WidenAfter: c.widen, MaxLatency: c.maxLatency}
	if c.fleetURL == "" {
		return p
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	ok := func(region string) bool { return !now.Before(c.full[region]) }
	if ok(c.local) && hasRoom(c.localProxies) {
		p.Placeable = append(p.Placeable, c.local)
	}
	ids := make([]string, 0, len(c.remote))
	for id := range c.remote {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		r := c.remote[id]
		if r.Online && r.Relay && ok(id) && hasRoom(r.Proxies) {
			p.Placeable = append(p.Placeable, id)
		}
	}
	if len(p.Placeable) == 0 {
		// Nothing has room by this view: keep the default region, so formation still tries it.
		p.Placeable = []string{c.local}
	}
	return p
}

// Targets is what a client probes: up to maxTargets proxies of each region that can take
// players, least loaded first, the local region first. A region with no registered proxy
// has no target, and so no latency; its players play there only as the default region.
func (c *Catalog) Targets() []RegionTargets {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []RegionTargets{{Region: c.local, Targets: targetsOf(c.localProxies)}}
	ids := make([]string, 0, len(c.remote))
	for id, r := range c.remote {
		if r.Online && r.Relay {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		out = append(out, RegionTargets{Region: id, Targets: targetsOf(c.remote[id].Proxies)})
	}
	return out
}

func targetsOf(proxies []allocation.Proxy) []Target {
	out := []Target{}
	for _, p := range proxies {
		if p.HasRoom() && p.Address != "" && p.Port > 0 {
			out = append(out, Target{Address: p.Address, Port: p.Port, ProxyID: p.ProxyID})
		}
		if len(out) == maxTargets {
			break
		}
	}
	return out
}
