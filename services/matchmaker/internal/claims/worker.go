// Package claims runs the matchmaker's claim sweep: the loop that turns a match's recorded end
// into exactly one claim Economy has stored.
//
// It is a separate package from the store because it owns a decision the store should not make —
// when to look again — and because the store's sweep is called from here and from a test with the
// same signature. The alternative, emitting the claim inside the ended request, would make an
// Economy outage the game server's problem and leave a claim lost if the game server never
// retried; here the end is durable and the sweep is the retry.
package claims

import (
	"context"
	"log/slog"
	"time"
)

// defaultInterval is how often the sweep looks for a pending claim when none is configured.
const defaultInterval = time.Second

// defaultBatch bounds one sweep, so a backlog after a restart is worked through in slices rather
// than in one long pass that holds a connection per claim.
const defaultBatch = 8

// Sweeper is the one method the worker needs: store.Matches.ClaimPending.
type Sweeper interface {
	ClaimPending(ctx context.Context, limit int) (int, error)
}

// Worker runs the sweep until its context is cancelled.
type Worker struct {
	Sweeper  Sweeper
	Interval time.Duration // zero means one second
	Batch    int           // zero means eight
	Logger   *slog.Logger  // nil means slog.Default()
}

func (w *Worker) interval() time.Duration {
	if w.Interval <= 0 {
		return defaultInterval
	}
	return w.Interval
}

func (w *Worker) batch() int {
	if w.Batch <= 0 {
		return defaultBatch
	}
	return w.Batch
}

func (w *Worker) logger() *slog.Logger {
	if w.Logger == nil {
		return slog.Default()
	}
	return w.Logger
}

// Run sweeps immediately, then once per interval until ctx is cancelled. An error from one sweep
// is logged and the loop continues: the claim is still pending, so the next tick is the retry.
//
// It returns when ctx is cancelled, and it does not wait out an in-flight sweep — the sweep's own
// Economy call is bounded by that client's timeout, and shutdown is bounded by the server's.
func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.interval())
	defer ticker.Stop()

	for {
		emitted, err := w.Once(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			w.logger().Error("claim sweep failed; the claim stays pending", slog.Any("error", err))
		case emitted > 0:
			w.logger().Info("claims emitted", slog.Int("claims", emitted))
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Once performs a single sweep, which is what a test drives instead of Run.
func (w *Worker) Once(ctx context.Context) (int, error) {
	return w.Sweeper.ClaimPending(ctx, w.batch())
}
