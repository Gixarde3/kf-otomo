package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// rowQuerier is the read surface SchemaEnv needs, shared by pgx.Tx and the pool, so the
// same reads serve a schema save (inside its transaction) and a version cut or a draft
// validation (outside one).
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// SchemaCheck inspects a schema version about to be written: next is its body, and env
// reads the data the version will govern. A non-nil error aborts the save and is returned
// unchanged, so the caller can map it to its own refusal.
type SchemaCheck func(env *SchemaEnv, next []byte) error

// SchemaEnv reads what a schema change touches: the namespace's own data, and the
// schemas and versions of the namespaces its references point into or that point into it.
// Inside a schema save it reads through the save's transaction, which holds the
// namespace's lock, so the data cannot change between the check and the write.
type SchemaEnv struct {
	ctx context.Context
	q   rowQuerier

	// Namespace is the namespace being checked.
	Namespace string
	// Current is the schema version being replaced; zero for a reader that is not
	// part of a save.
	Current Schema

	// AuditDetails, set by a check, is merged into the save's audit entry: how a
	// schema save that an admin forced through is told apart in the log.
	AuditDetails map[string]any
}

// Env returns a SchemaEnv for ns that reads outside any transaction.
func (d *DB) Env(ctx context.Context, ns string) *SchemaEnv {
	return &SchemaEnv{ctx: ctx, q: d.Pool, Namespace: ns}
}

// Draft returns the namespace's working draft body.
func (e *SchemaEnv) Draft() ([]byte, error) {
	var body []byte
	err := e.q.QueryRow(e.ctx, `SELECT body FROM config_draft WHERE namespace = $1`, e.Namespace).Scan(&body)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNamespaceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: read draft: %w", err)
	}
	return body, nil
}

// VersionData is a version's document together with the schema it was cut under.
type VersionData struct {
	Namespace     string
	Version       int
	SchemaVersion int
	Body          json.RawMessage
	SchemaBody    json.RawMessage
}

const versionDataQuery = `
SELECT v.namespace, v.version, v.schema_version, v.body, s.body
  FROM config_version v
  JOIN config_schema s ON s.namespace = v.namespace AND s.schema_version = v.schema_version
 WHERE v.namespace = $1`

// LatestVersion returns the namespace's newest version, or ok false when it has none.
func (e *SchemaEnv) LatestVersion() (VersionData, bool, error) {
	return e.LatestVersionOf(e.Namespace)
}

// LatestVersionOf returns ns's newest version, or ok false when it has none or ns does
// not exist.
func (e *SchemaEnv) LatestVersionOf(ns string) (VersionData, bool, error) {
	return e.versionData(versionDataQuery+` ORDER BY v.version DESC LIMIT 1`, ns)
}

// VersionOf returns one version of ns, or ok false when there is no such version.
func (e *SchemaEnv) VersionOf(ns string, version int) (VersionData, bool, error) {
	return e.versionData(versionDataQuery+` AND v.version = $2`, ns, version)
}

func (e *SchemaEnv) versionData(query string, args ...any) (VersionData, bool, error) {
	var v VersionData
	err := e.q.QueryRow(e.ctx, query, args...).Scan(
		&v.Namespace, &v.Version, &v.SchemaVersion, &v.Body, &v.SchemaBody)
	if errors.Is(err, pgx.ErrNoRows) {
		return VersionData{}, false, nil
	}
	if err != nil {
		return VersionData{}, false, fmt.Errorf("store: read version: %w", err)
	}
	return v, true, nil
}

// LatestSchemaOf returns ns's newest schema, or ok false when ns does not exist.
func (e *SchemaEnv) LatestSchemaOf(ns string) (Schema, bool, error) {
	var s Schema
	err := e.q.QueryRow(e.ctx, latestSchemaQuery, ns).Scan(
		&s.Namespace, &s.SchemaVersion, &s.Body, &s.CreatedBy, &s.CreatedByName, &s.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Schema{}, false, nil
	}
	if err != nil {
		return Schema{}, false, fmt.Errorf("store: latest schema: %w", err)
	}
	return s, true, nil
}

// Referencing returns the latest schema of every other live namespace that may point
// into this one: the text match is a cheap filter, and the caller parses each body to
// find the references that really do.
func (e *SchemaEnv) Referencing() ([]Schema, error) {
	rows, err := e.q.Query(e.ctx, `
SELECT s.namespace, s.schema_version, s.body
  FROM (SELECT DISTINCT ON (namespace) namespace, schema_version, body
          FROM config_schema
         WHERE namespace <> $1
         ORDER BY namespace, schema_version DESC) s
  JOIN config_namespace n ON n.name = s.namespace
 WHERE n.archived_at IS NULL
   AND s.body::text LIKE '%x-otomo-ref%'
   AND strpos(s.body::text, $2) > 0
 ORDER BY s.namespace`, e.Namespace, `"`+e.Namespace+`"`)
	if err != nil {
		return nil, fmt.Errorf("store: referencing schemas: %w", err)
	}
	defer rows.Close()
	var out []Schema
	for rows.Next() {
		var s Schema
		if err := rows.Scan(&s.Namespace, &s.SchemaVersion, &s.Body); err != nil {
			return nil, fmt.Errorf("store: referencing schemas: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
