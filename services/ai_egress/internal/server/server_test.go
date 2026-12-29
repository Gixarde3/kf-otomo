package server_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/ai_egress/internal/api"
	"github.com/otomo-live/otomo/services/ai_egress/internal/auth"
	"github.com/otomo-live/otomo/services/ai_egress/internal/config"
	"github.com/otomo-live/otomo/services/ai_egress/internal/egress"
	"github.com/otomo-live/otomo/services/ai_egress/internal/policy"
	"github.com/otomo-live/otomo/services/ai_egress/internal/provider"
	"github.com/otomo-live/otomo/services/ai_egress/internal/server"
	"github.com/otomo-live/otomo/services/ai_egress/internal/servicekey"
	"github.com/otomo-live/otomo/services/ai_egress/internal/store"
	"github.com/otomo-live/otomo/services/ai_egress/internal/translate"
)

// memStore is the store in memory: the switch, the budgets and the usage record.
type memStore struct {
	mu     sync.Mutex
	sw     store.Switch
	spent  map[string]*store.Spent
	usage  []store.Usage
	failOn string
}

func newMem() *memStore { return &memStore{spent: map[string]*store.Spent{}} }

func (m *memStore) Switch(context.Context) (store.Switch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sw, nil
}

func (m *memStore) SetSwitch(_ context.Context, killed bool, reason, by string) (store.Switch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sw = store.Switch{Killed: killed, Reason: reason, ChangedBy: by, ChangedAt: time.Now()}
	return m.sw, nil
}

func (m *memStore) row(day time.Time, s store.Scope) *store.Spent {
	k := day.Format("2006-01-02") + "/" + s.Kind + "/" + s.Key
	if m.spent[k] == nil {
		m.spent[k] = &store.Spent{Scope: s.Kind, Key: s.Key}
	}
	return m.spent[k]
}

func (m *memStore) Reserve(_ context.Context, day time.Time, limits []store.Limit) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range limits {
		r := m.row(day, l.Scope)
		if r.Requests >= l.Requests {
			return &store.Exhausted{Scope: l.Scope, What: "requests"}
		}
		if r.Tokens >= l.Tokens {
			return &store.Exhausted{Scope: l.Scope, What: "tokens"}
		}
	}
	for _, l := range limits {
		m.row(day, l.Scope).Requests++
	}
	return nil
}

func (m *memStore) Settle(_ context.Context, day time.Time, scopes []store.Scope, tokens int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range scopes {
		m.row(day, s).Tokens += tokens
	}
	return nil
}

func (m *memStore) Record(_ context.Context, u store.Usage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.usage = append(m.usage, u)
	return nil
}

func (m *memStore) SpentOn(_ context.Context, day time.Time) ([]store.Spent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Spent
	for k, v := range m.spent {
		if strings.HasPrefix(k, day.Format("2006-01-02")+"/") {
			out = append(out, *v)
		}
	}
	return out, nil
}

func (m *memStore) Recent(_ context.Context, feature string, limit int) ([]store.Usage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Usage
	for i := len(m.usage) - 1; i >= 0 && len(out) < limit; i-- {
		if feature == "" || m.usage[i].Feature == feature {
			out = append(out, m.usage[i])
		}
	}
	return out, nil
}

// fakeProvider is an OpenAI-compatible endpoint that records what reached it and answers with the
// configured text.
type fakeProvider struct {
	mu     sync.Mutex
	bodies []map[string]any
	answer func(body map[string]any) string
	status int
}

func (f *fakeProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	status := f.status
	f.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": f.answer(body)}}},
		"usage":   map[string]any{"prompt_tokens": 40, "completion_tokens": 10},
	})
}

func (f *fakeProvider) last(t *testing.T) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.bodies) == 0 {
		t.Fatal("the provider was never called")
	}
	return f.bodies[len(f.bodies)-1]
}

func (f *fakeProvider) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

