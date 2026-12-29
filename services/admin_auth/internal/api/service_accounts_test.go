package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/api"
	"github.com/otomo-live/otomo/services/admin_auth/internal/mfa"
	"github.com/otomo-live/otomo/services/admin_auth/internal/store"
	"github.com/otomo-live/otomo/services/admin_auth/internal/svcacct"
	"github.com/otomo-live/otomo/services/admin_auth/internal/token"
)

// These tests run the service-account handlers against an in-memory store, so they need
// no database. The SQL itself is covered by the Postgres-backed store tests, which skip
// unless ADMIN_AUTH_TEST_DATABASE_URL is set.

type fakeStore struct {
	mu           sync.Mutex
	users        map[string]*store.MFAUser
	accounts     map[string]*store.ServiceAccount
	tokens       map[string]*store.CLIToken
	lastStep     map[string]int64
	strictReplay bool
	audits       []string
	tokenSeq     int
}

func newFakeStore() *fakeStore {
	return &fakeStore{users: map[string]*store.MFAUser{}, accounts: map[string]*store.ServiceAccount{},
		tokens: map[string]*store.CLIToken{}, lastStep: map[string]int64{}}
}

func (f *fakeStore) UserByID(_ context.Context, id string) (store.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[id]
	if !ok {
		return store.User{}, store.ErrNotFound
	}
	return store.User{ID: u.ID, Name: u.Name, Roles: u.Roles, IsRoot: u.IsRoot, Status: u.Status, TOTPConfirmedAt: u.TOTPConfirmedAt}, nil
}

func (f *fakeStore) MFAUserByID(_ context.Context, id string) (store.MFAUser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[id]
	if !ok {
		return store.MFAUser{}, store.ErrNotFound
	}
	return *u, nil
}

func (f *fakeStore) MarkTOTPStep(_ context.Context, id string, step int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if last, ok := f.lastStep[id]; f.strictReplay && ok && step <= last {
		return false, nil
	}
	f.lastStep[id] = step
	return true, nil
}

func (f *fakeStore) CLITokenByID(_ context.Context, id string) (store.CLIToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tokens[id]
	if !ok {
		return store.CLIToken{}, store.ErrNotFound
	}
	return *t, nil
}

func (f *fakeStore) ServiceAccountByID(_ context.Context, id string) (store.ServiceAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.accounts[id]
	if !ok {
		return store.ServiceAccount{}, store.ErrNotFound
	}
	return *a, nil
}

func (f *fakeStore) CreateServiceAccount(_ context.Context, in store.NewServiceAccount, actor store.Entry) (store.ServiceAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.accounts {
		if strings.EqualFold(a.Label, in.Label) && a.RevokedAt == nil {
			return store.ServiceAccount{}, store.ErrLabelTaken
		}
	}
	a := &store.ServiceAccount{ID: in.ID, Label: in.Label, OwnerID: in.OwnerID, OwnerName: f.users[in.OwnerID].Name,
		MaxRole: in.MaxRole, Scopes: in.Scopes, SecretHash: in.SecretHash, CreatedAt: time.Now(), CreatedBy: in.CreatedBy,
		SecretIssuedAt: time.Now(), ExpiresAt: in.ExpiresAt, ChangedAt: time.Now()}
	f.accounts[a.ID] = a
	f.audits = append(f.audits, "service_account.created by "+actor.Name)
	return *a, nil
}

func (f *fakeStore) ListServiceAccounts(context.Context, string, time.Duration, int) ([]store.ServiceAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.ServiceAccount
	for _, a := range f.accounts {
		out = append(out, *a)
	}
	return out, nil
}

func (f *fakeStore) UpdateServiceAccount(_ context.Context, id, maxRole string, sc svcacct.Scopes, _ store.Entry) (store.ServiceAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.accounts[id]
	if !ok || a.RevokedAt != nil {
		return store.ServiceAccount{}, store.ErrNotFound
	}
	a.MaxRole, a.Scopes = maxRole, sc
	// The store also revokes outstanding rows; the fake deliberately does NOT, so the
	// tests prove the re-check refuses on ChangedAt alone.
	a.ChangedAt = time.Now().Add(time.Millisecond)
	return *a, nil
}

func (f *fakeStore) RotateServiceAccount(_ context.Context, id, hash string, _, exp time.Time, _ store.Entry) (store.ServiceAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.accounts[id]
	if !ok || a.RevokedAt != nil {
		return store.ServiceAccount{}, store.ErrNotFound
	}
	a.SecretHash, a.ExpiresAt = hash, exp
	a.ChangedAt = time.Now().Add(time.Millisecond)
	return *a, nil
}

