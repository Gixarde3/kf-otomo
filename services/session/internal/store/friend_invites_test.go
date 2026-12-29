package store

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/events"
)

const noCap = 1000 // a friend limit no test reaches by accident

func mustInvite(t *testing.T, db *DB, owner string, ttl time.Duration) FriendInvite {
	t.Helper()
	inv, err := db.GetFriendInvite(t.Context(), owner, ttl)
	if err != nil {
		t.Fatalf("GetFriendInvite: %v", err)
	}
	return inv
}

// backdate moves an owner's invite into the past, to age it without sleeping.
func backdate(t *testing.T, db *DB, owner string, by time.Duration) {
	t.Helper()
	if _, err := db.Pool.Exec(t.Context(),
		`UPDATE friend_invite SET created_at = created_at - make_interval(secs => $2) WHERE owner_id = $1`,
		owner, by.Seconds()); err != nil {
		t.Fatal(err)
	}
}

func inviteRows(t *testing.T, db *DB, owner string) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(t.Context(), `SELECT count(*) FROM friend_invite WHERE owner_id = $1`, owner).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func friendshipRows(t *testing.T, db *DB, a, b string) int {
	t.Helper()
	lo, hi := pair(a, b)
	var n int
	if err := db.Pool.QueryRow(t.Context(),
		`SELECT count(*) FROM friendship WHERE player_lo = $1 AND player_hi = $2`, lo, hi).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The code is typed by people: the alphabet has no 0, O, 1, I or L, and a typed form with
// case, spaces and hyphens still resolves to the stored one. No database needed.
func TestInviteCodeShape(t *testing.T) {
	seen := map[string]bool{}
	for range 500 {
		code, err := newFriendInviteCode()
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != FriendInviteCodeLength || strings.ContainsAny(code, "01OIL") || seen[code] {
			t.Fatalf("code %q: wrong length, ambiguous symbol, or repeated", code)
		}
		seen[code] = true
		if got, ok := NormalizeFriendInviteCode(strings.ToLower(code[:4] + "-" + code[4:8] + " " + code[8:])); !ok || got != code {
			t.Fatalf("Normalize(typed %q) = %q, %v", code, got, ok)
		}
	}
	for _, bad := range []string{"", "ABC", "0000000000OO", "ABCDEFGHJKMN1", strings.Repeat("A", 11), "ABCDEFGHJKM!"} {
		if got, ok := NormalizeFriendInviteCode(bad); ok {
			t.Errorf("Normalize(%q) = %q, want it refused", bad, got)
		}
	}
}

func TestGetInviteIsCreatedOnceAndStable(t *testing.T) {
	db := testDB(t)
	owner := player(t, db)
	first := mustInvite(t, db, owner, 0)
	if len(first.Code) != FriendInviteCodeLength || first.Redemptions != 0 || first.CreatedAt.IsZero() {
		t.Fatalf("first invite = %+v", first)
	}
	if again := mustInvite(t, db, owner, 0); again != first {
		t.Errorf("second read = %+v, want %+v", again, first)
	}
	if _, err := db.GetFriendInvite(t.Context(), "018f4a3e-0000-7000-8000-00000000dead", 0); !errors.Is(err, ErrProfileNotFound) {
		t.Errorf("a player with no profile = %v, want ErrProfileNotFound", err)
	}
}

// Many first reads at once still make one invite: the owner index and the owner lock.
func TestConcurrentFirstReadsMakeOneInvite(t *testing.T) {
	db := testDB(t)
	owner := player(t, db)
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		codes = map[string]bool{}
	)
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inv, err := db.GetFriendInvite(t.Context(), owner, 0)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			codes[inv.Code] = true
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(codes) != 1 || inviteRows(t, db, owner) != 1 {
		t.Errorf("%d distinct codes and %d rows, want 1 and 1", len(codes), inviteRows(t, db, owner))
	}
}