type harness struct {
	public, internal http.Handler
	store            *memStore
	provider         *fakeProvider
	gateway          *egress.Gateway
	priv             ed25519.PrivateKey
	chatKey          string
}

func newHarness(t *testing.T, pol *policy.Policy) *harness {
	t.Helper()
	fp := &fakeProvider{answer: func(map[string]any) string { return `{}` }}
	srv := httptest.NewServer(fp)
	t.Cleanup(srv.Close)
	client, err := provider.New(provider.Config{Kind: "openai", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	mem := newMem()
	gw := &egress.Gateway{Enabled: true, Policy: pol, Store: mem,
		Clients: map[policy.Owner]provider.Client{policy.OwnerDeployment: client, policy.OwnerTeam: client}}

	pub, priv, _ := ed25519.GenerateKey(nil)
	dir := t.TempDir()
	jwks, _ := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "OKP", "crv": "Ed25519", "kid": "k1", "x": base64.RawURLEncoding.EncodeToString(pub), "use": "sig", "alg": "EdDSA",
	}}})
	jwksPath := filepath.Join(dir, "staff_jwks.json")
	if err := os.WriteFile(jwksPath, jwks, 0o600); err != nil {
		t.Fatal(err)
	}
	v := auth.NewStaffFileVerifier(jwksPath, "https://admin-auth.otomo.internal", "otomo:staff", 30*time.Second)
	v.Start(t.Context())

	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	chatKey := base64.RawURLEncoding.EncodeToString(raw)
	keyPath := filepath.Join(dir, "ai_chat.key")
	if err := os.WriteFile(keyPath, []byte(chatKey), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleChat: keyPath})
	if err != nil {
		t.Fatal(err)
	}
	s := server.New(config.Config{}, server.Deps{
		Handlers: api.Handlers(api.Deps{Gateway: gw, Store: mem}), StaffVerifier: v, Keys: keys,
	})
	pubH, inH, err := s.Handlers()
	if err != nil {
		t.Fatal(err)
	}
	return &harness{public: pubH, internal: inH, store: mem, provider: fp, gateway: gw, priv: priv, chatKey: chatKey}
}