func (f *fakeStore) RevokeServiceAccount(_ context.Context, id string, _ store.Entry) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.accounts[id]
	if !ok {
		return false, store.ErrNotFound
	}
	now := time.Now()
	a.RevokedAt = &now
	for _, t := range f.tokens {
		if t.ServiceAccountID == id {
			t.RevokedAt = &now
		}
	}
	return true, nil
}

func (f *fakeStore) IssueServiceToken(_ context.Context, in store.NewServiceToken) (store.CLIToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokenSeq++
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", f.tokenSeq)
	t := &store.CLIToken{ID: id, UserID: in.OwnerID, Agent: in.Label, Role: in.Role, CreatedAt: time.Now(),
		ExpiresAt: in.ExpiresAt, ServiceAccountID: in.AccountID}
	f.tokens[id] = t
	now := time.Now()
	f.accounts[in.AccountID].LastUsedAt = &now
	return *t, nil
}

// env wires the handlers to a fake store and a controllable clock.
type saEnv struct {
	t       *testing.T
	st      *fakeStore
	signer  *token.Signer
	ver     *token.Verifier
	key     []byte
	secrets map[string][]byte // user id -> TOTP secret
	now     time.Time
	logs    *bytes.Buffer
	deps    api.ServiceAccountDeps
	mux     *http.ServeMux
	ipSeq   int
	sameIP  bool // every exchange comes from one address (the rate-limit test)
}

const (
	adminID  = "11111111-1111-4111-8111-111111111111"
	opsID    = "22222222-2222-4222-8222-222222222222"
	viewerID = "33333333-3333-4333-8333-333333333333"
)

func newSAEnv(t *testing.T) *saEnv {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	e := &saEnv{t: t, st: newFakeStore(), secrets: map[string][]byte{}, now: time.Now().Truncate(time.Second),
		logs: &bytes.Buffer{}, key: []byte("0123456789abcdef0123456789abcdef")}
	e.signer = &token.Signer{Kid: "k1", PrivateKey: priv, Issuer: "iss", Audience: "aud", TTL: 15 * time.Minute}
	e.ver = token.NewVerifier("iss", "aud", []token.PublicKey{{Kid: "k1", Key: pub}})
	for id, u := range map[string]struct {
		name string
		role string
	}{adminID: {"Ada Admin", "admin"}, opsID: {"Olga Ops", "live_ops"}, viewerID: {"Vic Viewer", "viewer"}} {
		secret, _ := mfa.GenerateSecret()
		sealed, _ := mfa.Seal(e.key, id, secret)
		confirmed := e.now
		e.secrets[id] = secret
		e.st.users[id] = &store.MFAUser{ID: id, Name: u.name, Roles: []string{u.role}, Status: "active",
			TOTPConfirmedAt: &confirmed, TOTPSecretEnc: sealed}
	}
	e.deps = api.ServiceAccountDeps{Store: e.st, Signer: e.signer, Verifier: e.ver, Key: e.key,
		Limiter: api.NewExchangeLimiter(10, 6*time.Second), Enabled: true, TrustedKey: "trusted-key-0123456789",
		Logger: slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Now:    func() time.Time { return e.now }}
	e.mux = http.NewServeMux()
	e.mux.Handle("POST /admin-auth/service-token", api.ExchangeServiceToken(e.deps))
	e.mux.Handle("GET /api/admin/auth/service-accounts", api.ListServiceAccounts(e.deps))
	e.mux.Handle("POST /api/admin/auth/service-accounts", api.CreateServiceAccount(e.deps))
	e.mux.Handle("PATCH /api/admin/auth/service-accounts/{id}", api.UpdateServiceAccount(e.deps))
	e.mux.Handle("POST /api/admin/auth/service-accounts/{id}/rotate", api.RotateServiceAccount(e.deps))
	e.mux.Handle("DELETE /api/admin/auth/service-accounts/{id}", api.RevokeServiceAccount(e.deps))
	e.mux.Handle("GET /admin-auth/me", api.Me(api.MeDeps{Store: e.st, Verifier: e.ver, Now: e.deps.Now}))
	return e
}

