package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/api"
	"github.com/otomo-live/otomo/services/telemetry/internal/auth"
	"github.com/otomo-live/otomo/services/telemetry/internal/config"
	"github.com/otomo-live/otomo/services/telemetry/internal/limiter"
	"github.com/otomo-live/otomo/services/telemetry/internal/logstore"
	"github.com/otomo-live/otomo/services/telemetry/internal/metrics"
	"github.com/otomo-live/otomo/services/telemetry/internal/schema"
	"github.com/otomo-live/otomo/services/telemetry/internal/store"
	"github.com/otomo-live/otomo/services/telemetry/internal/version"
)

const (
	playerIssuer   = "https://auth.otomo.internal"
	playerAudience = "otomo:player"
	staffIssuer    = "https://admin-auth.otomo.internal"
	staffAudience  = "otomo:staff"
	playerID       = "018f4a3e-1c2d-7abc-8def-0123456789ab"
	sessionID      = "6f1c0c3e-8f0a-4a3a-9d54-0c1d2e3f4a5b"
	kid            = "test-key"
)

// fakeStore records what the handlers hand it and returns canned answers.
type fakeStore struct {
	mu        sync.Mutex
	batches   []store.BatchWrite
	crashes   []store.CrashWrite
	filters   []store.GroupFilter
	resolved  []string
	err       error
	orphans   int
	logStored bool
	detail    store.GroupDetail
	logged    []uuid.UUID // events whose log is stored, oldest first
}

func (f *fakeStore) WriteBatch(_ context.Context, w store.BatchWrite) (store.BatchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return store.BatchResult{}, f.err
	}
	f.batches = append(f.batches, w)
	return store.BatchResult{Orphans: f.orphans}, nil
}

func (f *fakeStore) WriteCrash(_ context.Context, w store.CrashWrite) (store.CrashResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return store.CrashResult{}, f.err
	}
	f.crashes = append(f.crashes, w)
	if w.LogStored {
		f.logged = append(f.logged, w.EventID)
	}
	return store.CrashResult{GroupID: uuid.New(), NewGroup: true}, nil
}

func (f *fakeStore) OldestLogEvents(_ context.Context, _ string, n int) ([]uuid.UUID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n > len(f.logged) {
		n = len(f.logged)
	}
	return append([]uuid.UUID(nil), f.logged[:n]...), nil
}

func (f *fakeStore) MarkLogsRemoved(_ context.Context, ids []uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	gone := map[uuid.UUID]bool{}
	for _, id := range ids {
		gone[id] = true
	}
	kept := f.logged[:0]
	for _, id := range f.logged {
		if !gone[id] {
			kept = append(kept, id)
		}
	}
	f.logged = kept
	return nil
}

func (f *fakeStore) ListGroups(_ context.Context, fl store.GroupFilter) ([]store.Group, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filters = append(f.filters, fl)
	return []store.Group{{ID: uuid.New().String(), Title: "<script>alert(1)</script>", TextEncoding: "plain"}}, 1, nil
}

func (f *fakeStore) GetGroup(context.Context, uuid.UUID) (store.GroupDetail, error) {
	return f.detail, nil
}
func (f *fakeStore) LogOf(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	return f.logStored, nil
}
func (f *fakeStore) Resolve(_ context.Context, _ uuid.UUID, fixedIn, actor string) (store.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolved = append(f.resolved, "resolve:"+fixedIn+":"+actor)
	return store.Group{Status: "resolved"}, nil
}
func (f *fakeStore) Ignore(context.Context, uuid.UUID, string) (store.Group, error) {
	return store.Group{Status: "ignored"}, nil
}
func (f *fakeStore) Reopen(context.Context, uuid.UUID, string) (store.Group, error) {
	return store.Group{}, store.ErrNotFound
}
func (f *fakeStore) SessionOverview(context.Context, int) ([]store.SessionDay, error) {
	return []store.SessionDay{}, nil
}
func (f *fakeStore) EventOverview(context.Context, int) ([]store.EventDay, error) {
	return []store.EventDay{}, nil
}

type failingLimiter struct{}

func (failingLimiter) Allow(context.Context, limiter.Scope, string, int) (limiter.Verdict, error) {
	return limiter.Verdict{}, limiter.ErrUnavailable
}

type rig struct {
	t      *testing.T
	h      http.Handler
	fake   *fakeStore
	logs   *logstore.Store
	priv   ed25519.PrivateKey
	logBuf *bytes.Buffer
	hmac   []byte
}

