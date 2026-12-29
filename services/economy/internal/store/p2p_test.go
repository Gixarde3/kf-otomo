package store_test

import (
	"encoding/json"
	"strings"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// Peer-hosted matches: the developer's economy.trust p2p_host policy decides what reports pay.

func p2pTrustDoc(trust string) string {
	return `{
  "mode": "enforce",
  "classes": {
    "mission.single": {"max_per_match": 1},
    "loot.a":         {"max_per_match": 30},
    "loot.b":         {"max_per_match": 30}
  },
  "p2p_host": {
    "trust": "` + trust + `",
    "settle_after": "0s",
    "facts": {"loot.pickup": {"class": "loot.{resource}", "count": "amount", "max_count": 2, "max_per_match": 5}},
    "outcome": {"results": ["completed"], "classes_field": "reward_classes",
                "allowed_classes": ["mission.*"], "refuse_if": {"debug_commands": "1"}}
  }
}`
}

type p2pMatch struct {
	e          *econ
	match      uuid.UUID
	host, peer uuid.UUID
}

func newP2PMatch(t *testing.T, trust string) *p2pMatch {
	e, _ := newTrustEcon(t, p2pTrustDoc(trust))
	return &p2pMatch{e: e, match: newID(), host: newID(), peer: newID()}
}

func (m *p2pMatch) report(t *testing.T, who uuid.UUID, role string, lines ...store.P2PReportLine) store.P2PReportResult {
	t.Helper()
	res, err := m.e.ledger.RecordP2PReport(m.e.ctx, store.P2PReportInput{MatchID: m.match, Reporter: who, Role: role, Lines: lines})
	if err != nil {
		t.Fatalf("RecordP2PReport: %v", err)
	}
	return res
}

func pickup(key, resource string, amount int) store.P2PReportLine {
	b, _ := json.Marshal(map[string]any{"name": "loot.pickup", "key": key, "fields": map[string]any{"resource": resource, "amount": amount}})
	return store.P2PReportLine{Key: key, Kind: "fact", Body: b}
}

func (m *p2pMatch) outcome(result string, fields map[string]string) store.P2PReportLine {
	b, _ := json.Marshal(map[string]any{"run_id": "r1", "result": result, "fields": fields, "participants": []map[string]any{
		{"player_id": m.host.String(), "present": true}, {"player_id": m.peer.String(), "present": true}}})
	return store.P2PReportLine{Key: "outcome:r1", Kind: "outcome", Body: b}
}

// end records the roster as the matchmaker does when the match ends, then settles it.
func (m *p2pMatch) end(t *testing.T, ruleSet func() *rules.Set) store.P2PSettlement {
	t.Helper()
	for _, p := range []uuid.UUID{m.host, m.peer} {
		if err := m.e.db.ObserveMatch(m.e.ctx, store.MatchClaim{MatchID: m.match, PlayerID: p, Source: "test", Origin: "p2p_host", HostPlayer: m.host}); err != nil {
			t.Fatalf("ObserveMatch: %v", err)
		}
	}
	due, err := m.e.ledger.DueP2PMatches(m.e.ctx, 0, 10)
	if err != nil || len(due) != 1 || due[0] != m.match {
		t.Fatalf("DueP2PMatches = %v, %v", due, err)
	}
	res, err := m.e.ledger.SettleP2P(m.e.ctx, ruleSet(), m.match)
	if err != nil {
		t.Fatalf("SettleP2P: %v", err)
	}
	if again, _ := m.e.ledger.DueP2PMatches(m.e.ctx, 0, 10); len(again) != 0 {
		t.Fatalf("a settled match is due again: %v", again)
	}
	return res
}

func loadSet(t *testing.T, trust string) func() *rules.Set {
	set, err := rules.Load(map[string][]byte{rules.NamespaceRules: []byte(trustTestRules), rules.NamespaceTrust: []byte(p2pTrustDoc(trust))}, "1", "config")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	return func() *rules.Set { return set }
}

// TestP2PTrustPlayers: each player is believed about their own pickups (capped by the rule), the
// host about the outcome, and a class the host names outside allowed_classes is not paid.
func TestP2PTrustPlayers(t *testing.T) {
	m := newP2PMatch(t, "players")
	// Before the match ends the roster is unknown: everything is kept.
	if r := m.report(t, m.peer, "peer", pickup("k1", "a", 1), pickup("k2", "a", 2), pickup("k3", "b", 9), pickup("k4", "a", 2)); r.Status != "accepted" || r.Accepted != 4 {
		t.Fatalf("peer report = %+v", r)
	}
	if r := m.report(t, m.peer, "peer", pickup("k1", "a", 1)); r.Replayed != 1 || r.Accepted != 0 {
		t.Fatalf("replay = %+v", r)
	}
	m.report(t, m.host, "host", m.outcome("completed", map[string]string{"reward_classes": "mission.single,extra.kit"}))

	res := m.end(t, loadSet(t, "players"))
	if res.Trust != "players" || len(res.Players) != 2 {
		t.Fatalf("settlement = %+v", res)
	}
	// peer: the rule caps loot.pickup at 5 per player per match across resources: a 1 + a 2 + b 2
	// (9 clamped to max_count 2) = 5, so the last a pickup pays nothing. Plus mission.single 15.
	if got := m.e.held(t, m.peer, "essence_a"); got != 3+15 {
		t.Errorf("peer essence_a = %d, want 18", got)
	}
	if got := m.e.held(t, m.peer, "essence_b"); got != 2 {
		t.Errorf("peer essence_b = %d, want 2 (max_count)", got)
	}
	if got := m.e.held(t, m.host, "essence_a"); got != 15 {
		t.Errorf("host essence_a = %d, want 15", got)
	}
	if got := m.e.held(t, m.host, "essence_b"); got != 0 {
		t.Errorf("host got extra.kit (%d essence_b): the host may only name allowed classes", got)
	}
	if !strings.Contains(strings.Join(res.Ignored, ";"), "extra.kit") {
		t.Errorf("ignored = %v", res.Ignored)
	}
	// After settlement a report is kept and answered late.
	if r := m.report(t, m.peer, "peer", pickup("k9", "a", 1)); r.Status != "late" {
		t.Errorf("late report status = %q", r.Status)
	}
}

// TestP2PTrustHost: only the host is believed; the peer's own facts pay nothing.
func TestP2PTrustHost(t *testing.T) {
	m := newP2PMatch(t, "host")
	m.report(t, m.peer, "peer", pickup("k1", "a", 2))
	m.report(t, m.host, "host", pickup("h1", "a", 2), m.outcome("completed", map[string]string{"reward_classes": "mission.single"}))
	m.end(t, loadSet(t, "host"))
	if got := m.e.held(t, m.peer, "essence_a"); got != 15 {
		t.Errorf("peer essence_a = %d, want 15 (outcome only)", got)
	}
	if got := m.e.held(t, m.host, "essence_a"); got != 15+2 {
		t.Errorf("host essence_a = %d, want 17 (outcome + own fact)", got)
	}
}

// TestP2PTrustNoneAndRefusals: none pays nothing; a refuse_if field voids the whole match;
// a failed result pays no outcome classes.
func TestP2PTrustNoneAndRefusals(t *testing.T) {
	m := newP2PMatch(t, "none")
	m.report(t, m.peer, "peer", pickup("k1", "a", 1))
	m.report(t, m.host, "host", m.outcome("completed", map[string]string{"reward_classes": "mission.single"}))
	if res := m.end(t, loadSet(t, "none")); res.Skipped == "" || len(res.Players) != 0 {
		t.Fatalf("trust none settled %+v", res)
	}

	d := newP2PMatch(t, "players")
	d.report(t, d.peer, "peer", pickup("k1", "a", 1))
	d.report(t, d.host, "host", d.outcome("completed", map[string]string{"reward_classes": "mission.single", "debug_commands": "1"}))
	if res := d.end(t, loadSet(t, "players")); res.Refused == "" || d.e.held(t, d.peer, "essence_a") != 0 {
		t.Fatalf("debug match paid: %+v", res)
	}

	f := newP2PMatch(t, "players")
	f.report(t, f.host, "host", f.outcome("failed", map[string]string{"reward_classes": "mission.single"}))
	f.end(t, loadSet(t, "players"))
	if f.e.held(t, f.host, "essence_a") != 0 {
		t.Fatalf("a failed run paid outcome classes")
	}
}

// TestP2PRosterChecks: once the roster is known, a stranger's report and a dedicated match's
// reports are rejected; a stranger who reported earlier is ignored at settlement; only the
// host's outcome counts.
func TestP2PRosterChecks(t *testing.T) {
	m := newP2PMatch(t, "players")
	stranger := newID()
	m.report(t, stranger, "peer", pickup("s1", "a", 1))
	// A peer claiming to be host cannot pay the outcome.
	m.report(t, m.peer, "host", m.outcome("completed", map[string]string{"reward_classes": "mission.single"}))
	m.end(t, loadSet(t, "players"))
	if m.e.held(t, stranger, "essence_a") != 0 || m.e.held(t, m.peer, "essence_a") != 0 {
		t.Fatalf("a stranger or a fake host was paid")
	}
	if r := m.report(t, stranger, "peer", pickup("s2", "a", 1)); r.Status != "rejected" || !strings.HasPrefix(r.Detail, "not_in_match") {
		t.Fatalf("stranger after roster = %+v", r)
	}

	d := newP2PMatch(t, "players")
	d.e.observe(t, d.match, d.peer, "dedicated")
	if r := d.report(t, d.peer, "peer", pickup("x", "a", 1)); r.Status != "rejected" || !strings.HasPrefix(r.Detail, "not_p2p") {
		t.Fatalf("dedicated match report = %+v", r)
	}
}

// TestP2PPolicyValidation: the document is the developer's, and a mistake is a load failure.
func TestP2PPolicyValidation(t *testing.T) {
	for name, doc := range map[string]string{
		"bad trust":         `{"p2p_host":{"trust":"everyone"}}`,
		"undeclared class":  `{"p2p_host":{"trust":"players","facts":{"x":{"class":"nope"}}}}`,
		"field, no allowed": `{"p2p_host":{"trust":"players","outcome":{"classes_field":"c"}}}`,
		"bad result":        `{"p2p_host":{"trust":"players","outcome":{"results":["won"]}}}`,
	} {
		if _, err := rules.Load(map[string][]byte{rules.NamespaceRules: []byte(trustTestRules), rules.NamespaceTrust: []byte(doc)}, "1", "config"); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	set, err := rules.Load(map[string][]byte{rules.NamespaceRules: []byte(trustTestRules), rules.NamespaceTrust: []byte(`{"mode":"observe"}`)}, "1", "config")
	if err != nil || set.Trust().P2P().Trust != rules.P2PTrustNone || set.Trust().P2P().Pays() {
		t.Fatalf("a document without p2p_host must mean trust none: %v", err)
	}
}
