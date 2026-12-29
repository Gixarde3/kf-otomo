package store_test

import (
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// quotaLogin is a first login for a fresh binding, charged to key with limit per hour.
func quotaLogin(t *testing.T, db *store.DB, ext string, key []byte, limit int, now time.Time) (store.LoginResult, error) {
	t.Helper()
	in := loginInput(t, ext, "req-"+deviceExternalID(t))
	in.Quota = &store.CreateQuota{KeyHash: key, Limit: limit, Now: now}
	return db.Login(t.Context(), in)
}

func budgetCount(t *testing.T, db *store.DB, key []byte) int {
	t.Helper()
	return countWhere(t, db, `SELECT coalesce(sum(count), 0) FROM create_budget WHERE key_hash = $1`, key)
}

// R24: the sixth create in an hour from one address is refused, with the time left in
// the window, and writes nothing: no account, no binding, no family, no charge. A find
// for an existing binding from the same address is never charged and still works.
func TestTheSixthCreateInAnHourIsRefusedAndAFindIsNeverCharged(t *testing.T) {
	db, _ := testDB(t)
	key := tokenHash(t) // the HMAC of one address
	now := time.Now()

	var first string
	for i := range 5 {
		ext := "hmac2:" + deviceExternalID(t)
		res, err := quotaLogin(t, db, ext, key, 5, now)
		if err != nil || !res.Created || res.QuotaExceeded {
			t.Fatalf("create %d = %+v, %v; want created", i+1, res, err)
		}
		if i == 0 {
			first = ext
		}
	}
	sixth := "hmac2:" + deviceExternalID(t)
	res, err := quotaLogin(t, db, sixth, key, 5, now)
	if err != nil {
		t.Fatal(err)
	}
	if !res.QuotaExceeded || res.AccountID != "" || res.FamilyID != "" {
		t.Fatalf("sixth create = %+v, want refused with nothing made", res)
	}
	windowEnd := now.UTC().Truncate(time.Hour).Add(time.Hour)
	if res.RetryAfter <= 0 || res.RetryAfter > time.Until(windowEnd)+time.Second {
		t.Errorf("RetryAfter = %v, want the rest of the window (%v)", res.RetryAfter, time.Until(windowEnd))
	}
	if n := countWhere(t, db, `SELECT count(*) FROM identity_binding WHERE external_id = $1`, sixth); n != 0 {
		t.Error("a refused create left a binding")
	}
	if n := budgetCount(t, db, key); n != 5 {
		t.Errorf("budget = %d after a refusal, want 5", n)
	}

	found, err := quotaLogin(t, db, first, key, 5, now)
	if err != nil || found.Created || found.QuotaExceeded || found.AccountID == "" {
		t.Errorf("a find from the spent address = %+v, %v; want the existing account", found, err)
	}
	if n := budgetCount(t, db, key); n != 5 {
		t.Errorf("budget = %d after a find, want 5: a find must never be charged", n)
	}

	// Another address has its own budget, and the next window starts fresh.
	if res, err := quotaLogin(t, db, "hmac2:"+deviceExternalID(t), tokenHash(t), 5, now); err != nil || !res.Created {
		t.Errorf("another address = %+v, %v; want created", res, err)
	}
	if res, err := quotaLogin(t, db, "hmac2:"+deviceExternalID(t), key, 5, now.Add(time.Hour)); err != nil || !res.Created {
		t.Errorf("the same address an hour later = %+v, %v; want created", res, err)
	}
}

// Ten first logins racing for one new binding create one account and are charged once:
// the losers roll their charge back with everything else, then find the winner's
// binding, which costs nothing.
func TestARaceForOneNewBindingIsChargedOnce(t *testing.T) {
	db, _ := testDB(t)
	key := tokenHash(t)
	ext := "hmac2:" + deviceExternalID(t)
	now := time.Now()

	const n = 10
	results := make([]store.LoginResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		in := loginInput(t, ext, "req-"+deviceExternalID(t))
		in.Quota = &store.CreateQuota{KeyHash: key, Limit: 5, Now: now}
		wg.Go(func() {
			<-start
			results[i], errs[i] = db.Login(t.Context(), in)
		})
	}
	close(start)
	wg.Wait()
	created := 0
	for i := range n {
		if errs[i] != nil || results[i].QuotaExceeded {
			t.Fatalf("login %d = %+v, %v", i, results[i], errs[i])
		}
		if results[i].Created {
			created++
		}
	}
	if created != 1 {
		t.Errorf("%d creates, want 1", created)
	}
	if got := budgetCount(t, db, key); got != 1 {
		t.Errorf("budget = %d, want 1 for one account", got)
	}
}
