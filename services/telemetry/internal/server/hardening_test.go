package server

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/telemetry/internal/api"
	"github.com/otomo-live/otomo/services/telemetry/internal/limiter"
	"github.com/otomo-live/otomo/services/telemetry/internal/version"
)

func crashWithVersion(v string) string {
	return strings.Replace(crashReport(), `"client_version":"1.4.2"`, `"client_version":"`+v+`"`, 1)
}

// H1: a version the policy does not believe is stored as "unknown" (crashes) or "other" (sessions).
func TestUnbelievedVersionsAreNotStored(t *testing.T) {
	pol, err := version.NewPolicy("", "1.5.0")
	if err != nil {
		t.Fatal(err)
	}
	g := newRig(t, rigOpts{version: pol, schema: eventSchema})
	for _, v := range []string{"99999", "9.9.9", "1.5.1"} {
		body, ct := multipartBody(t, [][2]string{{"report", crashWithVersion(v)}})
		if w := g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, nil); w.Code != 202 {
			t.Fatalf("%s: %d %s", v, w.Code, w.Body)
		}
		if got := g.fake.crashes[len(g.fake.crashes)-1].Report.ClientVersion; got != version.Unknown {
			t.Errorf("%s was stored as %q", v, got)
		}
	}
	body, ct := multipartBody(t, [][2]string{{"report", crashWithVersion("1.4.2")}})
	g.do("POST", "/api/player/telemetry/crash", g.player(), ct, body, nil)
	if got := g.fake.crashes[len(g.fake.crashes)-1].Report.ClientVersion; got != "1.4.2" {
		t.Errorf("a believable version was stored as %q", got)
	}

	sessions := func(v string) string {
		return `{"v":1,"session_id":"` + sessionID + `","events":[{"kind":"session_start","client_version":"` + v + `"}]}`
	}
	for v, want := range map[string]string{"99999": "other", "7.0.0": "other", "1.4.2": "1.4.2"} {
		g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(sessions(v)), nil)
		if got := g.fake.batches[len(g.fake.batches)-1].Batch.Start.ClientVersion; got != want {
			t.Errorf("session version %s stored as %q, want %q", v, got, want)
		}
	}
}

// M2: a rejected batch spends the player's budget, so the parser is not a free probe.
func TestRejectedBatchesSpendTheRateLimit(t *testing.T) {
	g := newRig(t, rigOpts{limit: map[limiter.Scope]limiter.Limit{limiter.ScopeBatch: {RatePerMin: 2, DailyQuota: 1000}}})
	post := func(body string) *httptest.ResponseRecorder {
		return g.do("POST", "/api/player/telemetry/batch", g.player(), "application/json", strings.NewReader(body), nil)
	}
	for i := 0; i < 2; i++ {
		if w := post("{not json"); w.Code != 400 {
			t.Fatalf("garbage %d: %d", i, w.Code)
		}
	}
	good := `{"v":1,"session_id":"` + sessionID + `","events":[]}`
	if w := post(good); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("a valid batch after two rejected ones: %d (the rejected ones must have been charged)", w.Code)
	}
	// An oversize body and a wrong content type are charged too.
	g2 := newRig(t, rigOpts{limit: map[limiter.Scope]limiter.Limit{limiter.ScopeBatch: {RatePerMin: 2, DailyQuota: 1000}}})
	g2.do("POST", "/api/player/telemetry/batch", g2.player(), "text/plain", strings.NewReader("x"), nil)
	g2.do("POST", "/api/player/telemetry/batch", g2.player(), "application/json", strings.NewReader(strings.Repeat("x", 5000)), nil)
	if w := g2.do("POST", "/api/player/telemetry/batch", g2.player(), "application/json", strings.NewReader(good), nil); w.Code != 429 {
		t.Errorf("after a wrong content type and an oversize body: %d", w.Code)
	}
}

func TestBatchesAreConcurrencyLimited(t *testing.T) {
	g := newRig(t, rigOpts{limits: &api.Limits{BatchMaxBytes: 4096, BatchMaxEvents: 50, CrashReportMax: 2048, CrashLogMax: 4096,
		CrashBodyMax: 10240, GroupEventCap: 50, MaxConcurrentBatches: 1}})
	pr, pw := io.Pipe()
	req := httptest.NewRequest("POST", "/api/player/telemetry/batch", pr)
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+g.playerN(1))
	req.Header.Set("Content-Type", "application/json")
	done := make(chan struct{})
	go func() { defer close(done); g.h.ServeHTTP(httptest.NewRecorder(), req) }()
	_, _ = io.WriteString(pw, `{"v":1,`)
	var w *httptest.ResponseRecorder
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if w = g.do("POST", "/api/player/telemetry/batch", g.playerN(2), "application/json", strings.NewReader(batchBody), nil); w.Code == 503 {
			break
		}
	}
	if w.Code != 503 || errCode(t, w) != "busy" {
		t.Fatalf("a second batch while the slot is held: %d %s", w.Code, errCode(t, w))
	}
	_ = pw.CloseWithError(io.ErrUnexpectedEOF)
	<-done
	if w := g.do("POST", "/api/player/telemetry/batch", g.playerN(2), "application/json", strings.NewReader(batchBody), nil); w.Code != 202 {
		t.Errorf("after the slot was freed: %d", w.Code)
	}
}

