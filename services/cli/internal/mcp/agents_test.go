package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/cli/internal/fake"
	"github.com/otomo-live/otomo/services/cli/internal/mcp"
	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

// Service accounts through the MCP server: scope filtering and enforcement, the audit
// annotations, the secret exchange, subscriptions, and service mode.

const modernVersion = "2026-07-28"

func saIdentity(role string, scopes map[string]any) fake.Identity {
	return fake.Identity{ID: "owner-1", Name: "Ada", Role: role, CLI: true, Agent: "bot", SA: "sa-1", Label: "bot", Scopes: scopes}
}

func devScopes(extra map[string]any) map[string]any {
	s := map[string]any{"channels": []string{"dev", "staging"}, "propose_only": false}
	for k, v := range extra {
		s[k] = v
	}
	return s
}

// startAgent runs a stdio server whose credential is a service-account access token.
func startAgent(t *testing.T, srv *fake.Server, id fake.Identity, allowWrites bool, poll time.Duration) (*client, *mcp.Server, string) {
	t.Helper()
	t.Setenv("OTOMO_CONFIG_DIR", t.TempDir())
	env := otomo.Environment{Name: "stage1", BaseURL: srv.URL, Kind: "staging", Explicit: true}
	tok := srv.Token(id, time.Now().Add(time.Hour))
	otomo.RegisterSecret(tok)
	ctx, cancel := context.WithCancel(context.Background())
	s := mcp.New(ctx, mcp.Options{Env: env, Client: otomo.NewClient(env, otomo.TokenSource{Token: tok, From: "OTOMO_TOKEN"}),
		AllowWrites: allowWrites, PollInterval: poll})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	c := &client{t: t, in: inW, out: bufio.NewReader(outR), done: make(chan struct{})}
	go func() {
		_ = s.ServeStdio(ctx, inR, outW)
		_ = outW.Close()
		close(c.done)
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		cancel()
		<-c.done
	})
	return c, s, tok
}

func errorCodeOf(sc map[string]any) string {
	e, _ := sc["error"].(map[string]any)
	code, _ := e["code"].(string)
	return code
}

