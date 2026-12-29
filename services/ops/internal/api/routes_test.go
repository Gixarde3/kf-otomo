package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
)

// The internal listener as ops.go builds it (internal/api/routes.go), over fakes: the
// read routes, the update preview, the role guard on every route, and the OpenAPI file.

var opsNow = time.Date(2026, 10, 21, 8, 0, 0, 0, time.UTC)

type fakeAudit struct {
	rows []store.AuditRow
	last store.AuditQuery
}

func (f *fakeAudit) ReadAudit(_ context.Context, q store.AuditQuery) ([]store.AuditRow, error) {
	f.last = q
	var out []store.AuditRow
	for _, r := range f.rows {
		if (q.Before == 0 || r.ID < q.Before) && (q.Action == "" || r.Action == q.Action) && len(out) < q.Limit {
			out = append(out, r)
		}
	}
	return out, nil
}

type opsFixture struct {
	mux    http.Handler
	keys   map[servicekey.Role]string // every role's key text, staff and service
	built  *snapshot.Built
	audit  *fakeAudit
	writes *api.AdminWrites
	seen   *enforcers.Tracker
	now    time.Time // the clock every handler reads; a test moves it
}

func strp(s string) *string { return &s }

// servedSnapshot is what the fixture serves: maintenance off, live cached at release 42
// with a block whose minimum is 1.4.0, and an operator gate that asks 1.5.0 of windows.
func servedSnapshot() snapshot.Snapshot {
	return snapshot.Snapshot{Schema: 1, Revision: 812,
		Maintenance: snapshot.Maintenance{Revision: 800, Mode: "off", ExemptClasses: []string{},
			Notice: snapshot.Notice{Title: json.RawMessage(`{}`), Message: json.RawMessage(`{}`)}, UpdatedBy: "system",
			UpdatedAt: "2026-10-21T07:00:00Z"},
		Update: snapshot.Update{
			Channels: map[string]snapshot.Channel{"live": {ReleaseID: 42, ManifestETag: `"m42"`, SyncedAt: "2026-10-21T07:59:30Z",
				MinClientVersion: "1.4.0", ClientUpdate: json.RawMessage(`{"latest_version":"1.4.2","min_version":{"default":"1.4.0"},
				"launcher":"custom","action":{"type":"url","url":"https://downloads.example.com/game"},
				"message":{"default":"Update to keep playing."},"support_url":null,"store_links":{},"steam_appid":null}`)}},
			Gates: []snapshot.Gate{{Channel: "live", Platform: "windows", MinVersion: "1.5.0",
				StoreURL: strp("https://store.example.com/game"), Message: map[string]string{"default": "1.5.0 is out."}, Enforce: true}},
		}}
}

// hardWindow puts a hard window from 09:00 to 09:30 with a 600 s lead into s.
func hardWindow(s *snapshot.Snapshot, exempt ...string) {
	s.Maintenance.Mode, s.Maintenance.StartsAt, s.Maintenance.EndsAt = "hard", strp("2026-10-21T09:00:00Z"), strp("2026-10-21T09:30:00Z")
	s.Maintenance.WarnLeadSeconds, s.Maintenance.ExemptClasses = 600, append([]string{}, exempt...)
	s.Maintenance.Notice = snapshot.Notice{ID: strp("ntc_20261021_db"), Title: json.RawMessage(`{"default":"Scheduled maintenance"}`),
		Message: json.RawMessage(`{"default":"We are back at 09:30 UTC."}`)}
}

func newOpsFixture(t *testing.T, s snapshot.Snapshot, now time.Time) *opsFixture {
	t.Helper()
	return newOpsFixtureSeen(t, s, now, enforcers.New())
}

// newOpsFixtureSeen is newOpsFixture recording polls in seen, which a test can share
// between two fixtures as two copies of ops share Postgres.
func newOpsFixtureSeen(t *testing.T, s snapshot.Snapshot, now time.Time, seen *enforcers.Tracker) *opsFixture {
	t.Helper()
	dir := t.TempDir()
	f := &opsFixture{keys: map[servicekey.Role]string{}, built: &snapshot.Built{Snapshot: s, BuiltAt: now.Add(-3 * time.Second)},
		audit: &fakeAudit{}, writes: api.NewAdminWrites(), seen: seen, now: now}
	staff, service := map[servicekey.Role]string{}, map[servicekey.Role]string{}
	for _, role := range servicekey.MaintenanceRoles {
		staff[role], f.keys[role] = writeKey(t, dir, "admin_"+string(role))
	}
	for _, role := range servicekey.SnapshotRoles {
		service[role], f.keys[role] = writeKey(t, dir, "ops_"+string(role))
	}
	adminKeys, err := servicekey.LoadKeys(staff)
	if err != nil {
		t.Fatal(err)
	}
	snapKeys, err := servicekey.LoadKeys(service)
	if err != nil {
		t.Fatal(err)
	}
	current := func() (snapshot.Built, bool) {
		if f.built == nil {
			return snapshot.Built{}, false
		}
		return *f.built, true
	}
	clock := func() time.Time { return f.now }
	f.mux = api.Mux(api.Routes(api.Deps{
		Snapshot:    api.SnapshotDeps{Keys: snapKeys, Current: current, Requests: api.NewSnapshotRequests(), Now: clock, Enforcers: f.seen},
		Maintenance: api.MaintenanceDeps{Keys: adminKeys, Store: &fakeMaintenanceStore{row: snapshot.MaintenanceRow{Revision: 800, Mode: "off", Title: []byte(`{}`), Message: []byte(`{}`), UpdatedBy: "system"}}, Now: clock, Current: current},
		UpdateGate:  api.UpdateGateDeps{Keys: adminKeys, Store: &fakeUpdateGateStore{}, Now: clock},
		Read:        api.ReadDeps{Keys: adminKeys, Current: current, Audit: f.audit, Now: clock, Enforcers: f.seen},
		Writes:      f.writes,
	}))
	return f
}

