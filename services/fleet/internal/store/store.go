// Package store keeps the control plane's fleet records: its regions, the enrolment
// tokens minted for them, the certificates issued to their nodes, and each node's last
// heartbeat (design/40-regions-and-topology.md §7).
//
// None of it is player data. A heartbeat carries versions, health and capacity counts;
// nothing in this package has a column a player id, an IP address of a player or a
// session could be put in.
//
// Two implementations share one contract (conformance_test.go): Postgres for the
// service and an in-memory one for the link and API tests, which must not need a
// database to prove the enrolment protocol.
package store

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrNotFound: no such region, node or certificate.
	ErrNotFound = errors.New("not found")
	// ErrExists: a region with that id already exists (removed or not: ids are not reused).
	ErrExists = errors.New("already exists")
	// ErrRemoved: the region has been removed.
	ErrRemoved = errors.New("the region has been removed")
	// ErrRevoked: the certificate has been revoked.
	ErrRevoked = errors.New("the certificate has been revoked")

	// The token refusals. The enrolment route answers every one of them with the same
	// body, so a caller cannot tell an unknown token from a spent one; the metric and the
	// log line say which it was.
	ErrTokenUnknown = errors.New("no such enrolment token")
	ErrTokenUsed    = errors.New("the enrolment token has already been used")
	ErrTokenExpired = errors.New("the enrolment token has expired")
)

// Region is one region of this control plane.
type Region struct {
	ID        string
	Label     string
	CreatedAt time.Time
	CreatedBy string
	RemovedAt *time.Time
	RemovedBy string
}

// Active reports whether the region has not been removed.
func (r Region) Active() bool { return r.RemovedAt == nil }

// Token is a minted enrolment token, as stored: the secret only as a hash.
type Token struct {
	ID         string
	Region     string
	SecretHash []byte
	CreatedAt  time.Time
	CreatedBy  string
	ExpiresAt  time.Time
	UsedAt     *time.Time
	UsedByNode string
}

// Cert is one issued certificate.
type Cert struct {
	Serial    string // lowercase hex
	Region    string
	Node      string
	Reason    string // "enrol" or "renew"
	IssuedAt  time.Time
	NotBefore time.Time
	NotAfter  time.Time
	RevokedAt *time.Time
}

// ServiceStatus is one regional service as the agent saw it.
type ServiceStatus struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Healthy bool   `json:"healthy"`
	Detail  string `json:"detail,omitempty"`
}

// Node is a node's last heartbeat.
type Node struct {
	Region     string
	Node       string
	Version    string // the agent's own build
	Health     string // "ok", "degraded" or "down"
	Services   []ServiceStatus
	Capacity   map[string]int64
	ReceivedAt time.Time     // control plane clock
	ClockSkew  time.Duration // agent clock minus control plane clock, at the heartbeat
	// CertNotAfter is the expiry of the certificate the heartbeat was made with.
	CertNotAfter time.Time
	// RevokedAt is set when the node was revoked by hand (RevokeNode).
	RevokedAt *time.Time
	// Proxies are the Gameplay Proxies registered with the region's Allocator at the
	// heartbeat (design/43 §5): the region's latency-probe targets.
	Proxies []ProxyStatus
}

// ProxyStatus is one registered Gameplay Proxy as the region's Allocator lists it.
type ProxyStatus struct {
	ProxyID     string `json:"proxy_id"`
	Address     string `json:"address"`
	Port        int    `json:"port"`
	Sessions    int    `json:"sessions"`
	Assigned    int    `json:"assigned"`
	MaxSessions int    `json:"max_sessions"`
	Relay       bool   `json:"relay"`
	Draining    bool   `json:"draining"`
	Healthy     bool   `json:"healthy"`
}

// IssueFunc signs a certificate once the store has decided it may be issued for
// region; it returns the record to keep. It runs inside the store's transaction, so a
// token is never spent on a certificate that was not recorded, nor the reverse.
type IssueFunc func(region Region) (Cert, error)

// Store is the contract both implementations meet.
type Store interface {
	CreateRegion(ctx context.Context, r Region) error
	GetRegion(ctx context.Context, id string) (Region, error)
	ListRegions(ctx context.Context) ([]Region, error)
	// RemoveRegion marks the region removed, revokes every certificate of it and spends
	// every unused token of it. It is not undone: ids are not reused.
	RemoveRegion(ctx context.Context, id, actor string, at time.Time) error

	// CreateToken stores a minted token for an active region.
	CreateToken(ctx context.Context, t Token) error
	// Enrol spends token id (whose secret must match) for node, calls issue, records the
	// certificate and revokes every earlier certificate of the same node, all at once.
	Enrol(ctx context.Context, id, secret, node string, now time.Time, issue IssueFunc) (Cert, error)

	// CertStatus returns the certificate with serial, or ErrNotFound, ErrRevoked or
	// ErrRemoved (its region has been removed).
	CertStatus(ctx context.Context, serial string) (Cert, error)
	// Renew records a certificate issued in exchange for a still-valid one (old), in
	// the same check: old must be known, unrevoked and of an active region.
	Renew(ctx context.Context, old string, now time.Time, issue IssueFunc) (Cert, error)
	// RevokeNode revokes every certificate of one node and marks the node revoked.
	RevokeNode(ctx context.Context, region, node string, at time.Time) (int, error)

	RecordHeartbeat(ctx context.Context, n Node) error
	ListNodes(ctx context.Context) ([]Node, error)
}
