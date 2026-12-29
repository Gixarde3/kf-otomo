package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/internal/testdb"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// The same contract, run against both implementations: the in-memory store the link
// and API tests use must behave as the Postgres one the service runs on.

func TestMemConformance(t *testing.T) {
	conformance(t, func(t *testing.T) store.Store { return store.NewMem() })
}

func TestPGConformance(t *testing.T) {
	conformance(t, func(t *testing.T) store.Store { return testdb.Open(t) })
}

var t0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

const secret = "c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LXNlY3I"

func seed(t *testing.T, s store.Store, region, tokenID string, expires time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateRegion(ctx, store.Region{ID: region, Label: "Region " + region, CreatedAt: t0, CreatedBy: "ops"}); err != nil && !errors.Is(err, store.ErrExists) {
		t.Fatalf("CreateRegion: %v", err)
	}
	if err := s.CreateToken(ctx, store.Token{ID: tokenID, Region: region, SecretHash: token.SecretHash(secret), CreatedAt: t0, ExpiresAt: expires}); err != nil {
		t.Fatalf("CreateToken: %v", err)
	}
}

func issuer(serial, node string) store.IssueFunc {
	return func(r store.Region) (store.Cert, error) {
		return store.Cert{Serial: serial, Region: r.ID, Node: node, Reason: "enrol", IssuedAt: t0, NotBefore: t0, NotAfter: t0.Add(7 * 24 * time.Hour)}, nil
	}
}