func TestInviteIndexes(t *testing.T) {
	db := testDB(t)
	a, b := player(t, db), player(t, db)
	inv := mustInvite(t, db, a, 0)
	// Uniqueness is the database's: neither a second invite for an owner nor a code
	// somebody else holds can be written.
	if _, err := db.Pool.Exec(t.Context(), `INSERT INTO friend_invite (owner_id, code) VALUES ($1, '23456789ABCD')`, a); err == nil {
		t.Error("a second invite for one owner was accepted")
	}
	if _, err := db.Pool.Exec(t.Context(), `INSERT INTO friend_invite (owner_id, code) VALUES ($1, $2)`, b, inv.Code); err == nil {
		t.Error("a duplicate code was accepted")
	}
	if _, err := db.Pool.Exec(t.Context(), `INSERT INTO friend_invite (owner_id, code) VALUES ($1, 'OOOOOOOOOOOO')`, b); err == nil {
		t.Error("a code outside the alphabet was accepted")
	}
	// The redeem and read lookups are index lookups: with sequential scans off, the plan
	// has none, which it cannot do if there is no index that serves the predicate.
	for _, q := range []string{
		`SELECT owner_id FROM friend_invite WHERE code = 'ABCDEFGHJKMN'`,
		`SELECT code FROM friend_invite WHERE owner_id = '018f4a3e-0000-7000-8000-00000000dead'`,
	} {
		var plan string
		err := pgxExplain(t, db, q, &plan)
		if err != nil || !strings.Contains(plan, "Index") || strings.Contains(plan, "Seq Scan") {
			t.Errorf("plan for %q = %q (%v), want an index scan", q, plan, err)
		}
	}
}

func pgxExplain(t *testing.T, db *DB, q string, plan *string) error {
	t.Helper()
	conn, err := db.Pool.Acquire(t.Context())
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(t.Context(), `SET enable_seqscan = off`); err != nil {
		return err
	}
	defer func() { _, _ = conn.Exec(t.Context(), `RESET enable_seqscan`) }()
	rows, err := conn.Query(t.Context(), `EXPLAIN `+q)
	if err != nil {
		return err
	}
	defer rows.Close()
	var sb strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return err
		}
		sb.WriteString(line + "\n")
	}
	*plan = sb.String()
	return rows.Err()
}

func TestRedeemMakesBothPlayersFriends(t *testing.T) {
	db := testDB(t)
	owner, guest := player(t, db), player(t, db)
	inv := mustInvite(t, db, owner, 0)

	friend, notices, err := db.RedeemFriendInvite(t.Context(), guest, inv.Code, 0, 0, noCap)
	if err != nil {
		t.Fatalf("redeem: %v", err)
	}
	if friend.PlayerID != owner || friend.State != FriendAccepted || friend.DisplayName == "" || friend.Since.IsZero() {
		t.Errorf("answered %+v, want the owner as an accepted friend", friend)
	}
	// Accepted in both directions: each sees the other.
	if got, _ := db.AcceptedFriends(t.Context(), owner); !slices.Equal(got, []string{guest}) {
		t.Errorf("owner's friends = %v", got)
	}
	if got, _ := db.AcceptedFriends(t.Context(), guest); !slices.Equal(got, []string{owner}) {
		t.Errorf("guest's friends = %v", got)
	}
	// The same notice an accept sends, to both players, each about the other.
	if len(notices) != 2 {
		t.Fatalf("%d notices, want 2", len(notices))
	}
	byPlayer := map[string]Notice{}
	for _, n := range notices {
		byPlayer[n.PlayerID] = n
	}
	if n := byPlayer[owner]; n.Type != events.TypeFriendAccepted || n.Payload["player_id"] != guest || n.Payload["display_name"] == nil {
		t.Errorf("owner's notice = %+v", n)
	}
	if n := byPlayer[guest]; n.Type != events.TypeFriendAccepted || n.Payload["player_id"] != owner || n.Payload["display_name"] == nil {
		t.Errorf("guest's notice = %+v", n)
	}
	if got := mustInvite(t, db, owner, 0); got.Redemptions != 1 || got.Code != inv.Code {
		t.Errorf("invite after = %+v, want the same code redeemed once", got)
	}
}

