package enforcer

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
)

var (
	start = time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)
	end   = start.Add(30 * time.Minute)
	in    = start.Add(5 * time.Minute)
)

type recorder struct {
	mu                                               sync.Mutex
	decisions, checks, outdated, unmapped, fetchErrs []string
	missing                                          int
	age, offset                                      float64
}

func (r *recorder) add(to *[]string, v string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	*to = append(*to, v)
}
func (r *recorder) Decision(d, reason, class string) { r.add(&r.decisions, d+"/"+reason+"/"+class) }
func (r *recorder) VersionCheck(v string)            { r.add(&r.checks, v) }
func (r *recorder) ClientOutdated(p, l string)       { r.add(&r.outdated, p+"/"+l) }
func (r *recorder) PlatformUnmapped(p string)        { r.add(&r.unmapped, p) }
func (r *recorder) SnapshotMissing()                 { r.mu.Lock(); r.missing++; r.mu.Unlock() }
func (r *recorder) SnapshotFetchError(v string)      { r.add(&r.fetchErrs, v) }
func (r *recorder) SnapshotAge(s float64)            { r.mu.Lock(); r.age = s; r.mu.Unlock() }
func (r *recorder) ClockOffset(s float64)            { r.mu.Lock(); r.offset = s; r.mu.Unlock() }

func snapshot(t *testing.T, m gatepolicy.Maintenance) gatepolicy.Snapshot {
	t.Helper()
	cu, fe := clientgate.Validate(json.RawMessage(`{"latest_version":"1.4.2","min_version":{"default":"1.4.0"},
		"launcher":"custom","action":{"type":"store"},"message":{"default":"Update to keep playing."},
		"support_url":null,"store_links":{"ios":"https://apps.example.com/app"},"steam_appid":null}`))
	if fe != nil {
		t.Fatal(fe)
	}
	return gatepolicy.Snapshot{Schema: 1, Revision: 812, ServerTime: in, Maintenance: m,
		Update: gatepolicy.Update{Channels: map[string]gatepolicy.Channel{"live": {ReleaseID: 42, MinClientVersion: "1.4.0", ClientUpdate: cu}}}}
}

func hard(exempt ...string) gatepolicy.Maintenance {
	s, e := start, end
	return gatepolicy.Maintenance{Mode: gatepolicy.ModeHard, StartsAt: &s, EndsAt: &e, ExemptClasses: exempt,
		Notice: gatepolicy.Notice{ID: "ntc_20261021_abc123", Title: map[string]string{"default": "Scheduled maintenance"},
			Message: map[string]string{"default": "We are back at 09:30 UTC."}}}
}

func warning() gatepolicy.Maintenance {
	m := hard()
	m.Mode = gatepolicy.ModeWarning
	return m
}

func request(version, platform string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/x", nil)
	if version != "" {
		r.Header.Set(clientgate.HeaderVersion, version)
	}
	if platform != "" {
		r.Header.Set(clientgate.HeaderPlatform, platform)
	}
	return r
}

func armed(t *testing.T, version clientgate.Mode, m MaintenanceMode, s gatepolicy.Snapshot) (*Enforcer, *recorder) {
	t.Helper()
	rec := &recorder{}
	e, err := New(Settings{ClientVersion: version, Maintenance: m}, Deps{Metrics: rec, Now: func() time.Time { return in }})
	if err != nil {
		t.Fatal(err)
	}
	e.Set(s)
	return e, rec
}

// TestBothKeysOffChangesNothing is R69: with both keys off a closed service and a dead
// build pass, with no header, while the decision is still counted (R66).
func TestBothKeysOffChangesNothing(t *testing.T) {
	e, rec := armed(t, clientgate.ModeOff, MaintenanceOff, snapshot(t, hard()))
	out := e.Check(request("1.0.0", ""), gatepolicy.ClassSessionWrite, false)
	if out.Blocked || len(out.Headers) != 0 {
		t.Fatalf("got %+v", out)
	}
	if len(rec.decisions) != 1 || rec.decisions[0] != "block/maintenance/session.write" {
		t.Fatalf("what the gate would do is not counted: %v", rec.decisions)
	}
	if len(rec.checks) != 0 {
		t.Fatalf("version checks counted with the key off: %v", rec.checks)
	}
}