func conformance(t *testing.T, open func(t *testing.T) store.Store) {
	ctx := context.Background()

	t.Run("region ids are unique and removal is final", func(t *testing.T) {
		s := open(t)
		if err := s.CreateRegion(ctx, store.Region{ID: "west", CreatedAt: t0}); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateRegion(ctx, store.Region{ID: "west", CreatedAt: t0}); !errors.Is(err, store.ErrExists) {
			t.Fatalf("second create: %v, want ErrExists", err)
		}
		if err := s.RemoveRegion(ctx, "west", "ops", t0); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveRegion(ctx, "west", "ops", t0); !errors.Is(err, store.ErrRemoved) {
			t.Fatalf("second remove: %v, want ErrRemoved", err)
		}
		if err := s.CreateRegion(ctx, store.Region{ID: "west", CreatedAt: t0}); !errors.Is(err, store.ErrExists) {
			t.Fatalf("re-create after removal: %v, want ErrExists (ids are not reused)", err)
		}
		if err := s.RemoveRegion(ctx, "nowhere", "ops", t0); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("remove unknown: %v", err)
		}
		r, err := s.GetRegion(ctx, "west")
		if err != nil || r.Active() || r.RemovedBy != "ops" {
			t.Fatalf("GetRegion = %+v, %v", r, err)
		}
	})

	t.Run("a token enrols once", func(t *testing.T) {
		s := open(t)
		seed(t, s, "west", "00000000000000a1", t0.Add(time.Hour))
		c, err := s.Enrol(ctx, "00000000000000a1", secret, "node-1", t0, issuer("aa01", "node-1"))
		if err != nil {
			t.Fatalf("first enrol: %v", err)
		}
		if c.Region != "west" || c.Node != "node-1" {
			t.Fatalf("cert = %+v", c)
		}
		if _, err := s.Enrol(ctx, "00000000000000a1", secret, "node-2", t0, issuer("aa02", "node-2")); !errors.Is(err, store.ErrTokenUsed) {
			t.Fatalf("second enrol: %v, want ErrTokenUsed", err)
		}
		if _, err := s.CertStatus(ctx, "aa02"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("the refused enrolment left a certificate behind: %v", err)
		}
	})

	t.Run("concurrent enrolments on one token: exactly one wins", func(t *testing.T) {
		s := open(t)
		seed(t, s, "west", "00000000000000b1", t0.Add(time.Hour))
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				serial := []string{"b0", "b1", "b2", "b3", "b4", "b5", "b6", "b7"}[i]
				_, errs[i] = s.Enrol(ctx, "00000000000000b1", secret, "node-1", t0, issuer(serial, "node-1"))
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			switch {
			case err == nil:
				won++
			case errors.Is(err, store.ErrTokenUsed):
			default:
				t.Fatalf("unexpected error: %v", err)
			}
		}
		if won != 1 {
			t.Fatalf("%d enrolments succeeded, want 1", won)
		}
	})

	t.Run("expired, unknown and wrong-secret tokens are refused and not spent", func(t *testing.T) {
		s := open(t)
		seed(t, s, "west", "00000000000000c1", t0.Add(time.Hour))
		if _, err := s.Enrol(ctx, "00000000000000c1", secret, "n", t0.Add(time.Hour), issuer("c1", "n")); !errors.Is(err, store.ErrTokenExpired) {
			t.Fatalf("at expiry: %v, want ErrTokenExpired", err)
		}
		if _, err := s.Enrol(ctx, "00000000000000c2", secret, "n", t0, issuer("c2", "n")); !errors.Is(err, store.ErrTokenUnknown) {
			t.Fatalf("unknown: %v", err)
		}
		if _, err := s.Enrol(ctx, "00000000000000c1", secret+"x", "n", t0, issuer("c3", "n")); !errors.Is(err, store.ErrTokenUnknown) {
			t.Fatalf("wrong secret: %v, want ErrTokenUnknown", err)
		}
		// None of those spent it: a second before expiry it still works.
		if _, err := s.Enrol(ctx, "00000000000000c1", secret, "n", t0.Add(time.Hour-time.Second), issuer("c4", "n")); err != nil {
			t.Fatalf("valid use after refusals: %v", err)
		}
	})

	t.Run("an issue failure does not spend the token", func(t *testing.T) {
		s := open(t)
		seed(t, s, "west", "00000000000000d1", t0.Add(time.Hour))
		boom := errors.New("boom")
		if _, err := s.Enrol(ctx, "00000000000000d1", secret, "n", t0, func(store.Region) (store.Cert, error) { return store.Cert{}, boom }); !errors.Is(err, boom) {
			t.Fatalf("enrol: %v", err)
		}
		if _, err := s.Enrol(ctx, "00000000000000d1", secret, "n", t0, issuer("d1", "n")); err != nil {
			t.Fatalf("retry: %v", err)
		}
	})

	t.Run("re-enrolling a node revokes its earlier certificates", func(t *testing.T) {
		s := open(t)
		seed(t, s, "west", "00000000000000e1", t0.Add(time.Hour))
		seed(t, s, "west", "00000000000000e2", t0.Add(time.Hour))
		if _, err := s.Enrol(ctx, "00000000000000e1", secret, "n", t0, issuer("e1", "n")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Enrol(ctx, "00000000000000e2", secret, "n", t0, issuer("e2", "n")); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CertStatus(ctx, "e1"); !errors.Is(err, store.ErrRevoked) {
			t.Fatalf("old cert: %v, want ErrRevoked", err)
		}
		if _, err := s.CertStatus(ctx, "e2"); err != nil {
			t.Fatalf("new cert: %v", err)
		}
	})

	t.Run("renewal needs a live certificate; removal revokes everything", func(t *testing.T) {
		s := open(t)
		seed(t, s, "west", "00000000000000f1", t0.Add(time.Hour))
		if _, err := s.Enrol(ctx, "00000000000000f1", secret, "n", t0, issuer("f1", "n")); err != nil {
			t.Fatal(err)
		}
		renew := func(serial string) store.IssueFunc {
			return func(r store.Region) (store.Cert, error) {
				return store.Cert{Serial: serial, Region: r.ID, Node: "n", Reason: "renew", IssuedAt: t0, NotBefore: t0, NotAfter: t0.Add(time.Hour)}, nil
			}
		}
		if _, err := s.Renew(ctx, "f1", t0, renew("f2")); err != nil {
			t.Fatalf("renew: %v", err)
		}
		// Both stay valid until expiry: the old one may still be in flight.
		for _, serial := range []string{"f1", "f2"} {
			if _, err := s.CertStatus(ctx, serial); err != nil {
				t.Fatalf("%s after renewal: %v", serial, err)
			}
		}
		if _, err := s.Renew(ctx, "ffff", t0, renew("f3")); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("renew from unknown: %v", err)
		}
		seed(t, s, "west", "00000000000000f2", t0.Add(time.Hour))
		if err := s.RemoveRegion(ctx, "west", "ops", t0); err != nil {
			t.Fatal(err)
		}
		for _, serial := range []string{"f1", "f2"} {
			if _, err := s.CertStatus(ctx, serial); !errors.Is(err, store.ErrRemoved) {
				t.Fatalf("%s after removal: %v, want ErrRemoved", serial, err)
			}
		}
		if _, err := s.Renew(ctx, "f2", t0, renew("f4")); !errors.Is(err, store.ErrRemoved) {
			t.Fatalf("renew after removal: %v", err)
		}
		if _, err := s.Enrol(ctx, "00000000000000f2", secret, "m", t0, issuer("f5", "m")); err == nil {
			t.Fatal("a token minted before removal still enrolled")
		}
		if err := s.CreateToken(ctx, store.Token{ID: "00000000000000f3", Region: "west", SecretHash: token.SecretHash(secret), CreatedAt: t0, ExpiresAt: t0.Add(time.Hour)}); !errors.Is(err, store.ErrRemoved) {
			t.Fatalf("token for removed region: %v", err)
		}
	})

	t.Run("revoking a node refuses its certificates and marks it", func(t *testing.T) {
		s := open(t)
		seed(t, s, "west", "0000000000000011", t0.Add(time.Hour))
		if _, err := s.Enrol(ctx, "0000000000000011", secret, "n", t0, issuer("11", "n")); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordHeartbeat(ctx, store.Node{Region: "west", Node: "n", Health: "ok", ReceivedAt: t0}); err != nil {
			t.Fatal(err)
		}
		if n, err := s.RevokeNode(ctx, "west", "n", t0); err != nil || n != 1 {
			t.Fatalf("RevokeNode = %d, %v", n, err)
		}
		if _, err := s.CertStatus(ctx, "11"); !errors.Is(err, store.ErrRevoked) {
			t.Fatalf("status: %v", err)
		}
		nodes, _ := s.ListNodes(ctx)
		if len(nodes) != 1 || nodes[0].RevokedAt == nil {
			t.Fatalf("nodes = %+v", nodes)
		}
		if _, err := s.RevokeNode(ctx, "west", "ghost", t0); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("unknown node: %v", err)
		}
	})

	t.Run("heartbeats replace the node row", func(t *testing.T) {
		s := open(t)
		if err := s.CreateRegion(ctx, store.Region{ID: "west", CreatedAt: t0}); err != nil {
			t.Fatal(err)
		}
		hb := store.Node{
			Region: "west", Node: "n", Version: "v1.2.0", Health: "ok", ReceivedAt: t0,
			Services:  []store.ServiceStatus{{Name: "allocator", Version: "v1.2.0", Healthy: true}},
			Capacity:  map[string]int64{"ready": 3, "busy": 1},
			ClockSkew: -1500 * time.Millisecond, CertNotAfter: t0.Add(time.Hour),
			Proxies: []store.ProxyStatus{{ProxyID: "proxy-a", Address: "203.0.113.7", Port: 27000, Sessions: 3, MaxSessions: 100, Healthy: true}},
		}
		if err := s.RecordHeartbeat(ctx, hb); err != nil {
			t.Fatal(err)
		}
		hb.Health, hb.ReceivedAt = "degraded", t0.Add(time.Minute)
		if err := s.RecordHeartbeat(ctx, hb); err != nil {
			t.Fatal(err)
		}
		nodes, err := s.ListNodes(ctx)
		if err != nil || len(nodes) != 1 {
			t.Fatalf("ListNodes = %+v, %v", nodes, err)
		}
		got := nodes[0]
		if got.Health != "degraded" || !got.ReceivedAt.Equal(t0.Add(time.Minute)) || got.Capacity["ready"] != 3 ||
			len(got.Services) != 1 || got.Services[0].Name != "allocator" || got.ClockSkew != -1500*time.Millisecond ||
			!got.CertNotAfter.Equal(t0.Add(time.Hour)) || len(got.Proxies) != 1 || got.Proxies[0] != hb.Proxies[0] {
			t.Fatalf("node = %+v", got)
		}
	})
}