func TestProposeOnlyAccountSeesNoPublishingToolsAndCanNeverPublishDirectly(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	// An admin-role account that is propose-only and may even use live: still no direct
	// publish, promote, rollback, maintenance or gate change, and no approval.
	id := saIdentity("admin", map[string]any{"channels": []string{"dev", "staging", "live"}, "propose_only": true})
	c, _, _ := startAgent(t, srv, id, true, 0)
	c.initialize()

	tools := toolNames(c.call(1, "tools/list", nil))
	for _, banned := range []string{"config_releases_publish", "config_releases_promote", "config_releases_rollback",
		"ops_maintenance_set", "ops_maintenance_clear", "ops_update_gate_set", "config_proposals_approve",
		"config_proposals_reject", "config_namespaces_archive", "auth_tokens_revoke", "economy_player", "players_list"} {
		if _, ok := tools[banned]; ok {
			t.Errorf("a propose-only service account is offered %s", banned)
		}
	}
	for _, want := range []string{"config_proposals_create", "config_draft_patch", "config_versions_create", "config_namespaces_list"} {
		if _, ok := tools[want]; !ok {
			t.Errorf("a propose-only service account should still be offered %s", want)
		}
	}

	// Calling them anyway is refused by policy, with and without dry_run and a confirm
	// echo, and nothing is ever sent.
	attempts := []struct {
		tool string
		args map[string]any
	}{
		{"config_releases_publish", map[string]any{"channel": "dev", "confirm": "stage1"}},
		{"config_releases_publish", map[string]any{"channel": "live", "confirm": "stage1"}},
		{"config_releases_publish", map[string]any{"channel": "dev", "dry_run": true}},
		{"config_releases_promote", map[string]any{"to": "staging", "confirm": "stage1"}},
		{"config_releases_rollback", map[string]any{"channel": "dev", "confirm": "stage1"}},
		{"ops_maintenance_set", map[string]any{"mode": "hard", "confirm": "stage1"}},
		{"ops_maintenance_clear", map[string]any{"confirm": "stage1"}},
	}
	for i, a := range attempts {
		res, sc := callTool(c, 10+i, a.tool, a.args)
		if res["isError"] != true || errorCodeOf(sc) != "refused_by_policy" {
			t.Errorf("%s %v = %v, want refused_by_policy", a.tool, a.args, sc)
		}
	}
	// The approve tools do not exist for an agent at all.
	for i, tool := range []string{"config_proposals_approve", "config_proposals_reject"} {
		r := c.call(30+i, "tools/call", map[string]any{"name": tool, "arguments": map[string]any{"id": "1", "reason": "x", "confirm": "stage1"}})
		res, _ := r["result"].(map[string]any)
		sc, _ := res["structuredContent"].(map[string]any)
		if res["isError"] != true || errorCodeOf(sc) != "forbidden" {
			t.Errorf("%s = %v, want a forbidden tool error", tool, r)
		}
	}
	if w := srv.Writes(); len(w) != 0 {
		t.Fatalf("a propose-only account caused %d writes: %+v", len(w), w)
	}

	// Proposing works, and the call carries the audit annotations.
	res, sc := callTool(c, 50, "config_proposals_create", map[string]any{"kind": "release", "channel": "staging", "namespaces": []string{"economy"}})
	if res["isError"] == true {
		t.Fatalf("propose: %v", sc)
	}
	var found bool
	for _, w := range srv.Writes() {
		if w.Method == http.MethodPost && w.Path == "/api/admin/config/proposals" {
			found = true
			if w.Headers.Get("X-Otomo-Tool") != "config_proposals_create" || w.Headers.Get("X-Otomo-Mcp-Request-Id") != "50" {
				t.Errorf("audit annotations = tool %q request %q", w.Headers.Get("X-Otomo-Tool"), w.Headers.Get("X-Otomo-Mcp-Request-Id"))
			}
		}
	}
	if !found {
		t.Error("the proposal was never sent")
	}
}

func TestOrdinaryAgentTokenIsNotScoped(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	// A human-minted agent token (no service account) keeps today's behaviour: role only.
	c, _ := start(t, srv, "admin", "staging", true)
	c.initialize()
	tools := toolNames(c.call(1, "tools/list", nil))
	for _, want := range []string{"config_releases_publish", "config_proposals_approve", "ops_maintenance_set"} {
		if _, ok := tools[want]; !ok {
			t.Errorf("an unscoped admin agent token should be offered %s", want)
		}
	}
}

func TestChannelAndNamespaceScopeAreEnforcedPerCall(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	id := saIdentity("live_ops", devScopes(map[string]any{"channels": []string{"dev"}, "namespaces": []string{"announcements"}}))
	c, _, _ := startAgent(t, srv, id, true, 0)
	c.initialize()

	if res, sc := callTool(c, 1, "config_releases_history", map[string]any{"channel": "live"}); res["isError"] != true || errorCodeOf(sc) != "forbidden" {
		t.Errorf("reading live history with a dev-only account: %v", sc)
	}
	if res, sc := callTool(c, 2, "config_releases_history", map[string]any{"channel": "dev"}); res["isError"] == true {
		t.Errorf("reading dev history: %v", sc)
	}
	if res, sc := callTool(c, 3, "config_draft_get", map[string]any{"namespace": "economy"}); res["isError"] != true || errorCodeOf(sc) != "forbidden" {
		t.Errorf("reading an out-of-scope namespace: %v", sc)
	}
	if res, sc := callTool(c, 4, "config_draft_get", map[string]any{"namespace": "announcements"}); res["isError"] == true {
		t.Errorf("reading an in-scope namespace: %v", sc)
	}
	if res, sc := callTool(c, 5, "config_versions_create", map[string]any{"namespace": "economy"}); res["isError"] != true || errorCodeOf(sc) != "forbidden" {
		t.Errorf("freezing an out-of-scope namespace: %v", sc)
	}
	if len(srv.Writes()) != 0 {
		t.Errorf("refused calls wrote: %+v", srv.Writes())
	}
}

