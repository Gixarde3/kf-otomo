package store

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/config"
)

// uniqueNameSeq makes each test's names its own: these tests share a database with the
// others, so a fixed name would clash with a row an earlier test left or a parallel one holds.
var uniqueNameSeq atomic.Int64

func uniqueBase() string {
	return fmt.Sprintf("U%d%d", time.Now().UnixNano()%1e9, uniqueNameSeq.Add(1))
}

// namedPlayer makes a profile with a provisional name. These tests rename with no cooldown.
func namedPlayer(t *testing.T, db *DB, provisional string) uuid.UUID {
	t.Helper()
	id := freshPlayer(t, db)
	if _, _, err := db.InitProfile(t.Context(), id, fixedName(provisional)); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestUniqueOffAllowsDuplicates: RenameProfile is the default policy and is unchanged. Two
// players may hold one bare name, told apart by discriminator.
func TestUniqueOffAllowsDuplicates(t *testing.T) {
	db := testDB(t)
	name := uniqueBase()
	a, b := namedPlayer(t, db, uniqueBase()), namedPlayer(t, db, uniqueBase())

	pa, err := db.RenameProfile(t.Context(), a, name, 0)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := db.RenameProfile(t.Context(), b, name, 0)
	if err != nil {
		t.Fatalf("second holder of %q refused with unique off: %v", name, err)
	}
	if pa.DisplayName != pb.DisplayName {
		t.Errorf("names differ: %q, %q", pa.DisplayName, pb.DisplayName)
	}
}

func TestUniqueRefusesAnotherPlayersName(t *testing.T) {
	db := testDB(t)
	name := uniqueBase()
	a, b := namedPlayer(t, db, uniqueBase()), namedPlayer(t, db, uniqueBase())

	if _, err := db.RenameProfileUnique(t.Context(), a, name, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RenameProfileUnique(t.Context(), b, name, 0); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("rename to a held name = %v, want ErrNameTaken", err)
	}
	got, err := db.GetProfile(t.Context(), b)
	if err != nil || got.DisplayName == name || got.NameChangedAt != nil {
		t.Errorf("a refused rename changed the profile: %+v, %v", got, err)
	}
}

// TestUniqueComparesCaseAndNormalisation: case variants and different Unicode spellings of one
// name are the same name.
func TestUniqueComparesCaseAndNormalisation(t *testing.T) {
	db := testDB(t)
	base := uniqueBase()
	holder := namedPlayer(t, db, uniqueBase())
	if _, err := db.RenameProfileUnique(t.Context(), holder, base+"Café", 0); err != nil { // composed e-acute
		t.Fatal(err)
	}
	for _, variant := range []string{
		base + "café",  // case
		base + "CAFÉ",  // case, upper accent
		base + "Café", // decomposed
		base + "CAFÉ", // decomposed and upper
		base + "cAfÉ", // mixed
	} {
		other := namedPlayer(t, db, uniqueBase())
		if _, err := db.RenameProfileUnique(t.Context(), other, variant, 0); !errors.Is(err, ErrNameTaken) {
			t.Errorf("rename to %q = %v, want ErrNameTaken", variant, err)
		}
	}
	other := namedPlayer(t, db, uniqueBase())
	if _, err := db.RenameProfileUnique(t.Context(), other, base+"Cafes", 0); err != nil {
		t.Errorf("a different name was refused: %v", err)
	}
}

// TestUniqueAllowsYourOwnName: keeping the name, or changing only its case or form, is not a
// clash with yourself.
func TestUniqueAllowsYourOwnName(t *testing.T) {
	db := testDB(t)
	name := uniqueBase()
	id := namedPlayer(t, db, uniqueBase())
	if _, err := db.RenameProfileUnique(t.Context(), id, name, 0); err != nil {
		t.Fatal(err)
	}
	same, err := db.RenameProfileUnique(t.Context(), id, name, time.Hour)
	if err != nil || same.DisplayName != name {
		t.Fatalf("keeping your own name = %+v, %v", same, err)
	}
	lower := "x" + name
	if _, err := db.RenameProfileUnique(t.Context(), id, lower, 0); err != nil {
		t.Fatal(err)
	}
	cased, err := db.RenameProfileUnique(t.Context(), id, "X"+name, 0)
	if err != nil || cased.DisplayName != "X"+name {
		t.Errorf("case-only change of your own name = %+v, %v", cased, err)
	}
}

// TestUniqueTurnedOnRenamesNobody: duplicates made while it was off stay, and are only
// consulted by later renames.
func TestUniqueTurnedOnRenamesNobody(t *testing.T) {
	db := testDB(t)
	name := uniqueBase()
	a, b, c := namedPlayer(t, db, uniqueBase()), namedPlayer(t, db, uniqueBase()), namedPlayer(t, db, uniqueBase())
	for _, id := range []uuid.UUID{a, b} {
		if _, err := db.RenameProfile(t.Context(), id, name, 0); err != nil {
			t.Fatal(err)
		}
	}
	// With unique on, a third player cannot join them, and the two stay as they were.
	if _, err := db.RenameProfileUnique(t.Context(), c, name, 0); !errors.Is(err, ErrNameTaken) {
		t.Errorf("third holder = %v, want ErrNameTaken", err)
	}
	for _, id := range []uuid.UUID{a, b} {
		if p, err := db.GetProfile(t.Context(), id); err != nil || p.DisplayName != name {
			t.Errorf("existing duplicate was touched: %+v, %v", p, err)
		}
	}
	// A duplicate holder can keep its name.
	if _, err := db.RenameProfileUnique(t.Context(), a, name, time.Hour); err != nil {
		t.Errorf("a pre-existing duplicate keeping its name: %v", err)
	}
}

// TestUniqueConcurrentRenamesGiveOneWinner: 20 players race to one name; exactly one gets it.
func TestUniqueConcurrentRenamesGiveOneWinner(t *testing.T) {
	testDB(t) // migrates, and skips without a database
	// A pool wide enough that all twenty renames really are in flight at once.
	db, err := NewPool(t.Context(), config.Config{DatabaseURL: os.Getenv("SESSION_TEST_DATABASE_URL"), DBMaxConns: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	name := uniqueBase()
	const players = 20
	ids := make([]uuid.UUID, players)
	for i := range ids {
		ids[i] = namedPlayer(t, db, uniqueBase())
	}

	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		ok      atomic.Int32
		taken   atomic.Int32
		unknown atomic.Value
	)
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// Odd racers use another case of the name, so the lock has to serialise on the
			// normalised key and not on the spelling.
			n := name
			if i%2 == 1 {
				n = strings.ToLower(name)
			}
			_, err := db.RenameProfileUnique(t.Context(), id, n, 0)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, ErrNameTaken):
				taken.Add(1)
			default:
				unknown.Store(err)
			}
		}()
	}
	close(start)
	wg.Wait()

	if err, _ := unknown.Load().(error); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok.Load() != 1 || taken.Load() != players-1 {
		t.Fatalf("successes %d, refusals %d; want 1 and %d", ok.Load(), taken.Load(), players-1)
	}
	var holders int
	if err := db.Pool.QueryRow(t.Context(),
		`SELECT count(*) FROM player_profile WHERE lower(normalize(display_name, NFC)) = lower($1)`, name).Scan(&holders); err != nil {
		t.Fatal(err)
	}
	if holders != 1 {
		t.Errorf("%d players hold %q, want 1", holders, name)
	}
}

