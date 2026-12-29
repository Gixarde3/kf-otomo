package mcp

import (
	"strings"

	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

// Service-account scopes, enforced in ONE place.
//
// A service account (docs/guide/agents.md) is narrower than the role it holds: it may be
// limited to some tools, some config namespaces, some release channels, and may be
// propose-only. This file is the only place the MCP server decides any of that. It does
// two things with one table:
//
//   - visible(): which tools tools/list offers, so a limited agent is not tempted by tools
//     it cannot use;
//   - authorize(): the verdict on one call, run by callTool before anything is sent, for
//     dry runs as much as real calls.
//
// Every command is classified in toolPolicies. A command with no entry is denied to a
// service account, and TestEveryToolIsClassified fails when a command is added without
// one, so a new tool cannot slip past the scope by being forgotten.
//
// This is the first of three layers. The admin edge re-enforces channels, namespaces and
// propose-only from the token's own claims for every admin service (gateway_dev
// authn/scope.go), and Config repeats the checks for the routes that change what players
// receive (config api/agent_scope.go), so a token used without this server is bounded
// too. The tool allow-list exists only here: the edge has paths, not tool names.

// toolClass says what a command does, which is what the scope reasons about.
type toolClass int

const (
	classRead    toolClass = iota // changes nothing on the server
	classPrepare                  // saves work that reaches no player: drafts, versions
	classPropose                  // asks a person to approve a change
	classPublish                  // changes what players receive, or the environment, now
	classNever                    // never offered to a service account
)

type toolPolicy struct {
	class toolClass
	// nsArgs name the arguments that carry config namespaces (a string or a list).
	nsArgs []string
	// fixedNS is the namespace a tool always touches without being told (announcements).
	fixedNS string
	// chArg names the argument that carries a release channel.
	chArg string
	// needsNS means the tool, left without namespaces, would act on every namespace with
	// news; for an account limited to some namespaces that must be named explicitly.
	needsNS bool
	// channelWide marks a change that moves every namespace in a channel (promote,
	// rollback), which an account limited to some namespaces may not make.
	channelWide bool
	// affectsLive marks a change that is not bounded by a channel argument (maintenance
	// is the whole environment, a gate names its own channel) and so needs an account that
	// may touch live and is not limited to some namespaces. Mirrors the edge's rule.
	affectsLive bool
}

var toolPolicies = map[string]toolPolicy{
	// Local helpers: no environment, nothing sent.
	"agents-md": {class: classRead}, "explain": {class: classRead}, "schema": {class: classRead},
	"envs.list": {class: classRead}, "auth.status": {class: classRead}, "doctor": {class: classRead},

	// Reads.
	"announcements.list":      {class: classRead, fixedNS: "announcements"},
	"audit.query":             {class: classRead},
	"config.draft.get":        {class: classRead, nsArgs: []string{"namespace"}},
	"config.draft.validate":   {class: classRead, nsArgs: []string{"namespace"}},
	"config.namespaces.diff":  {class: classRead, nsArgs: []string{"namespace"}},
	"config.namespaces.get":   {class: classRead, nsArgs: []string{"namespace"}},
	"config.namespaces.list":  {class: classRead},
	"config.assets.list":      {class: classRead},
	"config.proposals.get":    {class: classRead},
	"config.proposals.list":   {class: classRead, chArg: "channel"},
	"config.releases.compose": {class: classRead, nsArgs: []string{"namespaces"}, chArg: "channel"},
	"config.releases.history": {class: classRead, chArg: "channel"},
	"config.releases.suggest": {class: classRead, nsArgs: []string{"namespaces"}, chArg: "channel"},
	"config.versions.list":    {class: classRead, nsArgs: []string{"namespace"}},
	// The economy's hook bindings carry no player data; the replay summary is totals only
	// (design/44 §5). Both are read-only, and the edge admits exactly these two economy routes.
	"economy.hooks.list":  {class: classRead},
	"economy.replay":      {class: classRead, nsArgs: []string{"namespaces"}},
	"experiments.list":    {class: classRead},
	"experiments.results": {class: classRead},
	"gameservers.list":    {class: classRead},
	"ops.maintenance.get": {class: classRead},
	"ops.status":          {class: classRead},
	"ops.update-gate.get": {class: classRead},
	"patch.channels":      {class: classRead},
	"patch.curation":      {class: classRead},
	"patch.manifests":     {class: classRead, chArg: "channel"},
	"services.health":     {class: classRead},
	"services.status":     {class: classRead},
	"ai.status":           {class: classRead},

	// Preparing work: a draft or a frozen version reaches no player until a release.
	"announcements.add":      {class: classPrepare, fixedNS: "announcements"},
	"announcements.remove":   {class: classPrepare, fixedNS: "announcements"},
	"announcements.schedule": {class: classPrepare, fixedNS: "announcements"},
	"config.draft.patch":     {class: classPrepare, nsArgs: []string{"namespace"}},
	"config.draft.set":       {class: classPrepare, nsArgs: []string{"namespace"}},
	"config.versions.create": {class: classPrepare, nsArgs: []string{"namespace"}},
	// A localization draft spends AI budget and saves nothing players receive; it reads the
	// glossary when the account may, and drafts without it otherwise. Turning it into a change
	// is config_draft_patch and a proposal.
	"ai.localization.draft": {class: classPrepare},

	// Proposing: what a propose-only account is for.
	"config.proposals.create":   {class: classPropose, nsArgs: []string{"namespaces"}, chArg: "channel", needsNS: true},
	"config.proposals.withdraw": {class: classPropose},

	// Changing what players receive, or the environment, directly.
	"config.releases.publish":  {class: classPublish, nsArgs: []string{"namespaces"}, chArg: "channel", needsNS: true},
	"config.releases.promote":  {class: classPublish, chArg: "to", channelWide: true},
	"config.releases.rollback": {class: classPublish, chArg: "channel", channelWide: true},
	"ops.maintenance.set":      {class: classPublish, affectsLive: true},
	"ops.maintenance.clear":    {class: classPublish, affectsLive: true},
	"ops.update-gate.set":      {class: classPublish, chArg: "channel", affectsLive: true},

	// Never for an agent: deciding proposals, retiring namespaces, credentials, and the
	// player and economy data the admin edge keeps closed to service accounts.
	"config.proposals.approve":     {class: classNever},
	"config.proposals.reject":      {class: classNever},
	"config.namespaces.archive":    {class: classNever},
	"config.namespaces.unarchive":  {class: classNever},
	"auth.tokens.list":             {class: classNever},
	"auth.tokens.revoke":           {class: classNever},
	"economy.ledger":               {class: classNever},
	"economy.hooks.runs":           {class: classNever},
	"economy.hooks.switch":         {class: classNever},
	"economy.player":               {class: classNever},
	"economy.purchases":            {class: classNever},
	"economy.reconciliation":       {class: classNever},
	"players.get":                  {class: classNever},
	"players.list":                 {class: classNever},
	"players.timeline":             {class: classNever},
	"players.export":               {class: classNever},
	"players.data-requests.list":   {class: classNever},
	"players.data-requests.get":    {class: classNever},
	"players.data-requests.cancel": {class: classNever},
	"players.data-requests.retry":  {class: classNever},
}

// Scope is a service account's limits as the MCP server enforces them. A nil *Scope means
// the credential is not a service account and only its role limits it.
type Scope struct {
	Label       string
	Tools       []string
	Namespaces  []string
	Channels    []string
	ProposeOnly bool
}

// scopeFrom builds the scope of a token from admin-auth's answer, or nil for a token
// that is not a service account's.
func scopeFrom(w *otomo.Whoami) *Scope {
	if w == nil || w.Token == nil || w.Token.ServiceAccount == nil {
		return nil
	}
	sa := w.Token.ServiceAccount
	return &Scope{Label: sa.Label, Tools: sa.Scopes.Tools, Namespaces: sa.Scopes.Namespaces,
		Channels: sa.Scopes.Channels, ProposeOnly: sa.Scopes.ProposeOnly}
}

// Denial is a refusal: Code is the error code the tool result carries.
type Denial struct {
	Code    string // forbidden or refused_by_policy
	Message string
	Hint    string
}

// match is the glob the scopes use: `*` is any run of characters. The same matcher as
// admin-auth's, the edge's and Config's; each service is its own module.
func match(pattern, name string) bool {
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

func matchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if match(p, name) {
			return true
		}
	}
	return false
}

