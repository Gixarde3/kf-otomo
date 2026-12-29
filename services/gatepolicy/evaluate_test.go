package gatepolicy

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
)

var (
	start = time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)
	end   = start.Add(30 * time.Minute)
	in    = start.Add(5 * time.Minute)
)

func window(mode string, blockLogin bool, exempt ...string) Maintenance {
	s, e := start, end
	return Maintenance{Mode: mode, BlockLogin: blockLogin, StartsAt: &s, EndsAt: &e, WarnLeadSeconds: 600, ExemptClasses: exempt,
		Notice: Notice{ID: "ntc_20261021_abc123", Title: map[string]string{"default": "Scheduled maintenance"},
			Message: map[string]string{"default": "We are back at 09:30 UTC.", "ja": "09:30 UTC に再開します。"}}}
}

func block(t *testing.T) *clientgate.ClientUpdate {
	t.Helper()
	cu, fe := clientgate.Validate(json.RawMessage(`{"latest_version":"1.4.2","min_version":{"default":"1.4.0","ios":"1.3.9"},
		"launcher":"custom","action":{"type":"url","url":"https://downloads.example.com/game"},
		"message":{"default":"Update to keep playing."},"support_url":null,"store_links":{},"steam_appid":null}`))
	if fe != nil {
		t.Fatal(fe)
	}
	return cu
}

func gated(t *testing.T, m Maintenance) Snapshot {
	return Snapshot{Schema: 1, Revision: 812, Maintenance: m,
		Update: Update{Channels: map[string]Channel{"live": {ReleaseID: 42, MinClientVersion: "1.4.0", ClientUpdate: block(t)}}}}
}

func facts(class Class, version string) Facts {
	return Facts{Class: class, Channel: "live", Platform: "windows", ClientVersion: version, Now: in}
}

// TestPrecedenceIsR31 walks the six steps in order, each with the step above it not
// applying. Hard maintenance outranks the update gate and warning does not (R32).
func TestPrecedenceIsR31(t *testing.T) {
	hard := gated(t, window(ModeHard, false))
	warning := gated(t, window(ModeWarning, false))
	off := gated(t, Maintenance{Mode: ModeOff})
	staff := facts(ClassSessionWrite, "1.0.0")
	staff.Staff = true

	cases := []struct {
		name   string
		s      Snapshot
		f      Facts
		kind   Kind
		reason Reason
		rule   string
	}{
		{"1 patch.read in a hard window, below the minimum", hard, facts(ClassPatchRead, "1.0.0"), Allow, "", RuleAlwaysExempt},
		{"1 admin.write", hard, facts(ClassAdminWrite, ""), Allow, "", RuleAlwaysExempt},
		{"1 internal", hard, facts(ClassInternal, ""), Allow, "", RuleAlwaysExempt},
		{"2 staff", hard, staff, Allow, "", RuleStaffBypass},
		{"3 hard outranks the update gate", hard, facts(ClassSessionWrite, "1.0.0"), Block, ReasonMaintenance, RuleHardMaintenance},
		{"4 below the minimum", off, facts(ClassSessionWrite, "1.3.8"), Block, ReasonClientOutdated, RuleClientOutdated},
		{"4 no version header", off, facts(ClassSessionWrite, ""), Block, ReasonClientOutdated, RuleClientOutdated},
		{"4 outranks warning: no notice on a 426", warning, facts(ClassSessionWrite, "1.3.8"), Block, ReasonClientOutdated, RuleClientOutdated},
		{"5 warning", warning, facts(ClassSessionWrite, "1.4.0"), Warn, ReasonMaintenance, RuleWarning},
		{"6 allow", off, facts(ClassSessionWrite, "1.4.0"), Allow, "", RuleAllow},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := Evaluate(c.s, c.f)
			if d.Kind != c.kind || d.Reason != c.reason || d.Rule != c.rule {
				t.Fatalf("got %s/%s/%s, want %s/%s/%s", d.Kind, d.Reason, d.Rule, c.kind, c.reason, c.rule)
			}
			if d.Reason == ReasonClientOutdated && d.Notice != nil {
				t.Fatal("a 426 carries a notice (R32)")
			}
		})
	}
}