// TestEachKeyGovernsItsOwnGate is R59's two keys: one on does not turn on the other.
func TestEachKeyGovernsItsOwnGate(t *testing.T) {
	e, _ := armed(t, clientgate.ModeOff, MaintenanceEnforce, snapshot(t, gatepolicy.Maintenance{Mode: gatepolicy.ModeOff}))
	if out := e.Check(request("1.0.0", ""), gatepolicy.ClassSessionWrite, false); out.Blocked {
		t.Fatalf("the version key is off: %+v", out)
	}
	e, _ = armed(t, clientgate.ModeEnforce, MaintenanceOff, snapshot(t, hard()))
	if out := e.Check(request("1.4.0", ""), gatepolicy.ClassSessionWrite, false); out.Blocked {
		t.Fatalf("the maintenance key is off: %+v", out)
	}
}

// TestHardWindowAnswersTheSpecBody is §11.1's 503, field by field.
func TestHardWindowAnswersTheSpecBody(t *testing.T) {
	e, _ := armed(t, clientgate.ModeEnforce, MaintenanceEnforce, snapshot(t, hard()))
	out := e.Check(request("1.0.0", ""), gatepolicy.ClassSessionWrite, false)
	if !out.Blocked || out.Status != http.StatusServiceUnavailable || out.Code != "maintenance" {
		t.Fatalf("got %+v", out)
	}
	raw, _ := json.Marshal(map[string]any{"message": out.Message, "details": out.Details})
	want := `{"details":{"notice_id":"ntc_20261021_abc123","title":{"default":"Scheduled maintenance"},"message":{"default":"We are back at 09:30 UTC."},"starts_at":"2026-10-21T09:00:00Z","ends_at":"2026-10-21T09:30:00Z","retry_after":60,"snapshot_revision":812},"message":"We are back at 09:30 UTC."}`
	if string(raw) != want {
		t.Fatalf("got  %s\nwant %s", raw, want)
	}
	h := http.Header{}
	out.SetHeaders(h)
	if h.Get("Retry-After") != "60" {
		t.Fatalf("headers %v", h)
	}
}

// TestOutdatedAnswers426WithNoRetryAfter is §11.1's 426, and R12's fallback counted: the
// release's action is store and this platform has no link.
func TestOutdatedAnswers426WithNoRetryAfter(t *testing.T) {
	e, rec := armed(t, clientgate.ModeEnforce, MaintenanceEnforce, snapshot(t, gatepolicy.Maintenance{Mode: gatepolicy.ModeOff}))
	r := request("1.3.8", "windows")
	r.Header.Set(clientgate.HeaderLauncher, "steam")
	out := e.Check(r, gatepolicy.ClassSessionWrite, false)
	if !out.Blocked || out.Status != http.StatusUpgradeRequired || out.Code != "client_outdated" {
		t.Fatalf("got %+v", out)
	}
	if len(out.Headers) != 0 {
		t.Fatalf("a 426 has no Retry-After: %v", out.Headers)
	}
	d := out.Details.(clientgate.Details)
	if d.Reason != "below_minimum" || d.Have != "1.3.8" || d.Minimum != "1.4.0" || d.ClientUpdate.Action.Type != "none" {
		t.Fatalf("details %+v", d)
	}
	if strings.Join(rec.outdated, ",") != "windows/steam" || strings.Join(rec.unmapped, ",") != "windows" {
		t.Fatalf("outdated %v unmapped %v", rec.outdated, rec.unmapped)
	}
	if strings.Join(rec.checks, ",") != "outdated" {
		t.Fatalf("checks %v", rec.checks)
	}
}

