package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// quotaLogins is fakeLogins with the store's creation budget: a create is charged to
// in.Quota.KeyHash and refused once Limit creates were charged; a find is never charged.
type quotaLogins struct {
	*fakeLogins
	mu     sync.Mutex
	budget map[string]int
	inputs []store.LoginInput
}

func (q *quotaLogins) Login(ctx context.Context, in store.LoginInput) (store.LoginResult, error) {
	q.mu.Lock()
	q.inputs = append(q.inputs, in)
	q.accounts.mu.Lock()
	_, known := q.accounts.ids[in.Method+"/"+in.ExternalID]
	q.accounts.mu.Unlock()
	if !known && in.Quota != nil {
		key := string(in.Quota.KeyHash)
		if q.budget[key] >= in.Quota.Limit {
			q.mu.Unlock()
			return store.LoginResult{QuotaExceeded: true, RetryAfter: 1234500 * time.Millisecond}, nil
		}
		q.budget[key]++
	}
	q.mu.Unlock()
	return q.fakeLogins.Login(ctx, in)
}

func newQuotaFixture(t *testing.T, perHour int) (*anonymousFixture, *quotaLogins, *recordedOutcomes) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &anonymousFixture{accounts: &fakeAccounts{}, refresh: newFakeRefresh(), pub: pub, logs: &bytes.Buffer{}}
	f.logins = &fakeLogins{accounts: f.accounts, refresh: f.refresh}
	q := &quotaLogins{fakeLogins: f.logins, budget: map[string]int{}}
	outcomes := &recordedOutcomes{}
	f.handler = api.Anonymous(api.AnonymousDeps{
		Logins: q, Pepper: testPepper(t, 1), LegacyLookup: true, Issuer: testSigner(priv),
		AccessTTL: 15 * time.Minute, RefreshTTL: 720 * time.Hour,
		CreateQuotaPerHour: perHour,
		Logger:             slog.New(slog.NewJSONHandler(f.logs, nil)), Outcomes: outcomes,
	})
	return f, q, outcomes
}

// R24 and §5.7: the sixth new account in an hour from one address is 429 quota_exceeded
// with Retry-After in whole seconds, counted as quota (not invalid), audited as quota
// with no account. The budget is keyed on HMAC(pepper, "ip:" || address), and a login
// for an existing device from the same address still works.
func TestTheSixthCreateFromOneAddressIs429WithRetryAfter(t *testing.T) {
	f, q, outcomes := newQuotaFixture(t, 5)
	const addr = "203.0.113.50:6000"
	var firstDevice string
	for i := range 5 {
		d := newDeviceID(t)
		if i == 0 {
			firstDevice = d
		}
		if w := f.postFrom(`{"device_id":"`+d+`"}`, addr, "sdk"); w.Code != http.StatusOK {
			t.Fatalf("create %d = %d %s", i+1, w.Code, w.Body)
		}
	}
	w := f.postFrom(`{"device_id":"`+newDeviceID(t)+`"}`, addr, "sdk")
	if w.Code != http.StatusTooManyRequests || errorCode(t, w) != "quota_exceeded" {
		t.Fatalf("sixth create = %d %s, want 429 quota_exceeded", w.Code, w.Body)
	}
	if got, err := strconv.Atoi(w.Header().Get("Retry-After")); err != nil || got != 1235 {
		t.Errorf("Retry-After = %q, want the window's remaining 1234.5 s rounded up to 1235", w.Header().Get("Retry-After"))
	}
	if got := outcomes.logins[len(outcomes.logins)-1]; got != api.ResultQuota+"/false" {
		t.Errorf("the refusal was counted as %q, want quota/false", got)
	}
	events := f.logins.recorded()
	last := events[len(events)-1]
	if last.Outcome != store.EventQuota || last.AccountID != "" {
		t.Errorf("the refusal's event = %+v, want quota with no account", last)
	}
	if !bytes.Equal(q.inputs[0].Quota.KeyHash, wantHash(1, "ip", "203.0.113.50")) || q.inputs[0].Quota.Limit != 5 {
		t.Errorf("the budget is keyed on %x limit %d, want HMAC(pepper, \"ip:\" || address) and 5", q.inputs[0].Quota.KeyHash, q.inputs[0].Quota.Limit)
	}

	if w := f.postFrom(`{"device_id":"`+firstDevice+`"}`, addr, "sdk"); w.Code != http.StatusOK {
		t.Errorf("an existing device from the spent address = %d %s, want 200", w.Code, w.Body)
	}
}

// R26: AUTH_CREATE_QUOTA_PER_IP_HOUR=0 charges nothing.
func TestAZeroQuotaChargesNothing(t *testing.T) {
	f, q, _ := newQuotaFixture(t, 0)
	for range 7 {
		if w := f.postFrom(`{"device_id":"`+newDeviceID(t)+`"}`, "203.0.113.51:1", "sdk"); w.Code != http.StatusOK {
			t.Fatalf("create with the quota off = %d %s", w.Code, w.Body)
		}
	}
	for _, in := range q.inputs {
		if in.Quota != nil {
			t.Fatal("a login was charged with the quota off")
		}
	}
}
