package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// The store side of change-based saves: design/18-concurrent-editing.md §2.2 and §2.3.
//
// The merge rule itself lives in changes.go, with no database in it. This file owns the
// parts that need one: the row lock, the revision check, the name column, and the
// `draft.save` / `schema.replace` audit entry that doubles as the change log. The log is
// the single source for both "did an array on this path move" (rule 2) and "who changed
// this", which is why it is written in the same transaction as the change it describes
// (E2).
//
// The two save paths are deliberately symmetric: a draft save and a schema save both
// apply a change set element-wise, all-or-nothing, advance their version, store the
// saver's name, and record the paths they touched.

// ErrConflict is returned by ApplyDraftChanges and ApplySchemaChanges when at least one
// change does not hold. It is the twin of ErrStaleRevision: the same 409 refusal, with
// per-element detail instead of "reload the whole thing". Nothing is written when it is
// returned (E4).
var ErrConflict = errors.New("change set conflicts")

// maxLoggedPaths caps the paths one save's change log carries. Past it the list stops and
// the save is recorded as a whole-array change of the root, so a later change set is
// checked conservatively against everything rather than against a log that quietly lies
// about being complete.
const maxLoggedPaths = 500

// savePageSize caps the saves a 200 or 409 returns to the merge editor (§2.3).
const savePageSize = 50

// SaveRef is one row of a draft's (or a schema's) save history: what the merge editor
// lists as "rev 5, Ben Okafor, built on version 3". Paths and Whole are the change log
// the conflict's last_changed_by is computed from.
type SaveRef struct {
	// Revision is the draft revision (or schema version) the save produced.
	Revision  int
	ActorName string
	At        time.Time
	// BaseVersion is the version the draft was built from at save time; nil when the
	// namespace has published nothing.
	BaseVersion *int
	Paths       []string
	Whole       []string
}

// ConflictReport is one change that did not hold, plus who last changed that path since
// the change set's base. LastChangedBy is nil when no save in the retained log touched it,
// which is the honest answer for a save older than the 50 the response carries.
type ConflictReport struct {
	Conflict
	LastChangedBy *SaveRef
}

// ApplyResult is a save that either applied or did not. Saves lists the colleagues' saves
// merged in, oldest first, so the editor can say what it merged with (§2.5).
type ApplyResult struct {
	Draft     Draft
	Schema    Schema
	Saves     []SaveRef
	Conflicts []ConflictReport
}

// querier is the read half shared by pgx.Tx and pgxpool.Pool, so the save log can be read
// inside the save's transaction or on its own.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// saveDetails builds the audit detail that makes a save its own change log: the revision
// it produced, the base it was made on, the version the draft was built from, and the
// paths it changed, split into element and whole-array changes.
//
// versionKey is "revision" for a draft and "schema_version" for a schema, so the audit
// feed keeps saying the thing it has always said for each.
func saveDetails(newRevision, base int, baseVersion *int, changes []Change, versionKey string) map[string]any {
	paths := Pointers(changes)
	whole := WholeArrays(changes)
	details := map[string]any{
		versionKey:           newRevision,
		"base_" + versionKey: base,
	}
	if baseVersion != nil {
		details["base_version"] = *baseVersion
	}
	if len(paths) > maxLoggedPaths {
		// The log would be incomplete, and a conflict check against half a log
		// is worse than against none: mark the save as moving the root.
		details["paths"] = paths[:maxLoggedPaths]
		details["path_count"] = len(paths)
		details["whole"] = []string{""}
		return details
	}
	if len(paths) > 0 {
		details["paths"] = paths
	}
	if len(whole) > 0 {
		details["whole"] = whole
	}
	return details
}

// writeSave records one save: the audit row that is also the change log. It takes the
// transaction rather than the pool for the reason WriteAudit documents — the log has to
// commit with the body it describes, or a conflict would be explained by a save that was
// rolled back.
func writeSave(ctx context.Context, tx pgx.Tx, action, target string, newRevision, base int,
	baseVersion *int, changes []Change, actor Entry, extra ...map[string]any) error {
	audit := actor
	audit.Action = action
	audit.Target = target
	audit.Details = saveDetails(newRevision, base, baseVersion, changes, versionKeyFor(action))
	for _, e := range extra {
		for k, v := range e {
			audit.Details[k] = v
		}
	}
	return WriteAudit(ctx, tx, audit)
}

// versionKeyFor names the detail key that carries the revision a save produced.
func versionKeyFor(action string) string {
	if action == "schema.replace" {
		return "schema_version"
	}
	return "revision"
}

