package recording

import (
	"context"
	"log/slog"
	"time"
)

// SweepObserver receives what the sweeper did, for metrics. The server's registry implements it.
type SweepObserver interface {
	// SweepPass counts one pass by result ("ok", "error" or "skipped") and how many recordings it removed.
	SweepPass(result string, removed int)
	// Orphans counts blob files removed because no recording names them.
	Orphans(removed int)
	// Storage publishes the gauges read after a pass.
	Storage(s Stats)
}

// sweepStore is the slice of Repo the sweeper uses.
type sweepStore interface {
	SweepExpired(ctx context.Context, playerCutoff, serverCutoff *time.Time, protected []string, limit int) ([]Removed, error)
	SHAReferenced(ctx context.Context, sha string) (bool, error)
	ReferencedSHAs(ctx context.Context, shas []string) (map[string]bool, error)
	PruneTombstones(ctx context.Context, cutoff time.Time) (int64, error)
	Stats(ctx context.Context) (Stats, error)
}

// volumeStore is what lets several copies share one walk of the recording volume: the size the
// last walk measured and when it ran. Repo implements it; a store without it makes every pass
// that is due walk, which is what one copy needs.
type volumeStore interface {
	VolumeUsage(ctx context.Context) (bytes int64, walkedAt time.Time, found bool, err error)
	RecordVolumeUsage(ctx context.Context, bytes int64, walkedAt time.Time) error
}

const (
	// DefaultSweepBatch bounds one delete statement, so a long backlog is worked off in small
	// transactions instead of one that holds every row.
	DefaultSweepBatch = 200

	// MinRetention is the shortest retention the service accepts. A mistyped "30m" for "30d" must
	// not delete nearly everything.
	MinRetention = 24 * time.Hour

	// DefaultStartDelay is how long after start-up the first pass waits, so the curated lists and
	// rules have loaded and every replica has settled.
	DefaultStartDelay = 2 * time.Minute

	// DefaultOrphanGrace is how old a blob file must be before it may be called an orphan.
	DefaultOrphanGrace = time.Hour

	orphanBatch = 500
)

// Sweeper deletes recordings older than their origin's retention and the blob files nothing
// names. It spares what is pinned, what has a recent unresolved report and what a curated list
// names (Protected).
//
// Deleting on a schedule is the one thing here that cannot be undone, so it fails closed. It does
// nothing until Ready says the curated lists and rules have been loaded, because an empty
// Protected set at boot would otherwise read as "nothing is curated". If the release database is
// unreachable, Ready stays false and the sweep stays off, with a log line, rather than deleting
// on a guess.
//
// Retention and ServerRetention are separate: a recording a game server made has never expired,
// so its retention is off unless an operator sets it. A value <= 0 disables that origin.
type Sweeper struct {
	Store           sweepStore
	Blobs           *Blobs
	Retention       time.Duration // player recordings
	ServerRetention time.Duration // server recordings; 0 = keep
	Interval        time.Duration
	StartDelay      time.Duration // before the first pass; 0 = DefaultStartDelay, negative = none
	Batch           int
	OrphanGrace     time.Duration // 0 = DefaultOrphanGrace
	OrphanEvery     time.Duration // 0 = hourly
	Ready           func() bool   // nil = always ready
	Protected       func() []string
	// Exclusive, when set, runs the volume walk (orphan blobs, stale temp files, tombstones and
	// the disk-size figure) only while this copy holds a lock no other copy holds, reporting
	// false when it did not run it (store.TryExclusive under store.OrphanLockKey). Every copy
	// shares the one recording volume, so the walk is the same work on every copy; the lock and
	// the walk time recorded in the database make it once per OrphanEvery for all of them
	// (design/38-replica-audit.md, the patch section). Nil walks on every copy.
	Exclusive func(ctx context.Context, fn func(context.Context)) (bool, error)
	// Prune, when set, removes the history rows past their retention once a pass
	// (Repo.PruneHistoryExclusive, which one copy at a time runs). It deletes no recording
	// and no bytes, so it runs whether or not Ready.
	Prune func(ctx context.Context, now time.Time) (map[string]int64, error)
	Obs   SweepObserver
	Log   *slog.Logger
	Now   func() time.Time

	lastOrphans time.Time
}

