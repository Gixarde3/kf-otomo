package mcp

import (
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

// The scope is enforced in one place (scope.go). This table is the independent statement
// of what each tool is: a change to a tool's class has to be made here as well as there,
// so the policy cannot drift quietly. Every MCP tool must appear in it.
var wantClass = map[string]string{
	"agents-md": "read", "explain": "read", "schema": "read", "envs.list": "read", "auth.status": "read", "doctor": "read",
	"announcements.list": "read", "audit.query": "read", "config.draft.get": "read", "config.draft.validate": "read",
	"config.namespaces.diff": "read", "config.namespaces.get": "read", "config.namespaces.list": "read",
	"config.assets.list":   "read",
	"config.proposals.get": "read", "config.proposals.list": "read", "config.releases.compose": "read",
	"config.releases.history": "read", "config.releases.suggest": "read", "config.versions.list": "read",
	"experiments.list": "read", "experiments.results": "read",
	"gameservers.list": "read", "ops.maintenance.get": "read", "ops.status": "read", "ops.update-gate.get": "read",
	"patch.channels": "read", "patch.curation": "read", "patch.manifests": "read", "services.health": "read", "services.status": "read",
	"ai.status":          "read",
	"economy.hooks.list": "read", "economy.replay": "read",

	"announcements.add": "prepare", "announcements.remove": "prepare", "announcements.schedule": "prepare",
	"config.draft.patch": "prepare", "config.draft.set": "prepare", "config.versions.create": "prepare",
	"ai.localization.draft": "prepare",

	"config.proposals.create": "propose", "config.proposals.withdraw": "propose",

	"config.releases.publish": "publish", "config.releases.promote": "publish", "config.releases.rollback": "publish",
	"ops.maintenance.set": "publish", "ops.maintenance.clear": "publish", "ops.update-gate.set": "publish",

	"config.proposals.approve": "never", "config.proposals.reject": "never", "config.namespaces.archive": "never",
	"config.namespaces.unarchive": "never", "auth.tokens.list": "never", "auth.tokens.revoke": "never",
	"economy.ledger": "never", "economy.player": "never", "economy.purchases": "never", "economy.reconciliation": "never",
	"economy.hooks.runs": "never", "economy.hooks.switch": "never",
	"players.get": "never", "players.list": "never", "players.timeline": "never",
	"players.export": "never", "players.data-requests.list": "never", "players.data-requests.get": "never",
	"players.data-requests.cancel": "never", "players.data-requests.retry": "never",
}

// Tools whose effect is not bounded by a channel argument: they need live in scope.
var liveTools = map[string]bool{"ops.maintenance.set": true, "ops.maintenance.clear": true, "ops.update-gate.set": true}

func mcpTools() []*otomo.Command {
	var out []*otomo.Command
	for _, c := range otomo.Commands().All() {
		if !c.NoMCP {
			out = append(out, c)
		}
	}
	return out
}

// TestEveryToolIsClassified: a command added without a scope classification fails here
// (and is denied to service accounts at run time), so a new tool cannot slip past scopes.
func TestEveryToolIsClassified(t *testing.T) {
	for _, c := range mcpTools() {
		if _, ok := toolPolicies[c.Name]; !ok {
			t.Errorf("command %s has no entry in toolPolicies (scope.go)", c.Name)
		}
		if _, ok := wantClass[c.Name]; !ok {
			t.Errorf("command %s has no entry in the test's wantClass table", c.Name)
		}
	}
	for name := range wantClass {
		if _, ok := otomo.Commands().Get(name); !ok {
			t.Errorf("wantClass names %s, which is not a command", name)
		}
	}
	for name := range toolPolicies {
		if _, ok := otomo.Commands().Get(name); !ok {
			t.Errorf("toolPolicies names %s, which is not a command", name)
		}
	}
}

func classOf(p toolPolicy) string {
	return [...]string{"read", "prepare", "propose", "publish", "never"}[p.class]
}

func TestPolicyClassesMatchTheTable(t *testing.T) {
	for name, want := range wantClass {
		if got := classOf(toolPolicies[name]); got != want {
			t.Errorf("%s is %s in toolPolicies, the test says %s", name, got, want)
		}
	}
}

// argsFor builds a call for a tool that is in scope for the fixtures below: channel dev,
// namespace game.items, promote into staging.
func argsFor(c *otomo.Command) otomo.Args {
	in := otomo.Args{}
	for _, p := range c.Params {
		switch p.Name {
		case "channel":
			in["channel"] = "dev"
		case "namespace":
			in["namespace"] = "game.items"
		case "namespaces":
			in["namespaces"] = []any{"game.items"}
		case "to":
			if c.Name == "config.releases.promote" {
				in["to"] = "staging"
			}
		}
	}
	return in
}

// The whole matrix: every MCP tool against every kind of scope.
func TestScopeMatrixEveryTool(t *testing.T) {
	plain := &Scope{Channels: []string{"dev", "staging"}}
	proposeOnly := &Scope{Channels: []string{"dev", "staging"}, ProposeOnly: true}
	nsScoped := &Scope{Channels: []string{"dev", "staging"}, Namespaces: []string{"game.*", "announcements"}}
	toolList := &Scope{Channels: []string{"dev", "staging"}, Tools: []string{"config_draft_*", "config_proposals_create"}}

	for _, c := range mcpTools() {
		class := wantClass[c.Name]
		in := argsFor(c)

		// A credential that is not a service account (nil scope) is limited by role only.
		var none *Scope
		if !none.visible(c) || none.authorize(c, in) != nil {
			t.Errorf("%s: a non-service-account credential must not be limited by scope", c.Name)
		}

		// plain
		wantPlain := class != "never" && !liveTools[c.Name]
		if plain.visible(c) != wantPlain || (plain.authorize(c, in) == nil) != wantPlain {
			t.Errorf("%s (%s): plain scope visible=%v authorized=%v, want %v", c.Name, class, plain.visible(c), plain.authorize(c, in) == nil, wantPlain)
		}

		// propose-only: nothing that publishes directly, ever.
		wantPO := class != "never" && class != "publish"
		if proposeOnly.visible(c) != wantPO || (proposeOnly.authorize(c, in) == nil) != wantPO {
			t.Errorf("%s (%s): propose-only visible=%v authorized=%v, want %v", c.Name, class, proposeOnly.visible(c), proposeOnly.authorize(c, in) == nil, wantPO)
		}
		if class == "publish" {
			if d := proposeOnly.authorize(c, in); d == nil || d.Code != "refused_by_policy" {
				t.Errorf("%s: propose-only must refuse by policy, got %+v", c.Name, d)
			}
		}

		// tool allow-list: only what matches.
		wantTL := class != "never" && (strings.HasPrefix(c.ToolName(), "config_draft_") || c.ToolName() == "config_proposals_create")
		if toolList.visible(c) != wantTL || (toolList.authorize(c, in) == nil) != wantTL {
			t.Errorf("%s: tool-list visible=%v authorized=%v, want %v", c.Name, toolList.visible(c), toolList.authorize(c, in) == nil, wantTL)
		}

		// A channel outside the scope is refused for every tool that takes one, and a
		// namespace outside it for every tool that names one.
		if p := toolPolicies[c.Name]; p.class != classNever && p.chArg != "" {
			out := otomo.Args{}
			for k, v := range in {
				out[k] = v
			}
			out[p.chArg] = "live"
			if plain.authorize(c, out) == nil {
				t.Errorf("%s: channel live must be refused when the scope is dev and staging", c.Name)
			}
			out[p.chArg] = "dev"
			if plain.authorize(c, out) != nil && !liveTools[c.Name] {
				t.Errorf("%s: channel dev must be allowed", c.Name)
			}
		}
		if p := toolPolicies[c.Name]; p.class != classNever && (len(p.nsArgs) > 0 || p.fixedNS != "") {
			out := otomo.Args{}
			for k, v := range in {
				out[k] = v
			}
			for _, a := range p.nsArgs {
				if a == "namespaces" {
					out[a] = []any{"economy"}
				} else {
					out[a] = "economy"
				}
			}
			d := nsScoped.authorize(c, out)
			if p.fixedNS != "" {
				// announcements.* always touch "announcements", which is in scope.
				if d != nil && len(p.nsArgs) == 0 {
					t.Errorf("%s: touches only announcements, which is in scope: %+v", c.Name, d)
				}
			} else if d == nil {
				t.Errorf("%s: namespace economy must be refused when the scope is game.* and announcements", c.Name)
			}
		}
	}
}

func TestNamespaceScopedAccountMustNameNamespaces(t *testing.T) {
	sc := &Scope{Channels: []string{"dev"}, Namespaces: []string{"game.*"}}
	for _, name := range []string{"config.releases.publish", "config.proposals.create"} {
		c, _ := otomo.Commands().Get(name)
		if d := sc.authorize(c, otomo.Args{"channel": "dev"}); d == nil {
			t.Errorf("%s without namespaces would include every namespace with changes; must be refused", name)
		}
		if d := sc.authorize(c, otomo.Args{"channel": "dev", "namespaces": []any{"game.items"}}); d != nil {
			t.Errorf("%s with an in-scope namespace must pass: %+v", name, d)
		}
	}
	for _, name := range []string{"config.releases.promote", "config.releases.rollback"} {
		c, _ := otomo.Commands().Get(name)
		in := otomo.Args{"channel": "dev", "to": "staging"}
		if d := (&Scope{Channels: []string{"dev", "staging"}, Namespaces: []string{"game.*"}}).authorize(c, in); d == nil {
			t.Errorf("%s moves every namespace and must be refused to a namespace-limited account", name)
		}
	}
}

func TestUnclassifiedToolIsDenied(t *testing.T) {
	sc := &Scope{Channels: []string{"dev"}}
	c := &otomo.Command{Name: "brand.new.thing", MinRole: "viewer"}
	if sc.visible(c) || sc.authorize(c, otomo.Args{}) == nil {
		t.Error("a command without a classification must be invisible and denied to a service account")
	}
}

func TestToolPolicyNamesAreStable(t *testing.T) {
	var names []string
	for n := range toolPolicies {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) < 40 {
		t.Errorf("only %d classified tools; the table looks truncated", len(names))
	}
}

func TestScopeGlob(t *testing.T) {
	for _, c := range []struct {
		p, n string
		want bool
	}{{"config_*", "config_draft_get", true}, {"config_*", "ops_status", false}, {"*_get", "config_draft_get", true},
		{"a*b*c", "aXbYc", true}, {"abc", "abc", true}, {"abc", "abcd", false}} {
		if match(c.p, c.n) != c.want {
			t.Errorf("match(%q, %q)", c.p, c.n)
		}
	}
}

// A failed identity lookup must never turn a limited account into an unlimited one.
func TestScopeSurvivesAFailedIdentityLookup(t *testing.T) {
	s := &Server{}
	var w otomo.Whoami
	w.Token = &struct {
		ID             string                    `json:"id"`
		CLI            bool                      `json:"cli"`
		Agent          string                    `json:"agent"`
		Role           string                    `json:"role"`
		ExpiresAt      time.Time                 `json:"expires_at"`
		ServiceAccount *otomo.ServiceAccountInfo `json:"service_account,omitempty"`
	}{ServiceAccount: &otomo.ServiceAccountInfo{Label: "bot", Scopes: otomo.AccountScopes{Channels: []string{"dev"}, ProposeOnly: true}}}
	s.whoami = &w
	if sc := s.scope(); sc == nil || !sc.ProposeOnly {
		t.Fatalf("scope = %+v", sc)
	}
	s.whoami = nil // admin-auth was unreachable at the next check
	sc := s.scope()
	if sc == nil || !sc.ProposeOnly {
		t.Fatalf("the scope vanished with the identity: %+v", sc)
	}
	c, _ := otomo.Commands().Get("config.releases.publish")
	if sc.authorize(c, otomo.Args{"channel": "dev"}) == nil {
		t.Error("publish must stay refused")
	}
}

func TestLiveAffectingToolsNeedLiveAndNoNamespaceLimit(t *testing.T) {
	for name := range liveTools {
		c, _ := otomo.Commands().Get(name)
		in := otomo.Args{"channel": "live"}
		if (&Scope{Channels: []string{"dev", "staging"}}).authorize(c, in) == nil {
			t.Errorf("%s must be refused without live in the channels", name)
		}
		if (&Scope{Channels: []string{"live"}, Namespaces: []string{"game.*"}}).authorize(c, in) == nil {
			t.Errorf("%s must be refused to a namespace-limited account", name)
		}
		if d := (&Scope{Channels: []string{"live"}}).authorize(c, in); d != nil {
			t.Errorf("%s with live and no limits must pass: %+v", name, d)
		}
	}
}

// TestHookBindingsArePropose: a service account drafts and proposes economy.hooks but never
// publishes it directly, and the replay's per-record detail (which names players) is refused.
func TestHookBindingsArePropose(t *testing.T) {
	plain := &Scope{Channels: []string{"dev", "staging"}}
	reg := otomo.Commands()
	publish, _ := reg.Get("config.releases.publish")
	propose, _ := reg.Get("config.proposals.create")
	replay, _ := reg.Get("economy.replay")
	in := otomo.Args{"channel": "dev", "namespaces": []any{"economy.rules", "economy.hooks"}}
	if d := plain.authorize(publish, in); d == nil || d.Code != "refused_by_policy" || !strings.Contains(d.Message, "economy.hooks") {
		t.Errorf("publish of economy.hooks: %+v", d)
	}
	if d := plain.authorize(publish, otomo.Args{"channel": "dev", "namespaces": []any{"economy.rules"}}); d != nil {
		t.Errorf("publish of economy.rules: %+v", d)
	}
	if d := plain.authorize(propose, in); d != nil {
		t.Errorf("proposal of economy.hooks: %+v", d)
	}
	if d := plain.authorize(replay, otomo.Args{"namespaces": []any{"economy.tasks"}, "detail": true}); d == nil {
		t.Error("replay detail was allowed to a service account")
	}
	if d := plain.authorize(replay, otomo.Args{"namespaces": []any{"economy.tasks"}}); d != nil {
		t.Errorf("replay summary: %+v", d)
	}
}
