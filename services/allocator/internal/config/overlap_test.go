package config

import "testing"

func TestLoadReadsTheOverlapKeyPath(t *testing.T) {
	cfg, err := load(t, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OverlapKeyPath != "" {
		t.Errorf("OverlapKeyPath = %q by default, want empty: no rotation, the signing key alone is published", cfg.OverlapKeyPath)
	}

	const path = "/run/secrets/allocator/signing_key.next.pem"
	cfg, err = load(t, map[string]string{"ALLOCATOR_OVERLAP_KEY_PATH": path})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OverlapKeyPath != path {
		t.Errorf("OverlapKeyPath = %q, want %q", cfg.OverlapKeyPath, path)
	}
}
