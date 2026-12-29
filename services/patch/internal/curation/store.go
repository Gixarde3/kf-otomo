package curation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
)

// EvalTimeout bounds one evaluation of one rule. It is applied in the database as a
// statement_timeout, not only as a context deadline, so a runaway statement is cancelled by
// Postgres instead of being abandoned on a connection that is still working.
const EvalTimeout = 10 * time.Second

// lockNamespace namespaces the advisory-lock key, so a lock on a list name cannot collide
// with a lock another subsystem takes on a string that happens to be equal.
const lockNamespace = "patch.curation/"

// EngineVersion is the version of this code's rule engine: what a rule document means to it.
// Bump it in any change after which the same document selects different recordings, or a
// rule older code refuses becomes valid (a new filter, a new field). A copy running a higher
// engine is treated as holding newer rules than one running a lower, whatever the release, so
// during a rolling deploy the old copies leave the snapshots to the new ones.
const EngineVersion = 1

// WorkerTTL is how long a copy's check-in counts as live. A copy that holds newer rules is
// deferred to only while it has checked in this recently, so the guard cannot wedge the
// worker forever: if the newer copy is gone (a rollback of the code, a copy that was stopped)
// the others take over its snapshots after this long. It is far longer than a pass, which
// checks in every TickInterval, so a slow pass does not let an older copy in.
const WorkerTTL = 10 * time.Minute

// Generation orders the rules two copies hold: the engine first, then when the channel head
// they read last moved. Config moves the head on a publish and on a rollback alike, always
// setting its time, so the copy that has read the later head holds the rules the operator
// most recently chose. Snapshots record the Generation that wrote them.
type Generation struct {
	Engine  int
	RulesAt time.Time
}

// Match is one recording a rule selected: the identifying fields and what the caller needs
// to show it, not the bytes and not the player list.
type Match struct {
	ID        string
	CreatedAt time.Time
	Tags      []string
	Meta      json.RawMessage
}

// Snapshot is the stored result of one rule's last evaluation.
type Snapshot struct {
	List       string
	IDs        []string
	Size       int
	ComputedAt time.Time
	RuleHash   string
}

// Outcome says what Refresh did, so the worker can log and a test can assert.
type Outcome string

const (
	// Recomputed: the rule was due (never computed, its hash changed, or its refresh
	// elapsed), was evaluated, and its snapshot was written.
	Recomputed Outcome = "recomputed"
	// Fresh: a snapshot made by this rule exists and is younger than its refresh. Nothing
	// was evaluated, which is what holds a list stable between refreshes.
	Fresh Outcome = "fresh"
	// Locked: another replica holds this list's lock, so it is computing (or just
	// computed) it. This replica does nothing.
	Locked Outcome = "locked"
	// Superseded: the stored snapshot is newer than this result, so the result was not
	// stored: it was computed later, or by the rules of a newer Generation that a live copy
	// still holds.
	Superseded Outcome = "superseded"
)

// Store is the snapshot table plus the evaluator, both on Patch's own database.
type Store struct {
	pool *pgxpool.Pool

	// OnEvaluate, when set, is called each time a rule's query is about to run. Tests count
	// evaluations with it; production leaves it nil.
	OnEvaluate func(list string)
}

