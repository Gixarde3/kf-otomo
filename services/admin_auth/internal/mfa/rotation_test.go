package mfa_test

import (
	"bytes"
	"testing"

	"github.com/otomo-live/otomo/services/admin_auth/internal/mfa"
)

func rotationKeys(t *testing.T) (current, previous []byte) {
	t.Helper()
	current, err := mfa.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	previous, err = mfa.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	return current, previous
}

// TestOpenWithTriesThePreviousKey is the overlap of a TOTP key rotation: a secret sealed
// under the retiring key still opens, one sealed under the new key opens as before, and
// without a previous key OpenWith is Open.
func TestOpenWithTriesThePreviousKey(t *testing.T) {
	current, previous := rotationKeys(t)
	secret := []byte("12345678901234567890")
	const user = "0b9f6f0e-4a8a-4b8e-9d4e-2f3c1a7b5e01"

	underPrevious, err := mfa.Seal(previous, user, secret)
	if err != nil {
		t.Fatal(err)
	}
	underCurrent, err := mfa.Seal(current, user, secret)
	if err != nil {
		t.Fatal(err)
	}

	for name, sealed := range map[string][]byte{"previous": underPrevious, "current": underCurrent} {
		got, err := mfa.OpenWith(current, previous, user, sealed)
		if err != nil || !bytes.Equal(got, secret) {
			t.Errorf("a secret sealed under the %s key: got %q, %v", name, got, err)
		}
	}
	if _, err := mfa.OpenWith(current, nil, user, underPrevious); err == nil {
		t.Error("with no previous key, a secret sealed under the old key opened")
	}
	if _, err := mfa.OpenWith(current, previous, "another-user", underPrevious); err == nil {
		t.Error("a secret opened for the wrong user under the previous key")
	}
}

// TestResealMovesASecretOntoTheCurrentKey checks the per-row step of reseal-totp: the
// result opens with the current key alone, and resealing twice is harmless.
func TestResealMovesASecretOntoTheCurrentKey(t *testing.T) {
	current, previous := rotationKeys(t)
	secret := []byte("12345678901234567890")
	const user = "0b9f6f0e-4a8a-4b8e-9d4e-2f3c1a7b5e01"

	sealed, err := mfa.Seal(previous, user, secret)
	if err != nil {
		t.Fatal(err)
	}
	resealed, err := mfa.Reseal(current, previous, user, sealed)
	if err != nil {
		t.Fatalf("Reseal: %v", err)
	}
	if got, err := mfa.Open(current, user, resealed); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("the resealed secret does not open with the current key alone: %q, %v", got, err)
	}
	again, err := mfa.Reseal(current, previous, user, resealed)
	if err != nil {
		t.Fatalf("a second Reseal: %v", err)
	}
	if got, err := mfa.Open(current, user, again); err != nil || !bytes.Equal(got, secret) {
		t.Fatalf("a second Reseal broke the secret: %q, %v", got, err)
	}

	stranger, _ := rotationKeys(t)
	foreign, err := mfa.Seal(stranger, user, secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mfa.Reseal(current, previous, user, foreign); err == nil {
		t.Error("Reseal accepted a secret sealed under neither key")
	}
}
