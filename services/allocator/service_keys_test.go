package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/allocator/internal/config"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
)

// writeKey writes a fresh 32-byte base64url key, the form deploy/scripts/generate-secrets.sh
// produces. Every role needs its own key, so each call draws new random bytes.
func writeKey(t *testing.T, dir, name string) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(base64.RawURLEncoding.EncodeToString(b)), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func keyConfig(t *testing.T, dashboard string) config.Config {
	t.Helper()
	dir := t.TempDir()
	return config.Config{
		SessionKeyPath:    writeKey(t, dir, "session.key"),
		GameServerKeyPath: writeKey(t, dir, "gameserver.key"),
		ProxyKeyPath:      writeKey(t, dir, "proxy.key"),
		MatchmakerKeyPath: writeKey(t, dir, "matchmaker.key"),
		DashboardKeyPath:  dashboard,
	}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)) }

// A host whose secrets predate the Dashboard key must still start the Allocator, with a
// warning that names the file, and the Dashboard role must then be absent.
func TestServiceKeyPathsLeaveOutAnAbsentDashboardKey(t *testing.T) {
	cfg := keyConfig(t, filepath.Join(t.TempDir(), "allocator_dashboard.key"))
	var logs bytes.Buffer
	paths := serviceKeyPaths(cfg, slog.New(slog.NewTextHandler(&logs, nil)))

	if _, ok := paths[servicekey.RoleDashboard]; ok {
		t.Fatal("the Dashboard role is configured although its key file does not exist")
	}
	for _, r := range []servicekey.Role{servicekey.RoleSession, servicekey.RoleGameServer, servicekey.RoleProxy, servicekey.RoleMatchmaker} {
		if paths[r] == "" {
			t.Errorf("required role %q is missing", r)
		}
	}
	if !strings.Contains(logs.String(), "allocator_dashboard.key") {
		t.Errorf("the warning does not name the file: %q", logs.String())
	}
	if _, err := servicekey.LoadKeys(paths); err != nil {
		t.Fatalf("an Allocator without a Dashboard key must start: %v", err)
	}
}

func TestServiceKeyPathsKeepAPresentDashboardKey(t *testing.T) {
	dash := writeKey(t, t.TempDir(), "allocator_dashboard.key")
	paths := serviceKeyPaths(keyConfig(t, dash), quiet())
	if paths[servicekey.RoleDashboard] != dash {
		t.Fatalf("the Dashboard role is not configured: %v", paths)
	}
	if _, err := servicekey.LoadKeys(paths); err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
}

// A key file that exists but is unusable is a broken secret, not an unconfigured feature:
// start-up must still fail rather than quietly disabling the route.
func TestServiceKeyPathsStillFailForABrokenDashboardKey(t *testing.T) {
	dash := filepath.Join(t.TempDir(), "allocator_dashboard.key")
	if err := os.WriteFile(dash, []byte("x"), 0o600); err != nil { // far too short
		t.Fatal(err)
	}
	paths := serviceKeyPaths(keyConfig(t, dash), quiet())
	if _, err := servicekey.LoadKeys(paths); err == nil {
		t.Fatal("a malformed Dashboard key must stop start-up")
	}
}

// A required role's file must still be mandatory.
func TestServiceKeyPathsStillRequireTheOtherRoles(t *testing.T) {
	cfg := keyConfig(t, filepath.Join(t.TempDir(), "allocator_dashboard.key"))
	cfg.MatchmakerKeyPath = filepath.Join(t.TempDir(), "missing.key")
	paths := serviceKeyPaths(cfg, quiet())
	if _, err := servicekey.LoadKeys(paths); err == nil {
		t.Fatal("a missing Matchmaker key must stop start-up")
	}
}
