package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// Replay before publish (design/44 §5).
//
// A replay loads a draft — some of the economy's namespaces replaced, the rest as running now — and
// runs it and the running rules side by side over what the economy recorded in a window: the fact
// reports (fact_report), the grants and match loot (the stored results of the idempotency table) and
// the dedicated match reports (match_report). For every record it computes what each rule set would
// move, and it answers the totals per currency and item, and the records whose outcome differs.
//
// It is an estimate of the rules' first-order effect, not a ledger simulation, and the answer says
// so. It writes nothing and calls no hook. What it does not model:
//
//   - state: ceilings, trust budgets, offer limits, stack caps and copy limits depend on the order
//     and the balances of a live ledger, so they are not applied to either side;
//   - claims: a fact moves a track's progress, and a step pays only when a player claims it (or an
//     auto-claim step is crossed, which needs the stored progress), so a fact's effect is reported
//     as progress per track, and an entitlement trigger's as the class the mint would pay when
//     claimed;
//   - hooks: a hook is never called. Where the economy recorded a hook's decision for the same
//     record (hook_run), the decision is applied to both sides, bounded by each side's own amounts;
//     a hook bound only in the draft, or a record no decision was recorded for, is stubbed as
//     allow and counted in hooks_stubbed.
//
// Gacha rolls, shop purchases and store and web purchases are not replayed: their outcome is a
// random draw, a price the player saw, or a payment a store took (and a refund it gave), and
// replaying them against other rules would be a fiction.

// Replay limits.
const (
	ReplayDefaultWindow = 7 * 24 * time.Hour
	ReplayMaxWindow     = 30 * 24 * time.Hour // also how long fact reports are kept
	ReplayDefaultLimit  = 1000
	ReplayMaxLimit      = 10000
	replayMaxChanges    = 100
)

// ReplayRequest is one replay.
type ReplayRequest struct {
	// Draft replaces these namespaces' documents; the others stay as the running set has them. A
	// namespace mapped to an empty document is removed (an optional document can be dropped).
	Draft map[string]json.RawMessage `json:"draft"`
	// Since is the start of the window; zero means ReplayDefaultWindow ago.
	Since time.Time `json:"since"`
	// Limit bounds the records read per kind (facts, grants, match reports), newest first.
	Limit int `json:"limit"`
	// PlayerID narrows the replay to one player.
	PlayerID *uuid.UUID `json:"player_id,omitempty"`
}

// ReplayTotal is one unit's total over the window: a currency ("coin"), an item ("item:gem"), a
// track's progress ("progress:<track>") or an entitlement class owed ("entitlement:<class>").
type ReplayTotal struct {
	Unit    string `json:"unit"`
	Current int64  `json:"current"`
	Draft   int64  `json:"draft"`
	Delta   int64  `json:"delta"`
}

// ReplayChange is one record whose outcome differs between the two sets.
type ReplayChange struct {
	Kind     string            `json:"kind"` // fact, grant, match_report
	PlayerID uuid.UUID         `json:"player_id"`
	Key      string            `json:"key"`
	At       time.Time         `json:"at"`
	Current  map[string]int64  `json:"current"`
	Draft    map[string]int64  `json:"draft"`
	Notes    []string          `json:"notes,omitempty"`
	Hooks    map[string]string `json:"hooks,omitempty"` // hook -> recorded | stubbed, for the draft side
}

// ReplayResult is the answer.
type ReplayResult struct {
	CurrentRelease string    `json:"current_release"`
	Replaced       []string  `json:"replaced"`
	Since          time.Time `json:"since"`
	Until          time.Time `json:"until"`
	// Problems are the draft's load errors. When there are any, nothing was replayed: a draft
	// the economy would refuse to load is the first thing a replay reports.
	Problems     []string       `json:"problems,omitempty"`
	Records      map[string]int `json:"records"`
	Changed      int            `json:"changed"`
	Totals       []ReplayTotal  `json:"totals"`
	Changes      []ReplayChange `json:"changes"`
	HooksApplied int            `json:"hooks_recorded"`
	HooksStubbed int            `json:"hooks_stubbed"`
	Notes        []string       `json:"notes"`
}