type rigOpts struct {
	limit   map[limiter.Scope]limiter.Limit
	limiter limiter.Limiter
	schema  string
	logMax  int64
	store   api.Store // nil: the fake
	limits  *api.Limits
	version *version.Policy
}

func newRig(t *testing.T, o rigOpts) *rig {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(nil)
	dir := t.TempDir()
	jwks := filepath.Join(dir, "jwks.json")
	raw, _ := json.Marshal(map[string]any{"keys": []map[string]any{{
		"kty": "OKP", "crv": "Ed25519", "kid": kid, "x": base64.RawURLEncoding.EncodeToString(pub), "use": "sig", "alg": "EdDSA",
	}}})
	if err := os.WriteFile(jwks, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	// One key set serves both domains in this test; issuer and audience are what separate them,
	// which is the property under test.
	pv := auth.NewPlayerFileVerifier(jwks, playerIssuer, playerAudience, 30*time.Second)
	sv := auth.NewStaffFileVerifier(jwks, staffIssuer, staffAudience, 30*time.Second)
	pv.Start(t.Context())
	sv.Start(t.Context())

	generous := map[limiter.Scope]limiter.Limit{
		limiter.ScopeBatch:       {RatePerMin: 100, DailyQuota: 100000},
		limiter.ScopeEvents:      {RatePerMin: 1 << 30, DailyQuota: 100000},
		limiter.ScopeCrash:       {RatePerMin: 100, DailyQuota: 1000},
		limiter.ScopeCrashGlobal: {RatePerMin: 100000, DailyQuota: 1000000},
	}
	if o.limit == nil {
		o.limit = generous
	}
	for scope, l := range generous { // a test that tunes one scope need not name them all
		if _, ok := o.limit[scope]; !ok {
			o.limit[scope] = l
		}
	}
	var lim limiter.Limiter = limiter.NewMemory(o.limit, nil)
	if o.limiter != nil {
		lim = o.limiter
	}
	if o.logMax == 0 {
		o.logMax = 1 << 20
	}
	logs, err := logstore.New(filepath.Join(dir, "vol"), o.logMax)
	if err != nil {
		t.Fatal(err)
	}
	sch := schema.Empty()
	if o.schema != "" {
		if sch, err = schema.Parse([]byte(o.schema)); err != nil {
			t.Fatal(err)
		}
	}
	fake := &fakeStore{}
	var st api.Store = fake
	if o.store != nil {
		st = o.store
	}
	buf := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(buf, nil))
	key := []byte(strings.Repeat("k", 32))
	m := metrics.New(o.logMax)
	lims := api.Limits{BatchMaxBytes: 4096, BatchMaxEvents: 50, CrashReportMax: 2048, CrashLogMax: 4096, CrashBodyMax: 4096 + 2048 + 4096, GroupEventCap: 50, RegressionMinPlayers: 1}
	if o.limits != nil {
		lims = *o.limits
	}
	handlers := api.Handlers(api.Deps{
		Store: st, Limiter: lim, Versions: o.version, Logs: logs, Schema: sch, HMACKey: key, Metrics: m, Logger: logger,
		Limits: lims,
	})
	cfg := config.Config{ShutdownTimeout: time.Second}
	srv := New(cfg, Deps{Handlers: handlers, Verifier: pv, StaffVerifier: sv, Version: "test", Logger: logger})
	h, err := srv.Handler()
	if err != nil {
		t.Fatal(err)
	}
	return &rig{t: t, h: h, fake: fake, logs: logs, priv: priv, logBuf: buf, hmac: key}
}

