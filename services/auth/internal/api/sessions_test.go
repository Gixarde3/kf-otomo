package api_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/token"
)

// fakeSessions is an in-memory list of families per account, recording every revoke.
type fakeSessions struct {
	mu        sync.Mutex
	byAccount map[string][]store.Session
	revoked   []string // account + "/" + family, or account + "/*"
}

func (f *fakeSessions) ListSessions(_ context.Context, account string, _ time.Time) ([]store.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.byAccount[account]), nil
}

func (f *fakeSessions) RevokeSession(_ context.Context, account, family string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, account+"/"+family)
	return nil
}

func (f *fakeSessions) RevokeAllSessions(_ context.Context, account string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, account+"/*")
	return nil
}

type sessionsFixture struct {
	mux      *http.ServeMux
	store    *fakeSessions
	signer   *token.Signer
	account  string
	families [2]string
}

func newSessionsFixture(t *testing.T) *sessionsFixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := token.BuildJWKS([]token.PublicKey{{Kid: "test", Key: pub}})
	if err != nil {
		t.Fatal(err)
	}
	cache := &token.JWKSCache{}
	cache.Swap(raw)
	f := &sessionsFixture{
		store:    &fakeSessions{byAccount: map[string][]store.Session{}},
		signer:   testSigner(priv),
		account:  uuid.New().String(),
		families: [2]string{uuid.New().String(), uuid.New().String()},
	}
	now := time.Now().UTC().Truncate(time.Second)
	f.store.byAccount[f.account] = []store.Session{
		{FamilyID: f.families[1], CreatedAt: now, LastUsedAt: now, ExpiresAt: now.Add(720 * time.Hour)},
		{FamilyID: f.families[0], CreatedAt: now.Add(-time.Hour), LastUsedAt: now.Add(-time.Minute), ExpiresAt: now.Add(700 * time.Hour)},
	}
	deps := api.SessionsDeps{
		Sessions: f.store,
		Verifier: &token.Verifier{Keys: cache, Issuer: "https://auth.otomo.internal", Audience: "otomo:player", Leeway: 30 * time.Second},
	}
	f.mux = http.NewServeMux()
	f.mux.Handle("GET /auth/sessions", api.ListSessions(deps))
	f.mux.Handle("DELETE /auth/sessions/{family_id}", api.RevokeSession(deps))
	f.mux.Handle("DELETE /auth/sessions", api.RevokeAllSessions(deps))
	return f
}

// bearer is an access token for the fixture's account in family sid.
func (f *sessionsFixture) bearer(t *testing.T, sid string) string {
	t.Helper()
	tok, err := f.signer.Issue(f.account, sid, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + tok
}

func (f *sessionsFixture) do(method, path, auth string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, nil)
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	f.mux.ServeHTTP(w, r)
	return w
}

