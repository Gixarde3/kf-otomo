package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
)

const (
	serversPath   = "/internal/servers"
	registerPath  = "/internal/servers/register"
	heartbeatPath = "/internal/servers/gs-alpha/heartbeat"
	endedPath     = "/internal/servers/gs-alpha/ended"

	validRegisterBody = `{"server_id":"gs-alpha","internal_addr":"10.0.0.1:27015","capacity":8}`
	validEndedBody    = `{"allocation_id":"11111111-1111-1111-1111-111111111111"}`
)

// fakeStore lets a test decide what the registry returns without a database. A nil
// function means "not called on this path", so the auth and decode tests can leave it
// empty.
type fakeStore struct {
	register    func(ctx context.Context, reg pool.Registration) error
	heartbeat   func(ctx context.Context, serverID string, playersConnected int) (*pool.Assignment, error)
	ended       func(ctx context.Context, serverID, allocationID string) error
	listServers func(ctx context.Context) ([]pool.ServerInfo, error)
	listStatus  func(ctx context.Context) ([]pool.ServerStatus, error)
	// lastRelease is the release report of the most recent heartbeat, for tests that
	// assert what the handler passed on.
	lastRelease *pool.ReleaseReport
}

func (f *fakeStore) Register(ctx context.Context, reg pool.Registration) error {
	if f.register == nil {
		return nil
	}
	return f.register(ctx, reg)
}

func (f *fakeStore) HeartbeatRelease(ctx context.Context, serverID string, playersConnected int, rel pool.ReleaseReport) (*pool.Assignment, error) {
	f.lastRelease = &rel
	if f.heartbeat == nil {
		return nil, nil
	}
	return f.heartbeat(ctx, serverID, playersConnected)
}

func (f *fakeStore) Ended(ctx context.Context, serverID, allocationID string) error {
	if f.ended == nil {
		return nil
	}
	return f.ended(ctx, serverID, allocationID)
}

func (f *fakeStore) ListServers(ctx context.Context) ([]pool.ServerInfo, error) {
	if f.listServers == nil {
		return nil, nil
	}
	return f.listServers(ctx)
}

type harness struct {
	handler http.Handler
	session string
	game    string
	proxy   string
	// metrics is set only by the allocation harness; the game-server routes have no
	// instrument to assert, so their harness leaves it nil and the nil-safe methods
	// record nothing.
	metrics *metrics.Metrics
}

func newHarness(t *testing.T, store ServerStore) *harness {
	t.Helper()

	session, game, proxy := keyText(1), keyText(101), keyText(201)
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleSession:    writeKeyFile(t, "session", session),
		servicekey.RoleGameServer: writeKeyFile(t, "game", game),
		servicekey.RoleProxy:      writeKeyFile(t, "proxy", proxy),
	})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}

	mux := http.NewServeMux()
	RegisterServerRoutes(mux, keys, store)
	return &harness{handler: mux, session: session, game: game, proxy: proxy}
}

// keyText builds a distinct, valid-length secret per seed.
func keyText(seed byte) string {
	b := make([]byte, 32)
	for i := range b {
		b[i] = seed + byte(i)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func writeKeyFile(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return path
}

func (h *harness) post(t *testing.T, path, token, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (h *harness) get(t *testing.T, path, token string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// envelope is the COM-5 error shape, decoded so a test can assert both the code and
// that the message names the field at fault.
type envelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeEnvelope(t *testing.T, body string) envelope {
	t.Helper()
	var env envelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("body is not the COM-5 envelope: %v (%s)", err, body)
	}
	if env.Error.Message == "" {
		t.Error("error envelope has no message")
	}
	return env
}

// TestRegistryRoutesRequireGameServerKey checks all three routes reject an anonymous
// caller with 401 and the Session or proxy key with 403: the caller is known but not
// allowed here.
func TestRegistryRoutesRequireGameServerKey(t *testing.T) {
	h := newHarness(t, &fakeStore{})

	for _, path := range []string{registerPath, heartbeatPath, endedPath} {
		t.Run(path+"/anonymous", func(t *testing.T) {
			status, body := h.post(t, path, "", "{}")
			if status != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (%s)", status, body)
			}
			if code := decodeEnvelope(t, body).Error.Code; code != "unauthorized" {
				t.Errorf("code = %q, want unauthorized", code)
			}
		})
		t.Run(path+"/session key", func(t *testing.T) {
			status, body := h.post(t, path, h.session, "{}")
			if status != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (%s)", status, body)
			}
			if code := decodeEnvelope(t, body).Error.Code; code != "forbidden" {
				t.Errorf("code = %q, want forbidden", code)
			}
		})
		t.Run(path+"/proxy key", func(t *testing.T) {
			status, body := h.post(t, path, h.proxy, "{}")
			if status != http.StatusForbidden {
				t.Fatalf("status = %d, want 403 (%s)", status, body)
			}
			if code := decodeEnvelope(t, body).Error.Code; code != "forbidden" {
				t.Errorf("code = %q, want forbidden", code)
			}
		})
	}
}

// TestListServersRequiresProxyKey checks the pool read's auth: the proxy's key is
// admitted, an anonymous or unknown caller is 401, and both existing roles are 403.
func TestListServersRequiresProxyKey(t *testing.T) {
	h := newHarness(t, &fakeStore{})

	cases := []struct {
		name       string
		token      string
		wantStatus int
		wantCode   string
	}{
		{"anonymous", "", http.StatusUnauthorized, "unauthorized"},
		{"unknown key", keyText(77), http.StatusUnauthorized, "unauthorized"},
		{"session key", h.session, http.StatusForbidden, "forbidden"},
		{"gameserver key", h.game, http.StatusForbidden, "forbidden"},
		{"proxy key", h.proxy, http.StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := h.get(t, serversPath, tc.token)
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", status, tc.wantStatus, body)
			}
			if tc.wantCode != "" {
				if code := decodeEnvelope(t, body).Error.Code; code != tc.wantCode {
					t.Errorf("code = %q, want %q", code, tc.wantCode)
				}
			}
		})
	}
}

