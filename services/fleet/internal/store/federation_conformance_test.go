package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/internal/testdb"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

func TestMemFederationConformance(t *testing.T) {
	federationConformance(t, func(t *testing.T) store.FederationStore { return store.NewMemFederation() })
}

func TestPGFederationConformance(t *testing.T) {
	federationConformance(t, func(t *testing.T) store.FederationStore {
		pg := testdb.Open(t)
		if _, err := pg.Pool.Exec(context.Background(), `TRUNCATE federation_cert, federation_token, federation_member CASCADE`); err != nil {
			t.Fatalf("truncate: %v", err)
		}
		return pg
	})
}

func memberIssuer(serial string) store.MemberIssueFunc {
	return func(m store.Member) (store.MemberCert, error) {
		return store.MemberCert{Serial: serial, Member: m.ID, IssuedAt: t0, NotBefore: t0, NotAfter: t0.Add(90 * 24 * time.Hour)}, nil
	}
}

func federationConformance(t *testing.T, open func(t *testing.T) store.FederationStore) {
	ctx := context.Background()
	seedMember := func(t *testing.T, s store.FederationStore, id, tokenID string, expires time.Time) {
		t.Helper()
		if err := s.CreateMember(ctx, store.Member{ID: id, Label: "Member " + id, URL: "https://203.0.113.10:7444", CreatedAt: t0, CreatedBy: "ops"}); err != nil && !errors.Is(err, store.ErrExists) {
			t.Fatalf("CreateMember: %v", err)
		}
		if err := s.CreateMemberToken(ctx, store.MemberToken{ID: tokenID, Member: id, SecretHash: token.SecretHash(secret), CreatedAt: t0, ExpiresAt: expires}); err != nil {
			t.Fatalf("CreateMemberToken: %v", err)
		}
	}

	t.Run("member ids are unique", func(t *testing.T) {
		s := open(t)
		seedMember(t, s, "south", "00000000000000a1", t0.Add(time.Hour))
		err := s.CreateMember(ctx, store.Member{ID: "south", URL: "https://203.0.113.10:7444", CreatedAt: t0})
		if !errors.Is(err, store.ErrExists) {
			t.Fatalf("second CreateMember = %v, want ErrExists", err)
		}
		got, err := s.GetMember(ctx, "south")
		if err != nil || got.URL != "https://203.0.113.10:7444" || !got.Active() {
			t.Fatalf("GetMember = %+v, %v", got, err)
		}
		if _, err := s.GetMember(ctx, "nowhere"); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetMember(unknown) = %v", err)
		}
	})

	t.Run("a token enrols once, and a new enrolment replaces the old certificate", func(t *testing.T) {
		s := open(t)
		seedMember(t, s, "south", "00000000000000b1", t0.Add(time.Hour))
		if _, err := s.EnrolMember(ctx, "00000000000000b1", "wrong", t0, memberIssuer("aa")); !errors.Is(err, store.ErrTokenUnknown) {
			t.Fatalf("wrong secret = %v", err)
		}
		c, err := s.EnrolMember(ctx, "00000000000000b1", secret, t0, memberIssuer("aa"))
		if err != nil || c.Serial != "aa" || c.Member != "south" {
			t.Fatalf("EnrolMember = %+v, %v", c, err)
		}
		if _, err := s.EnrolMember(ctx, "00000000000000b1", secret, t0, memberIssuer("ab")); !errors.Is(err, store.ErrTokenUsed) {
			t.Fatalf("reuse = %v", err)
		}
		if err := s.CreateMemberToken(ctx, store.MemberToken{ID: "00000000000000b2", Member: "south", SecretHash: token.SecretHash(secret), CreatedAt: t0, ExpiresAt: t0.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.EnrolMember(ctx, "00000000000000b2", secret, t0.Add(time.Minute), memberIssuer("bb")); err != nil {
			t.Fatal(err)
		}
		certs, err := s.ListMemberCerts(ctx)
		if err != nil || len(certs) != 2 {
			t.Fatalf("ListMemberCerts = %+v, %v", certs, err)
		}
		for _, c := range certs {
			if (c.Serial == "aa") != (c.RevokedAt != nil) {
				t.Errorf("cert %s revoked = %v; only the replaced one should be", c.Serial, c.RevokedAt)
			}
		}
	})

	t.Run("an expired token and a failed issue spend nothing", func(t *testing.T) {
		s := open(t)
		seedMember(t, s, "south", "00000000000000c1", t0.Add(time.Hour))
		if _, err := s.EnrolMember(ctx, "00000000000000c1", secret, t0.Add(2*time.Hour), memberIssuer("cc")); !errors.Is(err, store.ErrTokenExpired) {
			t.Fatalf("expired = %v", err)
		}
		boom := errors.New("bad csr")
		if _, err := s.EnrolMember(ctx, "00000000000000c1", secret, t0, func(store.Member) (store.MemberCert, error) { return store.MemberCert{}, boom }); !errors.Is(err, boom) {
			t.Fatalf("failed issue = %v", err)
		}
		if _, err := s.EnrolMember(ctx, "00000000000000c1", secret, t0, memberIssuer("cc")); err != nil {
			t.Fatalf("the token was spent by a failed issue: %v", err)
		}
	})

	t.Run("removing a member revokes its certificates and spends its tokens", func(t *testing.T) {
		s := open(t)
		seedMember(t, s, "south", "00000000000000d1", t0.Add(time.Hour))
		if _, err := s.EnrolMember(ctx, "00000000000000d1", secret, t0, memberIssuer("dd")); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateMemberToken(ctx, store.MemberToken{ID: "00000000000000d2", Member: "south", SecretHash: token.SecretHash(secret), CreatedAt: t0, ExpiresAt: t0.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveMember(ctx, "south", "ops", t0.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveMember(ctx, "south", "ops", t0.Add(time.Minute)); !errors.Is(err, store.ErrRemoved) {
			t.Fatalf("second remove = %v", err)
		}
		if _, err := s.EnrolMember(ctx, "00000000000000d2", secret, t0.Add(2*time.Minute), memberIssuer("de")); !errors.Is(err, store.ErrTokenUsed) {
			t.Fatalf("token after removal = %v, want ErrTokenUsed", err)
		}
		certs, _ := s.ListMemberCerts(ctx)
		if len(certs) != 1 || certs[0].RevokedAt == nil {
			t.Fatalf("certs after removal = %+v", certs)
		}
		if err := s.CreateMemberToken(ctx, store.MemberToken{ID: "00000000000000d3", Member: "south", SecretHash: token.SecretHash(secret), CreatedAt: t0, ExpiresAt: t0.Add(time.Hour)}); !errors.Is(err, store.ErrRemoved) {
			t.Fatalf("token for a removed member = %v", err)
		}
		if err := s.CreateMember(ctx, store.Member{ID: "south", URL: "https://203.0.113.10:7444", CreatedAt: t0}); !errors.Is(err, store.ErrExists) {
			t.Fatalf("reusing a removed id = %v", err)
		}
	})
}
