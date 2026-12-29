package api

// Friend invitations through the real handlers, the real store on Postgres, and Valkey for
// the event streams and the rate limiter. Nothing here is faked: the point of these tests is
// the seams a fake would hide (the policy read per request, the lock order, the notice
// reaching a stream, the counter surviving across calls).
//
// Postgres: the tests run in a schema of their own inside SESSION_TEST_DATABASE_URL's
// database, migrated once and dropped when the package's tests end, so they neither wait for
// nor collide with the store package's tests running in parallel against the same database.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/config"
	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/ratelimit"
	"github.com/otomo-live/otomo/services/session/internal/rules"
	"github.com/otomo-live/otomo/services/session/internal/store"
	"github.com/otomo-live/otomo/services/session/migrations"
)

var (
	inviteSchemaOnce sync.Once
	inviteSchemaURL  string
	inviteSchemaErr  error
	inviteSchema     string
	inviteBaseURL    string
	inviteNameSeq    atomic.Int64
)

func TestMain(m *testing.M) {
	code := m.Run()
	if inviteSchema != "" {
		if db, err := sql.Open("pgx", inviteBaseURL); err == nil {
			_, _ = db.Exec(`DROP SCHEMA IF EXISTS ` + inviteSchema + ` CASCADE`)
			db.Close()
		}
	}
	os.Exit(code)
}

// inviteDB returns a store on the test schema. Like every test that needs Postgres it skips
// when SESSION_TEST_DATABASE_URL is unset, so the verification run checks the skip count is 0.
func inviteDB(t *testing.T) *store.DB {
	t.Helper()
	base := os.Getenv("SESSION_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("SESSION_TEST_DATABASE_URL is not set; skipping the tests that need Postgres")
	}
	inviteSchemaOnce.Do(func() {
		inviteBaseURL = base
		raw, err := sql.Open("pgx", base)
		if err != nil {
			inviteSchemaErr = err
			return
		}
		defer raw.Close()
		var name string
		if err := raw.QueryRow(`select current_database()`).Scan(&name); err != nil {
			inviteSchemaErr = err
			return
		}
		if !strings.Contains(name, "test") {
			inviteSchemaErr = fmt.Errorf("refusing to run against database %q: it must be a test database", name)
			return
		}
		schema := "api_invites_" + strings.ReplaceAll(uuid.NewV7().String(), "-", "")[:20]
		if _, err := raw.Exec(`CREATE SCHEMA ` + schema); err != nil {
			inviteSchemaErr = err
			return
		}
		inviteSchema = schema
		u, err := url.Parse(base)
		if err != nil {
			inviteSchemaErr = err
			return
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		inviteSchemaURL = u.String()

		sqlDB, err := sql.Open("pgx", inviteSchemaURL)
		if err != nil {
			inviteSchemaErr = err
			return
		}
		defer sqlDB.Close()
		goose.SetBaseFS(migrations.FS)
		if err := goose.SetDialect("postgres"); err != nil {
			inviteSchemaErr = err
			return
		}
		inviteSchemaErr = goose.Up(sqlDB, ".")
	})
	if inviteSchemaErr != nil {
		t.Fatalf("test schema: %v", inviteSchemaErr)
	}
	db, err := store.NewPool(t.Context(), config.Config{DatabaseURL: inviteSchemaURL, DBMaxConns: 8})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

type inviteEnv struct {
	t      *testing.T
	db     *store.DB
	evts   *events.Client
	policy *rules.Rules
	h      *Handlers
}

func newInviteEnv(t *testing.T) *inviteEnv {
	t.Helper()
	db := inviteDB(t)
	vurl := os.Getenv("SESSION_TEST_VALKEY_URL")
	if vurl == "" {
		t.Skip("SESSION_TEST_VALKEY_URL is not set; skipping the tests that need Valkey")
	}
	evts, err := events.New(t.Context(), vurl)
	if err != nil {
		t.Fatalf("events.New: %v", err)
	}
	t.Cleanup(evts.Close)
	e := &inviteEnv{t: t, db: db, evts: evts, policy: rules.Defaults()}
	e.h = &Handlers{
		Friends:   db,
		Invites:   db,
		Publisher: evts,
		Limits:    ratelimit.New(evts.Conn()),
		Rules:     rules.Static{R: e.policy},
	}
	// A handler reads the policy on every request, so a test changes it between calls.
	e.h.Rules = policySource{e}
	return e
}

type policySource struct{ e *inviteEnv }

func (p policySource) Current() *rules.Rules { return p.e.policy }

// player makes a profile and returns its id. Each has a unique name, and its rows go with it.
func (e *inviteEnv) player() string {
	e.t.Helper()
	id := uuid.NewV7().String()
	name := fmt.Sprintf("I%d_%d", time.Now().UnixNano()%1e9, inviteNameSeq.Add(1))
	if _, err := e.db.Pool.Exec(e.t.Context(),
		`INSERT INTO player_profile (player_id, display_name, discriminator) VALUES ($1, $2, 7)`, id, name); err != nil {
		e.t.Fatalf("insert profile: %v", err)
	}
	e.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = e.db.Pool.Exec(ctx, `DELETE FROM block WHERE blocker = $1 OR blocked = $1`, id)
		_, _ = e.db.Pool.Exec(ctx, `DELETE FROM friendship WHERE player_lo = $1 OR player_hi = $1`, id)
		_, _ = e.db.Pool.Exec(ctx, `DELETE FROM player_profile WHERE player_id = $1`, id)
	})
	return id
}

