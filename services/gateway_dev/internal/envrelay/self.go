package envrelay

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// ProbeTTL is how long a reachability answer is reused. The admin UI polls the list;
// without this every poll would open a connection down the tunnel.
const ProbeTTL = 15 * time.Second

// probeTimeout is shorter than any environment's timeout: a probe that takes longer than
// this says "slow", and the UI would rather say "unreachable" than make the page wait.
const probeTimeout = 3 * time.Second

// SelfHandler answers GET /api/admin/env: who this gateway is, from its build profile.
// The admin UI trusts this answer over the registry entry it picked the environment by.
func SelfHandler(reg *Registry) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, reg.Self)
	})
}

// EnvStatus is one row of GET /api/admin/environments.
type EnvStatus struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	Kind      string `json:"kind"`
	Local     bool   `json:"local"`
	Reachable bool   `json:"reachable"`
	// UnreachableSince is when probes started failing, RFC 3339; empty when reachable.
	UnreachableSince string `json:"unreachable_since,omitempty"`
	// CheckedAt is when the answer was measured, RFC 3339.
	CheckedAt string `json:"checked_at"`
}

// Prober measures whether each remote environment's gateway answers, and remembers the
// answer for ProbeTTL.
type Prober struct {
	reg    *Registry
	client *http.Client
	relay  *Relay
	now    func() time.Time

	mu      sync.Mutex
	checked time.Time
	rows    []EnvStatus
	since   map[string]time.Time
}

// NewProber builds the prober. relay supplies the loop-guard id stamped on probes.
func NewProber(reg *Registry, relay *Relay) *Prober {
	return &Prober{
		reg: reg, relay: relay, now: time.Now, since: map[string]time.Time{},
		client: &http.Client{
			Timeout:       probeTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport:     &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second},
		},
	}
}

// Snapshot returns the local environment first, then each remote in registry order.
func (p *Prober) Snapshot(ctx context.Context) []EnvStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rows != nil && p.now().Sub(p.checked) < ProbeTTL {
		return p.rows
	}

	now := p.now()
	results := make([]bool, len(p.reg.Remotes))
	var wg sync.WaitGroup
	for i, env := range p.reg.Remotes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = p.probe(context.WithoutCancel(ctx), env)
		}()
	}
	wg.Wait()

	stamp := now.UTC().Format(time.RFC3339)
	rows := []EnvStatus{{
		Name: p.reg.Self.Name, Label: p.reg.Self.Label, Kind: p.reg.Self.Kind,
		Local: true, Reachable: true, CheckedAt: stamp,
	}}
	for i, env := range p.reg.Remotes {
		row := EnvStatus{Name: env.Name, Label: env.Label, Kind: env.Kind, Reachable: results[i], CheckedAt: stamp}
		if results[i] {
			delete(p.since, env.Name)
		} else {
			if _, down := p.since[env.Name]; !down {
				p.since[env.Name] = now
			}
			row.UnreachableSince = p.since[env.Name].UTC().Format(time.RFC3339)
		}
		rows = append(rows, row)
	}
	p.rows, p.checked = rows, now
	return rows
}

// probe asks the remote gateway for its own identity with no token. A gateway_dev
// answers that 401 (or 200 on a build without auth in front), which proves the tunnel,
// the remote process and the route are all there; anything else, including a connection
// refusal, does not.
func (p *Prober) probe(ctx context.Context, env *Environment) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.Upstream.String()+"/api/admin/env", nil)
	if err != nil {
		return false
	}
	req.Header.Set(HeaderVia, p.relay.id)
	resp, err := p.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusUnauthorized, http.StatusForbidden:
		return true
	}
	return false
}

// EnvironmentsHandler answers GET /api/admin/environments.
func (p *Prober) EnvironmentsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, struct {
			Environments []EnvStatus `json:"environments"`
		}{p.Snapshot(r.Context())})
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}
