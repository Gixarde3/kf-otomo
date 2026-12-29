package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/api"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
)

// The update gate API's guards and validation (OG-9, R25). The store is a fake, so these
// run everywhere; the real SQL is exercised in store's own test.

type fakeUpdateGateStore struct {
	row      snapshot.UpdateGateRow
	cache    []snapshot.ChannelRow
	written  []store.UpdateGateWrite
	readErr  error
	writeErr error
	cacheErr error
}

func (f *fakeUpdateGateStore) ReadUpdateGate(context.Context) (snapshot.UpdateGateRow, error) {
	if f.readErr != nil {
		return snapshot.UpdateGateRow{}, f.readErr
	}
	return f.row, nil
}

func (f *fakeUpdateGateStore) WriteUpdateGate(_ context.Context, w store.UpdateGateWrite) (snapshot.UpdateGateRow, error) {
	if f.writeErr != nil {
		return snapshot.UpdateGateRow{}, f.writeErr
	}
	f.written = append(f.written, w)
	f.row = snapshot.UpdateGateRow{
		Revision:  f.row.Revision + 1,
		Gates:     w.Gates,
		UpdatedBy: w.ActorID,
		UpdatedAt: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC),
	}
	return f.row, nil
}

func (f *fakeUpdateGateStore) ReadUpdateCache(context.Context) ([]snapshot.ChannelRow, error) {
	if f.cacheErr != nil {
		return nil, f.cacheErr
	}
	return f.cache, nil
}

type updateGateFixture struct {
	get, put http.HandlerFunc
	store    *fakeUpdateGateStore
	keys     map[servicekey.Role]string
	rebuilt  int
}

func newUpdateGateFixture(t *testing.T) *updateGateFixture {
	t.Helper()
	dir := t.TempDir()
	paths := map[servicekey.Role]string{}
	texts := map[servicekey.Role]string{}
	for _, role := range servicekey.UpdateGateRoles {
		paths[role], texts[role] = writeKey(t, dir, "ops_"+string(role))
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatal(err)
	}

	f := &updateGateFixture{
		store: &fakeUpdateGateStore{
			row: snapshot.UpdateGateRow{
				Revision: 20, Gates: []byte(`[]`), UpdatedBy: "system",
				UpdatedAt: time.Date(2026, 10, 26, 9, 0, 0, 0, time.UTC),
			},
			cache: []snapshot.ChannelRow{{
				Channel: "live", ReleaseID: 42, ManifestETag: `"9f2c1b0d"`,
				MinClientVersion: "1.4.0", SyncedAt: time.Date(2026, 10, 26, 8, 59, 0, 0, time.UTC),
			}},
		},
		keys: texts,
	}
	f.get, f.put = updateGateHandlers(api.UpdateGateDeps{
		Keys:    keys,
		Store:   f.store,
		Cache:   f.store,
		Rebuilt: func(context.Context) error { f.rebuilt++; return nil },
	})
	return f
}

// updateGateHandlers wires both handlers from one deps value, so a test cannot pass a
// different key set to the read than to the write.
func updateGateHandlers(deps api.UpdateGateDeps) (http.HandlerFunc, http.HandlerFunc) {
	return api.UpdateGateGet(deps), api.UpdateGatePut(deps)
}

func (f *updateGateFixture) do(t *testing.T, handler http.HandlerFunc, method, body, role string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, api.UpdateGatePath, strings.NewReader(body))
	if role != "" {
		r.Header.Set("Authorization", "Bearer "+f.keys[servicekey.Role(role)])
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	r = r.WithContext(api.WithRequestID(r.Context(), "req-5c1d9b7a"))
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

// errorEnvelope is the COM-5 body, for asserting the code a refusal carries.
type errorEnvelope struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func envelopeOf(t *testing.T, body []byte) errorEnvelope {
	t.Helper()
	var envelope errorEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("body is not the COM-5 envelope: %v (%s)", err, body)
	}
	return envelope
}

func TestUpdateGateGetRequiresAKey(t *testing.T) {
	f := newUpdateGateFixture(t)

	if w := f.do(t, f.get, http.MethodGet, "", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("no key = %d, want 401", w.Code)
	}
	// A key the service does not know is the same refusal, not a hint that it exists.
	if w := f.do(t, f.get, http.MethodGet, "", "", map[string]string{"Authorization": "Bearer nonsense"}); w.Code != http.StatusUnauthorized {
		t.Fatalf("unknown key = %d, want 401", w.Code)
	}
	for _, role := range []string{"viewer", "live_ops", "admin"} {
		if w := f.do(t, f.get, http.MethodGet, "", role, nil); w.Code != http.StatusOK {
			t.Errorf("%s GET = %d, want 200", role, w.Code)
		}
	}
}