func (g *rig) token(issuer, audience, subject string, roles ...string) string {
	g.t.Helper()
	claims := jwt.MapClaims{
		"iss": issuer, "aud": []string{audience}, "sub": subject,
		"iat": time.Now().Add(-time.Minute).Unix(), "nbf": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	if len(roles) > 0 {
		claims["roles"] = roles
		claims["name"] = "Dana Staff"
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = kid
	s, err := tok.SignedString(g.priv)
	if err != nil {
		g.t.Fatal(err)
	}
	return s
}

func (g *rig) player() string { return g.token(playerIssuer, playerAudience, playerID) }

// playerN is a token for a different player each n.
func (g *rig) playerN(n int) string {
	return g.token(playerIssuer, playerAudience, fmt.Sprintf("018f4a3e-1c2d-7abc-8def-%012d", n))
}
func (g *rig) staff(role string) string {
	return g.token(staffIssuer, staffAudience, "staff-1", role)
}

func (g *rig) do(method, path, token, contentType string, body io.Reader, hdr map[string]string) *httptest.ResponseRecorder {
	g.t.Helper()
	req := httptest.NewRequest(method, path, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	return w
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var e struct {
		Error struct{ Code string }
	}
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	return e.Error.Code
}

// --- the route table -----------------------------------------------------------------------------

func TestEveryRouteHasAHandlerAndEveryHandlerARoute(t *testing.T) {
	newRig(t, rigOpts{}) // New fails when either side has an entry the other lacks
	seen := map[string]bool{}
	for _, rt := range api.Routes() {
		if seen[rt.Pattern()] {
			t.Errorf("%s is registered twice", rt.Pattern())
		}
		seen[rt.Pattern()] = true
		if rt.Class == "" {
			t.Errorf("%s has no route class", rt.Pattern())
		}
		if rt.Group == api.GroupStaff && rt.MinRole == auth.RoleNone {
			t.Errorf("%s is a staff route with no minimum role", rt.Pattern())
		}
	}
}

func TestEveryRouteRefusesAnAnonymousCaller(t *testing.T) {
	g := newRig(t, rigOpts{})
	for _, rt := range api.Routes() {
		path := strings.NewReplacer("{id}", sessionID, "{event_id}", sessionID).Replace(rt.Path)
		w := g.do(rt.Method, path, "", "", nil, nil)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: anonymous got %d, want 401", rt.Pattern(), w.Code)
		}
	}
}

func TestTheTwoIdentityDomainsAreSeparate(t *testing.T) {
	g := newRig(t, rigOpts{})
	// A staff token on a player route, and a player token on a staff route: both signed by the same
	// key, so only issuer and audience can refuse them.
	if w := g.do("POST", "/api/player/telemetry/batch", g.staff("admin"), "application/json", strings.NewReader("{}"), nil); w.Code != 401 {
		t.Errorf("staff token on a player route: %d", w.Code)
	}
	if w := g.do("GET", "/api/admin/telemetry/crashes", g.player(), "", nil, nil); w.Code != 401 {
		t.Errorf("player token on a staff route: %d", w.Code)
	}
	// A player token carrying a forged roles claim is still a player token.
	forged := g.token(playerIssuer, playerAudience, playerID, "admin")
	if w := g.do("POST", "/api/admin/telemetry/crashes/"+sessionID+"/resolve", forged, "", nil, nil); w.Code != 401 {
		t.Errorf("player token with roles: %d", w.Code)
	}
}

func TestStaffRolesGateTriage(t *testing.T) {
	g := newRig(t, rigOpts{})
	path := "/api/admin/telemetry/crashes/" + sessionID
	if w := g.do("GET", "/api/admin/telemetry/crashes", g.staff("viewer"), "", nil, nil); w.Code != 200 {
		t.Errorf("viewer list: %d", w.Code)
	}
	for _, action := range []string{"resolve", "ignore", "reopen"} {
		if w := g.do("POST", path+"/"+action, g.staff("viewer"), "", nil, nil); w.Code != 403 || errCode(t, w) != "insufficient_role" {
			t.Errorf("viewer %s: %d %s", action, w.Code, errCode(t, w))
		}
	}
	if w := g.do("POST", path+"/resolve", g.staff("live_ops"), "", strings.NewReader(`{"fixed_in":"1.4.3"}`), nil); w.Code != 200 {
		t.Errorf("live_ops resolve: %d %s", w.Code, w.Body)
	}
	if len(g.fake.resolved) != 1 || g.fake.resolved[0] != "resolve:1.4.3:Dana Staff" {
		t.Errorf("resolved %v: the actor must be the staff member's name", g.fake.resolved)
	}
	if w := g.do("POST", path+"/reopen", g.staff("admin"), "", nil, nil); w.Code != 404 {
		t.Errorf("a missing group: %d", w.Code)
	}
}

// A service-account token (admin-auth's `sa` claim) is refused on every staff route, reads included,
// whatever its role: crash reports and logs are text from players' machines.
func TestServiceAccountTokensAreRefused(t *testing.T) {
	g := newRig(t, rigOpts{})
	sa := func(role string) string {
		g.t.Helper()
		claims := jwt.MapClaims{
			"iss": staffIssuer, "aud": []string{staffAudience}, "sub": "staff-sa", "roles": []string{role},
			"sa": "sa-1", "scp": map[string]any{"ch": []string{"dev"}},
			"iat": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
		tok.Header["kid"] = kid
		s, err := tok.SignedString(g.priv)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/admin/telemetry/crashes"},
		{"GET", "/api/admin/telemetry/overview"},
		{"POST", "/api/admin/telemetry/crashes/" + sessionID + "/resolve"},
	} {
		if w := g.do(c.method, c.path, sa("admin"), "", nil, nil); w.Code != 403 || errCode(t, w) != "scope_denied" {
			t.Errorf("service account %s %s: %d %s", c.method, c.path, w.Code, errCode(t, w))
		}
	}
	if len(g.fake.resolved) != 0 {
		t.Errorf("a refused triage reached the store: %v", g.fake.resolved)
	}
}

// --- batch ----------------------------------------------------------------------------------------

const batchBody = `{"v":1,"session_id":"` + sessionID + `","events":[
 {"kind":"session_start","client_version":"1.4.2","os":"Windows 11","gpu":"NVIDIA GeForce RTX 3060"},
 {"kind":"event","name":"level_complete","props":{"mode":"ranked"}},
 {"kind":"event","name":"unlisted"}]}`

const eventSchema = `{"events":{"level_complete":{"props":{"mode":{"type":"enum","values":["casual","ranked"]}}}}}`

func TestBatchAccepted(t *testing.T) {
	g := newRig(t, rigOpts{schema: eventSchema})
	w := g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(batchBody), nil)
	if w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var out map[string]int
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if out["accepted"] != 2 || out["dropped"] != 1 {
		t.Errorf("got %v", out)
	}
	if len(g.fake.batches) != 1 {
		t.Fatalf("%d batches stored", len(g.fake.batches))
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("nosniff missing")
	}
}

func TestThePlayerIsStoredOnlyAsAnHMAC(t *testing.T) {
	g := newRig(t, rigOpts{schema: eventSchema})
	g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(batchBody), nil)
	stored := g.fake.batches[0].PlayerHMAC
	if stored == playerID || strings.Contains(stored, "018f4a3e") {
		t.Fatalf("the player id was stored: %s", stored)
	}
	if want := api.PlayerHMAC(g.hmac, uuid.MustParse(playerID)); stored != want || len(stored) != 32 {
		t.Errorf("stored %q, want %q", stored, want)
	}
	if other := api.PlayerHMAC([]byte(strings.Repeat("z", 32)), uuid.MustParse(playerID)); other == stored {
		t.Error("the HMAC does not depend on the key")
	}
}

func TestBatchRefusals(t *testing.T) {
	g := newRig(t, rigOpts{})
	post := func(ct string, body io.Reader, hdr map[string]string) *httptest.ResponseRecorder {
		return g.do("POST", "/api/player/telemetry/batch", g.player(), ct, body, hdr)
	}
	if w := post("text/plain", strings.NewReader("{}"), nil); w.Code != 415 {
		t.Errorf("text/plain: %d", w.Code)
	}
	if w := post("", strings.NewReader("{}"), nil); w.Code != 415 {
		t.Errorf("no content type: %d", w.Code)
	}
	if w := post("application/json", strings.NewReader("{}"), map[string]string{"Content-Encoding": "gzip"}); w.Code != 415 || errCode(t, w) != "unsupported_encoding" {
		t.Errorf("gzip: %d %s", w.Code, errCode(t, w))
	}
	if w := post("application/json", strings.NewReader("{"), nil); w.Code != 400 {
		t.Errorf("malformed: %d", w.Code)
	}
	big := `{"v":1,"session_id":"` + sessionID + `","events":[],"pad":"` + strings.Repeat("x", 5000) + `"}`
	if w := post("application/json", strings.NewReader(big), nil); w.Code != 413 {
		t.Errorf("oversize with a content length: %d", w.Code)
	}
	// No Content-Length (chunked): the cap is enforced while reading, not trusted from a header.
	req := httptest.NewRequest("POST", "/api/player/telemetry/batch", io.NopCloser(strings.NewReader(big)))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+g.player())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	g.h.ServeHTTP(w, req)
	if w.Code != 413 {
		t.Errorf("oversize chunked: %d", w.Code)
	}
	if len(g.fake.batches) != 0 {
		t.Error("a refused batch reached the store")
	}
}

