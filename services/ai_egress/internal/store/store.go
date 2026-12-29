// Package store is the AI egress service's Postgres access: the kill switch, the daily budgets and
// the usage record. Every statement is parameterised.
package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// readyProbeInterval is how long a readiness verdict is reused before Postgres is pinged again.
const readyProbeInterval = 10 * time.Second

// DB wraps the pgx pool. Safe for concurrent use.
type DB struct {
	Pool *pgxpool.Pool

	mu      sync.Mutex
	lastAt  time.Time
	lastErr error
}

// NewPool parses url, builds a pool of at most maxConns and pings once.
func NewPool(ctx context.Context, url string, maxConns int32) (*DB, error) {
	pc, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse AI_EGRESS_DATABASE_URL: %w", err)
	}
	pc.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("create postgres pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &DB{Pool: pool, lastAt: time.Now()}, nil
}

// Close releases the pool.
func (d *DB) Close() { d.Pool.Close() }

// Migrated reports whether the schema exists.
func (d *DB) Migrated(ctx context.Context) error {
	var name *string
	if err := d.Pool.QueryRow(ctx, `SELECT to_regclass('public.ai_usage')::text`).Scan(&name); err != nil {
		return fmt.Errorf("inspect the schema: %w", err)
	}
	if name == nil {
		return errors.New("the AI egress schema is missing; run `ai_egress migrate` against this database")
	}
	return nil
}

// Ready reports whether Postgres answers, pinging at most once per readyProbeInterval.
func (d *DB) Ready(ctx context.Context) error {
	d.mu.Lock()
	if time.Since(d.lastAt) < readyProbeInterval {
		err := d.lastErr
		d.mu.Unlock()
		return err
	}
	d.mu.Unlock()
	err := d.Pool.Ping(ctx)
	d.mu.Lock()
	d.lastAt, d.lastErr = time.Now(), err
	d.mu.Unlock()
	return err
}

// --- the kill switch ---------------------------------------------------------------------------

// Switch is the kill switch's state.
type Switch struct {
	Killed    bool      `json:"killed"`
	Reason    string    `json:"reason"`
	ChangedBy string    `json:"changed_by"`
	ChangedAt time.Time `json:"changed_at"`
}

// Switch reads the kill switch.
func (d *DB) Switch(ctx context.Context) (Switch, error) {
	var s Switch
	err := d.Pool.QueryRow(ctx, `SELECT killed, reason, changed_by, changed_at FROM ai_switch WHERE id = 1`).
		Scan(&s.Killed, &s.Reason, &s.ChangedBy, &s.ChangedAt)
	return s, err
}

// SetSwitch pulls (killed true) or releases the kill switch.
func (d *DB) SetSwitch(ctx context.Context, killed bool, reason, by string) (Switch, error) {
	var s Switch
	err := d.Pool.QueryRow(ctx, `
		INSERT INTO ai_switch (id, killed, reason, changed_by, changed_at) VALUES (1, $1, $2, $3, now())
		ON CONFLICT (id) DO UPDATE SET killed = $1, reason = $2, changed_by = $3, changed_at = now()
		RETURNING killed, reason, changed_by, changed_at`, killed, reason, by).
		Scan(&s.Killed, &s.Reason, &s.ChangedBy, &s.ChangedAt)
	return s, err
}

// --- budgets -----------------------------------------------------------------------------------

// Scope names a budget: "feature" with the feature's name, or "staff" with the account id.
type Scope struct {
	Kind string
	Key  string
}

// Limit is one budget to check: its scope and its daily allowance.
type Limit struct {
	Scope    Scope
	Requests int64
	Tokens   int64
}

// Exhausted is the refusal Reserve answers when a budget has nothing left.
type Exhausted struct {
	Scope Scope
	// What ran out: "requests" or "tokens".
	What string
}

func (e *Exhausted) Error() string {
	return fmt.Sprintf("the %s budget %q has no %s left today", e.Scope.Kind, e.Scope.Key, e.What)
}

