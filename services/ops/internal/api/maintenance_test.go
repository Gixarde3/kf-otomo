package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
)

// The maintenance API's guards and validation (OG-2, OG-10, R25). The store is a fake,
// so these run everywhere; the real SQL is exercised in store's own test.

type fakeMaintenanceStore struct {
	row      snapshot.MaintenanceRow
	written  []store.MaintenanceWrite
	readErr  error
	writeErr error
}

func (f *fakeMaintenanceStore) ReadMaintenance(context.Context) (snapshot.MaintenanceRow, error) {
	if f.readErr != nil {
		return snapshot.MaintenanceRow{}, f.readErr
	}
	return f.row, nil
}

func (f *fakeMaintenanceStore) WriteMaintenance(_ context.Context, w store.MaintenanceWrite) (snapshot.MaintenanceRow, error) {
	if f.writeErr != nil {
		return snapshot.MaintenanceRow{}, f.writeErr
	}
	f.written = append(f.written, w)
	f.row = snapshot.MaintenanceRow{
		Revision: f.row.Revision + 1, Mode: w.Mode, BlockLogin: w.BlockLogin,
		StartsAt: w.StartsAt, EndsAt: w.EndsAt, WarnLeadSeconds: w.WarnLeadSeconds,
		ExemptClasses: w.ExemptClasses, Title: mustJSON(w.Title), Message: mustJSON(w.Message),
		UpdatedBy: w.ActorID, UpdatedAt: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC),
	}
	return f.row, nil
}

func mustJSON(m map[string]string) []byte {
	if len(m) == 0 {
		return []byte(`{}`)
	}
	encoded, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return encoded
}

type maintenanceFixture struct {
	get, put http.HandlerFunc
	store    *fakeMaintenanceStore
	keys     map[servicekey.Role]string
	rebuilt  int
}

func newMaintenanceFixture(t *testing.T) *maintenanceFixture {
	t.Helper()
	dir := t.TempDir()
	paths := map[servicekey.Role]string{}
	texts := map[servicekey.Role]string{}
	for _, role := range servicekey.MaintenanceRoles {
		paths[role], texts[role] = writeKey(t, dir, "ops_"+string(role))
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatal(err)
	}
	f := &maintenanceFixture{
		store: &fakeMaintenanceStore{row: snapshot.MaintenanceRow{
			Revision: 7, Mode: "off", Title: []byte(`{}`), Message: []byte(`{}`),
			UpdatedBy: "system", UpdatedAt: time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC),
		}},
		keys: texts,
	}
	deps := api.MaintenanceDeps{
		Keys:    keys,
		Store:   f.store,
		Rebuilt: func(context.Context) error { f.rebuilt++; return nil },
	}
	f.get, f.put = api.MaintenanceGet(deps), api.MaintenancePut(deps)
	return f
}