func TestCheckName(t *testing.T) {
	db := testDB(t)
	name := uniqueBase()
	holder, me := namedPlayer(t, db, uniqueBase()), namedPlayer(t, db, uniqueBase())
	if _, err := db.RenameProfileUnique(t.Context(), holder, name, 0); err != nil {
		t.Fatal(err)
	}

	if _, err := db.CheckName(t.Context(), freshPlayer(t, db), name, 0, true); !errors.Is(err, ErrProfileNotFound) {
		t.Errorf("no profile = %v, want ErrProfileNotFound", err)
	}
	if got, err := db.CheckName(t.Context(), me, name, 0, true); err != nil || !got.Taken {
		t.Errorf("held name, unique on = %+v, %v; want Taken", got, err)
	}
	if got, err := db.CheckName(t.Context(), me, name, 0, false); err != nil || got.Taken {
		t.Errorf("held name, unique off = %+v, %v; want not Taken", got, err)
	}
	if got, err := db.CheckName(t.Context(), me, uniqueBase(), 0, true); err != nil || got.Taken || got.RetryAt != nil {
		t.Errorf("free name = %+v, %v; want free", got, err)
	}
	if got, err := db.CheckName(t.Context(), holder, name, time.Hour, true); err != nil || !got.Same {
		t.Errorf("your own name = %+v, %v; want Same", got, err)
	}

	// After a rename the cooldown shows, and takes precedence over taken.
	if _, err := db.RenameProfileUnique(t.Context(), me, uniqueBase(), 0); err != nil {
		t.Fatal(err)
	}
	if got, err := db.CheckName(t.Context(), me, name, time.Hour, true); err != nil || got.RetryAt == nil || got.Taken {
		t.Errorf("inside the cooldown = %+v, %v; want RetryAt and no lookup", got, err)
	}
}

// TestUniqueRenameWaitsOnTheNameLock is the deterministic half of the race test: while another
// transaction holds the lock for a name's key, a rename to any spelling of that name does not
// proceed, and once the lock is released it does. A rename to a different name never waits.
func TestUniqueRenameWaitsOnTheNameLock(t *testing.T) {
	db := testDB(t)
	name := uniqueBase()
	id := namedPlayer(t, db, uniqueBase())

	tx, err := db.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(),
		`SELECT pg_advisory_xact_lock($1, hashtext(`+fmt.Sprintf(nameKeySQL, "$2::text")+`))`,
		int32(nameLockClass), strings.ToUpper(name)); err != nil {
		t.Fatal(err)
	}

	// A different name is not held up by it.
	if _, err := db.RenameProfileUnique(t.Context(), id, uniqueBase(), 0); err != nil {
		t.Fatalf("rename to an unrelated name: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := db.RenameProfileUnique(t.Context(), id, name, 0)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("rename finished while the name lock was held: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("rename after the lock was released: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("rename did not finish after the lock was released")
	}
}