// loggedSaveQuery reads the saves after a base, newest first. It orders by `at` — the
// index the migration adds — and by id as a tiebreak, because two saves can land in the
// same transaction clock tick.
const loggedSaveQuery = `
SELECT actor_name, details, at
  FROM audit_log
 WHERE target = $1 AND action = $2
   AND COALESCE((details->>'revision')::int, (details->>'schema_version')::int, 0) > $3
 ORDER BY at DESC, id DESC
 LIMIT $4`

// wholeArrayQuery reads every whole-array path logged after a base, across all saves, not
// just the page the response lists. Rule 2 must see all of them: a save 60 revisions back
// still moved an array this editor's base predates.
const wholeArrayQuery = `
SELECT DISTINCT w.value
  FROM audit_log a
  CROSS JOIN LATERAL jsonb_array_elements_text(
      CASE WHEN jsonb_typeof(a.details->'whole') = 'array'
           THEN a.details->'whole'
           ELSE '[]'::jsonb END) AS w(value)
 WHERE a.target = $1 AND a.action = $2
   AND COALESCE((a.details->>'revision')::int, (a.details->>'schema_version')::int, 0) > $3`

// loadSaves returns the saves after base, oldest first, at most savePageSize of them.
func loadSaves(ctx context.Context, q querier, action, target string, base int) ([]SaveRef, error) {
	rows, err := q.Query(ctx, loggedSaveQuery, target, action, base, savePageSize)
	if err != nil {
		return nil, fmt.Errorf("store: read save log: %w", err)
	}
	defer rows.Close()

	newestFirst := make([]SaveRef, 0, savePageSize)
	for rows.Next() {
		var (
			ref     SaveRef
			details []byte
		)
		if err := rows.Scan(&ref.ActorName, &details, &ref.At); err != nil {
			return nil, fmt.Errorf("store: scan save log: %w", err)
		}
		var logged saveLogDetail
		if err := json.Unmarshal(details, &logged); err == nil {
			ref.Revision = logged.newRevision()
			ref.BaseVersion = logged.BaseVersion
			ref.Paths = logged.Paths
			ref.Whole = logged.Whole
		}
		newestFirst = append(newestFirst, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read save log: %w", err)
	}

	// The query reads newest first so the LIMIT keeps the recent saves; the response
	// and the merge editor list them oldest first.
	for i, j := 0, len(newestFirst)-1; i < j; i, j = i+1, j-1 {
		newestFirst[i], newestFirst[j] = newestFirst[j], newestFirst[i]
	}
	return newestFirst, nil
}

// loadArrayMoves returns the arrays that moved as a whole after base, as rule 2 sees them.
func loadArrayMoves(ctx context.Context, q querier, action, target string, base int) (ArrayMoves, error) {
	rows, err := q.Query(ctx, wholeArrayQuery, target, action, base)
	if err != nil {
		return ArrayMoves{}, fmt.Errorf("store: read array moves: %w", err)
	}
	defer rows.Close()

	var moves ArrayMoves
	for rows.Next() {
		var pointer string
		if err := rows.Scan(&pointer); err != nil {
			return ArrayMoves{}, fmt.Errorf("store: scan array moves: %w", err)
		}
		moves.Add(pointer)
	}
	if err := rows.Err(); err != nil {
		return ArrayMoves{}, fmt.Errorf("store: read array moves: %w", err)
	}
	return moves, nil
}

// saveLogDetail is the decoded save audit detail. Every field is optional on read so a row
// written before this change still decodes to a usable (revision-only) entry.
type saveLogDetail struct {
	Revision      int      `json:"revision"`
	SchemaVersion int      `json:"schema_version"`
	BaseVersion   *int     `json:"base_version"`
	Paths         []string `json:"paths"`
	Whole         []string `json:"whole"`
}

// newRevision is whichever of the two version keys the entry carried.
func (d saveLogDetail) newRevision() int {
	if d.Revision != 0 {
		return d.Revision
	}
	return d.SchemaVersion
}

// lastChangedBy finds the newest save in refs whose change log covers pointer: it changed
// that exact path, something containing it (a whole array, say), or something inside it.
func lastChangedBy(refs []SaveRef, pointer string) *SaveRef {
	for i := len(refs) - 1; i >= 0; i-- {
		for _, changed := range refs[i].Paths {
			if pathCovers(changed, pointer) {
				return &refs[i]
			}
		}
	}
	return nil
}

// pathCovers reports whether one logged path and one conflicted path overlap: they are the
// same, or one contains the other. A save that set /abilities changed the value at
// /abilities/3/value, and a save that set /units/0 changed /units itself.
func pathCovers(changed, pointer string) bool {
	if changed == pointer {
		return true
	}
	return containsPath(changed, pointer) || containsPath(pointer, changed)
}

// containsPath reports whether outer is an ancestor of (or equal to) inner.
func containsPath(outer, inner string) bool {
	if outer == "" || inner == "" || len(inner) <= len(outer) {
		return false
	}
	return inner[:len(outer)] == outer && inner[len(outer)] == '/'
}

// ApplyDraftChanges applies a change set to a draft: element-wise, all-or-nothing, in one
// locked transaction (§2.2).
//
// baseRevision may be OLDER than the live revision — a colleague may have saved on top.
// That is not an error: each change is checked against the CURRENT body and against the
// arrays that moved since the base, so disjoint edits apply and only a genuine collision
// conflicts. A base NEWER than the live revision is malformed and refused as stale.
//
// Each check runs on the merged body before it is written; an error from one aborts the
// transaction and is returned unchanged.
func (d *DB) ApplyDraftChanges(ctx context.Context, ns string, cs *ChangeSet, actor Entry, check ...DraftCheck) (ApplyResult, error) {
	var result ApplyResult

	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var (
			body          []byte
			revision      int
			baseVersion   *int
			updatedByName string
		)
		err := tx.QueryRow(ctx,
			`SELECT body, revision, base_version, COALESCE(updated_by_name, '')
			   FROM config_draft
			  WHERE namespace = $1
			  FOR UPDATE`, ns).Scan(&body, &revision, &baseVersion, &updatedByName)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNamespaceNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock draft: %w", err)
		}
		if err := archivedGuard(ctx, tx, ns); err != nil {
			return err
		}
		if cs.BaseRevision > revision {
			return ErrStaleRevision
		}

		// Everything the rules need from the log, read inside the lock so no save
		// can slip in between the check and the write.
		moves, err := loadArrayMoves(ctx, tx, "draft.save", ns, cs.BaseRevision)
		if err != nil {
			return err
		}
		saves, err := loadSaves(ctx, tx, "draft.save", ns, cs.BaseRevision)
		if err != nil {
			return err
		}

		merged, err := ApplyChangeSet(body, cs, moves)
		if err != nil {
			return err
		}
		if !merged.Applied {
			// All-or-nothing: nothing is written. The revision did not move,
			// so the editor can resolve and resend against the same base.
			result.Draft = Draft{
				Namespace:     ns,
				Body:          body,
				Revision:      revision,
				BaseVersion:   baseVersion,
				UpdatedByName: updatedByName,
			}
			result.Saves = saves
			result.Conflicts = reportConflicts(merged.Conflicts, saves)
			return ErrConflict
		}

		if err := runChecks(merged.Body, check); err != nil {
			return err
		}

		next := revision + 1
		if err := tx.QueryRow(ctx,
			`UPDATE config_draft
			    SET body = $2, revision = $3, updated_by = $4, updated_by_name = $5,
			        updated_at = now()
			  WHERE namespace = $1
			  RETURNING updated_at`,
			ns, merged.Body, next, actor.ActorID, actor.ActorName).Scan(&result.Draft.UpdatedAt); err != nil {
			return fmt.Errorf("store: save draft: %w", err)
		}

		if err := writeSave(ctx, tx, "draft.save", ns, next, cs.BaseRevision,
			baseVersion, cs.Changes, actor); err != nil {
			return err
		}

		result.Draft.Namespace = ns
		result.Draft.Body = merged.Body
		result.Draft.Revision = next
		result.Draft.BaseVersion = baseVersion
		result.Draft.UpdatedBy = actor.ActorID
		result.Draft.UpdatedByName = actor.ActorName
		// The saves merged in are the ones read before this save existed; the
		// editor's own save is not news to it.
		result.Saves = saves
		return nil
	})
	if err != nil {
		return result, err
	}
	return result, nil
}

