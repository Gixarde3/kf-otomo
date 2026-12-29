// Service-account limits enforced inside Config, as a second line behind the edge.
//
// The edge (gateway_dev) enforces a service account's channels, namespaces and
// propose_only from the token's `scp` claim for every admin route. Config repeats the
// checks for the routes that change what players receive (publish, promote, rollback,
// the update gate, proposals), because a service that skips its own check on the strength
// of "the gateway already did" is one misrouted request from a hole. None of this adds a
// verification path: it reads claims the verifier has already checked.

package api

import (
	"bytes"
	"net/http"

	"github.com/otomo-live/otomo/services/config/internal/auth"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// agentDirect refuses a service-account token a direct change to a channel: outside its
// channel scope, or at all when the account is propose-only (it proposes, a person
// approves). Other callers pass.
func (h *Handlers) agentDirect(w http.ResponseWriter, r *http.Request, ch string) bool {
	return h.agentDirectKind(w, r, ch, false)
}

// agentDirectKind is agentDirect; channelWide marks a promote or rollback, which moves
// every namespace in the channel and so is refused to an account limited to some.
func (h *Handlers) agentDirectKind(w http.ResponseWriter, r *http.Request, ch string, channelWide bool) bool {
	claims := auth.ClaimsFrom(r.Context())
	if claims == nil || !claims.IsServiceAccount() {
		return true
	}
	if reason := claims.ScopeDenial(ch); reason != "" {
		WriteErrorDetails(w, r, http.StatusForbidden, "scope_denied", reason, map[string]string{"channel": ch})
		return false
	}
	if channelWide && claims.Scp != nil && len(claims.Scp.Namespaces) > 0 {
		WriteErrorDetails(w, r, http.StatusForbidden, "scope_denied",
			"this service account is limited to some namespaces, and this change moves every namespace in the channel", map[string]string{"channel": ch})
		return false
	}
	if claims.Scp != nil && claims.Scp.ProposeOnly {
		WriteErrorDetails(w, r, http.StatusForbidden, "propose_only",
			"this service account may only propose changes; propose it with POST "+proposalsPath,
			map[string]string{"propose": proposalsPath, "channel": ch})
		return false
	}
	return true
}

// agentProposal checks a proposal a service account submits: its channel and every
// namespace it releases must be in scope. Proposing is what a propose-only account is
// for, so propose_only does not refuse it.
func (h *Handlers) agentProposal(w http.ResponseWriter, r *http.Request, spec store.ApplySpec) bool {
	claims := auth.ClaimsFrom(r.Context())
	if claims == nil || !claims.IsServiceAccount() {
		return true
	}
	if nsLimited(claims) && (spec.Kind == store.KindPromote || spec.Kind == store.KindRollback) {
		// A promote or rollback moves every namespace in the channel.
		WriteErrorDetails(w, r, http.StatusForbidden, "scope_denied",
			"this service account is limited to some namespaces, and a "+spec.Kind+" moves every namespace in the channel", map[string]string{"channel": spec.Channel})
		return false
	}
	var namespaces []string
	for _, v := range spec.Publish.Versions {
		namespaces = append(namespaces, v.Namespace)
	}
	if reason := claims.ScopeDenial(spec.Channel, namespaces...); reason != "" {
		WriteErrorDetails(w, r, http.StatusForbidden, "scope_denied", reason, map[string]string{"channel": spec.Channel})
		return false
	}
	return true
}

// agentCannotDecide refuses a service-account token the approve and reject routes,
// whatever its role: an agent must never approve a proposal, its own or anyone's. The
// approval is the human step the propose-only flow exists for.
func (h *Handlers) agentCannotDecide(w http.ResponseWriter, r *http.Request) bool {
	claims := auth.ClaimsFrom(r.Context())
	if claims == nil || !claims.IsServiceAccount() {
		return true
	}
	WriteError(w, r, http.StatusForbidden, "agent_cannot_decide",
		"a service account cannot approve or reject proposals; a person decides in the admin UI")
	return false
}

// agentNamespaces refuses a service-account publish that names a namespace outside the
// account's scope. (The edge cannot see the body, and a release names the namespaces it
// moves, so this is where that scope is enforced for a direct publish.)
func (h *Handlers) agentNamespaces(w http.ResponseWriter, r *http.Request, versions []store.PublishVersion) bool {
	claims := auth.ClaimsFrom(r.Context())
	if claims == nil || !claims.IsServiceAccount() {
		return true
	}
	names := make([]string, 0, len(versions))
	for _, v := range versions {
		names = append(names, v.Namespace)
	}
	if reason := claims.ScopeDenial("", names...); reason != "" {
		WriteErrorDetails(w, r, http.StatusForbidden, "scope_denied", reason, nil)
		return false
	}
	for _, n := range names {
		if ProposalOnlyNamespace(n) {
			WriteErrorDetails(w, r, http.StatusForbidden, "propose_only",
				"namespace "+n+" binds the studio's own services into payouts, so a service account proposes a change to it and a person approves it; propose it with POST "+proposalsPath,
				map[string]string{"propose": proposalsPath, "namespace": n})
			return false
		}
	}
	return true
}

// proposalOnlyNamespaces are the script namespaces a service account may never publish directly,
// whatever its scope (design/44 §4): economy.hooks points payout decisions at a URL outside the
// platform, which is the kind of change a person approves. A service account still drafts and
// proposes them; the edge and the MCP server apply the same rule.
var proposalOnlyNamespaces = []string{"economy.hooks"}

// ProposalOnlyNamespace reports whether a service account must propose a change to ns.
func ProposalOnlyNamespace(ns string) bool {
	for _, n := range proposalOnlyNamespaces {
		if ns == n {
			return true
		}
	}
	return false
}

// agentMayWithdraw reports whether a service-account token may withdraw p: only a proposal
// that this same account wrote. An agent shares its owner's subject, so the author check
// alone would let it withdraw the owner's proposals or another account's.
func agentMayWithdraw(claims *auth.Claims, p store.Proposal) bool {
	return p.AuthorKind == "service_account" && p.AuthorSA != "" && p.AuthorSA == claims.SA
}

// nsLimited reports whether claims are a service account limited to some namespaces.
func nsLimited(c *auth.Claims) bool {
	return c != nil && c.IsServiceAccount() && c.Scp != nil && len(c.Scp.Namespaces) > 0
}

// releaseDenial is the extra rule for a release by a namespace-limited account. A release
// is more than its namespaces: it also carries assets, the minimum client version and the
// update gate, none of which belong to a namespace. Such an account may not send a gate,
// and its assets and minimum version must be the channel head's, so it can change only
// what its namespaces say. head is the channel head; nil means it could not be read, which
// refuses.
func releaseDenial(c *auth.Claims, pr store.PublishRequest, head *store.HeadGate) string {
	if !nsLimited(c) {
		return ""
	}
	if n := len(bytes.TrimSpace(pr.ClientUpdate)); n > 0 && string(bytes.TrimSpace(pr.ClientUpdate)) != "null" {
		return "this service account is limited to some namespaces and may not set an update gate"
	}
	if head == nil {
		return "the channel head could not be read to check a namespace-limited release"
	}
	if pr.MinClientVersion != head.MinClientVersion {
		return "this service account is limited to some namespaces and may not change the minimum client version"
	}
	if !sameSet(pr.AssetSHA256, head.AssetSHA256) {
		return "this service account is limited to some namespaces and may not change the release's assets"
	}
	return ""
}

func sameSet(a, b []string) bool {
	m := map[string]int{}
	for _, x := range a {
		m[x]++
	}
	for _, x := range b {
		m[x]--
	}
	for _, n := range m {
		if n != 0 {
			return false
		}
	}
	return true
}

// agentRelease applies releaseDenial for a release about to be published or proposed on
// ch, reading the head. Other callers pass without a read.
func (h *Handlers) agentRelease(w http.ResponseWriter, r *http.Request, ch string, pr store.PublishRequest) bool {
	claims := auth.ClaimsFrom(r.Context())
	if !nsLimited(claims) {
		return true
	}
	var head *store.HeadGate
	if h.Store != nil {
		if g, err := h.Store.HeadGate(r.Context(), ch); err == nil {
			head = &g
		}
	}
	if reason := releaseDenial(claims, pr, head); reason != "" {
		WriteErrorDetails(w, r, http.StatusForbidden, "scope_denied", reason, map[string]string{"channel": ch})
		return false
	}
	return true
}

func packSHAs(p []publishPackRequest) []string {
	out := make([]string, 0, len(p))
	for _, x := range p {
		out = append(out, x.SHA256)
	}
	return out
}
