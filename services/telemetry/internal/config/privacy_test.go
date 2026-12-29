package config

import (
	"strings"
	"testing"
)

// TestInternalListenerIsOffByDefault: a deployment that sets nothing new starts as before.
func TestInternalListenerIsOffByDefault(t *testing.T) {
	serveEnv(t)
	c, err := Load(ModeServe)
	if err != nil {
		t.Fatal(err)
	}
	if c.InternalAddr != "" || c.PrivacyKeyPath != "" {
		t.Fatalf("internal %q key %q", c.InternalAddr, c.PrivacyKeyPath)
	}
}

// TestInternalListenerNeedsItsKey: the address and the key come together, and the address is its own.
func TestInternalListenerNeedsItsKey(t *testing.T) {
	serveEnv(t)
	t.Setenv("TELEMETRY_INTERNAL_ADDR", ":8081")
	if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), "TELEMETRY_PRIVACY_KEY_PATH") {
		t.Fatalf("address without key: %v", err)
	}
	t.Setenv("TELEMETRY_PRIVACY_KEY_PATH", "/run/secrets/service_keys/telemetry_session.key")
	c, err := Load(ModeServe)
	if err != nil || c.InternalAddr != ":8081" {
		t.Fatalf("both set: %+v %v", c.InternalAddr, err)
	}
	t.Setenv("TELEMETRY_INTERNAL_ADDR", ":9090")
	if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), "must differ") {
		t.Fatalf("shared address: %v", err)
	}
}