// reportConflicts attaches last_changed_by to each conflict from the same save log.
func reportConflicts(conflicts []Conflict, saves []SaveRef) []ConflictReport {
	reports := make([]ConflictReport, 0, len(conflicts))
	for _, c := range conflicts {
		reports = append(reports, ConflictReport{
			Conflict:      c,
			LastChangedBy: lastChangedBy(saves, Pointer(c.Path)),
		})
	}
	return reports
}

// ApplySchemaChanges is the schema twin of ApplyDraftChanges: a change set applied to the
// live schema, all-or-nothing, appended as the next schema version when every change holds
// (§2.6).
//
// A schema is never edited in place — config_schema is append-only — so the "revision" a
// save advances is the schema version, and rule 2 reads the schema.replace log.
//
// check, when non-nil, is given the merged body before it is written, with a SchemaEnv that
// reads through this transaction: a schema version that does not compile, or that breaks
// the data it governs, must not exist, and only the caller has the compiler. An error from it
// aborts the transaction and is returned unchanged.
func (d *DB) ApplySchemaChanges(ctx context.Context, ns string, cs *ChangeSet, check SchemaCheck, actor Entry) (ApplyResult, error) {
	var result ApplyResult
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var err error
		result, _, err = applySchemaChangesTx(ctx, tx, ns, cs, check, actor, nil)
		return err
	})
	return result, err
}

