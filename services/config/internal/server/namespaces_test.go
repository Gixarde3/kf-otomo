package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/otomo-live/otomo/services/config/internal/api"
	"github.com/otomo-live/otomo/services/config/internal/config"
	"github.com/otomo-live/otomo/services/config/internal/store"
	"github.com/otomo-live/otomo/services/config/migrations"
)

// openTestDB opens the shared test database and applies the migrations, skipping the
// whole test when CONFIG_TEST_DATABASE_URL is unset — the same contract the store
// package's DB tests use.
func openTestDB(t *testing.T) *store.DB {
	t.Helper()

	url := os.Getenv("CONFIG_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("CONFIG_TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	db, err := store.NewPool(ctx, config.Config{DatabaseURL: url, DBMaxConns: 4})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(db.Close)

	sqlDB, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer sqlDB.Close()

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("SetDialect: %v", err)
	}
	if err := goose.Up(sqlDB, "."); err != nil {
		t.Fatalf("goose.Up: %v", err)
	}

	return db
}

// doJSON is do with a request body, for the POST cases the existing harness method
// could not cover.
func (h *harness) doJSON(t *testing.T, method, path, token, body string) response {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), method, "http://"+h.public+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return response{status: resp.StatusCode, headers: resp.Header, body: string(raw)}
}

// TestNamespacesRoutesThroughTheLiveServer is the end-to-end wiring check: the route's
// role boundary is enforced by the guard and the admin POST reaches the real handler
// and database. A viewer can list, live_ops cannot create, admin can.
func TestNamespacesRoutesThroughTheLiveServer(t *testing.T) {
	db := openTestDB(t)
	const path = "/api/admin/config/namespaces"

	h := newHarness(t, nil, &api.Handlers{
		Store: db,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	name := fmt.Sprintf("srv.ns_%d", time.Now().UnixNano())
	body := fmt.Sprintf(`{"name":%q,"audience":"client"}`, name)

	viewer := h.token(t, []string{"viewer"}, nil)
	if resp := h.do(t, h.public, http.MethodGet, path, viewer); resp.status != http.StatusOK {
		t.Fatalf("viewer GET = %d, want 200 (%s)", resp.status, resp.body)
	}

	liveOps := h.token(t, []string{"live_ops"}, nil)
	if resp := h.doJSON(t, http.MethodPost, path, liveOps, body); resp.status != http.StatusForbidden {
		t.Fatalf("live_ops POST = %d, want 403 (%s)", resp.status, resp.body)
	}

	admin := h.token(t, []string{"admin"}, nil)
	resp := h.doJSON(t, http.MethodPost, path, admin, body)
	if resp.status != http.StatusCreated {
		t.Fatalf("admin POST = %d, want 201 (%s)", resp.status, resp.body)
	}
	var item struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(resp.body), &item); err != nil {
		t.Fatalf("created body is not JSON: %v (%s)", err, resp.body)
	}
	if item.Name != name {
		t.Errorf("created name = %q, want %q", item.Name, name)
	}

	resp = h.do(t, h.public, http.MethodGet, path, viewer)
	if resp.status != http.StatusOK {
		t.Fatalf("viewer GET after create = %d, want 200", resp.status)
	}
	if !strings.Contains(resp.body, name) {
		t.Errorf("list does not contain the created namespace %q:\n%s", name, resp.body)
	}
}

// TestArchiveRoutesThroughTheLiveServer walks the archive flow end to end: admin only,
// hidden from the default list and shown with ?include_archived=1, idempotent, writes to
// the namespace refused with 409 namespace_archived, and writable again once unarchived.
func TestArchiveRoutesThroughTheLiveServer(t *testing.T) {
	db := openTestDB(t)
	const base = "/api/admin/config/namespaces"

	h := newHarness(t, nil, &api.Handlers{
		Store: db,
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	viewer := h.token(t, []string{"viewer"}, nil)
	liveOps := h.token(t, []string{"live_ops"}, nil)
	admin := h.token(t, []string{"admin"}, nil)

	name := fmt.Sprintf("srv.arch_%d", time.Now().UnixNano())
	if resp := h.doJSON(t, http.MethodPost, base, admin, fmt.Sprintf(`{"name":%q,"audience":"client"}`, name)); resp.status != http.StatusCreated {
		t.Fatalf("create = %d (%s)", resp.status, resp.body)
	}
	archive, unarchive := base+"/"+name+"/archive", base+"/"+name+"/unarchive"

	if resp := h.doJSON(t, http.MethodPost, archive, liveOps, ``); resp.status != http.StatusForbidden {
		t.Fatalf("live_ops archive = %d, want 403", resp.status)
	}
	if resp := h.doJSON(t, http.MethodPost, base+"/no.such.ns/archive", admin, ``); resp.status != http.StatusNotFound {
		t.Fatalf("archive unknown = %d, want 404", resp.status)
	}
	if resp := h.doJSON(t, http.MethodPost, archive, admin, `{"reason":"`+strings.Repeat("x", 501)+`"}`); resp.status != http.StatusBadRequest {
		t.Fatalf("archive long reason = %d, want 400", resp.status)
	}

	// Archive twice: both 200, and the second is a no-op.
	for i := 0; i < 2; i++ {
		resp := h.doJSON(t, http.MethodPost, archive, admin, `{"reason":"sample data"}`)
		if resp.status != http.StatusOK || !strings.Contains(resp.body, `"archive_reason":"sample data"`) {
			t.Fatalf("archive #%d = %d (%s)", i+1, resp.status, resp.body)
		}
	}

	if resp := h.do(t, h.public, http.MethodGet, base, viewer); strings.Contains(resp.body, name) {
		t.Error("default list still shows the archived namespace")
	}
	if resp := h.do(t, h.public, http.MethodGet, base+"?include_archived=1", viewer); !strings.Contains(resp.body, name) {
		t.Error("include_archived=1 list does not show the archived namespace")
	}

	// Reads still work; writes are refused with a stable code.
	if resp := h.do(t, h.public, http.MethodGet, base+"/"+name+"/draft", viewer); resp.status != http.StatusOK {
		t.Errorf("draft read = %d, want 200", resp.status)
	}
	resp := h.doJSON(t, http.MethodPut, base+"/"+name+"/draft", liveOps, `{"document":{},"revision":1}`)
	if resp.status != http.StatusConflict || resp.code(t) != "namespace_archived" {
		t.Errorf("draft save on archived = %d %s, want 409 namespace_archived", resp.status, resp.body)
	}
	if resp := h.doJSON(t, http.MethodPost, base+"/"+name+"/versions", liveOps, `{"message":"m","revision":1}`); resp.status != http.StatusConflict {
		t.Errorf("version on archived = %d, want 409 (%s)", resp.status, resp.body)
	}

	for i := 0; i < 2; i++ {
		if resp := h.doJSON(t, http.MethodPost, unarchive, admin, ``); resp.status != http.StatusOK || !strings.Contains(resp.body, `"archived_at":null`) {
			t.Fatalf("unarchive #%d = %d (%s)", i+1, resp.status, resp.body)
		}
	}
	if resp := h.doJSON(t, http.MethodPut, base+"/"+name+"/draft", liveOps, `{"document":{"a":1},"revision":1}`); resp.status != http.StatusOK {
		t.Errorf("draft save after unarchive = %d, want 200 (%s)", resp.status, resp.body)
	}
}
