package config

// Review test (2026-10-28): "setting both sources is refused at start-up" (README).

import "testing"

func TestReviewBothSourcesRefused(t *testing.T) {
	for _, leftover := range []string{"ECONOMY_CURRENCIES", "ECONOMY_REWARD_CLASSES", "ECONOMY_BUDGET_CEILINGS", "ECONOMY_ITEMS"} {
		baseEnv(t)
		for _, k := range []string{"ECONOMY_CURRENCIES", "ECONOMY_REWARD_CLASSES", "ECONOMY_BUDGET_CEILINGS", "ECONOMY_ITEMS"} {
			if k != leftover {
				t.Setenv(k, "")
			}
		}
		if leftover == "ECONOMY_ITEMS" {
			t.Setenv(leftover, `[{"id":"item:1","stackable":false}]`)
		}
		t.Setenv("ECONOMY_CONFIG_URL", "http://config:8081")
		t.Setenv("ECONOMY_CONFIG_CHANNEL", "staging")
		t.Setenv("ECONOMY_CONFIG_KEY_PATH", "/run/secrets/service_keys/config_service.key")
		_, err := Load(ModeServe)
		t.Logf("CONFIG_URL + %s left set: err=%v", leftover, err)
		if err == nil {
			t.Errorf("%s alongside ECONOMY_CONFIG_URL was accepted and will be ignored", leftover)
		}
	}
}
