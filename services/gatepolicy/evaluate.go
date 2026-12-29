// Package gatepolicy is the one evaluator of the ops gates (design/25-ops-gates.md):
// the route-class registry, the snapshot an enforcer holds, and Evaluate,
// which answers what a request of a class gets. Gateway, Auth and Session enforce with
// it and ops previews with it, so a preview and an enforcer agree by construction.
//
// The module has no third-party dependency, and this package does no I/O: no clock
// reads, no logging, no globals written (R30). Package clientgate holds the update gate's
// contract, and package enforcer the snapshot client and what a service does with a
// decision.
package gatepolicy

import (
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
)

// Kind is what a request gets.
type Kind string

const (
	Allow Kind = "allow"
	Warn  Kind = "warn"
	Block Kind = "block"
)

// Reason says why a decision is not a plain allow.
type Reason string

const (
	ReasonMaintenance    Reason = "maintenance"
	ReasonClientOutdated Reason = "client_outdated"
)

// The rule that produced a decision (R53).
const (
	RuleAlwaysExempt    = "always_exempt"
	RuleStaffBypass     = "staff_bypass"
	RuleHardMaintenance = "hard_maintenance"
	RuleClientOutdated  = "client_outdated"
	RuleWarning         = "warning"
	RuleAllow           = "allow"
)

// ClientUpdate is the block a release carries.
type ClientUpdate = clientgate.ClientUpdate

// Facts are what an enforcer knows about a request. ClientVersion is "" when the header
// was absent; Now is already offset-corrected (R8). Channel names the update gate to
// read, and Locale is Accept-Language, for the message (R33).
type Facts struct {
	Class         Class
	Staff         bool
	Channel       string
	Platform      string
	ClientVersion string
	Launcher      string
	Locale        string
	Now           time.Time
}

// Decision is the outcome of Evaluate.
type Decision struct {
	Kind          Kind
	Reason        Reason
	Rule          string // R53, for the preview
	EffectiveMode string
	Notice        *Notice       // the window's notice, on a maintenance block or warning
	Update        *ClientUpdate // the block a client_outdated answer carries, nil when none
	Have, Need    string        // the client's version and its platform's minimum
	RetryAfter    int

	// Check is the update check's result, the *_client_version_checks_total{result}
	// value (R39). It is set even when maintenance decided, and is "unchecked" for a
	// class the update gate does not apply to.
	Check string
	// Platform is the request's platform on the closed vocabulary.
	Platform string
	// Outdated is the rendered 426 when the client is below the gate. It is set even when
	// maintenance decided, and Reason says which of the two a request gets.
	Outdated *clientgate.Outdated
}

// Evaluate is R31, fixed:
//
//  1. patch.read, admin.* or internal: allow, not gated at all;
//  2. staff: allow;
//  3. effective mode hard: block for maintenance, unless the class is exempt (R22, R23);
//  4. the update check: block when below the minimum or, as an enforcer in warn or
//     enforce sees it, when the version header is missing;
//  5. effective mode warning, or an exempt class in a hard window: warn (R24);
//  6. otherwise allow.
//
// Hard maintenance outranks the update gate and warning does not, and a warning notice is
// never attached to a 426: one reason per response (R32).
func Evaluate(s Snapshot, f Facts) Decision {
	platform := clientgate.NormalisePlatform(f.Platform)
	if NeverGated(f.Class) {
		return Decision{Kind: Allow, Rule: RuleAlwaysExempt, EffectiveMode: EffectiveMode(s.Maintenance, f.Now),
			Check: clientgate.ResultUnchecked, Platform: platform}
	}
	if f.Staff {
		return Decision{Kind: Allow, Rule: RuleStaffBypass, EffectiveMode: EffectiveMode(s.Maintenance, f.Now),
			Check: clientgate.ResultUnchecked, Platform: platform}
	}

	d := DecideMaintenance(s.Maintenance, string(f.Class), false, f.Now)
	d.Platform = platform
	check, outdated := checkUpdate(s.Update, f)
	d.Check, d.Have, d.Need = check.Result, check.Have, check.Minimum
	d.Outdated = outdated

	if d.Kind == Block {
		d.Notice = &s.Maintenance.Notice
		return d
	}
	if outdated != nil {
		d.Kind, d.Reason, d.Rule = Block, ReasonClientOutdated, RuleClientOutdated
		d.Update = outdated.Details.ClientUpdate
		return d
	}
	if d.Kind == Warn {
		d.Notice = &s.Maintenance.Notice
	}
	return d
}

// checkUpdate is step 4: the release's gate for the channel and the operator's, whichever
// asks more of this client. The rendered 426 is nil when the client passes.
func checkUpdate(u Update, f Facts) (clientgate.Decision, *clientgate.Outdated) {
	facts := clientgate.Facts{Version: f.ClientVersion, Platform: f.Platform, Launcher: f.Launcher, Locale: f.Locale}
	var policy *clientgate.Policy
	if ch, ok := u.Channels[f.Channel]; ok {
		policy = &clientgate.Policy{Channel: f.Channel, ReleaseID: ch.ReleaseID,
			MinClientVersion: ch.MinClientVersion, ClientUpdate: ch.ClientUpdate}
	}
	d := clientgate.Decide(policy, facts)
	if g := operatorGate(u.Gates, f.Channel, f.Platform); g != nil &&
		(d.Minimum == "" || clientgate.Compare(g.MinVersion, d.Minimum) > 0) {
		policy = stricter(policy, g, d.Platform, f.Channel)
		d = clientgate.Decide(policy, facts)
	}
	if !d.Blocked() {
		return d, nil
	}
	out := clientgate.Render(d, policy, facts)
	return d, &out
}

// operatorGate is the enforcing gate an operator stated for the channel and the client's
// platform, else for "default". A platform here is the operator's slug, not the closed
// vocabulary, so it is matched before normalising. A gate that does not enforce states a
// minimum and refuses nothing.
func operatorGate(gates []OperatorGate, channel, platform string) *OperatorGate {
	want := strings.ToLower(strings.TrimSpace(platform))
	var fallback *OperatorGate
	for i := range gates {
		g := &gates[i]
		if g.Channel != channel || !g.Enforce {
			continue
		}
		if g.Platform == want {
			return g
		}
		if g.Platform == "default" {
			fallback = g
		}
	}
	return fallback
}

// stricter is the policy with the operator's minimum in force for platform. The release's
// block stays where the operator said nothing, so a client still gets one shape.
func stricter(p *clientgate.Policy, g *OperatorGate, platform, channel string) *clientgate.Policy {
	out := clientgate.Policy{Channel: channel, MinClientVersion: g.MinVersion}
	cu := clientgate.ClientUpdate{LatestVersion: g.MinVersion, Launcher: "none", Action: clientgate.Action{Type: "none"}}
	if p != nil {
		out.ReleaseID = p.ReleaseID
		if p.ClientUpdate != nil {
			cu = *p.ClientUpdate
		}
	}
	if clientgate.Compare(g.MinVersion, cu.LatestVersion) > 0 {
		cu.LatestVersion = g.MinVersion
	}
	cu.MinVersion = map[string]string{"default": g.MinVersion, platform: g.MinVersion}
	if len(g.Message) > 0 {
		cu.Message = g.Message
	}
	if g.StoreURL != nil {
		cu.Action = clientgate.Action{Type: "url", URL: *g.StoreURL}
	}
	if cu.StoreLinks == nil {
		cu.StoreLinks = map[string]string{}
	}
	out.ClientUpdate = &cu
	return &out
}
