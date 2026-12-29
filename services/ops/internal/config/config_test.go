package config

import (
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
)

var opsVars = []string{
	"OPS_LISTEN_ADDR", "OPS_INTERNAL_ADDR", "OPS_METRICS_ADDR", "OPS_DATABASE_URL", "OPS_DB_MAX_CONNS",
	"OPS_SERVICE_KEY_PATHS", "OPS_STAFF_JWKS_URL", "OPS_STAFF_ISSUER", "OPS_STAFF_AUDIENCE",
	"OPS_PATCH_URL", "OPS_PATCH_KEY_PATH", "OPS_RECONCILE_INTERVAL", "OPS_RETRY_BACKOFF_MAX", "OPS_ENFORCER_REFRESH",
	"OPS_READ_TIMEOUT", "OPS_WRITE_TIMEOUT", "OPS_IDLE_TIMEOUT", "OPS_SHUTDOWN_TIMEOUT", "OPS_LOG_LEVEL",
}

func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range opsVars {
		t.Setenv(k, "")
	}
}

// serveEnv is the environment deploy/compose.yaml gives the ops container.
func serveEnv(t *testing.T) {
	t.Helper()
	clearEnv(t)
	t.Setenv("OPS_DATABASE_URL", "postgres://ops_rw:***@postgres:5432/ops?sslmode=disable")
	t.Setenv("OPS_SERVICE_KEY_PATHS",
		"gateway=/run/secrets/service_keys/ops_gateway.key,auth=/run/secrets/service_keys/ops_auth.key,session=/run/secrets/service_keys/ops_session.key")
}

func TestLoadServeDefaultsAreTheSpecsListeners(t *testing.T) {
	serveEnv(t)
	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ListenAddr != ":8080" || cfg.InternalAddr != ":8081" || cfg.MetricsAddr != ":9090" {
		t.Errorf("listeners %s %s %s, want :8080 :8081 :9090", cfg.ListenAddr, cfg.InternalAddr, cfg.MetricsAddr)
	}
	if len(cfg.ServiceKeyPaths) != 3 || cfg.ServiceKeyPaths["session"] != "/run/secrets/service_keys/ops_session.key" {
		t.Errorf("ServiceKeyPaths = %v", cfg.ServiceKeyPaths)
	}
	if cfg.ReconcileInterval != 30*time.Second || cfg.PatchURL != "http://patch:8081" {
		t.Errorf("reconcile %v patch %q, want the spec defaults", cfg.ReconcileInterval, cfg.PatchURL)
	}
}

// TestStaffAndPatchSettingsAreOptionalUntilTheirRoutesLand is decision G7.
func TestStaffAndPatchSettingsAreOptionalUntilTheirRoutesLand(t *testing.T) {
	serveEnv(t)
	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatalf("Load without OPS_STAFF_JWKS_* or OPS_PATCH_KEY_PATH: %v", err)
	}
	if cfg.StaffJWKSURL != "" || cfg.PatchKeyPath != "" {
		t.Errorf("unset optional values came back as %q, %q", cfg.StaffJWKSURL, cfg.PatchKeyPath)
	}
}