// TestARefreshRunsTheUpdateCheckButNotMaintenance is R37: auth.refresh is never blocked by
// maintenance, and a refresh is a client request too.
func TestARefreshRunsTheUpdateCheckButNotMaintenance(t *testing.T) {
	s := gated(t, window(ModeHard, true))
	if d := Evaluate(s, facts(ClassAuthRefresh, "1.4.0")); d.Kind != Allow {
		t.Fatalf("current client in a hard window: %+v", d)
	}
	if d := Evaluate(s, facts(ClassAuthRefresh, "1.3.8")); d.Kind != Block || d.Reason != ReasonClientOutdated {
		t.Fatalf("outdated client: %+v", d)
	}
}

// TestLoginFollowsBlockLogin is R22 and the §8 table: a hard window lets a player log in
// to read the notice unless block_login is set, and an exemption does not outrank it.
func TestLoginFollowsBlockLogin(t *testing.T) {
	cases := []struct {
		name string
		m    Maintenance
		kind Kind
	}{
		{"hard", window(ModeHard, false), Allow},
		{"hard, block_login", window(ModeHard, true), Block},
		{"hard, block_login, exempt", window(ModeHard, true, "auth.login"), Block},
		{"warning, never warned", window(ModeWarning, false), Allow},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if d := Evaluate(gated(t, c.m), facts(ClassAuthLogin, "1.4.0")); d.Kind != c.kind {
				t.Fatalf("got %+v", d)
			}
		})
	}
}

// TestAnExemptClassIsWarnedInAHardWindow is R24: exemption from blocking is not exemption
// from telling the player. It carries the notice, and still meets the update gate.
func TestAnExemptClassIsWarnedInAHardWindow(t *testing.T) {
	s := gated(t, window(ModeHard, false, "session.read"))
	d := Evaluate(s, facts(ClassSessionRead, "1.4.0"))
	if d.Kind != Warn || d.Notice == nil || d.Notice.ID != "ntc_20261021_abc123" {
		t.Fatalf("got %+v", d)
	}
	if d := Evaluate(s, facts(ClassSessionRead, "1.3.8")); d.Kind != Block || d.Reason != ReasonClientOutdated {
		t.Fatalf("outdated, exempt: %+v", d)
	}
}

// TestEffectiveModeIsAPureFunctionOfTheClock is R18 at each boundary.
func TestEffectiveModeIsAPureFunctionOfTheClock(t *testing.T) {
	hard := window(ModeHard, false)
	warning := window(ModeWarning, false)
	cases := []struct {
		name string
		m    Maintenance
		at   time.Time
		want string
	}{
		{"before the lead", hard, start.Add(-11 * time.Minute), ModeOff},
		{"at the lead", hard, start.Add(-10 * time.Minute), ModeWarning},
		{"just before the start", hard, start.Add(-time.Minute), ModeWarning},
		{"at the start", hard, start, ModeHard},
		{"just before the end", hard, end.Add(-time.Minute), ModeHard},
		{"at the end", hard, end, ModeOff},
		{"a warning window has no lead (R19)", warning, start.Add(-5 * time.Minute), ModeOff},
		{"inside a warning window", warning, in, ModeWarning},
		{"no window", Maintenance{Mode: ModeHard}, start, ModeHard},
		{"off", Maintenance{Mode: ModeOff}, start, ModeOff},
		{"a zero record is off", Maintenance{}, start, ModeOff},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EffectiveMode(c.m, c.at); got != c.want {
				t.Fatalf("got %s, want %s", got, c.want)
			}
		})
	}
}

// TestNoClientUpdateMeansNoGate is R5 and R11: null is no gate, but a release's
// min_client_version still gates the default platform, and a channel with no entry and a
// missing version pass.
func TestNoClientUpdateMeansNoGate(t *testing.T) {
	off := Maintenance{Mode: ModeOff}
	bare := Snapshot{Maintenance: off, Update: Update{Channels: map[string]Channel{"live": {ReleaseID: 7}}}}
	if d := Evaluate(bare, facts(ClassSessionRead, "")); d.Kind != Allow {
		t.Fatalf("no block, no minimum: %+v", d)
	}
	legacy := Snapshot{Maintenance: off, Update: Update{Channels: map[string]Channel{"live": {ReleaseID: 7, MinClientVersion: "1.2.0"}}}}
	if d := Evaluate(legacy, facts(ClassSessionRead, "1.1.0")); d.Kind != Block || d.Update != nil {
		t.Fatalf("R11: %+v", d)
	}
	none := Snapshot{Maintenance: off}
	if d := Evaluate(none, facts(ClassSessionRead, "")); d.Kind != Allow || d.Check != clientgate.ResultUnchecked {
		t.Fatalf("no channel: %+v", d)
	}
}

