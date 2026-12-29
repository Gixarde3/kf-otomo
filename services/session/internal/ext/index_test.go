package ext

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// fakeRow is the one aggregate row existing() reads: the index names and whether each is
// valid.
type fakeRow struct {
	names []string
	valid []bool
	err   error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	names, ok := dest[0].(*[]string)
	if !ok {
		return errors.New("fakeRow: the first destination is not *[]string")
	}
	valid, ok := dest[1].(*[]bool)
	if !ok {
		return errors.New("fakeRow: the second destination is not *[]bool")
	}
	*names, *valid = r.names, r.valid
	return nil
}

// fakeQuerier records every statement reconciliation runs, and keeps its own idea of which
// indexes exist so a second reconcile sees the first one's work.
type fakeQuerier struct {
	mu      sync.Mutex
	indexes []string
	valid   map[string]bool
	sql     []string // every statement, query or exec
	execs   []string // exec statements, in order
	rowErr  error
	execErr error
}

func newFakeQuerier(existing ...string) *fakeQuerier {
	return &fakeQuerier{indexes: append([]string(nil), existing...), valid: map[string]bool{}}
}

func (q *fakeQuerier) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sql = append(q.sql, sql)
	if q.rowErr != nil {
		return fakeRow{err: q.rowErr}
	}
	valid := make([]bool, len(q.indexes))
	for i, name := range q.indexes {
		valid[i] = q.valid[name]
	}
	return fakeRow{names: append([]string(nil), q.indexes...), valid: valid}
}

func (q *fakeQuerier) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sql = append(q.sql, sql)
	q.execs = append(q.execs, sql)
	if q.execErr != nil {
		return pgconn.CommandTag{}, q.execErr
	}
	fields := strings.Fields(sql)
	switch {
	case strings.HasPrefix(sql, "CREATE INDEX"):
		// CREATE INDEX CONCURRENTLY IF NOT EXISTS <name> ON ...
		if len(fields) > 6 {
			q.indexes = append(q.indexes, fields[6])
			q.valid[fields[6]] = true
		}
	case strings.HasPrefix(sql, "DROP INDEX"):
		// DROP INDEX CONCURRENTLY IF EXISTS <name>
		if len(fields) > 5 {
			name := fields[5]
			kept := q.indexes[:0]
			for _, had := range q.indexes {
				if had != name {
					kept = append(kept, had)
				}
			}
			q.indexes = kept
			delete(q.valid, name)
		}
	}
	return pgconn.CommandTag{}, nil
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// TestReconcileOffExecutesNothing is the acceptance criterion for the flag: with
// SESSION_EXT_INDEXES off, a document that declares indexes causes no SQL at all — not a
// lookup, not a create, not a probe. What it does is say what it would have built.
func TestReconcileOffExecutesNothing(t *testing.T) {
	d := mustParse(t, published)
	q := newFakeQuerier()
	if err := NewReconciler(q, PlayerProfile, false, quietLog()).Reconcile(context.Background(), d); err != nil {
		t.Fatalf("Reconcile = %v, want nil", err)
	}
	if len(q.sql) != 0 {
		t.Fatalf("the off path ran %d statements: %v", len(q.sql), q.sql)
	}
	if len(q.indexes) != 0 {
		t.Fatalf("the off path left indexes behind: %v", q.indexes)
	}
}

// TestReconcileCreatesDeclaredIndexes: on, the declared field becomes the expression index the
// design describes, by its derived name.
func TestReconcileCreatesDeclaredIndexes(t *testing.T) {
	d := mustParse(t, `{"schema":{"type":"object","additionalProperties":false,
		"properties":{"elo":{"type":"number"},"streak":{"type":"integer"}}},
		"indexes":[{"path":"elo","type":"number"},{"path":"streak","type":"integer"}]}`)
	q := newFakeQuerier()
	if err := NewReconciler(q, PlayerProfile, true, quietLog()).Reconcile(context.Background(), d); err != nil {
		t.Fatalf("Reconcile = %v, want nil", err)
	}
	if len(q.execs) != 2 {
		t.Fatalf("execs = %v, want two creates", q.execs)
	}
	want := []string{
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS player_profile_ext_elo_idx ON player_profile (((ext ->> 'elo')::numeric))",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS player_profile_ext_streak_idx ON player_profile (((ext ->> 'streak')::bigint))",
	}
	for i, w := range want {
		if q.execs[i] != w {
			t.Errorf("exec %d = %q, want %q", i, q.execs[i], w)
		}
	}
	// The lookup only ever asks about this package's own names, so an index added by hand
	// or by a migration is never a candidate for dropping.
	if got := q.sql[0]; !strings.Contains(got, "c.relname LIKE $2") {
		t.Errorf("the lookup does not filter by name prefix: %s", got)
	}
}

