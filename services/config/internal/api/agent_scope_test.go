package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/config/internal/auth"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// agentCall serves a route with a service-account token. The handlers under test refuse
// before they touch the store, so a zero Handlers is enough.
func agentCall(t *testing.T, method, route, target, body string, scope *auth.AgentScope, role string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.SetPathValue("id", "1")
	req.SetPathValue("ch", target[strings.LastIndex(target[:strings.LastIndex(target, "/")], "/")+1:strings.LastIndex(target, "/")])
	c := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: "owner-1"}, Roles: []string{role},
		Name: "Ada (agent: bot)", CLI: true, Agent: "bot", SA: "sa-1", Scp: scope}
	req = req.WithContext(auth.WithClaims(req.Context(), c))
	w := httptest.NewRecorder()
	(&Handlers{}).For(Route{Method: method, Path: route}).ServeHTTP(w, req)
	return w
}

func TestProposeOnlyAccountNeverPublishesDirectly(t *testing.T) {
	scope := &auth.AgentScope{Channels: []string{"dev", "staging", "live"}, ProposeOnly: true}
	// Even holding the admin role and live in its channel list, every direct change is
	// refused with propose_only: publish (incl. the live literal route), promote,
	// rollback and the gate-only republish.
	routes := []struct{ method, route, target string }{
		{"POST", "/api/admin/config/channels/{ch}/releases", "/api/admin/config/channels/dev/releases"},
		{"POST", "/api/admin/config/channels/live/releases", "/api/admin/config/channels/live/releases"},
		{"POST", "/api/admin/config/channels/{ch}/promote", "/api/admin/config/channels/staging/promote"},
		{"POST", "/api/admin/config/channels/{ch}/rollback", "/api/admin/config/channels/live/rollback"},
		{"POST", "/api/admin/config/channels/{ch}/client_update", "/api/admin/config/channels/dev/client_update"},
	}
	for _, rt := range routes {
		w := agentCall(t, rt.method, rt.route, rt.target, `{}`, scope, "admin")
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"propose_only"`) {
			t.Errorf("%s %s = %d %s, want 403 propose_only", rt.method, rt.target, w.Code, w.Body.String())
		}
	}
}

func TestAccountOutsideItsChannelsIsRefused(t *testing.T) {
	scope := &auth.AgentScope{Channels: []string{"dev"}}
	w := agentCall(t, "POST", "/api/admin/config/channels/{ch}/releases", "/api/admin/config/channels/staging/releases", `{}`, scope, "live_ops")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "scope_denied") {
		t.Errorf("staging publish by a dev-only account = %d %s", w.Code, w.Body.String())
	}
	// A token with no scp claim fails closed.
	w = agentCall(t, "POST", "/api/admin/config/channels/{ch}/releases", "/api/admin/config/channels/dev/releases", `{}`, nil, "live_ops")
	if w.Code != http.StatusForbidden {
		t.Errorf("service-account token with no scope = %d, want 403", w.Code)
	}
}

func TestNamespaceLimitedAccountCannotMoveWholeChannels(t *testing.T) {
	scope := &auth.AgentScope{Channels: []string{"dev"}, Namespaces: []string{"game.*"}}
	for _, target := range []string{"/api/admin/config/channels/dev/rollback", "/api/admin/config/channels/dev/promote"} {
		route := strings.Replace(target, "/dev/", "/{ch}/", 1)
		w := agentCall(t, "POST", route, target, `{}`, scope, "admin")
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "scope_denied") {
			t.Errorf("%s = %d %s, want 403 scope_denied", target, w.Code, w.Body.String())
		}
	}
}

func TestServiceAccountCannotDecideProposals(t *testing.T) {
	scope := &auth.AgentScope{Channels: []string{"dev", "staging", "live"}}
	for _, action := range []string{"approve", "reject"} {
		w := agentCall(t, "POST", "/api/admin/config/proposals/{id}/"+action, "/api/admin/config/proposals/1/"+action, `{"reason":"x"}`, scope, "admin")
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "agent_cannot_decide") {
			t.Errorf("%s by an admin service account = %d %s", action, w.Code, w.Body.String())
		}
	}
}

func TestScopeDenial(t *testing.T) {
	staff := &auth.Claims{Roles: []string{"admin"}}
	if got := staff.ScopeDenial("live", "anything"); got != "" {
		t.Errorf("a staff token is never scope-denied, got %q", got)
	}
	agent := &auth.Claims{CLI: true, Roles: []string{"live_ops"}}
	if got := agent.ScopeDenial("live"); got != "" {
		t.Errorf("a plain agent token is limited by role only, got %q", got)
	}
	sa := &auth.Claims{SA: "x", Scp: &auth.AgentScope{Channels: []string{"dev"}, Namespaces: []string{"game.*", "announcements"}}}
	cases := []struct {
		ch   string
		ns   []string
		deny bool
	}{
		{"dev", nil, false},
		{"dev", []string{"game.items"}, false},
		{"dev", []string{"announcements"}, false},
		{"dev", []string{"economy"}, true},
		{"dev", []string{"game.items", "economy"}, true},
		{"live", nil, true},
		{"staging", []string{"game.items"}, true},
	}
	for _, c := range cases {
		if got := sa.ScopeDenial(c.ch, c.ns...) != ""; got != c.deny {
			t.Errorf("ScopeDenial(%s, %v) denied=%v, want %v", c.ch, c.ns, got, c.deny)
		}
	}
}

// Handler-level, with real request bodies: a namespace-limited account cannot propose a
// promote or a rollback, which move every namespace in the channel.
func TestNamespaceLimitedAccountCannotProposeChannelWideKinds(t *testing.T) {
	scope := &auth.AgentScope{Channels: []string{"dev", "staging"}, Namespaces: []string{"game.*"}}
	for _, body := range []string{
		`{"kind":"promote","channel":"staging","payload":{"base_release_id":1,"message":"x"}}`,
		`{"kind":"rollback","channel":"dev","payload":{"release_id":1,"base_release_id":2}}`,
	} {
		w := agentCall(t, "POST", "/api/admin/config/proposals", "/api/admin/config/proposals", body, scope, "live_ops")
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "scope_denied") {
			t.Errorf("%s = %d %s, want 403 scope_denied", body, w.Code, w.Body.String())
		}
	}
	// An unrestricted account reaches the next stage (no store here, so a server error,
	// but not the scope refusal).
	open := &auth.AgentScope{Channels: []string{"dev", "staging"}}
	w := agentCall(t, "POST", "/api/admin/config/proposals", "/api/admin/config/proposals",
		`{"kind":"rollback","channel":"dev","payload":{"release_id":1,"base_release_id":2}}`, open, "live_ops")
	if strings.Contains(w.Body.String(), "scope_denied") {
		t.Errorf("an unrestricted account was scope-denied: %s", w.Body.String())
	}
}

func TestReleaseOfANamespaceLimitedAccountCannotMoveThingsOutsideItsNamespaces(t *testing.T) {
	limited := &auth.Claims{SA: "sa", Scp: &auth.AgentScope{Channels: []string{"dev"}, Namespaces: []string{"game.*"}}}
	head := &store.HeadGate{MinClientVersion: "1.4.0", AssetSHA256: []string{"aa", "bb"}}
	same := store.PublishRequest{MinClientVersion: "1.4.0", AssetSHA256: []string{"bb", "aa"}}
	cases := []struct {
		name string
		pr   store.PublishRequest
		head *store.HeadGate
		deny bool
	}{
		{"unchanged packs and version", same, head, false},
		{"a pack added", store.PublishRequest{MinClientVersion: "1.4.0", AssetSHA256: []string{"aa", "bb", "cc"}}, head, true},
		{"a pack removed", store.PublishRequest{MinClientVersion: "1.4.0", AssetSHA256: []string{"aa"}}, head, true},
		{"a different minimum client version", store.PublishRequest{MinClientVersion: "9.9.9", AssetSHA256: []string{"aa", "bb"}}, head, true},
		{"an update gate", store.PublishRequest{MinClientVersion: "1.4.0", AssetSHA256: []string{"aa", "bb"}, ClientUpdate: []byte(`{"min_version":{"default":"9.0.0"}}`)}, head, true},
		{"a null gate is no gate", store.PublishRequest{MinClientVersion: "1.4.0", AssetSHA256: []string{"aa", "bb"}, ClientUpdate: []byte(`null`)}, head, false},
		{"head unreadable", same, nil, true},
	}
	for _, c := range cases {
		if got := releaseDenial(limited, c.pr, c.head) != ""; got != c.deny {
			t.Errorf("%s: denied=%v, want %v", c.name, got, c.deny)
		}
	}
	unlimited := &auth.Claims{SA: "sa", Scp: &auth.AgentScope{Channels: []string{"dev"}}}
	if releaseDenial(unlimited, store.PublishRequest{MinClientVersion: "9.9.9"}, head) != "" {
		t.Error("an account with no namespace limit is not held to the head's packs and version")
	}
}

func TestOneServiceAccountCannotWithdrawAnothersProposals(t *testing.T) {
	mine := store.Proposal{AuthorKind: "service_account", AuthorSA: "sa-1"}
	cases := []struct {
		name string
		p    store.Proposal
		want bool
	}{
		{"its own", mine, true},
		{"another account's", store.Proposal{AuthorKind: "service_account", AuthorSA: "sa-2"}, false},
		{"the owner's own, written by hand", store.Proposal{AuthorKind: "staff"}, false},
		{"an agent proposal from before author_sa existed", store.Proposal{AuthorKind: "service_account"}, false},
	}
	for _, c := range cases {
		if got := agentMayWithdraw(&auth.Claims{SA: "sa-1"}, c.p); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// The MCP annotations are client-asserted, so the API names them as claims.
func TestAuditAnnotationsAreNamedAsClaims(t *testing.T) {
	raw, _ := json.Marshal(auditEntryItem{ActorKind: "service_account", Tool: "t", MCPRequestID: "1", DryRun: true})
	for _, want := range []string{`"claimed_tool":"t"`, `"claimed_mcp_request_id":"1"`, `"claimed_dry_run":true`, `"actor_kind":"service_account"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s lacks %s", raw, want)
		}
	}
	if strings.Contains(string(raw), `"tool"`) || strings.Contains(string(raw), `"dry_run"`) {
		t.Errorf("an unqualified annotation field remains: %s", raw)
	}
}

