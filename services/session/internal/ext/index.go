// Index reconciliation: turning the document's declared fields into Postgres expression
// indexes.
//
// The design's reason is worth restating, because it is the whole point of this file: a
// game that cannot ask "the players near my rating" of otomo will keep that query in its
// adapter, and the adapter stops being stateless. An index the instance declares is a cost
// the instance has chosen to pay (design/28-extensions.md).
//
// It is built and switched off. SESSION_EXT_INDEXES defaults to false, and with it off this
// package logs what the document declares and executes no SQL at all — not a probe, not a
// lookup. The default is off because creating an index on a live table is the one part of
// this feature that is not additive: it takes a lock, it costs disk, and it can fail on
// rows a previous schema allowed. The first instance that wants one turns it on and is the
// one that proves the reconcile is safe.
package ext

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ReconcileLockKey is the session-level advisory lock one reconcile pass holds, so that of
// several copies of Session only one changes the indexes at a time. Without it, a copy
// that reads the table while another is half-way through CREATE INDEX CONCURRENTLY sees an
// invalid index and drops it (design/38-replica-audit.md). It is "extindex" in ASCII.
// Advisory locks are per database, and this is Session's own.
const ReconcileLockKey int64 = 0x657874696e646578

// ErrBusy is Reconcile's answer when another copy holds ReconcileLockKey. Nothing was
// changed; Run tries the same document again on its next tick.
var ErrBusy = errors.New("another copy is reconciling the extension indexes")

// acquirer is what a pool adds to Querier: a connection of its own. Reconcile takes the
// lock on that connection and runs every statement there. The lock is session-level rather
// than transaction-scoped because CREATE INDEX CONCURRENTLY cannot run inside a
// transaction. A fake Querier in a test does not implement it and runs unlocked.
type acquirer interface {
	Acquire(ctx context.Context) (*pgxpool.Conn, error)
}

// Querier is what reconciliation needs: a pool (or, in tests, a recorder). *pgxpool.Pool
// implements it.
//
// It is QueryRow rather than Query on purpose. Listing the table's indexes is one aggregate
// row, and a fake Querier for a test is then two methods over pgx.Row (an interface with a
// single Scan) instead of a whole pgx.Rows implementation — the fake is what makes "the flag
// is off and no SQL ran" a test that runs everywhere.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Table is the table the extension column lives on. It is a field rather than a constant
// so that a test can point a reconciler at a table of its own, and because a second entity
// adopting `ext` should not have to copy this file.
type Table string

// PlayerProfile is the player's profile row, which carries ext.session.player.
const PlayerProfile Table = "player_profile"

// Reconciler keeps the table's declared expression indexes in step with the document in
// force: it creates the ones the document declares and drops the ones it no longer does,
// touching nothing else on the table.
type Reconciler struct {
	q       Querier
	table   Table
	enabled bool
	log     *slog.Logger

	want atomic.Pointer[Document] // the latest document Want was given
	wake chan struct{}
}

// NewReconciler returns a Reconciler over table. enabled is SESSION_EXT_INDEXES; false
// makes Reconcile a log line and nothing else.
func NewReconciler(q Querier, table Table, enabled bool, log *slog.Logger) *Reconciler {
	if log == nil {
		log = slog.Default()
	}
	return &Reconciler{q: q, table: table, enabled: enabled, log: log, wake: make(chan struct{}, 1)}
}

// Want records d as the document to reconcile toward and wakes Run. It does not wait, so
// the loader can call it from its poll.
func (r *Reconciler) Want(d *Document) {
	r.want.Store(d)
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Run reconciles toward each document Want is given, until ctx ends. A pass that finds
// another copy holding the lock (ErrBusy) is tried again every `every`, so a change seen
// while the lock was taken is not lost: the holder may be reconciling an older document.
// Any other failure is logged and retried on the next change, as before, because repeating
// a failing CREATE INDEX CONCURRENTLY on a timer would rebuild a large index for nothing.
func (r *Reconciler) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	var done *Document
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		case <-t.C:
		}
		d := r.want.Load()
		if d == nil || d == done {
			continue
		}
		err := r.Reconcile(ctx, d)
		switch {
		case errors.Is(err, ErrBusy):
			r.log.Info("extension index reconciliation deferred: another copy holds the lock")
			continue
		case err != nil && ctx.Err() == nil:
			// The document stays in force either way: validation does not depend on an
			// index.
			r.log.Warn("extension index reconciliation failed", slog.Any("error", err))
		}
		done = d
	}
}