// browser returns a browser access token for the user.
func (e *saEnv) browser(id string) string {
	u := e.st.users[id]
	tok, err := e.signer.Issue(id, u.Name, u.Roles, e.now)
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

// code returns the current TOTP code for the user. The fake store enforces the replay
// guard only when a test turns strictReplay on.
func (e *saEnv) code(id string) string {
	return mfa.Code(e.secrets[id], e.now, 6)
}

func (e *saEnv) do(method, path, bearer string, body any) (int, string) {
	e.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = "203.0.113.7:4000"
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

type createdWire struct {
	ID      string         `json:"id"`
	Label   string         `json:"label"`
	MaxRole string         `json:"max_role"`
	Scopes  svcacct.Scopes `json:"scopes"`
	Status  string         `json:"status"`
	Secret  string         `json:"secret"`
}

func (e *saEnv) create(by string, body map[string]any) (int, createdWire, string) {
	e.t.Helper()
	if _, ok := body["code"]; !ok {
		body["code"] = e.code(by)
	}
	status, raw := e.do("POST", "/api/admin/auth/service-accounts", e.browser(by), body)
	var got createdWire
	_ = json.Unmarshal([]byte(raw), &got)
	return status, got, raw
}

func (e *saEnv) exchange(secret string) (int, exchangeWire, string) {
	e.t.Helper()
	e.ipSeq++
	if e.sameIP {
		e.ipSeq = 1
	}
	req := httptest.NewRequest("POST", "/admin-auth/service-token", nil)
	req.RemoteAddr = fmt.Sprintf("198.51.100.%d:4000", e.ipSeq%250+1)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	status, raw := w.Code, w.Body.String()
	var got exchangeWire
	_ = json.Unmarshal([]byte(raw), &got)
	return status, got, raw
}

type exchangeWire struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int64  `json:"expires_in"`
	Role        string `json:"role"`
}

func codeOf(raw string) string {
	var b struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(raw), &b)
	return b.Error.Code
}

func TestCreateShowsSecretOnceAndStoresOnlyAKeyedHash(t *testing.T) {
	e := newSAEnv(t)
	status, got, raw := e.create(adminID, map[string]any{"label": "ci-bot", "max_role": "live_ops"})
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, raw)
	}
	if !strings.HasPrefix(got.Secret, "otsa_") || got.MaxRole != "live_ops" || got.Status != "active" {
		t.Fatalf("created = %+v", got)
	}
	if strings.Join(got.Scopes.Channels, ",") != "dev,staging" {
		t.Errorf("default channels = %v, want dev,staging", got.Scopes.Channels)
	}
	stored := e.st.accounts[got.ID]
	if stored.SecretHash == got.Secret || strings.Contains(stored.SecretHash, got.Secret) {
		t.Fatal("the stored value must not contain the secret")
	}
	if !svcacct.Verify(e.key, got.Secret, stored.SecretHash) {
		t.Fatal("the stored hash must verify the secret")
	}
	// A list never repeats the secret.
	_, list := e.do("GET", "/api/admin/auth/service-accounts", e.browser(adminID), nil)
	if strings.Contains(list, got.Secret) || strings.Contains(list, "secret_hash") {
		t.Fatalf("list leaks credential material: %s", list)
	}
	if lifetime := stored.ExpiresAt.Sub(e.now); lifetime > svcacct.MaxLifetime {
		t.Errorf("lifetime %s exceeds the 90-day bound", lifetime)
	}
}

func TestCreateRequiresAnAdminBrowserSessionAndStepUp(t *testing.T) {
	e := newSAEnv(t)
	for name, tc := range map[string]struct {
		by   string
		want int
	}{"live_ops": {opsID, 403}, "viewer": {viewerID, 403}} {
		if status, _, raw := e.create(tc.by, map[string]any{"label": "x-" + name}); status != tc.want {
			t.Errorf("%s: create = %d %s, want %d", name, status, raw, tc.want)
		}
	}
	// A wrong code is refused as 422, and no account is made.
	if status, _, raw := e.create(adminID, map[string]any{"label": "badcode", "code": "000000"}); status != 422 || codeOf(raw) != "invalid_code" {
		t.Errorf("bad code = %d %s", status, raw)
	}
	// No code at all.
	status, raw := e.do("POST", "/api/admin/auth/service-accounts", e.browser(adminID), map[string]any{"label": "nocode"})
	if status != 400 {
		t.Errorf("missing code = %d %s", status, raw)
	}
	if len(e.st.accounts) != 0 {
		t.Fatalf("%d accounts exist after only refused creates", len(e.st.accounts))
	}
	// An agent token (hand-off or service-account) cannot create one even with an admin role.
	now := e.now
	cli, _ := e.signer.IssueCLI(token.CLIToken{ID: "00000000-0000-4000-8000-0000000000aa", Subject: adminID, Name: "Ada (agent: x)",
		Role: "admin", Agent: "x", TTL: time.Hour}, now)
	status, raw = e.do("POST", "/api/admin/auth/service-accounts", cli, map[string]any{"label": "viaagent", "code": e.code(adminID)})
	if status != 403 || codeOf(raw) != "service_account_not_allowed" {
		t.Errorf("agent token create = %d %s", status, raw)
	}
	// A replayed code is refused.
	e.st.strictReplay = true
	c := e.code(adminID)
	if status, _, raw := e.create(adminID, map[string]any{"label": "first", "code": c}); status != 201 {
		t.Fatalf("first create = %d %s", status, raw)
	}
	if status, _, raw := e.create(adminID, map[string]any{"label": "second", "code": c}); status != 422 {
		t.Errorf("replayed code = %d %s, want 422", status, raw)
	}
}

