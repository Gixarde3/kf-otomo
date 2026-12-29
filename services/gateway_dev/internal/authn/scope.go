package authn

import (
	"net/http"
	"strings"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/apierr"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/obslog"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// Service-account scopes at the admin edge.
//
// A token exchanged from a service-account secret (claim sa) carries its account's scope
// (claim scp). This is the one place the edge enforces that scope for every admin
// service, so a request that reaches Config, ops, the dashboard or patch with such a
// token has already passed it. The rules are a default-deny allow-list on purpose: an
// agent gets the config workflow it is meant for and reads, and nothing else, so a route
// added next year is closed to agents until someone decides otherwise here.
//
//   - Reads under config, ops, dashboard and patch, and the two self-description routes,
//     are allowed, narrowed by the channel and namespace scopes where the path names one.
//   - Config writes allowed: a draft save, validate and a version freeze in an in-scope
//     namespace; creating a proposal; withdrawing one (Config checks it is the agent's);
//     and, unless the account is propose-only, a release, promote, rollback or gate
//     republish in an in-scope channel.
//   - ops writes allowed: the maintenance and update-gate PUTs, unless propose-only.
//   - Economy: only the two routes that name no player (design/44): reading the hook
//     bindings, and the replay summary, a read-only POST whose answer is totals.
//   - Session's experiment reads: the definitions in force and their computed results
//     (GET /api/admin/session/experiments and .../{id}/results). They are per-variant
//     aggregates and statistics, never a player, and they are what an agent's metrics review
//     reads instead of computing a statistic itself (design/45). Nothing else under session.
//   - AI (design/45): the status read and a localization draft, which changes nothing and is paid
//     from the account's role budget. Never the kill switch or its release, and never the usage
//     record, which names staff members.
//   - Never allowed: approving or rejecting a proposal, asset upload, schema
//     changes, archiving, anything else under economy, session, users and auth, anything under
//     telemetry (crash reports and logs are text from players' machines, like the
//     dashboard's logs), and anything else not listed.
//
// Config repeats the channel, propose-only and approval checks for its own routes
// (config/internal/api/agent_scope.go), and the MCP server filters its tools by the same
// scope. The tool allow-list exists only in the MCP server; the edge has route paths, not
// tool names.

const adminPrefix = "/api/admin/"

// WithServiceAccountScope wraps a Middleware so that, after it has verified the token and
// run the agent-token liveness check, a service-account token is held to its scope. Any
// other token passes through untouched.
func WithServiceAccountScope(inner Middleware) Middleware {
	return func(route router.Route, next http.Handler) http.Handler {
		gated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := ClaimsFrom(r.Context())
			if claims == nil || claims.SA == "" {
				next.ServeHTTP(w, r)
				return
			}
			if reason := ScopeDenial(claims.Scp, r.Method, r.URL.EscapedPath()); reason != "" {
				obslog.TokenRejected.WithLabelValues("scope_denied", route.Group.String()).Inc()
				obslog.SetReason(r.Context(), "scope_denied")
				apierr.WriteError(w, r, http.StatusForbidden, "scope_denied", reason)
				return
			}
			next.ServeHTTP(w, r)
		})
		return inner(route, gated)
	}
}

