package api_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/api"
	"github.com/otomo-live/otomo/services/admin_auth/internal/token"
)

const (
	fedIssuer   = "https://admin-auth.otomo.internal"
	fedAudience = "otomo:staff"
	mintKey     = "0123456789abcdef0123456789abcdef-mint"
)

func fedSigner(t *testing.T) (*token.Signer, *token.Verifier) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &token.Signer{Kid: "k1", PrivateKey: priv, Issuer: fedIssuer, Audience: fedAudience, TTL: 15 * time.Minute}
	return s, token.NewVerifier(fedIssuer, fedAudience, []token.PublicKey{{Kid: "k1", Key: pub}})
}

func mint(t *testing.T, h http.Handler, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/internal/federation/token", strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTheFederationMintNeedsItsKey(t *testing.T) {
	s, _ := fedSigner(t)
	h := api.FederationMint(api.FederationMintDeps{Signer: s, Key: []byte(mintKey)})
	body := `{"console":"home","subject":"u-1","name":"Ana","role":"viewer"}`
	for _, key := range []string{"", "wrong", mintKey + "x"} {
		if rec := mint(t, h, key, body); rec.Code != http.StatusUnauthorized {
			t.Errorf("key %q: %d", key, rec.Code)
		}
	}
	// No key configured refuses everything, the right-looking key too.
	off := api.FederationMint(api.FederationMintDeps{Signer: s})
	if rec := mint(t, off, "", body); rec.Code != http.StatusUnauthorized {
		t.Errorf("no key configured: %d", rec.Code)
	}
}

func TestTheFederationMintNeverIssuesAdmin(t *testing.T) {
	s, _ := fedSigner(t)
	h := api.FederationMint(api.FederationMintDeps{Signer: s, Key: []byte(mintKey)})
	for _, body := range []string{
		`{"console":"home","subject":"u-1","name":"Ana","role":"admin"}`,
		`{"console":"home","subject":"u-1","name":"Ana","role":""}`,
		`{"console":"Home!","subject":"u-1","role":"viewer"}`,
		`{"console":"home","subject":"","role":"viewer"}`,
		`{"console":"home","subject":"u-1","role":"viewer","roles":["admin"]}`,
	} {
		if rec := mint(t, h, mintKey, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, rec.Code)
		}
	}
}

func TestAFederatedTokenIsAShortStaffTokenMarkedWithItsConsole(t *testing.T) {
	s, v := fedSigner(t)
	h := api.FederationMint(api.FederationMintDeps{Signer: s, Key: []byte(mintKey)})
	rec := mint(t, h, mintKey, `{"console":"home","subject":"u-1","name":"Ana","role":"live_ops"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("mint: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Subject     string `json:"subject"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	claims, reason := v.Verify(out.AccessToken)
	if reason != "" {
		t.Fatalf("the federated token does not verify: %s", reason)
	}
	if claims.Fed != "home" || len(claims.Roles) != 1 || claims.Roles[0] != "live_ops" || claims.Subject != out.Subject {
		t.Fatalf("claims = %+v", claims)
	}
	if out.ExpiresIn != int64(token.FederatedTTL.Seconds()) || claims.ExpiresAt.Sub(claims.IssuedAt.Time) != token.FederatedTTL {
		t.Fatalf("lifetime %ds, %s", out.ExpiresIn, claims.ExpiresAt.Sub(claims.IssuedAt.Time))
	}
	// One console's staff member is one stable stand-in here, and another console's is another.
	if api.FederatedSubject("home", "u-1") != out.Subject || api.FederatedSubject("away", "u-1") == out.Subject {
		t.Fatal("the stand-in subject is not stable per console")
	}
}

func TestIssueForCarriesJurisdictionRolesOnlyWhenThereAreSome(t *testing.T) {
	s, v := fedSigner(t)
	roles := map[string]map[string]string{"with": {"south": "viewer"}, "without": {}}
	s.Jurisdictions = func(_ context.Context, sub string) (map[string]string, error) { return roles[sub], nil }

	signed, err := s.IssueFor(context.Background(), "with", "Ana", []string{"admin"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c, reason := v.Verify(signed)
	if reason != "" || c.JR["south"] != "viewer" || c.Fed != "" {
		t.Fatalf("with roles: %+v %s", c, reason)
	}
	signed, _ = s.IssueFor(context.Background(), "without", "Bo", []string{"viewer"}, time.Now())
	if strings.Contains(signed, ".") {
		c, _ = v.Verify(signed)
		if c.JR != nil {
			t.Fatalf("a staff member with no jurisdiction roles got jr = %v", c.JR)
		}
	}
}