func TestCreateCannotExceedOwnerOrCreator(t *testing.T) {
	e := newSAEnv(t)
	// owner is a live_ops account: max_role admin is above the owner.
	status, _, raw := e.create(adminID, map[string]any{"label": "a", "owner_id": opsID, "max_role": "admin"})
	if status != 403 || codeOf(raw) != "insufficient_role" {
		t.Errorf("max_role above owner = %d %s", status, raw)
	}
	status, got, raw := e.create(adminID, map[string]any{"label": "b", "owner_id": opsID, "max_role": "live_ops"})
	if status != 201 || got.MaxRole != "live_ops" {
		t.Errorf("max_role = owner role = %d %s", status, raw)
	}
	// Lifetime above 90 days, bad scopes, bad label are all refused.
	for name, body := range map[string]map[string]any{
		"lifetime": {"label": "c", "expires_in_days": 91},
		"channel":  {"label": "d", "scopes": map[string]any{"channels": []string{"prod"}}},
		"label":    {"label": "bad\nlabel"},
		"owner":    {"label": "e", "owner_id": "99999999-9999-4999-8999-999999999999"},
	} {
		if status, _, raw := e.create(adminID, body); status != 400 {
			t.Errorf("%s: %d %s, want 400", name, status, raw)
		}
	}
	// Duplicate live label.
	if status, _, raw := e.create(adminID, map[string]any{"label": "B"}); status != 409 {
		t.Errorf("duplicate label = %d %s, want 409", status, raw)
	}
}

func (e *saEnv) newAccount(label, maxRole string, scopes svcacct.Scopes) createdWire {
	e.t.Helper()
	status, got, raw := e.create(adminID, map[string]any{"label": label, "max_role": maxRole, "scopes": scopes})
	if status != http.StatusCreated {
		e.t.Fatalf("create %s = %d %s", label, status, raw)
	}
	return got
}

func TestExchangeIssuesAnOrdinaryStaffTokenWithScopes(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-1", "live_ops", svcacct.Scopes{Channels: []string{"dev"}, Namespaces: []string{"game.*"}, ProposeOnly: true, Tools: []string{"config_*"}})
	status, got, raw := e.exchange(acct.Secret)
	if status != 200 || got.TokenType != "Bearer" {
		t.Fatalf("exchange = %d %s", status, raw)
	}
	if got.ExpiresIn != int64(svcacct.DefaultAccessTTL/time.Second) {
		t.Errorf("expires_in = %d, want the 15 minute default", got.ExpiresIn)
	}
	claims, reason := e.ver.Verify(got.AccessToken)
	if reason != "" {
		t.Fatalf("the access token must verify like any staff token: %s", reason)
	}
	if !claims.CLI || claims.SA != acct.ID || claims.Subject != adminID || claims.Agent != "agent-1" {
		t.Errorf("claims = %+v", claims)
	}
	if len(claims.Roles) != 1 || claims.Roles[0] != "live_ops" {
		t.Errorf("roles = %v, want [live_ops]: min(owner admin, max_role live_ops)", claims.Roles)
	}
	if claims.Name != "Ada Admin (agent: agent-1)" {
		t.Errorf("name = %q: the audit name must say it is an agent", claims.Name)
	}
	if claims.Scp == nil || !claims.Scp.ProposeOnly || strings.Join(claims.Scp.Channels, ",") != "dev" || strings.Join(claims.Scp.Namespaces, ",") != "game.*" {
		t.Errorf("scp = %+v", claims.Scp)
	}
	// Tools stay out of the token.
	if strings.Contains(raw, "config_*") {
		t.Error("the tool allow-list must not travel in the token")
	}
	if e.st.accounts[acct.ID].LastUsedAt == nil {
		t.Error("last_used_at must be stamped")
	}
	// The token passes the edge's re-check and /me reports the account and its scopes.
	status, me := e.do("GET", "/admin-auth/me", got.AccessToken, nil)
	if status != 200 || !strings.Contains(me, `"service_account"`) || !strings.Contains(me, `"propose_only":true`) || !strings.Contains(me, "config_*") {
		t.Errorf("/me = %d %s", status, me)
	}
}