// poll is an enforcer's snapshot request carrying the revision it holds (0 for none) and,
// when instance is not empty, the replica name.
func (f *opsFixture) poll(t *testing.T, role servicekey.Role, instance string, held int64) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, api.SnapshotPath, nil)
	r.Header.Set("Authorization", "Bearer "+f.keys[role])
	if held > 0 {
		r.Header.Set("If-None-Match", `"`+strconv.FormatInt(held, 10)+`"`)
	}
	if instance != "" {
		r.Header.Set(enforcers.HeaderInstance, instance)
	}
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	return w
}

func (f *opsFixture) call(t *testing.T, method, path, body string, role servicekey.Role) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if role != "" {
		r.Header.Set("Authorization", "Bearer "+f.keys[role])
	}
	r = r.WithContext(api.WithRequestID(r.Context(), "req-8f2a1c33"))
	w := httptest.NewRecorder()
	f.mux.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

// concrete turns a pattern into a path a request can take.
func concrete(path string) string {
	return regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(path, "live")
}

// TestEveryRouteHasARoleGuard is the first half of the ops admin API's acceptance criteria, over the table
// ops.go serves: no key is 401, a key outside the route's roles is 401 or 403, and every
// role the route admits gets past the guard. Read routes admit viewer and up; writes
// live_ops and up; the snapshot only the three enforcers.
func TestEveryRouteHasARoleGuard(t *testing.T) {
	f := newOpsFixture(t, servedSnapshot(), opsNow)
	all := append(append([]servicekey.Role{}, servicekey.MaintenanceRoles...), servicekey.SnapshotRoles...)
	for _, rt := range api.Routes(api.Deps{}) {
		path := concrete(rt.Path)
		if len(rt.Roles) == 0 {
			t.Errorf("%s admits no role", rt.Pattern())
		}
		if w, _ := f.call(t, rt.Method, path, "{}", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s without a key = %d, want 401", rt.Pattern(), w.Code)
		}
		for _, role := range all {
			w, _ := f.call(t, rt.Method, path, "{}", role)
			denied := w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden
			if admitted := slices.Contains(rt.Roles, role); admitted == denied {
				t.Errorf("%s with %s = %d (%s), admitted %v", rt.Pattern(), role, w.Code, strings.TrimSpace(w.Body.String()), admitted)
			}
		}
		if rt.Method != http.MethodGet && slices.Contains(rt.Roles, servicekey.RoleViewer) && rt.Path != api.PreviewPath {
			t.Errorf("%s is a write a viewer may make", rt.Pattern())
		}
	}
}

// TestOpenAPIListsEveryRoute is the other half: openapi/admin-ops.yaml has an entry for
// every route in the table and states the roles it admits, and lists nothing the table
// does not serve.
func TestOpenAPIListsEveryRoute(t *testing.T) {
	raw, err := os.ReadFile("../../openapi/admin-ops.yaml")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	served := map[string]bool{}
	for _, rt := range api.Routes(api.Deps{}) {
		key := strings.ToLower(rt.Method) + " " + rt.Path
		served[key] = true
		block := operation(doc, rt.Path, strings.ToLower(rt.Method))
		if block == "" {
			t.Errorf("%s is not in openapi/admin-ops.yaml", rt.Pattern())
			continue
		}
		var roles []string
		for _, r := range rt.Roles {
			roles = append(roles, string(r))
		}
		if want := "x-roles: [" + strings.Join(roles, ", ") + "]"; !strings.Contains(block, want) {
			t.Errorf("%s: the entry does not state %q", rt.Pattern(), want)
		}
	}
	// Every operation in the file is one the table serves.
	path := ""
	for _, line := range strings.Split(doc, "\n") {
		if m := regexp.MustCompile(`^  (/\S+):\s*$`).FindStringSubmatch(line); m != nil {
			path = m[1]
		}
		if m := regexp.MustCompile(`^    (get|put|post|delete|patch):\s*$`).FindStringSubmatch(line); m != nil && !served[m[1]+" "+path] {
			t.Errorf("openapi/admin-ops.yaml documents %s %s, which ops does not serve", strings.ToUpper(m[1]), path)
		}
	}
}

// operation returns the YAML block of one operation, "" when absent.
func operation(doc, path, method string) string {
	i := strings.Index(doc, "\n  "+path+":\n")
	if i < 0 {
		return ""
	}
	rest := doc[i+len("\n  "+path+":\n"):]
	if end := regexp.MustCompile(`\n  /`).FindStringIndex(rest); end != nil {
		rest = rest[:end[0]]
	}
	j := strings.Index(rest, "    "+method+":\n")
	if j < 0 {
		return ""
	}
	op := rest[j+len("    "+method+":\n"):]
	if end := regexp.MustCompile(`\n    [a-z]+:\n`).FindStringIndex(op); end != nil {
		op = op[:end[0]]
	}
	return op
}
