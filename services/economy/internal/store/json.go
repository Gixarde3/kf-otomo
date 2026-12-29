package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The two shapes a read helper needs. They are interfaces so a function can run either against
// the pool (a player route reading state) or against a transaction (a claim reading the same
// state inside its own transaction), with no second implementation to keep in step.
type rowsQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// unmarshalStored decodes the body an earlier call stored in idempotency.result.
func unmarshalStored(raw []byte, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("decode stored result: %w", err)
	}
	return nil
}

// jsonMarshal is json.Marshal's string form, for a jsonb column.
func jsonMarshal(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// isUniqueViolation reports whether err is Postgres's duplicate-key error. It is how a claim
// turns "this rung is already claimed" — a primary-key conflict — into a refusal rather than a
// 500, without a read-then-write race.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
