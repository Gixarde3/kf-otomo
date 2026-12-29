package curation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/curated"
)

// TickInterval is how often the worker looks for due rules. It is deliberately a floor on
// freshness rather than a setting: the smallest refresh a rule may ask for is a minute, so
// a 15 s tick makes a due rule at worst a quarter of its shortest period late, and a rule
// that changed in a new release is picked up within the loader's poll plus one tick.
const TickInterval = 15 * time.Second

// Manual is the set of hand-published lists. A rule may not share a name with one of them,
// so that a list has exactly one owner.
type Manual interface {
	List(name string) ([]string, bool)
}

// State is one publication of the document, as the loader saw it.
type State struct {
	Document Document
	// Version is the Config namespace version the live release pinned, 0 when the release
	// does not carry the namespace.
	Version int
	// HeadAt is when the channel head this publication came from last moved. It orders the
	// rules two copies of Patch have read (see Generation); zero when unknown.
	HeadAt   time.Time
	LoadedAt time.Time
}

// Holder is the in-memory rules every reader shares. Replaced wholesale on a successful
// load, so a reader sees the previous publication or the new one and never half of one.
type Holder struct {
	mu      sync.RWMutex
	state   *State
	loadErr string
}

// NewHolder returns a Holder with nothing published.
func NewHolder() *Holder { return &Holder{} }

// Publish replaces the rules and clears any recorded load error.
func (h *Holder) Publish(s State) {
	h.mu.Lock()
	h.state, h.loadErr = &s, ""
	h.mu.Unlock()
}

// Fail records why the last load failed. The rules stay as they were: a bad publication
// must not stop the lists a good one started.
func (h *Holder) Fail(err error) {
	h.mu.Lock()
	h.loadErr = err.Error()
	h.mu.Unlock()
}

// Get returns the current publication (nil before the first load) and the last load error.
func (h *Holder) Get() (*State, string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.state, h.loadErr
}

// Loader reads the live release's `patch.curation` document into a Holder.
type Loader struct {
	DB      curated.Querier
	Holder  *Holder
	Log     *slog.Logger
	Channel string
	// OnPublish is called after each successful load, so the worker can act on a changed
	// rule without waiting for its next tick.
	OnPublish func()
	Now       func() time.Time
}

// Load reads and publishes once. A failure of any kind (no head, a digest that disagrees,
// a document that does not parse) records the error and keeps the previous rules.
func (l *Loader) Load(ctx context.Context) error {
	channel := l.Channel
	if channel == "" {
		channel = curated.Channel
	}
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}

	body, version, headAt, found, err := curated.FetchPinnedAt(ctx, l.DB, channel, Namespace)
	if err != nil {
		l.Holder.Fail(err)
		return err
	}
	var doc Document
	if found {
		if doc, err = Parse(body); err != nil {
			err = fmt.Errorf("curation: %s version %d: %w", Namespace, version, err)
			l.Holder.Fail(err)
			return err
		}
	}
	l.Holder.Publish(State{Document: doc, Version: version, HeadAt: headAt, LoadedAt: now()})

	bad := 0
	for _, e := range doc.Entries {
		if len(e.Errors) > 0 {
			bad++
		}
	}
	l.logger().Info("curation rules published",
		slog.String("channel", channel), slog.Int("version", version),
		slog.Int("rules", len(doc.Entries)), slog.Int("rules_with_errors", bad))
	if l.OnPublish != nil {
		l.OnPublish()
	}
	return nil
}

// Run loads once and then on every tick until ctx is cancelled.
func (l *Loader) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	l.refresh(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			l.refresh(ctx)
		}
	}
}

func (l *Loader) refresh(ctx context.Context) {
	if err := l.Load(ctx); err != nil {
		l.logger().Error("curation rules not reloaded; keeping the previous rules", slog.Any("error", err))
	}
}

