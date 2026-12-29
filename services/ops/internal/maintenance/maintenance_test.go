package maintenance

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

var (
	start = time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)
	end   = start.Add(30 * time.Minute)
)

func hardWindow(blockLogin bool, exempt ...string) Record {
	s, e := start, end
	return Record{Mode: ModeHard, BlockLogin: blockLogin, StartsAt: &s, EndsAt: &e, WarnLeadSeconds: 600,
		ExemptClasses: exempt, NoticeID: "ntc_20261021_abc123",
		Title: map[string]string{"en": "Scheduled maintenance"}, Message: map[string]string{"en": "Back at 09:30 UTC."}}
}

// TestHardWindowLetsAMatchFinishAndRefusesAPurchase is the maintenance writes' criterion at the
// evaluator-input level (there is no shop yet): inside a hard window with
// block_login=false, an exempt match.result passes, a public write class
// (session.write, and economy.write for the shop to come) is refused with Retry-After,
// and a player may still log in to read the notice (R22).
func TestHardWindowLetsAMatchFinishAndRefusesAPurchase(t *testing.T) {
	r := hardWindow(false, "match.result")
	at := start.Add(5 * time.Minute)
	for class, want := range map[string]string{
		"match.result":  Warn, // passes, with the warning headers (R24)
		"session.write": Block,
		"economy.write": Block,
		"auth.login":    Allow,
		"auth.refresh":  Allow,
		"patch.read":    Allow,
		"admin.write":   Allow,
	} {
		d := Decide(r, class, false, at)
		if d.Decision != want {
			t.Errorf("%s = %+v, want %s", class, d, want)
		}
		if want == Block && (d.Rule != RuleHardMaintenance || d.RetryAfter != RetryAfter) {
			t.Errorf("%s blocked with %+v, want hard_maintenance and Retry-After %d", class, d, RetryAfter)
		}
	}
}

// The §10.1 matrix, column by column, with §8 and R22 for login.
func TestModeClassMatrix(t *testing.T) {
	inside := start.Add(time.Minute)
	off, warning := Record{Mode: ModeOff}, Record{Mode: ModeWarning}
	hard := hardWindow(false)
	exempt := hardWindow(false, "session.read", "session.write", "match.start", "economy.write")
	blockLogin := hardWindow(true, "session.read", "auth.login")
	for _, c := range []struct{ class, off, warning, hard, exempt, blockLogin string }{
		{"patch.read", Allow, Allow, Allow, Allow, Allow},
		{"auth.refresh", Allow, Allow, Allow, Allow, Allow},
		{"auth.login", Allow, Allow, Allow, Allow, Block},
		{"session.read", Allow, Warn, Block, Warn, Warn},
		{"session.write", Allow, Warn, Block, Warn, Block},
		{"match.start", Allow, Warn, Block, Warn, Block},
		{"economy.write", Allow, Warn, Block, Warn, Block},
		{"admin.read", Allow, Allow, Allow, Allow, Allow},
		{"internal", Allow, Allow, Allow, Allow, Allow},
	} {
		for name, rec := range map[string]Record{"off": off, "warning": warning, "hard": hard, "exempt": exempt, "block_login": blockLogin} {
			want := map[string]string{"off": c.off, "warning": c.warning, "hard": c.hard, "exempt": c.exempt, "block_login": c.blockLogin}[name]
			if got := Decide(rec, c.class, false, inside); got.Decision != want {
				t.Errorf("%s in %s = %s, want %s", c.class, name, got.Decision, want)
			}
		}
	}
	if d := Decide(hardWindow(true), "session.write", true, inside); d.Decision != Allow || d.Rule != RuleStaffBypass {
		t.Errorf("staff in a hard window = %+v, want staff_bypass", d)
	}
}

// R18 and R19: the effective mode is a function of the record and the clock.
func TestEffectiveMode(t *testing.T) {
	r := hardWindow(false)
	for at, want := range map[time.Time]string{
		start.Add(-11 * time.Minute): ModeOff,
		start.Add(-10 * time.Minute): ModeWarning, // warn_lead_seconds 600
		start.Add(-30 * time.Second): ModeWarning,
		start:                        ModeHard,
		end.Add(-30 * time.Second):   ModeHard,
		end:                          ModeOff,
	} {
		if got := EffectiveMode(r, at); got != want {
			t.Errorf("EffectiveMode at %s = %s, want %s", at.Format(time.TimeOnly), got, want)
		}
	}
	warn := r
	warn.Mode = ModeWarning
	if got := EffectiveMode(warn, start.Add(-5*time.Minute)); got != ModeOff {
		t.Errorf("a warning window has no lead (R19): %s", got)
	}
	if got := EffectiveMode(Record{Mode: ModeHard}, start); got != ModeHard {
		t.Errorf("hard with no window is hard now: %s", got)
	}
}