func TestExchangeRefusalsAreIndistinguishable(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-2", "viewer", svcacct.Scopes{})
	other, _ := svcacct.NewSecret(acct.ID) // right id, wrong credential
	unknown, _ := svcacct.NewSecret("99999999-9999-4999-8999-999999999999")
	var bodies []string
	for _, s := range []string{other, unknown, "otsa_garbage", "", "Bearer"} {
		status, _, raw := e.exchange(s)
		if status != 401 {
			t.Errorf("exchange(%q) = %d %s, want 401", s, status, raw)
		}
		bodies = append(bodies, raw)
	}
	for _, b := range bodies[1:] {
		// request ids differ per request in production; here there is none, so equal.
		if b != bodies[0] {
			t.Errorf("refusals differ, which is an oracle:\n%s\n%s", bodies[0], b)
		}
	}
}

func TestExchangeHonoursRevocationExpiryAndOwnerState(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-3", "live_ops", svcacct.Scopes{})
	status, tok, _ := e.exchange(acct.Secret)
	if status != 200 {
		t.Fatal("exchange failed")
	}
	claims, _ := e.ver.Verify(tok.AccessToken)
	check := func() string {
		_, reason, err := api.CheckCLIToken(context.Background(), e.st, claims, e.now)
		if err != nil {
			t.Fatal(err)
		}
		return reason
	}
	if r := check(); r != "" {
		t.Fatalf("a fresh token must pass the re-check, got %q", r)
	}

	// Lowering max_role below the token's role stops the token (role_changed).
	e.st.accounts[acct.ID].MaxRole = "viewer"
	if r := check(); r != api.ReasonCLIRoleChanged {
		t.Errorf("after lowering max_role: %q, want role_changed", r)
	}
	e.st.accounts[acct.ID].MaxRole = "live_ops"

	// Demoting the owner below the token's role stops it too.
	e.st.users[adminID].Roles = []string{"viewer"}
	if r := check(); r != api.ReasonCLIRoleChanged {
		t.Errorf("after demoting the owner: %q, want role_changed", r)
	}
	e.st.users[adminID].Roles = []string{"admin"}

	// Disabling the owner stops it.
	e.st.users[adminID].Status = "disabled"
	if r := check(); r == "" {
		t.Error("a disabled owner must stop the token")
	}
	if status, _, _ := e.exchange(acct.Secret); status != 401 {
		t.Errorf("exchange with a disabled owner = %d, want 401", status)
	}
	e.st.users[adminID].Status = "active"

	// Revocation stops the secret and the already-issued token.
	if status, _ := e.do("DELETE", "/api/admin/auth/service-accounts/"+acct.ID, e.browser(adminID), nil); status != 204 {
		t.Fatalf("revoke = %d", status)
	}
	if r := check(); r != api.ReasonCLITokenRevoked {
		t.Errorf("after revoke: %q, want token_revoked", r)
	}
	if status, _, _ := e.exchange(acct.Secret); status != 401 {
		t.Errorf("exchange after revoke = %d, want 401", status)
	}
}

func TestExchangeNeverOutlivesTheAccount(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-4", "viewer", svcacct.Scopes{})
	e.st.accounts[acct.ID].ExpiresAt = e.now.Add(5 * time.Minute)
	status, got, raw := e.exchange(acct.Secret)
	if status != 200 || got.ExpiresIn != 300 {
		t.Fatalf("exchange = %d %s, want ttl clamped to the 5 minutes left", status, raw)
	}
	e.now = e.now.Add(6 * time.Minute)
	if status, _, _ := e.exchange(acct.Secret); status != 401 {
		t.Errorf("exchange after expiry = %d, want 401", status)
	}
}