// applySchemaChangesTx is ApplySchemaChanges' body, run inside tx so a schema proposal can
// run it in a savepoint on submit and for real on approve. It also returns the schema the
// change set was merged onto. extra is merged into the schema.replace audit entry.
func applySchemaChangesTx(ctx context.Context, tx pgx.Tx, ns string, cs *ChangeSet, check SchemaCheck,
	actor Entry, extra map[string]any) (ApplyResult, Schema, error) {
	var result ApplyResult
	var previous Schema

	err := func() error {
		// The namespace row is the lock: config_schema has one row per version, so
		// there is no single row to lock, and two replaces must not compute the same
		// next version.
		var exists int
		if err := tx.QueryRow(ctx,
			`SELECT 1 FROM config_namespace WHERE name = $1 FOR UPDATE`, ns).Scan(&exists); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNamespaceNotFound
			}
			return fmt.Errorf("store: lock namespace: %w", err)
		}
		if err := archivedGuard(ctx, tx, ns); err != nil {
			return err
		}

		var current Schema
		if err := tx.QueryRow(ctx, latestSchemaQuery, ns).Scan(
			&current.Namespace, &current.SchemaVersion, &current.Body,
			&current.CreatedBy, &current.CreatedByName, &current.CreatedAt,
		); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNamespaceNotFound
			}
			return fmt.Errorf("store: current schema: %w", err)
		}
		if cs.BaseSchemaVersion > current.SchemaVersion {
			return ErrStaleSchema
		}
		previous = current

		moves, err := loadArrayMoves(ctx, tx, "schema.replace", ns, cs.BaseSchemaVersion)
		if err != nil {
			return err
		}
		saves, err := loadSaves(ctx, tx, "schema.replace", ns, cs.BaseSchemaVersion)
		if err != nil {
			return err
		}

		merged, err := ApplyChangeSet(current.Body, cs, moves)
		if err != nil {
			return err
		}
		if !merged.Applied {
			result.Schema = current
			result.Saves = saves
			result.Conflicts = reportConflicts(merged.Conflicts, saves)
			return ErrConflict
		}

		env := &SchemaEnv{ctx: ctx, q: tx, Namespace: ns, Current: current}
		if check != nil {
			if err := check(env, merged.Body); err != nil {
				return err
			}
		}

		next := current.SchemaVersion + 1
		inserted, err := appendSchemaVersion(ctx, tx, ns, next, merged.Body, actor)
		if err != nil {
			return err
		}
		if err := writeSave(ctx, tx, "schema.replace", ns, next, cs.BaseSchemaVersion,
			nil, cs.Changes, actor, env.AuditDetails, extra); err != nil {
			return err
		}

		result.Schema = inserted
		result.Saves = saves
		return nil
	}()
	return result, previous, err
}

// appendSchemaVersion inserts one immutable schema version, stamped with the author's ID
// and display name.
func appendSchemaVersion(ctx context.Context, tx pgx.Tx, ns string, version int, body []byte, actor Entry) (Schema, error) {
	var s Schema
	if err := tx.QueryRow(ctx,
		`INSERT INTO config_schema (namespace, schema_version, body, created_by, created_by_name)
		 VALUES ($1, $2, $3, $4, $5)
		 RETURNING namespace, schema_version, body, created_by, created_by_name, created_at`,
		ns, version, body, actor.ActorID, actor.ActorName).Scan(
		&s.Namespace, &s.SchemaVersion, &s.Body,
		&s.CreatedBy, &s.CreatedByName, &s.CreatedAt,
	); err != nil {
		return Schema{}, fmt.Errorf("store: insert schema: %w", err)
	}
	return s, nil
}