// TestListServersReturnsThePool pins the wire shape: 200 with every server rendered as
// its id, address and state.
func TestListServersReturnsThePool(t *testing.T) {
	h := newHarness(t, &fakeStore{listServers: func(context.Context) ([]pool.ServerInfo, error) {
		return []pool.ServerInfo{
			{ServerID: "gs-1", InternalAddr: "gs-1:7777", State: "free"},
			{ServerID: "gs-2", InternalAddr: "gs-2:7778", State: "busy"},
		}, nil
	}})

	status, body := h.get(t, serversPath, h.proxy)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}

	var resp serverListResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, body)
	}
	want := []pool.ServerInfo{
		{ServerID: "gs-1", InternalAddr: "gs-1:7777", State: "free"},
		{ServerID: "gs-2", InternalAddr: "gs-2:7778", State: "busy"},
	}
	if !slices.Equal(resp.Servers, want) {
		t.Errorf("servers = %+v, want %+v", resp.Servers, want)
	}
}

// TestListServersEmptyPoolIsArray pins the empty case: an empty pool must be `[]`, not
// null, so a proxy iterating the list never needs a nil check.
func TestListServersEmptyPoolIsArray(t *testing.T) {
	h := newHarness(t, &fakeStore{listServers: func(context.Context) ([]pool.ServerInfo, error) {
		return nil, nil
	}})

	status, body := h.get(t, serversPath, h.proxy)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}
	if got := strings.TrimSpace(body); got != `{"servers":[]}` {
		t.Errorf("body = %q, want {\"servers\":[]}", got)
	}
}

// TestListServersStoreErrorIsInternal checks a registry failure goes through the shared
// error helper and is not leaked to the proxy.
func TestListServersStoreErrorIsInternal(t *testing.T) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := newHarness(t, &fakeStore{listServers: func(context.Context) ([]pool.ServerInfo, error) {
		return nil, errors.New("boom: postgres connection refused")
	}})

	status, body := h.get(t, serversPath, h.proxy)
	if status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (%s)", status, body)
	}
	if code := decodeEnvelope(t, body).Error.Code; code != "internal_error" {
		t.Errorf("code = %q, want internal_error", code)
	}
	if strings.Contains(body, "boom") {
		t.Errorf("response leaked the internal error: %s", body)
	}
}

func TestRegisterServerReturns204(t *testing.T) {
	var got pool.Registration
	h := newHarness(t, &fakeStore{register: func(_ context.Context, reg pool.Registration) error {
		got = reg
		return nil
	}})

	status, body := h.post(t, registerPath, h.game, validRegisterBody)
	if status != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (%s)", status, body)
	}
	if got.ServerID != "gs-alpha" || got.InternalAddr != "10.0.0.1:27015" || got.Capacity != 8 {
		t.Errorf("store got %+v, want the request body", got)
	}
	if body != "" {
		t.Errorf("204 body = %q, want empty", body)
	}
}