func (l *Loader) logger() *slog.Logger {
	if l.Log != nil {
		return l.Log
	}
	return slog.Default()
}

// Service ties the rules, the snapshots and the manual lists together: it is the worker's
// body, the serving source for ?list= and the staff API's read side.
type Service struct {
	Rules  *Holder
	Store  *Store
	Manual Manual
	Log    *slog.Logger
	// Now is the clock; tests replace it.
	Now func() time.Time
	// WorkerID names this copy in curation_worker. Empty means a random id chosen on the
	// first pass, which is what production uses: a restart is a new worker.
	WorkerID string

	snapshots  atomic.Pointer[map[string]Snapshot]
	idOnce     sync.Once
	superseded atomic.Bool
	nudge      chan struct{}
	nudgeOnce  sync.Once
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) logger() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func (s *Service) nudgeChan() chan struct{} {
	s.nudgeOnce.Do(func() { s.nudge = make(chan struct{}, 1) })
	return s.nudge
}

// Nudge asks the worker to run a pass now. It never blocks and coalesces: a nudge during a
// pass is one more pass, not a queue.
func (s *Service) Nudge() {
	select {
	case s.nudgeChan() <- struct{}{}:
	default:
	}
}

// shadowed reports whether a manual list already owns name.
func (s *Service) shadowed(name string) bool {
	if s.Manual == nil {
		return false
	}
	_, ok := s.Manual.List(name)
	return ok
}

// Active returns the rules that are enabled, valid and not shadowed by a manual list. Those
// are the ones the worker evaluates and the serving path answers for.
func (s *Service) Active() []*Compiled {
	state, _ := s.Rules.Get()
	if state == nil {
		return nil
	}
	var out []*Compiled
	for _, e := range state.Document.Entries {
		if e.Compiled != nil && e.Compiled.Enabled && !s.shadowed(e.Compiled.Name) {
			out = append(out, e.Compiled)
		}
	}
	return out
}

func (s *Service) workerID() string {
	s.idOnce.Do(func() {
		if s.WorkerID == "" {
			var b [8]byte
			_, _ = rand.Read(b[:])
			s.WorkerID = hex.EncodeToString(b[:])
		}
	})
	return s.WorkerID
}

// Pass runs one worker pass: refresh every active rule that is due, drop the snapshots of
// lists that are no longer active, and reload the serving cache. A rule that fails is
// logged and skipped; the others still run.
//
// Several copies of Patch run this at once, and during a rollout (of the code or of a release)
// they can hold different rules. A copy with the older rules must not prune the snapshot of a
// list only the newer rules have, because the retention sweep spares exactly what the
// snapshots name and a recording it deletes cannot be brought back
// (design/38-replica-audit.md, risk 3). So each pass first checks in with this copy's
// Generation, and a copy that sees a live copy with a newer one leaves refresh and prune to it
// and only reloads what is stored. The store's writes re-check the same thing per row, so a
// newer copy that appears in the middle of this pass is still respected.
func (s *Service) Pass(ctx context.Context) {
	state, _ := s.Rules.Get()
	if state == nil {
		// Nothing has been read yet. Pruning now would delete the snapshots of rules that
		// are merely not loaded.
		return
	}
	gen := Generation{Engine: EngineVersion, RulesAt: state.HeadAt}
	newer, err := s.Store.CheckIn(ctx, s.workerID(), gen)
	if err != nil {
		// Without knowing what the other copies hold, writing could undo a newer copy's work.
		s.logger().Error("curation pass skipped: cannot check in", slog.Any("error", err))
		s.reload(ctx)
		return
	}
	if newer {
		if !s.superseded.Swap(true) {
			s.logger().Warn("another copy of Patch has newer curation rules; leaving refresh and prune to it until this copy catches up",
				slog.Int("engine", gen.Engine), slog.Time("rules_at", gen.RulesAt))
		}
		s.reload(ctx)
		return
	}
	if s.superseded.Swap(false) {
		s.logger().Info("this copy's curation rules are current again; refreshing and pruning")
	}

	active := s.Active()
	names := make([]string, 0, len(active))
	for _, c := range active {
		names = append(names, c.Name)
		out, err := s.Store.Refresh(ctx, c, gen, s.now())
		switch {
		case err != nil:
			s.logger().Error("curation rule not evaluated", slog.String("list", c.Name), slog.Any("error", err))
		case out == Recomputed:
			s.logger().Info("curation list recomputed", slog.String("list", c.Name))
		}
	}
	// A rule this copy cannot run (it fails to validate here) is not evidence that its list is
	// gone: newer code may run it, so its snapshot is kept. Only a rule that is disabled, removed
	// or shadowed by a manual list loses its snapshot.
	keep := append([]string(nil), names...)
	for _, e := range state.Document.Entries {
		if e.Compiled == nil && e.Rule.Enabled && e.Rule.Name != "" {
			keep = append(keep, e.Rule.Name)
		}
	}
	if err := s.Store.Prune(ctx, keep, gen); err != nil {
		s.logger().Error("curation snapshots not pruned", slog.Any("error", err))
	}
	s.reload(ctx)
}

