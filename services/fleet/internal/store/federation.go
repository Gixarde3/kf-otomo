package store

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// Console federation records (design/48-console-federation-and-multi-host.md): the member control
// planes this control plane's console may operate, the one-time tokens minted for them and the
// server certificates issued to their federation listeners. They live beside the region records
// and share none of them, so a region token cannot enrol a member, nor a member token a region,
// and a member certificate is never found by the regional link's serial lookup.

// Member is one member control plane. Its ID is its jurisdiction id.
type Member struct {
	ID        string
	Label     string
	URL       string // https://host:port of the member's federation listener
	CreatedAt time.Time
	CreatedBy string
	RemovedAt *time.Time
	RemovedBy string
}

// Active reports whether the member has not been removed.
func (m Member) Active() bool { return m.RemovedAt == nil }

// MemberToken is a minted federation token, as stored: the secret only as a hash.
type MemberToken struct {
	ID         string
	Member     string
	SecretHash []byte
	CreatedAt  time.Time
	CreatedBy  string
	ExpiresAt  time.Time
	UsedAt     *time.Time
}

// MemberCert is one server certificate issued to a member.
type MemberCert struct {
	Serial    string
	Member    string
	IssuedAt  time.Time
	NotBefore time.Time
	NotAfter  time.Time
	RevokedAt *time.Time
}

// MemberIssueFunc signs a member certificate once the store has decided it may be issued; it runs
// inside the store's transaction, as IssueFunc does for regions.
type MemberIssueFunc func(m Member) (MemberCert, error)

// FederationStore is the contract both implementations meet (federation_conformance_test.go).
type FederationStore interface {
	CreateMember(ctx context.Context, m Member) error
	GetMember(ctx context.Context, id string) (Member, error)
	ListMembers(ctx context.Context) ([]Member, error)
	// RemoveMember marks the member removed, revokes its certificates and spends its unused tokens.
	RemoveMember(ctx context.Context, id, actor string, at time.Time) error
	CreateMemberToken(ctx context.Context, t MemberToken) error
	// EnrolMember spends token id (whose secret must match), calls issue, records the certificate and
	// revokes every earlier certificate of the member, all at once.
	EnrolMember(ctx context.Context, id, secret string, now time.Time, issue MemberIssueFunc) (MemberCert, error)
	// ListMemberCerts returns every certificate of every member, revoked ones included.
	ListMemberCerts(ctx context.Context) ([]MemberCert, error)
}

// MemFederation is the in-memory FederationStore. One mutex makes every method one transaction.
type MemFederation struct {
	mu      sync.Mutex
	members map[string]Member
	tokens  map[string]MemberToken
	certs   map[string]MemberCert
}

// NewMemFederation returns an empty in-memory federation store.
func NewMemFederation() *MemFederation {
	return &MemFederation{members: map[string]Member{}, tokens: map[string]MemberToken{}, certs: map[string]MemberCert{}}
}

func (m *MemFederation) CreateMember(_ context.Context, mb Member) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.members[mb.ID]; ok {
		return ErrExists
	}
	m.members[mb.ID] = mb
	return nil
}

func (m *MemFederation) GetMember(_ context.Context, id string) (Member, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mb, ok := m.members[id]
	if !ok {
		return Member{}, ErrNotFound
	}
	return mb, nil
}

func (m *MemFederation) ListMembers(_ context.Context) ([]Member, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Member, 0, len(m.members))
	for _, mb := range m.members {
		out = append(out, mb)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (m *MemFederation) RemoveMember(_ context.Context, id, actor string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mb, ok := m.members[id]
	if !ok {
		return ErrNotFound
	}
	if !mb.Active() {
		return ErrRemoved
	}
	mb.RemovedAt, mb.RemovedBy = &at, actor
	m.members[id] = mb
	for s, c := range m.certs {
		if c.Member == id && c.RevokedAt == nil {
			c.RevokedAt = &at
			m.certs[s] = c
		}
	}
	for k, t := range m.tokens {
		if t.Member == id && t.UsedAt == nil {
			t.UsedAt = &at
			m.tokens[k] = t
		}
	}
	return nil
}

func (m *MemFederation) CreateMemberToken(_ context.Context, t MemberToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mb, ok := m.members[t.Member]
	if !ok {
		return ErrNotFound
	}
	if !mb.Active() {
		return ErrRemoved
	}
	if _, dup := m.tokens[t.ID]; dup {
		return ErrExists
	}
	m.tokens[t.ID] = t
	return nil
}

func (m *MemFederation) EnrolMember(_ context.Context, id, secret string, now time.Time, issue MemberIssueFunc) (MemberCert, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.tokens[id]
	if !ok || !token.SecretMatches(secret, t.SecretHash) {
		return MemberCert{}, ErrTokenUnknown
	}
	if t.UsedAt != nil {
		return MemberCert{}, ErrTokenUsed
	}
	if !now.Before(t.ExpiresAt) {
		return MemberCert{}, ErrTokenExpired
	}
	mb := m.members[t.Member]
	if !mb.Active() {
		return MemberCert{}, ErrRemoved
	}
	c, err := issue(mb)
	if err != nil {
		return MemberCert{}, err
	}
	t.UsedAt = &now
	m.tokens[id] = t
	for s, old := range m.certs {
		if old.Member == mb.ID && old.RevokedAt == nil {
			old.RevokedAt = &now
			m.certs[s] = old
		}
	}
	m.certs[c.Serial] = c
	return c, nil
}

func (m *MemFederation) ListMemberCerts(_ context.Context) ([]MemberCert, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MemberCert, 0, len(m.certs))
	for _, c := range m.certs {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Serial < out[j].Serial })
	return out, nil
}
