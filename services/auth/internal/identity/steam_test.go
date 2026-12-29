package identity_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/identity"
)

const (
	testSteamID  = "76561197960287930"
	testAppID    = "480"
	testIdentity = "otomo-auth"
	testKey      = "PUBLISHERKEY0123456789ABCDEF"
)

var testTicket = strings.Repeat("0a1b2c3d", 30)

// fakeSteam answers AuthenticateUserTicket with whatever the test sets, and records the
// queries it was sent.
type fakeSteam struct {
	mu      sync.Mutex
	status  int
	body    string
	delay   time.Duration
	queries []map[string]string
}

func (f *fakeSteam) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	q := map[string]string{"path": r.URL.Path}
	for k := range r.URL.Query() {
		q[k] = r.URL.Query().Get(k)
	}
	f.queries = append(f.queries, q)
	status, body, delay := f.status, f.body, f.delay
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func okBody(steamID string, vac, publisher bool) string {
	b, _ := json.Marshal(map[string]any{"response": map[string]any{"params": map[string]any{
		"result": "OK", "steamid": steamID, "ownersteamid": steamID, "vacbanned": vac, "publisherbanned": publisher,
	}}})
	return string(b)
}

type recordingObserver struct {
	mu     sync.Mutex
	checks []string
	calls  int
}

func (o *recordingObserver) ProviderCheck(method, result string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.checks = append(o.checks, method+":"+result)
}

func (o *recordingObserver) ProviderRequest(string, time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls++
}

func newTestSteam(t *testing.T, f *fakeSteam, mutate func(*identity.SteamSettings)) (*identity.Steam, *recordingObserver, *bytes.Buffer) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	settings := identity.SteamSettings{
		APIURL: srv.URL, AppID: testAppID, Key: testKey, Identity: testIdentity,
		Timeout: 2 * time.Second, ReplayWindow: time.Hour,
	}
	if mutate != nil {
		mutate(&settings)
	}
	logs := &bytes.Buffer{}
	s := identity.NewSteam(settings, nil, slog.New(slog.NewJSONHandler(logs, nil)))
	obs := &recordingObserver{}
	s.SetObserver(obs)
	return s, obs, logs
}

func ticketBody(ticket string) json.RawMessage {
	return json.RawMessage(`{"ticket":"` + ticket + `"}`)
}

// design/21 §3.1: a ticket Steam accepts is the subject ("steam", steamid), with the
// SteamID as its display hint and the ticket's SHA-256 as its single-use record. Auth
// sends its own app id, identity string and key, and the ticket, to the right path.
func TestSteamAcceptsATicketSteamAccepts(t *testing.T) {
	f := &fakeSteam{body: okBody(testSteamID, false, false)}
	s, obs, _ := newTestSteam(t, f, nil)

	before := time.Now()
	sub, err := s.Authenticate(context.Background(), ticketBody(testTicket))
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if sub.Method != "steam" || sub.ExternalID != testSteamID || sub.DisplayHint != testSteamID {
		t.Errorf("subject = %+v", sub)
	}
	want := sha256.Sum256([]byte(testTicket))
	if sub.SingleUse == nil || !bytes.Equal(sub.SingleUse.Hash, want[:]) || sub.SingleUse.Method != "steam" {
		t.Fatalf("single use = %+v", sub.SingleUse)
	}
	if exp := sub.SingleUse.ExpiresAt; exp.Before(before.Add(time.Hour)) || exp.After(time.Now().Add(time.Hour)) {
		t.Errorf("single use expires %v, want an hour from now", exp)
	}
	q := f.queries[0]
	if q["path"] != "/ISteamUserAuth/AuthenticateUserTicket/v1/" || q["appid"] != testAppID ||
		q["identity"] != testIdentity || q["key"] != testKey || q["ticket"] != testTicket {
		t.Errorf("Steam was sent %v", q)
	}
	if strings.Join(obs.checks, ",") != "steam:ok" || obs.calls != 1 {
		t.Errorf("observed %v and %d calls", obs.checks, obs.calls)
	}
}