// TestWarnLogsTheBlockAndLetsItThrough is R60, and a notice still reaches a client warn
// lets through, because R32 bars one on a 426 only.
func TestWarnLogsTheBlockAndLetsItThrough(t *testing.T) {
	var logs bytes.Buffer
	rec := &recorder{}
	e, err := New(Settings{ClientVersion: clientgate.ModeWarn, Maintenance: MaintenanceEnforce}, Deps{Metrics: rec,
		Now: func() time.Time { return in }, Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
		RequestID: func(context.Context) string { return "req-12345678" }})
	if err != nil {
		t.Fatal(err)
	}
	e.Set(snapshot(t, warning()))
	out := e.Check(request("1.3.8", "windows"), gatepolicy.ClassSessionWrite, false)
	if out.Blocked {
		t.Fatalf("warn refused: %+v", out)
	}
	h := http.Header{}
	out.SetHeaders(h)
	if h.Get(HeaderMaintenance) != "warning" {
		t.Fatalf("the notice was lost: %v", h)
	}
	if strings.Join(rec.outdated, ",") != "windows/unknown" {
		t.Fatalf("outdated %v", rec.outdated)
	}
	for _, want := range []string{"client_outdated (warn, let through)", `"have":"1.3.8"`, `"request_id":"req-12345678"`} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log %q has no %q", logs.String(), want)
		}
	}
}

// TestWarnStillLetsMaintenanceBlock: warn softens the update gate alone.
func TestWarnStillLetsMaintenanceBlock(t *testing.T) {
	e, _ := armed(t, clientgate.ModeWarn, MaintenanceEnforce, snapshot(t, hard()))
	if out := e.Check(request("1.3.8", ""), gatepolicy.ClassSessionWrite, false); !out.Blocked || out.Code != "maintenance" {
		t.Fatalf("got %+v", out)
	}
}

// TestWarningHeadersAreTheSpecsAndASCII is §11.1 and R33: exempt classes get them too
// (R24), and a title that is not ASCII loses its other characters rather than producing
// an illegal header.
func TestWarningHeadersAreTheSpecsAndASCII(t *testing.T) {
	m := hard("session.read")
	m.Notice.Title = map[string]string{"default": "定期 Maintenance\r\nX-Evil: 1 " + strings.Repeat("a", 300)}
	e, _ := armed(t, clientgate.ModeEnforce, MaintenanceEnforce, snapshot(t, m))
	out := e.Check(request("1.4.0", ""), gatepolicy.ClassSessionRead, false)
	if out.Blocked {
		t.Fatalf("exempt class refused: %+v", out)
	}
	h := http.Header{}
	out.SetHeaders(h)
	if h.Get(HeaderMaintenance) != "warning" || h.Get(HeaderNoticeID) != "ntc_20261021_abc123" {
		t.Fatalf("headers %v", h)
	}
	title := h.Get(HeaderNoticeTitle)
	if len(title) == 0 || len(title) > maxHeaderValue || strings.ContainsAny(title, "\r\n") {
		t.Fatalf("title %q", title)
	}
}

// TestNeverGatedClassesPassWithNoSnapshot is R36: the class is checked before the snapshot
// is consulted, so a gateway with no snapshot still serves the manifest, and an enforcer
// asking about them is not "missing" anything.
func TestNeverGatedClassesPassWithNoSnapshot(t *testing.T) {
	rec := &recorder{}
	e, err := New(Settings{ClientVersion: clientgate.ModeEnforce, Maintenance: MaintenanceEnforce}, Deps{Metrics: rec})
	if err != nil {
		t.Fatal(err)
	}
	e.settings.SnapshotURL = "http://ops:8081/internal/ops/snapshot"
	if out := e.Check(request("", ""), gatepolicy.ClassPatchRead, false); out.Blocked {
		t.Fatalf("got %+v", out)
	}
	if rec.missing != 0 {
		t.Fatalf("missing %d", rec.missing)
	}
}