// M3: a body that trickles is cut off by its own short deadline, and does not hold a slot for the server's
// ten-second read timeout.
func TestASlowBodyIsCutOffQuickly(t *testing.T) {
	g := newRig(t, rigOpts{limits: &api.Limits{BatchMaxBytes: 4096, BatchMaxEvents: 50, CrashReportMax: 2048, CrashLogMax: 4096,
		CrashBodyMax: 10240, GroupEventCap: 50, BodyReadTimeout: 300 * time.Millisecond}})
	srv := httptest.NewServer(g.h)
	defer srv.Close()
	for _, path := range []string{"/api/player/telemetry/batch", "/api/player/telemetry/crash"} {
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		ct := "application/json"
		if strings.HasSuffix(path, "crash") {
			ct = "multipart/form-data; boundary=xyz"
		}
		_, _ = io.WriteString(conn, "POST "+path+" HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer "+g.player()+"\r\nContent-Type: "+ct+"\r\nContent-Length: 2000\r\n\r\n{\"v\":1")
		start := time.Now()
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("%s: no response to a body that never finished: %v", path, err)
		}
		resp.Body.Close()
		conn.Close()
		if resp.StatusCode != http.StatusRequestTimeout || time.Since(start) > 2*time.Second {
			t.Errorf("%s: %d after %v, want 408 within the body deadline", path, resp.StatusCode, time.Since(start))
		}
	}
}

// M3: one crash upload at a time per player, so a few slow accounts cannot hold every slot.
func TestOneCrashUploadAtATimePerPlayer(t *testing.T) {
	g := newRig(t, rigOpts{})
	pr, pw := io.Pipe()
	req := httptest.NewRequest("POST", "/api/player/telemetry/crash", pr)
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+g.playerN(1))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=xyz")
	done := make(chan struct{})
	go func() { defer close(done); g.h.ServeHTTP(httptest.NewRecorder(), req) }()
	_, _ = io.WriteString(pw, "--xyz\r\nContent-Disposition: form-data; name=\"report\"\r\n\r\n{")

	var w *httptest.ResponseRecorder
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		body, ct := multipartBody(t, [][2]string{{"report", crashReport()}})
		if w = g.do("POST", "/api/player/telemetry/crash", g.playerN(1), ct, body, nil); w.Code == 503 {
			break
		}
	}
	if w.Code != 503 || errCode(t, w) != "busy" {
		t.Fatalf("the same player's second upload: %d %s", w.Code, errCode(t, w))
	}
	body, ct := multipartBody(t, [][2]string{{"report", crashReport()}})
	if w := g.do("POST", "/api/player/telemetry/crash", g.playerN(2), ct, body, nil); w.Code != 202 {
		t.Errorf("another player must not be held up: %d", w.Code)
	}
	_ = pw.CloseWithError(io.ErrUnexpectedEOF)
	<-done
}

// H3: one budget for every player together.
func TestGlobalCrashBudget(t *testing.T) {
	g := newRig(t, rigOpts{limit: map[limiter.Scope]limiter.Limit{limiter.ScopeCrashGlobal: {RatePerMin: 100, DailyQuota: 2}}})
	var last *httptest.ResponseRecorder
	for i := 0; i < 3; i++ {
		body, ct := multipartBody(t, [][2]string{{"report", crashReport()}})
		last = g.do("POST", "/api/player/telemetry/crash", g.playerN(i+1), ct, body, nil)
	}
	if last.Code != 429 || errCode(t, last) != "quota_exceeded" || last.Header().Get("Retry-After") == "" {
		t.Fatalf("the third player's report over a global budget of two: %d %s", last.Code, errCode(t, last))
	}
	if len(g.fake.crashes) != 2 {
		t.Errorf("%d stored", len(g.fake.crashes))
	}
}

// H3: a full volume evicts its oldest logs at the high-water mark, so a new log is always accepted.
func TestNewLogsAreAcceptedAtAFullVolumeByEvictingTheOldest(t *testing.T) {
	g := newRig(t, rigOpts{logMax: 1000}) // high water 900
	logText := strings.Repeat("a ", 150)  // 300 bytes
	var ids []string
	for i := 0; i < 8; i++ {
		body, ct := multipartBody(t, [][2]string{{"report", crashReport()}, {"log", logText}})
		w := g.do("POST", "/api/player/telemetry/crash", g.playerN(i+1), ct, body, nil)
		if w.Code != 202 || !strings.Contains(w.Body.String(), `"stored_log":true`) {
			t.Fatalf("upload %d: %d %s (a new log must always be accepted)", i, w.Code, w.Body)
		}
		ids = append(ids, g.fake.crashes[len(g.fake.crashes)-1].EventID.String())
	}
	if used := g.logs.Used(); used > 900 {
		t.Errorf("%d bytes on the volume, over the high-water mark 900", used)
	}
	if len(g.fake.logged) > 3 {
		t.Errorf("the store still claims %d logs", len(g.fake.logged))
	}
	// The newest is there; the oldest is gone.
	files, _ := g.logs.Walk()
	have := map[string]bool{}
	for _, f := range files {
		have[f.ID.String()] = true
	}
	if !have[ids[7]] || have[ids[0]] {
		t.Errorf("newest present %v, oldest present %v", have[ids[7]], have[ids[0]])
	}
}