// An upper-case ticket is the same ticket: one replay record, whatever the case.
func TestSteamTicketCaseDoesNotMakeANewTicket(t *testing.T) {
	f := &fakeSteam{body: okBody(testSteamID, false, false)}
	s, _, _ := newTestSteam(t, f, nil)
	lower, err := s.Authenticate(context.Background(), ticketBody(testTicket))
	if err != nil {
		t.Fatal(err)
	}
	upper, err := s.Authenticate(context.Background(), ticketBody(strings.ToUpper(testTicket)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(lower.SingleUse.Hash, upper.SingleUse.Hash) {
		t.Error("the same ticket in upper case has a different replay record")
	}
}

func refusalOf(t *testing.T, err error) *identity.Refusal {
	t.Helper()
	var r *identity.Refusal
	if !errors.As(err, &r) {
		t.Fatalf("err = %v, want a *Refusal", err)
	}
	return r
}

// Every way Steam can say no, and every way it can fail to answer (design/21 §3.1's
// table): a refusal is 401 invalid_credential whatever the check, a ban is 403, and a
// Steam that is down or refuses our key is 503 provider_unavailable with Retry-After.
func TestSteamRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		f      *fakeSteam
		mutate func(*identity.SteamSettings)
		status int
		code   string
		check  string
	}{
		"an error body (a wrong app id or identity, an expired or forged ticket)": {
			f:      &fakeSteam{body: `{"response":{"error":{"errorcode":101,"errordesc":"Invalid ticket"}}}`},
			status: 401, code: "invalid_credential", check: "steam:invalid",
		},
		"a result that is not OK": {
			f:      &fakeSteam{body: `{"response":{"params":{"result":"Denied","steamid":"76561197960287930"}}}`},
			status: 401, code: "invalid_credential", check: "steam:invalid",
		},
		"no params and no error": {
			f:      &fakeSteam{body: `{"response":{}}`},
			status: 401, code: "invalid_credential", check: "steam:invalid",
		},
		"a SteamID that is not 17 digits": {
			f:      &fakeSteam{body: okBody("7656119", false, false)},
			status: 401, code: "invalid_credential", check: "steam:invalid",
		},
		"a 400": {
			f:      &fakeSteam{status: 400, body: "bad request"},
			status: 401, code: "invalid_credential", check: "steam:invalid",
		},
		"a publisher ban": {
			f:      &fakeSteam{body: okBody(testSteamID, false, true)},
			status: 403, code: "provider_banned", check: "steam:banned",
		},
		"a VAC ban, with AUTH_STEAM_REFUSE_VAC_BANNED": {
			f:      &fakeSteam{body: okBody(testSteamID, true, false)},
			mutate: func(s *identity.SteamSettings) { s.RefuseVACBanned = true },
			status: 403, code: "provider_banned", check: "steam:banned",
		},
		"Steam is down": {
			f:      &fakeSteam{status: 503, body: "down"},
			status: 503, code: "provider_unavailable", check: "steam:unavailable",
		},
		"Steam is rate limiting us": {
			f:      &fakeSteam{status: 429},
			status: 503, code: "provider_unavailable", check: "steam:unavailable",
		},
		"Steam refuses the publisher key": {
			f:      &fakeSteam{status: 403, body: "Forbidden"},
			status: 503, code: "provider_unavailable", check: "steam:key_refused",
		},
		"Steam redirects": {
			f:      &fakeSteam{status: 302},
			status: 503, code: "provider_unavailable", check: "steam:unavailable",
		},
		"Steam answers something that is not JSON": {
			f:      &fakeSteam{body: "<html>"},
			status: 503, code: "provider_unavailable", check: "steam:unavailable",
		},
		"Steam is too slow": {
			f:      &fakeSteam{delay: time.Second, body: okBody(testSteamID, false, false)},
			mutate: func(s *identity.SteamSettings) { s.Timeout = 50 * time.Millisecond },
			status: 503, code: "provider_unavailable", check: "steam:unavailable",
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, obs, _ := newTestSteam(t, c.f, c.mutate)
			_, err := s.Authenticate(context.Background(), ticketBody(testTicket))
			r := refusalOf(t, err)
			if r.Status != c.status || r.Code != c.code {
				t.Errorf("refusal = %d %s, want %d %s", r.Status, r.Code, c.status, c.code)
			}
			if (r.Status == 503) != (r.RetryAfter > 0) {
				t.Errorf("Retry-After %v on a %d", r.RetryAfter, r.Status)
			}
			if r.Length != len(testTicket) {
				t.Errorf("length = %d, want %d", r.Length, len(testTicket))
			}
			if strings.Join(obs.checks, ",") != c.check {
				t.Errorf("observed %v, want %s", obs.checks, c.check)
			}
		})
	}
}