// call sends one request as player through the real handlers and the real route table.
func (e *inviteEnv) call(player, method, path, body string) *httptest.ResponseRecorder {
	return e.callPattern(player, method, path, path, body)
}

// callPattern is call for a route with a path value: pattern is the route's, path the request's.
func (e *inviteEnv) callPattern(player, method, pattern, path, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	mux := http.NewServeMux()
	mux.Handle(method+" "+PlayerPrefix+pattern, e.h.For(Route{Method: method, Path: PlayerPrefix + pattern}))
	req := httptest.NewRequest(method, PlayerPrefix+path, strings.NewReader(body))
	req = req.WithContext(auth.WithIdentity(e.t.Context(), &auth.Identity{Subject: player}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

type inviteBody struct {
	Code        string          `json:"code"`
	CreatedAt   time.Time       `json:"created_at"`
	ExpiresAt   json.RawMessage `json:"expires_at"`
	Redemptions int             `json:"redemptions"`
}

func (e *inviteEnv) invite(player string) inviteBody {
	e.t.Helper()
	rec := e.call(player, http.MethodGet, "/friends/invite", "")
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET /friends/invite = %d %s", rec.Code, rec.Body)
	}
	var b inviteBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *inviteEnv) redeem(player, code string) *httptest.ResponseRecorder {
	return e.call(player, http.MethodPost, "/friends/invite/redeem", fmt.Sprintf(`{"code":%q}`, code))
}

func (e *inviteEnv) expect(rec *httptest.ResponseRecorder, status int, code string) {
	e.t.Helper()
	if rec.Code != status || (code != "" && errCode(e.t, rec) != code) {
		e.t.Fatalf("got %d %s, want %d %s", rec.Code, rec.Body, status, code)
	}
}

// friendEvents returns the types and subjects of the friend events in player's stream.
func (e *inviteEnv) friendEvents(player string) []string {
	e.t.Helper()
	evs, _, _, err := e.evts.Read(e.t.Context(), player, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		var p struct {
			PlayerID    string `json:"player_id"`
			DisplayName string `json:"display_name"`
		}
		_ = json.Unmarshal(ev.Payload, &p)
		out = append(out, ev.Type+":"+p.PlayerID)
	}
	return out
}

func (e *inviteEnv) friendIDs(player string) []string {
	e.t.Helper()
	rec := e.call(player, http.MethodGet, "/friends", "")
	var got struct {
		Friends, Incoming, Outgoing []struct {
			PlayerID string `json:"player_id"`
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		e.t.Fatal(err)
	}
	if len(got.Incoming)+len(got.Outgoing) != 0 {
		e.t.Fatalf("pending requests left: %s", rec.Body)
	}
	var ids []string
	for _, f := range got.Friends {
		ids = append(ids, f.PlayerID)
	}
	return ids
}

func TestInviteRoutesAreRegistered(t *testing.T) {
	h := &Handlers{}
	found := 0
	for _, rt := range Routes() {
		if !strings.Contains(rt.Path, "/friends/invite") {
			continue
		}
		found++
		rec := httptest.NewRecorder()
		h.For(rt).ServeHTTP(rec, httptest.NewRequest(rt.Method, rt.Path, nil))
		if rec.Code == http.StatusNotImplemented {
			t.Errorf("%s is still a 501 placeholder", rt.Pattern())
		}
	}
	if found != 3 {
		t.Errorf("%d invite routes in the table, want 3", found)
	}
}

func TestInviteShareRedeemAndBecomeFriends(t *testing.T) {
	e := newInviteEnv(t)
	owner, guest := e.player(), e.player()

	rec := e.call(owner, http.MethodGet, "/friends/invite", "")
	e.expect(rec, http.StatusOK, "")
	var raw map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	if len(raw) != 4 {
		t.Errorf("GET body has keys %v, want code, created_at, expires_at, redemptions", raw)
	}
	if v, ok := raw["expires_at"]; !ok || v != nil {
		t.Errorf("expires_at = %v (present %v), want an explicit null with no ttl", v, ok)
	}
	inv := e.invite(owner)
	if len(inv.Code) != 12 || strings.ContainsAny(inv.Code, "01OIL") || inv.Redemptions != 0 {
		t.Fatalf("invite = %+v", inv)
	}
	if again := e.invite(owner); again.Code != inv.Code || !again.CreatedAt.Equal(inv.CreatedAt) {
		t.Errorf("the second read changed the invite: %+v vs %+v", again, inv)
	}

	// Typed by hand: lower case, hyphens.
	typed := strings.ToLower(inv.Code[:4] + "-" + inv.Code[4:8] + "-" + inv.Code[8:])
	rec = e.redeem(guest, typed)
	e.expect(rec, http.StatusOK, "")
	var friend map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &friend)
	if friend["player_id"] != owner || friend["state"] != "accepted" || friend["since"] == nil ||
		friend["display_name"] == "" || friend["discriminator"] != float64(7) {
		t.Errorf("redeem answered %v, want the owner as a friend entry", friend)
	}
	if _, leaked := friend["code"]; leaked {
		t.Error("the redeem answer carries the code")
	}

	// Friends in both directions, and nothing pending.
	if got := e.friendIDs(guest); len(got) != 1 || got[0] != owner {
		t.Errorf("guest's friends = %v", got)
	}
	if got := e.friendIDs(owner); len(got) != 1 || got[0] != guest {
		t.Errorf("owner's friends = %v", got)
	}
	// The same event an accept sends, to both players, each about the other.
	if got := e.friendEvents(owner); len(got) != 1 || got[0] != events.TypeFriendAccepted+":"+guest {
		t.Errorf("owner's events = %v", got)
	}
	if got := e.friendEvents(guest); len(got) != 1 || got[0] != events.TypeFriendAccepted+":"+owner {
		t.Errorf("guest's events = %v", got)
	}
	if got := e.invite(owner); got.Redemptions != 1 || got.Code != inv.Code {
		t.Errorf("invite after = %+v", got)
	}
}

func TestInviteRedeemIsIdempotent(t *testing.T) {
	e := newInviteEnv(t)
	e.policy.Invites.MaxRedemptions = intPtr(1)
	owner, guest := e.player(), e.player()
	inv := e.invite(owner)
	e.expect(e.redeem(guest, inv.Code), http.StatusOK, "")
	rec := e.redeem(guest, inv.Code)
	e.expect(rec, http.StatusOK, "")
	var friend struct {
		PlayerID string `json:"player_id"`
		State    string `json:"state"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &friend)
	if friend.PlayerID != owner || friend.State != "accepted" {
		t.Errorf("retry answered %s", rec.Body)
	}
	if n := len(e.friendEvents(owner)); n != 1 {
		t.Errorf("the retry published again: owner has %d events", n)
	}
	if got := e.invite(owner); got.Redemptions != 1 {
		t.Errorf("redemptions = %d after a retry", got.Redemptions)
	}
}

func TestInviteRedeemErrors(t *testing.T) {
	e := newInviteEnv(t)
	owner, guest := e.player(), e.player()
	inv := e.invite(owner)

	e.expect(e.redeem(owner, inv.Code), http.StatusBadRequest, "invalid_target")
	e.expect(e.redeem(guest, "23456789ABCD"), http.StatusNotFound, "invite_not_found")
	e.expect(e.redeem(guest, "not a code!"), http.StatusNotFound, "invite_not_found")
	e.expect(e.redeem(guest, "OOOO0000IIII"), http.StatusNotFound, "invite_not_found")
	e.expect(e.call(guest, http.MethodPost, "/friends/invite/redeem", `{"code":"  "}`), http.StatusBadRequest, "invalid_code")
	e.expect(e.call(guest, http.MethodPost, "/friends/invite/redeem", `{}`), http.StatusBadRequest, "invalid_code")
	e.expect(e.call(guest, http.MethodPost, "/friends/invite/redeem", `{"code":"x","extra":1}`), http.StatusBadRequest, "invalid_body")
	e.expect(e.call(guest, http.MethodPost, "/friends/invite/redeem", `nope`), http.StatusBadRequest, "invalid_body")
	e.expect(e.redeem(uuid.NewV7().String(), inv.Code), http.StatusNotFound, "profile_not_found")
	// An unknown code and a real one look the same to a caller who is not the owner.
	unknown, real := e.redeem(guest, "23456789ABCD"), e.call(guest, http.MethodPost, "/friends/invite/redeem", `{"code":"BBBBBBBBBBBB"}`)
	if unknown.Code != real.Code || errCode(t, unknown) != errCode(t, real) {
		t.Error("unknown and malformed codes answer differently")
	}
	if len(e.friendIDs(owner)) != 0 {
		t.Error("a refused redeem made a friend")
	}
}

func TestInviteBlockedEitherWay(t *testing.T) {
	e := newInviteEnv(t)
	owner, blockedByOwner, blocksOwner := e.player(), e.player(), e.player()
	inv := e.invite(owner)

	e.expect(e.callPattern(owner, http.MethodPost, "/blocks/{player_id}", "/blocks/"+blockedByOwner, ""), http.StatusNoContent, "")
	e.expect(e.redeem(blockedByOwner, inv.Code), http.StatusForbidden, "blocked")
	e.expect(e.callPattern(blocksOwner, http.MethodPost, "/blocks/{player_id}", "/blocks/"+owner, ""), http.StatusNoContent, "")
	e.expect(e.redeem(blocksOwner, inv.Code), http.StatusForbidden, "blocked")
	if len(e.friendIDs(owner)) != 0 || e.invite(owner).Redemptions != 0 {
		t.Error("a blocked redeem had an effect")
	}
}

func TestInviteFriendLimit(t *testing.T) {
	e := newInviteEnv(t)
	e.policy.Friends.MaxFriends = 1
	owner, guest, third := e.player(), e.player(), e.player()
	inv := e.invite(owner)
	e.expect(e.redeem(guest, inv.Code), http.StatusOK, "")
	e.expect(e.redeem(third, inv.Code), http.StatusConflict, "friend_limit")
	// And the redeemer's side.
	owner2 := e.player()
	e.expect(e.redeem(guest, e.invite(owner2).Code), http.StatusConflict, "friend_limit")
}

func TestInviteClearsPendingRequests(t *testing.T) {
	e := newInviteEnv(t)
	owner, guest := e.player(), e.player()
	var tag struct {
		Name string
	}
	if err := e.db.Pool.QueryRow(t.Context(), `SELECT display_name FROM player_profile WHERE player_id = $1`, owner).Scan(&tag.Name); err != nil {
		t.Fatal(err)
	}
	e.expect(e.call(guest, http.MethodPost, "/friends/requests", fmt.Sprintf(`{"display_name":%q,"discriminator":7}`, tag.Name)), http.StatusOK, "")
	e.expect(e.redeem(guest, e.invite(owner).Code), http.StatusOK, "")
	if got := e.friendIDs(guest); len(got) != 1 || got[0] != owner { // friendIDs fails on a leftover request
		t.Errorf("guest's friends = %v", got)
	}
	e.expect(e.callPattern(owner, http.MethodPost, "/friends/requests/{player_id}/accept", "/friends/requests/"+guest+"/accept", ""), http.StatusNotFound, "request_not_found")
}

func TestInviteRotate(t *testing.T) {
	e := newInviteEnv(t)
	owner, guest, late := e.player(), e.player(), e.player()
	old := e.invite(owner)
	e.expect(e.redeem(guest, old.Code), http.StatusOK, "")

	rec := e.call(owner, http.MethodPost, "/friends/invite/rotate", "")
	e.expect(rec, http.StatusOK, "")
	var fresh inviteBody
	_ = json.Unmarshal(rec.Body.Bytes(), &fresh)
	if fresh.Code == old.Code || fresh.Redemptions != 0 || len(fresh.Code) != 12 {
		t.Errorf("rotated = %+v", fresh)
	}
	e.expect(e.redeem(late, old.Code), http.StatusNotFound, "invite_not_found")
	if got := e.invite(owner); got.Code != fresh.Code {
		t.Errorf("GET after rotate = %q, want %q", got.Code, fresh.Code)
	}
	e.expect(e.redeem(late, fresh.Code), http.StatusOK, "")
	if len(e.friendIDs(owner)) != 2 {
		t.Error("rotating ended the friendship the old code made")
	}
	// Rotating needs a profile.
	e.expect(e.call(uuid.NewV7().String(), http.MethodPost, "/friends/invite/rotate", ""), http.StatusNotFound, "profile_not_found")
	e.expect(e.call(uuid.NewV7().String(), http.MethodGet, "/friends/invite", ""), http.StatusNotFound, "profile_not_found")
}

func TestInviteTTLPolicy(t *testing.T) {
	e := newInviteEnv(t)
	e.policy.Invites.TTLSeconds = intPtr(3600)
	owner, guest := e.player(), e.player()

	rec := e.call(owner, http.MethodGet, "/friends/invite", "")
	e.expect(rec, http.StatusOK, "")
	var inv struct {
		Code      string     `json:"code"`
		CreatedAt time.Time  `json:"created_at"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &inv)
	if inv.ExpiresAt == nil || !inv.ExpiresAt.Equal(inv.CreatedAt.Add(time.Hour)) {
		t.Fatalf("expires_at = %v, want created_at + 1h (%v)", inv.ExpiresAt, inv.CreatedAt)
	}

	age := func(by time.Duration) {
		if _, err := e.db.Pool.Exec(t.Context(),
			`UPDATE friend_invite SET created_at = created_at - make_interval(secs => $2) WHERE owner_id = $1`, owner, by.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	age(2 * time.Hour)
	e.expect(e.redeem(guest, inv.Code), http.StatusNotFound, "invite_not_found")
	// An expired code is replaced when its owner looks at it.
	if fresh := e.invite(owner); fresh.Code == inv.Code {
		t.Error("an expired invite was shown again")
	}
	// Turning the ttl off revives codes: expiry is policy, read per request.
	age(10 * 365 * 24 * time.Hour)
	e.policy.Invites.TTLSeconds = nil
	e.expect(e.redeem(guest, e.invite(owner).Code), http.StatusOK, "")
}

func TestInviteMaxRedemptionsOverHTTPConcurrently(t *testing.T) {
	e := newInviteEnv(t)
	e.policy.Invites.MaxRedemptions = intPtr(1)
	e.policy.Invites.RedeemRate.Count = 1000
	owner := e.player()
	inv := e.invite(owner)
	const guests = 12
	ids := make([]string, guests)
	for i := range ids {
		ids[i] = e.player()
	}
	codes := make([]int, guests)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			codes[i] = e.redeem(id, inv.Code).Code
		}()
	}
	close(start)
	wg.Wait()
	ok, gone := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusOK:
			ok++
		case http.StatusNotFound:
			gone++
		}
	}
	if ok != 1 || gone != guests-1 {
		t.Fatalf("statuses %v: %d ok, %d not found; want exactly one 200", codes, ok, gone)
	}
	if n := len(e.friendIDs(owner)); n != 1 {
		t.Errorf("owner has %d friends, want 1", n)
	}
	if n := len(e.friendEvents(owner)); n != 1 {
		t.Errorf("owner has %d events, want 1", n)
	}
}