func TestBatchRateLimitAndQuota(t *testing.T) {
	g := newRig(t, rigOpts{limit: map[limiter.Scope]limiter.Limit{
		limiter.ScopeBatch: {RatePerMin: 2, DailyQuota: 100}, limiter.ScopeEvents: {RatePerMin: 1 << 30, DailyQuota: 5},
		limiter.ScopeCrash: {RatePerMin: 1, DailyQuota: 1},
	}})
	one := `{"v":1,"session_id":"` + sessionID + `","events":[{"kind":"session_end","length_s":1}]}`
	post := func() *httptest.ResponseRecorder {
		return g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(one), nil)
	}
	post()
	post()
	w := post()
	if w.Code != 429 || errCode(t, w) != "rate_limited" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("third request: %d %s retry-after %q", w.Code, errCode(t, w), w.Header().Get("Retry-After"))
	}
	if len(g.fake.batches) != 2 {
		t.Errorf("%d stored", len(g.fake.batches))
	}
}

func TestBatchFailsClosedWhenValkeyIsDown(t *testing.T) {
	g := newRig(t, rigOpts{limiter: failingLimiter{}})
	w := g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(batchBody), nil)
	if w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("%d retry-after %q", w.Code, w.Header().Get("Retry-After"))
	}
	if len(g.fake.batches) != 0 {
		t.Error("a batch was stored with no rate limit in force")
	}
}

