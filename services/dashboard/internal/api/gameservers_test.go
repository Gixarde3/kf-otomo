package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/dashboard/internal/auth"
	"github.com/otomo-live/otomo/services/dashboard/internal/gamesrc"
)

type fakeGameServers struct {
	servers []gamesrc.Server
	err     error
}

func (f fakeGameServers) Servers(context.Context) ([]gamesrc.Server, error) { return f.servers, f.err }

type fakeHead struct {
	// gotChannel and gotToken record the last call.
	gotChannel *string
	gotToken   *string
	id         string
	found      bool
	err        error
}

func (f fakeHead) Head(_ context.Context, channel, token string) (string, bool, error) {
	if f.gotChannel != nil {
		*f.gotChannel, *f.gotToken = channel, token
	}
	return f.id, f.found, f.err
}

func sp(s string) *string { return &s }

func gameServersRoute() Route {
	return Route{Method: http.MethodGet, Path: gameServersPath, MinRole: 0}
}

func TestClassifyRelease(t *testing.T) {
	for _, tc := range []struct {
		name, docs, staged, head, want string
	}{
		{"reports head, nothing staged", "42", "", "42", ReleaseCurrent},
		{"reports an older release", "41", "", "42", ReleaseBehind},
		{"reports a newer release than head", "43", "", "42", ReleaseBehind},
		{"head release with something staged", "42", "43", "42", ReleaseBehind},
		{"reports nothing", "", "", "42", ReleaseUnknown},
		{"reports nothing, staged alone is not enough", "", "43", "42", ReleaseUnknown},
		{"head unreadable, nothing staged", "42", "", "", ReleaseUnknown},
		{"head unreadable, staged", "42", "43", "", ReleaseBehind},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyRelease(tc.docs, tc.staged, tc.head); got != tc.want {
				t.Errorf("ClassifyRelease(%q, %q, %q) = %q, want %q", tc.docs, tc.staged, tc.head, got, tc.want)
			}
		})
	}
}

type gsBody struct {
	Head struct {
		Channel   string  `json:"channel"`
		ReleaseID *string `json:"release_id"`
		Reason    string  `json:"reason"`
	} `json:"head"`
	Servers []struct {
		ServerID            string  `json:"server_id"`
		HeartbeatAgeSeconds float64 `json:"heartbeat_age_seconds"`
		Build               *string `json:"build"`
		DocsReleaseID       *string `json:"docs_release_id"`
		ReleaseStatus       string  `json:"release_status"`
	} `json:"servers"`
	Degraded []string `json:"degraded"`
}

func getGameServers(t *testing.T, h *Handlers) (*httptest.ResponseRecorder, gsBody) {
	t.Helper()
	w := httptest.NewRecorder()
	h.For(gameServersRoute()).ServeHTTP(w, httptest.NewRequest(http.MethodGet, gameServersPath, nil))
	var body gsBody
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("body: %v (%s)", err, w.Body.String())
		}
	}
	return w, body
}

func TestGameServersClassifiesEachServer(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 30, 0, time.UTC)
	hb := now.Add(-12 * time.Second)
	h := &Handlers{
		Now:               func() time.Time { return now },
		GameServerChannel: "staging",
		ReleaseHead:       fakeHead{id: "42", found: true},
		GameServers: fakeGameServers{servers: []gamesrc.Server{
			{ServerID: "gs-1", LastHeartbeat: hb, Build: sp("1.4.2"), DocsReleaseID: sp("42")},
			{ServerID: "gs-2", LastHeartbeat: hb, DocsReleaseID: sp("41")},
			{ServerID: "gs-3", LastHeartbeat: hb, DocsReleaseID: sp("42"), DocsStagedReleaseID: sp("43")},
			{ServerID: "gs-4", LastHeartbeat: hb},
		}},
	}
	w, body := getGameServers(t, h)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", w.Code, w.Body.String())
	}
	if body.Head.Channel != "staging" || body.Head.ReleaseID == nil || *body.Head.ReleaseID != "42" {
		t.Errorf("head = %+v, want staging 42", body.Head)
	}
	want := []string{ReleaseCurrent, ReleaseBehind, ReleaseBehind, ReleaseUnknown}
	if len(body.Servers) != len(want) {
		t.Fatalf("servers = %d, want %d", len(body.Servers), len(want))
	}
	for i, s := range body.Servers {
		if s.ReleaseStatus != want[i] {
			t.Errorf("%s status = %q, want %q", s.ServerID, s.ReleaseStatus, want[i])
		}
		if s.HeartbeatAgeSeconds != 12 {
			t.Errorf("%s heartbeat age = %v, want 12", s.ServerID, s.HeartbeatAgeSeconds)
		}
	}
	if len(body.Degraded) != 0 {
		t.Errorf("degraded = %v, want none", body.Degraded)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func TestGameServersEmptyPoolIsAnArray(t *testing.T) {
	h := &Handlers{GameServers: fakeGameServers{}, ReleaseHead: fakeHead{id: "42", found: true}, GameServerChannel: "live"}
	w, _ := getGameServers(t, h)
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(w.Body.Bytes(), &raw)
	if string(raw["servers"]) != "[]" || string(raw["degraded"]) != "[]" {
		t.Errorf("servers = %s, degraded = %s; want empty arrays", raw["servers"], raw["degraded"])
	}
}

func TestGameServersDegradesWithoutPatch(t *testing.T) {
	servers := fakeGameServers{servers: []gamesrc.Server{
		{ServerID: "gs-1", DocsReleaseID: sp("42")},
		{ServerID: "gs-2", DocsReleaseID: sp("42"), DocsStagedReleaseID: sp("43")},
	}}
	for name, head := range map[string]ReleaseHeadSource{
		"patch errors":  fakeHead{err: errors.New("boom")},
		"patch not set": nil,
	} {
		t.Run(name, func(t *testing.T) {
			w, body := getGameServers(t, &Handlers{GameServers: servers, ReleaseHead: head, GameServerChannel: "staging"})
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 with a degraded head", w.Code)
			}
			if len(body.Degraded) != 1 || body.Degraded[0] != "patch" || body.Head.ReleaseID != nil {
				t.Errorf("degraded = %v, head = %+v; want [patch] and a null head", body.Degraded, body.Head)
			}
			if body.Servers[0].ReleaseStatus != ReleaseUnknown || body.Servers[1].ReleaseStatus != ReleaseBehind {
				t.Errorf("statuses = %q, %q; want unknown, behind", body.Servers[0].ReleaseStatus, body.Servers[1].ReleaseStatus)
			}
		})
	}
}