func (s *Service) reload(ctx context.Context) {
	snaps, err := s.Store.Snapshots(ctx)
	if err != nil {
		s.logger().Error("curation snapshots not reloaded; serving the previous ones", slog.Any("error", err))
		return
	}
	s.snapshots.Store(&snaps)
}

// Run is the worker: a pass at once, then one per TickInterval and one per Nudge, until ctx
// is cancelled. Every replica runs it; Store.Refresh is what keeps them from duplicating
// work.
func (s *Service) Run(ctx context.Context) {
	s.Pass(ctx)
	t := time.NewTicker(TickInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Pass(ctx)
		case <-s.nudgeChan():
			s.Pass(ctx)
		}
	}
}

// List serves a list by name for GET /patch/v1/recordings?list=. A manual list wins (and a
// rule of the same name is a load error, see Status); otherwise the name must belong to an
// active rule with a snapshot. A disabled, removed, broken or not-yet-computed rule is
// "not found", which is what the route turns into a 404.
func (s *Service) List(name string) ([]string, bool) {
	if s.Manual != nil {
		if ids, ok := s.Manual.List(name); ok {
			return ids, true
		}
	}
	snaps := s.snapshots.Load()
	if snaps == nil {
		return nil, false
	}
	sn, ok := (*snaps)[name]
	if !ok {
		return nil, false
	}
	// The manual lookup above missed, so no manual list shadows this name.
	state, _ := s.Rules.Get()
	if state == nil {
		return nil, false
	}
	for _, e := range state.Document.Entries {
		if e.Compiled != nil && e.Compiled.Enabled && e.Compiled.Name == name {
			return append([]string(nil), sn.IDs...), true
		}
	}
	return nil, false
}

// ProtectionReady reports whether ProtectedIDs is complete: the manual lists have been read, the
// rules have been read and the rules' snapshots have been loaded at least once. Until then the
// set may be empty only because nothing has loaded, and the retention sweep must not use it.
func (s *Service) ProtectionReady() bool {
	manual, ok := s.Manual.(interface{ Loaded() bool })
	if !ok || !manual.Loaded() {
		return false
	}
	if state, _ := s.Rules.Get(); state == nil {
		return false
	}
	return s.snapshots.Load() != nil
}