func TestBatchStoreFailureIsA503WithRetryAfter(t *testing.T) {
	g := newRig(t, rigOpts{})
	g.fake.err = errors.New("connection refused")
	w := g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(batchBody), nil)
	if w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("%d", w.Code)
	}
	if strings.Contains(w.Body.String(), "connection refused") {
		t.Error("an internal error message reached the client")
	}
}

func TestOrphanedSessionEndsAreReportedAsDropped(t *testing.T) {
	g := newRig(t, rigOpts{})
	g.fake.orphans = 1
	body := `{"v":1,"session_id":"` + sessionID + `","events":[{"kind":"session_end","length_s":5}]}`
	w := g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(body), nil)
	var out map[string]int
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code != 202 || out["accepted"] != 0 || out["dropped"] != 1 {
		t.Errorf("%d %v", w.Code, out)
	}
}

// --- crash ------------------------------------------------------------------------------------------

func crashReport() string {
	return `{"v":1,"kind":"exception","type":"System.NullReferenceException",` +
		`"message":"failed for bob@example.com at C:\\Users\\bob\\x; '); DROP TABLE crash_group;--",` +
		`"frames":["Game.Foo.Bar() in C:\\Users\\bob\\Foo.cs:line 42","Game.Baz.Qux()"],` +
		`"client_version":"1.4.2","os":"Windows 11","gpu":"NVIDIA GeForce RTX 3060","breadcrumbs":["opened /home/bob/save"]}`
}

func multipartBody(t *testing.T, parts [][2]string) (io.Reader, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range parts {
		w, err := mw.CreateFormField(p[0])
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, p[1])
	}
	_ = mw.Close()
	return &buf, mw.FormDataContentType()
}

func TestCrashStoredScrubbedAndGrouped(t *testing.T) {
	g := newRig(t, rigOpts{})
	logText := "start\nuser bob@example.com opened C:\\Users\\bob\\save.dat\nconnected to 203.0.113.50\n\x1b[31mred\x1b[0m\n"
	sum := fmt.Sprintf("%x", sha256sum(logText))
	body, ct := multipartBody(t, [][2]string{{"report", crashReport()}, {"sha256", sum}, {"log", logText}})
	// The client's address is on the request. Nothing may carry it into storage or the logs.
	w := g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, map[string]string{"X-Forwarded-For": "198.51.100.77", "X-Real-IP": "198.51.100.77"})
	if w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(g.fake.crashes) != 1 {
		t.Fatalf("%d crashes stored", len(g.fake.crashes))
	}
	c := g.fake.crashes[0]
	if len(c.Fingerprint) != 64 || len(c.Frames) == 0 {
		t.Errorf("fingerprint %q frames %v", c.Fingerprint, c.Frames)
	}
	if !c.LogStored || c.LogBytes == 0 {
		t.Fatal("the log was not stored")
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["stored_log"] != true || resp["id"] != c.EventID.String() {
		t.Errorf("response %v", resp)
	}

	f, _, err := g.logs.Open(c.EventID)
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := io.ReadAll(f)
	f.Close()

	everything := string(stored) + string(c.ReportJSON) + g.logBuf.String() + fmt.Sprintf("%+v", c)
	for _, leak := range []string{"bob", "example.com", "203.0.113.50", "198.51.100.77", "\x1b", playerID} {
		if strings.Contains(everything, leak) {
			t.Errorf("%q reached storage or the logs", leak)
		}
	}
	if !strings.Contains(string(stored), "start\n") || !strings.Contains(string(stored), "red") {
		t.Errorf("the log was mangled: %q", stored)
	}
	if !strings.Contains(string(c.ReportJSON), "DROP TABLE crash_group") {
		t.Error("hostile text must be stored as text, verbatim apart from scrubbing")
	}
}