// replayNotes is the fixed description of what a replay leaves out, carried in every answer so a
// reader of the numbers does not have to find the documentation.
var replayNotes = []string{
	"ceilings, trust budgets, offer limits, stack caps and copy limits are not applied to either side",
	"a fact's effect is progress per track and the classes its entitlement triggers would mint; steps are paid when claimed",
	"hooks are not called: a recorded decision for the same record is applied, otherwise the hook is stubbed as allow",
	"gacha rolls, shop purchases and store and web purchases (and their refunds) are not replayed",
}

// Replay runs the draft against the recorded window. It reads the database and writes nothing.
func (l *Ledger) Replay(ctx context.Context, req ReplayRequest) (ReplayResult, error) {
	cur := l.cur()
	now := l.now()
	res := ReplayResult{CurrentRelease: cur.Release(), Until: now, Records: map[string]int{}, Notes: replayNotes}

	docs := cur.Documents()
	for ns, body := range req.Draft {
		known := false
		for _, n := range rules.Namespaces() {
			known = known || n == ns
		}
		if !known {
			return ReplayResult{}, fmt.Errorf("%w: %q is not a namespace the economy reads (%s)",
				ledger.ErrInvalidRequest, ns, strings.Join(rules.Namespaces(), ", "))
		}
		if len(strings.TrimSpace(string(body))) == 0 || string(body) == "null" {
			delete(docs, ns)
		} else {
			docs[ns] = append([]byte(nil), body...)
		}
		res.Replaced = append(res.Replaced, ns)
	}
	sort.Strings(res.Replaced)

	since := req.Since
	if since.IsZero() {
		since = now.Add(-ReplayDefaultWindow)
	}
	if now.Sub(since) > ReplayMaxWindow {
		return ReplayResult{}, fmt.Errorf("%w: the window starts more than %s ago; fact reports are kept that long",
			ledger.ErrInvalidRequest, ReplayMaxWindow)
	}
	res.Since = since
	limit := req.Limit
	if limit <= 0 {
		limit = ReplayDefaultLimit
	}
	if limit > ReplayMaxLimit {
		return ReplayResult{}, fmt.Errorf("%w: limit is at most %d", ledger.ErrInvalidRequest, ReplayMaxLimit)
	}

	draft, err := rules.Load(docs, "draft", "replay")
	if err != nil {
		res.Problems = []string{err.Error()}
		res.Totals, res.Changes = []ReplayTotal{}, []ReplayChange{}
		return res, nil
	}

	r := replayer{l: l, ctx: ctx, cur: cur, draft: draft, totals: map[string]*ReplayTotal{}, res: &res}
	var player any
	if req.PlayerID != nil {
		player = req.PlayerID.String()
	}
	if err := r.facts(since, limit, player); err != nil {
		return ReplayResult{}, err
	}
	if err := r.grants(since, limit, player); err != nil {
		return ReplayResult{}, err
	}
	if err := r.matchReports(since, limit, player); err != nil {
		return ReplayResult{}, err
	}

	res.Totals = make([]ReplayTotal, 0, len(r.totals))
	for _, t := range r.totals {
		t.Delta = t.Draft - t.Current
		res.Totals = append(res.Totals, *t)
	}
	sort.Slice(res.Totals, func(i, j int) bool { return res.Totals[i].Unit < res.Totals[j].Unit })
	if res.Changes == nil {
		res.Changes = []ReplayChange{}
	}
	return res, nil
}

type replayer struct {
	l      *Ledger
	ctx    context.Context
	cur    *rules.Set
	draft  *rules.Set
	totals map[string]*ReplayTotal
	res    *ReplayResult
}