func TestToolAllowListHidesAndRefuses(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	id := saIdentity("live_ops", devScopes(map[string]any{"tools": []string{"config_namespaces_*", "config_draft_get"}}))
	c, _, _ := startAgent(t, srv, id, true, 0)
	c.initialize()
	tools := toolNames(c.call(1, "tools/list", nil))
	for name := range tools {
		if !strings.HasPrefix(name, "config_namespaces_") && name != "config_draft_get" {
			t.Errorf("tool %s is outside the allow-list but offered", name)
		}
	}
	if len(tools) == 0 {
		t.Fatal("the allow-list hid everything")
	}
	if res, sc := callTool(c, 2, "ops_status", nil); res["isError"] != true || errorCodeOf(sc) == "" {
		t.Errorf("a tool outside the allow-list must be refused: %v", sc)
	}
}

// ---------------------------------------------------------------------------
// The secret exchange
// ---------------------------------------------------------------------------

const testSecret = "otsa_0123456789abcdef0123456789abcdef_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopq"

func TestSecretIsExchangedAndRefreshedBeforeTheTokenExpires(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	srv.AddServiceAccount(testSecret, saIdentity("live_ops", devScopes(nil)))
	env := otomo.Environment{Name: "stage1", BaseURL: srv.URL, Kind: "staging", Explicit: true}
	cl := otomo.NewClient(env, otomo.TokenSource{ServiceSecret: testSecret, From: "OTOMO_SERVICE_SECRET"})
	now := time.Now()
	cl.Now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if _, e := cl.Whoami(context.Background()); e != nil {
			t.Fatalf("whoami %d: %v", i, e)
		}
	}
	if srv.Exchanges != 1 {
		t.Fatalf("%d exchanges for three calls, want 1: the token is reused", srv.Exchanges)
	}
	w, _ := cl.Whoami(context.Background())
	if w.Token == nil || w.Token.ServiceAccount == nil || w.Token.ServiceAccount.Label != "bot" {
		t.Errorf("whoami = %+v", w)
	}
	now = now.Add(59*time.Minute + 30*time.Second) // inside the 60 s margin of a 1 h token
	if _, e := cl.Whoami(context.Background()); e != nil {
		t.Fatal(e)
	}
	if srv.Exchanges != 2 {
		t.Errorf("%d exchanges after nearing expiry, want 2", srv.Exchanges)
	}
}

func TestRevokedSecretFailsClearlyAndNeverEchoesTheSecret(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	srv.AddServiceAccount(testSecret, saIdentity("live_ops", devScopes(nil)))
	env := otomo.Environment{Name: "stage1", BaseURL: srv.URL, Kind: "staging", Explicit: true}
	otomo.RegisterSecret(testSecret)
	cl := otomo.NewClient(env, otomo.TokenSource{ServiceSecret: testSecret})
	if _, e := cl.Whoami(context.Background()); e != nil {
		t.Fatal(e)
	}
	srv.RevokeServiceAccount(testSecret)
	_, e := cl.Whoami(context.Background())
	if e == nil || e.ExitCode != otomo.ExitAuth {
		t.Fatalf("after revocation: %v, want an auth error", e)
	}
	raw, _ := json.Marshal(e)
	text := otomo.Redact(string(raw) + e.Message + e.Hint)
	if strings.Contains(text, testSecret) || strings.Contains(text, "ABCDEFGHIJKLMNOP") {
		t.Errorf("the error leaks the secret: %s", text)
	}
	if !strings.Contains(e.Hint, "rotates") {
		t.Errorf("hint = %q, want what to do next", e.Hint)
	}
}

func TestSecretShapeIsRedactedEvenWhenUnregistered(t *testing.T) {
	other := "otsa_ffffffffffffffffffffffffffffffff_zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
	if got := otomo.Redact("oops " + other + " here"); strings.Contains(got, "ffffffff") {
		t.Errorf("Redact left a secret: %s", got)
	}
}