func sha256sum(s string) [32]byte { return sha256.Sum256([]byte(s)) }

func TestCrashRefusals(t *testing.T) {
	g := newRig(t, rigOpts{})
	post := func(parts [][2]string) *httptest.ResponseRecorder {
		body, ct := multipartBody(t, parts)
		return g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, nil)
	}
	if w := post([][2]string{{"report", crashReport()}, {"sha256", strings.Repeat("0", 64)}, {"log", "x"}}); w.Code != 400 || errCode(t, w) != "digest_mismatch" {
		t.Errorf("digest: %d %s", w.Code, errCode(t, w))
	}
	if w := post([][2]string{{"log", "x"}}); w.Code != 400 || errCode(t, w) != "report_required" {
		t.Errorf("no report: %d %s", w.Code, errCode(t, w))
	}
	if w := post([][2]string{{"report", crashReport()}, {"log", strings.Repeat("x", 4097)}}); w.Code != 413 {
		t.Errorf("log over its cap: %d", w.Code)
	}
	if w := post([][2]string{{"report", strings.Repeat("x", 2049)}}); w.Code != 413 {
		t.Errorf("report over its cap: %d", w.Code)
	}
	if w := post([][2]string{{"report", `{"v":1,"kind":"panic","type":"t","client_version":"1"}`}}); w.Code != 400 || errCode(t, w) != "invalid_kind" {
		t.Errorf("bad kind: %d %s", w.Code, errCode(t, w))
	}
	if w := post([][2]string{{"report", crashReport()}, {"surprise", "x"}}); w.Code != 400 {
		t.Errorf("unknown part: %d", w.Code)
	}
	if w := g.do("POST", "/api/player/telemetry/crash", g.player(), "application/json", strings.NewReader(crashReport()), nil); w.Code != 415 {
		t.Errorf("json body: %d", w.Code)
	}
	body, ct := multipartBody(t, [][2]string{{"report", crashReport()}})
	if w := g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, map[string]string{"Content-Encoding": "gzip"}); w.Code != 415 {
		t.Errorf("gzip: %d", w.Code)
	}
	if len(g.fake.crashes) != 0 {
		t.Errorf("%d refused crashes reached the store", len(g.fake.crashes))
	}
	if files, _ := g.logs.Walk(); len(files) != 0 {
		t.Errorf("%d log files left behind by refused uploads", len(files))
	}
}

func TestCrashDailyQuota(t *testing.T) {
	g := newRig(t, rigOpts{limit: map[limiter.Scope]limiter.Limit{
		limiter.ScopeBatch: {RatePerMin: 100, DailyQuota: 100}, limiter.ScopeCrash: {RatePerMin: 100, DailyQuota: 2},
	}})
	var last *httptest.ResponseRecorder
	for i := 0; i < 3; i++ {
		body, ct := multipartBody(t, [][2]string{{"report", crashReport()}})
		last = g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, nil)
	}
	if last.Code != 429 || errCode(t, last) != "quota_exceeded" || last.Header().Get("Retry-After") == "" {
		t.Fatalf("third report: %d %s", last.Code, errCode(t, last))
	}
}

func TestCrashLogIsDroppedNotTheReportWhenTheVolumeIsFull(t *testing.T) {
	g := newRig(t, rigOpts{logMax: 10})
	body, ct := multipartBody(t, [][2]string{{"report", crashReport()}, {"log", strings.Repeat("a", 100)}})
	w := g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, nil)
	if w.Code != 202 || len(g.fake.crashes) != 1 || g.fake.crashes[0].LogStored {
		t.Fatalf("%d, crashes %d", w.Code, len(g.fake.crashes))
	}
}

