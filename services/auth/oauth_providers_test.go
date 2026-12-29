package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/config"
	"github.com/otomo-live/otomo/services/auth/internal/identity"
)

// M3: a provider whose configuration is incomplete is off with a startup warning that names
// what is missing, and answers 503 provider_not_configured; a complete one is configured.
func TestIncompleteGenericProviderIsDisabledWithAWarning(t *testing.T) {
	secret := t.TempDir() + "/secret"
	if err := os.WriteFile(secret, []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	cfg := config.Config{OAuthProviders: []config.OAuthProvider{
		{Name: "halfdone", ClientID: "c", SecretFile: secret, Timeout: time.Second,
			DisabledReason: "missing or inconsistent: AUTH_OAUTH_HALFDONE_TOKEN_URL"},
		{Name: "complete", ClientID: "c", SecretFile: secret, TokenURL: "https://x.example/t", UserinfoURL: "https://x.example/u",
			SubjectField: "id", AllowLoopback: true, Timeout: time.Second},
	}}
	got := newOAuthProviders(cfg, log)
	if len(got) != 2 {
		t.Fatalf("providers = %d", len(got))
	}
	if got[0].Configured() {
		t.Error("an incomplete provider is configured")
	}
	if !got[1].Configured() {
		t.Error("a complete provider is not configured")
	}
	if !strings.Contains(logs.String(), "AUTH_OAUTH_HALFDONE_TOKEN_URL") || !strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("no warning naming the missing setting:\n%s", logs)
	}
	if strings.Contains(logs.String(), "s3cret") {
		t.Error("the secret was logged")
	}
	body, _ := json.Marshal(map[string]string{"code": "c", "code_verifier": strings.Repeat("v", 43), "redirect_uri": "http://127.0.0.1:5000/"})
	_, err := got[0].Authenticate(context.Background(), body)
	var ref *identity.Refusal
	if ref2, ok := err.(*identity.Refusal); !ok || ref2.Code != "provider_not_configured" {
		t.Errorf("err = %v %v", err, ref)
	}
}