func TestRedeemClearsPendingRequestsEitherWay(t *testing.T) {
	db := testDB(t)
	for _, asker := range []string{"owner", "guest"} {
		owner, guest := player(t, db), player(t, db)
		from, to := owner, guest
		if asker == "guest" {
			from, to = guest, owner
		}
		befriend(t, db, from, to, FriendPending)
		inv := mustInvite(t, db, owner, 0)
		if _, _, err := db.RedeemFriendInvite(t.Context(), guest, inv.Code, 0, 0, noCap); err != nil {
			t.Fatalf("%s asked first: %v", asker, err)
		}
		if friendshipRows(t, db, owner, guest) != 1 || stateOf(t, db, owner, guest) != FriendAccepted {
			t.Errorf("%s asked first: want one accepted row, got %d in state %q",
				asker, friendshipRows(t, db, owner, guest), stateOf(t, db, owner, guest))
		}
		all, _ := db.ListFriends(t.Context(), guest)
		if len(all) != 1 || all[0].State != FriendAccepted {
			t.Errorf("%s asked first: guest's list = %+v", asker, all)
		}
	}
}

func TestRedeemIsIdempotent(t *testing.T) {
	db := testDB(t)
	owner, guest := player(t, db), player(t, db)
	inv := mustInvite(t, db, owner, 0)
	// With a cap of one, a retry must not be refused for the redemption it already made.
	if _, _, err := db.RedeemFriendInvite(t.Context(), guest, inv.Code, 0, 1, noCap); err != nil {
		t.Fatal(err)
	}
	friend, notices, err := db.RedeemFriendInvite(t.Context(), guest, inv.Code, 0, 1, noCap)
	if err != nil || friend.PlayerID != owner || friend.State != FriendAccepted || len(notices) != 0 {
		t.Errorf("retry = %+v, %d notices, %v; want the friend, no notices, no error", friend, len(notices), err)
	}
	if got := mustInvite(t, db, owner, 0); got.Redemptions != 1 {
		t.Errorf("redemptions after a retry = %d, want 1", got.Redemptions)
	}
	// Already friends by the ordinary route is the same answer.
	other := player(t, db)
	befriend(t, db, owner, other, FriendAccepted)
	if _, _, err := db.RedeemFriendInvite(t.Context(), other, inv.Code, 0, 0, noCap); err != nil {
		t.Errorf("redeem by an existing friend = %v, want success", err)
	}
	if got := mustInvite(t, db, owner, 0); got.Redemptions != 1 {
		t.Errorf("an existing friend consumed a redemption: %d", got.Redemptions)
	}
}

func TestRedeemRefusals(t *testing.T) {
	db := testDB(t)
	owner, guest := player(t, db), player(t, db)
	inv := mustInvite(t, db, owner, 0)
	redeem := func(who, code string, max int) error {
		_, _, err := db.RedeemFriendInvite(t.Context(), who, code, 0, 0, max)
		return err
	}

	if err := redeem(owner, inv.Code, noCap); !errors.Is(err, ErrTargetIsYourself) {
		t.Errorf("own code = %v, want ErrTargetIsYourself", err)
	}
	if err := redeem(guest, "23456789ABCD", noCap); !errors.Is(err, ErrFriendInviteNotFound) {
		t.Errorf("unknown code = %v, want ErrFriendInviteNotFound", err)
	}
	if err := redeem("018f4a3e-0000-7000-8000-00000000dead", inv.Code, noCap); !errors.Is(err, ErrProfileNotFound) {
		t.Errorf("redeemer with no profile = %v, want ErrProfileNotFound", err)
	}

	// The friend limit, on either side.
	third := player(t, db)
	befriend(t, db, guest, third, FriendAccepted)
	if err := redeem(guest, inv.Code, 1); !errors.Is(err, ErrFriendLimit) {
		t.Errorf("redeemer at the limit = %v, want ErrFriendLimit", err)
	}
	fourth := player(t, db)
	befriend(t, db, owner, fourth, FriendAccepted)
	fifth := player(t, db)
	if err := redeem(fifth, inv.Code, 1); !errors.Is(err, ErrFriendLimit) {
		t.Errorf("owner at the limit = %v, want ErrFriendLimit", err)
	}
	if got := mustInvite(t, db, owner, 0); got.Redemptions != 0 {
		t.Errorf("a refused redeem counted: %d", got.Redemptions)
	}
}

