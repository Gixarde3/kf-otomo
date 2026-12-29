package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/cli/internal/fake"
	"github.com/otomo-live/otomo/services/cli/internal/mcp"
	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

// A conformance-style harness: the server runs ServeStdio over pipes and the test
// speaks newline-delimited JSON-RPC to it, exactly as a client would.

type client struct {
	t     *testing.T
	in    *io.PipeWriter
	out   *bufio.Reader
	notes []map[string]any
	done  chan struct{}
}

func start(t *testing.T, srv *fake.Server, role, kind string, allowWrites bool) (*client, *mcp.Server) {
	t.Helper()
	t.Setenv("OTOMO_CONFIG_DIR", t.TempDir())
	env := otomo.Environment{Name: "stage1", BaseURL: srv.URL, Kind: kind, Explicit: true}
	var cl *otomo.Client
	if role != "" {
		tok := srv.Token(fake.Identity{ID: "u-" + role, Name: "Ada", Role: role, CLI: true, Agent: "claude"}, time.Now().Add(time.Hour))
		otomo.RegisterSecret(tok)
		cl = otomo.NewClient(env, otomo.TokenSource{Token: tok, From: "OTOMO_TOKEN"})
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := mcp.New(ctx, mcp.Options{Env: env, Client: cl, AllowWrites: allowWrites})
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
	return c, s
}

func (c *client) sendRaw(line string) {
	c.t.Helper()
	if _, err := io.WriteString(c.in, line+"\n"); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) send(v any) {
	raw, _ := json.Marshal(v)
	c.sendRaw(string(raw))
}

// next reads one message, failing after a timeout.
func (c *client) next() map[string]any {
	c.t.Helper()
	type res struct {
		line string
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		l, err := c.out.ReadString('\n')
		ch <- res{l, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			c.t.Fatalf("read: %v", r.err)
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(r.line), &m); err != nil {
			c.t.Fatalf("server wrote non-JSON %q", r.line)
		}
		return m
	case <-time.After(10 * time.Second):
		c.t.Fatal("no message from the server")
	}
	return nil
}

// call sends a request and returns its response, keeping notifications.
func (c *client) call(id any, method string, params any) map[string]any {
	c.t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	c.send(msg)
	for {
		m := c.next()
		if _, isNote := m["method"]; isNote {
			c.notes = append(c.notes, m)
			continue
		}
		if fmt.Sprint(m["id"]) == fmt.Sprint(id) {
			return m
		}
		c.t.Fatalf("unexpected message %v", m)
	}
}

func (c *client) initialize() {
	c.t.Helper()
	r := c.call(0, "initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "test", "version": "1"}})
	res := r["result"].(map[string]any)
	if res["protocolVersion"] != "2025-11-25" || res["serverInfo"].(map[string]any)["name"] != "otomo" {
		c.t.Fatalf("initialize: %v", r)
	}
	c.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
}

func toolNames(r map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, t := range r["result"].(map[string]any)["tools"].([]any) {
		m := t.(map[string]any)
		out[m["name"].(string)] = m
	}
	return out
}

func callTool(c *client, id any, name string, args map[string]any) (map[string]any, map[string]any) {
	r := c.call(id, "tools/call", map[string]any{"name": name, "arguments": args})
	res, ok := r["result"].(map[string]any)
	if !ok {
		c.t.Fatalf("tools/call %s: %v", name, r)
	}
	sc, _ := res["structuredContent"].(map[string]any)
	return res, sc
}

func TestLegacyHandshakeAndRoleFilteredTools(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	for _, tc := range []struct {
		role        string
		writes      bool
		must, never []string
	}{
		{"viewer", true, []string{"config_namespaces_list", "auth_status", "explain", "auth_tokens_revoke"}, []string{"config_draft_patch", "config_releases_publish", "ops_maintenance_set", "config_releases_rollback"}},
		{"live_ops", false, []string{"config_releases_history"}, []string{"config_draft_patch", "ops_maintenance_set"}},
		{"live_ops", true, []string{"config_draft_patch", "ops_maintenance_set", "config_releases_publish", "config_proposals_create"}, []string{"config_releases_rollback", "config_proposals_approve", "config_namespaces_archive"}},
		{"admin", true, []string{"config_releases_rollback", "config_proposals_approve", "config_releases_publish"}, nil},
		{"", true, []string{"explain", "schema", "auth_status"}, []string{"config_namespaces_list"}},
	} {
		c, _ := start(t, srv, tc.role, "staging", tc.writes)
		c.initialize()
		tools := toolNames(c.call(1, "tools/list", nil))
		for _, n := range tc.must {
			if _, ok := tools[n]; !ok {
				t.Errorf("%s writes=%v: missing %s", tc.role, tc.writes, n)
			}
		}
		for _, n := range tc.never {
			if _, ok := tools[n]; ok {
				t.Errorf("%s writes=%v: must not offer %s", tc.role, tc.writes, n)
			}
		}
		for name := range tools {
			if strings.Contains(name, "login") {
				t.Errorf("a login tool is offered: %s", name)
			}
		}
		if tc.role == "admin" {
			ann := tools["config_releases_rollback"]["annotations"].(map[string]any)
			if ann["readOnlyHint"] != false || ann["destructiveHint"] != true || ann["openWorldHint"] != false {
				t.Errorf("rollback annotations %v", ann)
			}
			ro := tools["config_namespaces_list"]["annotations"].(map[string]any)
			if ro["readOnlyHint"] != true || ro["destructiveHint"] != false {
				t.Errorf("read annotations %v", ro)
			}
			props := tools["config_releases_rollback"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
			if _, ok := props["confirm"]; !ok {
				t.Error("a destructive tool must take confirm")
			}
		}
	}
}

func TestReadToolAndGatedWriteTool(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _ := start(t, srv, "live_ops", "production", true)
	c.initialize()

	res, sc := callTool(c, 1, "config_namespaces_list", map[string]any{})
	if res["isError"] != false || sc["ok"] != true || sc["env"].(map[string]any)["name"] != "stage1" {
		t.Fatalf("read tool: %v", res)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "economy") {
		t.Errorf("text content %q", text)
	}

	args := map[string]any{"namespace": "economy", "set": []any{"/prices/gold=150"}}
	res, sc = callTool(c, 2, "config_draft_patch", args)
	if res["isError"] != true || sc["error"].(map[string]any)["code"] != "confirmation_required" {
		t.Fatalf("production write without confirm: %v", sc)
	}
	args["confirm"] = "production"
	res, sc = callTool(c, 3, "config_draft_patch", args)
	if res["isError"] != true || sc["error"].(map[string]any)["code"] != "confirmation_required" {
		t.Fatalf("wrong confirm echo: %v", sc)
	}
	if len(srv.Writes()) != 0 {
		t.Fatal("an unconfirmed write reached the server")
	}
	args["confirm"] = "stage1"
	args["dry_run"] = true
	res, sc = callTool(c, 4, "config_draft_patch", args)
	if res["isError"] != false || sc["dry_run"] != true || len(srv.Writes()) != 0 {
		t.Fatalf("dry run: %v", sc)
	}
	delete(args, "dry_run")
	res, sc = callTool(c, 5, "config_draft_patch", args)
	if res["isError"] != false || len(srv.Writes()) != 1 {
		t.Fatalf("confirmed write: %v", sc)
	}

	// Above the role: the tool is not offered and calling it anyway is a tool error.
	res, sc = callTool(c, 6, "config_releases_rollback", map[string]any{"channel": "live", "confirm": "stage1"})
	if res["isError"] != true || sc["error"].(map[string]any)["code"] != "forbidden" {
		t.Fatalf("rollback as live_ops: %v", sc)
	}
}

func TestWritesDisabledByDefault(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _ := start(t, srv, "admin", "staging", false)
	c.initialize()
	res, sc := callTool(c, 1, "config_draft_patch", map[string]any{"namespace": "economy", "set": []any{"/x=1"}})
	if res["isError"] != true || sc["error"].(map[string]any)["code"] != "refused_by_policy" {
		t.Fatalf("write in a read-only server: %v", sc)
	}
}

func TestServer403IsAClearToolError(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _ := start(t, srv, "live_ops", "staging", true)
	c.initialize()
	srv.Override["PATCH /api/admin/config/namespaces/economy/draft"] = [2]string{"403", "insufficient_role"}
	res, sc := callTool(c, 1, "config_draft_patch", map[string]any{"namespace": "economy", "set": []any{"/x=1"}})
	e := sc["error"].(map[string]any)
	if res["isError"] != true || e["code"] != "forbidden" || e["hint"] == "" {
		t.Fatalf("403: %v", sc)
	}
}

func TestProgressAndCancellation(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	srv.Status["applied"] = false
	srv.Status["applied_reason"] = "enforcers_behind"
	c, _ := start(t, srv, "viewer", "staging", false)
	c.initialize()
	c.send(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": map[string]any{
		"name": "ops_status", "arguments": map[string]any{"wait": true, "timeout_seconds": 60},
		"_meta": map[string]any{"progressToken": "p-1"}}})
	note := c.next()
	if note["method"] != "notifications/progress" || note["params"].(map[string]any)["progressToken"] != "p-1" {
		t.Fatalf("expected a progress notification, got %v", note)
	}
	c.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 7, "reason": "user"}})
	// The cancelled call sends no response; the next request is answered normally.
	r := c.call(8, "ping", nil)
	if _, ok := r["result"]; !ok {
		t.Fatalf("ping after cancel: %v", r)
	}
	for _, n := range c.notes {
		if n["method"] != "notifications/progress" {
			t.Errorf("unexpected message after cancel: %v", n)
		}
	}
}

