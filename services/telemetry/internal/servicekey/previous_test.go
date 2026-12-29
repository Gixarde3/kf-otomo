package servicekey

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func rotationKey(b byte) []byte { return bytes.Repeat([]byte{b}, minKeyBytes) }

func writeKey(t *testing.T, path string, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func bearer(key []byte) string { return "Bearer " + base64.RawURLEncoding.EncodeToString(key) }

func TestLoadAdmitsThePreviousKeyDuringARotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry_session.key")
	writeKey(t, path, base64.RawURLEncoding.EncodeToString(rotationKey(1))+"\n")
	writeKey(t, path+PreviousSuffix, base64.RawURLEncoding.EncodeToString(rotationKey(2))+"\n")

	k, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !k.Admits(bearer(rotationKey(1))) {
		t.Error("the current key is refused")
	}
	if !k.Admits(bearer(rotationKey(2))) {
		t.Error("the previous key is refused while its file is present")
	}
	if k.Admits(bearer(rotationKey(3))) {
		t.Error("an unknown key is admitted")
	}
}

func TestLoadWithoutAPreviousFileAdmitsOnlyTheKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry_session.key")
	writeKey(t, path, base64.RawURLEncoding.EncodeToString(rotationKey(1)))

	k, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !k.Admits(bearer(rotationKey(1))) {
		t.Error("the key is refused")
	}
	if k.Admits(bearer(rotationKey(2))) {
		t.Error("a key with no previous file is admitted")
	}
	if k.Admits("Bearer ") || k.Admits("") {
		t.Error("an empty header is admitted")
	}
}

func TestLoadRefusesABadPreviousKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry_session.key")
	writeKey(t, path, base64.RawURLEncoding.EncodeToString(rotationKey(1)))
	short := base64.RawURLEncoding.EncodeToString([]byte("short"))
	writeKey(t, path+PreviousSuffix, short)

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load accepted a short previous key")
	}
	if !strings.Contains(err.Error(), PreviousSuffix) {
		t.Errorf("error %q does not name the previous key file", err)
	}
	if strings.Contains(err.Error(), short) {
		t.Error("the error includes the key material")
	}
}