// TestRegisterRejectsMalformedBodies covers the decode and validation failures, all of
// which must be the same 400 invalid_request so a caller has one thing to check.
func TestRegisterRejectsMalformedBodies(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		message string // substring the message must name, "" to skip
	}{
		{"unknown field", `{"server_id":"gs-alpha","internal_addr":"10.0.0.1:27015","capacity":8,"extra":1}`, "extra"},
		{"bad json", `{"server_id":`, ""},
		{"empty body", ``, ""},
		{"oversize", `{"server_id":"` + strings.Repeat("a", maxRequestBodyBytes) + `"}`, ""},
		{"bad server id", `{"server_id":"GS","internal_addr":"10.0.0.1:27015","capacity":8}`, "server_id"},
		{"bad internal addr", `{"server_id":"gs-alpha","internal_addr":"10.0.0.1","capacity":8}`, "internal_addr"},
		{"bad capacity", `{"server_id":"gs-alpha","internal_addr":"10.0.0.1:27015","capacity":65}`, "capacity"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, &fakeStore{})
			status, body := h.post(t, registerPath, h.game, tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", status, body)
			}
			env := decodeEnvelope(t, body)
			if env.Error.Code != "invalid_request" {
				t.Errorf("code = %q, want invalid_request", env.Error.Code)
			}
			if tc.message != "" && !strings.Contains(env.Error.Message, tc.message) {
				t.Errorf("message %q does not name %q", env.Error.Message, tc.message)
			}
		})
	}
}

func TestHeartbeatRejectsBadPlayerCount(t *testing.T) {
	h := newHarness(t, &fakeStore{})

	status, body := h.post(t, heartbeatPath, h.game, `{"players_connected":1001}`)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", status, body)
	}
	env := decodeEnvelope(t, body)
	if env.Error.Code != "invalid_request" || !strings.Contains(env.Error.Message, "players_connected") {
		t.Errorf("envelope = %+v, want invalid_request naming players_connected", env)
	}
}

func TestEndedRejectsBadAllocationID(t *testing.T) {
	h := newHarness(t, &fakeStore{})

	status, body := h.post(t, endedPath, h.game, `{"allocation_id":"not-a-uuid"}`)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", status, body)
	}
	env := decodeEnvelope(t, body)
	if env.Error.Code != "invalid_request" || !strings.Contains(env.Error.Message, "allocation_id") {
		t.Errorf("envelope = %+v, want invalid_request naming allocation_id", env)
	}
}

// TestHeartbeatReturnsNullAllocation pins the shape: no allocation is an explicit JSON
// null, not an omitted key.
func TestHeartbeatReturnsNullAllocation(t *testing.T) {
	h := newHarness(t, &fakeStore{heartbeat: func(context.Context, string, int) (*pool.Assignment, error) {
		return nil, nil
	}})

	status, body := h.post(t, heartbeatPath, h.game, `{"players_connected":0}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}
	if got := strings.TrimSpace(body); got != `{"allocation":null}` {
		t.Errorf("body = %q, want {\"allocation\":null}", got)
	}
}

func TestHeartbeatReturnsAssignment(t *testing.T) {
	expires := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	allocID := "11111111-1111-1111-1111-111111111111"
	h := newHarness(t, &fakeStore{heartbeat: func(_ context.Context, serverID string, players int) (*pool.Assignment, error) {
		if serverID != "gs-alpha" {
			t.Errorf("store got server %q, want the path's gs-alpha", serverID)
		}
		if players != 2 {
			t.Errorf("store got %d players, want 2", players)
		}
		return &pool.Assignment{
			AllocationID: allocID,
			PlayerIDs:    []string{"22222222-2222-2222-2222-222222222222"},
			ExpiresAt:    expires,
		}, nil
	}})

	status, body := h.post(t, heartbeatPath, h.game, `{"players_connected":2}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}

	var resp heartbeatResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, body)
	}
	if resp.Allocation == nil {
		t.Fatalf("allocation = null, want the assignment (%s)", body)
	}
	if resp.Allocation.AllocationID != allocID {
		t.Errorf("allocation_id = %q, want %q", resp.Allocation.AllocationID, allocID)
	}
	if len(resp.Allocation.PlayerIDs) != 1 {
		t.Errorf("player_ids = %v, want one id", resp.Allocation.PlayerIDs)
	}
	if !resp.Allocation.ExpiresAt.Equal(expires) {
		t.Errorf("expires_at = %s, want %s", resp.Allocation.ExpiresAt, expires)
	}
}