func (s *Sweeper) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Sweeper) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Run waits StartDelay, then sweeps and repeats every Interval until ctx is done.
func (s *Sweeper) Run(ctx context.Context) {
	interval := s.Interval
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	delay := s.StartDelay
	if delay == 0 {
		delay = DefaultStartDelay
	}
	if delay > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if _, err := s.Pass(ctx); err != nil {
			s.log().Error("recording sweep failed", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Pass runs one sweep and returns how many recordings it removed.
func (s *Sweeper) Pass(ctx context.Context) (int, error) { return s.pass(ctx) }

func (s *Sweeper) pass(ctx context.Context) (int, error) {
	total := 0
	var passErr error
	result := "ok"

	if s.Retention > 0 || s.ServerRetention > 0 {
		if s.Ready != nil && !s.Ready() {
			result = "skipped"
			s.log().Warn("recording retention sweep skipped: the curated lists and rules are not loaded, so what to spare is unknown")
		} else {
			total, passErr = s.expire(ctx)
			if passErr != nil {
				result = "error"
			}
		}
	}

	if passErr == nil && s.Blobs != nil {
		every := s.OrphanEvery
		if every <= 0 {
			every = time.Hour
		}
		if s.lastOrphans.IsZero() || s.now().Sub(s.lastOrphans) >= every {
			s.lastOrphans = s.now()
			s.volumePass(ctx, every)
		}
	}

	if s.Prune != nil {
		pruned, err := s.Prune(ctx, s.now())
		if err != nil {
			s.log().Error("recording history prune failed", slog.Any("error", err))
		}
		for table, n := range pruned {
			if n > 0 {
				s.log().Info("pruned recording history", slog.String("table", table), slog.Int64("rows", n))
			}
		}
	}

	if s.Obs != nil {
		s.Obs.SweepPass(result, total)
		if st, err := s.Store.Stats(ctx); err == nil {
			s.Obs.Storage(st)
		}
	}
	if total > 0 {
		s.log().Info("swept expired recordings", slog.Int("recordings", total))
	}
	return total, passErr
}

func (s *Sweeper) expire(ctx context.Context) (int, error) {
	batch := s.Batch
	if batch < 1 {
		batch = DefaultSweepBatch
	}
	var playerCut, serverCut *time.Time
	if s.Retention > 0 {
		c := s.now().Add(-s.Retention)
		playerCut = &c
	}
	if s.ServerRetention > 0 {
		c := s.now().Add(-s.ServerRetention)
		serverCut = &c
	}
	var protected []string
	if s.Protected != nil {
		protected = s.Protected()
	}
	total := 0
	// A bounded number of batches per pass: a backlog is cleared over several passes rather than
	// by one that runs for minutes.
	for i := 0; i < 50; i++ {
		removed, err := s.Store.SweepExpired(ctx, playerCut, serverCut, protected, batch)
		if err != nil {
			return total, err
		}
		for _, x := range removed {
			s.dropBytes(ctx, x.SHA)
		}
		total += len(removed)
		if len(removed) < batch {
			break
		}
	}
	return total, nil
}

// dropBytes removes the bytes of sha unless a recording still names them. A failure leaves
// storage behind (which the orphan sweep reclaims), never a recording without bytes.
func (s *Sweeper) dropBytes(ctx context.Context, sha string) {
	if s.Blobs == nil {
		return
	}
	_, _ = s.Blobs.RemoveUnlessReferenced(sha, func() (bool, error) { return s.Store.SHAReferenced(ctx, sha) })
}

// volumePass walks the volume if no copy has done so within every, under Exclusive when there
// is one. A copy that does not walk takes the disk-size figure the last walk recorded, so the
// upload disk cap still counts orphans on every copy.
func (s *Sweeper) volumePass(ctx context.Context, every time.Duration) {
	vs, _ := s.Store.(volumeStore)
	adopt := func(ctx context.Context) bool {
		if vs == nil {
			return false
		}
		bytes, at, found, err := vs.VolumeUsage(ctx)
		if err != nil {
			s.log().Warn("could not read the recorded volume size", slog.Any("error", err))
			return false
		}
		if !found {
			return false
		}
		s.Blobs.SetDiskBytes(bytes)
		return s.now().Sub(at) < every
	}
	walk := func(ctx context.Context) {
		if adopt(ctx) {
			return // another copy walked recently
		}
		if err := s.orphans(ctx); err != nil {
			s.log().Error("orphan blob sweep failed", slog.Any("error", err))
		} else if vs != nil {
			if err := vs.RecordVolumeUsage(ctx, s.Blobs.DiskBytes(), s.now()); err != nil {
				s.log().Warn("could not record the volume size", slog.Any("error", err))
			}
		}
		if _, err := s.Store.PruneTombstones(ctx, s.now().Add(-TombstoneTTL)); err != nil {
			s.log().Error("tombstone prune failed", slog.Any("error", err))
		}
	}
	if s.Exclusive == nil {
		walk(ctx)
		return
	}
	ran, err := s.Exclusive(ctx, walk)
	switch {
	case err != nil && ctx.Err() == nil:
		s.log().Error("cannot take the recording volume lock; skipping the walk", slog.Any("error", err))
	case !ran && err == nil:
		s.log().Debug("another copy is walking the recording volume; skipping the walk")
		adopt(ctx)
	}
}

// orphans removes blob files no recording names, once they are older than the grace period, and
// refreshes the disk-usage figure the disk cap reads. It also clears stale temp and trash files.
//
// A file is removed only when it is older than OrphanGrace and the index does not name it, asked
// twice: once in a batch and again by RemoveUnlessReferenced after the file has been moved
// aside. The grace covers a game server's upload, whose bytes are in place a moment before its
// index row is committed, on this copy or any other sharing the volume.
func (s *Sweeper) orphans(ctx context.Context) error {
	files, err := s.Blobs.Walk()
	if err != nil {
		return err
	}
	grace := s.OrphanGrace
	if grace <= 0 {
		grace = DefaultOrphanGrace
	}
	cutoff := s.now().Add(-grace)
	var old []string
	for _, f := range files {
		if f.ModTime.Before(cutoff) {
			old = append(old, f.SHA)
		}
	}
	removed := 0
	for i := 0; i < len(old); i += orphanBatch {
		end := min(i+orphanBatch, len(old))
		refs, err := s.Store.ReferencedSHAs(ctx, old[i:end])
		if err != nil {
			return err
		}
		for _, sha := range old[i:end] {
			if refs[sha] {
				continue
			}
			sha := sha
			gone, err := s.Blobs.RemoveUnlessReferenced(sha, func() (bool, error) { return s.Store.SHAReferenced(ctx, sha) })
			if err != nil {
				continue
			}
			if gone {
				removed++
			}
		}
	}
	if _, err := s.Blobs.SweepTemps(); err != nil {
		s.log().Warn("could not sweep recording temp files", slog.Any("error", err))
	}
	if s.Obs != nil {
		s.Obs.Orphans(removed)
	}
	if removed > 0 {
		s.log().Warn("removed orphan recording blobs", slog.Int("files", removed))
	}
	return nil
}
