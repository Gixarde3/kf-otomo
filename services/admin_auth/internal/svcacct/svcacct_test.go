package svcacct_test

import (
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/svcacct"
)

func TestSecretRoundTrip(t *testing.T) {
	id, err := svcacct.NewID()
	if err != nil {
		t.Fatal(err)
	}
	secret, err := svcacct.NewSecret(id)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, svcacct.SecretPrefix) {
		t.Fatalf("secret %q lacks the prefix", secret)
	}
	got, err := svcacct.ParseSecret(secret)
	if err != nil || got != id {
		t.Fatalf("ParseSecret = %q, %v; want %q", got, err, id)
	}
	key := []byte("0123456789abcdef0123456789abcdef")
	h := svcacct.HashSecret(key, secret)
	if strings.Contains(h, secret) || strings.Contains(h, "otsa_") {
		t.Fatal("hash must not contain the secret")
	}
	if !svcacct.Verify(key, secret, h) {
		t.Fatal("the right secret must verify")
	}
	if svcacct.Verify(key, secret+"x", h) {
		t.Fatal("a changed secret must not verify")
	}
	if svcacct.Verify([]byte("another-server-key-another-server"), secret, h) {
		t.Fatal("a different server key must not verify: the hash is keyed")
	}
	other, _ := svcacct.NewSecret(id)
	if other == secret {
		t.Fatal("secrets must be random")
	}
}

func TestParseSecretRejectsGarbage(t *testing.T) {
	for _, s := range []string{"", "otsa_", "Bearer x", "otsa_zz", strings.Repeat("a", 90),
		"otsa_" + strings.Repeat("g", 32) + "_" + strings.Repeat("A", 43),
		"otsa_" + strings.Repeat("a", 32) + "-" + strings.Repeat("A", 43)} {
		if _, err := svcacct.ParseSecret(s); err == nil {
			t.Errorf("ParseSecret(%q) accepted garbage", s)
		}
	}
}

func TestEffectiveRoleNeverExceedsEitherBound(t *testing.T) {
	roles := []string{"viewer", "live_ops", "admin"}
	for _, owner := range roles {
		for _, max := range roles {
			got := svcacct.EffectiveRole(owner, max)
			if svcacct.RoleRank(got) > svcacct.RoleRank(owner) || svcacct.RoleRank(got) > svcacct.RoleRank(max) {
				t.Errorf("EffectiveRole(%s, %s) = %s exceeds a bound", owner, max, got)
			}
		}
	}
	if got := svcacct.EffectiveRole("", "admin"); svcacct.RoleRank(got) != 0 {
		t.Errorf("an owner with no role gives %q, want none", got)
	}
}

func TestNormalizeScopes(t *testing.T) {
	got, err := svcacct.Scopes{}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got.Channels, ",") != "dev,staging" {
		t.Errorf("default channels = %v, want dev,staging (never live)", got.Channels)
	}
	bad := []svcacct.Scopes{
		{Channels: []string{"prod"}},
		{Namespaces: []string{"Game Items"}},
		{Namespaces: []string{"*"}},
		{Tools: []string{""}},
		{Tools: make([]string, 51)},
	}
	for i, s := range bad {
		if i == 4 {
			for j := range s.Tools {
				s.Tools[j] = "a"
			}
		}
		if _, err := s.Normalize(); err == nil {
			t.Errorf("case %d: Normalize accepted %+v", i, s)
		}
	}
	ok, err := svcacct.Scopes{Channels: []string{"dev", "dev", "live"}, Tools: []string{"config_*", "config_*"}}.Normalize()
	if err != nil || len(ok.Channels) != 2 || len(ok.Tools) != 1 {
		t.Errorf("dedupe: %+v, %v", ok, err)
	}
}

func TestMatch(t *testing.T) {
	cases := []struct {
		p, n string
		want bool
	}{
		{"announcements", "announcements", true},
		{"announcements", "announcement", false},
		{"game.*", "game.items", true},
		{"game.*", "game", false},
		{"*", "anything", true},
		{"config_*_get", "config_draft_get", true},
		{"config_*_get", "config_draft_set", false},
		{"a*b*c", "aXbYc", true},
		{"a*b*c", "aXcYb", false},
		{"ab*ba", "aba", false},
		{"*items", "game.items", true},
	}
	for _, c := range cases {
		if got := svcacct.Match(c.p, c.n); got != c.want {
			t.Errorf("Match(%q, %q) = %v, want %v", c.p, c.n, got, c.want)
		}
	}
}

func TestLifetimeBound(t *testing.T) {
	if d, err := svcacct.ClampLifetime(0); err != nil || d != svcacct.DefaultLifetime {
		t.Errorf("default: %v %v", d, err)
	}
	if d, err := svcacct.ClampLifetime(90); err != nil || d != 90*24*time.Hour {
		t.Errorf("90 days: %v %v", d, err)
	}
	for _, days := range []int{-1, 91, 365} {
		if _, err := svcacct.ClampLifetime(days); err == nil {
			t.Errorf("%d days must be refused", days)
		}
	}
}

func TestLabel(t *testing.T) {
	if !svcacct.ValidLabel("ci-bot@staging") || svcacct.ValidLabel("") || svcacct.ValidLabel("a\nb") ||
		svcacct.ValidLabel(strings.Repeat("a", 65)) {
		t.Error("label validation is wrong")
	}
}
