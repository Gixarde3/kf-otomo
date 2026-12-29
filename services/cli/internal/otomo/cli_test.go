package otomo_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/cli/internal/fake"
	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

var update = flag.Bool("update", false, "rewrite golden files")

type harness struct {
	t    *testing.T
	srv  *fake.Server
	dir  string
	last string // stderr of the last run
}

type envelope struct {
	OK      bool           `json:"ok"`
	Command string         `json:"command"`
	Env     map[string]any `json:"env"`
	DryRun  bool           `json:"dry_run"`
	Result  map[string]any `json:"result"`
	Error   *otomo.Error   `json:"error"`
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	srv := fake.New()
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	for _, k := range []string{"OTOMO_TOKEN", "OTOMO_ENV", "OTOMO_URL", "OTOMO_ENV_KIND", "OTOMO_TOKEN_STAGING", "OTOMO_TOKEN_PRODUCTION"} {
		t.Setenv(k, "")
	}
	t.Setenv("OTOMO_CONFIG_DIR", dir)
	envs := otomo.EnvFile{Environments: []otomo.Environment{
		{Name: "staging", BaseURL: srv.URL, Kind: "staging"},
		{Name: "production", BaseURL: srv.URL, Kind: "production"},
	}}
	raw, _ := json.Marshal(envs)
	if err := os.WriteFile(filepath.Join(dir, "environments.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, srv: srv, dir: dir}
}

func (h *harness) token(role string, cli bool) string {
	return h.srv.Token(fake.Identity{ID: "u-" + role, Name: "Ada", Role: role, CLI: cli, Agent: "test-agent"}, time.Now().Add(time.Hour))
}

// run executes the CLI with --json and decodes the single envelope it must print.
func (h *harness) run(args ...string) (int, envelope) {
	h.t.Helper()
	var out, errb bytes.Buffer
	code := otomo.Main(append(args, "--json"), otomo.IO{In: strings.NewReader(""), Out: &out, Err: &errb})
	h.last = errb.String()
	var env envelope
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		h.t.Fatalf("%v: want exactly one JSON line, got %q", args, out.String())
	}
	if err := json.Unmarshal([]byte(lines[0]), &env); err != nil {
		h.t.Fatalf("%v: output is not JSON: %q", args, out.String())
	}
	return code, env
}

func TestReadCommandPrintsTheEnvironmentAndResult(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("viewer", true))
	code, env := h.run("config", "namespaces", "list", "--env", "staging")
	if code != 0 || !env.OK || env.Command != "config.namespaces.list" || env.Env["name"] != "staging" || env.Env["kind"] != "staging" {
		t.Fatalf("code %d env %+v", code, env)
	}
	if ns, _ := env.Result["namespaces"].([]any); len(ns) != 2 {
		t.Errorf("result %v", env.Result)
	}
}

