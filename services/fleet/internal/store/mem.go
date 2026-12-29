package store

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// Mem is the in-memory Store. One mutex makes every method one transaction.
type Mem struct {
	mu      sync.Mutex
	regions map[string]Region
	tokens  map[string]Token
	certs   map[string]Cert
	nodes   map[[2]string]Node
}

// NewMem returns an empty in-memory store.
func NewMem() *Mem {
	return &Mem{
		regions: map[string]Region{}, tokens: map[string]Token{},
		certs: map[string]Cert{}, nodes: map[[2]string]Node{},
	}
}

func (m *Mem) CreateRegion(_ context.Context, r Region) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.regions[r.ID]; ok {
		return ErrExists
	}
	m.regions[r.ID] = r
	return nil
}

func (m *Mem) GetRegion(_ context.Context, id string) (Region, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.regions[id]
	if !ok {
		return Region{}, ErrNotFound
	}
	return r, nil
}

func (m *Mem) ListRegions(_ context.Context) ([]Region, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Region, 0, len(m.regions))
	for _, r := range m.regions {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *Mem) RemoveRegion(_ context.Context, id, actor string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.regions[id]
	if !ok {
		return ErrNotFound
	}
	if !r.Active() {
		return ErrRemoved
	}
	r.RemovedAt, r.RemovedBy = &at, actor
	m.regions[id] = r
	for k, c := range m.certs {
		if c.Region == id && c.RevokedAt == nil {
			c.RevokedAt = &at
			m.certs[k] = c
		}
	}
	for k, t := range m.tokens {
		if t.Region == id && t.UsedAt == nil {
			t.UsedAt = &at
			m.tokens[k] = t
		}
	}
	return nil
}

func (m *Mem) CreateToken(_ context.Context, t Token) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.regions[t.Region]
	if !ok {
		return ErrNotFound
	}
	if !r.Active() {
		return ErrRemoved
	}
	if _, ok := m.tokens[t.ID]; ok {
		return ErrExists
	}
	m.tokens[t.ID] = t
	return nil
}

func (m *Mem) Enrol(_ context.Context, id, secret, node string, now time.Time, issue IssueFunc) (Cert, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[id]
	if !ok || !token.SecretMatches(secret, t.SecretHash) {
		return Cert{}, ErrTokenUnknown
	}
	if t.UsedAt != nil {
		return Cert{}, ErrTokenUsed
	}
	if !now.Before(t.ExpiresAt) {
		return Cert{}, ErrTokenExpired
	}
	r := m.regions[t.Region]
	if !r.Active() {
		return Cert{}, ErrRemoved
	}
	c, err := issue(r)
	if err != nil {
		return Cert{}, err
	}
	t.UsedAt, t.UsedByNode = &now, node
	m.tokens[id] = t
	for k, old := range m.certs {
		if old.Region == c.Region && old.Node == c.Node && old.RevokedAt == nil {
			old.RevokedAt = &now
			m.certs[k] = old
		}
	}
	m.certs[c.Serial] = c
	// A re-enrolled node starts clean: a revocation by hand is lifted by a new token.
	if n, ok := m.nodes[[2]string{c.Region, c.Node}]; ok {
		n.RevokedAt = nil
		m.nodes[[2]string{c.Region, c.Node}] = n
	}
	return c, nil
}

func (m *Mem) CertStatus(_ context.Context, serial string) (Cert, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.certStatusLocked(serial)
}

func (m *Mem) certStatusLocked(serial string) (Cert, error) {
	c, ok := m.certs[serial]
	if !ok {
		return Cert{}, ErrNotFound
	}
	if !m.regions[c.Region].Active() {
		return c, ErrRemoved
	}
	if c.RevokedAt != nil {
		return c, ErrRevoked
	}
	return c, nil
}

func (m *Mem) Renew(_ context.Context, old string, _ time.Time, issue IssueFunc) (Cert, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, err := m.certStatusLocked(old)
	if err != nil {
		return Cert{}, err
	}
	c, err := issue(m.regions[prev.Region])
	if err != nil {
		return Cert{}, err
	}
	m.certs[c.Serial] = c
	return c, nil
}

func (m *Mem) RevokeNode(_ context.Context, region, node string, at time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.regions[region]; !ok {
		return 0, ErrNotFound
	}
	n := 0
	for k, c := range m.certs {
		if c.Region == region && c.Node == node && c.RevokedAt == nil {
			c.RevokedAt = &at
			m.certs[k] = c
			n++
		}
	}
	key := [2]string{region, node}
	nd, ok := m.nodes[key]
	if !ok && n == 0 {
		return 0, ErrNotFound
	}
	if ok {
		nd.RevokedAt = &at
		m.nodes[key] = nd
	}
	return n, nil
}

func (m *Mem) RecordHeartbeat(_ context.Context, n Node) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := [2]string{n.Region, n.Node}
	if prev, ok := m.nodes[key]; ok {
		n.RevokedAt = prev.RevokedAt
	}
	m.nodes[key] = n
	return nil
}

func (m *Mem) ListNodes(_ context.Context) ([]Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Node, 0, len(m.nodes))
	for _, n := range m.nodes {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Region != out[j].Region {
			return out[i].Region < out[j].Region
		}
		return out[i].Node < out[j].Node
	})
	return out, nil
}