// TestAnUnarmedEnforcerGatesNothingAndCountsIt is the cold-start rule (§15, R46).
func TestAnUnarmedEnforcerGatesNothingAndCountsIt(t *testing.T) {
	rec := &recorder{}
	e, err := New(Settings{ClientVersion: clientgate.ModeEnforce, Maintenance: MaintenanceEnforce}, Deps{Metrics: rec})
	if err != nil {
		t.Fatal(err)
	}
	e.settings.SnapshotURL = "http://ops:8081/internal/ops/snapshot"
	if out := e.Check(request("1.0.0", ""), gatepolicy.ClassSessionWrite, false); out.Blocked {
		t.Fatalf("got %+v", out)
	}
	if rec.missing != 1 || strings.Join(rec.checks, ",") != "unchecked" {
		t.Fatalf("missing %d checks %v", rec.missing, rec.checks)
	}
}

// TestStaffPass is R31's second rule through the enforcer.
func TestStaffPass(t *testing.T) {
	e, _ := armed(t, clientgate.ModeEnforce, MaintenanceEnforce, snapshot(t, hard()))
	if out := e.Check(request("", ""), gatepolicy.ClassSessionWrite, true); out.Blocked {
		t.Fatalf("got %+v", out)
	}
}

// opsStub serves a snapshot the test can change, with the real ETag rule.
type opsStub struct {
	mu     sync.Mutex
	body   []byte
	etag   string
	status int
	hits   atomic.Int32
	inm    atomic.Value
	inst   atomic.Value
	auth   atomic.Value
}

func (o *opsStub) set(t *testing.T, s gatepolicy.Snapshot) {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.body, o.etag, o.status = raw, etagFor(s.Revision), http.StatusOK
}

func (o *opsStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.hits.Add(1)
	o.inm.Store(r.Header.Get("If-None-Match"))
	o.inst.Store(r.Header.Get(HeaderInstance))
	o.auth.Store(r.Header.Get("Authorization"))
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.status != http.StatusOK {
		w.WriteHeader(o.status)
		return
	}
	w.Header().Set("ETag", o.etag)
	if r.Header.Get("If-None-Match") == o.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(o.body)
}