func TestLoadEmptyEnvNamesEveryRequiredVar(t *testing.T) {
	clearEnv(t)
	_, err := Load(ModeServe)
	if err == nil {
		t.Fatal("an empty environment was accepted")
	}
	for _, want := range []string{"OPS_DATABASE_URL", "OPS_SERVICE_KEY_PATHS"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

func TestMigrateNeedsOnlyTheDatabase(t *testing.T) {
	clearEnv(t)
	t.Setenv("OPS_DATABASE_URL", "postgres://ops_rw:***@postgres:5432/ops")
	if _, err := Load(ModeMigrate); err != nil {
		t.Fatalf("Load(migrate): %v", err)
	}
}

func TestLoadRefusesMalformedValuesAllAtOnce(t *testing.T) {
	serveEnv(t)
	t.Setenv("OPS_SERVICE_KEY_PATHS", "gateway=/a,gateway=/b,auth")
	t.Setenv("OPS_RECONCILE_INTERVAL", "soon")
	t.Setenv("OPS_STAFF_JWKS_URL", "/relative")
	t.Setenv("OPS_INTERNAL_ADDR", ":8080")
	_, err := Load(ModeServe)
	if err == nil {
		t.Fatal("malformed values were accepted")
	}
	for _, want := range []string{"named twice", "is not role=path", "OPS_RECONCILE_INTERVAL", "OPS_STAFF_JWKS_URL", "distinct"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// admittedRoles is the role list an error must carry, rendered from servicekey's one
// list: this is the half that fails if config.go ever keeps a list of its own.
func admittedRoles() string {
	names := make([]string, len(servicekey.SnapshotRoles))
	for i, role := range servicekey.SnapshotRoles {
		names[i] = string(role)
	}
	return strings.Join(names, ", ")
}

// TestParseKeyPathsKeepsEveryAcceptedRole is one table case per role the snapshot admits
// (02-ops-gates R4, R62): each role's path lands under that role, and nothing else is in
// the map.
func TestParseKeyPathsKeepsEveryAcceptedRole(t *testing.T) {
	paths, err := parseKeyPaths("gateway=/g,auth=/a,session=/s")
	if err != nil {
		t.Fatalf("parseKeyPaths with one key per role: %v", err)
	}
	if len(paths) != len(servicekey.SnapshotRoles) {
		t.Errorf("parsed %d roles, want %d: %v", len(paths), len(servicekey.SnapshotRoles), paths)
	}
	for _, tc := range []struct {
		role servicekey.Role
		path string
	}{
		{servicekey.RoleGateway, "/g"},
		{servicekey.RoleAuth, "/a"},
		{servicekey.RoleSession, "/s"},
	} {
		if got := paths[tc.role]; got != tc.path {
			t.Errorf("paths[%s] = %q, want %q", tc.role, got, tc.path)
		}
	}
}

// TestParseKeyPathsRefusesWhatItCannotHonour covers every refusal: a role the service
// does not know (the typo that used to start a service that then 401s every caller), a
// role named twice, a role the snapshot admits that has no key, and a malformed entry.
func TestParseKeyPathsRefusesWhatItCannotHonour(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "unknown role",
			raw:  "gatway=/g,auth=/a,session=/s",
			want: []string{`unknown role "gatway"`, "accepted roles: " + admittedRoles()},
		},
		{
			name: "unknown role alongside missing ones",
			raw:  "gatway=/g",
			want: []string{`unknown role "gatway"`, "missing a key for gateway, auth, session"},
		},
		{
			name: "role named twice",
			raw:  "gateway=/g,gateway=/h,auth=/a,session=/s",
			want: []string{`role "gateway" is named twice`},
		},
		{
			name: "missing gateway",
			raw:  "auth=/a,session=/s",
			want: []string{"missing a key for gateway", "the snapshot admits " + admittedRoles()},
		},
		{
			name: "missing auth",
			raw:  "gateway=/g,session=/s",
			want: []string{"missing a key for auth"},
		},
		{
			name: "missing session",
			raw:  "gateway=/g,auth=/a",
			want: []string{"missing a key for session"},
		},
		{
			name: "entry without a path",
			raw:  "gateway=/g,auth=/a,session=/s,nonsense",
			want: []string{`"nonsense" is not role=path`},
		},
		{
			name: "empty path",
			raw:  "gateway=,auth=/a,session=/s",
			want: []string{`"gateway=" is not role=path`},
		},
		{
			name: "empty role",
			raw:  "=/g,auth=/a,session=/s",
			want: []string{`"=/g" is not role=path`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths, err := parseKeyPaths(tc.raw)
			if err == nil {
				t.Fatalf("%q was accepted as %v", tc.raw, paths)
			}
			if paths != nil {
				t.Errorf("paths = %v alongside an error, want nil", paths)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

// TestLoadAcceptsExactlyTheRolesTheSnapshotAdmits builds the variable from servicekey's
// list, so the accepted set and the requirement cannot drift apart: a role added to the
// snapshot without a key here fails this test.
func TestLoadAcceptsExactlyTheRolesTheSnapshotAdmits(t *testing.T) {
	entries := make([]string, len(servicekey.SnapshotRoles))
	for i, role := range servicekey.SnapshotRoles {
		entries[i] = string(role) + "=/run/secrets/service_keys/ops_" + string(role) + ".key"
	}
	clearEnv(t)
	t.Setenv("OPS_DATABASE_URL", "postgres://ops_rw:***@postgres:5432/ops?sslmode=disable")
	t.Setenv("OPS_SERVICE_KEY_PATHS", strings.Join(entries, ","))

	cfg, err := Load(ModeServe)
	if err != nil {
		t.Fatalf("Load with one key per admitted role: %v", err)
	}
	for _, role := range servicekey.SnapshotRoles {
		want := "/run/secrets/service_keys/ops_" + string(role) + ".key"
		if got := cfg.ServiceKeyPaths[role]; got != want {
			t.Errorf("paths[%s] = %q, want %q", role, got, want)
		}
	}
}

// TestLoadRefusesAnUnknownRoleInsteadOfStartingReady is the defect: a misspelt role used
// to be accepted, the service started and passed /readyz, and then refused every real
// caller with 401. It must be a refusal to start that names the role and the roles it
// could have meant.
func TestLoadRefusesAnUnknownRoleInsteadOfStartingReady(t *testing.T) {
	serveEnv(t)
	t.Setenv("OPS_SERVICE_KEY_PATHS", "gatway=/x,auth=/x,session=/x")
	cfg, err := Load(ModeServe)
	if err == nil {
		t.Fatalf("an unknown role was accepted: %v", cfg.ServiceKeyPaths)
	}
	if len(cfg.ServiceKeyPaths) != 0 {
		t.Errorf("a refused configuration still carries keys: %v", cfg.ServiceKeyPaths)
	}
	for _, want := range []string{
		"OPS_SERVICE_KEY_PATHS:",
		`unknown role "gatway"`,
		"accepted roles: " + admittedRoles(),
		"missing a key for gateway",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// TestLoadRequiresAKeyForEveryRoleTheSnapshotAdmits: a set naming only some enforcers
// starts a service the others can never authenticate against, so it is refused and the
// error says which key is missing. One case per admitted role.
func TestLoadRequiresAKeyForEveryRoleTheSnapshotAdmits(t *testing.T) {
	for _, tc := range []struct{ missing, raw string }{
		{"gateway", "auth=/a,session=/s"},
		{"auth", "gateway=/g,session=/s"},
		{"session", "gateway=/g,auth=/a"},
	} {
		t.Run("without "+tc.missing, func(t *testing.T) {
			serveEnv(t)
			t.Setenv("OPS_SERVICE_KEY_PATHS", tc.raw)
			_, err := Load(ModeServe)
			if err == nil {
				t.Fatalf("%q was accepted without a %s key", tc.raw, tc.missing)
			}
			for _, want := range []string{
				"missing a key for " + tc.missing,
				"the snapshot admits " + admittedRoles(),
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

// TestLoadRefusesARepeatedRoleWhileEverythingElseIsRight: with all three roles present,
// the duplicate is the only problem, and the service still refuses to start.
func TestLoadRefusesARepeatedRoleWhileEverythingElseIsRight(t *testing.T) {
	serveEnv(t)
	t.Setenv("OPS_SERVICE_KEY_PATHS", "gateway=/g,gateway=/h,auth=/a,session=/s")
	_, err := Load(ModeServe)
	if err == nil {
		t.Fatal("a role named twice was accepted")
	}
	if want := `role "gateway" is named twice`; !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not mention %q", err, want)
	}
	if strings.Contains(err.Error(), "missing a key") {
		t.Errorf("error %q reports a missing key for a complete set", err)
	}
}

func TestLoadRefusesAReconcilerThatCouldNeverRun(t *testing.T) {
	for _, key := range []string{"OPS_RECONCILE_INTERVAL", "OPS_RETRY_BACKOFF_MAX", "OPS_ENFORCER_REFRESH"} {
		t.Run(key, func(t *testing.T) {
			clearEnv(t)
			serveEnv(t)
			t.Setenv(key, "0s")
			if _, err := Load(ModeServe); err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("Load = %v, want an error naming %s", err, key)
			}
		})
	}
}

// TestParseKeyPathsTakesAnOptionalReader: a game_server key is accepted beside the
// required enforcers, and leaving it out is not a missing key.
func TestParseKeyPathsTakesAnOptionalReader(t *testing.T) {
	paths, err := parseKeyPaths("gateway=/g,auth=/a,session=/s,game_server=/k")
	if err != nil {
		t.Fatalf("parseKeyPaths with the optional reader: %v", err)
	}
	if paths[servicekey.RoleGameServer] != "/k" {
		t.Errorf("game_server path = %q, want /k", paths[servicekey.RoleGameServer])
	}
	if _, err := parseKeyPaths("gateway=/g,auth=/a,session=/s"); err != nil {
		t.Errorf("without the optional reader: %v", err)
	}
	if _, err := parseKeyPaths("game_server=/k"); err == nil || !strings.Contains(err.Error(), "missing a key for gateway") {
		t.Errorf("the optional reader alone: %v, want the required roles reported missing", err)
	}
}
