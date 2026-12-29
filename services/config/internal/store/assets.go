package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/config/internal/asset"
	"github.com/otomo-live/otomo/services/config/internal/blob"
)

// Asset is one uploaded binary, identified by the SHA-256 of its bytes, plus what its
// uploader declared about it (design/02-config.md §4a). Config never reads the bytes.
// sha256 is UNIQUE, so the same content uploaded twice is one row: the original name,
// metadata and uploader are what a re-upload returns.
//
// The rows live in content_pack, the table's name from before assets were typed, and are
// read through the content_asset view (migration 00008), the name they will keep.
type Asset struct {
	AssetID    string
	Name       string
	SHA256     string
	Size       int64
	Kind       string
	Platform   string
	Tags       []string // sorted; never nil
	UploadedBy string
	UploadedAt time.Time
}

// assetColumns is the column list the asset queries share, with asset_id cast to text so
// it scans into a string without the caller having to decode a uuid.
const assetColumns = `asset_id::text, name, sha256, size_bytes, kind, platform, tags, uploaded_by, uploaded_at`

func scanAsset(row pgx.Row) (Asset, error) {
	var a Asset
	err := row.Scan(&a.AssetID, &a.Name, &a.SHA256, &a.Size, &a.Kind, &a.Platform, &a.Tags, &a.UploadedBy, &a.UploadedAt)
	if a.Tags == nil {
		a.Tags = []string{}
	}
	return a, err
}

// CreateAsset records an uploaded asset in e's name and returns the row, plus whether
// this call created it. Content addressing makes the call idempotent: a second upload of
// the same bytes hits the sha256 unique index, loads the original row and reports
// created=false, leaving the original name, metadata, uploader and timestamp untouched.
//
// The insert and the audit entry share a transaction, so the audit trail can never name
// an upload that was not recorded (CFG-A4). The audit is written only when this call
// actually created the row: a cache hit is not an upload event. The action keeps the
// name pack.upload so audit filters and dashboards written before assets existed keep
// matching.
func (d *DB) CreateAsset(ctx context.Context, name string, meta asset.Meta, ref blob.Ref, actor Entry) (Asset, bool, error) {
	var (
		a       Asset
		created bool
	)
	tags := meta.Tags
	if tags == nil {
		tags = []string{}
	}

	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx,
			`INSERT INTO content_pack (pack_id, name, sha256, size_bytes, uploaded_by, kind, platform, tags)
			 VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7)
			 ON CONFLICT (sha256) DO NOTHING
			 RETURNING pack_id::text`,
			name, ref.SHA256, ref.Size, actor.ActorID, meta.Kind, meta.Platform, tags).Scan(&id)
		switch {
		case err == nil:
			created = true
		case errors.Is(err, pgx.ErrNoRows):
			// The bytes already exist under some earlier asset; return that row rather
			// than what the caller presented: one piece of content has one identity.
		default:
			return fmt.Errorf("store: insert asset: %w", err)
		}

		a, err = scanAsset(tx.QueryRow(ctx,
			`SELECT `+assetColumns+` FROM content_asset WHERE sha256 = $1`, ref.SHA256))
		if err != nil {
			return fmt.Errorf("store: load asset: %w", err)
		}
		if !created {
			return nil
		}

		audit := actor
		audit.Action = "pack.upload"
		audit.Target = a.Name
		audit.Details = map[string]any{
			"name":     a.Name,
			"sha256":   a.SHA256,
			"size":     a.Size,
			"kind":     a.Kind,
			"platform": a.Platform,
			"tags":     a.Tags,
		}
		return WriteAudit(ctx, tx, audit)
	})
	if err != nil {
		return Asset{}, false, err
	}
	return a, created, nil
}

// CreatePack is CreateAsset with the default metadata: a Godot pack for every platform,
// which is what every upload was before assets were typed.
func (d *DB) CreatePack(ctx context.Context, name string, ref blob.Ref, actor Entry) (Asset, bool, error) {
	meta, _ := asset.Parse("", "", nil)
	return d.CreateAsset(ctx, name, meta, ref, actor)
}

// ListAssets returns every uploaded asset newest first. The list is always a non-nil
// slice, so the API can render an empty array rather than null.
func (d *DB) ListAssets(ctx context.Context) ([]Asset, error) {
	rows, err := d.Pool.Query(ctx,
		`SELECT `+assetColumns+` FROM content_asset
		  ORDER BY uploaded_at DESC, asset_id DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: list assets: %w", err)
	}
	defer rows.Close()

	assets := make([]Asset, 0)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan asset: %w", err)
		}
		assets = append(assets, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list assets: %w", err)
	}
	return assets, nil
}
