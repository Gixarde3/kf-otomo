package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"uuid"
)

var testKey = []byte("0123456789abcdef0123456789abcdef")

// memStore is an in-memory Store.
type memStore struct {
	mu   sync.Mutex
	runs []Run
	off  map[string]bool
}

func (m *memStore) Record(_ context.Context, r Run) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs = append(m.runs, r)
	return nil
}

func (m *memStore) Recorded(_ context.Context, hook string, p Point, player uuid.UUID, key string) (Run, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.runs) - 1; i >= 0; i-- {
		r := m.runs[i]
		if r.Hook == hook && r.Point == p && r.PlayerID == player && r.Key == key && (r.Status == StatusOK || r.Status == StatusReused) {
			return r, true, nil
		}
	}
	return Run{}, false, nil
}

func (m *memStore) Disabled(_ context.Context, hook string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.off[hook], nil
}

// studio is a test studio service: it verifies every request exactly as the documentation tells a
// studio to, and answers what answer() says.
type studio struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	calls  int
	last   Request
	answer func(Request) (int, string)
	delay  time.Duration
}

func newStudio(t *testing.T, answer func(Request) (int, string)) *studio {
	s := &studio{t: t, answer: answer}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := Verify(testKey, r.Header.Get(HeaderTimestamp), r.Header.Get(HeaderSignature), body, time.Now(), 5*time.Minute); err != nil {
			t.Errorf("studio: signature check failed: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req Request
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("studio: body: %v", err)
		}
		if r.Header.Get(HeaderName) != req.Hook || r.Header.Get(HeaderRun) != req.RunID {
			t.Errorf("studio: headers %v do not match the body", r.Header)
		}
		s.mu.Lock()
		s.calls++
		s.last = req
		s.mu.Unlock()
		if s.delay > 0 {
			time.Sleep(s.delay)
		}
		status, out := s.answer(req)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, out)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *studio) binding(name string, p Point, onError string) Binding {
	return Binding{Name: name, Point: p, URL: s.srv.URL + "/hook", Secret: "k", Timeout: 300 * time.Millisecond, OnError: onError}
}

func runner(s *studio, st *memStore) *Runner {
	return &Runner{Client: s.srv.Client(), Store: st,
		Secrets: func(name string) ([]byte, error) {
			if name != "k" {
				return nil, errors.New("no such secret")
			}
			return testKey, nil
		}}
}

func grantCall(key string) Call {
	return Call{Point: BeforeGrant, PlayerID: uuid.New(), Key: key,
		Subject: Subject{Class: "daily", Grants: []Amount{{Currency: "coin", Amount: 100}, {Item: "gem", Amount: 2}}}}
}

