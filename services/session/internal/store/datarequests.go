// Export and erasure requests (design/41-player-data-rights.md §4).
//
// A request is one row in data_request and one row per service in data_request_step. The
// rows are the whole state of the orchestration: the worker (internal/privacy) claims a due
// request with a lease, runs each pending step, writes what the service answered, and
// finishes the request. Nothing is held in memory between ticks, so a crash at any point
// leaves a request that the next claim, on any copy, picks up where it stopped.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"uuid"
)

// Request kinds, origins and states.
const (
	KindExport = "export"
	KindErase  = "erase"

	OriginPlayer = "player"
	OriginStaff  = "staff"

	RequestQueued    = "queued"
	RequestRunning   = "running"
	RequestDone      = "done"
	RequestFailed    = "failed"
	RequestCancelled = "cancelled"

	StepPending = "pending"
	StepDone    = "done"
	StepSkipped = "skipped"
	StepFailed  = "failed"
)

// Errors the request routes map to answers.
var (
	ErrDataRequestNotFound = errors.New("store: no such data request")
	// ErrDataRequestState is a cancel of a request that has started, or a retry of one that
	// has not failed.
	ErrDataRequestState = errors.New("store: the data request is not in a state that allows this")
	// ErrNoBundle is a bundle read of a request that has none: not an export, not done, or
	// expired.
	ErrNoBundle = errors.New("store: the data request has no export bundle")
)

// DataRequest is one request with its steps.
type DataRequest struct {
	ID              uuid.UUID
	PlayerID        uuid.UUID
	Kind            string
	Origin          string
	RequestedBy     string
	RequestedByName string
	Reason          string
	State           string
	NotBefore       time.Time
	Attempts        int
	LastError       string
	HasBundle       bool
	BundleExpiresAt *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
	FinishedAt      *time.Time
	Steps           []DataRequestStep
}

// DataRequestStep is what one service did, or has yet to do, for a request.
type DataRequestStep struct {
	Service    string
	Position   int
	State      string
	Attempts   int
	Outcome    json.RawMessage
	LastError  string
	FinishedAt *time.Time
}

// NewDataRequest is a request to create. Steps are the services in the order they run.
type NewDataRequest struct {
	PlayerID        uuid.UUID
	Kind            string
	Origin          string
	RequestedBy     string
	RequestedByName string
	Reason          string
	NotBefore       time.Time
	Steps           []string
	// Audit, when set, is written in the same transaction (a staff request).
	Audit *Entry
}

const requestColumns = `id, player_id, kind, origin, requested_by, requested_by_name, reason, state,
	not_before, attempts, last_error, bundle IS NOT NULL, bundle_expires_at, created_at, updated_at, finished_at`

func scanRequest(row pgx.Row) (DataRequest, error) {
	var (
		r          DataRequest
		id, player string
	)
	err := row.Scan(&id, &player, &r.Kind, &r.Origin, &r.RequestedBy, &r.RequestedByName, &r.Reason, &r.State,
		&r.NotBefore, &r.Attempts, &r.LastError, &r.HasBundle, &r.BundleExpiresAt, &r.CreatedAt, &r.UpdatedAt, &r.FinishedAt)
	if err != nil {
		return DataRequest{}, err
	}
	r.ID, r.PlayerID = uuid.MustParse(id), uuid.MustParse(player)
	return r, nil
}