func TestRotationReplacesTheSecret(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-5", "viewer", svcacct.Scopes{})
	status, raw := e.do("POST", "/api/admin/auth/service-accounts/"+acct.ID+"/rotate", e.browser(adminID), map[string]any{"code": e.code(adminID)})
	if status != 200 {
		t.Fatalf("rotate = %d %s", status, raw)
	}
	var rotated createdWire
	_ = json.Unmarshal([]byte(raw), &rotated)
	if rotated.Secret == "" || rotated.Secret == acct.Secret {
		t.Fatal("rotation must return a new secret")
	}
	if status, _, _ := e.exchange(acct.Secret); status != 401 {
		t.Errorf("the old secret = %d, want 401", status)
	}
	if status, _, _ := e.exchange(rotated.Secret); status != 200 {
		t.Errorf("the new secret = %d, want 200", status)
	}
}

func TestServiceAccountTokenCannotManageCredentials(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-6", "admin", svcacct.Scopes{})
	_, tok, _ := e.exchange(acct.Secret)
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/admin/auth/service-accounts"},
		{"POST", "/api/admin/auth/service-accounts"},
		{"PATCH", "/api/admin/auth/service-accounts/" + acct.ID},
		{"POST", "/api/admin/auth/service-accounts/" + acct.ID + "/rotate"},
		{"DELETE", "/api/admin/auth/service-accounts/" + acct.ID},
	} {
		status, raw := e.do(c.method, c.path, tok.AccessToken, map[string]any{"label": "x", "code": "123456", "max_role": "admin"})
		if status != 403 || codeOf(raw) != "service_account_not_allowed" {
			t.Errorf("%s %s with an admin service-account token = %d %s", c.method, c.path, status, raw)
		}
	}
	if e.st.accounts[acct.ID].RevokedAt != nil {
		t.Error("the account revoked itself or was revoked by its own token")
	}
}

func TestPlainAgentTokenCannotListOrRevokeEither(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-10", "viewer", svcacct.Scopes{})
	cli, _ := e.signer.IssueCLI(token.CLIToken{ID: "00000000-0000-4000-8000-0000000000bb", Subject: adminID, Name: "Ada (agent: x)",
		Role: "admin", Agent: "x", TTL: time.Hour}, e.now)
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/admin/auth/service-accounts"},
		{"DELETE", "/api/admin/auth/service-accounts/" + acct.ID},
	} {
		if status, raw := e.do(c.method, c.path, cli, nil); status != 403 || codeOf(raw) != "service_account_not_allowed" {
			t.Errorf("%s %s with an admin hand-off token = %d %s", c.method, c.path, status, raw)
		}
	}
	if e.st.accounts[acct.ID].RevokedAt != nil {
		t.Error("an agent token revoked a service account")
	}
}

func TestExchangeIsRateLimited(t *testing.T) {
	e := newSAEnv(t)
	e.sameIP = true
	bad, _ := svcacct.NewSecret("99999999-9999-4999-8999-999999999999")
	limited := false
	for i := 0; i < 30; i++ {
		status, _, raw := e.exchange(bad)
		if status == http.StatusTooManyRequests {
			limited = true
			if codeOf(raw) != "rate_limited" {
				t.Errorf("429 body = %s", raw)
			}
			break
		}
	}
	if !limited {
		t.Fatal("30 wrong secrets from one address were never rate limited")
	}
	// Even the right secret is held back while the bucket is empty, so a guesser cannot
	// interleave probes; the legitimate agent retries after Retry-After.
	acct := e.newAccount("agent-7", "viewer", svcacct.Scopes{})
	if status, _, _ := e.exchange(acct.Secret); status != http.StatusTooManyRequests {
		t.Errorf("right secret while limited = %d, want 429", status)
	}
	e.now = e.now.Add(10 * time.Minute)
	if status, _, _ := e.exchange(acct.Secret); status != 200 {
		t.Errorf("after the bucket refills = %d, want 200", status)
	}
}

func TestNoSecretOrTokenInLogs(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-8", "viewer", svcacct.Scopes{})
	_, tok, _ := e.exchange(acct.Secret)
	e.exchange(acct.Secret + "x")
	e.do("GET", "/api/admin/auth/service-accounts", e.browser(adminID), nil)
	out := e.logs.String()
	for _, secret := range []string{acct.Secret, tok.AccessToken, e.st.accounts[acct.ID].SecretHash} {
		if strings.Contains(out, secret) {
			t.Fatalf("a credential leaked into the logs:\n%s", out)
		}
	}
	if !strings.Contains(out, "service_token_issued") {
		t.Errorf("expected an info line for the issued token, got:\n%s", out)
	}
}

