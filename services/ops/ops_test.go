package main

import "testing"

func TestRunRefusesAnUnknownCommand(t *testing.T) {
	if code := run([]string{"frobnicate"}); code != 2 {
		t.Errorf("run(frobnicate) = %d, want 2", code)
	}
}

func TestServeAndMigrateExitWithoutTheirConfiguration(t *testing.T) {
	t.Setenv("OPS_DATABASE_URL", "")
	t.Setenv("OPS_SERVICE_KEY_PATHS", "")
	for _, cmd := range []string{"serve", "migrate"} {
		if code := run([]string{cmd}); code != 1 {
			t.Errorf("run(%s) with no configuration = %d, want 1", cmd, code)
		}
	}
}