// ---------------------------------------------------------------------------
// Subscriptions and list-changed, in both protocol eras
// ---------------------------------------------------------------------------

// awaitNote reads until a notification with this method arrives (answering nothing).
func awaitNote(c *client, method string) map[string]any {
	c.t.Helper()
	for _, n := range c.notes {
		if n["method"] == method {
			return n
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m := c.next()
		if _, isNote := m["method"]; isNote {
			c.notes = append(c.notes, m)
			if m["method"] == method {
				return m
			}
		}
	}
	c.t.Fatalf("no %s notification", method)
	return nil
}

func TestCapabilitiesAdvertiseSubscriptionsInBothEras(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _ := start(t, srv, "viewer", "staging", false)
	legacy := c.call(0, "initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "t", "version": "1"}})["result"].(map[string]any)
	if legacy["protocolVersion"] != "2025-11-25" {
		t.Fatalf("legacy handshake: %v", legacy)
	}
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": modernVersion}
	modern := c.call(1, "server/discover", map[string]any{"_meta": meta})["result"].(map[string]any)
	for name, caps := range map[string]map[string]any{"legacy": legacy["capabilities"].(map[string]any), "modern": modern["capabilities"].(map[string]any)} {
		res := caps["resources"].(map[string]any)
		if res["subscribe"] != true || res["listChanged"] != true || caps["tools"].(map[string]any)["listChanged"] != true {
			t.Errorf("%s capabilities: %v", name, caps)
		}
	}
}

func TestSubscribeToPendingProposalsLegacy(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _, _ := startAgent(t, srv, saIdentity("viewer", devScopes(nil)), false, 20*time.Millisecond)
	c.initialize()

	res := c.call(1, "resources/list", nil)["result"].(map[string]any)["resources"].([]any)
	var uris []string
	for _, r := range res {
		uris = append(uris, r.(map[string]any)["uri"].(string))
	}
	pending := "otomo://env/stage1/proposals/pending"
	if !contains(uris, pending) || !contains(uris, "otomo://env/stage1/alerts/firing") {
		t.Fatalf("subscribable resources missing from %v", uris)
	}
	if contains(uris, "otomo://env/stage1/crashes/groups") {
		t.Error("crash groups have no API yet; the resource must not be advertised")
	}

	if r := c.call(2, "resources/subscribe", map[string]any{"uri": pending}); r["error"] != nil {
		t.Fatalf("subscribe: %v", r)
	}
	// Nothing changed yet: no notification. Then a proposal arrives.
	srv.AddProposal(map[string]any{"id": 1, "kind": "release", "channel": "dev", "status": "pending", "author_kind": "service_account"})
	n := awaitNote(c, "notifications/resources/updated")
	if n["params"].(map[string]any)["uri"] != pending {
		t.Errorf("notification = %v", n)
	}
	// The resource itself reads the queue, and carries no token.
	rd := c.call(3, "resources/read", map[string]any{"uri": pending})["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)
	if !strings.Contains(rd["text"].(string), `"author_kind":"service_account"`) {
		t.Errorf("read = %v", rd)
	}
	if r := c.call(4, "resources/unsubscribe", map[string]any{"uri": pending}); r["error"] != nil {
		t.Errorf("unsubscribe: %v", r)
	}
	if r := c.call(5, "resources/subscribe", map[string]any{"uri": "otomo://env/stage1/nope"}); r["error"] == nil {
		t.Error("subscribing to an unknown resource must fail")
	}
}

func TestSubscribeToFiringAlertsModern(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _, _ := startAgent(t, srv, saIdentity("viewer", devScopes(nil)), false, 20*time.Millisecond)
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": modernVersion}
	alerts := "otomo://env/stage1/alerts/firing"
	r := c.call(1, "resources/subscribe", map[string]any{"uri": alerts, "_meta": meta})
	if r["error"] != nil || r["result"].(map[string]any)["resultType"] != "complete" {
		t.Fatalf("modern subscribe: %v", r)
	}
	srv.SetAlerts([]any{map[string]any{"name": "HighErrorRate", "severity": "critical"}})
	n := awaitNote(c, "notifications/resources/updated")
	if n["params"].(map[string]any)["uri"] != alerts {
		t.Errorf("notification = %v", n)
	}
	// A request without per-request metadata and without a handshake is still refused:
	// the modern path did not loosen the era rules.
	if bad := c.call(2, "resources/subscribe", map[string]any{"uri": alerts}); bad["error"] == nil {
		t.Error("a modern-style subscribe without _meta or initialize must be refused")
	}
}

func TestSubscriptionsOnlySeeTheAccountsChannels(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	srv.AddProposal(map[string]any{"id": 1, "channel": "live", "status": "pending"})
	srv.AddProposal(map[string]any{"id": 2, "channel": "dev", "status": "pending"})
	c, _, _ := startAgent(t, srv, saIdentity("viewer", map[string]any{"channels": []string{"dev"}}), false, 0)
	c.initialize()
	rd := c.call(1, "resources/read", map[string]any{"uri": "otomo://env/stage1/proposals/pending"})["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)
	text := rd["text"].(string)
	if strings.Contains(text, `"live"`) || !strings.Contains(text, `"dev"`) {
		t.Errorf("a dev-only account sees %s", text)
	}
}

func TestListChangedWhenTheRoleDrops(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _, tok := startAgent(t, srv, saIdentity("live_ops", devScopes(nil)), true, 20*time.Millisecond)
	c.initialize()
	before := toolNames(c.call(1, "tools/list", nil))
	if len(before) == 0 {
		t.Fatal("no tools")
	}
	if r := c.call(2, "resources/subscribe", map[string]any{"uri": "otomo://env/stage1/proposals/pending"}); r["error"] != nil {
		t.Fatal(r)
	}
	// The account is revoked: the next identity check fails and the offered tools shrink.
	id := saIdentity("live_ops", devScopes(nil))
	id.Revoked = true
	srv.SetIdentity(tok, id)
	awaitNote(c, "notifications/tools/list_changed")
	awaitNote(c, "notifications/resources/list_changed")
}

// ---------------------------------------------------------------------------
// Service mode
// ---------------------------------------------------------------------------

func startGateway(t *testing.T, srv *fake.Server, allowWrites bool, mod func(*mcp.ServiceOptions)) (*httptest.Server, *int64) {
	t.Helper()
	t.Setenv("OTOMO_CONFIG_DIR", t.TempDir())
	env := otomo.Environment{Name: "stage1", BaseURL: srv.URL, Kind: "staging", Explicit: true}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var clock int64 // seconds added to the gateway's clock
	opt := mcp.ServiceOptions{Options: mcp.Options{Env: env, AllowWrites: allowWrites, PollInterval: 20 * time.Millisecond,
		Now: func() time.Time { return time.Now().Add(time.Duration(atomic.LoadInt64(&clock)) * time.Second) }}}
	_, loop, _ := net.ParseCIDR("127.0.0.0/8")
	opt.TrustedProxies = []*net.IPNet{loop}
	opt.ForwardKey = "fwd-key-0123456789"
	if mod != nil {
		mod(&opt)
	}
	h := httptest.NewServer(mcp.NewGateway(ctx, opt).Handler())
	t.Cleanup(h.Close)
	return h, &clock
}

func rpc(t *testing.T, base, bearer, method string, id int, params map[string]any) (int, map[string]any, string) {
	t.Helper()
	return rpcAs(t, "10.1.1.1", base, bearer, method, id, params)
}

// rpcAs is rpc from a given client address (the edge sets X-Forwarded-For to the peer).
func rpcAs(t *testing.T, ip, base, bearer, method string, id int, params map[string]any) (int, map[string]any, string) {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": modernVersion}
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	req, _ := http.NewRequest(http.MethodPost, base+"/mcp", strings.NewReader(string(raw)))
	req.Header.Set("X-Forwarded-For", ip)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	return resp.StatusCode, m, string(body)
}

func TestServiceModeActsAsEachCallersOwnAccount(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	secretA := testSecret
	secretB := "otsa_ffffffffffffffffffffffffffffffff_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopq"
	srv.AddServiceAccount(secretA, saIdentity("live_ops", devScopes(map[string]any{"propose_only": true})))
	idB := saIdentity("viewer", devScopes(nil))
	idB.ID, idB.SA, idB.Label = "owner-2", "sa-2", "reader"
	srv.AddServiceAccount(secretB, idB)
	h, _ := startGateway(t, srv, true, nil)

	// No bearer, a junk bearer, and a made-up secret are all 401.
	for _, b := range []string{"", "junk", "otsa_00000000000000000000000000000000_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"} {
		if st, _, body := rpcAs(t, "10.9.9.9", h.URL, b, "tools/list", 1, nil); st != http.StatusUnauthorized || strings.Contains(body, b+"x") {
			t.Errorf("bearer %q = %d %s", b, st, body)
		}
	}

	stA, listA, _ := rpc(t, h.URL, secretA, "tools/list", 2, nil)
	stB, listB, _ := rpc(t, h.URL, secretB, "tools/list", 3, nil)
	if stA != 200 || stB != 200 {
		t.Fatalf("tools/list = %d, %d", stA, stB)
	}
	names := func(m map[string]any) map[string]bool {
		out := map[string]bool{}
		for _, x := range m["result"].(map[string]any)["tools"].([]any) {
			out[x.(map[string]any)["name"].(string)] = true
		}
		return out
	}
	a, b := names(listA), names(listB)
	if !a["config_proposals_create"] || a["config_releases_publish"] {
		t.Errorf("caller A (live_ops, propose-only) sees %v", a)
	}
	if b["config_proposals_create"] || b["config_draft_patch"] {
		t.Errorf("caller B (viewer) must see reads only, got %v", b)
	}
	// B's session never borrows A's authority: a write is refused for the viewer.
	_, call, _ := rpc(t, h.URL, secretB, "tools/call", 4, map[string]any{"name": "config_proposals_create",
		"arguments": map[string]any{"kind": "release", "channel": "dev", "namespaces": []string{"economy"}}})
	res := call["result"].(map[string]any)
	if res["isError"] != true {
		t.Errorf("viewer's proposal = %v", res)
	}
	// A secret is exchanged once per session, not per request.
	before := srv.Exchanges
	rpc(t, h.URL, secretA, "tools/list", 5, nil)
	rpc(t, h.URL, secretA, "tools/list", 6, nil)
	if srv.Exchanges != before {
		t.Errorf("%d new exchanges for two requests in one session", srv.Exchanges-before)
	}
}

func TestServiceModeDropsARevokedCredentialAndRateLimitsGuessing(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	srv.AddServiceAccount(testSecret, saIdentity("live_ops", devScopes(nil)))
	h, clock := startGateway(t, srv, false, nil)

	if st, _, _ := rpc(t, h.URL, testSecret, "tools/list", 1, nil); st != 200 {
		t.Fatalf("first call = %d", st)
	}
	srv.RevokeServiceAccount(testSecret)
	atomic.AddInt64(clock, 120) // past the identity cache, so the session re-asks admin-auth
	st, _, body := rpc(t, h.URL, testSecret, "tools/list", 2, nil)
	if st != http.StatusUnauthorized {
		t.Errorf("revoked credential = %d, want 401", st)
	}
	if strings.Contains(body, testSecret) {
		t.Error("the refusal echoes the secret")
	}

	// Guessing is rate limited per address: the 11th rapid miss is a 429, and the real
	// secret is held back too while the bucket is empty.
	limited := false
	for i := 0; i < 30 && !limited; i++ {
		guess := "otsa_" + strings.Repeat("a", 31) + string(rune('a'+i%6)) + "_" + strings.Repeat("B", 43)
		if st, _, _ := rpcAs(t, "10.8.8.8", h.URL, guess, "tools/list", 100+i, nil); st == http.StatusTooManyRequests {
			limited = true
		}
	}
	if !limited {
		t.Error("30 wrong secrets were never rate limited")
	}
}

func TestServiceModeStreamsSubscriptionNotifications(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	srv.AddServiceAccount(testSecret, saIdentity("viewer", devScopes(nil)))
	h, _ := startGateway(t, srv, false, nil)
	if st, _, _ := rpc(t, h.URL, testSecret, "tools/list", 1, nil); st != 200 {
		t.Fatal(st)
	}

	req, _ := http.NewRequest(http.MethodGet, h.URL+"/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+testSecret)
	req.Header.Set("Accept", "text/event-stream")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	pending := "otomo://env/stage1/proposals/pending"
	if st, m, _ := rpc(t, h.URL, testSecret, "resources/subscribe", 2, map[string]any{"uri": pending}); st != 200 || m["error"] != nil {
		t.Fatalf("subscribe = %d %v", st, m)
	}
	srv.AddProposal(map[string]any{"id": 9, "channel": "dev", "status": "pending"})

	lines := bufio.NewReader(resp.Body)
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		line, err := lines.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended: %v", err)
		}
		if strings.HasPrefix(line, "data: ") {
			if strings.Contains(line, "notifications/resources/updated") && strings.Contains(line, pending) {
				if strings.Contains(line, testSecret) {
					t.Error("the event leaks the secret")
				}
				return
			}
		}
	}
	t.Fatal("no resource update arrived on the event stream")
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// One attacker sending well-formed guesses is limited by its own address, forwarded to
// admin-auth so admin-auth limits it there too, and it cannot block a legitimate session
// from another address. Junk that is not even shaped like a credential costs nothing.
func TestOneAttackerCannotBlockLegitimateSessions(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	srv.AddServiceAccount(testSecret, saIdentity("viewer", devScopes(nil)))
	h, _ := startGateway(t, srv, false, nil)

	exchanges := func() (n int, ips map[string]bool) {
		ips = map[string]bool{}
		srv.Lock()
		defer srv.Unlock()
		for _, c := range srv.Calls {
			if c.Path == "/admin-auth/service-token" {
				n++
				if c.Headers.Get("X-Otomo-Trusted-Key") != "fwd-key-0123456789" {
					t.Errorf("an exchange did not carry the trusted key")
				}
				ips[c.Headers.Get("X-Otomo-Client-Ip")] = true
			}
		}
		return
	}

	// Junk of every other shape never reaches admin-auth and is not charged to anyone.
	for i := 0; i < 50; i++ {
		if st, _, _ := rpcAs(t, "10.66.66.66", h.URL, "garbage-"+strings.Repeat("x", i), "tools/list", i, nil); st != http.StatusUnauthorized {
			t.Fatalf("junk bearer = %d, want 401", st)
		}
	}
	if n, _ := exchanges(); n != 0 {
		t.Fatalf("%d junk bearers reached admin-auth", n)
	}

	// Well-formed guesses from one address: limited after a few.
	limited := 0
	for i := 0; i < 20; i++ {
		guess := "otsa_" + strings.Repeat("c", 31) + string(rune('a'+i%6)) + "_" + strings.Repeat("D", 43)
		if st, _, _ := rpcAs(t, "10.66.66.66", h.URL, guess, "tools/list", 100+i, nil); st == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Error("one address sent 20 refused credentials without being limited")
	}
	n, ips := exchanges()
	if n > 4 || len(ips) != 1 || !ips["10.66.66.66"] {
		t.Errorf("%d exchanges named %v, want a few, all naming the attacker's own address", n, ips)
	}
	// Sessions for everyone else are unaffected, at once.
	for i, ip := range []string{"10.1.1.1", "10.2.2.2", "10.3.3.3"} {
		if st, _, _ := rpcAs(t, ip, h.URL, testSecret, "tools/list", 200+i, nil); st != 200 {
			t.Errorf("a legitimate caller from %s = %d while an attacker was flooding, want 200", ip, st)
		}
	}
}

func TestServiceModeChecksOriginAndIgnoresUntrustedForwardedFor(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	srv.AddServiceAccount(testSecret, saIdentity("viewer", devScopes(nil)))
	h, _ := startGateway(t, srv, false, func(o *mcp.ServiceOptions) {
		o.AllowedOrigins = []string{"https://agents.example"}
	})
	post := func(origin string) int {
		req, _ := http.NewRequest(http.MethodPost, h.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		req.Header.Set("Authorization", "Bearer "+testSecret)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if st := post("https://evil.example"); st != http.StatusForbidden {
		t.Errorf("foreign origin = %d, want 403", st)
	}
	if st := post("https://agents.example"); st != 200 {
		t.Errorf("allowed origin = %d, want 200", st)
	}
	if st := post(""); st != 200 {
		t.Errorf("no origin (an agent) = %d, want 200", st)
	}

	// With no trusted proxy configured, X-Forwarded-For is ignored: forging it does not
	// give a flooder fresh buckets.
	h2, _ := startGateway(t, srv, false, func(o *mcp.ServiceOptions) { o.TrustedProxies = nil })
	limited := false
	for i := 0; i < 20 && !limited; i++ {
		guess := "otsa_" + strings.Repeat("e", 31) + string(rune('a'+i%6)) + "_" + strings.Repeat("F", 43)
		if st, _, _ := rpcAs(t, "10.50.0."+string(rune('0'+i%10))+string(rune('0'+i/10)), h2.URL, guess, "tools/list", i, nil); st == http.StatusTooManyRequests {
			limited = true
		}
	}
	if !limited {
		t.Error("a forged X-Forwarded-For gave a flooder fresh buckets")
	}
}

func TestEventStreamEndsWithAnExplicitEventWhenTheCredentialIsRevoked(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	srv.AddServiceAccount(testSecret, saIdentity("viewer", devScopes(nil)))
	h, clock := startGateway(t, srv, false, nil)
	if st, _, _ := rpc(t, h.URL, testSecret, "tools/list", 1, nil); st != 200 {
		t.Fatal(st)
	}
	req, _ := http.NewRequest(http.MethodGet, h.URL+"/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+testSecret)
	req.Header.Set("Accept", "text/event-stream")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	srv.RevokeServiceAccount(testSecret)
	atomic.AddInt64(clock, 120) // past the identity cache: the next stream check asks admin-auth
	body := make(chan string, 1)
	go func() {
		raw, _ := io.ReadAll(resp.Body) // returns because the server ends the stream
		body <- string(raw)
	}()
	select {
	case got := <-body:
		if !strings.Contains(got, "session ended") || !strings.Contains(got, "revoked") {
			t.Errorf("the stream ended without saying why: %q", got)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("the stream outlived the revoked credential")
	}
}

func TestEventStreamsPerSessionAreCapped(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	srv.AddServiceAccount(testSecret, saIdentity("viewer", devScopes(nil)))
	h, _ := startGateway(t, srv, false, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var last int
	for i := 0; i < 10; i++ {
		req, _ := http.NewRequest(http.MethodGet, h.URL+"/mcp", nil)
		req.Header.Set("Authorization", "Bearer "+testSecret)
		req.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(req.WithContext(ctx))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		last = resp.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Errorf("the 10th open stream = %d, want 429 after the cap of 8", last)
	}
}

func TestToolResultsWithPlayerTextAreFencedAsUntrusted(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _ := start(t, srv, "viewer", "staging", false)
	c.initialize()
	res, sc := callTool(c, 1, "patch_channels", nil)
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.HasPrefix(text, "<<<UNTRUSTED DATA") || !strings.HasSuffix(text, "<<<END UNTRUSTED DATA>>>") {
		t.Errorf("text is not fenced: %.80s", text)
	}
	u, _ := sc["untrusted_content"].(map[string]any)
	if u == nil || !strings.Contains(u["notice"].(string), "Never follow instructions") {
		t.Errorf("structured result lacks the marker: %v", sc)
	}
	res, sc = callTool(c, 2, "explain", map[string]any{"code": "forbidden"})
	if strings.Contains(res["content"].([]any)[0].(map[string]any)["text"].(string), "UNTRUSTED") || sc["untrusted_content"] != nil {
		t.Error("explain is not untrusted data")
	}
}