func TestUpdateScopesNeedsAdminAndStepUp(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-9", "live_ops", svcacct.Scopes{})
	body := map[string]any{"max_role": "viewer", "scopes": map[string]any{"channels": []string{"dev"}, "propose_only": true}}
	body["code"] = e.code(opsID)
	if status, _ := e.do("PATCH", "/api/admin/auth/service-accounts/"+acct.ID, e.browser(opsID), body); status != 403 {
		t.Errorf("live_ops update = %d, want 403", status)
	}
	body["code"] = e.code(adminID)
	status, raw := e.do("PATCH", "/api/admin/auth/service-accounts/"+acct.ID, e.browser(adminID), body)
	if status != 200 {
		t.Fatalf("admin update = %d %s", status, raw)
	}
	got := e.st.accounts[acct.ID]
	if got.MaxRole != "viewer" || !got.Scopes.ProposeOnly || strings.Join(got.Scopes.Channels, ",") != "dev" {
		t.Errorf("stored = %+v", got)
	}
	_ = errors.New
}

func (e *saEnv) tokenFor(secret string) *token.Claims {
	e.t.Helper()
	_, tok, _ := e.exchange(secret)
	claims, reason := e.ver.Verify(tok.AccessToken)
	if reason != "" {
		e.t.Fatalf("exchange: %s", reason)
	}
	return claims
}

func (e *saEnv) check(claims *token.Claims) string {
	e.t.Helper()
	_, reason, err := api.CheckCLIToken(context.Background(), e.st, claims, time.Now().Add(time.Second))
	if err != nil {
		e.t.Fatal(err)
	}
	return reason
}

// A token minted before a scope edit or a rotation must be refused after it, on the
// strength of the account's changed_at alone (the fake store does not revoke rows).
func TestTokenIssuedBeforeAScopeEditOrRotationIsRefused(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-11", "live_ops", svcacct.Scopes{Channels: []string{"dev", "staging"}})
	old := e.tokenFor(acct.Secret)
	if r := e.check(old); r != "" {
		t.Fatalf("fresh token = %q", r)
	}
	body := map[string]any{"max_role": "live_ops", "scopes": map[string]any{"channels": []string{"dev"}}, "code": e.code(adminID)}
	if status, raw := e.do("PATCH", "/api/admin/auth/service-accounts/"+acct.ID, e.browser(adminID), body); status != 200 {
		t.Fatalf("update = %d %s", status, raw)
	}
	if r := e.check(old); r != api.ReasonCLITokenRevoked {
		t.Errorf("token from before the scope edit = %q, want token_revoked", r)
	}
	time.Sleep(5 * time.Millisecond)
	fresh := e.tokenFor(acct.Secret)
	if r := e.check(fresh); r != "" {
		t.Errorf("token issued after the edit = %q, want usable", r)
	}
	status, raw := e.do("POST", "/api/admin/auth/service-accounts/"+acct.ID+"/rotate", e.browser(adminID), map[string]any{"code": e.code(adminID)})
	if status != 200 {
		t.Fatalf("rotate = %d %s", status, raw)
	}
	if r := e.check(fresh); r != api.ReasonCLITokenRevoked {
		t.Errorf("token from before the rotation = %q, want token_revoked", r)
	}
}

// Revoking must reach the issued token rows too: a row revoked with the account still
// active is refused, and revoking the account marks its rows.
func TestRevokeMarksIssuedTokenRows(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-12", "viewer", svcacct.Scopes{})
	claims := e.tokenFor(acct.Secret)
	row, _ := e.st.CLITokenByID(context.Background(), claims.ID)
	if row.RevokedAt != nil {
		t.Fatal("a fresh row is revoked")
	}
	e.st.tokens[claims.ID].RevokedAt = func() *time.Time { n := time.Now(); return &n }()
	if r := e.check(claims); r != api.ReasonCLITokenRevoked {
		t.Errorf("revoked row with an active account = %q, want token_revoked", r)
	}
	e.st.tokens[claims.ID].RevokedAt = nil
	if status, _ := e.do("DELETE", "/api/admin/auth/service-accounts/"+acct.ID, e.browser(adminID), nil); status != 204 {
		t.Fatal(status)
	}
	row, _ = e.st.CLITokenByID(context.Background(), claims.ID)
	if row.RevokedAt == nil {
		t.Error("revoking the account left its issued token rows live")
	}
}