// Day is the UTC calendar day a budget is counted on.
func Day(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// Reserve counts one request against every limit, or none. It refuses with *Exhausted when any
// limit has no request left or has already spent its tokens. The rows are locked in a fixed order,
// so two copies reserving the same budgets cannot deadlock and cannot both take the last request.
func (d *DB) Reserve(ctx context.Context, day time.Time, limits []Limit) error {
	sorted := append([]Limit(nil), limits...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Scope.Kind != sorted[j].Scope.Kind {
			return sorted[i].Scope.Kind < sorted[j].Scope.Kind
		}
		return sorted[i].Scope.Key < sorted[j].Scope.Key
	})
	return pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		for _, l := range sorted {
			if _, err := tx.Exec(ctx, `INSERT INTO ai_budget_daily (day, scope, key) VALUES ($1, $2, $3)
				ON CONFLICT DO NOTHING`, day, l.Scope.Kind, l.Scope.Key); err != nil {
				return err
			}
			var requests, tokens int64
			if err := tx.QueryRow(ctx, `SELECT requests, tokens FROM ai_budget_daily
				WHERE day = $1 AND scope = $2 AND key = $3 FOR UPDATE`, day, l.Scope.Kind, l.Scope.Key).
				Scan(&requests, &tokens); err != nil {
				return err
			}
			if requests >= l.Requests {
				return &Exhausted{Scope: l.Scope, What: "requests"}
			}
			if tokens >= l.Tokens {
				return &Exhausted{Scope: l.Scope, What: "tokens"}
			}
		}
		for _, l := range sorted {
			if _, err := tx.Exec(ctx, `UPDATE ai_budget_daily SET requests = requests + 1
				WHERE day = $1 AND scope = $2 AND key = $3`, day, l.Scope.Kind, l.Scope.Key); err != nil {
				return err
			}
		}
		return nil
	})
}

// Settle adds a finished call's tokens to every scope it was reserved against. A call that ends
// past a token budget is not undone (it has been paid for); the next Reserve refuses.
func (d *DB) Settle(ctx context.Context, day time.Time, scopes []Scope, tokens int64) error {
	if tokens <= 0 {
		return nil
	}
	for _, s := range scopes {
		if _, err := d.Pool.Exec(ctx, `UPDATE ai_budget_daily SET tokens = tokens + $4
			WHERE day = $1 AND scope = $2 AND key = $3`, day, s.Kind, s.Key, tokens); err != nil {
			return err
		}
	}
	return nil
}

// Spent is one budget row.
type Spent struct {
	Scope    string `json:"scope"`
	Key      string `json:"key"`
	Requests int64  `json:"requests"`
	Tokens   int64  `json:"tokens"`
}

// SpentOn lists what every budget has spent on day.
func (d *DB) SpentOn(ctx context.Context, day time.Time) ([]Spent, error) {
	rows, err := d.Pool.Query(ctx, `SELECT scope, key, requests, tokens FROM ai_budget_daily
		WHERE day = $1 ORDER BY scope, key`, day)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Spent, error) {
		var s Spent
		err := r.Scan(&s.Scope, &s.Key, &s.Requests, &s.Tokens)
		return s, err
	})
}

// --- the usage record --------------------------------------------------------------------------

// Usage is one row of the usage record.
type Usage struct {
	ID           int64     `json:"id"`
	At           time.Time `json:"at"`
	Feature      string    `json:"feature"`
	Owner        string    `json:"owner"`
	Caller       string    `json:"caller"`
	CallerRole   string    `json:"caller_role"`
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	Outcome      string    `json:"outcome"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	Estimated    bool      `json:"estimated"`
	Scrubbed     int       `json:"scrubbed"`
	DurationMS   int       `json:"duration_ms"`
}

// Record appends one row.
func (d *DB) Record(ctx context.Context, u Usage) error {
	_, err := d.Pool.Exec(ctx, `INSERT INTO ai_usage (feature, owner, caller, caller_role, provider, model,
		outcome, input_tokens, output_tokens, estimated, scrubbed, duration_ms)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		u.Feature, u.Owner, u.Caller, u.CallerRole, u.Provider, u.Model, u.Outcome,
		u.InputTokens, u.OutputTokens, u.Estimated, u.Scrubbed, u.DurationMS)
	return err
}

// Recent lists the newest usage rows, at most limit, optionally of one feature.
func (d *DB) Recent(ctx context.Context, feature string, limit int) ([]Usage, error) {
	rows, err := d.Pool.Query(ctx, `SELECT id, at, feature, owner, caller, caller_role, provider, model, outcome,
		input_tokens, output_tokens, estimated, scrubbed, duration_ms FROM ai_usage
		WHERE ($1 = '' OR feature = $1) ORDER BY id DESC LIMIT $2`, feature, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Usage, error) {
		var u Usage
		err := r.Scan(&u.ID, &u.At, &u.Feature, &u.Owner, &u.Caller, &u.CallerRole, &u.Provider, &u.Model,
			&u.Outcome, &u.InputTokens, &u.OutputTokens, &u.Estimated, &u.Scrubbed, &u.DurationMS)
		return u, err
	})
}