func TestExitCodesAndHints(t *testing.T) {
	h := newHarness(t)
	viewer := h.token("viewer", true)
	liveOps := h.token("live_ops", true)
	expired := h.srv.Token(fake.Identity{ID: "u-x", Role: "admin", CLI: true, Agent: "a"}, time.Now().Add(-time.Minute))

	cases := []struct {
		name   string
		token  string
		args   []string
		setup  func()
		exit   int
		code   string
		hintIn string
	}{
		{"unknown command", viewer, []string{"config", "frobnicate"}, nil, 2, "", ""},
		{"missing required input", viewer, []string{"config", "releases", "publish", "--env", "staging"}, nil, 2, "usage", ""},
		{"bad enum", viewer, []string{"config", "releases", "history", "--channel", "prod", "--env", "staging"}, nil, 2, "usage", ""},
		{"no environment", viewer, []string{"config", "namespaces", "list"}, nil, 2, "no_environment", "envs add"},
		{"unknown environment", viewer, []string{"config", "namespaces", "list", "--env", "nope"}, nil, 2, "unknown_environment", ""},
		{"no credentials", "", []string{"config", "namespaces", "list", "--env", "staging"}, nil, 3, "auth_required", "Connect an agent"},
		{"expired agent token", expired, []string{"config", "namespaces", "list", "--env", "staging"}, nil, 3, "token_expired", "Never ask for a password"},
		{"role too low (local check)", viewer, []string{"config", "releases", "publish", "--channel", "staging", "--env", "staging"}, nil, 4, "forbidden", "never escalates"},
		{"live needs admin", liveOps, []string{"config", "releases", "publish", "--channel", "live", "--env", "staging"}, nil, 4, "forbidden", ""},
		{"not found", viewer, []string{"config", "draft", "get", "nope", "--env", "staging"}, nil, 5, "not_found", ""},
		{"conflict", liveOps, []string{"config", "draft", "patch", "economy", "--set", "/prices/gold=1", "--env", "staging"},
			func() {
				h.srv.Override["PATCH /api/admin/config/namespaces/economy/draft"] = [2]string{"409", "stale_revision"}
			}, 6, "conflict", "Re-read"},
		{"upstream down", viewer, []string{"services", "status", "--env", "staging"},
			func() { h.srv.Override["GET /api/admin/dashboard/services"] = [2]string{"503", "unavailable"} }, 7, "upstream_unavailable", "doctor"},
		{"production write needs explicit env", liveOps, []string{"config", "draft", "patch", "economy", "--set", "/prices/gold=1"},
			func() { t.Setenv("OTOMO_ENV", "production") }, 8, "refused_by_policy", "--env production"},
		{"production write needs confirmation", liveOps, []string{"config", "draft", "patch", "economy", "--set", "/prices/gold=1", "--env", "production"}, nil, 8, "confirmation_required", "--yes"},
		{"destructive needs confirmation", liveOps, []string{"ops", "maintenance", "set", "--mode", "hard", "--env", "staging"}, nil, 8, "confirmation_required", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTOMO_TOKEN", tc.token)
			t.Setenv("OTOMO_ENV", "")
			h.srv.Override = map[string][2]string{}
			if tc.setup != nil {
				tc.setup()
			}
			before := len(h.srv.Writes())
			exit, env := h.run(tc.args...)
			if exit != tc.exit || env.OK || env.Error == nil {
				t.Fatalf("exit %d (want %d), env %+v", exit, tc.exit, env)
			}
			if tc.code != "" && env.Error.Code != tc.code {
				t.Errorf("code %q, want %q (%s)", env.Error.Code, tc.code, env.Error.Message)
			}
			if env.Error.ExitCode != exit || env.Error.Hint == "" {
				t.Errorf("error %+v must carry its exit code and a hint", env.Error)
			}
			if tc.hintIn != "" && !strings.Contains(env.Error.Hint, tc.hintIn) {
				t.Errorf("hint %q does not mention %q", env.Error.Hint, tc.hintIn)
			}
			if exit == 8 && len(h.srv.Writes()) != before {
				t.Error("a refused write reached the server")
			}
		})
	}
}

func TestServerSideForbiddenIsExitFour(t *testing.T) {
	h := newHarness(t)
	// The token says live_ops but the server has demoted the account: the CLI's local
	// check passes and the server's 403 must map to exit 4.
	tok := h.srv.Token(fake.Identity{ID: "u-d", Role: "live_ops", ServerRole: "viewer"}, time.Now().Add(time.Hour))
	t.Setenv("OTOMO_TOKEN", tok)
	exit, env := h.run("config", "versions", "create", "economy", "--env", "staging")
	if exit != 4 || env.Error.Code != "forbidden" || env.Error.Upstream == nil || env.Error.Upstream.Code != "insufficient_role" {
		t.Fatalf("exit %d %+v", exit, env.Error)
	}
}