// TestStoreErrorsMapToStatus drives every sentinel through the handlers and checks the
// HTTP status and code the contract names.
func TestStoreErrorsMapToStatus(t *testing.T) {
	cases := []struct {
		name       string
		store      ServerStore
		path, body string
		wantStatus int
		wantCode   string
	}{
		{
			"register not registered",
			&fakeStore{register: func(context.Context, pool.Registration) error { return pool.ErrNotRegistered }},
			registerPath, validRegisterBody, http.StatusNotFound, "not_registered",
		},
		{
			"heartbeat not registered",
			&fakeStore{heartbeat: func(context.Context, string, int) (*pool.Assignment, error) {
				return nil, pool.ErrNotRegistered
			}},
			heartbeatPath, `{"players_connected":0}`, http.StatusNotFound, "not_registered",
		},
		{
			"ended not registered",
			&fakeStore{ended: func(context.Context, string, string) error { return pool.ErrNotRegistered }},
			endedPath, validEndedBody, http.StatusNotFound, "not_registered",
		},
		{
			"ended mismatch",
			&fakeStore{ended: func(context.Context, string, string) error { return pool.ErrAllocationMismatch }},
			endedPath, validEndedBody, http.StatusConflict, "allocation_mismatch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.store)
			status, body := h.post(t, tc.path, h.game, tc.body)
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d (%s)", status, tc.wantStatus, body)
			}
			if code := decodeEnvelope(t, body).Error.Code; code != tc.wantCode {
				t.Errorf("code = %q, want %q", code, tc.wantCode)
			}
		})
	}
}

// TestStoreFailureIsInternalErrorWithoutLeak checks the catch-all: an unexpected error
// is logged, not returned, and the body carries neither the error nor its text.
func TestStoreFailureIsInternalErrorWithoutLeak(t *testing.T) {
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	h := newHarness(t, &fakeStore{register: func(context.Context, pool.Registration) error {
		return errors.New("boom: postgres connection refused")
	}})

	status, body := h.post(t, registerPath, h.game, validRegisterBody)
	if status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (%s)", status, body)
	}
	if code := decodeEnvelope(t, body).Error.Code; code != "internal_error" {
		t.Errorf("code = %q, want internal_error", code)
	}
	if strings.Contains(body, "boom") {
		t.Errorf("response leaked the internal error: %s", body)
	}
}

func (f *fakeStore) ListServerStatus(ctx context.Context) ([]pool.ServerStatus, error) {
	if f.listStatus == nil {
		return nil, nil
	}
	return f.listStatus(ctx)
}

// TestHeartbeatWithoutReleaseFieldsStillWorks is the compatibility case: a server that
// has not been updated sends only players_connected, and must get a 200 with an empty
// release report passed to the store (so the store leaves the stored values alone).
func TestHeartbeatWithoutReleaseFieldsStillWorks(t *testing.T) {
	store := &fakeStore{}
	h := newHarness(t, store)

	status, body := h.post(t, heartbeatPath, h.game, `{"players_connected":3}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}
	if store.lastRelease == nil || store.lastRelease.Present() {
		t.Errorf("release report = %+v, want none present", store.lastRelease)
	}
}

func TestHeartbeatAcceptsReleaseFields(t *testing.T) {
	store := &fakeStore{}
	h := newHarness(t, store)

	status, body := h.post(t, heartbeatPath, h.game,
		`{"players_connected":1,"build":"1.4.2-abc123","config_release":"17","docs_release_id":"42","docs_staged_release_id":""}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}
	got := store.lastRelease
	if got == nil || got.Build == nil || *got.Build != "1.4.2-abc123" ||
		got.ConfigRelease == nil || *got.ConfigRelease != "17" ||
		got.DocsReleaseID == nil || *got.DocsReleaseID != "42" ||
		got.DocsStagedReleaseID == nil || *got.DocsStagedReleaseID != "" {
		t.Errorf("release report = %+v, want build/config/docs set and staged empty", got)
	}
}

func TestHeartbeatRejectsBadReleaseFields(t *testing.T) {
	for name, body := range map[string]string{
		"too long":      `{"players_connected":0,"build":"` + strings.Repeat("a", 129) + `"}`,
		"space":         `{"players_connected":0,"config_release":"1 2"}`,
		"markup":        `{"players_connected":0,"docs_release_id":"<b>1</b>"}`,
		"control char":  `{"players_connected":0,"docs_staged_release_id":"1\n2"}`,
		"wrong type":    `{"players_connected":0,"docs_release_id":42}`,
		"unknown field": `{"players_connected":0,"docs_release":"42"}`,
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeStore{}
			h := newHarness(t, store)
			status, resp := h.post(t, heartbeatPath, h.game, body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", status, resp)
			}
			if store.lastRelease != nil {
				t.Errorf("store was called with %+v for a rejected request", store.lastRelease)
			}
		})
	}
}

