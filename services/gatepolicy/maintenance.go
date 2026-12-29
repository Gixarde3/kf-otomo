package gatepolicy

import (
	"slices"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
)

// Modes (§8).
const (
	ModeOff     = "off"
	ModeWarning = "warning"
	ModeHard    = "hard"
)

// RetryAfterSeconds is the Retry-After of a maintenance 503 (§8, §11.1).
const RetryAfterSeconds = 60

// Notice is the player-facing text of a window: localised maps keyed by BCP-47 tag.
type Notice struct {
	ID      string            `json:"id"`
	Title   map[string]string `json:"title"`
	Message map[string]string `json:"message"`
}

// Maintenance is the part of the maintenance record a decision reads. Times are UTC.
type Maintenance struct {
	Mode            string     `json:"mode"`
	BlockLogin      bool       `json:"block_login"`
	StartsAt        *time.Time `json:"starts_at"`
	EndsAt          *time.Time `json:"ends_at"`
	WarnLeadSeconds int        `json:"warn_lead_seconds"`
	ExemptClasses   []string   `json:"exempt_classes"`
	Notice          Notice     `json:"notice"`
}

// EffectiveMode is R18: a pure function of the record and the clock, so a missed tick
// or a restart cannot leave the service in a stale mode. Minute granularity (R21).
func EffectiveMode(m Maintenance, at time.Time) string {
	if m.Mode == ModeOff || m.Mode == "" {
		return ModeOff
	}
	if m.StartsAt == nil || m.EndsAt == nil {
		return m.Mode
	}
	at = at.UTC().Truncate(time.Minute)
	lead := time.Duration(m.WarnLeadSeconds) * time.Second
	if m.Mode == ModeWarning {
		lead = 0 // R19: a warning window has no lead; warning is already the mode
	}
	switch {
	case at.Before(m.StartsAt.Add(-lead)):
		return ModeOff
	case at.Before(*m.StartsAt):
		return ModeWarning
	case at.Before(*m.EndsAt):
		return m.Mode
	default:
		return ModeOff
	}
}

// DecideMaintenance applies R31's maintenance rules, R22 and R24 to one class at a
// moment. The update gate is Evaluate's half of R31; the admin preview of a maintenance
// candidate asks this question alone.
//
//  1. patch.read, auth.refresh, admin.* and internal are never gated;
//  2. staff are allowed;
//  3. in effective hard mode a gated class is blocked unless it is exempt, and auth.login
//     is blocked exactly when block_login is set, whatever the exemptions (R22). A class
//     the registry does not hold, empty included, is never exempt: a missing class is
//     denied, whatever a snapshot's list says;
//  4. in effective warning mode, and for an exempt class in hard mode, a player-facing
//     class passes with the warning headers (R24);
//  5. otherwise allow.
func DecideMaintenance(m Maintenance, class string, staff bool, at time.Time) Decision {
	mode := EffectiveMode(m, at)
	c, known := ClassNamed(class)
	switch {
	case known && !c.Gated:
		return Decision{Kind: Allow, Rule: RuleAlwaysExempt, EffectiveMode: mode}
	case staff:
		return Decision{Kind: Allow, Rule: RuleStaffBypass, EffectiveMode: mode}
	case mode == ModeOff:
		return Decision{Kind: Allow, Rule: RuleAllow, EffectiveMode: mode}
	}
	if class == string(ClassAuthLogin) {
		// The login row of the §8 table: blocked iff block_login in hard, never warned
		// (a player logs in to read the notice).
		if mode == ModeHard && m.BlockLogin {
			return Decision{Kind: Block, Reason: ReasonMaintenance, Rule: RuleHardMaintenance, EffectiveMode: mode, RetryAfter: RetryAfterSeconds}
		}
		return Decision{Kind: Allow, Rule: RuleAllow, EffectiveMode: mode}
	}
	if mode == ModeHard && (!known || !slices.Contains(m.ExemptClasses, class)) {
		return Decision{Kind: Block, Reason: ReasonMaintenance, Rule: RuleHardMaintenance, EffectiveMode: mode, RetryAfter: RetryAfterSeconds}
	}
	return Decision{Kind: Warn, Reason: ReasonMaintenance, Rule: RuleWarning, EffectiveMode: mode}
}

// Body is the 503 maintenance body of §11.1, without the request_id a real response
// carries.
type Body struct {
	Error struct {
		Code    string      `json:"code"`
		Message string      `json:"message"`
		Details BodyDetails `json:"details"`
	} `json:"error"`
}

// BodyDetails is the 503's error.details.
type BodyDetails struct {
	NoticeID         string            `json:"notice_id"`
	Title            map[string]string `json:"title"`
	Message          map[string]string `json:"message"`
	StartsAt         *time.Time        `json:"starts_at"`
	EndsAt           *time.Time        `json:"ends_at"`
	RetryAfter       int               `json:"retry_after"`
	SnapshotRevision int64             `json:"snapshot_revision"`
}

// MaintenanceCode is the 503 error code.
const MaintenanceCode = "maintenance"

// Blocked renders the 503 a blocked request gets. The message is the record's text for
// acceptLanguage (R33), else its default locale, else its first, else a fixed sentence.
func Blocked(m Maintenance, snapshotRevision int64, acceptLanguage string) Body {
	var b Body
	b.Error.Code = MaintenanceCode
	b.Error.Message = clientgate.Localise(m.Notice.Message, acceptLanguage)
	if b.Error.Message == "" {
		keys := make([]string, 0, len(m.Notice.Message))
		for k := range m.Notice.Message {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if len(keys) > 0 {
			b.Error.Message = m.Notice.Message[keys[0]]
		}
	}
	if b.Error.Message == "" {
		b.Error.Message = "The service is closed for maintenance."
	}
	b.Error.Details = BodyDetails{NoticeID: m.Notice.ID, Title: m.Notice.Title, Message: m.Notice.Message,
		StartsAt: m.StartsAt, EndsAt: m.EndsAt, RetryAfter: RetryAfterSeconds, SnapshotRevision: snapshotRevision}
	return b
}

// EffectiveUntil is when EffectiveMode(m, at) next changes, or nil when it lasts until the
// record is edited: the console's "until" (06-admin-webui §7.2), which it reads and never
// computes, because a browser clock two minutes off would show the wrong one.
func EffectiveUntil(m Maintenance, at time.Time) *time.Time {
	if m.Mode == ModeOff || m.Mode == "" || m.StartsAt == nil || m.EndsAt == nil {
		return nil
	}
	lead := time.Duration(m.WarnLeadSeconds) * time.Second
	if m.Mode == ModeWarning {
		lead = 0
	}
	at = at.UTC().Truncate(time.Minute)
	for _, edge := range []time.Time{m.StartsAt.Add(-lead), *m.StartsAt, *m.EndsAt} {
		if at.Before(edge) {
			e := edge.UTC()
			return &e
		}
	}
	return nil
}