func TestRedeemRefusedWhenBlockedEitherWay(t *testing.T) {
	db := testDB(t)
	owner, guest, other := player(t, db), player(t, db), player(t, db)
	inv := mustInvite(t, db, owner, 0)

	if _, err := db.Block(t.Context(), owner, guest); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.RedeemFriendInvite(t.Context(), guest, inv.Code, 0, 0, noCap); !errors.Is(err, ErrBlocked) {
		t.Errorf("redeeming the code of a player who blocked you = %v, want ErrBlocked", err)
	}
	if _, err := db.Block(t.Context(), other, owner); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.RedeemFriendInvite(t.Context(), other, inv.Code, 0, 0, noCap); !errors.Is(err, ErrBlocked) {
		t.Errorf("redeeming the code of a player you blocked = %v, want ErrBlocked", err)
	}
	if friendshipRows(t, db, owner, guest) != 0 || friendshipRows(t, db, owner, other) != 0 {
		t.Error("a blocked redeem made a friendship")
	}
	if got := mustInvite(t, db, owner, 0); got.Redemptions != 0 {
		t.Errorf("a blocked redeem counted: %d", got.Redemptions)
	}
}

func TestRotateRevokesTheOldCode(t *testing.T) {
	db := testDB(t)
	owner, guest, late := player(t, db), player(t, db), player(t, db)
	old := mustInvite(t, db, owner, 0)
	if _, _, err := db.RedeemFriendInvite(t.Context(), guest, old.Code, 0, 0, noCap); err != nil {
		t.Fatal(err)
	}

	fresh, err := db.RotateFriendInvite(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Code == old.Code || fresh.Redemptions != 0 || inviteRows(t, db, owner) != 1 {
		t.Errorf("rotated = %+v (old %q), rows %d", fresh, old.Code, inviteRows(t, db, owner))
	}
	if _, _, err := db.RedeemFriendInvite(t.Context(), late, old.Code, 0, 0, noCap); !errors.Is(err, ErrFriendInviteNotFound) {
		t.Errorf("the revoked code = %v, want ErrFriendInviteNotFound", err)
	}
	if _, _, err := db.RedeemFriendInvite(t.Context(), late, fresh.Code, 0, 0, noCap); err != nil {
		t.Errorf("the new code = %v", err)
	}
	// Rotating revokes the code, not the friendships it made.
	if got, _ := db.AcceptedFriends(t.Context(), owner); len(got) != 2 {
		t.Errorf("owner's friends after a rotate = %v, want both", got)
	}
	// A read now answers the new code.
	if got := mustInvite(t, db, owner, 0); got.Code != fresh.Code {
		t.Errorf("read after rotate = %q, want %q", got.Code, fresh.Code)
	}
	// Rotating with no invite yet makes one.
	newcomer := player(t, db)
	if inv, err := db.RotateFriendInvite(t.Context(), newcomer); err != nil || inv.Code == "" {
		t.Errorf("first rotate = %+v, %v", inv, err)
	}
	if _, err := db.RotateFriendInvite(t.Context(), "018f4a3e-0000-7000-8000-00000000dead"); !errors.Is(err, ErrProfileNotFound) {
		t.Errorf("rotate with no profile = %v", err)
	}
}

func TestTheTTL(t *testing.T) {
	db := testDB(t)
	owner, guest, other := player(t, db), player(t, db), player(t, db)
	ttl := time.Hour
	inv := mustInvite(t, db, owner, ttl)

	if _, _, err := db.RedeemFriendInvite(t.Context(), guest, inv.Code, ttl, 0, noCap); err != nil {
		t.Fatalf("inside the ttl: %v", err)
	}
	backdate(t, db, owner, 2*time.Hour)
	if _, _, err := db.RedeemFriendInvite(t.Context(), other, inv.Code, ttl, 0, noCap); !errors.Is(err, ErrFriendInviteNotFound) {
		t.Errorf("an expired code = %v, want ErrFriendInviteNotFound", err)
	}
	// A friend who redeemed in time can retry after expiry: they are friends already.
	if _, _, err := db.RedeemFriendInvite(t.Context(), guest, inv.Code, ttl, 0, noCap); err != nil {
		t.Errorf("a retry after expiry by an existing friend = %v", err)
	}
	// Without a ttl in the policy the same code is good: expiry is policy, not a column.
	if _, _, err := db.RedeemFriendInvite(t.Context(), other, inv.Code, 0, 0, noCap); err != nil {
		t.Errorf("the same code under a policy with no ttl = %v", err)
	}

	// Reading an expired invite replaces it.
	backdate(t, db, owner, 2*time.Hour)
	fresh := mustInvite(t, db, owner, ttl)
	if fresh.Code == inv.Code || fresh.Redemptions != 0 || time.Since(fresh.CreatedAt) > time.Minute {
		t.Errorf("after expiry the read answered %+v, want a new code", fresh)
	}
	if inviteRows(t, db, owner) != 1 {
		t.Errorf("%d invite rows, want 1", inviteRows(t, db, owner))
	}
}

func TestMaxRedemptions(t *testing.T) {
	db := testDB(t)
	owner := player(t, db)
	a, b, c := player(t, db), player(t, db), player(t, db)
	inv := mustInvite(t, db, owner, 0)

	for _, who := range []string{a, b} {
		if _, _, err := db.RedeemFriendInvite(t.Context(), who, inv.Code, 0, 2, noCap); err != nil {
			t.Fatalf("within the cap: %v", err)
		}
	}
	if _, _, err := db.RedeemFriendInvite(t.Context(), c, inv.Code, 0, 2, noCap); !errors.Is(err, ErrFriendInviteNotFound) {
		t.Errorf("past the cap = %v, want ErrFriendInviteNotFound", err)
	}
	// The owner still sees the used-up code, with its count, and can rotate it.
	if got := mustInvite(t, db, owner, 0); got.Code != inv.Code || got.Redemptions != 2 {
		t.Errorf("read of a used-up code = %+v", got)
	}
	fresh, _ := db.RotateFriendInvite(t.Context(), owner)
	if _, _, err := db.RedeemFriendInvite(t.Context(), c, fresh.Code, 0, 2, noCap); err != nil {
		t.Errorf("a rotated code after the cap = %v", err)
	}
}

// Two redeems of a one-use code: exactly one friendship, whoever wins. Run with a crowd, and
// repeated, so a missing lock shows.
func TestConcurrentRedeemsOfAOneUseCode(t *testing.T) {
	db := testDB(t)
	for round := range 5 {
		owner := player(t, db)
		inv := mustInvite(t, db, owner, 0)
		const guests = 10
		ids := make([]string, guests)
		for i := range ids {
			ids[i] = player(t, db)
		}
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			won     int
			refused int
			other   []error
		)
		start := make(chan struct{})
		for _, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _, err := db.RedeemFriendInvite(t.Context(), id, inv.Code, 0, 1, noCap)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					won++
				case errors.Is(err, ErrFriendInviteNotFound):
					refused++
				default:
					other = append(other, err)
				}
			}()
		}
		close(start)
		wg.Wait()
		friends, _ := db.AcceptedFriends(t.Context(), owner)
		if won != 1 || refused != guests-1 || len(other) != 0 || len(friends) != 1 {
			t.Fatalf("round %d: %d won, %d refused, %d friends, errors %v; want 1, %d, 1",
				round, won, refused, len(friends), other, guests-1)
		}
		if got := mustInvite(t, db, owner, 0); got.Redemptions != 1 {
			t.Fatalf("round %d: redemptions = %d, want 1", round, got.Redemptions)
		}
	}
}

