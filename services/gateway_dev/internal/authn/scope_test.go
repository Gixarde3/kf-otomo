package authn

import (
	"net/http"
	"testing"
)

// The scope table, row by row. A route an agent should never reach is as important a
// row as one it should.
func TestScopeDenialTable(t *testing.T) {
	dev := &Scope{Ch: []string{"dev", "staging"}}
	devPO := &Scope{Ch: []string{"dev", "staging"}, Po: true}
	nsScoped := &Scope{Ch: []string{"dev"}, Ns: []string{"game.*", "announcements"}}
	withLive := &Scope{Ch: []string{"dev", "staging", "live"}}

	const (
		GET  = http.MethodGet
		POST = http.MethodPost
		PUT  = http.MethodPut
		PAT  = http.MethodPatch
		DEL  = http.MethodDelete
	)
	cases := []struct {
		name   string
		sc     *Scope
		method string
		path   string
		allow  bool
	}{
		{"read namespaces", dev, GET, "/api/admin/config/namespaces", true},
		{"read the AI status", dev, GET, "/api/admin/ai/status", true},
		{"request a localization draft", devPO, POST, "/api/admin/ai/localization/drafts", true},
		{"read the AI usage record", dev, GET, "/api/admin/ai/usage", false},
		{"pull the AI kill switch", withLive, POST, "/api/admin/ai/kill", false},
		{"release the AI kill switch", withLive, POST, "/api/admin/ai/resume", false},
		{"read a draft", dev, GET, "/api/admin/config/namespaces/announcements/draft", true},
		{"save a draft", dev, PUT, "/api/admin/config/namespaces/announcements/draft", true},
		{"patch a draft", dev, PAT, "/api/admin/config/namespaces/announcements/draft", true},
		{"validate a draft", dev, POST, "/api/admin/config/namespaces/announcements/draft/validate", true},
		{"freeze a version", dev, POST, "/api/admin/config/namespaces/announcements/versions", true},
		{"replace a schema", dev, PUT, "/api/admin/config/namespaces/announcements/schema", false},
		{"patch a schema", dev, PAT, "/api/admin/config/namespaces/announcements/schema", false},
		{"create a namespace", dev, POST, "/api/admin/config/namespaces", false},
		{"archive", dev, POST, "/api/admin/config/namespaces/announcements/archive", false},
		{"unarchive", dev, POST, "/api/admin/config/namespaces/announcements/unarchive", false},
		{"upload a pack", dev, POST, "/api/admin/config/packs", false},
		{"read packs", dev, GET, "/api/admin/config/packs", true},
		{"upload an asset", dev, POST, "/api/admin/config/assets", false},
		{"read assets", dev, GET, "/api/admin/config/assets", true},

		{"publish to dev", dev, POST, "/api/admin/config/channels/dev/releases", true},
		{"publish to staging", dev, POST, "/api/admin/config/channels/staging/releases", true},
		{"publish to live (not in scope)", dev, POST, "/api/admin/config/channels/live/releases", false},
		{"publish to live (in scope)", withLive, POST, "/api/admin/config/channels/live/releases", true},
		{"promote to live (not in scope)", dev, POST, "/api/admin/config/channels/live/promote", false},
		{"rollback live (not in scope)", dev, POST, "/api/admin/config/channels/live/rollback", false},
		{"read live releases (not in scope)", dev, GET, "/api/admin/config/channels/live/releases", false},
		{"read dev releases", dev, GET, "/api/admin/config/channels/dev/releases", true},
		{"promote with namespace scope", nsScoped, POST, "/api/admin/config/channels/dev/promote", false},
		{"rollback with namespace scope", nsScoped, POST, "/api/admin/config/channels/dev/rollback", false},
		{"publish with namespace scope", nsScoped, POST, "/api/admin/config/channels/dev/releases", true},
		{"gate republish", dev, POST, "/api/admin/config/channels/dev/client_update", true},
		{"gate preview", devPO, POST, "/api/admin/config/channels/dev/client_update/preview", true},

		{"propose-only: publish", devPO, POST, "/api/admin/config/channels/dev/releases", false},
		{"propose-only: promote", devPO, POST, "/api/admin/config/channels/staging/promote", false},
		{"propose-only: rollback", devPO, POST, "/api/admin/config/channels/dev/rollback", false},
		{"propose-only: gate republish", devPO, POST, "/api/admin/config/channels/dev/client_update", false},
		{"propose-only: maintenance", devPO, PUT, "/api/admin/ops/maintenance", false},
		{"propose-only: update gate", devPO, PUT, "/api/admin/ops/update-gate", false},
		{"propose-only: propose", devPO, POST, "/api/admin/config/proposals", true},
		{"propose-only: draft save", devPO, PUT, "/api/admin/config/namespaces/announcements/draft", true},
		{"propose-only: read", devPO, GET, "/api/admin/config/channels/dev/releases", true},

		{"create a proposal", dev, POST, "/api/admin/config/proposals", true},
		{"withdraw a proposal", dev, POST, "/api/admin/config/proposals/7/withdraw", true},
		{"approve a proposal", withLive, POST, "/api/admin/config/proposals/7/approve", false},
		{"reject a proposal", withLive, POST, "/api/admin/config/proposals/7/reject", false},
		{"read proposals", dev, GET, "/api/admin/config/proposals", true},

		{"namespace scope: in", nsScoped, PUT, "/api/admin/config/namespaces/game.items/draft", true},
		{"namespace scope: exact", nsScoped, PUT, "/api/admin/config/namespaces/announcements/draft", true},
		{"namespace scope: out", nsScoped, PUT, "/api/admin/config/namespaces/economy/draft", false},
		{"namespace scope: read out", nsScoped, GET, "/api/admin/config/namespaces/economy/draft", false},
		{"namespace scope: prefix is not a glob", nsScoped, PUT, "/api/admin/config/namespaces/game/draft", false},

		{"maintenance without live", dev, PUT, "/api/admin/ops/maintenance", false},
		{"update gate without live", dev, PUT, "/api/admin/ops/update-gate", false},
		{"maintenance with live", withLive, PUT, "/api/admin/ops/maintenance", true},
		{"update gate with live", withLive, PUT, "/api/admin/ops/update-gate", true},
		{"maintenance with live but namespace-limited", &Scope{Ch: []string{"live"}, Ns: []string{"game.*"}}, PUT, "/api/admin/ops/maintenance", false},
		{"update gate with live but propose-only", &Scope{Ch: []string{"live"}, Po: true}, PUT, "/api/admin/ops/update-gate", false},
		{"ops read", dev, GET, "/api/admin/ops/status", true},
		{"ops other write", dev, POST, "/api/admin/ops/anything", false},
		{"ops delete maintenance", dev, DEL, "/api/admin/ops/maintenance", false},

		{"dashboard read", dev, GET, "/api/admin/dashboard/overview", true},
		{"dashboard logs", dev, GET, "/api/admin/dashboard/logs", false},
		{"dashboard log tail", dev, GET, "/api/admin/dashboard/logs/tail", false},
		{"dashboard write", dev, POST, "/api/admin/dashboard/overview", false},
		{"patch read", dev, GET, "/api/admin/patch/channels", true},
		{"patch write", dev, POST, "/api/admin/patch/channels", false},

		{"economy read", withLive, GET, "/api/admin/economy/players/1", false},
		{"economy grant", withLive, POST, "/api/admin/economy/grants", false},
		{"economy hook list", dev, GET, "/api/admin/economy/hooks", true},
		{"economy replay summary", dev, POST, "/api/admin/economy/replay/summary", true},
		{"economy replay detail", withLive, POST, "/api/admin/economy/replay", false},
		{"economy hook runs", withLive, GET, "/api/admin/economy/hooks/runs", false},
		{"economy kill switch", withLive, PUT, "/api/admin/economy/hooks/grant_guard/switch", false},
		{"session read", withLive, GET, "/api/admin/session/players", false},
		{"experiments list", dev, GET, "/api/admin/session/experiments", true},
		{"experiment results", dev, GET, "/api/admin/session/experiments/tips/results", true},
		{"experiment other", dev, GET, "/api/admin/session/experiments/tips", false},
		{"experiment write", dev, POST, "/api/admin/session/experiments", false},
		{"session timeline", dev, GET, "/api/admin/session/players/1/timeline", false},
		{"users", withLive, GET, "/api/admin/users", false},
		{"cli tokens", withLive, POST, "/api/admin/auth/cli-tokens", false},
		{"service accounts list", withLive, GET, "/api/admin/auth/service-accounts", false},
		{"service accounts rotate", withLive, POST, "/api/admin/auth/service-accounts/x/rotate", false},
		{"env", dev, GET, "/api/admin/env", true},
		{"environments", dev, GET, "/api/admin/environments", true},
		{"relay", dev, GET, "/env/prod/api/admin/config/namespaces", false},
		{"not admin api", dev, GET, "/admin-auth/me", false},
		{"unknown admin api", dev, GET, "/api/admin/new-thing/", false},

		{"encoded slash smuggling", dev, PUT, "/api/admin/config/namespaces/game.items%2F..%2Feconomy/draft", false},
		{"encoded dot", dev, GET, "/api/admin/config/namespaces/%2e%2e/draft", false},
		{"nil scope denies everything", nil, GET, "/api/admin/config/namespaces", false},
	}
	for _, c := range cases {
		got := ScopeDenial(c.sc, c.method, c.path)
		if (got == "") != c.allow {
			t.Errorf("%s: %s %s allowed=%v (reason %q), want %v", c.name, c.method, c.path, got == "", got, c.allow)
		}
	}
}

func TestGlobMatch(t *testing.T) {
	for _, c := range []struct {
		p, n string
		want bool
	}{{"game.*", "game.items", true}, {"game.*", "game", false}, {"a*b*c", "aXbYc", true}, {"a*b*c", "aXcYb", false},
		{"*", "x", true}, {"abc", "abc", true}, {"abc", "abcd", false}, {"ab*ba", "aba", false}} {
		if got := globMatch(c.p, c.n); got != c.want {
			t.Errorf("globMatch(%q, %q) = %v", c.p, c.n, got)
		}
	}
}