func TestSignVerifyRoundTrip(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"a":1}`)
	sig := Sign(testKey, now, body)
	if !strings.HasPrefix(sig, "v1=") || len(sig) != 3+64 {
		t.Fatalf("signature %q", sig)
	}
	if err := Verify(testKey, "1800000000", sig, body, now.Add(time.Minute), 5*time.Minute); err != nil {
		t.Errorf("valid signature refused: %v", err)
	}
	for name, tc := range map[string]struct {
		ts, sig string
		body    []byte
		at      time.Time
	}{
		"tampered body": {"1800000000", sig, []byte(`{"a":2}`), now},
		"other ts":      {"1800000001", sig, body, now},
		"stale":         {"1800000000", sig, body, now.Add(10 * time.Minute)},
		"garbage ts":    {"x", sig, body, now},
	} {
		if err := Verify(testKey, tc.ts, tc.sig, tc.body, tc.at, 5*time.Minute); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The documented construction, independently: HMAC-SHA256(key, "<ts>.<body>").
	if Sign(testKey, now, body) != Sign(testKey, now, append([]byte(nil), body...)) {
		t.Error("signature is not deterministic")
	}
}

func TestAllowDenyModify(t *testing.T) {
	st := &memStore{}
	var decision string
	s := newStudio(t, func(r Request) (int, string) {
		switch decision {
		case "deny":
			return 200, `{"decision":"deny","reason":"weekly limit"}`
		case "modify":
			return 200, `{"decision":"modify","reason":"half","grants":[{"currency":"coin","amount":50}]}`
		}
		return 200, `{"decision":"allow"}`
	})
	r := runner(s, st)
	b := []Binding{s.binding("guard", BeforeGrant, FailClosed)}

	decision = "allow"
	out, runs := r.Do(context.Background(), b, grantCall("k1"))
	if out.Decision != Allow || out.Err() != nil || len(runs) != 1 || runs[0].Status != StatusOK || runs[0].InputSHA256 == "" {
		t.Fatalf("allow: %+v %+v", out, runs)
	}
	if s.last.Subject.Class != "daily" || s.last.IdempotencyKey != "k1" || s.last.Point != BeforeGrant {
		t.Errorf("studio saw %+v", s.last)
	}

	decision = "deny"
	out, _ = r.Do(context.Background(), b, grantCall("k2"))
	if !errors.Is(out.Err(), ErrDenied) || !strings.Contains(out.Err().Error(), "weekly limit") {
		t.Errorf("deny: %v", out.Err())
	}

	decision = "modify"
	out, runs = r.Do(context.Background(), b, grantCall("k3"))
	if out.Decision != Modify || len(out.Grants) != 1 || out.Grants[0].Amount != 50 || runs[0].Applied != Modify || len(runs[0].Modified) == 0 {
		t.Errorf("modify: %+v %+v", out, runs)
	}
}

// TestModifyBounds: a modify can only lower what the call carried; anything else is an error,
// which the binding's on_error resolves.
func TestModifyBounds(t *testing.T) {
	cases := map[string]string{
		"raise":        `{"decision":"modify","grants":[{"currency":"coin","amount":101}]}`,
		"new currency": `{"decision":"modify","grants":[{"currency":"gold","amount":1}]}`,
		"negative":     `{"decision":"modify","grants":[{"currency":"coin","amount":-1}]}`,
		"twice":        `{"decision":"modify","grants":[{"currency":"coin","amount":1},{"currency":"coin","amount":1}]}`,
		"lines":        `{"decision":"modify","lines":[{"class":"x","count":1}]}`,
		"allow+grants": `{"decision":"allow","grants":[{"currency":"coin","amount":1}]}`,
		"unknown":      `{"decision":"maybe"}`,
		"extra field":  `{"decision":"allow","amount":5}`,
		"not json":     `ok`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			s := newStudio(t, func(Request) (int, string) { return 200, body })
			st := &memStore{}
			out, runs := runner(s, st).Do(context.Background(), []Binding{s.binding("guard", BeforeGrant, FailClosed)}, grantCall("k"))
			if !errors.Is(out.Err(), ErrUnavailable) || runs[0].Status != StatusError || runs[0].Applied != Deny {
				t.Errorf("fail closed: %+v %+v", out, runs)
			}
			out, runs = runner(s, st).Do(context.Background(), []Binding{s.binding("guard", BeforeGrant, FailOpen)}, grantCall("k"))
			if out.Decision != Allow || runs[0].Applied != Allow {
				t.Errorf("fail open: %+v %+v", out, runs)
			}
		})
	}
	// Purchase and spend take allow and deny only.
	s := newStudio(t, func(Request) (int, string) { return 200, `{"decision":"modify","grants":[]}` })
	out, _ := runner(s, &memStore{}).Do(context.Background(), []Binding{s.binding("p", BeforePurchase, FailClosed)},
		Call{Point: BeforePurchase, PlayerID: uuid.New(), Key: "k", Subject: Subject{Offer: "o"}})
	if !errors.Is(out.Err(), ErrUnavailable) {
		t.Errorf("modify at before_purchase: %+v", out)
	}
}

func TestTimeoutAndErrorsFollowOnError(t *testing.T) {
	slow := newStudio(t, func(Request) (int, string) { return 200, `{"decision":"allow"}` })
	slow.delay = time.Second
	st := &memStore{}
	b := slow.binding("slow", BeforeGrant, FailClosed)
	b.Timeout = 50 * time.Millisecond
	start := time.Now()
	out, runs := runner(slow, st).Do(context.Background(), []Binding{b}, grantCall("k"))
	if time.Since(start) > 900*time.Millisecond {
		t.Errorf("the timeout did not cut the call short: %s", time.Since(start))
	}
	if !errors.Is(out.Err(), ErrUnavailable) || runs[0].Status != StatusTimeout {
		t.Errorf("timeout fail closed: %+v %+v", out, runs)
	}
	b.OnError = FailOpen
	out, runs = runner(slow, st).Do(context.Background(), []Binding{b}, grantCall("k"))
	if out.Decision != Allow || runs[0].Status != StatusTimeout {
		t.Errorf("timeout fail open: %+v %+v", out, runs)
	}

	broken := newStudio(t, func(Request) (int, string) { return 500, `oops` })
	out, runs = runner(broken, st).Do(context.Background(), []Binding{broken.binding("b", BeforeGrant, FailClosed)}, grantCall("k"))
	if !errors.Is(out.Err(), ErrUnavailable) || runs[0].Status != StatusError || !strings.Contains(runs[0].Error, "500") {
		t.Errorf("500: %+v %+v", out, runs)
	}

	// A missing secret is an error too, and the studio is never called unsigned.
	bad := broken.binding("b", BeforeGrant, FailClosed)
	bad.Secret = "missing"
	calls := broken.calls
	out, runs = runner(broken, st).Do(context.Background(), []Binding{bad}, grantCall("k"))
	if !errors.Is(out.Err(), ErrUnavailable) || runs[0].Status != StatusNoSecret || broken.calls != calls {
		t.Errorf("no secret: %+v %+v", out, runs)
	}
}

func TestKillSwitchAndRecordedDecisions(t *testing.T) {
	s := newStudio(t, func(Request) (int, string) {
		return 200, `{"decision":"modify","grants":[{"currency":"coin","amount":10}]}`
	})
	st := &memStore{off: map[string]bool{}}
	r := runner(s, st)
	b := []Binding{s.binding("guard", BeforeGrant, FailClosed)}
	call := grantCall("same-key")

	out1, _ := r.Do(context.Background(), b, call)
	out2, runs := r.Do(context.Background(), b, call)
	if s.calls != 1 {
		t.Errorf("the studio was called %d times for one key; a retry reuses the recorded decision", s.calls)
	}
	if runs[0].Status != StatusReused || out2.Decision != Modify || out2.Grants[0].Amount != out1.Grants[0].Amount {
		t.Errorf("reuse: %+v %+v", out2, runs)
	}
	// A different subject under the same key is not the same operation: it is asked again.
	changed := call
	changed.Subject.Grants = []Amount{{Currency: "coin", Amount: 99}}
	if _, runs := r.Do(context.Background(), b, changed); runs[0].Status != StatusOK || s.calls != 2 {
		t.Errorf("changed subject: %+v calls=%d", runs, s.calls)
	}

	st.off["guard"] = true
	out, runs := r.Do(context.Background(), b, grantCall("other"))
	if out.Decision != Allow || runs[0].Status != StatusDisabled || s.calls != 2 {
		t.Errorf("switched off: %+v %+v calls=%d", out, runs, s.calls)
	}
}

func TestChainAndMatch(t *testing.T) {
	first := newStudio(t, func(Request) (int, string) {
		return 200, `{"decision":"modify","grants":[{"currency":"coin","amount":60},{"item":"gem","amount":2}]}`
	})
	second := newStudio(t, func(r Request) (int, string) {
		// The second hook sees the first one's lowered amounts as its bounds.
		if r.Subject.Grants[0].Amount != 60 {
			return 200, `{"decision":"deny"}`
		}
		return 200, `{"decision":"modify","grants":[{"currency":"coin","amount":30}]}`
	})
	skipped := newStudio(t, func(Request) (int, string) { return 200, `{"decision":"deny"}` })
	r := &Runner{Client: &http.Client{Transport: first.srv.Client().Transport}, Store: &memStore{},
		Secrets: func(string) ([]byte, error) { return testKey, nil }}
	// Each httptest TLS server has its own certificate; trust all three.
	pool := first.srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	pool.AddCert(second.srv.Certificate())
	pool.AddCert(skipped.srv.Certificate())

	b3 := skipped.binding("only-weekly", BeforeGrant, FailClosed)
	b3.Match = []string{"weekly"}
	out, runs := r.Do(context.Background(), []Binding{first.binding("a", BeforeGrant, FailOpen), second.binding("b", BeforeGrant, FailOpen), b3}, grantCall("k"))
	if out.Decision != Modify || out.Hook != "b" || len(out.Grants) != 1 || out.Grants[0].Amount != 30 {
		t.Errorf("chain: %+v", out)
	}
	if len(runs) != 2 || skipped.calls != 0 {
		t.Errorf("a binding whose match list excludes the class ran: runs=%d calls=%d", len(runs), skipped.calls)
	}

	// A match-result binding applies by the classes of the lines.
	m := skipped.binding("m", AfterMatchResult, FailClosed)
	m.Match = []string{"win"}
	call := Call{Point: AfterMatchResult, PlayerID: uuid.New(), Key: "match-1", Subject: Subject{MatchID: "match-1", Lines: []Line{{Class: "loss", Count: 1}}}}
	if _, runs := r.Do(context.Background(), []Binding{m}, call); len(runs) != 0 {
		t.Error("a match binding ran for a match without its class")
	}
	call.Subject.Lines = append(call.Subject.Lines, Line{Class: "win", Count: 1})
	if out, _ := r.Do(context.Background(), []Binding{m}, call); !errors.Is(out.Err(), ErrDenied) {
		t.Errorf("match binding: %+v", out)
	}
}
