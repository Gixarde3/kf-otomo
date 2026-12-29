package api

// The age routes and the export and erasure request routes through the real handlers and the
// real store, on the package's own test schema (inviteDB).

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

type rightsEnv struct {
	t   *testing.T
	db  *store.DB
	h   *Handlers
	mux *http.ServeMux
	now time.Time
}

func newRightsEnv(t *testing.T, trustClient bool) *rightsEnv {
	t.Helper()
	db := inviteDB(t)
	e := &rightsEnv{t: t, db: db, now: time.Now()}
	e.h = &Handlers{
		Ages: db, AgeTrustClient: trustClient,
		DataRequests: db, DataRequestSteps: func(string) []string { return []string{"session", "auth"} },
		EraseCooldown: 72 * time.Hour, ExportCooldown: 24 * time.Hour, ExportInterval: 24 * time.Hour,
		Now: func() time.Time { return e.now },
	}
	e.mux = http.NewServeMux()
	for _, rt := range Routes() {
		e.mux.Handle(rt.Pattern(), e.h.For(rt))
	}
	return e
}

func (e *rightsEnv) call(who *auth.Identity, method, path, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(auth.WithIdentity(e.t.Context(), who))
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return v
}

func rightsCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	return decode[struct {
		Error struct{ Code string } `json:"error"`
	}](t, rec).Error.Code
}

func TestAClientMayOnlyMakeItsAgeStricterByDefault(t *testing.T) {
	e := newRightsEnv(t, false)
	me := &auth.Identity{Subject: uuid.NewV7().String()}

	rec := e.call(me, http.MethodGet, PlayerPrefix+"/me/age", "")
	if rec.Code != http.StatusOK || decode[ageView](t, rec).AgeState != store.AgeUnknown {
		t.Fatalf("GET age = %d %s", rec.Code, rec.Body)
	}
	for _, body := range []string{
		`{"age_state":"verified_adult"}`,
		`{"age_state":"minor","consent":{"granted":true,"by":"guardian"}}`,
		`{"age_state":"unknown"}`,
	} {
		if rec := e.call(me, http.MethodPut, PlayerPrefix+"/me/age", body); rec.Code != http.StatusForbidden || rightsCode(t, rec) != "age_change_forbidden" {
			t.Errorf("PUT %s = %d %s, want 403 age_change_forbidden", body, rec.Code, rec.Body)
		}
	}
	rec = e.call(me, http.MethodPut, PlayerPrefix+"/me/age", `{"age_state":"minor"}`)
	if v := decode[ageView](t, rec); rec.Code != http.StatusOK || v.AgeState != store.AgeMinor || !v.Restricted {
		t.Fatalf("declare minor = %d %s", rec.Code, rec.Body)
	}
	// Once a minor, the client cannot take it back.
	if rec := e.call(me, http.MethodPut, PlayerPrefix+"/me/age", `{"age_state":"unknown"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("minor -> unknown from the client = %d, want 403", rec.Code)
	}
	if rec := e.call(me, http.MethodPut, PlayerPrefix+"/me/age", `{"age_state":"teen"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown state = %d, want 400", rec.Code)
	}
}

func TestATrustedClientRecordsConsentButNotAsStaff(t *testing.T) {
	e := newRightsEnv(t, true)
	me := &auth.Identity{Subject: uuid.NewV7().String()}
	rec := e.call(me, http.MethodPut, PlayerPrefix+"/me/age", `{"age_state":"minor","consent":{"granted":true,"by":"guardian"}}`)
	v := decode[ageView](t, rec)
	if rec.Code != http.StatusOK || v.Restricted || !v.Consent.Granted || v.Consent.By == nil || *v.Consent.By != "guardian" {
		t.Fatalf("trusted consent = %d %s", rec.Code, rec.Body)
	}
	if rec := e.call(me, http.MethodPut, PlayerPrefix+"/me/age", `{"age_state":"minor","consent":{"granted":true,"by":"staff"}}`); rec.Code != http.StatusForbidden {
		t.Fatalf("a client claiming staff consent = %d, want 403", rec.Code)
	}
	if rec := e.call(me, http.MethodPut, PlayerPrefix+"/me/age", `{"age_state":"verified_adult"}`); rec.Code != http.StatusOK {
		t.Fatalf("trusted adult = %d %s", rec.Code, rec.Body)
	}
}

func TestStaffAgeCorrectionNeedsAReasonAndIsAudited(t *testing.T) {
	e := newRightsEnv(t, false)
	player := uuid.NewV7()
	staff := &auth.Identity{Subject: "staff-7", Name: "Op", Roles: []string{"live_ops"}}
	if rec := e.call(staff, http.MethodPut, StaffPrefix+"/players/"+player.String()+"/age", `{"age_state":"minor"}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("no reason = %d, want 422", rec.Code)
	}
	rec := e.call(staff, http.MethodPut, StaffPrefix+"/players/"+player.String()+"/age",
		`{"age_state":"minor","consent":{"granted":true},"reason":"guardian form received"}`)
	v := decode[ageView](t, rec)
	if rec.Code != http.StatusOK || v.Consent.By == nil || *v.Consent.By != "staff" || v.SetBy == nil || *v.SetBy != "staff" {
		t.Fatalf("staff correction = %d %s", rec.Code, rec.Body)
	}
	var n int
	if err := e.db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_log WHERE target = $1 AND action = 'player.age_set'`, player.String()).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit rows = %d, %v", n, err)
	}
}