func (r *replayer) add(unit string, cur, draft int64) {
	if cur == 0 && draft == 0 {
		return
	}
	t, ok := r.totals[unit]
	if !ok {
		t = &ReplayTotal{Unit: unit}
		r.totals[unit] = t
	}
	t.Current += cur
	t.Draft += draft
}

// record folds one record's two outcomes into the totals and, when they differ, the changes.
func (r *replayer) record(kind string, player uuid.UUID, key string, at time.Time, cur, draft map[string]int64, notes []string, hookUse map[string]string) {
	r.res.Records[kind]++
	units := map[string]bool{}
	for u := range cur {
		units[u] = true
	}
	for u := range draft {
		units[u] = true
	}
	differs := false
	for u := range units {
		r.add(u, cur[u], draft[u])
		differs = differs || cur[u] != draft[u]
	}
	if !differs && len(notes) == 0 {
		return
	}
	r.res.Changed++
	if len(r.res.Changes) < replayMaxChanges {
		r.res.Changes = append(r.res.Changes, ReplayChange{Kind: kind, PlayerID: player, Key: key, At: at,
			Current: cur, Draft: draft, Notes: notes, Hooks: hookUse})
	}
}

// replayUnits is what a class pays, count times, as units.
func replayUnits(into map[string]int64, grants []rules.Granted, count int64) {
	for _, g := range grants {
		unit := g.Currency
		if g.Item != "" {
			unit = "item:" + g.Item
		}
		into[unit] += g.Amount * count
	}
}

// hookOutcome replays the bindings of one set at a point for one record: a recorded decision for a
// hook of the same name is applied, any other binding is stubbed as allow. The decisions are applied
// in binding order, as the live runner does.
func (r *replayer) hookOutcome(set *rules.Set, point hooks.Point, recorded map[string]hooks.Run, subject hooks.Subject, use map[string]string) hooks.Outcome {
	out := hooks.Outcome{Decision: hooks.Allow}
	for _, b := range set.Hooks(point) {
		applies := b.Applies(subject.Class)
		if point == hooks.AfterMatchResult {
			applies = len(b.Match) == 0
			for _, l := range subject.Lines {
				applies = applies || b.Applies(l.Class)
			}
		}
		if !applies {
			continue
		}
		run, ok := recorded[b.Name]
		if !ok {
			if use != nil {
				use[b.Name] = "stubbed"
				r.res.HooksStubbed++
			}
			continue
		}
		if use != nil {
			use[b.Name] = "recorded"
			r.res.HooksApplied++
		}
		switch run.Decision {
		case hooks.Deny:
			return hooks.Outcome{Decision: hooks.Deny, Hook: b.Name, Reason: run.Reason}
		case hooks.Modify:
			var m struct {
				Grants []hooks.Amount `json:"grants"`
				Lines  []hooks.Line   `json:"lines"`
			}
			_ = json.Unmarshal(run.Modified, &m)
			out = hooks.Outcome{Decision: hooks.Modify, Hook: b.Name, Grants: m.Grants, Lines: m.Lines}
		}
	}
	return out
}

func (r *replayer) recordedFor(point hooks.Point, player uuid.UUID, key string) (map[string]hooks.Run, error) {
	if r.l.hooks == nil || r.l.hooks.Store == nil {
		return map[string]hooks.Run{}, nil
	}
	hs, ok := r.l.hooks.Store.(*HookStore)
	if !ok {
		return map[string]hooks.Run{}, nil
	}
	return hs.RecordedFor(r.ctx, point, player, key)
}