func (f *maintenanceFixture) do(t *testing.T, handler http.HandlerFunc, method, body, role string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, api.MaintenancePath, reader)
	if role != "" {
		r.Header.Set("Authorization", "Bearer "+f.keys[servicekey.Role(role)])
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	r = r.WithContext(api.WithRequestID(r.Context(), "req-8f2a1c33"))
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

func TestMaintenanceGetRequiresAKey(t *testing.T) {
	f := newMaintenanceFixture(t)

	// No header at all: 401, and the record is not read.
	w := f.do(t, f.get, http.MethodGet, "", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("no key = %d, want 401", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	if !strings.Contains(w.Body.String(), `"code":"unauthorized"`) || !strings.Contains(w.Body.String(), "req-8f2a1c33") {
		t.Errorf("401 body = %s, want a COM-5 unauthorized envelope with the request id", w.Body.String())
	}

	// A key this route does not know is indistinguishable from no key.
	w = f.do(t, f.get, http.MethodGet, "", "", map[string]string{"Authorization": "Bearer not-a-key"})
	if w.Code != http.StatusUnauthorized {
		t.Errorf("unknown key = %d, want 401", w.Code)
	}
}

func TestMaintenanceGetIsOpenToEveryStaffRole(t *testing.T) {
	for _, role := range []string{"viewer", "live_ops", "admin"} {
		f := newMaintenanceFixture(t)
		w := f.do(t, f.get, http.MethodGet, "", role, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s GET = %d %s, want 200", role, w.Code, w.Body.String())
		}
		var body struct {
			Maintenance struct {
				Revision int64             `json:"revision"`
				Mode     string            `json:"mode"`
				Message  map[string]string `json:"message"`
				Title    map[string]string `json:"title"`
			} `json:"maintenance"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s body is not JSON: %v", role, err)
		}
		if body.Maintenance.Revision != 7 || body.Maintenance.Mode != "off" {
			t.Errorf("%s read %+v, want revision 7 mode off", role, body.Maintenance)
		}
		// An empty jsonb is an empty object, never null: the console maps over it.
		if body.Maintenance.Message == nil || body.Maintenance.Title == nil {
			t.Errorf("%s: title/message came back null, want {}", role)
		}
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
	}
}

func TestMaintenanceWriteIsRefusedToAViewer(t *testing.T) {
	f := newMaintenanceFixture(t)
	body := `{"mode":"hard","message":{"en":"Down for a fix."}}`
	w := f.do(t, f.put, http.MethodPut, body, "viewer", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("viewer PUT = %d %s, want 403", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"code":"forbidden"`) {
		t.Errorf("403 body = %s, want a COM-5 forbidden envelope", w.Body.String())
	}
	if len(f.store.written) != 0 {
		t.Errorf("a refused write reached the store: %+v", f.store.written)
	}
	if f.rebuilt != 0 {
		t.Errorf("a refused write rebuilt the snapshot")
	}
}

func TestMaintenanceWriteAcceptsLiveOpsAndAdmin(t *testing.T) {
	for _, role := range []string{"live_ops", "admin"} {
		f := newMaintenanceFixture(t)
		body := `{"mode":"hard","block_login":true,"message":{"en":"  Back shortly.  "},
		          "title":{"en":"Maintenance"},"warn_lead_seconds":300,"exempt_classes":["patch.read"]}`
		w := f.do(t, f.put, http.MethodPut, body, role, map[string]string{
			"X-Otomo-Actor-Id":   "staff-42",
			"X-Otomo-Actor-Name": "Ada Operator",
		})
		if w.Code != http.StatusOK {
			t.Fatalf("%s PUT = %d %s, want 200", role, w.Code, w.Body.String())
		}
		if len(f.store.written) != 1 {
			t.Fatalf("%s: store saw %d writes, want 1", role, len(f.store.written))
		}
		got := f.store.written[0]
		if got.Mode != "hard" || !got.BlockLogin || got.WarnLeadSeconds != 300 {
			t.Errorf("%s wrote %+v", role, got)
		}
		// Values are trimmed on the way in, so two saves of the same text store the
		// same bytes and the snapshot's revision means one policy.
		if got.Message["en"] != "Back shortly." {
			t.Errorf("%s stored message %q, want it trimmed", role, got.Message["en"])
		}
		if got.ActorID != "staff-42" || got.ActorName != "Ada Operator" {
			t.Errorf("%s audited actor %q/%q, want the headers", role, got.ActorID, got.ActorName)
		}
		if got.Reason == "" {
			t.Errorf("%s wrote no audit reason", role)
		}
		// The response is the new row, so the screen can show the revision it saved.
		var saved struct {
			Maintenance struct {
				Revision int64  `json:"revision"`
				Mode     string `json:"mode"`
				Updated  string `json:"updated_by"`
			} `json:"maintenance"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil {
			t.Fatalf("%s: response is not JSON: %v", role, err)
		}
		if saved.Maintenance.Revision != 8 || saved.Maintenance.Mode != "hard" || saved.Maintenance.Updated != "staff-42" {
			t.Errorf("%s response = %+v, want revision 8 hard updated_by staff-42", role, saved.Maintenance)
		}
		if f.rebuilt != 1 {
			t.Errorf("%s: snapshot rebuilt %d times, want 1", role, f.rebuilt)
		}
	}
}

func TestMaintenanceWriteWithoutActorHeadersNamesTheKey(t *testing.T) {
	f := newMaintenanceFixture(t)
	w := f.do(t, f.put, http.MethodPut, `{"mode":"off","message":{"en":"Open."}}`, "live_ops", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", w.Code, w.Body.String())
	}
	if got := f.store.written[0]; got.ActorID != "key:live_ops" || got.ActorName == "" {
		t.Errorf("audited actor %q/%q, want the key's role", got.ActorID, got.ActorName)
	}
}

func TestMaintenanceWriteValidatesTheRecord(t *testing.T) {
	long := strings.Repeat("a", api.MaxMaintenanceMessage+1)
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "unknown mode",
			body: `{"mode":"halt","message":{"en":"x"}}`,
			want: "mode must be one of off, warning, hard",
		},
		{
			name: "on with no message",
			body: `{"mode":"hard","message":{}}`,
			want: "message must say something while maintenance is on",
		},
		{
			name: "on with a blank message",
			body: `{"mode":"warning","message":{"en":"   "}}`,
			want: "message must say something while maintenance is on",
		},
		{
			name: "message too long",
			body: `{"mode":"hard","message":{"en":"` + long + `"}}`,
			want: "the limit is 2000",
		},
		{
			name: "half a schedule",
			body: `{"mode":"hard","message":{"en":"x"},"starts_at":"2026-10-28T02:00:00Z"}`,
			want: "starts_at and ends_at must be given together",
		},
		{
			name: "end before start",
			body: `{"mode":"hard","message":{"en":"x"},"starts_at":"2026-10-28T03:00:00Z","ends_at":"2026-10-28T02:00:00Z"}`,
			want: "ends_at must be after starts_at",
		},
		{
			name: "unparseable schedule",
			body: `{"mode":"hard","message":{"en":"x"},"starts_at":"tomorrow","ends_at":"later"}`,
			want: "starts_at must be an RFC 3339 timestamp",
		},
		{
			name: "warn lead out of range",
			body: `{"mode":"hard","message":{"en":"x"},"warn_lead_seconds":7200}`,
			want: "warn_lead_seconds must be between 0 and 3600",
		},
		{
			name: "duplicate exemption",
			body: `{"mode":"hard","message":{"en":"x"},"exempt_classes":["patch.read","patch.read"]}`,
			want: "is named twice",
		},
		{
			name: "unknown field",
			body: `{"mode":"hard","message":{"en":"x"},"channels":["live"]}`,
			want: "unknown field",
		},
		{
			name: "not an object",
			body: `[]`,
			want: "the body could not be read",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newMaintenanceFixture(t)
			w := f.do(t, f.put, http.MethodPut, tc.body, "live_ops", nil)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("PUT = %d %s, want 400", w.Code, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), `"code":"validation_failed"`) || !strings.Contains(w.Body.String(), tc.want) {
				t.Errorf("400 body = %s, want validation_failed naming %q", w.Body.String(), tc.want)
			}
			if len(f.store.written) != 0 {
				t.Errorf("an invalid write reached the store: %+v", f.store.written)
			}
			if f.rebuilt != 0 {
				t.Errorf("an invalid write rebuilt the snapshot")
			}
		})
	}
}

func TestMaintenanceWriteAcceptsAnOffRecordWithNoText(t *testing.T) {
	f := newMaintenanceFixture(t)
	w := f.do(t, f.put, http.MethodPut, `{"mode":"off","message":{},"title":{}}`, "live_ops", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT off with no text = %d %s, want 200", w.Code, w.Body.String())
	}
	if got := f.store.written[0]; got.Message == nil || got.Title == nil {
		t.Errorf("stored nil maps %+v, want empty maps", got)
	}
}

func TestMaintenanceWriteNormalisesExemptions(t *testing.T) {
	f := newMaintenanceFixture(t)
	body := `{"mode":"off","message":{},"exempt_classes":["session.read"," patch.read ","auth.refresh"]}`
	w := f.do(t, f.put, http.MethodPut, body, "live_ops", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", w.Code, w.Body.String())
	}
	want := []string{"auth.refresh", "patch.read", "session.read"}
	got := f.store.written[0].ExemptClasses
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("stored exemptions %v, want %v (trimmed and sorted)", got, want)
	}
}

func TestMaintenanceWriteFailsClosedWithoutKeys(t *testing.T) {
	store := &fakeMaintenanceStore{}
	handler := api.MaintenancePut(api.MaintenanceDeps{Store: store})
	w := httptest.NewRecorder()
	handler(w, httptest.NewRequest(http.MethodPut, api.MaintenancePath, strings.NewReader(`{"mode":"off"}`)))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("PUT with no key set = %d %s, want 401", w.Code, w.Body.String())
	}
	if len(store.written) != 0 {
		t.Errorf("a write reached the store with no key set")
	}
}

func TestMaintenanceErrorsAreOpaqueAndCoded(t *testing.T) {
	f := newMaintenanceFixture(t)

	f.store.readErr = errors.New("pgx: connection refused to 10.0.0.5:5432")
	w := f.do(t, f.get, http.MethodGet, "", "viewer", nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("GET with a broken store = %d, want 500", w.Code)
	}
	if strings.Contains(w.Body.String(), "10.0.0.5") {
		t.Errorf("the 500 body leaks the store's error: %s", w.Body.String())
	}

	f.store.readErr = store.ErrNotFound
	w = f.do(t, f.get, http.MethodGet, "", "viewer", nil)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "ops migrate") {
		t.Errorf("GET with no row = %d %s, want a 503 naming the migration", w.Code, w.Body.String())
	}

	f.store.writeErr = errors.New("deadlock detected")
	w = f.do(t, f.put, http.MethodPut, `{"mode":"off","message":{}}`, "admin", nil)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"code":"internal_error"`) {
		t.Errorf("PUT with a broken store = %d %s, want a 500", w.Code, w.Body.String())
	}
}

func TestMaintenanceWriteSurvivesAFailedRebuild(t *testing.T) {
	f := newMaintenanceFixture(t)
	// The row is committed; a rebuild that fails is the ticker's problem, and telling
	// the operator the save failed would have them save again for nothing.
	handler := api.MaintenancePut(api.MaintenanceDeps{
		Keys:    mustKeys(t, f.keys),
		Store:   f.store,
		Rebuilt: func(context.Context) error { return errors.New("postgres went away") },
	})
	w := f.do(t, handler, http.MethodPut, `{"mode":"off","message":{}}`, "live_ops", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT with a failing rebuild = %d %s, want 200", w.Code, w.Body.String())
	}
	if len(f.store.written) != 1 {
		t.Errorf("the write did not reach the store")
	}
}

// writeKeyFile puts a known key text where LoadKeys can read it.
func writeKeyFile(path, text string) error {
	return os.WriteFile(path, []byte(text), 0o600)
}

// mustKeys rebuilds a key set from the fixture's texts, for a handler built with
// different dependencies.
func mustKeys(t *testing.T, texts map[servicekey.Role]string) *servicekey.Keys {
	t.Helper()
	dir := t.TempDir()
	paths := map[servicekey.Role]string{}
	for role, text := range texts {
		path := filepath.Join(dir, string(role)+".key")
		if err := writeKeyFile(path, text); err != nil {
			t.Fatal(err)
		}
		paths[role] = path
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}