// NewStore returns a Store over pool, the recordings database.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Pool returns the recordings pool the Store reads and writes.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Evaluate runs a rule's selection now against the recordings and returns the matches in
// rule order. It writes nothing; Refresh and Preview both build on it.
func (s *Store) Evaluate(ctx context.Context, c *Compiled, now time.Time) ([]Match, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("curation: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	return s.evaluateIn(ctx, tx, c, now)
}

func (s *Store) evaluateIn(ctx context.Context, tx pgx.Tx, c *Compiled, now time.Time) ([]Match, error) {
	if s.OnEvaluate != nil {
		s.OnEvaluate(c.Name)
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", EvalTimeout.Milliseconds())); err != nil {
		return nil, fmt.Errorf("curation: set timeout: %w", err)
	}
	sql, args := selectSQL(c, now.Add(-c.WindowD))
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("curation: evaluate %q: %w", c.Name, err)
	}
	defer rows.Close()

	out := make([]Match, 0, c.Limit)
	for rows.Next() {
		var (
			m    Match
			meta []byte
		)
		if err := rows.Scan(&m.ID, &m.CreatedAt, &m.Tags, &meta); err != nil {
			return nil, fmt.Errorf("curation: scan: %w", err)
		}
		m.Meta = json.RawMessage(meta)
		if m.Tags == nil {
			m.Tags = []string{}
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("curation: evaluate %q: %w", c.Name, err)
	}
	return out, nil
}

// Refresh recomputes one rule's snapshot if it is due, and does nothing otherwise.
//
// Due means: no snapshot, or one made by a different rule (hash), or one at least `refresh`
// old. Anything else is Fresh, and a Fresh list is not touched: new recordings do not enter
// it until the next refresh, which is what makes a curated list stable for a player who is
// reading it.
//
// Two replicas calling this at once cannot both write. The whole decision runs in one
// transaction that first takes a transaction-scoped advisory lock keyed on the list name,
// with pg_try_advisory_xact_lock so the loser returns Locked immediately instead of queueing
// behind a statement that will have made it redundant. The loser's next tick finds a fresh
// snapshot. The upsert is additionally conditional on computed_at advancing, so even a
// lock that somehow failed to exclude (a pooler that does not pin sessions, say) could never
// let an older result replace a newer one.
//
// gen is the Generation of the rules c came from. The upsert also refuses to replace a
// snapshot a newer Generation wrote while a copy holding that Generation is live (see
// supersededBy), so a copy with older rules cannot rewrite a list to its older definition;
// it gets Superseded instead.
func (s *Store) Refresh(ctx context.Context, c *Compiled, gen Generation, now time.Time) (Outcome, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("curation: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var got bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`,
		lockNamespace+c.Name).Scan(&got); err != nil {
		return "", fmt.Errorf("curation: lock %q: %w", c.Name, err)
	}
	if !got {
		return Locked, nil
	}
	// Shared with the other snapshot writers, exclusive with a retention-sweep batch: the
	// sweep spares what the stored snapshots name, so it must not run its delete between this
	// evaluation and the commit of the snapshot it produces (see recording.SnapshotLockKey).
	// A sweep batch is one short statement, so the wait is short.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, recording.SnapshotLockKey); err != nil {
		return "", fmt.Errorf("curation: snapshot lock %q: %w", c.Name, err)
	}

	var (
		computed time.Time
		hash     string
	)
	err = tx.QueryRow(ctx,
		`SELECT computed_at, rule_hash FROM curation_snapshot WHERE list_name = $1`, c.Name).Scan(&computed, &hash)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return "", fmt.Errorf("curation: read snapshot %q: %w", c.Name, err)
	default:
		if hash == c.Hash && now.Before(computed.Add(c.RefreshD)) {
			return Fresh, nil
		}
	}

	matches, err := s.evaluateIn(ctx, tx, c, now)
	if err != nil {
		return "", err
	}
	ids := make([]string, len(matches))
	for i, m := range matches {
		ids[i] = m.ID
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO curation_snapshot (list_name, recording_ids, computed_at, rule_hash, rules_engine, rules_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (list_name) DO UPDATE
		   SET recording_ids = EXCLUDED.recording_ids,
		       computed_at   = EXCLUDED.computed_at,
		       rule_hash     = EXCLUDED.rule_hash,
		       rules_engine  = EXCLUDED.rules_engine,
		       rules_at      = EXCLUDED.rules_at
		 WHERE curation_snapshot.computed_at <= EXCLUDED.computed_at
		   AND NOT `+supersededBy("curation_snapshot", "$5", "$6", "$7"),
		c.Name, ids, now, c.Hash, gen.Engine, gen.RulesAt, WorkerTTL.Seconds())
	if err != nil {
		return "", fmt.Errorf("curation: write snapshot %q: %w", c.Name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("curation: commit %q: %w", c.Name, err)
	}
	if tag.RowsAffected() == 0 {
		return Superseded, nil
	}
	return Recomputed, nil
}

// supersededBy is the SQL condition "the snapshot row alias was written by a Generation newer
// than (engine, at), and a copy holding at least that Generation checked in within ttl
// seconds". Refresh and Prune both refuse to touch such a row. The second half is what lets
// the guard lapse: a newer copy that is gone stops protecting its rows after WorkerTTL.
func supersededBy(alias, engine, at, ttl string) string {
	return fmt.Sprintf(`(
		(%[1]s.rules_engine, %[1]s.rules_at) > (%[2]s::int, %[3]s::timestamptz)
		AND EXISTS (SELECT 1 FROM curation_worker w
		             WHERE w.seen_at > now() - make_interval(secs => %[4]s::float8)
		               AND (w.rules_engine, w.rules_at) >= (%[1]s.rules_engine, %[1]s.rules_at)))`,
		alias, engine, at, ttl)
}

// CheckIn records that worker is running with gen, and reports whether another copy that
// checked in within WorkerTTL holds a newer Generation. Such a copy owns refresh and prune
// until this one has read the same rules. It also forgets workers not seen for a day.
func (s *Store) CheckIn(ctx context.Context, worker string, gen Generation) (bool, error) {
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO curation_worker (worker_id, rules_engine, rules_at, seen_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (worker_id) DO UPDATE
		   SET rules_engine = EXCLUDED.rules_engine,
		       rules_at     = EXCLUDED.rules_at,
		       seen_at      = EXCLUDED.seen_at`, worker, gen.Engine, gen.RulesAt); err != nil {
		return false, fmt.Errorf("curation: check in: %w", err)
	}
	if _, err := s.pool.Exec(ctx,
		`DELETE FROM curation_worker WHERE seen_at < now() - interval '1 day'`); err != nil {
		return false, fmt.Errorf("curation: forget old workers: %w", err)
	}
	var newer bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM curation_worker
		                WHERE worker_id <> $1
		                  AND seen_at > now() - make_interval(secs => $4::float8)
		                  AND (rules_engine, rules_at) > ($2::int, $3::timestamptz))`,
		worker, gen.Engine, gen.RulesAt, WorkerTTL.Seconds()).Scan(&newer); err != nil {
		return false, fmt.Errorf("curation: read workers: %w", err)
	}
	return newer, nil
}

// Snapshots returns every stored snapshot keyed by list name, with the ids.
func (s *Store) Snapshots(ctx context.Context) (map[string]Snapshot, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT list_name, recording_ids, computed_at, rule_hash FROM curation_snapshot`)
	if err != nil {
		return nil, fmt.Errorf("curation: read snapshots: %w", err)
	}
	defer rows.Close()

	out := map[string]Snapshot{}
	for rows.Next() {
		var sn Snapshot
		if err := rows.Scan(&sn.List, &sn.IDs, &sn.ComputedAt, &sn.RuleHash); err != nil {
			return nil, fmt.Errorf("curation: scan snapshot: %w", err)
		}
		if sn.IDs == nil {
			sn.IDs = []string{}
		}
		sn.Size = len(sn.IDs)
		out[sn.List] = sn
	}
	return out, rows.Err()
}

// Prune deletes the snapshots of every list not in keep. A rule that is disabled or gone
// leaves no snapshot behind, so re-enabling it later starts from a computation instead of
// serving a result that was current when it was last on.
//
// gen is the Generation of the rules keep came from. A snapshot written by a newer Generation
// that a live copy holds is never deleted: this copy does not know that list, and the list may
// be what keeps a recording from the retention sweep (design/38-replica-audit.md, risk 3).
func (s *Store) Prune(ctx context.Context, keep []string, gen Generation) error {
	if keep == nil {
		keep = []string{}
	}
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM curation_snapshot s
		 WHERE NOT (s.list_name = ANY($1::text[]))
		   AND NOT `+supersededBy("s", "$2", "$3", "$4"),
		keep, gen.Engine, gen.RulesAt, WorkerTTL.Seconds()); err != nil {
		return fmt.Errorf("curation: prune: %w", err)
	}
	return nil
}