// facts replays the recorded fact reports.
func (r *replayer) facts(since time.Time, limit int, player any) error {
	rows, err := r.l.db.Pool.Query(r.ctx, `
		SELECT player_id::text, key, fact, fields::text, received_at FROM fact_report
		WHERE received_at >= $1 AND ($2::uuid IS NULL OR player_id = $2::uuid)
		ORDER BY received_at DESC LIMIT $3`, since, player, limit)
	if err != nil {
		return fmt.Errorf("read fact reports: %w", err)
	}
	type rec struct {
		player uuid.UUID
		key    string
		fact   string
		fields map[string]json.RawMessage
		at     time.Time
	}
	var recs []rec
	for rows.Next() {
		var id, raw string
		var x rec
		if err := rows.Scan(&id, &x.key, &x.fact, &raw, &x.at); err != nil {
			rows.Close()
			return err
		}
		x.player, _ = uuid.Parse(id)
		_ = json.Unmarshal([]byte(raw), &x.fields)
		recs = append(recs, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range recs {
		var notes []string
		cur, curNote := factEffect(r.cur, x.player, x.fact, x.key, x.fields, x.at)
		draft, draftNote := factEffect(r.draft, x.player, x.fact, x.key, x.fields, x.at)
		if curNote != "" {
			notes = append(notes, "current: "+curNote)
		}
		if draftNote != "" {
			notes = append(notes, "draft: "+draftNote)
		}
		r.record("fact", x.player, x.key, x.at, cur, draft, notes, nil)
	}
	return nil
}

// factEffect is what one fact report does under a set: each listening track's contribution, and
// the class each entitlement trigger would mint. A report the set would refuse answers nothing and
// a note.
func factEffect(set *rules.Set, player uuid.UUID, fact, key string, fields map[string]json.RawMessage, at time.Time) (map[string]int64, string) {
	out := map[string]int64{}
	values, err := set.ValidateFact(fact, fields)
	if err != nil {
		return out, "refused: " + err.Error()
	}
	values = values.WithContext(player.String(), at)
	for _, t := range set.TracksForFact(fact) {
		if t.Term.Period(at) == "" || (t.When != nil && !t.When.Match(values)) {
			continue
		}
		if t.Streaks() {
			if t.Measure.Streak.Step(values) == rules.StreakContinue {
				out["progress:"+t.ID]++
			}
			continue
		}
		c, err := t.Measure.Contribution(values)
		if err != nil {
			return map[string]int64{}, fmt.Sprintf("refused: track %q: %v", t.ID, err)
		}
		out["progress:"+t.ID] += c
	}
	for _, t := range set.TriggersForFact(fact) {
		if !t.Matches(values) {
			continue
		}
		if pick, ok := t.ChooseFor(values, key); ok {
			out["entitlement:"+pick.Class]++
		}
	}
	return out, ""
}

// grants replays the class grants and match loot.
func (r *replayer) grants(since time.Time, limit int, player any) error {
	rows, err := r.l.db.Pool.Query(r.ctx, `
		SELECT player_id::text, key, op, result::text, created_at FROM idempotency
		WHERE op IN ('grant', 'loot') AND created_at >= $1 AND ($2::uuid IS NULL OR player_id = $2::uuid)
		ORDER BY created_at DESC LIMIT $3`, since, player, limit)
	if err != nil {
		return fmt.Errorf("read grants: %w", err)
	}
	type rec struct {
		player uuid.UUID
		key    string
		class  string
		at     time.Time
	}
	var recs []rec
	for rows.Next() {
		var id, op, raw string
		var x rec
		if err := rows.Scan(&id, &x.key, &op, &raw, &x.at); err != nil {
			rows.Close()
			return err
		}
		x.player, _ = uuid.Parse(id)
		var stored ledger.Result
		_ = json.Unmarshal([]byte(raw), &stored)
		x.class = stored.Class
		if x.class == "" {
			continue // a stored refusal or an empty row has nothing to replay
		}
		recs = append(recs, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range recs {
		recorded, err := r.recordedFor(hooks.BeforeGrant, x.player, x.key)
		if err != nil {
			return err
		}
		use := map[string]string{}
		cur, curNote := r.grantEffect(r.cur, x.class, recorded, nil)
		draft, draftNote := r.grantEffect(r.draft, x.class, recorded, use)
		var notes []string
		if curNote != "" {
			notes = append(notes, "current: "+curNote)
		}
		if draftNote != "" {
			notes = append(notes, "draft: "+draftNote)
		}
		if len(use) == 0 {
			use = nil
		}
		r.record("grant", x.player, x.key, x.at, cur, draft, notes, use)
	}
	return nil
}

func (r *replayer) grantEffect(set *rules.Set, class string, recorded map[string]hooks.Run, use map[string]string) (map[string]int64, string) {
	out := map[string]int64{}
	rc, ok := set.Class(class)
	if !ok {
		return out, fmt.Sprintf("refused: class %q is not configured", class)
	}
	o := r.hookOutcome(set, hooks.BeforeGrant, recorded, hooks.Subject{Class: class, Grants: amountsOf(rc.Grants)}, use)
	paid, err := applyGrantOutcome(rc, o)
	if err != nil {
		return out, err.Error()
	}
	replayUnits(out, paid.Grants, 1)
	return out, ""
}

// matchReports replays the dedicated match reports.
func (r *replayer) matchReports(since time.Time, limit int, player any) error {
	rows, err := r.l.db.Pool.Query(r.ctx, `
		SELECT match_id::text, player_id::text, requested::text, received_at FROM match_report
		WHERE received_at >= $1 AND ($2::uuid IS NULL OR player_id = $2::uuid)
		ORDER BY received_at DESC LIMIT $3`, since, player, limit)
	if err != nil {
		return fmt.Errorf("read match reports: %w", err)
	}
	type rec struct {
		match, player uuid.UUID
		lines         []ledger.MatchReportLine
		at            time.Time
	}
	var recs []rec
	for rows.Next() {
		var m, p, raw string
		var x rec
		if err := rows.Scan(&m, &p, &raw, &x.at); err != nil {
			rows.Close()
			return err
		}
		x.match, _ = uuid.Parse(m)
		x.player, _ = uuid.Parse(p)
		_ = json.Unmarshal([]byte(raw), &x.lines)
		recs = append(recs, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, x := range recs {
		recorded, err := r.recordedFor(hooks.AfterMatchResult, x.player, x.match.String())
		if err != nil {
			return err
		}
		use := map[string]string{}
		cur, curNote := r.matchEffect(r.cur, x.match, x.lines, recorded, nil)
		draft, draftNote := r.matchEffect(r.draft, x.match, x.lines, recorded, use)
		var notes []string
		if curNote != "" {
			notes = append(notes, "current: "+curNote)
		}
		if draftNote != "" {
			notes = append(notes, "draft: "+draftNote)
		}
		if len(use) == 0 {
			use = nil
		}
		r.record("match_report", x.player, x.match.String(), x.at, cur, draft, notes, use)
	}
	return nil
}

func (r *replayer) matchEffect(set *rules.Set, match uuid.UUID, lines []ledger.MatchReportLine, recorded map[string]hooks.Run, use map[string]string) (map[string]int64, string) {
	out := map[string]int64{}
	hl := make([]hooks.Line, 0, len(lines))
	for _, l := range lines {
		hl = append(hl, hooks.Line{Class: l.Class, Count: l.Count})
	}
	o := r.hookOutcome(set, hooks.AfterMatchResult, recorded, hooks.Subject{MatchID: match.String(), Lines: hl}, use)
	paid, err := applyMatchOutcome(lines, o)
	if err != nil {
		return out, err.Error()
	}
	var notes []string
	for _, l := range paid {
		rc, ok := set.Class(l.Class)
		if !ok {
			notes = append(notes, fmt.Sprintf("class %q is not configured; its line pays nothing", l.Class))
			continue
		}
		replayUnits(out, rc.Grants, l.Count)
	}
	return out, strings.Join(notes, "; ")
}
