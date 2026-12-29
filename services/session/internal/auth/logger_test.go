package auth

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a log sink a background goroutine can write while a test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLogs returns a JSON logger on one buffer and points slog.Default at a text
// handler on another, which is what session logged through before its logs became structured JSON.
func captureLogs(t *testing.T) (*slog.Logger, *syncBuffer, *syncBuffer) {
	t.Helper()
	own, def := &syncBuffer{}, &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(def, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return slog.New(slog.NewJSONHandler(own, nil)), own, def
}

// assertOwnLoggerOnly waits for want on the verifier's logger, then checks that every
// line there is JSON and that nothing reached slog.Default.
func assertOwnLoggerOnly(t *testing.T, own, def *syncBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(own.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q line on the verifier's logger; slog.Default got %q", want, def.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	for _, line := range strings.Split(strings.TrimSpace(own.String()), "\n") {
		if !json.Valid([]byte(line)) {
			t.Errorf("not a JSON line: %q", line)
		}
	}
	if got := def.String(); got != "" {
		t.Errorf("slog.Default received %q", got)
	}
}

func TestPlayerFileLoaderLogsThroughTheVerifiersLogger(t *testing.T) {
	log, own, def := captureLogs(t)

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	writeJWKSFile(t, path, pub)

	NewPlayerFileVerifier(path, playerIssuer, playerAudience, 30*time.Second, log).Start(t.Context())
	assertOwnLoggerOnly(t, own, def, "jwks file loaded")
}

func TestStaffClientLogsThroughTheVerifiersLogger(t *testing.T) {
	log, own, def := captureLogs(t)

	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := jwks(t, pub)

	NewStaffVerifier(srv.URL, staffIssuer, staffAudience, time.Minute, 0, log).Start(t.Context())
	assertOwnLoggerOnly(t, own, def, "jwks client started")
}

func TestStaffClientLogsARefreshFailureThroughTheVerifiersLogger(t *testing.T) {
	log, own, def := captureLogs(t)

	// A closed port: the first fetch fails and the refresh error handler fires.
	NewStaffVerifier("http://127.0.0.1:1/.well-known/jwks.json", staffIssuer, staffAudience,
		10*time.Millisecond, 0, log).Start(t.Context())
	assertOwnLoggerOnly(t, own, def, "jwks refresh failed")
}