// visible reports whether tools/list should offer the command to this scope.
func (s *Scope) visible(c *otomo.Command) bool {
	if changesCode(c) {
		return false
	}
	if s == nil {
		return true
	}
	p, ok := toolPolicies[c.Name]
	if !ok || p.class == classNever {
		return false
	}
	if len(s.Tools) > 0 && !matchAny(s.Tools, c.ToolName()) {
		return false
	}
	if s.ProposeOnly && p.class == classPublish {
		return false
	}
	if p.affectsLive && (!contains(s.Channels, "live") || len(s.Namespaces) > 0) {
		return false
	}
	return true
}

// authorize returns nil when the scope allows calling c with in, or why not. in holds the
// tool's arguments after validation has coerced them, but it works on raw values too.
func (s *Scope) authorize(c *otomo.Command, in otomo.Args) *Denial {
	if d := selfModificationDenial(c); d != nil {
		return d
	}
	if s == nil {
		return nil
	}
	p, ok := toolPolicies[c.Name]
	if !ok {
		return &Denial{Code: "forbidden", Message: "tool " + c.ToolName() + " has no scope classification and is not available to a service account"}
	}
	if p.class == classNever {
		return &Denial{Code: "forbidden", Message: "tool " + c.ToolName() + " is never available to a service account",
			Hint: "A person does this in the admin UI."}
	}
	if len(s.Tools) > 0 && !matchAny(s.Tools, c.ToolName()) {
		return &Denial{Code: "forbidden", Message: "tool " + c.ToolName() + " is outside this service account's tool list"}
	}
	if s.ProposeOnly && p.class == classPublish {
		return &Denial{Code: "refused_by_policy", Message: "this service account is propose-only: " + c.ToolName() + " would change what players receive or the environment directly",
			Hint: "Use config_proposals_create to propose the change; a person approves it in the admin UI."}
	}
	if p.class == classPublish {
		for _, a := range p.nsArgs {
			for _, ns := range argStrings(in, a) {
				if proposalOnly(ns) {
					return &Denial{Code: "refused_by_policy", Message: "namespace " + ns + " binds the studio's own services into payouts; a service account proposes a change to it and a person approves it",
						Hint: "Use config_proposals_create with this namespace; a person approves it in the admin UI."}
				}
			}
		}
	}
	if c.Name == "economy.replay" && argBool(in, "detail") {
		return &Denial{Code: "forbidden", Message: "the replay's per-record detail names players, which a service account may not read",
			Hint: "Leave detail out: the totals answer what a draft changes."}
	}
	if p.affectsLive && (!contains(s.Channels, "live") || len(s.Namespaces) > 0) {
		return &Denial{Code: "forbidden", Message: c.ToolName() + " affects live players and is not bounded by a channel, so it needs an account with live in its channels and no namespace limit",
			Hint: "A person does this, or an admin widens the account."}
	}
	if p.chArg != "" {
		if ch := argString(in, p.chArg); ch != "" && !contains(s.Channels, ch) {
			return &Denial{Code: "forbidden", Message: "channel " + ch + " is outside this service account's channels (" + strings.Join(s.Channels, ", ") + ")",
				Hint: "Ask an admin to widen the account's channels if the task really needs it."}
		}
	}
	var namespaces []string
	for _, a := range p.nsArgs {
		namespaces = append(namespaces, argStrings(in, a)...)
	}
	if p.fixedNS != "" {
		namespaces = append(namespaces, p.fixedNS)
	}
	if len(s.Namespaces) > 0 {
		for _, ns := range namespaces {
			if !matchAny(s.Namespaces, ns) {
				return &Denial{Code: "forbidden", Message: "namespace " + ns + " is outside this service account's namespaces (" + strings.Join(s.Namespaces, ", ") + ")"}
			}
		}
		if p.channelWide {
			return &Denial{Code: "forbidden", Message: c.ToolName() + " moves every namespace in the channel, and this service account is limited to some namespaces"}
		}
		if p.needsNS && len(namespaces) == 0 {
			return &Denial{Code: "forbidden", Message: c.ToolName() + " without namespaces would include every namespace with changes, and this service account is limited to some",
				Hint: "Name the namespaces explicitly."}
		}
	}
	return nil
}

// proposalOnly reports whether a service account must propose, never publish, a change to ns: the
// script namespaces whose bindings reach outside the platform (Config enforces the same list).
func proposalOnly(ns string) bool { return ns == "economy.hooks" }

func argBool(in otomo.Args, k string) bool {
	b, _ := in[k].(bool)
	return b
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func argString(in otomo.Args, k string) string {
	s, _ := in[k].(string)
	return s
}

// argStrings reads a string or a list of strings argument.
func argStrings(in otomo.Args, k string) []string {
	switch v := in[k].(type) {
	case string:
		if v != "" {
			return []string{v}
		}
	case []string:
		return v
	case []any:
		var out []string
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
