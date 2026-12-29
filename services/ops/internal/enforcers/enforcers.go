// Package enforcers remembers which snapshot revision each enforcer last said it held.
//
// An enforcer's poll of GET /internal/ops/snapshot carries the ETag it holds in
// If-None-Match, so ops learns for free how far a maintenance or update gate change has
// spread. The console reads it to tell "saved, pending" from "applied".
//
// Each copy of ops keeps what it saw in memory and, with a Store, writes it to Postgres
// (ops_enforcer_seen) so the status route reads the union of every copy's polls. Without
// that, an enforcer polling through a balancer reaches each copy only some of the time
// and /status said "applied" or "no enforcer seen" depending on which copy answered
// (design/38-replica-audit.md, ops). Writes are batched off the request path: Run writes
// an entry when its revision changed, and otherwise when the last write is WriteEvery
// older than its latest poll. After a restart of every copy the record refills within
// one enforcer refresh, and until then the console reports that no enforcer has been
// seen rather than guessing.
package enforcers

import (
	"context"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
)

const (
	// MaxEntries bounds the map: one entry per role and instance, so a handful in
	// practice. Past it the entry seen longest ago is dropped.
	MaxEntries = 64
	// Retention is how long an entry that stopped polling stays listed, so the console
	// can show a replica that went quiet. It is pruned after that.
	Retention = 10 * time.Minute
	// FreshWindow is how recently an enforcer must have polled to count toward applied.
	FreshWindow = 90 * time.Second
	// MaxInstance bounds the X-Otomo-Instance value kept.
	MaxInstance = 64
	// WriteEvery is how stale the shared row of an enforcer whose revision has not changed
	// may get before it is written again; a changed revision is written at once. The
	// shared last_seen therefore trails the truth by at most WriteEvery plus FlushEvery,
	// well inside FreshWindow, so an enforcer polling every 30 s stays fresh in the union.
	WriteEvery = 15 * time.Second
	// FlushEvery is how often Run writes due entries when no change woke it earlier.
	FlushEvery = 2 * time.Second
	// pruneEvery is how often Run deletes shared rows older than Retention.
	pruneEvery = time.Minute
)

// Store is the shared record. *store.DB implements it.
type Store interface {
	// WriteEnforcers upserts entries, never moving a row's last_seen backwards.
	WriteEnforcers(ctx context.Context, entries []Entry) error
	// ReadEnforcers returns at most limit rows seen at or after since, newest first.
	ReadEnforcers(ctx context.Context, since time.Time, limit int) ([]Entry, error)
	// PruneEnforcers deletes rows last seen before before.
	PruneEnforcers(ctx context.Context, before time.Time) error
}

// HeaderInstance names the replica making the poll. It is optional and informational.
const HeaderInstance = "X-Otomo-Instance"

// Entry is one enforcer as last seen.
type Entry struct {
	Role         servicekey.Role
	Instance     string
	HeldRevision int64 // 0 when the enforcer held nothing (first poll) or sent no usable ETag
	LastSeen     time.Time
}

type key struct {
	role     servicekey.Role
	instance string
}

// Tracker is safe for concurrent use. A nil *Tracker records and reports nothing.
type Tracker struct {
	mu      sync.Mutex
	entries map[key]Entry
	written map[key]Entry // what this copy last wrote to the store, per entry
	store   Store
	log     *slog.Logger
	wake    chan struct{}
}

// New returns an empty tracker that keeps its record in memory only.
func New() *Tracker { return &Tracker{entries: map[key]Entry{}} }

// NewShared returns an empty tracker that also writes its record to store (while Run
// runs) and reads every copy's record back in Seen.
func NewShared(store Store, log *slog.Logger) *Tracker {
	if log == nil {
		log = slog.Default()
	}
	return &Tracker{entries: map[key]Entry{}, written: map[key]Entry{}, store: store, log: log,
		wake: make(chan struct{}, 1)}
}

// Observe records a poll by role and instance that sent ifNoneMatch.
func (t *Tracker) Observe(role servicekey.Role, instance, ifNoneMatch string, now time.Time) {
	if t == nil || role == "" {
		return
	}
	instance = cleanInstance(instance)
	k := key{role, instance}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	if _, known := t.entries[k]; !known && len(t.entries) >= MaxEntries {
		t.evictOldestLocked()
	}
	e := Entry{Role: role, Instance: instance, HeldRevision: ParseRevision(ifNoneMatch), LastSeen: now}
	t.entries[k] = e
	if t.store != nil {
		if w, ok := t.written[k]; !ok || w.HeldRevision != e.HeldRevision {
			// A change wakes the flush now, so another copy's /status sees it promptly.
			select {
			case t.wake <- struct{}{}:
			default:
			}
		}
	}
}

// Run writes due entries to the store until ctx ends: at once when a poll changed a
// revision, and every FlushEvery otherwise. It also prunes shared rows past Retention. A
// tracker without a store returns at once. A failed write is logged and retried on the
// next flush; this copy's own polls stay in its memory meanwhile and Seen still has them.
func (t *Tracker) Run(ctx context.Context) {
	if t == nil || t.store == nil {
		return
	}
	tick := time.NewTicker(FlushEvery)
	defer tick.Stop()
	var pruned time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.wake:
		case <-tick.C:
		}
		now := time.Now()
		if err := t.Flush(ctx, now); err != nil && ctx.Err() == nil {
			t.log.Warn("cannot write the enforcer record; it stays in memory", slog.Any("error", err))
		}
		if now.Sub(pruned) >= pruneEvery {
			if err := t.store.PruneEnforcers(ctx, now.Add(-Retention)); err != nil {
				if ctx.Err() == nil {
					t.log.Warn("cannot prune the enforcer record", slog.Any("error", err))
				}
			} else {
				pruned = now
			}
		}
	}
}