func TestAPlayersErasureWaitsOutTheCoolDownAndCanBeCancelled(t *testing.T) {
	e := newRightsEnv(t, false)
	me := &auth.Identity{Subject: uuid.NewV7().String()}
	other := &auth.Identity{Subject: uuid.NewV7().String()}

	rec := e.call(me, http.MethodPost, PlayerPrefix+"/me/data-requests", `{"kind":"erase"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST erase = %d %s", rec.Code, rec.Body)
	}
	req := decode[requestView](t, rec)
	if !req.NotBefore.After(e.now.Add(71*time.Hour)) || !req.Cancellable || req.State != store.RequestQueued {
		t.Fatalf("erase request = %+v, want due after the 72 h cool-down", req)
	}
	if req.RequestedBy != "" || req.Steps[0].Outcome != nil {
		t.Fatal("the player's view carries staff fields")
	}
	// The same tap again is the same request.
	if rec := e.call(me, http.MethodPost, PlayerPrefix+"/me/data-requests", `{"kind":"erase"}`); rec.Code != http.StatusOK || decode[requestView](t, rec).RequestID != req.RequestID {
		t.Fatalf("second POST = %d %s", rec.Code, rec.Body)
	}
	// Nobody else can see or cancel it.
	if rec := e.call(other, http.MethodDelete, PlayerPrefix+"/me/data-requests/"+req.RequestID, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("another player's cancel = %d, want 404", rec.Code)
	}
	if rec := e.call(other, http.MethodGet, PlayerPrefix+"/me/data-requests", ""); len(decode[struct{ Items []requestView }](t, rec).Items) != 0 {
		t.Fatalf("another player's list shows %s", rec.Body)
	}
	rec = e.call(me, http.MethodDelete, PlayerPrefix+"/me/data-requests/"+req.RequestID, "")
	if rec.Code != http.StatusOK || decode[requestView](t, rec).State != store.RequestCancelled {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	if rec := e.call(me, http.MethodPost, PlayerPrefix+"/me/data-requests", `{"kind":"forget"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown kind = %d", rec.Code)
	}
}

func TestExportsAreRateLimitedAndTheBundleIsTheOwnersAlone(t *testing.T) {
	e := newRightsEnv(t, false)
	pid := uuid.NewV7()
	me := &auth.Identity{Subject: pid.String()}
	other := &auth.Identity{Subject: uuid.NewV7().String()}

	rec := e.call(me, http.MethodPost, PlayerPrefix+"/me/data-requests", `{"kind":"export"}`)
	req := decode[requestView](t, rec)
	if rec.Code != http.StatusAccepted || !req.NotBefore.After(e.now.Add(23*time.Hour)) || !req.Cancellable {
		t.Fatalf("POST export = %d %s, want due after the 24 h cool-down", rec.Code, rec.Body)
	}
	if rec := e.call(me, http.MethodGet, PlayerPrefix+"/me/data-requests/"+req.RequestID+"/bundle", ""); rec.Code != http.StatusNotFound || rightsCode(t, rec) != "bundle_not_available" {
		t.Fatalf("bundle before it is ready = %d %s", rec.Code, rec.Body)
	}

	// The worker's half, done by hand: claim and finish.
	id := uuid.MustParse(req.RequestID)
	if _, err := e.db.Pool.Exec(t.Context(), `UPDATE data_request SET state = 'running' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	expires := e.now.Add(time.Hour)
	if err := e.db.FinishDataRequest(t.Context(), id, store.RequestDone, []byte(`{"schema_version":1}`), &expires, ""); err != nil {
		t.Fatal(err)
	}
	rec = e.call(me, http.MethodGet, PlayerPrefix+"/me/data-requests/"+req.RequestID+"/bundle", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("bundle = %d %v", rec.Code, rec.Header())
	}
	if rec := e.call(other, http.MethodGet, PlayerPrefix+"/me/data-requests/"+req.RequestID+"/bundle", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("another player's bundle = %d, want 404", rec.Code)
	}

	// A second export inside the interval is refused with how long to wait.
	rec = e.call(me, http.MethodPost, PlayerPrefix+"/me/data-requests", `{"kind":"export"}`)
	if rec.Code != http.StatusTooManyRequests || rightsCode(t, rec) != "data_request_too_soon" || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("second export = %d %s", rec.Code, rec.Body)
	}
	e.now = e.now.Add(25 * time.Hour)
	if rec := e.call(me, http.MethodPost, PlayerPrefix+"/me/data-requests", `{"kind":"export"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("export after the interval = %d %s", rec.Code, rec.Body)
	}
}

func TestStaffQueue(t *testing.T) {
	e := newRightsEnv(t, false)
	player := uuid.NewV7()
	admin := &auth.Identity{Subject: "staff-1", Name: "Admin", Roles: []string{"admin"}}

	if rec := e.call(admin, http.MethodPost, StaffPrefix+"/players/"+player.String()+"/data-requests", `{"kind":"erase"}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("no reason = %d", rec.Code)
	}
	rec := e.call(admin, http.MethodPost, StaffPrefix+"/players/"+player.String()+"/data-requests", `{"kind":"erase","reason":"request by email"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("staff erase = %d %s", rec.Code, rec.Body)
	}
	req := decode[requestView](t, rec)
	if req.Origin != store.OriginStaff || req.NotBefore.After(e.now.Add(time.Second)) || req.RequestedByName != "Admin" || req.Reason != "request by email" {
		t.Fatalf("staff request = %+v, want due now, attributed", req)
	}
	rec = e.call(admin, http.MethodGet, StaffPrefix+"/data-requests?player_id="+player.String(), "")
	page := decode[struct {
		Items      []requestView
		NextCursor *string `json:"next_cursor"`
	}](t, rec)
	if rec.Code != http.StatusOK || len(page.Items) != 1 || page.Items[0].RequestID != req.RequestID {
		t.Fatalf("queue = %d %s", rec.Code, rec.Body)
	}
	if rec := e.call(admin, http.MethodGet, StaffPrefix+"/data-requests/"+req.RequestID, ""); rec.Code != http.StatusOK || len(decode[requestView](t, rec).Steps) != 2 {
		t.Fatalf("one request = %d %s", rec.Code, rec.Body)
	}
	if rec := e.call(admin, http.MethodPost, StaffPrefix+"/data-requests/"+req.RequestID+"/retry", ""); rec.Code != http.StatusConflict {
		t.Fatalf("retry of a queued request = %d, want 409", rec.Code)
	}
	if rec := e.call(admin, http.MethodPost, StaffPrefix+"/data-requests/"+req.RequestID+"/cancel", ""); rec.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	var n int
	if err := e.db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_log WHERE target = $1`, player.String()).Scan(&n); err != nil || n != 2 {
		t.Fatalf("audit rows = %d, %v; want the request and the cancel", n, err)
	}
	if rec := e.call(admin, http.MethodGet, StaffPrefix+"/data-requests?state=bogus", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad state filter = %d", rec.Code)
	}
}

func TestRequestRoutesAnswer503WithoutAStore(t *testing.T) {
	h := &Handlers{}
	mux := http.NewServeMux()
	for _, rt := range Routes() {
		mux.Handle(rt.Pattern(), h.For(rt))
	}
	req := httptest.NewRequest(http.MethodPost, PlayerPrefix+"/me/data-requests", strings.NewReader(`{"kind":"export"}`))
	req = req.WithContext(auth.WithIdentity(t.Context(), &auth.Identity{Subject: uuid.NewV7().String()}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("no store = %d, want 503", rec.Code)
	}
}