// ScopeDenial returns "" when a service account with scope sc may make the request, or
// the reason it may not. A nil scope denies everything, so a token that lost its claim
// fails closed.
func ScopeDenial(sc *Scope, method, escapedPath string) string {
	if sc == nil {
		return "the token carries no service-account scope"
	}
	// An encoded path could name a different segment here than at the upstream's mux.
	if strings.ContainsRune(escapedPath, '%') {
		return "encoded characters in the path are not allowed for a service account"
	}
	rest, ok := strings.CutPrefix(escapedPath, adminPrefix)
	if !ok {
		return "this service account may not use this route"
	}
	seg := strings.Split(strings.Trim(rest, "/"), "/")
	read := method == http.MethodGet || method == http.MethodHead
	deny := func(why string) string { return "this service account " + why }

	switch seg[0] {
	case "env", "environments":
		if read && len(seg) == 1 {
			return ""
		}
	case "dashboard", "patch":
		// Logs carry text players wrote (names, chat, crash messages): the main route for
		// an injected instruction, and no tool of an agent needs them.
		if seg[0] == "dashboard" && len(seg) > 1 && seg[1] == "logs" {
			return deny("may not read logs")
		}
		if read {
			return ""
		}
		return deny("may only read here")
	case "ops":
		if read {
			return ""
		}
		if method == http.MethodPut && len(seg) == 2 && (seg[1] == "maintenance" || seg[1] == "update-gate") {
			// These two change what players see at once and are not per channel at the
			// edge (maintenance is the whole environment, the gate body names its own
			// channel), so the channel and namespace scopes cannot bound them. The
			// stricter rule: only an account that may touch live and is not limited to
			// namespaces, and never a propose-only one.
			if sc.Po {
				return deny("is propose-only: maintenance and the update gate change what players see at once")
			}
			if !chAllowed(sc, "live") || len(sc.Ns) > 0 {
				return deny("may not change maintenance or the update gate: they affect live, and need an account with live in its channels and no namespace limit")
			}
			return ""
		}
		return deny("may not make this change")
	case "config":
		return configDenial(sc, method, read, seg[1:])
	case "economy":
		// The hook bindings carry URLs and timeouts, no player; the replay summary computes
		// totals and writes nothing. Every other economy route names or moves a player's value.
		if read && len(seg) == 2 && seg[1] == "hooks" {
			return ""
		}
		if method == http.MethodPost && len(seg) == 3 && seg[1] == "replay" && seg[2] == "summary" {
			return ""
		}
		return deny("may not use economy routes other than the hook list and the replay summary")
	case "session":
		if read && len(seg) >= 2 && seg[1] == "experiments" &&
			(len(seg) == 2 || (len(seg) == 4 && seg[2] != "" && seg[3] == "results")) {
			return ""
		}
		return deny("may not read players or change session state; only experiment results are open")
	case "ai":
		if read && len(seg) == 2 && seg[1] == "status" {
			return ""
		}
		if method == http.MethodPost && len(seg) == 3 && seg[1] == "localization" && seg[2] == "drafts" {
			return ""
		}
		return deny("may only read the AI status and request localization drafts: the kill switch is a person's")
	}
	return deny("may not use this route")
}

func configDenial(sc *Scope, method string, read bool, seg []string) string {
	deny := func(why string) string { return "this service account " + why }
	if len(seg) == 0 {
		return deny("may not use this route")
	}
	switch seg[0] {
	case "namespaces":
		if len(seg) >= 2 {
			if !nsAllowed(sc, seg[1]) {
				return deny("may not touch namespace " + seg[1])
			}
		}
		if read {
			return ""
		}
		if len(seg) >= 3 {
			sub := strings.Join(seg[2:], "/")
			switch {
			case (method == http.MethodPut || method == http.MethodPatch) && sub == "draft",
				method == http.MethodPost && (sub == "draft/validate" || sub == "versions"):
				return ""
			}
		}
		return deny("may not change schemas, archive namespaces or create them")
	case "channels":
		if len(seg) >= 2 && !chAllowed(sc, seg[1]) {
			return deny("may not use channel " + seg[1])
		}
		if read {
			return ""
		}
		if len(seg) == 3 && method == http.MethodPost {
			switch seg[2] {
			case "releases", "promote", "rollback", "client_update":
				if sc.Po {
					return deny("is propose-only: propose the change and a person approves it")
				}
				if (seg[2] == "promote" || seg[2] == "rollback") && len(sc.Ns) > 0 {
					return deny("is limited to some namespaces, and a " + seg[2] + " moves every namespace in the channel")
				}
				return ""
			}
		}
		if len(seg) == 4 && method == http.MethodPost && seg[2] == "client_update" && seg[3] == "preview" {
			return ""
		}
		return deny("may not make this change")
	case "proposals":
		if read {
			return ""
		}
		if method == http.MethodPost && len(seg) == 1 {
			return ""
		}
		if method == http.MethodPost && len(seg) == 3 && seg[2] == "withdraw" {
			return ""
		}
		return deny("may not decide proposals: a person approves or rejects")
	case "releases", "assets", "packs", "audit", "schemas":
		if read {
			return ""
		}
	}
	return deny("may not make this change")
}

func chAllowed(sc *Scope, ch string) bool {
	for _, c := range sc.Ch {
		if c == ch {
			return true
		}
	}
	return false
}

func nsAllowed(sc *Scope, ns string) bool {
	if len(sc.Ns) == 0 {
		return true
	}
	for _, p := range sc.Ns {
		if globMatch(p, ns) {
			return true
		}
	}
	return false
}

// globMatch: `*` is any run of characters, everything else literal. The same matcher as
// admin-auth's svcacct.Match and the CLI's, copied because each service is its own module.
func globMatch(pattern, name string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == name
	}
	if !strings.HasPrefix(name, parts[0]) {
		return false
	}
	name = name[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(name, mid)
		if i < 0 {
			return false
		}
		name = name[i+len(mid):]
	}
	return strings.HasSuffix(name, last) && len(name) >= len(last)
}