func TestUpdateGateGetServesTheDocumentAndTheCacheBesideIt(t *testing.T) {
	f := newUpdateGateFixture(t)
	f.store.row = snapshot.UpdateGateRow{
		Revision: 61,
		Gates: []byte(`[{"channel":"live","platform":"windows","min_version":"1.4.0",` +
			`"store_url":"https://store.example.com/app","message":{"en":"Please update."},"enforce":true},` +
			`{"channel":"dev","platform":"android","min_version":"1.2.0","store_url":null,"message":{},"enforce":false}]`),
		UpdatedBy: "staff-7",
		UpdatedAt: time.Date(2026, 10, 27, 10, 30, 0, 0, time.UTC),
	}

	w := f.do(t, f.get, http.MethodGet, "", "viewer", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET = %d, want 200 (%s)", w.Code, w.Body)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store: a cached gate could be saved over unseen", got)
	}

	var body struct {
		UpdateGate struct {
			Revision  int64           `json:"revision"`
			Gates     json.RawMessage `json:"gates"`
			UpdatedBy string          `json:"updated_by"`
			UpdatedAt string          `json:"updated_at"`
		} `json:"update_gate"`
		Cache []struct {
			Channel          string `json:"channel"`
			ReleaseID        int64  `json:"release_id"`
			MinClientVersion string `json:"min_client_version"`
			ManifestETag     string `json:"manifest_etag"`
			SyncedAt         string `json:"synced_at"`
		} `json:"cache"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body: %v", err)
	}
	if body.UpdateGate.Revision != 61 || body.UpdateGate.UpdatedBy != "staff-7" {
		t.Errorf("document = %+v, want revision 61 by staff-7", body.UpdateGate)
	}
	if body.UpdateGate.UpdatedAt != "2026-10-27T10:30:00Z" {
		t.Errorf("updated_at = %q, want RFC 3339 UTC", body.UpdateGate.UpdatedAt)
	}

	var gates []map[string]any
	if err := json.Unmarshal(body.UpdateGate.Gates, &gates); err != nil {
		t.Fatalf("gates: %v", err)
	}
	if len(gates) != 2 {
		t.Fatalf("%d gates, want 2", len(gates))
	}
	// The order is the store's, which is channel then platform: the page draws the list
	// it is given rather than sorting it a second way.
	if gates[0]["channel"] != "dev" || gates[1]["platform"] != "windows" {
		t.Errorf("gates = %v, want dev first then live/windows", gates)
	}
	if gates[0]["store_url"] != nil {
		t.Errorf("an absent store URL came back as %v, want null", gates[0]["store_url"])
	}

	if len(body.Cache) != 1 {
		t.Fatalf("%d cache rows, want 1", len(body.Cache))
	}
	if body.Cache[0].Channel != "live" || body.Cache[0].ReleaseID != 42 ||
		body.Cache[0].MinClientVersion != "1.4.0" ||
		body.Cache[0].SyncedAt != "2026-10-26T08:59:00Z" {
		t.Errorf("cache row = %+v, want live/42/1.4.0 at 08:59Z", body.Cache[0])
	}
}

func TestUpdateGateGetWithNoCacheStoreServesTheDocumentAlone(t *testing.T) {
	f := newUpdateGateFixture(t)
	get, _ := updateGateHandlers(api.UpdateGateDeps{
		Keys:    mustKeys(t, f.keys),
		Store:   f.store,
		Rebuilt: func(context.Context) error { return nil },
	})

	w := f.do(t, get, http.MethodGet, "", "viewer", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET without a cache store = %d, want 200", w.Code)
	}
	// An empty array, not null: the page iterates it without a nil check.
	if !strings.Contains(w.Body.String(), `"cache":[]`) {
		t.Errorf("body = %s, want an empty cache array", w.Body)
	}
}

func TestUpdateGatePutNeedsLiveOps(t *testing.T) {
	f := newUpdateGateFixture(t)
	body := `{"gates":[],"reason":"clearing"}`

	w := f.do(t, f.put, http.MethodPut, body, "viewer", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("viewer PUT = %d, want 403", w.Code)
	}
	if envelopeOf(t, w.Body.Bytes()).Error.Code != "forbidden" {
		t.Errorf("code = %q, want forbidden", envelopeOf(t, w.Body.Bytes()).Error.Code)
	}
	if len(f.store.written) != 0 {
		t.Fatalf("a refused write reached the store %d times", len(f.store.written))
	}

	if w := f.do(t, f.put, http.MethodPut, body, "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous PUT = %d, want 401", w.Code)
	}

	for _, role := range []string{"live_ops", "admin"} {
		if w := f.do(t, f.put, http.MethodPut, body, role, nil); w.Code != http.StatusOK {
			t.Errorf("%s PUT = %d, want 200 (%s)", role, w.Code, w.Body)
		}
	}
	if len(f.store.written) != 2 {
		t.Errorf("%d writes reached the store, want 2", len(f.store.written))
	}
	if f.rebuilt != 2 {
		t.Errorf("%d snapshot rebuilds, want one per accepted write", f.rebuilt)
	}
}

func TestUpdateGatePutClearsEveryGateWithAnEmptyList(t *testing.T) {
	f := newUpdateGateFixture(t)
	f.store.row.Gates = []byte(`[{"channel":"live","platform":"windows","min_version":"1.4.0","store_url":null,"message":{},"enforce":false}]`)

	w := f.do(t, f.put, http.MethodPut, `{"gates":[]}`, "live_ops", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT = %d, want 200 (%s)", w.Code, w.Body)
	}
	if got := string(f.store.written[0].Gates); got != "[]" {
		t.Errorf("stored %s, want the empty list", got)
	}
	// An omitted reason is filled in rather than written empty: the audit trail says why
	// a row exists, and "nobody said" is not an answer a reader can act on.
	if f.store.written[0].Reason != "update gate changed from the admin API" {
		t.Errorf("reason = %q, want the default note", f.store.written[0].Reason)
	}
}

func TestUpdateGatePutStoresTheCanonicalList(t *testing.T) {
	f := newUpdateGateFixture(t)
	body := `{"gates":[` +
		`{"channel":"live","platform":"windows","min_version":"1.4.0","store_url":"https://store.example.com/app",` +
		`"message":{"en":"Please update."},"enforce":true},` +
		`{"channel":"dev","platform":"android","min_version":"1.2.0","store_url":null,"message":{},"enforce":false}],` +
		`"reason":"the store build is out"}`

	w := f.do(t, f.put, http.MethodPut, body, "live_ops", map[string]string{
		"X-Otomo-Actor-Id":   "staff-9",
		"X-Otomo-Actor-Name": "Grace Operator",
	})
	if w.Code != http.StatusOK {
		t.Fatalf("PUT = %d, want 200 (%s)", w.Code, w.Body)
	}
	written := f.store.written[0]
	if written.ActorID != "staff-9" || written.ActorName != "Grace Operator" {
		t.Errorf("actor = %s/%s, want the forwarded operator", written.ActorID, written.ActorName)
	}
	if written.Reason != "the store build is out" {
		t.Errorf("reason = %q, want the body's note", written.Reason)
	}

	stored := string(written.Gates)
	if !strings.HasPrefix(stored, `[{"channel":"dev"`) {
		t.Errorf("stored %s, want the list sorted by channel", stored)
	}
	if strings.Index(stored, `"platform":"android"`) > strings.Index(stored, `"platform":"windows"`) {
		t.Errorf("stored %s, want dev/android before live/windows", stored)
	}
}

// TestUpdateGatePutWithoutAnActorFallsBackToTheKey is the case where the edge does not
// name the person: the audit row still says which credential did it.
func TestUpdateGatePutWithoutAnActorFallsBackToTheKey(t *testing.T) {
	f := newUpdateGateFixture(t)

	if w := f.do(t, f.put, http.MethodPut, `{"gates":[]}`, "live_ops", nil); w.Code != http.StatusOK {
		t.Fatalf("PUT = %d, want 200", w.Code)
	}
	if got := f.store.written[0].ActorID; got != "key:live_ops" {
		t.Errorf("actor = %q, want key:live_ops", got)
	}
}

func TestUpdateGatePutRefusesWhatTheServiceCannotEnforce(t *testing.T) {
	f := newUpdateGateFixture(t)

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			"no gates member at all",
			`{"reason":"x"}`,
			"gates is required",
		},
		{
			"a channel nobody serves",
			`{"gates":[{"channel":"prod","platform":"android","min_version":"1.2.3","message":{},"enforce":false}]}`,
			"channel must be one of dev, staging, live",
		},
		{
			"a platform that is a sentence",
			`{"gates":[{"channel":"live","platform":"Android Devices","min_version":"1.2.3","message":{},"enforce":false}]}`,
			"platform must be a lower-case slug",
		},
		{
			"a version that is not three numbers",
			`{"gates":[{"channel":"live","platform":"android","min_version":"1.2","message":{},"enforce":false}]}`,
			"min_version must be three dot-separated numbers",
		},
		{
			"the same channel and platform twice",
			`{"gates":[{"channel":"live","platform":"android","min_version":"1.2.3","message":{},"enforce":false},` +
				`{"channel":"live","platform":"android","min_version":"1.2.4","message":{},"enforce":false}]}`,
			"named twice",
		},
		{
			"a store URL over plain http",
			`{"gates":[{"channel":"live","platform":"android","min_version":"1.2.3",` +
				`"store_url":"http://store.example.com/app","message":{},"enforce":false}]}`,
			"store_url must be an https URL",
		},
		{
			"a store URL that is not a URL",
			`{"gates":[{"channel":"live","platform":"android","min_version":"1.2.3",` +
				`"store_url":"store","message":{},"enforce":false}]}`,
			"store_url must be an https URL",
		},
		{
			"an enforced gate with nothing to say",
			`{"gates":[{"channel":"live","platform":"android","min_version":"1.2.3","message":{},"enforce":true}]}`,
			"must carry a message",
		},
		{
			"a message longer than the limit",
			`{"gates":[{"channel":"live","platform":"android","min_version":"1.2.3","message":{"en":"` +
				strings.Repeat("x", 501) + `"},"enforce":false}]}`,
			"the limit is 500",
		},
		{
			"a locale tag that is a paragraph",
			`{"gates":[{"channel":"live","platform":"android","min_version":"1.2.3","message":{"` +
				strings.Repeat("t", 36) + `":"hello"},"enforce":false}]}`,
			"longer than 35 characters",
		},
		{
			"a note longer than the audit keeps",
			`{"gates":[],"reason":"` + strings.Repeat("y", 501) + `"}`,
			"reason must be at most 500",
		},
		{
			"a member the document does not have",
			`{"gates":[],"severity":"high"}`,
			"the body could not be read",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := f.do(t, f.put, http.MethodPut, tc.body, "live_ops", nil)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body)
			}
			envelope := envelopeOf(t, w.Body.Bytes())
			if envelope.Error.Code != "validation_failed" {
				t.Errorf("code = %q, want validation_failed", envelope.Error.Code)
			}
			if !strings.Contains(envelope.Error.Message, tc.want) {
				t.Errorf("message = %q, want it to contain %q", envelope.Error.Message, tc.want)
			}
		})
	}
	if len(f.store.written) != 0 {
		t.Fatalf("a refused body reached the store %d times", len(f.store.written))
	}
}

func TestUpdateGateReportsStoreFailures(t *testing.T) {
	f := newUpdateGateFixture(t)

	f.store.readErr = store.ErrNotFound
	w := f.do(t, f.get, http.MethodGet, "", "viewer", nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("missing document = %d, want 503", w.Code)
	}

	f.store.readErr = errors.New("postgres closed")
	if w := f.do(t, f.get, http.MethodGet, "", "viewer", nil); w.Code != http.StatusInternalServerError {
		t.Errorf("broken read = %d, want 500", w.Code)
	}

	f.store.writeErr = errors.New("postgres closed")
	if w := f.do(t, f.put, http.MethodPut, `{"gates":[]}`, "live_ops", nil); w.Code != http.StatusInternalServerError {
		t.Errorf("broken write = %d, want 500", w.Code)
	}

	// A cache that cannot be read is the page's problem, not the document's: it is
	// reported rather than drawn as "nothing is cached", which would read as a lie about
	// the release the gate is enforced beside.
	f.store.readErr = nil
	f.store.cacheErr = errors.New("postgres closed")
	if w := f.do(t, f.get, http.MethodGet, "", "viewer", nil); w.Code != http.StatusInternalServerError {
		t.Errorf("broken cache read = %d, want 500", w.Code)
	}
}

func TestUpdateGatePutOnAHandEditedDocumentIsInternal(t *testing.T) {
	f := newUpdateGateFixture(t)
	f.store.row.Gates = []byte(`[{"channel":`)

	if w := f.do(t, f.get, http.MethodGet, "", "viewer", nil); w.Code != http.StatusInternalServerError {
		t.Errorf("unreadable document = %d, want 500", w.Code)
	}
}
