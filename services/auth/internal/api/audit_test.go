package api_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// wantHash is HMAC-SHA256(pepper, namespace ":" value) computed independently of the
// handler, for the audit's ip_hash and ua_hash (01-auth §5.6).
func wantHash(seed byte, namespace, value string) []byte {
	mac := hmac.New(sha256.New, bytes.Repeat([]byte{seed}, 32))
	mac.Write([]byte(namespace + ":" + value))
	return mac.Sum(nil)
}

// postFrom posts a login body from a given peer address and User-Agent.
func (f *anonymousFixture) postFrom(body, remoteAddr, userAgent string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/auth/anonymous", strings.NewReader(body))
	r.RemoteAddr = remoteAddr
	r.Header.Set("User-Agent", userAgent)
	f.handler.ServeHTTP(w, r)
	return w
}

// R7: a refused device_id creates no account, binding or refresh family, and writes one
// auth_login_event with outcome invalid and no account.
func TestARefusedDeviceIDWritesOneInvalidEventAndNothingElse(t *testing.T) {
	f := newAnonymousFixture(t)
	w := f.postFrom(`{"device_id":"`+strings.Repeat("a", 43)+`"}`, "198.51.100.7:4000", "otomo-sdk/1.0")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	if len(f.accounts.calls) != 0 || len(f.refresh.families()) != 0 {
		t.Errorf("a refused device_id reached the store: %v", f.accounts.calls)
	}
	events := f.logins.recorded()
	if len(events) != 1 {
		t.Fatalf("%d events, want 1", len(events))
	}
	e := events[0]
	if e.Outcome != store.EventInvalid || e.AccountID != "" || e.CreatedAccount || e.Method != store.MethodDevice {
		t.Errorf("event = %+v, want one invalid device attempt with no account", e)
	}
	if !bytes.Equal(e.IPHash, wantHash(1, "ip", "198.51.100.7")) || !bytes.Equal(e.UAHash, wantHash(1, "ua", "otomo-sdk/1.0")) {
		t.Error("the refused attempt's hashes are not HMAC(pepper, \"ip:\"/\"ua:\" || value)")
	}
}

// §5.6: a body that is not the documented shape is an attempt too.
func TestAMalformedLoginBodyIsAuditedAsInvalid(t *testing.T) {
	f := newAnonymousFixture(t)
	f.post(`{"device":"x"}`)
	if events := f.logins.recorded(); len(events) != 1 || events[0].Outcome != store.EventInvalid {
		t.Errorf("events = %+v, want one invalid", events)
	}
}

// §5.6: each login is one ok event naming the account, with created_account set only
// on the login that made it, and the address and User-Agent as HMACs. A request with
// no User-Agent stores none.
func TestEachLoginIsAuditedOnceWithTheAddressAndUserAgentHashes(t *testing.T) {
	f := newAnonymousFixture(t)
	device := newDeviceID(t)
	body := `{"device_id":"` + device + `"}`
	if w := f.postFrom(body, "203.0.113.9:5555", "otomo-sdk/1.2"); w.Code != http.StatusOK {
		t.Fatalf("first login = %d %s", w.Code, w.Body)
	}
	if w := f.postFrom(body, "[2001:db8::1]:443", ""); w.Code != http.StatusOK {
		t.Fatalf("second login = %d %s", w.Code, w.Body)
	}
	events := f.logins.recorded()
	if len(events) != 2 {
		t.Fatalf("%d events, want 2", len(events))
	}
	first, second := events[0], events[1]
	if first.Outcome != store.EventOK || !first.CreatedAccount || first.AccountID == "" {
		t.Errorf("first event = %+v, want ok and created", first)
	}
	if second.Outcome != store.EventOK || second.CreatedAccount || second.AccountID != first.AccountID {
		t.Errorf("second event = %+v, want ok, not created, same account", second)
	}
	if !bytes.Equal(first.IPHash, wantHash(1, "ip", "203.0.113.9")) || !bytes.Equal(first.UAHash, wantHash(1, "ua", "otomo-sdk/1.2")) {
		t.Error("the first login's hashes are wrong")
	}
	if !bytes.Equal(second.IPHash, wantHash(1, "ip", "2001:db8::1")) || second.UAHash != nil {
		t.Errorf("the second login: ip hash wrong or a UA hash without a User-Agent (%x)", second.UAHash)
	}
}

// §5.6 outcome error: a login the store fails is still one audit row, with no account.
func TestALoginTheStoreFailsIsAuditedAsAnError(t *testing.T) {
	f := newAnonymousFixture(t)
	f.accounts.err = errors.New("postgres: connection refused")
	if w := f.post(`{"device_id":"` + newDeviceID(t) + `"}`); w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if events := f.logins.recorded(); len(events) != 1 || events[0].Outcome != store.EventError || events[0].AccountID != "" {
		t.Errorf("events = %+v, want one error with no account", events)
	}
}
