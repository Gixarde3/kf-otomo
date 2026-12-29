package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Schema is one row of config_schema: an immutable schema version for a namespace.
//
// CreatedByName is the author's display name, denormalized at write time (§2.4, E1). It is
// "" for a version written before the column existed, and the API falls back to CreatedBy.
type Schema struct {
	Namespace     string
	SchemaVersion int
	Body          json.RawMessage
	CreatedBy     string
	CreatedByName string
	CreatedAt     time.Time
}

// ErrNamespaceNotFound is returned by the schema accessors when the namespace does not
// exist. It is a sentinel so the API layer can map it to a 404 without inspecting the
// driver error.
var ErrNamespaceNotFound = errors.New("namespace not found")

// ErrStaleSchema is returned by ReplaceSchema when the caller's expected schema version
// is no longer the namespace's current one, i.e. someone else replaced it first. It is a
// sentinel so the API layer can map it to a 409 without inspecting the row it read.
var ErrStaleSchema = errors.New("stale schema version")

// StaleSchemaError is the concrete form of ErrStaleSchema. It carries the schema that is
// current so the API's 409 can return it; errors.Is(err, ErrStaleSchema) still reports
// true.
type StaleSchemaError struct {
	Current Schema
}

func (e *StaleSchemaError) Error() string {
	return fmt.Sprintf("schema v%d was saved since the expected version", e.Current.SchemaVersion)
}

func (e *StaleSchemaError) Unwrap() error { return ErrStaleSchema }

// latestSchemaQuery reads the highest schema_version for a namespace. CreateNamespace
// always writes version 1, so an existing namespace always has a row; no rows means
// the namespace itself is unknown.
const latestSchemaQuery = `
SELECT namespace, schema_version, body, created_by,
       COALESCE(created_by_name, ''), created_at
  FROM config_schema
 WHERE namespace = $1
 ORDER BY schema_version DESC
 LIMIT 1`

// LatestSchema returns the namespace's highest schema version.
//
// A namespace that does not exist returns ErrNamespaceNotFound.
func (d *DB) LatestSchema(ctx context.Context, ns string) (Schema, error) {
	var s Schema
	err := d.Pool.QueryRow(ctx, latestSchemaQuery, ns).Scan(
		&s.Namespace,
		&s.SchemaVersion,
		&s.Body,
		&s.CreatedBy,
		&s.CreatedByName,
		&s.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Schema{}, ErrNamespaceNotFound
	}
	if err != nil {
		return Schema{}, fmt.Errorf("store: latest schema: %w", err)
	}
	return s, nil
}

// ReplaceSchema appends a new schema version for ns and records the act in the audit
// log, all in one transaction.
//
// expected is the optimistic-locking precondition: when it is non-nil the namespace's
// current schema version must equal *expected or the call returns *StaleSchemaError and
// writes nothing. nil means "no check" and is only for internal callers that have just
// observed the version themselves (the seed run); the HTTP handler always passes the
// version the client presented, never nil.
//
// The namespace row is locked FOR UPDATE before the next version is computed, which is
// what serialises concurrent replaces: without it two transactions could both read the
// same MAX and race for the same primary key. An unknown namespace returns
// ErrNamespaceNotFound.
//
// Each check runs once the precondition holds and before the version is written, with a
// SchemaEnv reading through this transaction; an error from one aborts the replace and is
// returned unchanged. The seed run passes none.
func (d *DB) ReplaceSchema(ctx context.Context, ns string, body []byte, expected *int, actor Entry, check ...SchemaCheck) (Schema, error) {
	var s Schema

	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var locked int
		if err := tx.QueryRow(ctx,
			`SELECT 1 FROM config_namespace WHERE name = $1 FOR UPDATE`, ns).Scan(&locked); err != nil {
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
			&current.Namespace,
			&current.SchemaVersion,
			&current.Body,
			&current.CreatedBy,
			&current.CreatedByName,
			&current.CreatedAt,
		); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNamespaceNotFound
			}
			return fmt.Errorf("store: current schema: %w", err)
		}

		if expected != nil && current.SchemaVersion != *expected {
			return &StaleSchemaError{Current: current}
		}
		env := &SchemaEnv{ctx: ctx, q: tx, Namespace: ns, Current: current}
		for _, c := range check {
			if err := c(env, body); err != nil {
				return err
			}
		}
		next := current.SchemaVersion + 1

		// The audit entry of a PUT is a change log like a PATCH's (E5): the diff
		// between the version being replaced and the one replacing it, by §2.1's
		// rules, so a later change set merges element by element against it.
		changes, err := DiffChanges(current.Body, body)
		if err != nil {
			return fmt.Errorf("store: diff schema: %w", err)
		}

		inserted, err := appendSchemaVersion(ctx, tx, ns, next, body, actor)
		if err != nil {
			return err
		}
		s = inserted

		return writeSave(ctx, tx, "schema.replace", ns, next, current.SchemaVersion,
			nil, changes, actor, env.AuditDetails)
	})
	if err != nil {
		return Schema{}, err
	}
	return s, nil
}
