package rules

import (
	"fmt"
	"sort"
	"time"
)

// tasksDocument is the economy.tasks namespace.
type tasksDocument struct {
	// Facts declares the facts a game server may report, with their typed field schemas. A track
	// names one of these with `on`.
	Facts  map[string]factDocument `json:"facts"`
	Tracks []Track                 `json:"tracks"`
}

// The term kinds a track can reset on. A term is what turns one counter into a daily mission, a
// weekly mission and a lifetime mission without three mechanisms: the counter is the same, the
// period is different, and a claim is keyed by the period.
const (
	// TermLifetime never resets: the period is "all".
	TermLifetime = "lifetime"
	// TermDaily resets at ResetHour UTC every day.
	TermDaily = "daily"
	// TermWeekly resets at ResetHour UTC every Monday.
	TermWeekly = "weekly"
	// TermWindow is a fixed window: the period is the window itself, and progress made outside
	// it does not count.
	TermWindow = "window"
)

// How a report moves a counter. A counter is one number per (player, period) either way; the mode
// is what that number means, and it is the difference between a total and a present state.
const (
	// ModeCumulative adds each reported delta, so the counter is "how much, ever". Every track
	// written before this field existed is one, which is why it is the default.
	ModeCumulative = "cumulative"
	// ModeGauge sets the counter to each reported value and keeps a high-water mark beside it, so
	// the counter is "how much, now" and its peak is "how much, at best". A current run length is a gauge:
	// it falls to 0 on a loss, and the achievement is having reached 5.
	ModeGauge = "gauge"
)

// Track is one progress path: the trigger it listens to, the condition a report must meet, what
// one matching report contributes, the term it resets on, and the steps that pay out as the value
// climbs.
//
// The trigger is either `on` — a declared fact — or the legacy `counter`, which is sugar for the
// fact `counter.<name>.advanced` with `measure: {"sum": "value"}` and, when the counter is a gauge,
// is set rather than added to (counter_mode). Exactly one of the two is set; a loaded track always
// has On and Measure filled, so the evaluator has one shape to read.
//
// This is the generic form of a mission, a quest, a battle pass row or an achievement — the
// service knows none of those words. What pays is a reward class named in the rules document, so
// the amounts stay in one place and the ledger stays the only thing that moves value.
type Track struct {
	ID string `json:"id"`
	// Counter is the legacy trigger: progress reported through POST /internal/economy/progress.
	Counter string `json:"counter,omitempty"`
	// On is the declared fact this track listens to.
	On string `json:"on,omitempty"`
	// When is the condition over the fact's fields a report must satisfy. Nil means every report
	// of the fact counts.
	When *Condition `json:"when,omitempty"`
	// Measure is what one matching report contributes. Nil means {"count": 1}.
	Measure *Measure `json:"measure,omitempty"`
	// CounterMode says how a report moves the counter this track listens to: ModeCumulative adds
	// a delta, ModeGauge sets a value. It belongs to a counter track — a fact track accumulates a
	// row of its own and has no mode — but it is validated on every track so a typo is refused
	// wherever it appears. Empty means cumulative, so a document written before the field existed
	// keeps its meaning. Every track on one counter must agree on it — a counter cannot be both
	// added to and set — and loadTasksDocument refuses a document where they do not.
	CounterMode string `json:"counter_mode"`
	Term        Term   `json:"term"`
	Steps       []Step `json:"steps"`
	// Repeat allows the last step to be claimed again, restarting the ladder, which is what a
	// lifetime chain with a loop count is. A claim is keyed by its period and its repetition in
	// the progress_claim row, not by the caller's key, so a replayed claim still pays once.
	Repeat bool `json:"repeat"`
	// AutoClaim pays a step's reward class in the report that moves the track past the step's
	// target, instead of waiting for the player to claim it. Absent or false is the ordinary
	// player-claimed track, exactly as before.
	AutoClaim bool `json:"auto_claim,omitempty"`

	// Experiment and Variants make the track a variant point (design/37 §10.3): the player's
	// variant's steps replace the track's, with the same targets, so only what each step pays
	// differs. Resolve with Set.TrackFor.
	Experiment string                  `json:"$experiment,omitempty"`
	Variants   map[string]TrackVariant `json:"$variants,omitempty"`
}