// Reconcile brings the indexes into line with d. With reconciliation off it logs the
// declaration and returns nil without asking the database anything.
//
// An error means the indexes are not what the document declares; it never means the
// document is unusable, because validation does not depend on an index. The caller logs it
// and the next document change tries again. On a pool, the pass runs on one connection
// holding ReconcileLockKey for its whole length (an index build can take minutes, and the
// pool lends that connection for as long), and ErrBusy means another copy holds it.
func (r *Reconciler) Reconcile(ctx context.Context, d *Document) error {
	want := make(map[string]Index, len(d.Indexes()))
	names := make([]string, 0, len(d.Indexes()))
	for _, ix := range d.Indexes() {
		want[ix.Name()] = ix
		names = append(names, ix.Name())
	}
	sort.Strings(names)

	if !r.enabled {
		// Declared, not created. This line is the whole of the off path's behaviour, and a
		// test asserts it runs no SQL: an operator reading the log can see what turning
		// the flag on would build.
		r.log.Info("extension indexes declared, not created (SESSION_EXT_INDEXES is off)",
			slog.String("table", string(r.table)),
			slog.Any("indexes", names))
		return nil
	}

	p, ok := r.q.(acquirer)
	if !ok {
		return r.reconcile(ctx, r.q, want, names)
	}
	conn, err := p.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("extension indexes: acquire a connection: %w", err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, ReconcileLockKey).Scan(&locked); err != nil {
		return fmt.Errorf("extension indexes: take the lock: %w", err)
	}
	if !locked {
		return ErrBusy
	}
	defer func() {
		// A fresh context: the caller's may be cancelled by now, and the lock must still
		// go. If the unlock cannot be sent, the connection is closed rather than returned
		// to the pool holding the lock; Postgres releases it with the session, which is
		// also what happens when a copy is killed mid-pass.
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(uctx, `SELECT pg_advisory_unlock($1)`, ReconcileLockKey); err != nil {
			_ = conn.Conn().Close(uctx)
		}
	}()
	return r.reconcile(ctx, conn, want, names)
}

// reconcile is Reconcile's work, on q: the pool's dedicated connection holding the lock, or
// a test's fake.
func (r *Reconciler) reconcile(ctx context.Context, q Querier, want map[string]Index, names []string) error {
	existing, err := r.existing(ctx, q)
	if err != nil {
		return err
	}
	// An index left invalid by an interrupted build is dropped first: CREATE INDEX
	// CONCURRENTLY IF NOT EXISTS sees the name and does nothing, so a half-built index
	// would otherwise stay half-built for ever.
	for name, valid := range existing {
		if !valid {
			if err := r.drop(ctx, q, name); err != nil {
				return err
			}
			delete(existing, name)
		}
	}
	for _, name := range names {
		if _, ok := existing[name]; ok {
			continue
		}
		ix := want[name]
		stmt := fmt.Sprintf("CREATE INDEX CONCURRENTLY IF NOT EXISTS %s ON %s %s",
			ix.Name(), r.table, ix.Expression())
		if _, err := q.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("create index %s: %w", ix.Name(), err)
		}
		r.log.Info("extension index created",
			slog.String("index", ix.Name()), slog.String("field", ix.Path), slog.String("type", ix.Type))
	}
	// An index the previous document declared is dropped, so that removing a field from
	// the schema stops paying for its index. The prefix is what makes this safe: the
	// table's own indexes (player_name_uq, the primary key) do not match it.
	for name := range existing {
		if _, ok := want[name]; ok {
			continue
		}
		if err := r.drop(ctx, q, name); err != nil {
			return err
		}
	}
	return nil
}

// drop removes one of this package's indexes. CONCURRENTLY keeps a live table writable
// while it happens.
func (r *Reconciler) drop(ctx context.Context, q Querier, name string) error {
	if _, err := q.Exec(ctx, fmt.Sprintf("DROP INDEX CONCURRENTLY IF EXISTS %s", name)); err != nil {
		return fmt.Errorf("drop index %s: %w", name, err)
	}
	r.log.Info("extension index dropped", slog.String("index", name))
	return nil
}

// existing lists this package's indexes on the table and whether each is valid. Only names
// carrying indexNamePrefix are returned, so nothing added by hand or by a migration is ever
// a candidate for dropping. One aggregate row rather than a cursor: the list is a handful of
// names, and the caller only ever needs all of it.
func (r *Reconciler) existing(ctx context.Context, q Querier) (map[string]bool, error) {
	var names []string
	var valid []bool
	err := q.QueryRow(ctx,
		`SELECT coalesce(array_agg(c.relname ORDER BY c.relname), '{}'),
		        coalesce(array_agg(i.indisvalid ORDER BY c.relname), '{}')
		   FROM pg_index i
		   JOIN pg_class c ON c.oid = i.indexrelid
		   JOIN pg_class t ON t.oid = i.indrelid
		   JOIN pg_namespace n ON n.oid = t.relnamespace
		  WHERE t.relname = $1 AND n.nspname = current_schema()
		    AND c.relname LIKE $2`,
		string(r.table), indexNamePrefix+"%").Scan(&names, &valid)
	if err != nil {
		return nil, fmt.Errorf("read the table's extension indexes: %w", err)
	}
	out := make(map[string]bool, len(names))
	for i, name := range names {
		out[name] = i < len(valid) && valid[i]
	}
	return out, nil
}
