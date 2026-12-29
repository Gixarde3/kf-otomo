package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/api"
	"github.com/otomo-live/otomo/services/admin_auth/internal/server"
	"github.com/otomo-live/otomo/services/admin_auth/internal/store"
	"github.com/otomo-live/otomo/services/admin_auth/internal/svcacct"
	"github.com/otomo-live/otomo/services/admin_auth/internal/token"
)

// saStore answers only what the agent-token re-check reads; every other method would
// panic on the nil embedded interface, which these tests must never reach.
type saStore struct {
	api.Store
	row  store.CLIToken
	acct store.ServiceAccount
	user store.User
}

func (s saStore) CLITokenByID(context.Context, string) (store.CLIToken, error) { return s.row, nil }
func (s saStore) ServiceAccountByID(context.Context, string) (store.ServiceAccount, error) {
	return s.acct, nil
}
func (s saStore) UserByID(context.Context, string) (store.User, error) { return s.user, nil }

func TestServiceAccountTokenIsRefusedOnTheStaffAuditFeed(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer := &token.Signer{Kid: "k", PrivateKey: priv, Issuer: "iss", Audience: "aud", TTL: time.Minute}
	ver := token.NewVerifier("iss", "aud", []token.PublicKey{{Kid: "k", Key: pub}})
	now := time.Now()
	const rowID, acctID, owner = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003"
	st := saStore{
		row:  store.CLIToken{ID: rowID, UserID: owner, Role: "viewer", ExpiresAt: now.Add(time.Hour), CreatedAt: now, ServiceAccountID: acctID},
		acct: store.ServiceAccount{ID: acctID, OwnerID: owner, MaxRole: "viewer", ExpiresAt: now.Add(time.Hour), ChangedAt: now.Add(-time.Hour)},
		user: store.User{ID: owner, Name: "Ada", Roles: []string{"admin"}, Status: "active"},
	}
	h := newHarness(t, server.Deps{Store: st, Verifier: ver, Signer: signer})
	saTok, _ := signer.IssueCLI(token.CLIToken{ID: rowID, Subject: owner, Name: "Ada (agent: b)", Role: "viewer", Agent: "b",
		TTL: time.Minute, ServiceAccountID: acctID, Scopes: (svcacct.Scopes{}).Claim()}, now)
	plainTok, _ := signer.IssueCLI(token.CLIToken{ID: rowID, Subject: owner, Name: "Ada (agent: b)", Role: "viewer", Agent: "b", TTL: time.Minute}, now)
	_ = plainTok

	req, _ := http.NewRequest(http.MethodGet, h.public+"/admin-auth/audit", nil)
	req.Header.Set("Authorization", "Bearer "+saTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a service-account token on the staff audit feed = %d, want 403", resp.StatusCode)
	}
}

func TestExchangeRouteIsOffUnlessEnabled(t *testing.T) {
	off := newHarness(t, server.Deps{})
	status, _, body := postJSON(t, off.public, "/admin-auth/service-token", "", `{"secret":"x"}`)
	if status != http.StatusNotFound || !strings.Contains(body, "service_accounts_disabled") {
		t.Errorf("flag off: %d %s, want 404 service_accounts_disabled", status, body)
	}
	cfg := serverTestConfig()
	cfg.ServiceAccountsEnabled = true
	on := newHarnessWithConfig(t, cfg, server.Deps{})
	status, _, body = postJSON(t, on.public, "/admin-auth/service-token", "", `{"secret":"x"}`)
	if status != http.StatusUnauthorized {
		t.Errorf("flag on, bad secret: %d %s, want 401", status, body)
	}
}