func TestMalformedOversizedAndBatch(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _ := start(t, srv, "viewer", "staging", false)
	c.sendRaw("{not json")
	if m := c.next(); m["error"].(map[string]any)["code"] != float64(-32700) || m["id"] != nil {
		t.Errorf("parse error: %v", m)
	}
	c.sendRaw(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"explain","arguments":{"code":"` + strings.Repeat("x", mcp.MaxMessage) + `"}}}`)
	if m := c.next(); m["error"].(map[string]any)["code"] != float64(-32600) {
		t.Errorf("oversized: %v", m)
	}
	c.sendRaw(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`)
	if m := c.next(); m["error"].(map[string]any)["code"] != float64(-32600) {
		t.Errorf("batch: %v", m)
	}
	if m := c.call(2, "tools/list", nil); m["error"].(map[string]any)["code"] != float64(-32600) {
		t.Errorf("tools/list before initialize and without _meta must be refused: %v", m)
	}
	c.initialize()
	if m := c.call(3, "nope/nope", nil); m["error"].(map[string]any)["code"] != float64(-32601) {
		t.Errorf("unknown method: %v", m)
	}
	if m := c.call(4, "tools/call", map[string]any{"name": "no_such_tool", "arguments": map[string]any{}}); m["error"].(map[string]any)["code"] != float64(-32602) {
		t.Errorf("unknown tool: %v", m)
	}
	res, sc := callTool(c, 5, "config_namespaces_list", map[string]any{"bogus": 1})
	if res["isError"] != true || sc["error"].(map[string]any)["code"] != "usage" {
		t.Errorf("unknown argument: %v", sc)
	}
}