func operator(platform, version string, enforce bool) OperatorGate {
	url := "https://store.example.com/game"
	return OperatorGate{Channel: "live", Platform: platform, MinVersion: version, StoreURL: &url,
		Message: map[string]string{"default": "Operator says update."}, Enforce: enforce}
}

// TestTheOperatorGateIsTheStricterOfTheTwo is the rule the snapshot leaves to the
// evaluator (OG-9): an enforcing gate above the release's minimum wins, with its own
// message and link, and one below it changes nothing.
func TestTheOperatorGateIsTheStricterOfTheTwo(t *testing.T) {
	s := gated(t, Maintenance{Mode: ModeOff})
	s.Update.Gates = []OperatorGate{operator("windows", "1.5.0", true)}
	d := Evaluate(s, facts(ClassSessionWrite, "1.4.2"))
	if d.Kind != Block || d.Need != "1.5.0" || d.Outdated == nil {
		t.Fatalf("stricter gate: %+v", d)
	}
	if d.Outdated.Message != "Operator says update." || d.Update.Action.URL != "https://store.example.com/game" {
		t.Fatalf("the 426 should be the operator's: %+v", d.Outdated)
	}
	if d.Outdated.Details.ReleaseID != 42 || d.Outdated.Details.Latest != "1.5.0" {
		t.Fatalf("details: %+v", d.Outdated.Details)
	}

	s.Update.Gates = []OperatorGate{operator("windows", "1.2.0", true)}
	if d := Evaluate(s, facts(ClassSessionWrite, "1.4.0")); d.Kind != Allow {
		t.Fatalf("a lower gate must not open or close anything: %+v", d)
	}
	if d := Evaluate(s, facts(ClassSessionWrite, "1.3.0")); d.Kind != Block || d.Need != "1.4.0" {
		t.Fatalf("the release's minimum stands: %+v", d)
	}
}

// TestAnOperatorGateThatDoesNotEnforceRefusesNothing is Gate.Enforce: false states a
// minimum the client may ignore.
func TestAnOperatorGateThatDoesNotEnforceRefusesNothing(t *testing.T) {
	s := gated(t, Maintenance{Mode: ModeOff})
	s.Update.Gates = []OperatorGate{operator("windows", "9.0.0", false), operator("default", "9.0.0", false)}
	if d := Evaluate(s, facts(ClassSessionWrite, "1.4.2")); d.Kind != Allow {
		t.Fatalf("got %+v", d)
	}
}

// TestAnOperatorGateMatchesItsOwnSlugThenDefault covers a platform outside the closed
// vocabulary, which is the operator's to name, and a gate on another channel.
func TestAnOperatorGateMatchesItsOwnSlugThenDefault(t *testing.T) {
	s := Snapshot{Maintenance: Maintenance{Mode: ModeOff}, Update: Update{Gates: []OperatorGate{
		operator("default", "2.0.0", true), operator("steamdeck", "3.0.0", true),
		{Channel: "dev", Platform: "default", MinVersion: "9.0.0", Enforce: true}}}}

	f := facts(ClassSessionWrite, "2.5.0")
	f.Platform = "SteamDeck"
	if d := Evaluate(s, f); d.Kind != Block || d.Need != "3.0.0" {
		t.Fatalf("own slug: %+v", d)
	}
	f.Platform = "linux"
	if d := Evaluate(s, f); d.Kind != Allow {
		t.Fatalf("default gate, version above it: %+v", d)
	}
	f.ClientVersion = "1.0.0"
	d := Evaluate(s, f)
	if d.Kind != Block || d.Need != "2.0.0" {
		t.Fatalf("default gate: %+v", d)
	}
	if d.Update == nil || d.Update.Action.Type != "url" {
		t.Fatalf("a gate with no release block still renders a block: %+v", d.Update)
	}
}