func TestInviteRedeemRateLimit(t *testing.T) {
	e := newInviteEnv(t)
	e.policy.Invites.RedeemRate = rules.RedeemRate{Count: 3, WindowSeconds: 60}
	owner, guesser, other := e.player(), e.player(), e.player()
	inv := e.invite(owner)

	// Wrong guesses count; so does the fourth, even though it is the right code.
	for range 3 {
		e.expect(e.redeem(guesser, "23456789ABCD"), http.StatusNotFound, "invite_not_found")
	}
	rec := e.redeem(guesser, inv.Code)
	e.expect(rec, http.StatusTooManyRequests, "rate_limit_exceeded")
	if ra := rec.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Errorf("Retry-After = %q", ra)
	}
	if len(e.friendIDs(owner)) != 0 {
		t.Error("a rate-limited redeem reached the store")
	}
	// Per player: someone else is unaffected. A malformed code costs an attempt too.
	e.expect(e.redeem(other, "x"), http.StatusNotFound, "invite_not_found")
	e.expect(e.redeem(other, inv.Code), http.StatusOK, "")
	// Reading and rotating are not redeem attempts.
	e.expect(e.call(guesser, http.MethodGet, "/friends/invite", ""), http.StatusOK, "")
	// The policy's rate is read per request.
	e.policy.Invites.RedeemRate = rules.RedeemRate{Count: 1000, WindowSeconds: 60}
	e.expect(e.redeem(guesser, inv.Code), http.StatusOK, "")
}