func TestCrashStoreFailureRemovesTheLogFile(t *testing.T) {
	g := newRig(t, rigOpts{})
	g.fake.err = errors.New("db down")
	body, ct := multipartBody(t, [][2]string{{"report", crashReport()}, {"log", "some log"}})
	w := g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, nil)
	if w.Code != 503 {
		t.Fatalf("%d", w.Code)
	}
	if files, _ := g.logs.Walk(); len(files) != 0 {
		t.Errorf("%d orphan log files after a failed write", len(files))
	}
}

// --- staff reads --------------------------------------------------------------------------------------

func TestListParametersAreValidatedAgainstFixedSets(t *testing.T) {
	g := newRig(t, rigOpts{})
	list := func(q string) *httptest.ResponseRecorder {
		return g.do("GET", "/api/admin/telemetry/crashes?"+q, g.staff("viewer"), "", nil, nil)
	}
	for _, q := range []string{
		"status=bogus", "status=open'--", "sort=count%3BDROP+TABLE+crash_group", "sort=g.count", "order=sideways",
		"limit=0", "limit=201", "limit=abc", "offset=-1", "offset=100001", "version=1.0'+OR+'1'='1", "version=" + strings.Repeat("1", 40),
	} {
		if w := list(q); w.Code != 400 {
			t.Errorf("%s: got %d, want 400", q, w.Code)
		}
	}
	if len(g.fake.filters) != 0 {
		t.Error("a refused query reached the store")
	}
	if w := list("status=regressed&sort=count&order=asc&limit=20&offset=40&version=1.4.2"); w.Code != 200 {
		t.Fatalf("a valid query: %d %s", w.Code, w.Body)
	}
	f := g.fake.filters[0]
	if f.Status != "regressed" || f.Sort != "count" || f.Desc || f.Limit != 20 || f.Offset != 40 || f.Version != "1.4.2" {
		t.Errorf("filter %+v", f)
	}
}

