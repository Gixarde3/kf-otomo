package store

// Chunked upload sessions (design/02-config.md §4c, migration 00009). The handler stages
// each chunk on disk; this package serialises the appends of one session with a row lock and
// moves received_bytes and the saved hash state forward together.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/config/internal/asset"
)

// Upload session states.
const (
	UploadOpen     = "open"
	UploadComplete = "complete"
	UploadFailed   = "failed"
)

// UploadSweepLockKey is the advisory lock the upload sweeper holds for one pass, so with
// several Config replicas exactly one sweeps at a time. ASCII "cfgupld" as a number.
const UploadSweepLockKey int64 = 0x636667_75706c64

// Upload is one chunked upload session.
type Upload struct {
	UploadID  string
	Name      string
	Meta      asset.Meta
	Size      int64
	SHA256    string
	Received  int64
	State     []byte // SHA-256 state over the received bytes; nil before the first chunk
	Status    string
	AssetID   string // set once complete
	CreatedBy string
	CreatedAt time.Time
	UpdatedAt time.Time
	ExpiresAt time.Time
}

// ErrUploadNotFound is an upload id no session has (never created, or swept).
var ErrUploadNotFound = errors.New("store: no such upload")

// ErrUploadClosed is a chunk for a session that is complete or failed.
var ErrUploadClosed = errors.New("store: upload is not open")

// OffsetError is a chunk whose start is not the session's received_bytes. Received is the
// offset the client must resume from.
type OffsetError struct{ Received int64 }

func (e *OffsetError) Error() string {
	return fmt.Sprintf("store: upload has %d bytes; a chunk must start there", e.Received)
}

const uploadColumns = `upload_id, name, kind, platform, tags, size_bytes, sha256, received_bytes,
	sha256_state, status, COALESCE(asset_id::text, ''), created_by, created_at, updated_at, expires_at`

func scanUpload(row pgx.Row) (Upload, error) {
	var u Upload
	err := row.Scan(&u.UploadID, &u.Name, &u.Meta.Kind, &u.Meta.Platform, &u.Meta.Tags, &u.Size, &u.SHA256,
		&u.Received, &u.State, &u.Status, &u.AssetID, &u.CreatedBy, &u.CreatedAt, &u.UpdatedAt, &u.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Upload{}, ErrUploadNotFound
	}
	if u.Meta.Tags == nil {
		u.Meta.Tags = []string{}
	}
	return u, err
}

// CreateUpload records a new open session that expires ttl from now.
func (d *DB) CreateUpload(ctx context.Context, u Upload, ttl time.Duration) (Upload, error) {
	tags := u.Meta.Tags
	if tags == nil {
		tags = []string{}
	}
	out, err := scanUpload(d.Pool.QueryRow(ctx,
		`INSERT INTO asset_upload (upload_id, name, kind, platform, tags, size_bytes, sha256, created_by, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now() + make_interval(secs => $9))
		 RETURNING `+uploadColumns,
		u.UploadID, u.Name, u.Meta.Kind, u.Meta.Platform, tags, u.Size, u.SHA256, u.CreatedBy, ttl.Seconds()))
	if err != nil {
		return Upload{}, fmt.Errorf("store: create upload: %w", err)
	}
	return out, nil
}

// GetUpload returns one session.
func (d *DB) GetUpload(ctx context.Context, id string) (Upload, error) {
	u, err := scanUpload(d.Pool.QueryRow(ctx, `SELECT `+uploadColumns+` FROM asset_upload WHERE upload_id = $1`, id))
	if err != nil && !errors.Is(err, ErrUploadNotFound) {
		return Upload{}, fmt.Errorf("store: get upload: %w", err)
	}
	return u, err
}