func TestRevokedAndDemotedAgentTokens(t *testing.T) {
	h := newHarness(t)
	tok := h.token("live_ops", true)
	t.Setenv("OTOMO_TOKEN", tok)
	h.srv.SetIdentity(tok, fake.Identity{ID: "u-live_ops", Role: "live_ops", CLI: true, Revoked: true})
	if exit, env := h.run("auth", "status", "--env", "staging"); exit != 3 || env.Error.Code != "token_revoked" {
		t.Errorf("revoked: exit %d %+v", exit, env.Error)
	}
	h.srv.SetIdentity(tok, fake.Identity{ID: "u-live_ops", Role: "live_ops", CLI: true, ServerRole: "viewer"})
	if exit, env := h.run("auth", "status", "--env", "staging"); exit != 3 || env.Error.Code != "role_changed" {
		t.Errorf("demoted: exit %d %+v", exit, env.Error)
	}
}

func TestDryRunPublishComposesWithoutWriting(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	exit, env := h.run("config", "releases", "publish", "--channel", "staging", "--env", "staging", "--dry-run")
	if exit != 0 || !env.DryRun {
		t.Fatalf("exit %d %+v", exit, env)
	}
	if n := len(h.srv.Writes()); n != 0 {
		t.Fatalf("dry run sent %d writes", n)
	}
	sent := env.Result["would_send"].([]any)
	if len(sent) != 1 {
		t.Fatalf("would_send %v", sent)
	}
	body := sent[0].(map[string]any)["body"].(map[string]any)
	versions := body["versions"].([]any)
	if len(versions) != 2 || !strings.Contains(body["message"].(string), "economy v4→v5") {
		t.Errorf("composed body %v", body)
	}
	preview := env.Result["preview"].(map[string]any)
	if preview["source"] != "local" {
		t.Errorf("without a suggest route the suggestion is local: %v", preview["source"])
	}
}

func TestPublishUsesTheServerSuggestionWhenPresent(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	h.srv.Suggest = map[string]any{"base_release_id": 2, "label": "staging-2026.11.07.1", "message": "server says",
		"versions": []any{map[string]any{"namespace": "economy", "version": 5}}, "packs": []any{}, "min_client_version": "1.0.0"}
	exit, env := h.run("config", "releases", "suggest", "--channel", "staging", "--env", "staging")
	if exit != 0 || env.Result["source"] != "server" || env.Result["label"] != "staging-2026.11.07.1" {
		t.Fatalf("exit %d %v", exit, env.Result)
	}
	exit, env = h.run("config", "releases", "publish", "--channel", "staging", "--env", "staging")
	if exit != 0 {
		t.Fatalf("publish exit %d %+v", exit, env.Error)
	}
	w := h.srv.Writes()
	if len(w) != 1 || w[0].Body["message"] != "server says" {
		t.Errorf("writes %+v", w)
	}
}

// The Config service's suggest route (services/config/internal/api/suggest.go) answers a
// description, not a selection: the CLI keeps its own versions, sends them as the query,
// and takes the server's message, next_version and changes.
func TestPublishUsesTheConfigServiceSuggestionShape(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	h.srv.Suggest = map[string]any{"channel": "staging", "base_release_id": 2, "head_message": "initial",
		"next_version": "1.2.0", "suggested_title": "economy: 1 setting changed", "suggested_body": "",
		"suggested_message": "economy: 1 setting changed",
		"changes": []any{map[string]any{"namespace": "economy", "audience": "server", "status": "changed",
			"from_version": 4, "to_version": 5, "added": 0, "removed": 0, "changed": 1, "paths": []any{"/prices/gold"}}},
		"packs_added": []any{}, "packs_removed": []any{}, "warnings": []any{"Raises the oldest allowed game version to 1.2.0"}}
	exit, env := h.run("config", "releases", "suggest", "--channel", "staging", "--env", "staging")
	if exit != 0 || env.Result["source"] != "server" || env.Result["message"] != "economy: 1 setting changed" ||
		env.Result["min_client_version"] != "1.2.0" || len(env.Result["versions"].([]any)) != 2 {
		t.Fatalf("exit %d %v", exit, env.Result)
	}
	asked := false
	for _, c := range h.srv.Calls {
		if strings.HasSuffix(c.Path, "/releases/suggest") {
			asked = true
			if !strings.Contains(c.Query, "versions=") || !strings.Contains(c.Query, "economy%3A5") {
				t.Errorf("suggest query %q does not carry the selection", c.Query)
			}
		}
	}
	if !asked {
		t.Fatal("the suggest route was never asked")
	}
	exit, env = h.run("config", "releases", "publish", "--channel", "staging", "--env", "staging")
	if exit != 0 {
		t.Fatalf("publish exit %d %+v", exit, env.Error)
	}
	w := h.srv.Writes()
	if len(w) != 1 || w[0].Body["message"] != "economy: 1 setting changed" || w[0].Body["min_client_version"] != "1.2.0" {
		t.Errorf("writes %+v", w)
	}
}