func TestClientTextIsMarkedPlainAndNotSniffable(t *testing.T) {
	g := newRig(t, rigOpts{})
	w := g.do("GET", "/api/admin/telemetry/crashes", g.staff("viewer"), "", nil, nil)
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type %q", ct)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "no-store" {
		t.Error("response headers are not hardened")
	}
	var out struct {
		Groups []struct {
			Title        string `json:"title"`
			TextEncoding string `json:"text_encoding"`
		}
		TextEncoding string `json:"text_encoding"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if out.TextEncoding != "plain" || out.Groups[0].TextEncoding != "plain" || out.Groups[0].Title != "<script>alert(1)</script>" {
		t.Errorf("%+v", out)
	}
}

func TestLogDownloadIsAPlainTextAttachment(t *testing.T) {
	g := newRig(t, rigOpts{})
	eid := uuid.New()
	_ = g.logs.Put(eid, []byte("<html><script>alert(1)</script></html>"))
	g.fake.logStored = true
	w := g.do("GET", "/api/admin/telemetry/crashes/"+sessionID+"/events/"+eid.String()+"/log", g.staff("viewer"), "", nil, nil)
	if w.Code != 200 {
		t.Fatalf("%d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("content type %q", ct)
	}
	if cd := w.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment;") || strings.Contains(cd, "..") {
		t.Errorf("disposition %q", cd)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("nosniff missing")
	}
	g.fake.logStored = false
	if w := g.do("GET", "/api/admin/telemetry/crashes/"+sessionID+"/events/"+eid.String()+"/log", g.staff("viewer"), "", nil, nil); w.Code != 404 {
		t.Errorf("an event without a log: %d", w.Code)
	}
	for _, bad := range []string{"../../etc/passwd", "..%2f..%2fetc%2fpasswd", "not-a-uuid", eid.String() + "x"} {
		if w := g.do("GET", "/api/admin/telemetry/crashes/"+sessionID+"/events/"+bad+"/log", g.staff("viewer"), "", nil, nil); w.Code != 400 && w.Code != 404 && w.Code != 307 { // 307: the mux cleans a dot-dot path and redirects
			t.Errorf("event id %q: %d", bad, w.Code)
		}
	}
}

func TestResolveBodyIsStrict(t *testing.T) {
	g := newRig(t, rigOpts{})
	path := "/api/admin/telemetry/crashes/" + sessionID + "/resolve"
	for name, body := range map[string]string{
		"unknown field": `{"fixed_in":"1.0","oops":1}`, "bad version": `{"fixed_in":"1.0'; DROP"}`,
		"two objects": `{"fixed_in":"1.0"}{}`, "not an object": `[1]`,
	} {
		if w := g.do("POST", path, g.staff("live_ops"), "", strings.NewReader(body), nil); w.Code != 400 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := g.do("POST", path, g.staff("live_ops"), "", strings.NewReader(strings.Repeat(" ", 5000)+"{}"), nil); w.Code != 413 {
		t.Errorf("oversize: %d", w.Code)
	}
	if w := g.do("POST", path, g.staff("live_ops"), "", nil, nil); w.Code != 200 {
		t.Errorf("empty body means 'as of the last version seen': %d", w.Code)
	}
	if w := g.do("POST", "/api/admin/telemetry/crashes/not-a-uuid/resolve", g.staff("live_ops"), "", nil, nil); w.Code != 400 {
		t.Errorf("bad id: %d", w.Code)
	}
	if len(g.fake.resolved) != 1 {
		t.Errorf("%d resolves reached the store, want 1", len(g.fake.resolved))
	}
}

func TestUnknownPathsAre404InTheEnvelope(t *testing.T) {
	g := newRig(t, rigOpts{})
	w := g.do("GET", "/nope", "", "", nil, nil)
	if w.Code != 404 || errCode(t, w) != "not_found" {
		t.Errorf("%d %s", w.Code, errCode(t, w))
	}
	if w.Header().Get("X-Request-Id") == "" {
		t.Error("no request id")
	}
}

func TestAccessLogHoldsNoClientAddressNoQueryNoBody(t *testing.T) {
	g := newRig(t, rigOpts{})
	g.do("GET", "/api/admin/telemetry/crashes?version=1.4.2", g.staff("viewer"), "", nil, map[string]string{"X-Forwarded-For": "198.51.100.77"})
	g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(batchBody), map[string]string{"X-Forwarded-For": "198.51.100.77"})
	logged := g.logBuf.String()
	for _, leak := range []string{"198.51.100.77", "version=1.4.2", "RemoteAddr", "192.0.2.1", "Bearer", "session_start", playerID} {
		if strings.Contains(logged, leak) {
			t.Errorf("%q is in the access log:\n%s", leak, logged)
		}
	}
	if !strings.Contains(logged, "http_request") {
		t.Error("no access log line")
	}
}

// Only so many crash uploads are read and scrubbed at once; the rest are told to come back. This is what
// keeps the service inside its memory ceiling when a crowd of clients crashes together.
func TestCrashUploadsAreConcurrencyLimited(t *testing.T) {
	g := newRig(t, rigOpts{limits: &api.Limits{BatchMaxBytes: 4096, BatchMaxEvents: 50, CrashReportMax: 2048, CrashLogMax: 4096,
		CrashBodyMax: 10240, GroupEventCap: 50, MaxConcurrentUploads: 1}})
	// The first upload never finishes sending its body, so it holds the only slot.
	pr, pw := io.Pipe()
	req := httptest.NewRequest("POST", "/api/player/telemetry/crash", pr)
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+g.player())
	req.Header.Set("Content-Type", "multipart/form-data; boundary=xyz")
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	_, _ = io.WriteString(pw, "--xyz\r\nContent-Disposition: form-data; name=\"report\"\r\n\r\n{")

	deadline := time.Now().Add(5 * time.Second)
	var w *httptest.ResponseRecorder
	for time.Now().Before(deadline) {
		body, ct := multipartBody(t, [][2]string{{"report", crashReport()}})
		if w = g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, nil); w.Code == 503 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if w.Code != 503 || errCode(t, w) != "busy" || w.Header().Get("Retry-After") == "" {
		t.Fatalf("a second upload while the slot is held: %d %s", w.Code, errCode(t, w))
	}
	if len(g.fake.crashes) != 0 {
		t.Error("a refused upload reached the store")
	}
	_ = pw.CloseWithError(io.ErrUnexpectedEOF) // the held upload fails and frees its slot
	<-done
	body, ct := multipartBody(t, [][2]string{{"report", crashReport()}})
	if w := g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, nil); w.Code != 202 {
		t.Errorf("after the slot was freed: %d", w.Code)
	}
}