// ProtectedIDs returns the ids every curated list currently names: the manual lists' entries
// and the stored snapshot of every rule. The retention sweep spares them.
func (s *Service) ProtectedIDs() []string {
	seen := map[string]bool{}
	var out []string
	add := func(ids []string) {
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	if m, ok := s.Manual.(interface{ AllIDs() []string }); ok {
		add(m.AllIDs())
	}
	if snaps := s.snapshots.Load(); snaps != nil {
		for _, sn := range *snaps {
			add(sn.IDs)
		}
	}
	return out
}

// RuleState is where a rule is in its life, as the staff API reports it.
type RuleState string

const (
	// StateServing: enabled, valid, and a snapshot is being served.
	StateServing RuleState = "serving"
	// StatePending: enabled and valid, not computed yet (or its definition just changed
	// and the recompute has not landed).
	StatePending RuleState = "pending"
	// StateDisabled: valid, with enabled false. Nothing is computed or served.
	StateDisabled RuleState = "disabled"
	// StateError: the rule cannot run; Errors says why.
	StateError RuleState = "error"
)

// RuleStatus is one rule in GET /api/admin/patch/curation.
type RuleStatus struct {
	Name          string       `json:"name"`
	Enabled       bool         `json:"enabled"`
	State         RuleState    `json:"state"`
	Rule          Rule         `json:"rule"`
	Errors        []FieldError `json:"errors"`
	ComputedAt    *time.Time   `json:"computed_at"`
	Size          *int         `json:"size"`
	NextRefreshAt *time.Time   `json:"next_refresh_at"`
}

// Status is the body of GET /api/admin/patch/curation.
type Status struct {
	// Loaded is false until the first read of the live release has succeeded.
	Loaded bool `json:"loaded"`
	// Version is the pinned patch.curation version, 0 when the release has none.
	Version int `json:"version"`
	// LoadError is why the last reload failed; the rules shown are the last good ones.
	LoadError *string      `json:"load_error"`
	Rules     []RuleStatus `json:"rules"`
}

// Status reports every rule of the live document with its enabled flag, last computation,
// size, next refresh and any load error. Snapshots are read from the database, not the
// serving cache, so what an operator sees is what is stored now.
func (s *Service) Status(ctx context.Context) (Status, error) {
	out := Status{Rules: []RuleStatus{}}
	state, loadErr := s.Rules.Get()
	if loadErr != "" {
		out.LoadError = &loadErr
	}
	if state == nil {
		return out, nil
	}
	snaps, err := s.Store.Snapshots(ctx)
	if err != nil {
		return Status{}, err
	}
	out.Loaded, out.Version = true, state.Version

	for _, e := range state.Document.Entries {
		rs := RuleStatus{Name: e.Rule.Name, Enabled: e.Rule.Enabled, Rule: e.Rule, Errors: append([]FieldError{}, e.Errors...)}
		if rs.Rule.Filters == nil {
			rs.Rule.Filters = []Filter{}
		}
		if e.Compiled != nil && s.shadowed(e.Compiled.Name) {
			rs.Errors = append(rs.Errors, FieldError{
				Path:    fmt.Sprintf("lists[%d].name", e.Index),
				Message: fmt.Sprintf("%q is also a list in patch.curated; a list has one owner, so this rule is not run", e.Compiled.Name),
			})
		}
		switch {
		case len(rs.Errors) > 0:
			rs.State = StateError
		case !e.Rule.Enabled:
			rs.State = StateDisabled
		default:
			rs.State = StatePending
			if sn, ok := snaps[e.Rule.Name]; ok {
				at, size := sn.ComputedAt, sn.Size
				rs.ComputedAt, rs.Size = &at, &size
				rs.State = StateServing
				if sn.RuleHash == e.Compiled.Hash {
					next := at.Add(e.Compiled.RefreshD)
					rs.NextRefreshAt = &next
				} else {
					// Made by an earlier definition of this rule: still served, and
					// replaced on the next pass.
					rs.State = StatePending
				}
			}
		}
		out.Rules = append(out.Rules, rs)
	}
	return out, nil
}

// Names returns the active rule names, sorted. For logs.
func (s *Service) Names() []string {
	var names []string
	for _, c := range s.Active() {
		names = append(names, c.Name)
	}
	sort.Strings(names)
	return names
}