func TestPublishToProductionLiveNeedsAdminExplicitEnvAndYes(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("admin", true))
	if exit, env := h.run("config", "releases", "publish", "--channel", "live", "--env", "production"); exit != 8 || env.Error.Code != "confirmation_required" {
		t.Fatalf("without --yes: %d %+v", exit, env.Error)
	}
	exit, env := h.run("config", "releases", "publish", "--channel", "live", "--env", "production", "--yes")
	if exit != 0 || env.Env["name"] != "production" || env.Env["explicit"] != true {
		t.Fatalf("with --yes: %d %+v", exit, env)
	}
}

func TestDraftPatchRecordsWhatItReplaces(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	exit, env := h.run("config", "draft", "patch", "economy", "--set", "/prices/gold=120", "--set", "/prices/new=1", "--remove", "/prices/gem", "--env", "staging")
	if exit != 0 {
		t.Fatalf("exit %d %+v", exit, env.Error)
	}
	w := h.srv.Writes()
	if len(w) != 1 || w[0].Method != "PATCH" {
		t.Fatalf("writes %+v", w)
	}
	changes := w[0].Body["changes"].([]any)
	gold := changes[0].(map[string]any)
	if gold["was"] != float64(100) || gold["value"] != float64(120) || len(gold["path"].([]any)) != 2 {
		t.Errorf("set change %v", gold)
	}
	if _, has := changes[1].(map[string]any)["was"]; has {
		t.Errorf("a new property has no was: %v", changes[1])
	}
	if rm := changes[2].(map[string]any); rm["op"] != "remove" || rm["was"] != float64(5) {
		t.Errorf("remove change %v", rm)
	}
	if w[0].Body["base_revision"] != float64(9) {
		t.Errorf("base_revision %v", w[0].Body["base_revision"])
	}
}

func TestMaintenancePreviewsSavesAgainstRevisionAndWaits(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	h.srv.AppliedAfter = 1
	exit, env := h.run("ops", "maintenance", "set", "--mode", "warning", "--title", "Soon", "--env", "staging", "--wait", "--timeout-seconds", "30")
	if exit != 0 {
		t.Fatalf("exit %d %+v", exit, env.Error)
	}
	w := h.srv.Writes()
	if len(w) != 1 || w[0].Headers.Get("If-Match") != `"3"` || w[0].Body["preview_id"] != "prev-1" {
		t.Fatalf("save %+v", w)
	}
	title := w[0].Body["title"].(map[string]any)
	if title["en"] != "Soon" || title["ja"] != "メンテ" {
		t.Errorf("other locales must be kept: %v", title)
	}
	st := env.Result["status"].(map[string]any)
	if st["applied"] != true {
		t.Errorf("waited status %v", st)
	}
	if !strings.Contains(h.last, "waiting for enforcers") {
		t.Errorf("progress was not reported on stderr: %q", h.last)
	}
}

