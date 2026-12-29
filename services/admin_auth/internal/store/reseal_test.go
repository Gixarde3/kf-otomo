package store_test

import (
	"bytes"
	"errors"
	"testing"
)

// TestResealTOTPSecretsRewritesEveryStoredSecret is the database half of a TOTP key
// rotation: every row with a secret is handed to reseal and gets its answer back, and an
// error from reseal changes nothing.
func TestResealTOTPSecretsRewritesEveryStoredSecret(t *testing.T) {
	db, ctx := testDB(t)
	first := createStaff(t, ctx, db, uniqueEmail("reseal-a"), []string{"viewer"}, false)
	second := createStaff(t, ctx, db, uniqueEmail("reseal-b"), []string{"viewer"}, false)
	for _, id := range []string{first, second} {
		if err := db.EnrollTOTP(ctx, id, []byte("old:"+id)); err != nil {
			t.Fatalf("EnrollTOTP: %v", err)
		}
	}

	// A failing reseal rolls back: both rows keep their old value.
	boom := errors.New("opens with neither key")
	if _, err := db.ResealTOTPSecrets(ctx, func(userID string, sealed []byte) ([]byte, error) {
		switch userID {
		case first:
			return []byte("new:" + userID), nil // must not survive the rollback
		case second:
			return nil, boom
		}
		return sealed, nil
	}); !errors.Is(err, boom) {
		t.Fatalf("ResealTOTPSecrets = %v, want the reseal error", err)
	}
	for _, id := range []string{first, second} {
		u, err := db.MFAUserByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(u.TOTPSecretEnc, []byte("old:"+id)) {
			t.Errorf("after a failed reseal, %s holds %q", id, u.TOTPSecretEnc)
		}
	}

	seen := map[string]bool{}
	n, err := db.ResealTOTPSecrets(ctx, func(userID string, sealed []byte) ([]byte, error) {
		if userID != first && userID != second {
			return sealed, nil // another test's row: leave it as it is
		}
		seen[userID] = true
		if want := "old:" + userID; string(sealed) != want {
			t.Errorf("reseal got %q for %s, want %q", sealed, userID, want)
		}
		return []byte("new:" + userID), nil
	})
	if err != nil {
		t.Fatalf("ResealTOTPSecrets: %v", err)
	}
	// Other tests share the database, so n counts their rows too.
	if n < 2 || !seen[first] || !seen[second] {
		t.Fatalf("resealed %d rows, saw %v; want at least both test users", n, seen)
	}
	for _, id := range []string{first, second} {
		u, err := db.MFAUserByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(u.TOTPSecretEnc, []byte("new:"+id)) {
			t.Errorf("%s holds %q after the reseal, want the resealed value", id, u.TOTPSecretEnc)
		}
	}
}