func TestModernStatelessRequests(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _ := start(t, srv, "viewer", "staging", false)
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	d := c.call(1, "server/discover", map[string]any{"_meta": meta})["result"].(map[string]any)
	if d["resultType"] != "complete" || d["supportedVersions"].([]any)[0] != "2026-07-28" {
		t.Fatalf("discover: %v", d)
	}
	r := c.call(2, "tools/list", map[string]any{"_meta": meta})["result"].(map[string]any)
	if r["resultType"] != "complete" || r["ttlMs"] == nil || r["cacheScope"] != "private" || len(r["tools"].([]any)) == 0 {
		t.Fatalf("modern tools/list: %v", r)
	}
	logMeta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/logLevel": "info"}
	res := c.call(3, "tools/call", map[string]any{"name": "explain", "arguments": map[string]any{"code": "forbidden"}, "_meta": logMeta})["result"].(map[string]any)
	if res["isError"] != false || res["resultType"] != "complete" {
		t.Fatalf("modern call: %v", res)
	}
	if len(c.notes) == 0 || c.notes[0]["method"] != "notifications/message" {
		t.Errorf("a request with a logLevel gets log messages: %v", c.notes)
	}
	bad := c.call(4, "tools/list", map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": "1900-01-01"}})
	if e := bad["error"].(map[string]any); e["code"] != float64(-32022) || e["data"].(map[string]any)["requested"] != "1900-01-01" {
		t.Errorf("unsupported version: %v", bad)
	}
}

func TestResourcesAndPrompts(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	c, _ := start(t, srv, "viewer", "production", false)
	c.initialize()
	list := c.call(1, "resources/list", nil)["result"].(map[string]any)["resources"].([]any)
	uris := map[string]bool{}
	for _, r := range list {
		uris[r.(map[string]any)["uri"].(string)] = true
	}
	for _, u := range []string{"otomo://environment", "otomo://docs/agents", "otomo://docs/cli", "otomo://env/stage1/audit/recent", "otomo://env/stage1/releases/live"} {
		if !uris[u] {
			t.Errorf("missing resource %s", u)
		}
		r := c.call(u, "resources/read", map[string]any{"uri": u})
		if _, ok := r["result"]; !ok {
			t.Errorf("read %s: %v", u, r)
		} else if txt := r["result"].(map[string]any)["contents"].([]any)[0].(map[string]any)["text"].(string); strings.Contains(txt, "eyJ") {
			t.Errorf("resource %s leaks a token", u)
		}
	}
	if r := c.call(9, "resources/read", map[string]any{"uri": "otomo://env/other/audit/recent"}); r["error"] == nil {
		t.Error("another environment's resource must not be readable")
	}
	prompts := c.call(10, "prompts/list", nil)["result"].(map[string]any)["prompts"].([]any)
	if len(prompts) != 7 {
		t.Fatalf("prompts %v", prompts)
	}
	for _, p := range []struct {
		name string
		args map[string]string
	}{
		{"ship-a-release", map[string]string{"channel": "live"}},
		{"maintenance-window", map[string]string{"mode": "hard"}},
		{"post-announcement", map[string]string{}},
		{"rollback-last-release", map[string]string{"channel": "live"}},
		{"weekly-liveops-review", map[string]string{}},
		{"plan-an-event", map[string]string{"goal": "bring lapsed players back"}},
		{"investigate-crash-spike", map[string]string{}},
	} {
		r := c.call(p.name, "prompts/get", map[string]any{"name": p.name, "arguments": p.args})
		msgs := r["result"].(map[string]any)["messages"].([]any)
		text := msgs[0].(map[string]any)["content"].(map[string]any)["text"].(string)
		if !strings.Contains(text, "PRODUCTION") || !strings.Contains(text, "dry_run=true") || !strings.Contains(text, "Never ask for a password") {
			t.Errorf("%s lacks the safety rules: %s", p.name, text)
		}
	}
	if r := c.call(11, "prompts/get", map[string]any{"name": "ship-a-release", "arguments": map[string]any{}}); r["error"] == nil {
		t.Error("a missing required prompt argument must be refused")
	}
}

func TestHTTPTransportRequiresKeyAndLoopbackOrigin(t *testing.T) {
	srv := fake.New()
	defer srv.Close()
	t.Setenv("OTOMO_CONFIG_DIR", t.TempDir())
	env := otomo.Environment{Name: "stage1", BaseURL: srv.URL, Kind: "staging", Explicit: true}
	tok := srv.Token(fake.Identity{ID: "u", Role: "viewer", CLI: true, Agent: "a"}, time.Now().Add(time.Hour))
	s := mcp.New(context.Background(), mcp.Options{Env: env, Client: otomo.NewClient(env, otomo.TokenSource{Token: tok})})
	h := httptest.NewServer(s.HTTPHandler("k-0123456789abcdef"))
	defer h.Close()
	post := func(key, origin, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, h.URL+"/mcp", strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`
	if st, _ := post("", "", list); st != 401 {
		t.Errorf("no key: %d", st)
	}
	if st, _ := post("k-0123456789abcdef", "https://evil.example", list); st != 403 {
		t.Errorf("foreign origin: %d", st)
	}
	st, body := post("k-0123456789abcdef", "http://localhost:3000", list)
	if st != 200 || !strings.Contains(body, "config_namespaces_list") || strings.Contains(body, tok) {
		t.Errorf("tools/list over HTTP: %d %s", st, body)
	}
}