// TestServiceAccountProposesHookBindings: economy.hooks is a script namespace a service account may
// draft and propose but never publish directly, whatever its scope; a person may.
func TestServiceAccountProposesHookBindings(t *testing.T) {
	call := func(c *auth.Claims, ns ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/admin/config/channels/dev/releases", nil)
		if c != nil {
			req = req.WithContext(auth.WithClaims(req.Context(), c))
		}
		var versions []store.PublishVersion
		for _, n := range ns {
			versions = append(versions, store.PublishVersion{Namespace: n, Version: 1})
		}
		w := httptest.NewRecorder()
		if ok := (&Handlers{}).agentNamespaces(w, req, versions); ok != (w.Code == http.StatusOK) {
			t.Fatalf("agentNamespaces answered %v with status %d", ok, w.Code)
		}
		return w
	}
	agent := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: "owner-1"}, Roles: []string{"admin"},
		CLI: true, Agent: "bot", SA: "sa-1", Scp: &auth.AgentScope{Channels: []string{"dev", "staging", "live"}}}
	if w := call(agent, "economy.rules", "economy.hooks"); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"propose_only"`) {
		t.Errorf("agent publish of economy.hooks = %d %s", w.Code, w.Body)
	}
	if w := call(agent, "economy.rules"); w.Code != http.StatusOK {
		t.Errorf("agent publish of economy.rules = %d %s", w.Code, w.Body)
	}
	person := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: "staff-1"}, Roles: []string{"admin"}}
	if w := call(person, "economy.hooks"); w.Code != http.StatusOK {
		t.Errorf("person publish of economy.hooks = %d %s", w.Code, w.Body)
	}
}