// A VAC ban is not refused by default: it is per game family and says nothing about a
// game that does not use VAC.
func TestSteamAllowsAVACBanByDefault(t *testing.T) {
	s, _, _ := newTestSteam(t, &fakeSteam{body: okBody(testSteamID, true, false)}, nil)
	if _, err := s.Authenticate(context.Background(), ticketBody(testTicket)); err != nil {
		t.Fatalf("a VAC-banned player was refused: %v", err)
	}
}

// A body that is not a ticket of the accepted shape is ErrMalformed, and Steam is not
// asked.
func TestSteamMalformedBodies(t *testing.T) {
	f := &fakeSteam{body: okBody(testSteamID, false, false)}
	s, _, _ := newTestSteam(t, f, nil)
	for _, body := range []string{
		`{}`, `{"ticket":null}`, `{"ticket":42}`, `not json`,
		`{"ticket":"` + strings.Repeat("ab", 15) + `"}`,   // too short
		`{"ticket":"` + strings.Repeat("ab", 2049) + `"}`, // too long
		`{"ticket":"` + strings.Repeat("zz", 32) + `"}`,   // not hex
		`{"ticket":"` + strings.Repeat("a", 33) + `"}`,    // odd length
	} {
		if _, err := s.Authenticate(context.Background(), json.RawMessage(body)); !errors.Is(err, identity.ErrMalformed) {
			t.Errorf("%.40s: err = %v, want ErrMalformed", body, err)
		}
	}
	if len(f.queries) != 0 {
		t.Errorf("Steam was asked %d times about malformed bodies", len(f.queries))
	}
}

// design/21 §3.4: without an app id or a key Steam is not configured. Every request is
// 503 provider_not_configured and Steam is never asked; nil is the same provider.
func TestSteamNotConfigured(t *testing.T) {
	f := &fakeSteam{body: okBody(testSteamID, false, false)}
	for name, mutate := range map[string]func(*identity.SteamSettings){
		"no app id": func(s *identity.SteamSettings) { s.AppID = "" },
		"no key":    func(s *identity.SteamSettings) { s.Key = "" },
	} {
		s, obs, _ := newTestSteam(t, f, mutate)
		r := refusalOf(t, func() error { _, err := s.Authenticate(context.Background(), ticketBody(testTicket)); return err }())
		if r.Status != 503 || r.Code != "provider_not_configured" || s.Configured() {
			t.Errorf("%s: %d %s, configured %v", name, r.Status, r.Code, s.Configured())
		}
		if strings.Join(obs.checks, ",") != "steam:not_configured" {
			t.Errorf("%s: observed %v", name, obs.checks)
		}
	}
	var none *identity.Steam
	if _, err := none.Authenticate(context.Background(), ticketBody(testTicket)); refusalOf(t, err).Code != "provider_not_configured" {
		t.Error("a nil provider is not the unconfigured one")
	}
	if len(f.queries) != 0 {
		t.Errorf("Steam was asked %d times while not configured", len(f.queries))
	}
}

// design/21 §6: the provider's own log lines carry neither the ticket, the key, the
// SteamID nor the request URL, on any path, including the outbound failures whose Go
// error would print the URL.
func TestSteamLogsNoSecrets(t *testing.T) {
	for _, f := range []*fakeSteam{
		{body: okBody(testSteamID, false, false)},
		{status: 403},
		{status: 503},
		{body: "<html>"},
		{delay: time.Second},
	} {
		s, _, logs := newTestSteam(t, f, func(s *identity.SteamSettings) { s.Timeout = 50 * time.Millisecond })
		_, _ = s.Authenticate(context.Background(), ticketBody(testTicket))
		for name, secret := range map[string]string{"ticket": testTicket, "key": testKey, "steam id": testSteamID, "url": "AuthenticateUserTicket"} {
			if strings.Contains(logs.String(), secret) {
				t.Errorf("status %d: the log carries the %s: %s", f.status, name, logs.String())
			}
		}
	}
}