func fetching(t *testing.T, now func() time.Time) (*Enforcer, *opsStub, *recorder) {
	t.Helper()
	stub := &opsStub{status: http.StatusOK}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	key := filepath.Join(t.TempDir(), "ops_gateway.key")
	if err := os.WriteFile(key, []byte("s3cret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	e, err := New(Settings{SnapshotURL: srv.URL, KeyPath: key, ClientVersion: clientgate.ModeEnforce, Maintenance: MaintenanceEnforce},
		Deps{Metrics: rec, Client: srv.Client(), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return e, stub, rec
}

// TestFetchPresentsTheKeyAndHoldsTheETag is R7 and R46 from the consumer's side.
func TestFetchPresentsTheKeyAndHoldsTheETag(t *testing.T) {
	e, stub, _ := fetching(t, func() time.Time { return in })
	stub.set(t, snapshot(t, hard()))
	if err := e.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := stub.auth.Load(); got != "Bearer s3cret-key" {
		t.Fatalf("auth %q", got)
	}
	if e.Revision() != 812 {
		t.Fatalf("revision %d", e.Revision())
	}
	if err := e.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := stub.inm.Load(); got != `"812"` {
		t.Fatalf("If-None-Match %q", got)
	}
	if e.Revision() != 812 {
		t.Fatalf("a 304 lost the snapshot: %d", e.Revision())
	}
}

// TestFetchNamesTheReplica: ops shows each replica's held revision apart by the
// hostname the poll carries.
func TestFetchNamesTheReplica(t *testing.T) {
	e, stub, _ := fetching(t, func() time.Time { return in })
	stub.set(t, snapshot(t, hard()))
	if err := e.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		t.Skip("no hostname")
	}
	if got := stub.inst.Load(); got != host {
		t.Fatalf("%s %q, want %q", HeaderInstance, got, host)
	}
}

// TestAFailedFetchKeepsTheGateClosed is §15's second row: maintenance does not silently
// lift while players are blocked, whichever way ops failed.
func TestAFailedFetchKeepsTheGateClosed(t *testing.T) {
	e, stub, rec := fetching(t, func() time.Time { return in })
	stub.set(t, snapshot(t, hard()))
	if err := e.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}

	stub.mu.Lock()
	stub.status = http.StatusInternalServerError
	stub.mu.Unlock()
	if err := e.Fetch(context.Background()); err == nil {
		t.Fatal("a 500 reported no error")
	}
	stub.mu.Lock()
	stub.status, stub.body, stub.etag = http.StatusOK, []byte(`{"schema":1`), `"900"`
	stub.mu.Unlock()
	if err := e.Fetch(context.Background()); err == nil {
		t.Fatal("bad json reported no error")
	}
	if out := e.Check(request("1.4.0", ""), gatepolicy.ClassSessionWrite, false); !out.Blocked {
		t.Fatalf("the gate lifted: %+v", out)
	}
	if strings.Join(rec.fetchErrs, ",") != "status,bad_json" {
		t.Fatalf("errors %v", rec.fetchErrs)
	}
}

// TestALowerRevisionIsIgnored is R6: ops restored from a backup does not roll an enforcer
// back.
func TestALowerRevisionIsIgnored(t *testing.T) {
	e, stub, rec := fetching(t, func() time.Time { return in })
	stub.set(t, snapshot(t, hard()))
	if err := e.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	older := snapshot(t, gatepolicy.Maintenance{Mode: gatepolicy.ModeOff})
	older.Revision = 700
	stub.set(t, older)
	if err := e.Fetch(context.Background()); err == nil {
		t.Fatal("a regression reported no error")
	}
	if e.Revision() != 812 || strings.Join(rec.fetchErrs, ",") != "revision_regression" {
		t.Fatalf("revision %d errors %v", e.Revision(), rec.fetchErrs)
	}
}

// TestClockOffsetCorrectsAndClamps is R8: a small skew moves the boundary to ops's clock,
// and beyond the clamp a wrong ops clock moves it by no more than the clamp.
func TestClockOffsetCorrectsAndClamps(t *testing.T) {
	cases := []struct {
		name    string
		local   time.Time // the enforcer's clock
		ops     time.Time // server_time
		blocked bool
	}{
		// 08:59:30 here, 09:00:30 at ops: inside the window once corrected.
		{"a slow clock agrees with ops", start.Add(-30 * time.Second), start.Add(30 * time.Second), true},
		// Six hours ahead would be inside the window; the clamp holds it 5 minutes ahead.
		{"a wrong ops clock is clamped", start.Add(-6 * time.Hour), start, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, stub, rec := fetching(t, func() time.Time { return c.local })
			s := snapshot(t, hard())
			s.ServerTime = c.ops
			stub.set(t, s)
			if err := e.Fetch(context.Background()); err != nil {
				t.Fatal(err)
			}
			if out := e.Check(request("1.4.0", ""), gatepolicy.ClassSessionWrite, false); out.Blocked != c.blocked {
				t.Fatalf("got %+v", out)
			}
			if want := c.ops.Sub(c.local).Seconds(); rec.offset != want {
				t.Fatalf("gauge %v, want the true distance %v", rec.offset, want)
			}
		})
	}
}

