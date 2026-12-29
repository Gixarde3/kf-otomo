package pepper_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/auth/internal/pepper"
)

func writeFile(t *testing.T, data []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "device_pepper")
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
	// WriteFile's mode is filtered by the umask; set it exactly.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadRefusesAMissingPepperFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent")
	_, err := pepper.Load(path, nil)
	if err == nil || !strings.Contains(err.Error(), "AUTH_DEVICE_PEPPER_FILE") {
		t.Fatalf("Load(missing) = %v, want an error naming AUTH_DEVICE_PEPPER_FILE", err)
	}
	if _, err := pepper.Load("", nil); err == nil || !strings.Contains(err.Error(), "AUTH_DEVICE_PEPPER_FILE") {
		t.Fatalf("Load(\"\") = %v, want an error naming AUTH_DEVICE_PEPPER_FILE", err)
	}
}

func TestLoadRefusesAPepperShorterThan32Bytes(t *testing.T) {
	secret := bytes.Repeat([]byte{0x5a}, 16)
	_, err := pepper.Load(writeFile(t, secret, 0o400), nil)
	if err == nil {
		t.Fatal("a 16-byte pepper was accepted")
	}
	if strings.Contains(err.Error(), string(secret)) || strings.Contains(err.Error(), fmt.Sprintf("%x", secret)) {
		t.Errorf("the error carries the pepper's bytes: %v", err)
	}
}

func TestLoadRefusesAGroupOrWorldReadablePepperOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the mode check runs on Unix only (01-auth R11, decision G2)")
	}
	for _, mode := range []os.FileMode{0o440, 0o404, 0o640, 0o644, 0o604} {
		t.Run(fmt.Sprintf("%04o", mode), func(t *testing.T) {
			_, err := pepper.Load(writeFile(t, bytes.Repeat([]byte{1}, 32), mode), nil)
			if err == nil || !strings.Contains(err.Error(), "group- or world") {
				t.Fatalf("Load(mode %04o) = %v, want a refusal", mode, err)
			}
		})
	}
	for _, mode := range []os.FileMode{0o400, 0o600} {
		if _, err := pepper.Load(writeFile(t, bytes.Repeat([]byte{1}, 32), mode), nil); err != nil {
			t.Errorf("Load(mode %04o) = %v, want it accepted", mode, err)
		}
	}
}

func TestLoadSkipsTheModeCheckWithADebugLineOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only")
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if _, err := pepper.Load(writeFile(t, bytes.Repeat([]byte{1}, 32), 0o644), log); err != nil {
		t.Fatalf("Load = %v", err)
	}
	if !strings.Contains(logs.String(), `"level":"DEBUG"`) || !strings.Contains(logs.String(), "mode check skipped") {
		t.Errorf("no debug line for the skipped mode check: %s", logs.String())
	}
}

func TestDeriveIsHMACSHA256OverTheNamespacedValue(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	p, err := pepper.FromBytes(key)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("device:abc"))
	if got := p.Derive(pepper.NamespaceDevice, "abc"); !bytes.Equal(got, mac.Sum(nil)) {
		t.Errorf("Derive(device, abc) = %x, want HMAC-SHA256(pepper, \"device:abc\")", got)
	}
}

func TestDeriveSeparatesNamespaces(t *testing.T) {
	p, _ := pepper.FromBytes(bytes.Repeat([]byte{7}, 32))
	seen := map[string]string{}
	for _, ns := range []string{pepper.NamespaceDevice, pepper.NamespaceIP, pepper.NamespaceUA, pepper.NamespaceAccount} {
		got := fmt.Sprintf("%x", p.Derive(ns, "same-value"))
		if prev, dup := seen[got]; dup {
			t.Errorf("namespaces %s and %s derive the same value", prev, ns)
		}
		seen[got] = ns
	}
}

func TestTwoPeppersDeriveDifferentValues(t *testing.T) {
	a, _ := pepper.FromBytes(bytes.Repeat([]byte{1}, 32))
	b, _ := pepper.FromBytes(bytes.Repeat([]byte{2}, 32))
	if bytes.Equal(a.Derive(pepper.NamespaceDevice, "x"), b.Derive(pepper.NamespaceDevice, "x")) {
		t.Error("two peppers derived the same value for one input")
	}
}

func TestGenerateWritesOnceAndRefusesToOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device_pepper")
	if err := pepper.Generate(path); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != pepper.MinBytes {
		t.Errorf("pepper is %d bytes, want %d", len(first), pepper.MinBytes)
	}
	if runtime.GOOS != "windows" {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o400 {
			t.Errorf("pepper mode %04o, want 0400", info.Mode().Perm())
		}
	}
	if err := pepper.Generate(path); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("second Generate = %v, want a refusal", err)
	}
	if again, _ := os.ReadFile(path); !bytes.Equal(first, again) {
		t.Error("the second Generate changed the pepper")
	}
	if _, err := pepper.Load(path, nil); err != nil {
		t.Errorf("a generated pepper does not load: %v", err)
	}
}

func TestPepperNeverFormatsItsKey(t *testing.T) {
	key := bytes.Repeat([]byte("k"), 32)
	p, _ := pepper.FromBytes(key)
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("x", slog.Any("pepper", p))
	for _, s := range []string{fmt.Sprint(p), fmt.Sprintf("%v %+v", p, p), logs.String()} {
		if strings.Contains(s, string(key)) {
			t.Errorf("formatted pepper carries its key: %s", s)
		}
	}
}
