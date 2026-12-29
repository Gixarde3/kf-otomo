package server_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/config"
	"github.com/otomo-live/otomo/services/ops/internal/server"
)

type harness struct {
	srv                       *server.Server
	public, internal, metrics string
}

func start(t *testing.T, deps server.Deps) *harness {
	t.Helper()
	cfg := config.Config{
		ListenAddr: "127.0.0.1:0", InternalAddr: "127.0.0.1:0", MetricsAddr: "127.0.0.1:0",
		ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second,
		ShutdownTimeout: 15 * time.Second,
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	srv := server.New(cfg, deps)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	select {
	case <-srv.Started():
	case err := <-done:
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run returned %v", err)
		}
	})
	return &harness{srv: srv,
		public: "http://" + srv.PublicAddr().String(), internal: "http://" + srv.InternalAddr().String(),
		metrics: "http://" + srv.MetricsAddr().String()}
}

// client never keeps a connection open, so a test's shutdown never waits on one.
var client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// TestPublicListenerServesNoRoutes is 02-ops-gates R3: the public listener has no
// routes in M2, so everything, including the internal paths, is a COM-5 404.
func TestPublicListenerServesNoRoutes(t *testing.T) {
	h := start(t, server.Deps{Internal: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})})
	for _, path := range []string{"/", "/internal/ops/snapshot", "/metrics", "/healthz", "/api/admin/ops/maintenance"} {
		status, body := get(t, h.public+path)
		if status != http.StatusNotFound || !strings.Contains(body, `"code":"not_found"`) {
			t.Errorf("public GET %s = %d %s, want a COM-5 404", path, status, body)
		}
	}
	if status, _ := get(t, h.internal+"/anything"); status != http.StatusTeapot {
		t.Errorf("the internal listener did not reach its router: %d", status)
	}
}

func TestHealthReadinessAndMetricsLiveOnTheMetricsListenerOnly(t *testing.T) {
	var dbErr error
	h := start(t, server.Deps{Ready: func(context.Context) error { return dbErr }, Version: "test-sha"})

	if status, _ := get(t, h.metrics+"/healthz"); status != http.StatusOK {
		t.Errorf("/healthz = %d", status)
	}
	if status, body := get(t, h.metrics+"/readyz"); status != http.StatusServiceUnavailable || !strings.Contains(body, "starting") {
		t.Errorf("/readyz before SetReady = %d %q, want 503", status, body)
	}
	h.srv.SetReady(true)
	if status, _ := get(t, h.metrics+"/readyz"); status != http.StatusOK {
		t.Errorf("/readyz when ready = %d", status)
	}
	dbErr = errors.New("postgres unreachable: dial tcp: refused")
	if status, body := get(t, h.metrics+"/readyz"); status != http.StatusServiceUnavailable || !strings.Contains(body, "postgres") {
		t.Errorf("/readyz with the database down = %d %q, want 503 naming postgres", status, body)
	}
	status, body := get(t, h.metrics+"/metrics")
	if status != http.StatusOK || !strings.Contains(body, `ops_build_info{version="test-sha"} 1`) {
		t.Errorf("/metrics = %d, missing ops_build_info", status)
	}
	for _, listener := range []string{h.internal, h.public} {
		if status, _ := get(t, listener+"/metrics"); status != http.StatusNotFound {
			t.Errorf("/metrics answered %d on an API listener", status)
		}
	}
}

func TestRequestIDIsEchoedWhenSaneAndReplacedOtherwise(t *testing.T) {
	h := start(t, server.Deps{})
	for in, keep := range map[string]bool{"abc-123-def": true, strings.Repeat("x", 200): false, "a b c d e f g h": false} {
		req, _ := http.NewRequest(http.MethodGet, h.public+"/", nil)
		req.Header.Set("X-Request-Id", in)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("X-Request-Id"); (got == in) != keep || got == "" {
			t.Errorf("X-Request-Id %q came back as %q (keep %v)", in, got, keep)
		}
	}
}