// Flush writes the entries whose revision differs from what this copy last wrote, or
// whose last write is WriteEvery older than their latest poll. Run calls it; tests call
// it directly.
func (t *Tracker) Flush(ctx context.Context, now time.Time) error {
	if t == nil || t.store == nil {
		return nil
	}
	t.mu.Lock()
	t.pruneLocked(now)
	var due []Entry
	for k, e := range t.entries {
		if w, ok := t.written[k]; !ok || w.HeldRevision != e.HeldRevision || e.LastSeen.Sub(w.LastSeen) >= WriteEvery {
			due = append(due, e)
		}
	}
	t.mu.Unlock()
	if len(due) == 0 {
		return nil
	}
	if err := t.store.WriteEnforcers(ctx, due); err != nil {
		return err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, e := range due {
		k := key{e.Role, e.Instance}
		if _, still := t.entries[k]; still {
			t.written[k] = e
		}
	}
	return nil
}

// Entries returns the retained entries this copy saw, ordered by role then instance.
func (t *Tracker) Entries(now time.Time) []Entry {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pruneLocked(now)
	out := make([]Entry, 0, len(t.entries))
	for _, e := range t.entries {
		out = append(out, e)
	}
	sortEntries(out)
	return out
}

// Seen is what the status route reads: the union of this copy's entries and every
// copy's shared rows within Retention, the latest poll winning per role and instance,
// at most MaxEntries of them (the most recently seen), ordered by role then instance.
// When the store cannot be read it falls back to this copy's own entries, which is what
// a single copy reported before the record was shared. Applied's FreshWindow is then
// applied to the union exactly as it was to one copy's record.
func (t *Tracker) Seen(ctx context.Context, now time.Time) []Entry {
	local := t.Entries(now)
	if t == nil || t.store == nil {
		return local
	}
	rows, err := t.store.ReadEnforcers(ctx, now.Add(-Retention), MaxEntries)
	if err != nil {
		t.log.Warn("cannot read the shared enforcer record; reporting this copy's own", slog.Any("error", err))
		return local
	}
	merged := make(map[key]Entry, len(local)+len(rows))
	for _, e := range append(rows, local...) {
		k := key{e.Role, e.Instance}
		if have, ok := merged[k]; !ok || e.LastSeen.After(have.LastSeen) {
			merged[k] = e
		}
	}
	out := make([]Entry, 0, len(merged))
	for _, e := range merged {
		out = append(out, e)
	}
	if len(out) > MaxEntries {
		sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
		out = out[:MaxEntries]
	}
	sortEntries(out)
	return out
}

func sortEntries(out []Entry) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].Role != out[j].Role {
			return out[i].Role < out[j].Role
		}
		return out[i].Instance < out[j].Instance
	})
}

// Reasons of Applied.
const (
	ReasonApplied  = "applied"
	ReasonNoneSeen = "no_enforcers_seen"
	ReasonBehind   = "enforcers_behind"
	// ReasonAhead is an enforcer holding a revision above the snapshot's. It refuses the
	// snapshot ops serves as older than what it holds (design/25-ops-gates.md §8), so it
	// keeps enforcing whatever policy that higher revision carried, and no save applies
	// until ops issues a revision above it.
	ReasonAhead = "enforcers_ahead"
)

// Ahead reports whether e polled within FreshWindow holding a revision above current: an
// enforcer that is refusing the current policy. It happens when a revision was handed out
// that ops no longer stores, from a row written by hand or a database restored behind
// its enforcers; ops now takes every new revision above the enforcers' (store.nextRevision),
// so the next save recovers it.
func Ahead(e Entry, current int64, now time.Time) bool {
	return now.Sub(e.LastSeen) <= FreshWindow && e.HeldRevision > current
}

// Applied reports whether every enforcer seen within FreshWindow holds exactly current.
// With none seen it is false: ops cannot claim what it cannot observe. One holding less is
// behind; one holding more is ahead and refuses current, which is worse, so it wins.
func Applied(entries []Entry, current int64, now time.Time) (bool, string) {
	fresh, behind := 0, false
	for _, e := range entries {
		if now.Sub(e.LastSeen) > FreshWindow {
			continue
		}
		fresh++
		if Ahead(e, current, now) {
			return false, ReasonAhead
		}
		if e.HeldRevision < current {
			behind = true
		}
	}
	switch {
	case fresh == 0:
		return false, ReasonNoneSeen
	case behind:
		return false, ReasonBehind
	}
	return true, ReasonApplied
}

// ParseRevision reads the revision an If-None-Match header names: the first entity tag,
// weak or strong, whose body is a positive decimal revision. "*", a list of unknowns and
// garbage are 0, which is below every real revision.
func ParseRevision(header string) int64 {
	for _, c := range strings.Split(header, ",") {
		c = strings.Trim(strings.TrimPrefix(strings.TrimSpace(c), "W/"), `"`)
		if n, err := strconv.ParseInt(c, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func cleanInstance(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if b.Len() >= MaxInstance {
			break
		}
		if r > 0x20 && r < 0x7f {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (t *Tracker) pruneLocked(now time.Time) {
	for k, e := range t.entries {
		if now.Sub(e.LastSeen) > Retention {
			delete(t.entries, k)
			delete(t.written, k)
		}
	}
}

func (t *Tracker) evictOldestLocked() {
	var oldest key
	var at time.Time
	first := true
	for k, e := range t.entries {
		if first || e.LastSeen.Before(at) {
			oldest, at, first = k, e.LastSeen, false
		}
	}
	delete(t.entries, oldest)
	delete(t.written, oldest)
}
