package store_test

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// loginEvent is one auth_login_event row as the tests read it back.
type loginEvent struct {
	accountID      *string
	method         string
	outcome        string
	createdAccount bool
	ipHash, uaHash []byte
	requestID      string
}

// eventsFor returns the auth_login_event rows carrying requestID, oldest first.
func eventsFor(t *testing.T, db *store.DB, requestID string) []loginEvent {
	t.Helper()
	rows, err := db.Pool.Query(context.Background(),
		`SELECT account_id::text, method, outcome, created_account, ip_hash, ua_hash, request_id
		 FROM auth_login_event WHERE request_id = $1 ORDER BY event_id`, requestID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []loginEvent
	for rows.Next() {
		var e loginEvent
		if err := rows.Scan(&e.accountID, &e.method, &e.outcome, &e.createdAccount, &e.ipHash, &e.uaHash, &e.requestID); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func loginInput(t *testing.T, ext, requestID string) store.LoginInput {
	t.Helper()
	return store.LoginInput{
		Method:           store.MethodDevice,
		ExternalID:       ext,
		RefreshHash:      tokenHash(t),
		RefreshExpiresAt: time.Now().Add(time.Hour),
		Event: store.LoginEvent{
			IPHash:    bytes.Repeat([]byte{0xa1}, 32),
			UAHash:    bytes.Repeat([]byte{0xb2}, 32),
			RequestID: requestID,
		},
	}
}

func lastLoginAt(t *testing.T, db *store.DB, ext string) *time.Time {
	t.Helper()
	var at *time.Time
	if err := db.Pool.QueryRow(context.Background(),
		`SELECT last_login_at FROM identity_binding WHERE method = $1 AND external_id = $2`,
		store.MethodDevice, ext).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// §5.6: a login writes one auth_login_event in its own transaction, with the account,
// whether this attempt created it, and the hashes it was given, and stamps the binding's
// last_login_at. The refresh family it returns is live.
func TestALoginWritesOneOkEventAndStampsTheBinding(t *testing.T) {
	db, ctx := testDB(t)
	ext := "hmac2:" + deviceExternalID(t)
	reqA, reqB := "req-"+deviceExternalID(t), "req-"+deviceExternalID(t)

	first, err := db.Login(ctx, loginInput(t, ext, reqA))
	if err != nil {
		t.Fatal(err)
	}
	if !first.Created || first.AccountID == "" || first.FamilyID == "" {
		t.Fatalf("first login = %+v, want a created account and a family", first)
	}
	events := eventsFor(t, db, reqA)
	if len(events) != 1 {
		t.Fatalf("first login wrote %d events, want 1", len(events))
	}
	e := events[0]
	if e.accountID == nil || *e.accountID != first.AccountID || e.method != store.MethodDevice ||
		e.outcome != store.EventOK || !e.createdAccount {
		t.Errorf("first event = %+v, want ok, created, for %s", e, first.AccountID)
	}
	if !bytes.Equal(e.ipHash, bytes.Repeat([]byte{0xa1}, 32)) || !bytes.Equal(e.uaHash, bytes.Repeat([]byte{0xb2}, 32)) {
		t.Errorf("the event did not keep the hashes it was given: %x %x", e.ipHash, e.uaHash)
	}
	stamped := lastLoginAt(t, db, ext)
	if stamped == nil {
		t.Fatal("last_login_at was not set on the first login")
	}
	var live int
	if err := db.Pool.QueryRow(ctx,
		`SELECT count(*) FROM refresh_token WHERE family_id = $1 AND account_id = $2 AND NOT revoked`,
		first.FamilyID, first.AccountID).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if live != 1 {
		t.Errorf("the login's family has %d live rows, want 1", live)
	}

	second, err := db.Login(ctx, loginInput(t, ext, reqB))
	if err != nil {
		t.Fatal(err)
	}
	if second.Created || second.AccountID != first.AccountID || second.FamilyID == first.FamilyID {
		t.Errorf("second login = %+v, want the same account, not created, a new family", second)
	}
	if events := eventsFor(t, db, reqB); len(events) != 1 || events[0].createdAccount || events[0].outcome != store.EventOK {
		t.Errorf("second login events = %+v, want one ok event that created nothing", events)
	}
	if again := lastLoginAt(t, db, ext); again == nil || again.Before(*stamped) {
		t.Errorf("last_login_at went from %v to %v on the second login", stamped, again)
	}
}

// R10 inside the login transaction: a legacy binding is rewritten to the new form and
// keeps its account; the event names that account.
func TestALoginConvertsALegacyBindingAndAuditsTheExistingAccount(t *testing.T) {
	db, ctx := testDB(t)
	legacy := deviceExternalID(t)
	account, _, err := db.FindOrCreateAccount(ctx, store.MethodDevice, legacy)
	if err != nil {
		t.Fatal(err)
	}
	newExt := "hmac2:" + deviceExternalID(t)
	in := loginInput(t, newExt, "req-"+deviceExternalID(t))
	in.LegacyExternalID = legacy

	res, err := db.Login(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if res.AccountID != account || res.Created {
		t.Errorf("legacy login = %+v, want account %s, not created", res, account)
	}
	if got := bindingsOf(t, db, account); got != 1 {
		t.Errorf("the account has %d bindings, want the one converted row", got)
	}
	if lastLoginAt(t, db, newExt) == nil {
		t.Error("the converted binding has no last_login_at")
	}
	if events := eventsFor(t, db, in.Event.RequestID); len(events) != 1 || *events[0].accountID != account {
		t.Errorf("legacy login events = %+v", events)
	}
}

// Ten first logins for one binding at once: one account, one creating event, and every
// login its own family and its own ok event. The losers' rolled-back attempts leave no
// account, family or event behind.
func TestConcurrentFirstLoginsAuditOneCreation(t *testing.T) {
	db, ctx := testDB(t)
	ext := "hmac2:" + deviceExternalID(t)
	req := "req-" + deviceExternalID(t)
	before := countOrphanAccounts(t, db)

	const n = 10
	results := make([]store.LoginResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		in := loginInput(t, ext, req)
		wg.Go(func() {
			<-start
			results[i], errs[i] = db.Login(ctx, in)
		})
	}
	close(start)
	wg.Wait()

	families := map[string]bool{}
	created := 0
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("login %d: %v", i, errs[i])
		}
		if results[i].AccountID != results[0].AccountID {
			t.Errorf("login %d got account %s, login 0 got %s", i, results[i].AccountID, results[0].AccountID)
		}
		if results[i].Created {
			created++
		}
		families[results[i].FamilyID] = true
	}
	if created != 1 || len(families) != n {
		t.Errorf("created=%d families=%d, want 1 and %d", created, len(families), n)
	}
	events := eventsFor(t, db, req)
	creating := 0
	for _, e := range events {
		if e.createdAccount {
			creating++
		}
	}
	if len(events) != n || creating != 1 {
		t.Errorf("%d events, %d creating, want %d and 1", len(events), creating, n)
	}
	if got := countOrphanAccounts(t, db) - before; got != 0 {
		t.Errorf("concurrent logins left %d orphan accounts", got)
	}
}

// R7 and the error path: an attempt that never reaches the login transaction is still
// one row, with no account.
func TestARefusedAttemptIsRecordedWithNoAccount(t *testing.T) {
	db, ctx := testDB(t)
	req := "req-" + deviceExternalID(t)
	if err := db.RecordLoginEvent(ctx, store.LoginEvent{
		Method: store.MethodDevice, Outcome: store.EventInvalid,
		IPHash: bytes.Repeat([]byte{1}, 32), RequestID: req,
	}); err != nil {
		t.Fatal(err)
	}
	events := eventsFor(t, db, req)
	if len(events) != 1 || events[0].accountID != nil || events[0].outcome != store.EventInvalid ||
		events[0].createdAccount || events[0].uaHash != nil {
		t.Errorf("refused attempt = %+v, want one invalid row with no account and no UA hash", events)
	}
}

// identity.Resolve with createIfMissing false (01-auth §11.7): a login that may not
// create finds an existing binding as usual, and for a missing one reports NotFound and
// writes nothing at all: no account, no family, no event, no charge.
func TestALoginThatMayNotCreateFindsButNeverCreates(t *testing.T) {
	db, ctx := testDB(t)
	known := "hmac2:" + deviceExternalID(t)
	first, err := db.Login(ctx, loginInput(t, known, "req-"+deviceExternalID(t)))
	if err != nil {
		t.Fatal(err)
	}

	in := loginInput(t, known, "req-"+deviceExternalID(t))
	in.NoCreate = true
	found, err := db.Login(ctx, in)
	if err != nil || found.NotFound || found.Created || found.AccountID != first.AccountID || found.FamilyID == "" {
		t.Errorf("find-only login of a known binding = %+v, %v; want the account and a new family", found, err)
	}

	missing := "hmac2:" + deviceExternalID(t)
	in = loginInput(t, missing, "req-"+deviceExternalID(t))
	in.NoCreate = true
	key := tokenHash(t)
	in.Quota = &store.CreateQuota{KeyHash: key, Limit: 5, Now: time.Now()}
	before := countOrphanAccounts(t, db)
	res, err := db.Login(ctx, in)
	if err != nil || !res.NotFound || res.AccountID != "" || res.FamilyID != "" {
		t.Fatalf("find-only login of a missing binding = %+v, %v; want NotFound and nothing else", res, err)
	}
	if n := countWhere(t, db, `SELECT count(*) FROM identity_binding WHERE external_id = $1`, missing); n != 0 {
		t.Error("a find-only login created a binding")
	}
	if len(eventsFor(t, db, in.Event.RequestID)) != 0 || budgetCount(t, db, key) != 0 || countOrphanAccounts(t, db) != before {
		t.Error("a find-only login that found nothing wrote an event, a charge or an account")
	}
}