// Mode returns the counter mode, cumulative when the document did not say. An omitted field is not
// a third mode: it is what every track written before gauges existed is, and defaulting it here
// rather than only in the loader means a Track built by hand in a test behaves the same way.
func (t Track) Mode() string {
	if t.CounterMode == "" {
		return ModeCumulative
	}
	return t.CounterMode
}

// Measured returns the number a step's target is compared against. It is not the document's
// `measure` field: that says what one report contributes to a fact track, while this says which of
// the two stored numbers a step's target is held to.
//
// For a cumulative counter that is the counter itself. For a gauge it is the *high-water mark*, and
// never the present value: a streak achievement must stay earned after the streak ends, or the rung
// would un-earn itself on the loss that ended it, and a claim already paid would sit above a rung
// that says it was never reached. The present value is what a client shows ("on a streak of 3"); it
// is not what a target means.
func (t Track) Measured(current, best int64) int64 {
	if t.Mode() == ModeGauge || t.Streaks() {
		return best
	}
	return current
}

// Streaks reports whether the track measures a run of consecutive successes. Such a track is held
// to its peak exactly as a gauge is: a streak once reached stays earned.
func (t Track) Streaks() bool {
	return t.Measure != nil && t.Measure.Streak != nil
}

// Step is one rung: at `Target` units of the counter, `Class` may be claimed once.
type Step struct {
	Target int64  `json:"target"`
	Class  string `json:"class"`
}

