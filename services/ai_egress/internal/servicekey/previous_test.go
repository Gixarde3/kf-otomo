package servicekey

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rotationTestKey is a 32-byte key filled with b, so each test key is distinct and
// recognisable in a failure.
func rotationTestKey(b byte) []byte { return bytes.Repeat([]byte{b}, minKeyBytes) }

func writeRotationKey(t *testing.T, path string, key []byte) {
	t.Helper()
	if err := os.WriteFile(path, []byte(base64.RawURLEncoding.EncodeToString(key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadKeysAcceptsThePreviousKeyDuringARotation(t *testing.T) {
	dir := t.TempDir()
	current, previous, other := rotationTestKey(1), rotationTestKey(2), rotationTestKey(3)
	a, b := filepath.Join(dir, "a.key"), filepath.Join(dir, "b.key")
	writeRotationKey(t, a, current)
	writeRotationKey(t, a+PreviousSuffix, previous)
	writeRotationKey(t, b, other)

	keys, err := LoadKeys(map[Role]string{"a": a, "b": b})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	if !keys.matches("a", current) {
		t.Error("the current key of a is refused")
	}
	if !keys.matches("a", previous) {
		t.Error("the previous key of a is refused while its file is present")
	}
	if keys.matches("b", previous) {
		t.Error("the previous key of a is accepted for b")
	}
	if keys.matches("a", other) {
		t.Error("the key of b is accepted for a")
	}
	if keys.matches("a", nil) {
		t.Error("an empty key is accepted")
	}
}

func TestLoadKeysWithoutAPreviousFileAcceptsOnlyTheCurrentKey(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.key")
	writeRotationKey(t, a, rotationTestKey(1))

	keys, err := LoadKeys(map[Role]string{"a": a})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	if !keys.matches("a", rotationTestKey(1)) {
		t.Error("the current key is refused")
	}
	if keys.matches("a", rotationTestKey(2)) {
		t.Error("a key with no previous file is accepted")
	}
}

func TestLoadKeysRefusesABadPreviousKey(t *testing.T) {
	for _, tc := range []struct {
		name     string
		previous string
		want     string
	}{
		{"short", base64.RawURLEncoding.EncodeToString([]byte("short")), "previous key file"},
		{"not base64url", "not base64url!", "is not base64url"},
		{"another role's key", base64.RawURLEncoding.EncodeToString(rotationTestKey(3)), "share a key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a, b := filepath.Join(dir, "a.key"), filepath.Join(dir, "b.key")
			writeRotationKey(t, a, rotationTestKey(1))
			writeRotationKey(t, b, rotationTestKey(3))
			if err := os.WriteFile(a+PreviousSuffix, []byte(tc.previous), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadKeys(map[Role]string{"a": a, "b": b})
			if err == nil {
				t.Fatal("LoadKeys accepted a bad previous key")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not say %q", err, tc.want)
			}
			if strings.Contains(err.Error(), tc.previous) {
				t.Error("the error includes the key material")
			}
		})
	}
}