// TestRunReportsAgeAndKeepsFetching is R46's loop, and a held snapshot stays in use past
// GATE_SNAPSHOT_MAX_AGE (§15).
func TestRunReportsAgeAndKeepsFetching(t *testing.T) {
	var clock atomic.Int64
	clock.Store(in.UnixNano())
	e, stub, rec := fetching(t, func() time.Time { return time.Unix(0, clock.Load()) })
	e.settings.Refresh = 5 * time.Millisecond
	stub.set(t, snapshot(t, hard()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	deadline := time.After(5 * time.Second)
	for stub.hits.Load() < 3 {
		select {
		case <-deadline:
			t.Fatal("Run stopped fetching")
		case <-time.After(time.Millisecond):
		}
	}
	age := func() float64 {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.age
	}
	failures := func() int {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return len(rec.fetchErrs)
	}
	stub.mu.Lock()
	stub.status = http.StatusBadGateway
	stub.mu.Unlock()
	// Move the clock only once a failed fetch has been observed. A 304 sets the held
	// snapshot's fetched time to Now() when the enforcer reads it (a 304 after a failure is
	// fresh data, and correctly resets the age), so a fetch that was in flight when the status
	// changed could land after the clock moved and leave the age at 0 for good. Run fetches one
	// at a time, so by the time a failure is recorded every fetch that started before the
	// status flipped has finished, and the stub answers 502 from then on: nothing can touch
	// fetched again.
	for failures() < 1 {
		select {
		case <-deadline:
			t.Fatalf("no failed fetch was observed: %d fetches", stub.hits.Load())
		case <-time.After(time.Millisecond):
		}
	}
	clock.Add(int64(10 * time.Minute))
	// Then wait for what is claimed: the age grows to the 10 minutes the clock moved, and
	// fetching continues past it. The hit count is taken after the advance, so these are
	// fetches that began after it.
	want := stub.hits.Load() + 2
	for stub.hits.Load() < want || age() < 590 {
		select {
		case <-deadline:
			t.Fatalf("after 5 s of failing fetches: %d fetches, age %v", stub.hits.Load(), age())
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	<-done
	if out := e.Check(request("1.4.0", ""), gatepolicy.ClassSessionWrite, false); !out.Blocked {
		t.Fatalf("a stale snapshot was dropped: %+v", out)
	}
}

// TestNewRefusesAKeyItCannotRead: the alternative is a process that looks enforced and
// never holds a snapshot.
func TestNewRefusesAKeyItCannotRead(t *testing.T) {
	if _, err := New(Settings{SnapshotURL: "http://ops", KeyPath: filepath.Join(t.TempDir(), "missing")}, Deps{}); err == nil {
		t.Fatal("no error")
	}
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Settings{SnapshotURL: "http://ops", KeyPath: empty}, Deps{}); err == nil {
		t.Fatal("no error for an empty key")
	}
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestSettingsFromEnv(t *testing.T) {
	s, problems := SettingsFromEnv(env(nil))
	if len(problems) != 0 || s.ClientVersion != clientgate.ModeOff || s.Maintenance != MaintenanceOff ||
		s.Refresh != 30*time.Second || s.MaxAge != 300*time.Second || s.ClockOffsetMax != 300*time.Second {
		t.Fatalf("defaults %+v %v", s, problems)
	}
	s, problems = SettingsFromEnv(env(map[string]string{"GATE_SNAPSHOT_URL": "http://ops:8081/internal/ops/snapshot",
		"GATE_SERVICE_KEY_PATH": "/k", "GATE_ENFORCE_CLIENT_VERSION": "warn", "GATE_ENFORCE_MAINTENANCE": "enforce", "GATE_SNAPSHOT_REFRESH": "5s"}))
	if len(problems) != 0 || s.ClientVersion != clientgate.ModeWarn || s.Maintenance != MaintenanceEnforce || s.Refresh != 5*time.Second {
		t.Fatalf("set %+v %v", s, problems)
	}
	for name, vars := range map[string]map[string]string{
		"bad version mode":        {"GATE_ENFORCE_CLIENT_VERSION": "on"},
		"maintenance has no warn": {"GATE_ENFORCE_MAINTENANCE": "warn"},
		"enforcing with no url":   {"GATE_ENFORCE_MAINTENANCE": "enforce"},
		"warning with no url":     {"GATE_ENFORCE_CLIENT_VERSION": "warn"},
		"url with no key":         {"GATE_SNAPSHOT_URL": "http://ops:8081/x"},
		"relative url":            {"GATE_SNAPSHOT_URL": "ops/x", "GATE_SERVICE_KEY_PATH": "/k"},
		"bad duration":            {"GATE_SNAPSHOT_REFRESH": "soon"},
		"zero duration":           {"GATE_SNAPSHOT_MAX_AGE": "0s"},
	} {
		if _, problems := SettingsFromEnv(env(vars)); len(problems) == 0 {
			t.Errorf("%s: no problem reported", name)
		}
	}
}