// Term says when a track's progress resets.
type Term struct {
	Kind string `json:"kind"`
	// ResetHour is the UTC hour a daily or weekly period starts at; 0 means midnight.
	ResetHour int `json:"reset_hour"`
	// Start and End bound a window term and are ignored for the others.
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// termDocument is the JSON shape of Term, with RFC 3339 strings.
type termDocument struct {
	Kind      string `json:"kind"`
	ResetHour int    `json:"reset_hour"`
	Start     string `json:"start"`
	End       string `json:"end"`
}

// UnmarshalJSON accepts the document's string form.
func (t *Term) UnmarshalJSON(body []byte) error {
	var doc termDocument
	if err := strictUnmarshal(body, &doc); err != nil {
		return err
	}
	t.Kind, t.ResetHour = doc.Kind, doc.ResetHour
	var err error
	if doc.Start != "" {
		if t.Start, err = time.Parse(time.RFC3339, doc.Start); err != nil {
			return fmt.Errorf("start %q is not RFC 3339", doc.Start)
		}
	}
	if doc.End != "" {
		if t.End, err = time.Parse(time.RFC3339, doc.End); err != nil {
			return fmt.Errorf("end %q is not RFC 3339", doc.End)
		}
	}
	return nil
}

// MarshalJSON writes the string form back, so a document round-trips.
func (t Term) MarshalJSON() ([]byte, error) {
	doc := termDocument{Kind: t.Kind, ResetHour: t.ResetHour}
	if !t.Start.IsZero() {
		doc.Start = t.Start.UTC().Format(time.RFC3339)
	}
	if !t.End.IsZero() {
		doc.End = t.End.UTC().Format(time.RFC3339)
	}
	return marshalNoEscape(doc)
}

// Period returns the period key for `now`: the string a counter's progress and a claim's
// idempotency key are scoped by.
//
// It is a pure function of the term and the clock, computed in UTC, so every instance of this
// service agrees on which period a given instant belongs to without a table, a lock or a
// scheduled job. A window term answers "" outside its window, which is how a claim is refused
// once an event has closed.
func (t Term) Period(now time.Time) string {
	now = now.UTC()
	switch t.Kind {
	case TermLifetime:
		return "all"
	case TermDaily:
		// The reset hour is part of the key, not only of the arithmetic: two tracks that reset at
		// different hours are two different days, and sharing a key would make one match count
		// twice for whichever of them starts later.
		shifted := now.Add(-time.Duration(t.ResetHour) * time.Hour)
		return fmt.Sprintf("d%02d:%s", t.ResetHour, shifted.Format("2006-01-02"))
	case TermWeekly:
		shifted := now.Add(-time.Duration(t.ResetHour) * time.Hour)
		// Monday-based week, which is what a "weekly reset" means to every operator who has
		// ever written one.
		weekday := int(shifted.Weekday()+6) % 7
		monday := shifted.AddDate(0, 0, -weekday)
		return fmt.Sprintf("w%02d:%s", t.ResetHour, monday.Format("2006-01-02"))
	case TermWindow:
		if t.Start.IsZero() || t.End.IsZero() {
			return ""
		}
		if now.Before(t.Start) || !now.Before(t.End) {
			return ""
		}
		return "x" + t.Start.UTC().Format("20060102") + "-" + t.End.UTC().Format("20060102")
	default:
		return ""
	}
}

// loadTasksDocument validates economy.tasks into the set.
func (s *Set) loadTasksDocument(doc tasksDocument) []string {
	var problems []string
	// counterMode records the mode the first accepted track on each counter declared, so the
	// second track naming that counter can be checked against it. A gauge report sets and a
	// cumulative one adds; one counter cannot answer to both, and a document that says it does is
	// refused rather than resolved by whichever track the loader happened to reach first.
	counterMode := map[string]string{}
	problems = append(problems, s.loadFactsDocument(doc.Facts)...)
	// A counter is an implicit fact, so every counter the document names has to be known before a
	// track that listens to counter.<name>.advanced is validated, whatever order they appear in.
	for _, t := range doc.Tracks {
		if t.Counter != "" && validName(t.Counter, maxNameLength) {
			s.counterFacts[t.Counter] = true
		}
	}
	for _, t := range doc.Tracks {
		if !validName(t.ID, maxNameLength) {
			problems = append(problems, fmt.Sprintf("track %q is not 1-%d characters of [a-z0-9._:-]", t.ID, maxNameLength))
			continue
		}
		if _, dup := s.tracks[t.ID]; dup {
			problems = append(problems, fmt.Sprintf("track %q is declared twice", t.ID))
			continue
		}
		normalised, triggerProblems, ok := s.validateTrackTrigger(t)
		if !ok {
			problems = append(problems, triggerProblems...)
			continue
		}
		t = normalised
		switch t.CounterMode {
		case "":
			// Absent means cumulative, which is what every track written before gauges existed
			// is. Normalised here as well as in Mode() so a Set's tracks all carry the mode they
			// were loaded with, and a reader never has to remember the default.
			t.CounterMode = ModeCumulative
		case ModeCumulative, ModeGauge:
		default:
			problems = append(problems, fmt.Sprintf("track %q has counter_mode %q; want %s or %s",
				t.ID, t.CounterMode, ModeCumulative, ModeGauge))
			continue
		}
		switch t.Term.Kind {
		case TermLifetime:
			// A lifetime term is allowed on a counter that already has a periodic track, and that is
			// the ordinary case rather than a conflict: "3 wins today" and "500 wins ever" are two
			// tracks over one counter, one period each. They do not share a row — the lifetime track
			// reads the "all" period while the daily one reads today's — so neither hides the other,
			// and a game reports the counter once and both ladders move.
			if t.Term.ResetHour != 0 || !t.Term.Start.IsZero() || !t.Term.End.IsZero() {
				problems = append(problems, fmt.Sprintf("track %q is lifetime but carries a reset hour or a window", t.ID))
				continue
			}
		case TermDaily, TermWeekly:
			if t.Term.ResetHour < 0 || t.Term.ResetHour > 23 {
				problems = append(problems, fmt.Sprintf("track %q has reset_hour %d; it must be 0-23", t.ID, t.Term.ResetHour))
				continue
			}
			if !t.Term.Start.IsZero() || !t.Term.End.IsZero() {
				problems = append(problems, fmt.Sprintf("track %q is %s but carries a window", t.ID, t.Term.Kind))
				continue
			}
		case TermWindow:
			if t.Term.Start.IsZero() || t.Term.End.IsZero() {
				problems = append(problems, fmt.Sprintf("track %q is a window but does not name both ends", t.ID))
				continue
			}
			if !t.Term.End.After(t.Term.Start) {
				problems = append(problems, fmt.Sprintf("track %q ends at or before it starts", t.ID))
				continue
			}
		default:
			problems = append(problems, fmt.Sprintf("track %q has term %q; want one of %s, %s, %s, %s",
				t.ID, t.Term.Kind, TermLifetime, TermDaily, TermWeekly, TermWindow))
			continue
		}
		if len(t.Steps) == 0 {
			problems = append(problems, fmt.Sprintf("track %q has no steps", t.ID))
			continue
		}
		bad := false
		last := int64(0)
		for i, step := range t.Steps {
			switch {
			case step.Target <= 0:
				problems = append(problems, fmt.Sprintf("track %q step %d has target %d; it must be positive", t.ID, i, step.Target))
				bad = true
			case step.Target <= last:
				problems = append(problems, fmt.Sprintf("track %q step %d has target %d, which does not exceed the previous step's %d", t.ID, i, step.Target, last))
				bad = true
			}
			if _, ok := s.classes[step.Class]; !ok {
				problems = append(problems, fmt.Sprintf("track %q step %d pays unknown reward class %q", t.ID, i, step.Class))
				bad = true
			}
			last = step.Target
		}
		if bad {
			continue
		}
		if variantProblems, variants := s.checkTrackVariants(t); len(variantProblems) > 0 {
			problems = append(problems, variantProblems...)
			continue
		} else if variants != nil {
			s.trackVariants[t.ID] = variants
		}
		if t.Counter == "" {
			// A fact track accumulates a row of its own, so there is no counter for tracks to
			// disagree about. Recording an empty key would make every fact track look like one
			// counter and refuse two of them that declare different modes.
			s.tracks[t.ID] = t
			s.trackIDs = append(s.trackIDs, t.ID)
			continue
		}
		if other, seen := counterMode[t.Counter]; seen && other != t.CounterMode {
			problems = append(problems, fmt.Sprintf(
				"counter %q is %s for an earlier track and %s for %q; a counter is added to or set, never both",
				t.Counter, other, t.CounterMode, t.ID))
			continue
		}
		counterMode[t.Counter] = t.CounterMode
		s.tracks[t.ID] = t
		s.trackIDs = append(s.trackIDs, t.ID)
	}
	// A counter's implicit schema is {value: integer}. A document that declares a fact with the
	// counter's name but a different shape would make /progress unable to report it, so it is
	// refused at load rather than at the first match.
	for counter := range s.counterFacts {
		name := CounterFact(counter)
		declared, present := s.facts[name]
		if !present {
			continue
		}
		if len(declared.Fields) != 1 || declared.Fields["value"] != FieldInteger {
			problems = append(problems, fmt.Sprintf("fact %q is declared with fields that conflict with counter %q; a counter's implicit schema is {value: integer}", name, counter))
		}
	}
	sort.Strings(s.trackIDs)
	return problems
}

// validateTrackTrigger checks what a track listens to, normalises a counter into the implicit fact
// it is sugar for, and validates a fact track's measure and condition. It answers the normalised
// track, the problems that stop it, and whether it may be stored.
func (s *Set) validateTrackTrigger(t Track) (Track, []string, bool) {
	switch {
	case t.Counter == "" && t.On == "":
		return t, []string{fmt.Sprintf("track %q names neither a counter nor an on fact", t.ID)}, false
	case t.Counter != "" && t.On != "":
		return t, []string{fmt.Sprintf("track %q names both counter %q and on %q; a track listens to one trigger", t.ID, t.Counter, t.On)}, false
	}
	if t.Counter != "" {
		if !validName(t.Counter, maxNameLength) {
			return t, []string{fmt.Sprintf("track %q names no usable counter", t.ID)}, false
		}
		if t.When != nil {
			return t, []string{fmt.Sprintf("track %q is a counter track and declares when; a counter is already the only condition", t.ID)}, false
		}
		if t.Measure != nil {
			return t, []string{fmt.Sprintf("track %q is a counter track and declares measure; a counter contributes sum(value)", t.ID)}, false
		}
		t.On = CounterFact(t.Counter)
		t.Measure = &Measure{Sum: ptrString("value")}
		return t, nil, true
	}

	if !validName(t.On, maxNameLength) {
		return t, []string{fmt.Sprintf("track %q names no usable on fact", t.ID)}, false
	}
	fact, ok := s.Fact(t.On)
	if !ok {
		return t, []string{fmt.Sprintf("track %q listens to unknown fact %q", t.ID, t.On)}, false
	}
	measure := t.Measure
	if measure == nil {
		measure = &Measure{Count: ptrInt64(1)}
	}
	var problems []string
	set := 0
	if measure.Count != nil {
		set++
	}
	if measure.Sum != nil {
		set++
	}
	if measure.Max != nil {
		set++
	}
	if measure.Streak != nil {
		set++
	}
	if measure.Expr != nil {
		set++
	}
	if set != 1 {
		problems = append(problems, fmt.Sprintf("track %q measure must name exactly one of count, sum, max, streak, expr", t.ID))
	}
	switch {
	case measure.Count != nil && *measure.Count != 1:
		problems = append(problems, fmt.Sprintf("track %q has count measure %d; only 1 is supported", t.ID, *measure.Count))
	case measure.Sum != nil:
		if problem := measureFieldProblem(fact, "sum", *measure.Sum); problem != "" {
			problems = append(problems, fmt.Sprintf("track %q %s", t.ID, problem))
		}
	case measure.Max != nil:
		if problem := measureFieldProblem(fact, "max", *measure.Max); problem != "" {
			problems = append(problems, fmt.Sprintf("track %q %s", t.ID, problem))
		}
	case measure.Expr != nil:
		problems = append(problems, measure.Expr.compileFor(fact, exprInt, fmt.Sprintf("track %q measure.expr", t.ID))...)
	case measure.Streak != nil:
		if measure.Streak.Continue == nil {
			problems = append(problems, fmt.Sprintf("track %q streak measure names no continue condition", t.ID))
		} else {
			problems = append(problems, validateCondition(*measure.Streak.Continue, fact, fmt.Sprintf("track %q streak continue", t.ID))...)
		}
		if measure.Streak.Reset == nil {
			problems = append(problems, fmt.Sprintf("track %q streak measure names no reset condition", t.ID))
		} else {
			problems = append(problems, validateCondition(*measure.Streak.Reset, fact, fmt.Sprintf("track %q streak reset", t.ID))...)
		}
	}
	if t.When != nil {
		problems = append(problems, validateCondition(*t.When, fact, fmt.Sprintf("track %q when", t.ID))...)
	}
	if len(problems) > 0 {
		return t, problems, false
	}
	t.Measure = measure
	return t, nil, true
}

// measureFieldProblem reports why a sum or max measure cannot read a field, or "".
func measureFieldProblem(fact Fact, kind, field string) string {
	if field == "" {
		return fmt.Sprintf("%s measure names no field", kind)
	}
	ft, ok := fact.Fields[field]
	if !ok {
		return fmt.Sprintf("%s measure names field %q, which fact %q does not declare", kind, field, fact.Name)
	}
	if ft != FieldInteger {
		return fmt.Sprintf("%s measure reads %s field %q; sum and max accumulate integers", kind, ft, field)
	}
	return ""
}

// Counters lists every counter the tracks listen to, sorted and deduplicated. A game server
// reporting progress names a counter from this list; anything else is refused, so a typo in a
// reporter is a 422 rather than a counter nobody reads.
func (s *Set) Counters() []string {
	if s == nil {
		return nil
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(s.tracks))
	for _, id := range s.trackIDs {
		c := s.tracks[id].Counter
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// KnowsCounter reports whether any track listens to counter.
func (s *Set) KnowsCounter(counter string) bool {
	if s == nil {
		return false
	}
	for _, t := range s.tracks {
		if t.Counter == counter {
			return true
		}
	}
	return false
}

// CounterMode returns how a report moves counter: ModeGauge when the tracks on it say so, and
// ModeCumulative otherwise — including for a counter no track listens to, which the report path
// refuses before it asks.
//
// Tracks on one counter are required to agree (loadTasksDocument refuses a document where they do
// not), so the first track that names the counter answers for all of them.
func (s *Set) CounterMode(counter string) string {
	if s == nil {
		return ModeCumulative
	}
	for _, id := range s.trackIDs {
		if s.tracks[id].Counter == counter {
			return s.tracks[id].Mode()
		}
	}
	return ModeCumulative
}

// TracksFor lists the tracks that listen to one counter, in id order. A single report may
// advance several tracks: a daily and a lifetime mission on the same counter is the ordinary
// case, not a special one.
func (s *Set) TracksFor(counter string) []Track {
	out := make([]Track, 0, 2)
	for _, id := range s.trackIDs {
		if s.tracks[id].Counter == counter {
			out = append(out, s.tracks[id])
		}
	}
	return out
}

// TracksForFact lists the tracks that listen to one fact, in id order. A single report may advance
// several tracks, and they may measure it differently: one counts the matches, another sums the
// score out of the same report.
func (s *Set) TracksForFact(fact string) []Track {
	out := make([]Track, 0, 2)
	for _, id := range s.trackIDs {
		if s.tracks[id].On == fact {
			out = append(out, s.tracks[id])
		}
	}
	return out
}