// The same player redeeming at once, or redeeming while the owner rotates, never makes two
// friendships, never double counts, and never deadlocks.
func TestConcurrentRedeemsRotateAndRequests(t *testing.T) {
	db := testDB(t)
	owner, guest := player(t, db), player(t, db)
	inv := mustInvite(t, db, owner, 0)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, _, err := db.RedeemFriendInvite(t.Context(), guest, inv.Code, 0, 0, noCap)
			if err != nil && !errors.Is(err, ErrFriendInviteNotFound) {
				t.Errorf("redeem: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := db.RotateFriendInvite(t.Context(), owner); err != nil {
				t.Errorf("rotate: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			// The guest also asks by hand: the same lock order serialises it with the redeem.
			_, _, err := db.RequestFriend(t.Context(), guest, owner, noCap)
			if err != nil && !errors.Is(err, ErrAlreadyFriends) {
				t.Errorf("request: %v", err)
			}
		}()
	}
	wg.Wait()
	if friendshipRows(t, db, owner, guest) != 1 {
		t.Errorf("%d friendship rows, want 1", friendshipRows(t, db, owner, guest))
	}
	if inviteRows(t, db, owner) != 1 {
		t.Errorf("%d invite rows, want 1", inviteRows(t, db, owner))
	}
}