func TestInviteRedeemRateDefaultIs20AnHour(t *testing.T) {
	e := newInviteEnv(t)
	guesser := e.player()
	for i := range 20 {
		rec := e.redeem(guesser, "23456789ABCD")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("attempt %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	rec := e.redeem(guesser, "23456789ABCD")
	e.expect(rec, http.StatusTooManyRequests, "rate_limit_exceeded")
	secs := rec.Header().Get("Retry-After")
	var n int
	if _, err := fmt.Sscan(secs, &n); err != nil || n < 3500 || n > 3600 {
		t.Errorf("Retry-After = %q, want about an hour", secs)
	}
}

func TestInvitesDisabledByPolicy(t *testing.T) {
	e := newInviteEnv(t)
	owner, guest := e.player(), e.player()
	inv := e.invite(owner)
	e.policy.Invites.Enabled = false
	e.expect(e.call(owner, http.MethodGet, "/friends/invite", ""), http.StatusForbidden, "invites_disabled")
	e.expect(e.call(owner, http.MethodPost, "/friends/invite/rotate", ""), http.StatusForbidden, "invites_disabled")
	e.expect(e.redeem(guest, inv.Code), http.StatusForbidden, "invites_disabled")
	// The ordinary routes are not affected.
	e.expect(e.call(guest, http.MethodGet, "/friends", ""), http.StatusOK, "")
	e.policy.Invites.Enabled = true
	e.expect(e.redeem(guest, inv.Code), http.StatusOK, "")
}

func TestInviteWithoutAStoreIs500(t *testing.T) {
	h := &Handlers{}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/friends/invite"}, {http.MethodPost, "/friends/invite/rotate"}, {http.MethodPost, "/friends/invite/redeem"},
	} {
		rec := partyCall(t, h, t.Context(), c.method, c.path, c.path, `{"code":"23456789ABCD"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%s %s = %d", c.method, c.path, rec.Code)
		}
	}
}

func intPtr(n int) *int { return &n }
