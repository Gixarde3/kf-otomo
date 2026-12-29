// Experiments (design/37 §10, §11): exposures, enrollments and the daily metric aggregates.
//
// No assignment is stored: a player's variant is recomputed from the definition wherever it is
// needed. What is stored is what cannot be recomputed: when the player first saw a variant (an
// exposure, one row per player, experiment and UTC day), and what the metrics job computed on
// each day it ran.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"
)

// Exposure is one player seeing one variant of one experiment.
type Exposure struct {
	Experiment string
	PlayerID   uuid.UUID
	Variant    string
	ReleaseID  int64
	At         time.Time
}

// RecordExposure writes e once per player, experiment and UTC day of e.At. recorded is false
// when that day's row already existed, which is not an error: a client reports a screen every
// time it is shown, and only the first report of a day is kept.
func (d *DB) RecordExposure(ctx context.Context, e Exposure) (recorded bool, err error) {
	at := e.At.UTC()
	tag, err := d.Pool.Exec(ctx, `
		INSERT INTO experiment_exposure (experiment, player_id, day, variant, release_id, first_seen_at)
		VALUES ($1, $2, $3::date, $4, $5, $6)
		ON CONFLICT (experiment, player_id, day) DO NOTHING`,
		e.Experiment, e.PlayerID, at.Format(time.DateOnly), e.Variant, e.ReleaseID, at)
	if err != nil {
		return false, fmt.Errorf("store: record exposure: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// EnrolledVariants is the variant each experiment enrolled playerID in: the variant of their first
// exposure to it. An experiment they were never exposed to is absent.
func (d *DB) EnrolledVariants(ctx context.Context, playerID uuid.UUID) (map[string]string, error) {
	rows, err := d.Pool.Query(ctx, `
		SELECT DISTINCT ON (experiment) experiment, variant
		  FROM experiment_exposure
		 WHERE player_id = $1
		 ORDER BY experiment, first_seen_at`, playerID)
	if err != nil {
		return nil, fmt.Errorf("store: enrolled variants: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var e, v string
		if err := rows.Scan(&e, &v); err != nil {
			return nil, fmt.Errorf("store: enrolled variants: %w", err)
		}
		out[e] = v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: enrolled variants: %w", err)
	}
	return out, nil
}

// Enrollment is a player's first exposure to an experiment: the variant they saw then and when.
type Enrollment struct {
	PlayerID   uuid.UUID
	Variant    string
	EnrolledAt time.Time
}

// Enrollments lists an experiment's enrolled players with a first exposure before until, after
// the player id after (uuid.Nil() for the first page), at most limit, in player id order.
func (d *DB) Enrollments(ctx context.Context, experiment string, until time.Time, after uuid.UUID, limit int) ([]Enrollment, error) {
	rows, err := d.Pool.Query(ctx, `
		SELECT DISTINCT ON (player_id) player_id, variant, first_seen_at
		  FROM experiment_exposure
		 WHERE experiment = $1 AND player_id > $2 AND first_seen_at < $3
		 ORDER BY player_id, first_seen_at
		 LIMIT $4`, experiment, after, until, limit)
	if err != nil {
		return nil, fmt.Errorf("store: enrollments: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Enrollment, error) {
		var e Enrollment
		err := row.Scan(&e.PlayerID, &e.Variant, &e.EnrolledAt)
		return e, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: enrollments: %w", err)
	}
	return out, nil
}

// MetricAggregate is one variant's state of one metric on one day: n players, the sum of their
// values and the sum of the squares.
type MetricAggregate struct {
	Experiment string
	Variant    string
	Metric     string
	Day        time.Time
	N          int64
	Sum        float64
	SumSq      float64
}

// EnrollmentCount is how many players one variant had enrolled by the end of one day.
type EnrollmentCount struct {
	Experiment string
	Variant    string
	Day        time.Time
	Enrolled   int64
}

// SaveExperimentDay replaces one experiment's rows for one day with what the job computed,
// in one transaction, so a reader sees the whole day or the previous run of it.
func (d *DB) SaveExperimentDay(ctx context.Context, experiment string, day time.Time, enrolled []EnrollmentCount, metrics []MetricAggregate) error {
	dayStr := day.UTC().Format(time.DateOnly)
	return pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM experiment_enrollment_daily WHERE experiment = $1 AND day = $2::date`, experiment, dayStr); err != nil {
			return fmt.Errorf("store: clear enrollment day: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM experiment_metric_daily WHERE experiment = $1 AND day = $2::date`, experiment, dayStr); err != nil {
			return fmt.Errorf("store: clear metric day: %w", err)
		}
		for _, e := range enrolled {
			if _, err := tx.Exec(ctx, `
				INSERT INTO experiment_enrollment_daily (experiment, variant, day, enrolled)
				VALUES ($1, $2, $3::date, $4)`, experiment, e.Variant, dayStr, e.Enrolled); err != nil {
				return fmt.Errorf("store: save enrollment day: %w", err)
			}
		}
		for _, m := range metrics {
			if _, err := tx.Exec(ctx, `
				INSERT INTO experiment_metric_daily (experiment, variant, metric, day, n, sum, sum_sq)
				VALUES ($1, $2, $3, $4::date, $5, $6, $7)`, experiment, m.Variant, m.Metric, dayStr, m.N, m.Sum, m.SumSq); err != nil {
				return fmt.Errorf("store: save metric day: %w", err)
			}
		}
		return nil
	})
}

// ExperimentHistory is every computed day of one experiment, oldest first.
type ExperimentHistory struct {
	Enrollment []EnrollmentCount
	Metrics    []MetricAggregate
}

// ExperimentDays reads every computed day of experiment.
func (d *DB) ExperimentDays(ctx context.Context, experiment string) (ExperimentHistory, error) {
	var h ExperimentHistory
	rows, err := d.Pool.Query(ctx, `
		SELECT variant, day, enrolled FROM experiment_enrollment_daily
		 WHERE experiment = $1 ORDER BY day, variant`, experiment)
	if err != nil {
		return h, fmt.Errorf("store: enrollment days: %w", err)
	}
	h.Enrollment, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (EnrollmentCount, error) {
		e := EnrollmentCount{Experiment: experiment}
		err := row.Scan(&e.Variant, &e.Day, &e.Enrolled)
		return e, err
	})
	if err != nil {
		return h, fmt.Errorf("store: enrollment days: %w", err)
	}
	rows, err = d.Pool.Query(ctx, `
		SELECT variant, metric, day, n, sum, sum_sq FROM experiment_metric_daily
		 WHERE experiment = $1 ORDER BY day, metric, variant`, experiment)
	if err != nil {
		return h, fmt.Errorf("store: metric days: %w", err)
	}
	h.Metrics, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (MetricAggregate, error) {
		m := MetricAggregate{Experiment: experiment}
		err := row.Scan(&m.Variant, &m.Metric, &m.Day, &m.N, &m.Sum, &m.SumSq)
		return m, err
	})
	if err != nil {
		return h, fmt.Errorf("store: metric days: %w", err)
	}
	return h, nil
}

// ExperimentJobLock is the advisory lock key the metrics job holds while it runs, so of several
// Session copies one computes a day and the others skip it (design/38-replica-audit.md).
const ExperimentJobLock int64 = 0x6578706d65747263

// TryExperimentJob runs fn while holding the job's advisory lock on one connection, and reports
// false without running it when another copy holds the lock.
func (d *DB) TryExperimentJob(ctx context.Context, fn func(ctx context.Context) error) (ran bool, err error) {
	// The lock is transaction-scoped, in a transaction of its own that only holds it, so it is
	// released with that transaction (and by Postgres when a killed copy's connection closes)
	// and works unchanged behind a transaction pooler, where a session lock and its unlock could
	// land on different server connections (design/46 §2.2). fn runs on other pool connections, as
	// before.
	lock, err := d.Pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("store: begin for the experiment job: %w", err)
	}
	defer func() { _ = lock.Rollback(context.WithoutCancel(ctx)) }()
	var got bool
	if err := lock.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, ExperimentJobLock).Scan(&got); err != nil {
		return false, fmt.Errorf("store: experiment job lock: %w", err)
	}
	if !got {
		return false, nil
	}
	return true, fn(ctx)
}