// CreateDataRequest records a request and its steps. When the player already has an open
// request of the same kind it is returned instead, with created false: a second tap, or a
// staff member and the player asking at once, is the same request.
func (d *DB) CreateDataRequest(ctx context.Context, n NewDataRequest) (DataRequest, bool, error) {
	if n.Kind != KindExport && n.Kind != KindErase {
		return DataRequest{}, false, fmt.Errorf("store: data request kind %q", n.Kind)
	}
	if len(n.Steps) == 0 {
		return DataRequest{}, false, errors.New("store: a data request needs at least one step")
	}
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return DataRequest{}, false, fmt.Errorf("store: create data request: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	id := uuid.New()
	_, err = tx.Exec(ctx, `
		INSERT INTO data_request (id, player_id, kind, origin, requested_by, requested_by_name, reason, state, not_before)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, 'queued', $8)`,
		id.String(), n.PlayerID.String(), n.Kind, n.Origin, n.RequestedBy, n.RequestedByName, n.Reason, n.NotBefore)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "data_request_open_uq" {
		_ = tx.Rollback(ctx)
		open, err := d.openRequest(ctx, n.PlayerID, n.Kind)
		return open, false, err
	}
	if err != nil {
		return DataRequest{}, false, fmt.Errorf("store: create data request: %w", err)
	}
	for i, svc := range n.Steps {
		if _, err := tx.Exec(ctx, `INSERT INTO data_request_step (request_id, service, position, state)
			VALUES ($1::uuid, $2, $3, 'pending')`, id.String(), svc, i); err != nil {
			return DataRequest{}, false, fmt.Errorf("store: create data request step %s: %w", svc, err)
		}
	}
	if n.Audit != nil {
		e := *n.Audit
		if e.Details == nil {
			e.Details = map[string]any{}
		}
		e.Details["request_id"] = id.String()
		e.Details["kind"] = n.Kind
		if e.Target == "" {
			e.Target = n.PlayerID.String()
		}
		if err := WriteAudit(ctx, tx, e); err != nil {
			return DataRequest{}, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return DataRequest{}, false, fmt.Errorf("store: create data request: commit: %w", err)
	}
	r, err := d.GetDataRequest(ctx, id)
	return r, true, err
}

func (d *DB) openRequest(ctx context.Context, player uuid.UUID, kind string) (DataRequest, error) {
	var id string
	err := d.Pool.QueryRow(ctx, `SELECT id FROM data_request WHERE player_id = $1::uuid AND kind = $2
		AND state IN ('queued', 'running')`, player.String(), kind).Scan(&id)
	if err != nil {
		return DataRequest{}, fmt.Errorf("store: open data request: %w", err)
	}
	return d.GetDataRequest(ctx, uuid.MustParse(id))
}

// GetDataRequest reads one request and its steps.
func (d *DB) GetDataRequest(ctx context.Context, id uuid.UUID) (DataRequest, error) {
	r, err := scanRequest(d.Pool.QueryRow(ctx, `SELECT `+requestColumns+` FROM data_request WHERE id = $1::uuid`, id.String()))
	if errors.Is(err, pgx.ErrNoRows) {
		return DataRequest{}, ErrDataRequestNotFound
	}
	if err != nil {
		return DataRequest{}, fmt.Errorf("store: get data request: %w", err)
	}
	rows, err := d.Pool.Query(ctx, `SELECT service, position, state, attempts, outcome, last_error, finished_at
		FROM data_request_step WHERE request_id = $1::uuid ORDER BY position`, id.String())
	if err != nil {
		return DataRequest{}, fmt.Errorf("store: get data request steps: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			s       DataRequestStep
			outcome []byte
		)
		if err := rows.Scan(&s.Service, &s.Position, &s.State, &s.Attempts, &outcome, &s.LastError, &s.FinishedAt); err != nil {
			return DataRequest{}, fmt.Errorf("store: scan data request step: %w", err)
		}
		if outcome != nil {
			s.Outcome = json.RawMessage(outcome)
		}
		r.Steps = append(r.Steps, s)
	}
	return r, rows.Err()
}

// DataRequestQuery filters a listing. Zero values match everything.
type DataRequestQuery struct {
	PlayerID *uuid.UUID
	State    string
	// Before is the keyset cursor: requests created strictly before it (then by id).
	Before   *time.Time
	BeforeID *uuid.UUID
}

// ListDataRequests lists requests newest first, without their steps.
func (d *DB) ListDataRequests(ctx context.Context, q DataRequestQuery, limit int) ([]DataRequest, error) {
	args := []any{limit}
	where := "TRUE"
	if q.PlayerID != nil {
		args = append(args, q.PlayerID.String())
		where += fmt.Sprintf(" AND player_id = $%d::uuid", len(args))
	}
	if q.State != "" {
		args = append(args, q.State)
		where += fmt.Sprintf(" AND state = $%d", len(args))
	}
	if q.Before != nil && q.BeforeID != nil {
		args = append(args, *q.Before, q.BeforeID.String())
		where += fmt.Sprintf(" AND (created_at, id) < ($%d, $%d::uuid)", len(args)-1, len(args))
	}
	rows, err := d.Pool.Query(ctx, `SELECT `+requestColumns+` FROM data_request WHERE `+where+
		` ORDER BY created_at DESC, id DESC LIMIT $1`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list data requests: %w", err)
	}
	defer rows.Close()
	var out []DataRequest
	for rows.Next() {
		r, err := scanRequest(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan data request: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CancelDataRequest cancels a request that has not started. owner, when set, must be the
// request's player (a player cancels only their own). audit, when set, is written in the
// same transaction.
func (d *DB) CancelDataRequest(ctx context.Context, id uuid.UUID, owner *uuid.UUID, audit *Entry) (DataRequest, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return DataRequest{}, fmt.Errorf("store: cancel data request: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var (
		player, state string
		attempts      int
	)
	err = tx.QueryRow(ctx, `SELECT player_id, state, attempts FROM data_request WHERE id = $1::uuid FOR UPDATE`,
		id.String()).Scan(&player, &state, &attempts)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != nil && player != owner.String()) {
		return DataRequest{}, ErrDataRequestNotFound
	}
	if err != nil {
		return DataRequest{}, fmt.Errorf("store: cancel data request: %w", err)
	}
	// Only a request nothing has touched: once a step has run, some service has already
	// acted, and the honest record is the one that finishes.
	if state != RequestQueued || attempts > 0 {
		return DataRequest{}, ErrDataRequestState
	}
	if _, err := tx.Exec(ctx, `UPDATE data_request SET state = 'cancelled', updated_at = now(), finished_at = now()
		WHERE id = $1::uuid`, id.String()); err != nil {
		return DataRequest{}, fmt.Errorf("store: cancel data request: %w", err)
	}
	if audit != nil {
		e := *audit
		e.Details = map[string]any{"request_id": id.String()}
		e.Target = player
		if err := WriteAudit(ctx, tx, e); err != nil {
			return DataRequest{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return DataRequest{}, fmt.Errorf("store: cancel data request: commit: %w", err)
	}
	return d.GetDataRequest(ctx, id)
}

// RetryDataRequest puts a failed request back in the queue, due now, with its failed steps
// pending again. Steps that finished stay finished.
func (d *DB) RetryDataRequest(ctx context.Context, id uuid.UUID, audit Entry) (DataRequest, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return DataRequest{}, fmt.Errorf("store: retry data request: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var player, state string
	err = tx.QueryRow(ctx, `SELECT player_id, state FROM data_request WHERE id = $1::uuid FOR UPDATE`, id.String()).Scan(&player, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return DataRequest{}, ErrDataRequestNotFound
	}
	if err != nil {
		return DataRequest{}, fmt.Errorf("store: retry data request: %w", err)
	}
	if state != RequestFailed {
		return DataRequest{}, ErrDataRequestState
	}
	if _, err := tx.Exec(ctx, `UPDATE data_request_step SET state = 'pending', attempts = 0, last_error = ''
		WHERE request_id = $1::uuid AND state = 'failed'`, id.String()); err != nil {
		return DataRequest{}, fmt.Errorf("store: retry data request steps: %w", err)
	}
	// A request that a staff member retries is due now, whatever its cool-down said: the
	// cool-down ran out before it could fail.
	if _, err := tx.Exec(ctx, `UPDATE data_request SET state = 'queued', not_before = now(), lease_until = NULL,
		last_error = '', finished_at = NULL, updated_at = now() WHERE id = $1::uuid`, id.String()); err != nil {
		return DataRequest{}, fmt.Errorf("store: retry data request: %w", err)
	}
	audit.Details = map[string]any{"request_id": id.String()}
	audit.Target = player
	if err := WriteAudit(ctx, tx, audit); err != nil {
		return DataRequest{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return DataRequest{}, fmt.Errorf("store: retry data request: commit: %w", err)
	}
	return d.GetDataRequest(ctx, id)
}

// ClaimDataRequest takes the oldest due request whose lease is free and holds it until
// now+lease. SKIP LOCKED and the lease together mean two copies never work the same request
// at once, and a copy that died mid-request gives it up when its lease runs out.
func (d *DB) ClaimDataRequest(ctx context.Context, now time.Time, lease time.Duration) (*DataRequest, error) {
	var id string
	err := d.Pool.QueryRow(ctx, `
		UPDATE data_request SET state = 'running', lease_until = $2, attempts = attempts + 1, updated_at = now()
		 WHERE id = (SELECT id FROM data_request
		              WHERE state IN ('queued', 'running') AND not_before <= $1
		                AND (lease_until IS NULL OR lease_until < $1)
		              ORDER BY not_before, id
		              FOR UPDATE SKIP LOCKED LIMIT 1)
		RETURNING id`, now, now.Add(lease)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: claim data request: %w", err)
	}
	r, err := d.GetDataRequest(ctx, uuid.MustParse(id))
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// FinishStep records a step's result: done or skipped with the service's outcome, or a
// failure, which counts an attempt and stays pending until failAfter attempts, then failed.
// It returns the step's state as written.
func (d *DB) FinishStep(ctx context.Context, id uuid.UUID, service, state string, outcome json.RawMessage, errText string, failAfter int) (string, error) {
	var written string
	var err error
	switch state {
	case StepDone, StepSkipped:
		err = d.Pool.QueryRow(ctx, `UPDATE data_request_step SET state = $3, outcome = $4, last_error = '',
			attempts = attempts + 1, finished_at = now() WHERE request_id = $1::uuid AND service = $2 RETURNING state`,
			id.String(), service, state, []byte(outcome)).Scan(&written)
	default:
		err = d.Pool.QueryRow(ctx, `UPDATE data_request_step SET attempts = attempts + 1, last_error = $3,
			state = CASE WHEN attempts + 1 >= $4 THEN 'failed' ELSE 'pending' END,
			finished_at = CASE WHEN attempts + 1 >= $4 THEN now() END
			WHERE request_id = $1::uuid AND service = $2 RETURNING state`,
			id.String(), service, truncateText(errText, 500), failAfter).Scan(&written)
	}
	if err != nil {
		return "", fmt.Errorf("store: finish step %s: %w", service, err)
	}
	return written, nil
}

// PostponeDataRequest releases a request that still has pending steps, due again at next.
func (d *DB) PostponeDataRequest(ctx context.Context, id uuid.UUID, next time.Time, errText string) error {
	_, err := d.Pool.Exec(ctx, `UPDATE data_request SET lease_until = NULL, not_before = $2, last_error = $3,
		updated_at = now() WHERE id = $1::uuid AND state = 'running'`, id.String(), next, truncateText(errText, 500))
	if err != nil {
		return fmt.Errorf("store: postpone data request: %w", err)
	}
	return nil
}

// FinishDataRequest closes a request: done (with the export bundle, for an export) or
// failed. bundle may be nil.
func (d *DB) FinishDataRequest(ctx context.Context, id uuid.UUID, state string, bundle []byte, bundleExpires *time.Time, errText string) error {
	if state != RequestDone && state != RequestFailed {
		return fmt.Errorf("store: finish data request in state %q", state)
	}
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: finish data request: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE data_request SET state = $2, bundle = $3, bundle_expires_at = $4,
		last_error = $5, lease_until = NULL, finished_at = now(), updated_at = now()
		WHERE id = $1::uuid AND state = 'running'`, id.String(), state, bundle, bundleExpires, truncateText(errText, 500)); err != nil {
		return fmt.Errorf("store: finish data request: %w", err)
	}
	// A finished export's sections now live in the bundle alone: each step keeps only how
	// much it exported, so the audit record holds no copy of the player's data.
	if bundle != nil {
		if _, err := tx.Exec(ctx, `UPDATE data_request_step
			SET outcome = jsonb_build_object('exported_bytes', octet_length(outcome::text))
			WHERE request_id = $1::uuid AND state = 'done' AND outcome IS NOT NULL`, id.String()); err != nil {
			return fmt.Errorf("store: finish data request: summarise steps: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: finish data request: commit: %w", err)
	}
	return nil
}

// DataRequestBundle reads a finished export's bundle. owner, when set, must be the
// request's player.
func (d *DB) DataRequestBundle(ctx context.Context, id uuid.UUID, owner *uuid.UUID, now time.Time) ([]byte, error) {
	var (
		player  string
		bundle  []byte
		expires *time.Time
	)
	err := d.Pool.QueryRow(ctx, `SELECT player_id, bundle, bundle_expires_at FROM data_request WHERE id = $1::uuid`,
		id.String()).Scan(&player, &bundle, &expires)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && owner != nil && player != owner.String()) {
		return nil, ErrDataRequestNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: data request bundle: %w", err)
	}
	if bundle == nil || (expires != nil && !expires.After(now)) {
		return nil, ErrNoBundle
	}
	return bundle, nil
}

func truncateText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
