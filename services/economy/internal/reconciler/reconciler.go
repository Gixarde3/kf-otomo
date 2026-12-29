// Package reconciler is the job that compares every cached balance with the ledger and says so.
//
// It repairs nothing: the two candidate truths (the journal, the cache) are not equivalent when
// one of them is broken, so the repair is an operator's decision. What it guarantees is that
// drift is *noticed*: every pass publishes the drift gauge, a run counter by result, the pass's
// duration and the number of accounts it compared, and a pass that cannot complete is counted
// as a failure rather than dropped. The alert rules in deploy/observability/alerts.yml read
// exactly these series.
package reconciler

import (
	"context"
	"log/slog"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// Source runs one comparison. *store.DB is the production implementation.
type Source interface {
	ReconcileReport(ctx context.Context) (store.Report, error)
}

// Recorder receives each pass's outcome. *metrics.Ledger is the production implementation.
type Recorder interface {
	ReconcileInterval(d time.Duration)
	ReconcileDone(now time.Time, took time.Duration, checked, drift int)
	ReconcileFailed(now time.Time, took time.Duration)
}

// Job is one reconciler.
type Job struct {
	Source   Source
	Recorder Recorder
	Log      *slog.Logger
	Now      func() time.Time // defaults to time.Now
}

// RunOnce makes one pass, records it and logs every disagreement by account. It returns the
// report, or the error that made the pass fail.
func (j *Job) RunOnce(ctx context.Context) (store.Report, error) {
	now := j.Now
	if now == nil {
		now = time.Now
	}
	start := now()
	report, err := j.Source.ReconcileReport(ctx)
	took := now().Sub(start)
	if err != nil {
		if ctx.Err() == nil { // a shutdown is not a failure worth counting
			j.Recorder.ReconcileFailed(now(), took)
			j.Log.ErrorContext(ctx, "ledger reconciliation failed", slog.Any("error", err))
		}
		return store.Report{}, err
	}
	j.Recorder.ReconcileDone(now(), took, int(report.Checked), len(report.Imbalances))
	for _, im := range report.Imbalances {
		j.Log.ErrorContext(ctx, "ledger imbalance",
			slog.String("account_id", im.AccountID.String()),
			slog.String("owner_kind", im.OwnerKind),
			slog.String("currency", im.Currency),
			slog.Int64("cached", im.Cached),
			slog.Int64("entries", im.Entries),
			slog.String("reason", im.Reason),
		)
	}
	return report, nil
}

// Run makes a pass at start-up and then one every interval, until ctx ends.
func (j *Job) Run(ctx context.Context, interval time.Duration) {
	j.Recorder.ReconcileInterval(interval)
	_, _ = j.RunOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = j.RunOnce(ctx)
		}
	}
}
