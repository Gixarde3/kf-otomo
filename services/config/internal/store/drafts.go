package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Draft is one row of config_draft: a namespace's mutable working document, plus the
// optimistic-locking state a save has to present. BaseVersion is nil until a version
// ticket sets it.
//
// UpdatedByName is the saver's display name, denormalized at write time (§2.4, E1). It is
// "" for a row written before the column existed, and a reader falls back to UpdatedBy
// then: a historical name is not knowable, and the account id is the honest answer.
type Draft struct {
	Namespace     string
	Body          json.RawMessage
	Revision      int
	BaseVersion   *int
	UpdatedBy     string
	UpdatedByName string
	UpdatedAt     time.Time
}

// DraftSaved is what SaveDraft returns: the new revision and when it was written.
type DraftSaved struct {
	Revision  int
	UpdatedAt time.Time
}

// DraftCheck inspects the body a draft save is about to write. A non-nil error aborts the
// save inside its transaction and is returned to the caller unchanged, which is how a
// per-namespace rule refuses a document without the store knowing what the rule is.
type DraftCheck func(body []byte) error

// runChecks applies each check in order and stops at the first refusal.
func runChecks(body []byte, checks []DraftCheck) error {
	for _, c := range checks {
		if c == nil {
			continue
		}
		if err := c(body); err != nil {
			return err
		}
	}
	return nil
}

// ErrStaleRevision is returned by SaveDraft when the caller's revision is no longer
// the draft's current one, i.e. someone else saved first. It is a sentinel so the API
// layer can map it to a 409 without inspecting a row count.
var ErrStaleRevision = errors.New("stale draft revision")

// draftQuery reads the one draft row a namespace can have. config_draft's namespace is
// its primary key, so no ordering is needed.
const draftQuery = `
SELECT namespace, body, revision, base_version, updated_by,
       COALESCE(updated_by_name, ''), updated_at
  FROM config_draft
 WHERE namespace = $1`

// Draft returns the namespace's working draft.
//
// A namespace that does not exist returns ErrNamespaceNotFound.
func (d *DB) Draft(ctx context.Context, ns string) (Draft, error) {
	var draft Draft
	err := d.Pool.QueryRow(ctx, draftQuery, ns).Scan(
		&draft.Namespace,
		&draft.Body,
		&draft.Revision,
		&draft.BaseVersion,
		&draft.UpdatedBy,
		&draft.UpdatedByName,
		&draft.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Draft{}, ErrNamespaceNotFound
	}
	if err != nil {
		return Draft{}, fmt.Errorf("store: read draft: %w", err)
	}
	return draft, nil
}

// SaveDraft replaces ns's draft body, advancing revision by one, and records the act in
// the audit log — all in one transaction.
//
// The row is locked FOR UPDATE and the caller's revision is compared against the locked
// one, so two saves at the same revision cannot both win: the loser blocks, reads the
// revision the winner committed, and gets ErrStaleRevision. The namespace check is the
// lock's own no-rows case, so an unknown namespace is ErrNamespaceNotFound.
//
// This is the whole-document PUT (E5): callers that mean "make the draft equal this"
// — seeding, imports, a push from a game's repository. It keeps the revision check, so it
// still cannot overwrite a save it did not see. What it gained with design/18 is a change
// log: the old body is diffed against the new one by the same rules a PATCH uses, and the
// result is written to the audit entry, so a colleague's later change set is checked
// element by element against this save instead of conflicting on everything.
func (d *DB) SaveDraft(ctx context.Context, ns string, body []byte, revision int, actor Entry, check ...DraftCheck) (DraftSaved, error) {
	var saved DraftSaved

	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var (
			current     []byte
			baseVersion *int
		)
		err := tx.QueryRow(ctx,
			`SELECT body, revision, base_version
			   FROM config_draft
			  WHERE namespace = $1
			  FOR UPDATE`, ns).Scan(&current, &saved.Revision, &baseVersion)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNamespaceNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock draft: %w", err)
		}
		if err := archivedGuard(ctx, tx, ns); err != nil {
			return err
		}
		if saved.Revision != revision {
			return ErrStaleRevision
		}
		if err := runChecks(body, check); err != nil {
			return err
		}

		// The log is written from a diff rather than from the caller's word: a PUT
		// names no elements, and rule 2 asks what moved, not what was sent.
		changes, err := DiffChanges(current, body)
		if err != nil {
			return fmt.Errorf("store: diff draft: %w", err)
		}

		next := saved.Revision + 1
		if err := tx.QueryRow(ctx,
			`UPDATE config_draft
			    SET body = $2, revision = $3, updated_by = $4, updated_by_name = $5,
			        updated_at = now()
			  WHERE namespace = $1
			  RETURNING revision, updated_at`,
			ns, body, next, actor.ActorID, actor.ActorName).Scan(&saved.Revision, &saved.UpdatedAt); err != nil {
			return fmt.Errorf("store: save draft: %w", err)
		}

		return writeSave(ctx, tx, "draft.save", ns, saved.Revision, revision,
			baseVersion, changes, actor)
	})
	if err != nil {
		return DraftSaved{}, err
	}
	return saved, nil
}