// AppendUpload adds one chunk that starts at offset start. Under the session's row lock it
// checks the session is open and has exactly start bytes, then calls appendFn with the
// saved hash state; appendFn writes the chunk to disk and returns the new state and length.
// The new length, state and a fresh expiry (now + ttl) are stored together.
func (d *DB) AppendUpload(ctx context.Context, id string, start int64, ttl time.Duration,
	appendFn func(state []byte) (state2 []byte, length int64, err error)) (Upload, error) {
	var out Upload
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		u, err := scanUpload(tx.QueryRow(ctx, `SELECT `+uploadColumns+` FROM asset_upload WHERE upload_id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if u.Status != UploadOpen {
			return ErrUploadClosed
		}
		if u.Received != start {
			return &OffsetError{Received: u.Received}
		}
		state, n, err := appendFn(u.State)
		if err != nil {
			return err
		}
		out, err = scanUpload(tx.QueryRow(ctx,
			`UPDATE asset_upload SET received_bytes = $2, sha256_state = $3, updated_at = now(),
			        expires_at = now() + make_interval(secs => $4)
			  WHERE upload_id = $1 RETURNING `+uploadColumns,
			id, start+n, state, ttl.Seconds()))
		return err
	})
	if err != nil {
		var off *OffsetError
		if errors.Is(err, ErrUploadNotFound) || errors.Is(err, ErrUploadClosed) || errors.As(err, &off) {
			return Upload{}, err
		}
		return Upload{}, fmt.Errorf("store: append upload: %w", err)
	}
	return out, nil
}

// FinishUpload runs finish under the session's row lock and stores what it decided: the
// asset id of a completed upload, or failed. A session already complete is returned as it
// is without calling finish, so completing twice answers the same asset.
func (d *DB) FinishUpload(ctx context.Context, id string,
	finish func(u Upload) (assetID string, failed bool, err error)) (Upload, error) {
	var out Upload
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		u, err := scanUpload(tx.QueryRow(ctx, `SELECT `+uploadColumns+` FROM asset_upload WHERE upload_id = $1 FOR UPDATE`, id))
		if err != nil {
			return err
		}
		if u.Status != UploadOpen {
			out = u
			return nil
		}
		assetID, failed, err := finish(u)
		if err != nil && !failed {
			return err
		}
		status, keep := UploadComplete, assetID
		if failed {
			status, keep = UploadFailed, ""
		}
		out, err = scanUpload(tx.QueryRow(ctx,
			`UPDATE asset_upload SET status = $2, asset_id = NULLIF($3, '')::uuid, sha256_state = NULL, updated_at = now()
			  WHERE upload_id = $1 RETURNING `+uploadColumns,
			id, status, keep))
		return err
	})
	if err != nil {
		if errors.Is(err, ErrUploadNotFound) {
			return Upload{}, err
		}
		return Upload{}, fmt.Errorf("store: finish upload: %w", err)
	}
	return out, nil
}

// DeleteUpload removes a session (an abort). It reports whether one existed.
func (d *DB) DeleteUpload(ctx context.Context, id string) (bool, error) {
	tag, err := d.Pool.Exec(ctx, `DELETE FROM asset_upload WHERE upload_id = $1`, id)
	if err != nil {
		return false, fmt.Errorf("store: delete upload: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SweepUploads deletes, in one transaction under UploadSweepLockKey, open sessions past
// their expiry and finished ones (complete or failed) older than keep, at most limit rows,
// and returns their ids so the caller can remove their files. locked is false when another
// replica holds the lock: that replica sweeps, this one does nothing.
func (d *DB) SweepUploads(ctx context.Context, keep time.Duration, limit int) (ids []string, locked bool, err error) {
	err = pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, UploadSweepLockKey).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return nil
		}
		rows, err := tx.Query(ctx,
			`DELETE FROM asset_upload WHERE upload_id IN (
			     SELECT upload_id FROM asset_upload
			      WHERE (status = 'open' AND expires_at < now())
			         OR (status <> 'open' AND updated_at < now() - make_interval(secs => $1))
			      ORDER BY expires_at
			      LIMIT $2)
			 RETURNING upload_id`, keep.Seconds(), limit)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil {
		return nil, false, fmt.Errorf("store: sweep uploads: %w", err)
	}
	return ids, locked, nil
}

// LiveUploads returns which of ids still have a session.
func (d *DB) LiveUploads(ctx context.Context, ids []string) (map[string]bool, error) {
	live := map[string]bool{}
	if len(ids) == 0 {
		return live, nil
	}
	rows, err := d.Pool.Query(ctx, `SELECT upload_id FROM asset_upload WHERE upload_id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("store: live uploads: %w", err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("store: live uploads: %w", err)
	}
	for _, id := range got {
		live[id] = true
	}
	return live, nil
}

// AssetByID loads one asset.
func (d *DB) AssetByID(ctx context.Context, id string) (Asset, error) {
	a, err := scanAsset(d.Pool.QueryRow(ctx, `SELECT `+assetColumns+` FROM content_asset WHERE asset_id = $1::uuid`, id))
	if err != nil {
		return Asset{}, fmt.Errorf("store: load asset %s: %w", id, err)
	}
	return a, nil
}