func TestGameServersHeadNotCachedIsNull(t *testing.T) {
	h := &Handlers{
		GameServers:       fakeGameServers{servers: []gamesrc.Server{{ServerID: "gs-1", DocsReleaseID: sp("42")}}},
		ReleaseHead:       fakeHead{found: false},
		GameServerChannel: "staging",
	}
	_, body := getGameServers(t, h)
	if body.Head.ReleaseID != nil || body.Servers[0].ReleaseStatus != ReleaseUnknown || len(body.Degraded) != 0 {
		t.Errorf("body = %+v, want a null head, unknown status and no degraded upstream", body)
	}
}

func TestGameServersAllocatorFailure(t *testing.T) {
	w, _ := getGameServers(t, &Handlers{GameServers: fakeGameServers{err: errors.New("secret upstream detail")}})
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", w.Code)
	}
	var env errorBody
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if env.Error.Code != "upstream_error" {
		t.Errorf("code = %q, want upstream_error", env.Error.Code)
	}
	if strings.Contains(w.Body.String(), "secret upstream detail") {
		t.Errorf("body %q leaks the upstream error", w.Body.String())
	}
}

func TestGameServersNotConfigured(t *testing.T) {
	w, _ := getGameServers(t, &Handlers{})
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
}

func TestGameServersForwardsTheCallersTokenAndTheChannelToTheHeadSource(t *testing.T) {
	var channel, token string
	h := &Handlers{
		GameServers:       fakeGameServers{},
		ReleaseHead:       fakeHead{id: "42", found: true, gotChannel: &channel, gotToken: &token},
		GameServerChannel: "staging",
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, gameServersPath, nil)
	req = req.WithContext(auth.WithToken(req.Context(), "STAFFTOKEN"))
	h.For(gameServersRoute()).ServeHTTP(w, req)
	if channel != "staging" || token != "STAFFTOKEN" {
		t.Errorf("head source got channel %q token %q, want staging STAFFTOKEN", channel, token)
	}
	if strings.Contains(w.Body.String(), "STAFFTOKEN") {
		t.Error("the response body carries the token")
	}
}

func TestGameServersExplainsWhyTheHeadIsUnavailable(t *testing.T) {
	servers := fakeGameServers{servers: []gamesrc.Server{{ServerID: "gs-1", DocsReleaseID: sp("42")}}}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"no token":      {gamesrc.ErrNoToken, "needs a staff token"},
		"patch 401":     {&gamesrc.StatusError{Name: "patch", Status: 401}, "refused the staff token"},
		"patch 403":     {&gamesrc.StatusError{Name: "patch", Status: 403}, "refused the staff token"},
		"patch 503":     {&gamesrc.StatusError{Name: "patch", Status: 503}, "could not be read"},
		"patch down":    {errors.New("dial tcp: connection refused"), "could not be read"},
		"wrapped error": {fmt.Errorf("x: %w", gamesrc.ErrNoToken), "needs a staff token"},
	} {
		t.Run(name, func(t *testing.T) {
			h := &Handlers{GameServers: servers, ReleaseHead: fakeHead{err: tc.err}, GameServerChannel: "staging"}
			w, body := getGameServers(t, h)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (never a 500 for a head that cannot be read)", w.Code)
			}
			if len(body.Degraded) != 1 || body.Degraded[0] != "patch" {
				t.Errorf("degraded = %v, want [patch]", body.Degraded)
			}
			if !strings.Contains(body.Head.Reason, tc.want) {
				t.Errorf("reason = %q, want it to contain %q", body.Head.Reason, tc.want)
			}
			if strings.Contains(w.Body.String(), "connection refused") {
				t.Error("the upstream error text reached the response")
			}
			if body.Servers[0].ReleaseStatus != ReleaseUnknown {
				t.Errorf("status = %q, want unknown", body.Servers[0].ReleaseStatus)
			}
		})
	}
}
