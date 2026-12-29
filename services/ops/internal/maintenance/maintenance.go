// Package maintenance holds the rules of the maintenance gate that the admin API's
// record does not hold by itself (design/25-ops-gates.md):
// the window rules (R20, R21), when a write closes more of the service
// (06-admin-webui §7.6) and the preview id that proves it was previewed (R52), and the
// notice id a window carries (R49).
//
// The route classes, the effective mode and the decision a request of a class gets live
// in services/gatepolicy, which every enforcer runs too. This package's Record is the
// admin API's flat form of the same record, and the functions below that name those
// rules hand it over, so a preview and an enforcer agree by construction (R30).
package maintenance

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy"
)

// Modes (§8).
const (
	ModeOff     = gatepolicy.ModeOff
	ModeWarning = gatepolicy.ModeWarning
	ModeHard    = gatepolicy.ModeHard
)

// RetryAfter is the Retry-After of a maintenance 503 (§8, §11.1).
const RetryAfter = gatepolicy.RetryAfterSeconds

// maxWindow and pastSlack are R20's bounds.
const (
	maxWindow = 24 * time.Hour
	pastSlack = 60 * time.Second
)

// Class is one route class of §9.
type Class = gatepolicy.ClassInfo

// Classes is the closed route-class vocabulary of §9. Exemptions are checked against it.
var Classes = gatepolicy.Classes

// ClassNamed returns the class called name.
func ClassNamed(name string) (Class, bool) { return gatepolicy.ClassNamed(name) }

// CheckClasses reports every exemption that names no route class, or a class that is
// never gated (admin.*, internal): exempting it means nothing and suggests a mistake
// (R23). Listing patch.read or auth.refresh is accepted, as the console has always
// done: they are exempt anyway, so the entry changes nothing.
func CheckClasses(names []string) []string {
	var problems []string
	for _, name := range names {
		c, ok := ClassNamed(name)
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("exempt class %q is not a route class", name))
		case !c.Gated && !gatepolicy.AlwaysExempt(name):
			problems = append(problems, fmt.Sprintf("exempt class %q is never gated and cannot be listed", name))
		}
	}
	return problems
}

// CheckWindow applies R20 and R21 to a window both ends of which are set: whole minutes
// (two enforcers 20 s apart must agree), at most 24 hours, and not wholly in the past.
func CheckWindow(start, end, now time.Time) []string {
	var problems []string
	if start.Second() != 0 || start.Nanosecond() != 0 {
		problems = append(problems, "starts_at must be a whole minute: windows are compared at one-minute granularity")
	}
	if end.Second() != 0 || end.Nanosecond() != 0 {
		problems = append(problems, "ends_at must be a whole minute: windows are compared at one-minute granularity")
	}
	if end.Sub(start) > maxWindow {
		problems = append(problems, "a window is at most 24 hours")
	}
	if !end.After(now.Add(-pastSlack)) {
		problems = append(problems, "the window is wholly in the past")
	}
	return problems
}

// WriteClass reports whether exempting the class lets players change state during a
// window, which only an admin may do (06-admin-webui §6).
func WriteClass(name string) bool { return strings.HasSuffix(name, ".write") }

// Record is the part of the maintenance record the decisions read. Times are UTC.
type Record struct {
	Mode            string            `json:"mode"`
	BlockLogin      bool              `json:"block_login"`
	StartsAt        *time.Time        `json:"starts_at"`
	EndsAt          *time.Time        `json:"ends_at"`
	WarnLeadSeconds int               `json:"warn_lead_seconds"`
	ExemptClasses   []string          `json:"exempt_classes"`
	NoticeID        string            `json:"notice_id"`
	Title           map[string]string `json:"title"`
	Message         map[string]string `json:"message"`
}

// AddsWriteExemption reports whether next exempts a write class current does not.
func AddsWriteExemption(current, next Record) bool {
	for _, name := range next.ExemptClasses {
		if WriteClass(name) && !slices.Contains(current.ExemptClasses, name) {
			return true
		}
	}
	return false
}