func (h *harness) staffToken(t *testing.T, sub string, roles []string, sa string) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": "https://admin-auth.otomo.internal", "aud": []string{"otomo:staff"}, "sub": sub,
		"iat": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Hour).Unix(), "roles": roles,
	}
	if sa != "" {
		claims["sa"] = sa
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(h.priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func do(t *testing.T, h http.Handler, method, path, bearer string, body any) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, r)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func onPolicy() *policy.Policy {
	p, err := policy.Parse([]byte(`{
		"allowed_models": ["local-model"],
		"features": {
			"chat_translation": {"enabled": true, "model": "local-model", "daily": {"requests": 2, "tokens": 100000}},
			"localization_draft": {"enabled": true, "model": "local-model", "daily": {"requests": 100, "tokens": 100000}}
		},
		"staff_daily": {"live_ops": {"requests": 1, "tokens": 100000}}
	}`))
	if err != nil {
		panic(err)
	}
	return p
}

func translateBody(text string) map[string]any {
	return map[string]any{"languages": []string{"ja"}, "author": "p1", "text": text,
		"context": []map[string]string{{"author": "p2", "text": "mail me at bob@example.com"}}}
}

// Chat's call reaches the provider scrubbed, is charged to the feature's budget, is recorded, and
// stops at the daily cap.
func TestChatTranslationIsScrubbedBudgetedAndRecorded(t *testing.T) {
	h := newHarness(t, onPolicy())
	h.provider.answer = func(map[string]any) string { return `{"ja":"こんにちは"}` }

	status, out := do(t, h.internal, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("hi from C:\\Users\\bob\\game, call 203.0.113.7"))
	if status != 200 {
		t.Fatalf("translate = %d %v", status, out)
	}
	if tr, _ := out["translations"].(map[string]any); tr["ja"] != "こんにちは" {
		t.Fatalf("translations = %v", out)
	}
	sent, _ := json.Marshal(h.provider.last(t))
	for _, leak := range []string{"bob@example.com", `Users\\bob`, "203.0.113.7"} {
		if strings.Contains(string(sent), leak) {
			t.Errorf("%q reached the provider: %s", leak, sent)
		}
	}
	if len(h.store.usage) != 1 || h.store.usage[0].Outcome != "ok" || h.store.usage[0].Scrubbed < 3 || h.store.usage[0].InputTokens != 40 {
		t.Fatalf("usage = %+v", h.store.usage)
	}

	do(t, h.internal, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("two"))
	status, out = do(t, h.internal, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("three"))
	if status != http.StatusTooManyRequests || errCode(out) != egress.CodeBudget {
		t.Fatalf("third call = %d %v, want the daily cap", status, out)
	}
	if h.provider.calls() != 2 {
		t.Fatalf("provider calls = %d, want 2", h.provider.calls())
	}
}

func errCode(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func TestInternalRouteNeedsTheChatKey(t *testing.T) {
	h := newHarness(t, onPolicy())
	if status, _ := do(t, h.internal, "POST", "/internal/ai/v1/translate", "", translateBody("x")); status != 401 {
		t.Fatalf("no key = %d", status)
	}
	if status, _ := do(t, h.internal, "POST", "/internal/ai/v1/translate", h.staffToken(t, "ana", []string{"admin"}, ""), translateBody("x")); status != 401 {
		t.Fatalf("a staff token on the internal listener = %d", status)
	}
	// The staff routes are not on the internal listener, nor the internal route on the public one.
	if status, _ := do(t, h.public, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("x")); status != 404 {
		t.Fatalf("internal route on the public listener = %d", status)
	}
	if h.provider.calls() != 0 {
		t.Fatal("a refused caller reached the provider")
	}
}

// Off is the default: the master switch, the policy and the kill switch each stop every call.
func TestEverythingIsOffByDefaultAndTheKillSwitchStopsCalls(t *testing.T) {
	h := newHarness(t, policy.Default())
	if status, out := do(t, h.internal, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("x")); status != 403 || errCode(out) != egress.CodeFeatureOff {
		t.Fatalf("default policy = %d %v", status, out)
	}

	h = newHarness(t, onPolicy())
	h.gateway.Enabled = false
	if status, out := do(t, h.internal, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("x")); status != 403 || errCode(out) != egress.CodeDisabled {
		t.Fatalf("master switch off = %d %v", status, out)
	}
	h.gateway.Enabled = true

	admin := h.staffToken(t, "boss", []string{"admin"}, "")
	if status, _ := do(t, h.public, "POST", "/api/admin/ai/kill", h.staffToken(t, "ana", []string{"live_ops"}, ""), map[string]string{"reason": "x"}); status != 403 {
		t.Fatalf("live_ops pulled the kill switch: %d", status)
	}
	if status, _ := do(t, h.public, "POST", "/api/admin/ai/kill", h.staffToken(t, "bot", []string{"admin"}, "agent-1"), map[string]string{"reason": "x"}); status != 403 {
		t.Fatalf("a service account pulled the kill switch: %d", status)
	}
	if status, out := do(t, h.public, "POST", "/api/admin/ai/kill", admin, map[string]string{"reason": "unexpected spend"}); status != 200 {
		t.Fatalf("kill = %d %v", status, out)
	}
	if status, out := do(t, h.internal, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("x")); status != 403 || errCode(out) != egress.CodeKilled {
		t.Fatalf("after kill = %d %v", status, out)
	}
	status, out := do(t, h.public, "GET", "/api/admin/ai/status", h.staffToken(t, "viewer1", []string{"viewer"}, ""), nil)
	if sw, _ := out["kill_switch"].(map[string]any); status != 200 || sw["killed"] != true {
		t.Fatalf("status = %d %v", status, out)
	}
	do(t, h.public, "POST", "/api/admin/ai/resume", admin, map[string]string{})
	if status, _ := do(t, h.internal, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("x")); status == 403 {
		t.Fatal("resume did not resume")
	}
	if h.provider.calls() != 1 {
		t.Fatalf("provider calls = %d, want only the one after resume", h.provider.calls())
	}
}

func TestModelMustBeAllowed(t *testing.T) {
	pol := onPolicy()
	pol.AllowedModels = []string{"another-model"}
	h := newHarness(t, pol)
	if status, out := do(t, h.internal, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("x")); status != 403 || errCode(out) != egress.CodeModelNotAllowed {
		t.Fatalf("disallowed model = %d %v", status, out)
	}
	if h.provider.calls() != 0 {
		t.Fatal("a disallowed model was called")
	}
}

// A draft is charged to the team key, the feature and the staff member's role budget.
func TestLocalizationDraftUsesRoleBudgets(t *testing.T) {
	h := newHarness(t, onPolicy())
	h.provider.answer = func(map[string]any) string { return `{"fr":{"title":"Bienvenue, Héros"}}` }
	body := map[string]any{
		"kind": "strings", "source_language": "en", "languages": []string{"fr"},
		"entries":  []map[string]string{{"key": "title", "text": "Welcome, Hero"}},
		"glossary": []map[string]any{{"term": "Hero", "translations": map[string]string{"fr": "Héros"}}},
	}
	// A viewer has no budget in this policy.
	if status, out := do(t, h.public, "POST", "/api/admin/ai/localization/drafts", h.staffToken(t, "v", []string{"viewer"}, ""), body); status != 429 {
		t.Fatalf("viewer draft = %d %v", status, out)
	}
	ana := h.staffToken(t, "ana", []string{"live_ops"}, "")
	status, out := do(t, h.public, "POST", "/api/admin/ai/localization/drafts", ana, body)
	if status != 200 {
		t.Fatalf("draft = %d %v", status, out)
	}
	d, _ := out["draft"].(map[string]any)
	tr, _ := d["translations"].(map[string]any)
	if fr, _ := tr["fr"].(map[string]any); fr["title"] != "Bienvenue, Héros" {
		t.Fatalf("draft = %v", out)
	}
	sys, _ := json.Marshal(h.provider.last(t)["messages"])
	if !strings.Contains(string(sys), "Hero; fr: Héros") {
		t.Errorf("the glossary is not in the prompt: %s", sys)
	}
	// One request a day for live_ops.
	if status, out := do(t, h.public, "POST", "/api/admin/ai/localization/drafts", ana, body); status != 429 || errCode(out) != egress.CodeBudget {
		t.Fatalf("second draft = %d %v", status, out)
	}
	// A service cannot use the team feature through the internal listener, and staff cannot use the
	// deployment feature: there is no route for either, and the gateway refuses the owner too.
	if _, err := h.gateway.Translate(t.Context(), egress.Caller{Owner: policy.OwnerTeam, ID: "ana", Role: "live_ops"}, h2req()); err == nil {
		t.Fatal("a team caller used the deployment-key feature")
	}
}

func TestProviderFailureIsReportedAndRecorded(t *testing.T) {
	h := newHarness(t, onPolicy())
	h.provider.status = 500
	status, out := do(t, h.internal, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("x"))
	if status != 503 || errCode(out) != egress.CodeProvider {
		t.Fatalf("provider 500 = %d %v, want 503 (retryable)", status, out)
	}
	h.provider.status = 400
	if status, _ = do(t, h.internal, "POST", "/internal/ai/v1/translate", h.chatKey, translateBody("x")); status != 502 {
		t.Fatalf("provider 400 = %d, want 502", status)
	}
	if n := len(h.store.usage); n != 2 || h.store.usage[0].Outcome != "provider_error" {
		t.Fatalf("usage = %+v", h.store.usage)
	}
}

func h2req() translate.Request {
	return translate.Request{Languages: []string{"ja"}, Author: "p1", Text: "hello"}
}
