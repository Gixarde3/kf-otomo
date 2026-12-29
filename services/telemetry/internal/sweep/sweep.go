// Package sweep is the retention job: the one place data leaves this service on a schedule.
//
// It runs once at start-up and then every interval. Each pass: creates the next monthly session
// partitions, drops expired ones, deletes expired rows and their log files, removes files no row
// references, and, if the log volume is over its cap, evicts the oldest logs. A step that fails is
// reported and the pass carries on with the next, because a stuck partition drop must not stop log
// files being swept, and the failure is a metric, not a silent skip.
//
// Several copies of the service may run it against one database (design/38-replica-audit.md). The
// database half of a pass (partitions and row retention) runs on one copy at a time, under
// store.SweepLockKey. The file half runs once per log volume, under store.VolumeLockKey of the
// volume's id: copies sharing a volume take turns, copies with a volume each sweep their own. A copy
// that finds a lock taken skips that half this turn; the holder is doing the same work. Every copy
// still recounts its volume and publishes its gauges.
//
// The file half never touches what is not provably this volume's to remove: eviction takes only rows
// recorded on this volume and marks one removed only after its file is gone here, and the orphan sweep
// deletes only files the database no longer claims (no row, or its log already marked removed) and
// only when they are older than logstore.TempMaxAge, so an upload whose row is not committed yet keeps
// its file. One shared volume is the supported shape; with a volume per copy nothing is lost, but a
// log can be downloaded only through a copy that mounts its volume.
package sweep

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/logstore"
	"github.com/otomo-live/otomo/services/telemetry/internal/store"
)

// Retention is how long each kind of data is kept.
type Retention struct {
	Sessions    time.Duration // client_session
	Rollups     time.Duration // the daily tables
	Devices     time.Duration // device_profile, since last seen
	CrashEvents time.Duration // crash_event and its log file
	CrashGroups time.Duration // crash_group, since last seen
}

// Source is the database half of the job.
type Source interface {
	EnsurePartitions(ctx context.Context, now time.Time) error
	DropExpiredPartitions(ctx context.Context, cutoff time.Time) ([]string, error)
	DeleteSessionsBefore(ctx context.Context, cutoff time.Time) (int64, error)
	DeleteRollupsBefore(ctx context.Context, cutoff time.Time) (int64, error)
	DeleteDevicesBefore(ctx context.Context, cutoff time.Time) (int64, error)
	DeleteCrashEventsBefore(ctx context.Context, cutoff time.Time) (int64, []uuid.UUID, error)
	DeleteStaleGroups(ctx context.Context, cutoff time.Time) (int64, []uuid.UUID, error)
	LogEvents(ctx context.Context) (map[uuid.UUID]bool, error)
	AdoptLogs(ctx context.Context, volume string, ids []uuid.UUID) (int64, error)
	OldestLogEvents(ctx context.Context, volume string, limit int) ([]uuid.UUID, error)
	MarkLogsRemoved(ctx context.Context, ids []uuid.UUID) error
	Gauges(ctx context.Context) (store.Gauges, error)
	// TryExclusive runs fn under the advisory lock key unless another session holds it (store.DB).
	TryExclusive(ctx context.Context, key int64, fn func(context.Context)) (bool, error)
}

// Recorder receives what a pass did, for metrics.
type Recorder interface {
	Deleted(table string, n int64)
	Step(step string, err error)
	Finished(at time.Time, g store.Gauges, haveGauges bool, logBytes int64)
}

// Job is the retention job.
type Job struct {
	DB        Source
	Logs      *logstore.Store
	Retention Retention
	Rec       Recorder
	Log       *slog.Logger
	Now       func() time.Time
}

// Run does a pass now and then every interval until ctx ends.
func (j *Job) Run(ctx context.Context, interval time.Duration) {
	j.Once(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			j.Once(ctx)
		}
	}
}

func (j *Job) now() time.Time {
	if j.Now != nil {
		return j.Now()
	}
	return time.Now()
}

// Once is one pass. Each half runs under its own advisory lock, so several copies never run the
// same half at once.
func (j *Job) Once(ctx context.Context) {
	now := j.now().UTC()
	step := func(name string, err error) {
		j.Rec.Step(name, err)
		if err != nil {
			j.Log.Warn("retention step failed", slog.String("step", name), slog.Any("error", err))
		}
	}
	_, err := j.DB.TryExclusive(ctx, store.SweepLockKey, func(ctx context.Context) { j.retain(ctx, now, step) })
	step("lease", err)
	swept, err := j.DB.TryExclusive(ctx, store.VolumeLockKey(j.Logs.VolumeID()), func(ctx context.Context) { j.sweepFiles(ctx, now, step) })
	step("volume_lease", err)
	if !swept {
		// The file half recounts; a copy that skipped it recounts here, since on a shared volume its
		// counter otherwise misses what the other copies wrote and deleted.
		_, err = j.Logs.Recount()
		step("log_recount", err)
	}

	g, gerr := j.DB.Gauges(ctx)
	step("gauges", gerr)
	j.Rec.Finished(now, g, gerr == nil, j.Logs.Used())
}