// RestrictsMore reports whether next closes more than current: off to warning or hard,
// warning to hard, or block_login turned on. Such a write is the one a preview_id
// guards (06-admin-webui §7.6); loosening never needs one, so an incident is never
// slowed.
func RestrictsMore(current, next Record) bool {
	rank := map[string]int{ModeOff: 0, ModeWarning: 1, ModeHard: 2}
	return rank[next.Mode] > rank[current.Mode] || (next.BlockLogin && !current.BlockLogin)
}

// PreviewID hashes the canonical candidate and the revision it was previewed against
// (R52), so editing either invalidates it. The notice id is left out: it changes
// nothing a request gets, and one minted for the preview differs from the write's.
func PreviewID(next Record, baseRevision int64) string {
	c := next
	c.NoticeID = ""
	c.ExemptClasses = slices.Clone(c.ExemptClasses)
	slices.Sort(c.ExemptClasses)
	raw, _ := json.Marshal(c)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\n%d", raw, baseRevision)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// NoticeID is the notice id a write stores (R49): the one it names, else the current
// one while the same window is being edited, else a new ntc_<yyyymmdd>_<6 hex>. A record
// that is off carries none.
func NoticeID(current, next Record, now time.Time) string {
	switch {
	case next.Mode == ModeOff:
		return ""
	case next.NoticeID != "":
		return next.NoticeID
	case current.NoticeID != "" && current.Mode != ModeOff && sameTime(current.StartsAt, next.StartsAt):
		return current.NoticeID
	}
	var b [3]byte
	_, _ = rand.Read(b[:])
	return "ntc_" + now.UTC().Format("20060102") + "_" + hex.EncodeToString(b[:])
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// policy is the record as the evaluator reads it.
func (r Record) policy() gatepolicy.Maintenance {
	return gatepolicy.Maintenance{Mode: r.Mode, BlockLogin: r.BlockLogin, StartsAt: r.StartsAt, EndsAt: r.EndsAt,
		WarnLeadSeconds: r.WarnLeadSeconds, ExemptClasses: r.ExemptClasses,
		Notice: gatepolicy.Notice{ID: r.NoticeID, Title: r.Title, Message: r.Message}}
}

// EffectiveMode is R18, over the shared evaluator.
func EffectiveMode(r Record, at time.Time) string { return gatepolicy.EffectiveMode(r.policy(), at) }

// Decisions and rules (R53).
const (
	Allow = string(gatepolicy.Allow)
	Warn  = string(gatepolicy.Warn)
	Block = string(gatepolicy.Block)

	RuleAlwaysExempt    = gatepolicy.RuleAlwaysExempt
	RuleStaffBypass     = gatepolicy.RuleStaffBypass
	RuleHardMaintenance = gatepolicy.RuleHardMaintenance
	RuleWarning         = gatepolicy.RuleWarning
	RuleAllow           = gatepolicy.RuleAllow
)

// Decision is what a request of a class gets from maintenance alone. The update gate is
// gatepolicy.Evaluate's half of R31.
type Decision struct {
	Decision      string `json:"decision"`
	Rule          string `json:"rule"`
	EffectiveMode string `json:"effective_mode"`
	RetryAfter    int    `json:"retry_after,omitempty"`
}

// Decide is gatepolicy.DecideMaintenance over the admin API's record.
func Decide(r Record, class string, staff bool, at time.Time) Decision {
	d := gatepolicy.DecideMaintenance(r.policy(), class, staff, at)
	return Decision{string(d.Kind), d.Rule, d.EffectiveMode, d.RetryAfter}
}

// Body is the 503 maintenance body of §11.1, without the request_id a real response
// carries.
type Body = gatepolicy.Body

// BodyDetails is the 503's error.details.
type BodyDetails = gatepolicy.BodyDetails

// Blocked renders the 503 a blocked request gets, as an enforcer does.
func Blocked(r Record, snapshotRevision int64) Body {
	return gatepolicy.Blocked(r.policy(), snapshotRevision, "")
}