// TestClassesMatchTheSpec holds the vocabulary to §9's table.
func TestClassesMatchTheSpec(t *testing.T) {
	var got []string
	for _, c := range Classes {
		got = append(got, c.Name)
	}
	want := []string{"patch.read", "auth.login", "auth.refresh", "session.boot", "session.read", "session.write",
		"match.start", "match.result", "economy.read", "economy.write", "diagnostics.upload", "telemetry.write",
		"admin.read", "admin.write", "internal"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

// TestEvaluateIsDeterministic is R30: the same inputs give the same decision, and the
// inputs are not written to.
func TestEvaluateIsDeterministic(t *testing.T) {
	s := gated(t, window(ModeHard, false, "session.read"))
	before, _ := json.Marshal(s)
	first := Evaluate(s, facts(ClassSessionRead, "1.3.8"))
	second := Evaluate(s, facts(ClassSessionRead, "1.3.8"))
	if first.Kind != second.Kind || first.Rule != second.Rule || first.Need != second.Need {
		t.Fatalf("%+v != %+v", first, second)
	}
	after, _ := json.Marshal(s)
	if string(before) != string(after) {
		t.Fatal("Evaluate wrote to its snapshot")
	}
}

// TestBlockedRendersForTheLocale is R33: the message is the highest-q tag the record has,
// else its default.
func TestBlockedRendersForTheLocale(t *testing.T) {
	m := window(ModeHard, false)
	if b := Blocked(m, 812, "ja;q=0.9,en;q=0.5"); b.Error.Message != "09:30 UTC に再開します。" {
		t.Fatalf("got %q", b.Error.Message)
	}
	b := Blocked(m, 812, "")
	if b.Error.Message != "We are back at 09:30 UTC." || b.Error.Code != "maintenance" {
		t.Fatalf("got %+v", b.Error)
	}
	if d := b.Error.Details; d.SnapshotRevision != 812 || d.RetryAfter != 60 || d.NoticeID != "ntc_20261021_abc123" {
		t.Fatalf("details %+v", d)
	}
	if b := Blocked(Maintenance{}, 1, ""); b.Error.Message != "The service is closed for maintenance." {
		t.Fatalf("got %q", b.Error.Message)
	}
}

// TestParseSnapshotReadsWhatOpsWrites uses the body shape of §6 with ops's own null and
// `{}` spellings, and refuses what it cannot trust.
func TestParseSnapshotReadsWhatOpsWrites(t *testing.T) {
	raw := `{"schema":1,"revision":812,"server_time":"2026-10-21T09:04:11Z",
	 "maintenance":{"revision":47,"mode":"hard","block_login":true,"starts_at":"2026-10-21T09:00:00Z","ends_at":"2026-10-21T09:30:00Z",
	   "warn_lead_seconds":600,"exempt_classes":["match.result"],"notice":{"id":null,"title":{},"message":{}},
	   "updated_by":"x","updated_at":"2026-10-21T08:10:04Z"},
	 "update":{"channels":{"live":{"release_id":42,"manifest_etag":"\"9f\"","synced_at":"2026-10-21T09:04:02Z","min_client_version":"1.4.0","client_update":null,"later":1}},
	   "gates":[{"channel":"live","platform":"ios","min_version":"1.0.0","store_url":null,"message":{},"enforce":true}]},
	 "later":true}`
	s, err := ParseSnapshot([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if s.Revision != 812 || s.Maintenance.Mode != ModeHard || s.Maintenance.Notice.ID != "" ||
		s.Update.Channels["live"].ClientUpdate != nil || len(s.Update.Gates) != 1 {
		t.Fatalf("got %+v", s)
	}
	for name, body := range map[string]string{
		"not json": `{`, "wrong schema": `{"schema":2,"revision":1}`, "no revision": `{"schema":1}`,
	} {
		if _, err := ParseSnapshot([]byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestEffectiveUntilIsTheNextChange is the instant the effective mode next changes, for
// the console's status (06-admin-webui §7.2): the browser shows it and never computes it.
func TestEffectiveUntilIsTheNextChange(t *testing.T) {
	hard := window(ModeHard, false) // lead 600 s: warning from 08:50, hard 09:00 to 09:30
	warnFrom := start.Add(-10 * time.Minute)
	for _, c := range []struct {
		name string
		m    Maintenance
		at   time.Time
		want *time.Time
	}{
		{"off", Maintenance{Mode: ModeOff}, in, nil},
		{"hard with no window lasts until changed", Maintenance{Mode: ModeHard}, in, nil},
		{"before the lead", hard, start.Add(-time.Hour), &warnFrom},
		{"in the lead", hard, start.Add(-5 * time.Minute), &start},
		{"in the window", hard, in, &end},
		{"after the window", hard, end.Add(time.Minute), nil},
		{"a warning window has no lead", window(ModeWarning, false), start.Add(-time.Hour), &start},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := EffectiveUntil(c.m, c.at)
			if (got == nil) != (c.want == nil) || (got != nil && !got.Equal(*c.want)) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
			if got != nil && EffectiveMode(c.m, *got) == EffectiveMode(c.m, c.at) {
				t.Fatalf("the mode at %v is still %s", got, EffectiveMode(c.m, c.at))
			}
		})
	}
}