// TestReconcileIsIdempotent: a second run over an unchanged document and an unchanged table
// issues no DDL, which is what makes it safe to run on every document change.
func TestReconcileIsIdempotent(t *testing.T) {
	d := mustParse(t, published)
	q := newFakeQuerier()
	r := NewReconciler(q, PlayerProfile, true, quietLog())
	if err := r.Reconcile(context.Background(), d); err != nil {
		t.Fatalf("the first Reconcile = %v", err)
	}
	before := len(q.execs)
	if err := r.Reconcile(context.Background(), d); err != nil {
		t.Fatalf("the second Reconcile = %v", err)
	}
	if len(q.execs) != before {
		t.Fatalf("the second run issued %v, want no DDL", q.execs[before:])
	}
}

// TestReconcileDropsIndexesTheDocumentNoLongerDeclares: dropping a field from the schema stops
// paying for its index, which is the other half of reconciling.
func TestReconcileDropsIndexesTheDocumentNoLongerDeclares(t *testing.T) {
	d := mustParse(t, published) // declares elo only
	q := newFakeQuerier("player_profile_ext_streak_idx")
	q.valid["player_profile_ext_streak_idx"] = true

	if err := NewReconciler(q, PlayerProfile, true, quietLog()).Reconcile(context.Background(), d); err != nil {
		t.Fatalf("Reconcile = %v", err)
	}
	var dropped, created bool
	for _, e := range q.execs {
		if e == "DROP INDEX CONCURRENTLY IF EXISTS player_profile_ext_streak_idx" {
			dropped = true
		}
		if strings.Contains(e, "CREATE INDEX") {
			created = true
		}
	}
	if !dropped {
		t.Errorf("execs = %v, want the undeclared index dropped", q.execs)
	}
	if !created {
		t.Errorf("execs = %v, want the declared index created", q.execs)
	}
}

// TestReconcileRebuildsAnInvalidIndex: CREATE INDEX CONCURRENTLY IF NOT EXISTS does nothing for
// a name that exists, so an index left invalid by an interrupted build has to be dropped first
// or it stays half-built for ever.
func TestReconcileRebuildsAnInvalidIndex(t *testing.T) {
	d := mustParse(t, published)
	q := newFakeQuerier("player_profile_ext_elo_idx") // present, and not valid
	if err := NewReconciler(q, PlayerProfile, true, quietLog()).Reconcile(context.Background(), d); err != nil {
		t.Fatalf("Reconcile = %v", err)
	}
	if len(q.execs) != 2 ||
		q.execs[0] != "DROP INDEX CONCURRENTLY IF EXISTS player_profile_ext_elo_idx" ||
		!strings.HasPrefix(q.execs[1], "CREATE INDEX") {
		t.Fatalf("execs = %v, want the invalid index dropped then created", q.execs)
	}
}

// TestReconcileReportsAFailure: a failed create is returned, because the caller logs it and the
// next document change retries. It must not be swallowed, and it must not stop the document
// being used — validation does not depend on an index.
func TestReconcileReportsAFailure(t *testing.T) {
	d := mustParse(t, published)
	q := newFakeQuerier()
	q.execErr = errors.New("permission denied")
	if err := NewReconciler(q, PlayerProfile, true, quietLog()).Reconcile(context.Background(), d); err == nil {
		t.Fatal("Reconcile = nil, want the create's failure")
	}
	if err := d.Validate([]byte(`{"elo":1}`)); err != nil {
		t.Errorf("a failed reconcile broke validation: %v", err)
	}
}