// R20 and §6: one entry per live family with exactly the five documented fields, and
// current set on exactly the caller's own. No token, hash or address in the body.
func TestListSessionsMarksExactlyTheCallersSessionCurrent(t *testing.T) {
	f := newSessionsFixture(t)
	w := f.do(http.MethodGet, "/auth/sessions", f.bearer(t, f.families[0]))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /auth/sessions = %d %s", w.Code, w.Body)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var body struct {
		SchemaVersion int              `json:"schema_version"`
		Sessions      []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.SchemaVersion != 1 || len(body.Sessions) != 2 {
		t.Fatalf("body = %s, want schema_version 1 and two sessions", w.Body)
	}
	current := 0
	for _, s := range body.Sessions {
		keys := make([]string, 0, len(s))
		for k := range s {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != "created_at,current,expires_at,family_id,last_used_at" {
			t.Errorf("session keys = %v, want exactly the five of §6", keys)
		}
		if s["current"] == true {
			current++
			if s["family_id"] != f.families[0] {
				t.Errorf("current is set on %v, want the caller's %s", s["family_id"], f.families[0])
			}
		}
		if _, err := time.Parse(time.RFC3339, s["created_at"].(string)); err != nil {
			t.Errorf("created_at %v is not RFC 3339", s["created_at"])
		}
	}
	if current != 1 {
		t.Errorf("%d sessions marked current, want 1", current)
	}
	if body.Sessions[0]["family_id"] != f.families[1] {
		t.Errorf("the store's newest-first order was not kept: %v", body.Sessions)
	}
}

// §6: account-scoped routes verify the bearer inside Auth and answer the gateway's
// codes. Nothing reaches the store without a valid token.
func TestSessionRoutesRefuseAMissingOrInvalidBearer(t *testing.T) {
	f := newSessionsFixture(t)
	_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
	forged, err := testSigner(otherPriv).Issue(f.account, f.families[0], time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/auth/sessions"},
		{http.MethodDelete, "/auth/sessions/" + f.families[0]},
		{http.MethodDelete, "/auth/sessions"},
	} {
		for auth, want := range map[string]string{
			"":                 "missing_token",
			"Token abc":        "missing_token",
			"Bearer " + forged: "invalid_signature",
			"Bearer not-a-jwt": "invalid_token",
		} {
			w := f.do(tc.method, tc.path, auth)
			if w.Code != http.StatusUnauthorized || errorCode(t, w) != want {
				t.Errorf("%s %s with %q = %d %s, want 401 %s", tc.method, tc.path, auth, w.Code, w.Body, want)
			}
		}
	}
	if len(f.store.revoked) != 0 {
		t.Errorf("an unauthenticated request revoked %v", f.store.revoked)
	}
}

// R21: revoking a family answers 204 whether it is the caller's, another account's or
// unknown, and the store is only ever asked about the caller's own account, so the
// response cannot tell "not yours" from "already gone".
func TestRevokingASessionIs204AndScopedToTheCallersAccount(t *testing.T) {
	f := newSessionsFixture(t)
	auth := f.bearer(t, f.families[0])
	unknown := uuid.New().String()
	for _, family := range []string{f.families[1], unknown, strings.ToUpper(unknown)} {
		w := f.do(http.MethodDelete, "/auth/sessions/"+family, auth)
		if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
			t.Errorf("DELETE %s = %d %q, want 204 with no body", family, w.Code, w.Body)
		}
	}
	want := []string{f.account + "/" + f.families[1], f.account + "/" + unknown, f.account + "/" + unknown}
	if !slices.Equal(f.store.revoked, want) {
		t.Errorf("revoked %v, want %v (the caller's account, ids in canonical form)", f.store.revoked, want)
	}
}

// G4: a family id that is not a UUID is the wrong shape, 400 validation_failed, and
// reaches no store.
func TestRevokingASessionWithAMalformedIDIsValidationFailed(t *testing.T) {
	f := newSessionsFixture(t)
	for _, family := range []string{"family-1", "1234", strings.Repeat("a", 36)} {
		w := f.do(http.MethodDelete, "/auth/sessions/"+family, f.bearer(t, f.families[0]))
		if w.Code != http.StatusBadRequest || errorCode(t, w) != "validation_failed" {
			t.Errorf("DELETE /auth/sessions/%s = %d %s, want 400 validation_failed", family, w.Code, w.Body)
		}
	}
	if len(f.store.revoked) != 0 {
		t.Errorf("a malformed id reached the store: %v", f.store.revoked)
	}
}

// R22: revoking every session answers 204 and covers the caller's account only.
func TestRevokingAllSessionsIs204ForTheCallersAccount(t *testing.T) {
	f := newSessionsFixture(t)
	w := f.do(http.MethodDelete, "/auth/sessions", f.bearer(t, f.families[0]))
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE /auth/sessions = %d %s", w.Code, w.Body)
	}
	if !slices.Equal(f.store.revoked, []string{f.account + "/*"}) {
		t.Errorf("revoked %v, want every session of %s", f.store.revoked, f.account)
	}
}