func TestAnnouncementsAreValidatedBeforeSending(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	bad := [][]string{
		{"announcements", "add", "Bad_ID", "--title", "t", "--body", "b"},
		{"announcements", "add", "ok", "--locale", "EN", "--title", "t", "--body", "b"},
		{"announcements", "add", "ok", "--title", strings.Repeat("x", 121), "--body", "b"},
		{"announcements", "add", "ok", "--title", "t", "--body", "b", "--starts-at", "2026-11-10T00:00:00Z", "--ends-at", "2026-11-09T00:00:00Z"},
	}
	for _, args := range bad {
		if exit, env := h.run(append(args, "--env", "staging")...); exit != 2 {
			t.Errorf("%v: exit %d %+v", args, exit, env.Error)
		}
	}
	if len(h.srv.Writes()) != 0 {
		t.Fatal("an invalid announcement reached the server")
	}
	exit, env := h.run("announcements", "add", "spring", "--title", "Spring", "--body", "Soon", "--published", "--env", "staging")
	if exit != 0 {
		t.Fatalf("add: %d %+v", exit, env.Error)
	}
	ch := h.srv.Writes()[0].Body["changes"].([]any)[0].(map[string]any)
	rows := ch["value"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["published"] != true || len(ch["was"].([]any)) != 0 {
		t.Errorf("change %v", ch)
	}
}

func TestTokensNeverAppearInOutput(t *testing.T) {
	h := newHarness(t)
	tok := h.srv.Token(fake.Identity{ID: "u", Role: "viewer"}, time.Now().Add(time.Hour))
	h.srv.SetIdentity(tok, fake.Identity{})
	h.srv.EchoToken = true
	unknown := tok + "x"
	t.Setenv("OTOMO_TOKEN", unknown)
	var out, errb bytes.Buffer
	for _, json := range []bool{true, false} {
		args := []string{"config", "namespaces", "list", "--env", "staging"}
		if json {
			args = append(args, "--json")
		}
		otomo.Main(args, otomo.IO{In: strings.NewReader(""), Out: &out, Err: &errb})
	}
	all := out.String() + errb.String()
	if strings.Contains(all, unknown) || strings.Contains(all, "eyJ") {
		t.Fatalf("a token leaked: %s", all)
	}
	if !strings.Contains(all, "redacted") {
		t.Errorf("the echoed token should show as redacted: %s", all)
	}
}

func TestTokenPrecedence(t *testing.T) {
	h := newHarness(t)
	generic := h.token("viewer", true)
	perEnv := h.token("live_ops", true)
	t.Setenv("OTOMO_TOKEN", generic)
	t.Setenv("OTOMO_TOKEN_STAGING", perEnv)
	_, env := h.run("auth", "status", "--env", "staging")
	if env.Result["role"] != "live_ops" || env.Result["token"].(map[string]any)["source"] != "OTOMO_TOKEN_STAGING" {
		t.Errorf("per-environment token should win: %v", env.Result)
	}
	file := filepath.Join(h.dir, "tok")
	_ = os.WriteFile(file, []byte(h.token("admin", true)+"\n"), 0o600)
	_, env = h.run("auth", "status", "--env", "staging", "--token-file", file)
	if env.Result["role"] != "admin" {
		t.Errorf("--token-file should win: %v", env.Result)
	}
	if s, _ := json.Marshal(env); strings.Contains(string(s), "eyJ") {
		t.Error("auth status printed a token")
	}
}

func TestProductionIsNeverADefault(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	if exit, env := h.run("envs", "add", "prod2", "--url", "https://admin.example.com", "--kind", "production", "--default"); exit != 8 {
		t.Errorf("production default accepted: %d %+v", exit, env)
	}
	t.Setenv("OTOMO_URL", h.srv.URL)
	exit, env := h.run("config", "draft", "patch", "economy", "--set", "/prices/gold=1")
	if exit != 8 || env.Env["kind"] != "production" {
		t.Errorf("OTOMO_URL without a kind is production and needs an explicit --env: %d %+v", exit, env)
	}
}

func TestLoginRefusesWithoutATerminal(t *testing.T) {
	newHarness(t)
	var out, errb bytes.Buffer
	code := otomo.Main([]string{"login", "--env", "staging", "--json"}, otomo.IO{In: strings.NewReader("a@b.c\npassword\n"), Out: &out, Err: &errb})
	if code != otomo.ExitPolicy || !strings.Contains(out.String(), "OTOMO_TOKEN") {
		t.Fatalf("login without a TTY: %d %s", code, out.String())
	}
}

func TestCredentialsFileIsPrivate(t *testing.T) {
	h := newHarness(t)
	err := otomo.SaveCreds(otomo.CredFile{Environments: map[string]otomo.Credential{"staging": {BaseURL: h.srv.URL, AccessToken: "secret-access-token-value"}}})
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		t.Skip("POSIX modes do not apply; the ACL is narrowed with icacls (best effort)")
	}
	fi, err := os.Stat(filepath.Join(h.dir, "credentials.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
}

func TestEveryCommandHasHelpExamplesAndAValidSchema(t *testing.T) {
	reg := otomo.Commands()
	for _, c := range reg.All() {
		if c.Summary == "" || c.Help == "" || len(c.Examples) == 0 {
			t.Errorf("%s lacks summary, help or examples", c.Name)
		}
		if !c.Local && c.MinRole == "" && c.Write {
			t.Errorf("%s writes without a role", c.Name)
		}
		var out, errb bytes.Buffer
		if code := otomo.Main(append(strings.Fields(c.CLIPath()), "--help"), otomo.IO{Out: &out, Err: &errb}); code != 0 || !strings.Contains(out.String(), "Examples:") {
			t.Errorf("%s --help: %d %q", c.Name, code, out.String())
		}
		if _, err := json.Marshal(c.Describe()); err != nil {
			t.Errorf("%s schema: %v", c.Name, err)
		}
	}
}

func TestSchemaGolden(t *testing.T) {
	var out, errb bytes.Buffer
	if code := otomo.Main([]string{"schema", "--json"}, otomo.IO{Out: &out, Err: &errb}); code != 0 {
		t.Fatalf("schema: %d %s", code, errb.String())
	}
	var env struct {
		Result any `json:"result"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	got, _ := json.MarshalIndent(env.Result, "", "  ")
	got = append(got, '\n')
	path := filepath.Join("testdata", "schema.golden.json")
	if *update {
		_ = os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -run TestSchemaGolden -update)", err)
	}
	if !bytes.Equal(bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")), got) {
		t.Fatal("otomo schema changed; review it and run go test ./internal/otomo -run TestSchemaGolden -update")
	}
}

func TestExplainKnowsEveryCode(t *testing.T) {
	newHarness(t)
	for _, code := range otomo.CatalogueCodes() {
		var out bytes.Buffer
		if c := otomo.Main([]string{"explain", code, "--json"}, otomo.IO{Out: &out, Err: &out}); c != 0 || !strings.Contains(out.String(), `"hint"`) {
			t.Errorf("explain %s: %d %s", code, c, out.String())
		}
	}
}

// gateway_dev's environment relay renames admin-auth's refresh cookie per environment
// (services/gateway_dev/internal/envrelay); a CLI environment that reaches a remote
// through `/env/<name>` must send and read that name, or a stored login never refreshes.
func TestRefreshCookieNameFollowsTheRelayPrefix(t *testing.T) {
	for prefix, want := range map[string]string{
		"":              "__Host-otomo_refresh",
		"/env/staging":  "__Host-otomo_refresh_staging",
		"/env/staging/": "__Host-otomo_refresh_staging",
		"/other/prefix": "__Host-otomo_refresh",
		"/env/a/b":      "__Host-otomo_refresh",
	} {
		if got := (otomo.Environment{RelayPrefix: prefix}).RefreshCookieName(); got != want {
			t.Errorf("relay prefix %q: cookie %q, want %q", prefix, got, want)
		}
	}
}