// retain is the database half of a pass: partitions and row retention. The log files of the events it
// deletes are removed here if they are on this volume; any others become orphans (no row) on their own
// volume, which that volume's sweep removes.
func (j *Job) retain(ctx context.Context, now time.Time, step func(string, error)) {
	rm := func(ids []uuid.UUID) {
		for _, id := range ids {
			j.Logs.Delete(id)
		}
	}

	step("partitions", j.DB.EnsurePartitions(ctx, now))

	cutoff := now.Add(-j.Retention.Sessions)
	dropped, err := j.DB.DropExpiredPartitions(ctx, cutoff)
	step("drop_partitions", err)
	if n := len(dropped); n > 0 {
		j.Rec.Deleted("session_partitions", int64(n))
		j.Log.Info("dropped expired session partitions", slog.Any("partitions", dropped))
	}
	n, err := j.DB.DeleteSessionsBefore(ctx, cutoff)
	step("delete_sessions", err)
	j.Rec.Deleted("client_session", n)

	n, err = j.DB.DeleteRollupsBefore(ctx, now.Add(-j.Retention.Rollups))
	step("delete_rollups", err)
	j.Rec.Deleted("rollups", n)

	n, err = j.DB.DeleteDevicesBefore(ctx, now.Add(-j.Retention.Devices))
	step("delete_devices", err)
	j.Rec.Deleted("device_profile", n)

	n, ids, err := j.DB.DeleteCrashEventsBefore(ctx, now.Add(-j.Retention.CrashEvents))
	step("delete_crash_events", err)
	j.Rec.Deleted("crash_event", n)
	rm(ids)

	n, ids, err = j.DB.DeleteStaleGroups(ctx, now.Add(-j.Retention.CrashGroups))
	step("delete_crash_groups", err)
	j.Rec.Deleted("crash_group", n)
	rm(ids)
}

// sweepFiles is the file half of a pass, for this copy's volume: it removes temp files and orphans,
// adopts legacy rows whose file is here, then enforces the byte cap.
func (j *Job) sweepFiles(ctx context.Context, now time.Time, step func(string, error)) {
	if n := j.Logs.SweepTemps(now); n > 0 {
		j.Rec.Deleted("log_tmp", int64(n))
	}
	known, err := j.DB.LogEvents(ctx)
	if err != nil {
		step("log_orphans", err)
		return
	}
	files, err := j.Logs.Walk()
	if err != nil {
		step("log_orphans", err)
		return
	}
	var orphans int64
	var present []uuid.UUID
	for _, f := range files {
		if known[f.ID] {
			present = append(present, f.ID)
			continue
		}
		// The database no longer claims this log (its row is gone or says the log was removed). A file
		// younger than TempMaxAge may belong to an upload whose row is not committed yet, so it stays.
		if now.Sub(f.ModTime) > logstore.TempMaxAge && j.Logs.Remove(f.ID) {
			orphans++
		}
	}
	j.Rec.Deleted("log_orphans", orphans)
	_, err = j.DB.AdoptLogs(ctx, j.Logs.VolumeID(), present)
	step("log_adopt", err)
	_, err = j.Logs.Recount()
	step("log_recount", err)

	// Over the cap: evict this volume's oldest logs, keeping their reports. The cap is on bytes on disk.
	var evicted int64
	for j.Logs.Used() > j.Logs.HighWater() && ctx.Err() == nil {
		old, err := j.DB.OldestLogEvents(ctx, j.Logs.VolumeID(), 100)
		if err != nil || len(old) == 0 {
			step("log_evict", err)
			break
		}
		var removed []uuid.UUID
		for _, id := range old {
			if !j.Logs.Remove(id) {
				continue // still here: its row keeps saying so, and the next pass retries it
			}
			removed = append(removed, id)
			evicted++
			if j.Logs.Used() <= j.Logs.HighWater() {
				break
			}
		}
		if len(removed) == 0 {
			step("log_evict", errors.New("none of the oldest logs could be deleted"))
			break
		}
		if err := j.DB.MarkLogsRemoved(ctx, removed); err != nil {
			step("log_evict", err)
			break
		}
		step("log_evict", nil)
	}
	if evicted > 0 {
		j.Rec.Deleted("log_evicted", evicted)
	}
}