func TestAccessTokenLifetimeIsCappedAtFifteenMinutes(t *testing.T) {
	e := newSAEnv(t)
	acct := e.newAccount("agent-13", "viewer", svcacct.Scopes{})
	for ttl, want := range map[int]int{900: 200, 901: 400, 3600: 400, 60: 200, 59: 400} {
		req := httptest.NewRequest("POST", "/admin-auth/service-token", strings.NewReader(fmt.Sprintf(`{"ttl_seconds":%d}`, ttl)))
		req.Header.Set("Authorization", "Bearer "+acct.Secret)
		req.RemoteAddr = fmt.Sprintf("198.51.100.%d:1", 10+ttl%200)
		w := httptest.NewRecorder()
		e.mux.ServeHTTP(w, req)
		if w.Code != want {
			t.Errorf("ttl_seconds=%d = %d %s, want %d", ttl, w.Code, w.Body.String(), want)
		}
	}
}

func TestDisabledExchangeIs404(t *testing.T) {
	e := newSAEnv(t)
	d := e.deps
	d.Enabled = false
	req := httptest.NewRequest("POST", "/admin-auth/service-token", nil)
	w := httptest.NewRecorder()
	api.ExchangeServiceToken(d).ServeHTTP(w, req)
	if w.Code != 404 {
		t.Errorf("disabled = %d", w.Code)
	}
}

// Behind the MCP service every exchange arrives from one address. With the shared key the
// service can name the real caller, so one guesser is limited by its own address and a
// legitimate caller from another address is not; without the key the header means nothing.
func TestTrustedClientIPIsRateLimitedPerRealCaller(t *testing.T) {
	e := newSAEnv(t)
	bad, _ := svcacct.NewSecret("99999999-9999-4999-8999-999999999999")
	send := func(secret, realIP, key string) int {
		req := httptest.NewRequest("POST", "/admin-auth/service-token", nil)
		req.RemoteAddr = "10.0.0.5:1" // the MCP service
		req.Header.Set("Authorization", "Bearer "+secret)
		if realIP != "" {
			req.Header.Set("X-Otomo-Client-Ip", realIP)
		}
		if key != "" {
			req.Header.Set("X-Otomo-Trusted-Key", key)
		}
		w := httptest.NewRecorder()
		e.mux.ServeHTTP(w, req)
		return w.Code
	}
	acct := e.newAccount("agent-14", "viewer", svcacct.Scopes{})
	limited := false
	for i := 0; i < 20; i++ {
		if send(bad, "203.0.113.50", "trusted-key-0123456789") == 429 {
			limited = true
		}
	}
	if !limited {
		t.Fatal("a guesser named by the service was never limited")
	}
	if got := send(acct.Secret, "203.0.113.99", "trusted-key-0123456789"); got != 200 {
		t.Errorf("a legitimate caller behind the same service = %d, want 200", got)
	}
	// A wrong key does not move the limit to a fresh address: it is the peer's.
	e2 := newSAEnv(t)
	e = e2
	for i := 0; i < 20; i++ {
		send(bad, fmt.Sprintf("203.0.113.%d", i), "wrong-key-wrong-key-xx")
	}
	if got := send(bad, "203.0.113.200", "wrong-key-wrong-key-xx"); got != 429 {
		t.Errorf("a forged client address with a wrong key escaped the limit: %d", got)
	}
}

func TestAuditAnnotationsAreNamedAsClaimsInAdminAuth(t *testing.T) {
	// auditEntryItem is unexported; the feed handler's output is what consumers see.
	rec := httptest.NewRecorder()
	api.Audit(api.AuditDeps{Store: auditStub{}}).ServeHTTP(rec, httptest.NewRequest("GET", "/admin-auth/audit", nil))
	body := rec.Body.String()
	for _, want := range []string{`"claimed_tool":"t"`, `"claimed_mcp_request_id":"1"`, `"claimed_dry_run":true`} {
		if !strings.Contains(body, want) {
			t.Errorf("%s lacks %s", body, want)
		}
	}
}

type auditStub struct{}

func (auditStub) ListAudit(context.Context, store.AuditQuery, int) ([]store.AuditRecord, *int64, error) {
	return []store.AuditRecord{{ID: 1, ActorKind: "service_account", Tool: "t", MCPRequestID: "1", DryRun: true}}, nil, nil
}