// R23 as the console uses it: unknown and never-gated classes are refused; the always
// exempt ones are accepted because they change nothing.
func TestCheckClasses(t *testing.T) {
	if p := CheckClasses([]string{"patch.read", "auth.refresh", "session.read", "match.result", "economy.write"}); len(p) != 0 {
		t.Fatalf("valid exemptions refused: %v", p)
	}
	p := CheckClasses([]string{"shop.buy", "admin.write", "internal"})
	if len(p) != 3 || !strings.Contains(p[0], "not a route class") || !strings.Contains(p[1], "never gated") {
		t.Fatalf("problems = %v", p)
	}
}

// R20 and R21.
func TestCheckWindow(t *testing.T) {
	now := start.Add(-time.Hour)
	if p := CheckWindow(start, end, now); len(p) != 0 {
		t.Fatalf("a good window refused: %v", p)
	}
	for name, c := range map[string]struct {
		s, e time.Time
		want string
	}{
		"sub-minute start": {start.Add(20 * time.Second), end, "starts_at must be a whole minute"},
		"sub-minute end":   {start, end.Add(20 * time.Second), "ends_at must be a whole minute"},
		"over 24 hours":    {start, start.Add(25 * time.Hour), "at most 24 hours"},
	} {
		if p := CheckWindow(c.s, c.e, now); len(p) == 0 || !strings.Contains(strings.Join(p, ";"), c.want) {
			t.Errorf("%s: %v, want %q", name, p, c.want)
		}
	}
	if p := CheckWindow(start, end, end.Add(2*time.Minute)); len(p) != 1 || !strings.Contains(p[0], "wholly in the past") {
		t.Errorf("a window in the past: %v", p)
	}
}

// R49: minted for a new window, kept across edits of the same window, given when named,
// and none while off.
func TestNoticeID(t *testing.T) {
	now := start.Add(-time.Hour)
	if named := NoticeID(Record{Mode: ModeOff}, hardWindow(false), now); named != "ntc_20261021_abc123" {
		t.Fatalf("a named id = %q, want it kept", named)
	}
	fresh := hardWindow(false)
	fresh.NoticeID = ""
	got := NoticeID(Record{Mode: ModeOff}, fresh, now)
	if !regexp.MustCompile(`^ntc_20261021_[0-9a-f]{6}$`).MatchString(got) {
		t.Fatalf("minted id = %q", got)
	}
	current := hardWindow(false)
	edit := hardWindow(true)
	edit.NoticeID = ""
	if id := NoticeID(current, edit, now); id != current.NoticeID {
		t.Fatalf("an edit of the same window changed the id: %q", id)
	}
	moved := edit
	s := start.Add(time.Hour)
	moved.StartsAt = &s
	if id := NoticeID(current, moved, now); id == current.NoticeID {
		t.Fatal("a new window kept the old id")
	}
	if id := NoticeID(current, Record{Mode: ModeOff}, now); id != "" {
		t.Fatalf("an off record carries %q", id)
	}
}

func TestRestrictionWriteExemptionAndPreviewID(t *testing.T) {
	off, warning, hard := Record{Mode: ModeOff}, Record{Mode: ModeWarning}, Record{Mode: ModeHard}
	hardLogin := Record{Mode: ModeHard, BlockLogin: true}
	if !RestrictsMore(off, warning) || !RestrictsMore(warning, hard) || !RestrictsMore(hard, hardLogin) {
		t.Fatal("closing more must count as restricting")
	}
	if RestrictsMore(hard, off) || RestrictsMore(hardLogin, hard) || RestrictsMore(hard, hard) {
		t.Fatal("loosening or no change must not need a preview")
	}
	if !AddsWriteExemption(hard, Record{ExemptClasses: []string{"session.write"}}) ||
		AddsWriteExemption(hard, Record{ExemptClasses: []string{"session.read"}}) {
		t.Fatal("only a new write-class exemption needs admin")
	}
	a, b := hardWindow(false, "x", "y"), hardWindow(false, "y", "x")
	b.NoticeID = "ntc_other"
	if PreviewID(a, 7) != PreviewID(b, 7) {
		t.Fatal("exemption order and the notice id must not change the preview id")
	}
	if PreviewID(a, 7) == PreviewID(a, 8) || PreviewID(a, 7) == PreviewID(hardWindow(true, "x", "y"), 7) {
		t.Fatal("a new base revision or a changed record must change the preview id")
	}
}

func TestBlockedBodyIsTheSpecShape(t *testing.T) {
	b := Blocked(hardWindow(false), 812)
	if b.Error.Code != "maintenance" || b.Error.Message != "Back at 09:30 UTC." || b.Error.Details.RetryAfter != 60 ||
		b.Error.Details.SnapshotRevision != 812 || b.Error.Details.NoticeID != "ntc_20261021_abc123" {
		t.Fatalf("body = %+v", b)
	}
}