// TestServerStatusListsReleaseState drives GET /internal/servers/status through the
// dashboard key, and checks an empty pool renders as an array.
func TestServerStatusListsReleaseState(t *testing.T) {
	h := newMatchHarness(t, &fakeMatchStore{})
	status, body := h.do(t, http.MethodGet, "/internal/servers/status", servicekey.RoleDashboard, "")
	if status != http.StatusOK || strings.TrimSpace(body) != `{"servers":[]}` {
		t.Fatalf("empty pool = %d %q, want 200 {\"servers\":[]}", status, body)
	}

	build, docs := "1.4.2", "42"
	at := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{listStatus: func(context.Context) ([]pool.ServerStatus, error) {
		return []pool.ServerStatus{
			{ServerID: "gs-alpha", InternalAddr: "10.0.0.1:27015", State: "free", Transport: "otomo-udp",
				Capacity: 8, LastHeartbeat: at, RegisteredAt: at, Build: &build, DocsReleaseID: &docs, ReportedAt: &at},
			{ServerID: "gs-beta", InternalAddr: "10.0.0.2:27015", State: "busy", Transport: "otomo-udp",
				Capacity: 8, PlayersConnected: 2, LastHeartbeat: at, RegisteredAt: at},
		}, nil
	}}
	dh := newDashboardHarness(t, store)
	status, body = dh.get(t, "/internal/servers/status", dh.dashboard)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", status, body)
	}
	var resp struct {
		Servers []map[string]any `json:"servers"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(resp.Servers) != 2 {
		t.Fatalf("servers = %d, want 2", len(resp.Servers))
	}
	alpha, beta := resp.Servers[0], resp.Servers[1]
	if alpha["build"] != "1.4.2" || alpha["docs_release_id"] != "42" || alpha["config_release"] != nil || alpha["reported_at"] == nil {
		t.Errorf("alpha = %v, want build/docs set, config null, reported_at set", alpha)
	}
	for _, key := range []string{"build", "config_release", "docs_release_id", "docs_staged_release_id", "reported_at"} {
		if v, ok := beta[key]; !ok || v != nil {
			t.Errorf("beta[%s] = %v (present %v), want an explicit null for a server that never reported", key, v, ok)
		}
	}
}

// dashboardHarness is the registry harness plus a dashboard key, which the registry-only harness
// does not carry.
type dashboardHarness struct {
	*harness
	dashboard string
}

func newDashboardHarness(t *testing.T, store ServerStore) *dashboardHarness {
	t.Helper()
	session, game, proxy, dash := keyText(1), keyText(101), keyText(201), keyText(51)
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleSession:    writeKeyFile(t, "session", session),
		servicekey.RoleGameServer: writeKeyFile(t, "game", game),
		servicekey.RoleProxy:      writeKeyFile(t, "proxy", proxy),
		servicekey.RoleDashboard:  writeKeyFile(t, "dashboard", dash),
	})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	mux := http.NewServeMux()
	RegisterServerRoutes(mux, keys, store)
	return &dashboardHarness{harness: &harness{handler: mux, session: session, game: game, proxy: proxy}, dashboard: dash}
}

func TestServerStatusRefusesOtherRoles(t *testing.T) {
	dh := newDashboardHarness(t, &fakeStore{})
	for name, token := range map[string]string{"proxy": dh.proxy, "game": dh.game, "session": dh.session} {
		if status, body := dh.get(t, "/internal/servers/status", token); status != http.StatusForbidden {
			t.Errorf("%s key = %d, want 403 (%s)", name, status, body)
		}
	}
	if status, _ := dh.get(t, "/internal/servers/status", ""); status != http.StatusUnauthorized {
		t.Errorf("no key = %d, want 401", status)
	}
	// And the dashboard key cannot read the proxy's list or heartbeat.
	if status, _ := dh.get(t, "/internal/servers", dh.dashboard); status != http.StatusForbidden {
		t.Errorf("dashboard key on /internal/servers = %d, want 403", status)
	}
	if status, _ := dh.post(t, heartbeatPath, dh.dashboard, `{"players_connected":0}`); status != http.StatusForbidden {
		t.Errorf("dashboard key on heartbeat = %d, want 403", status)
	}
}
