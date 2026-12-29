-- otomo:compat backward
-- otomo:compat-note defaulted columns and a new view only; the previous code's content_pack INSERT and SELECTs keep working and every existing row reads as a godot-pck for any platform
-- +goose Up
-- Content packs become typed, opaque assets (design/02-config.md §4a). Config never reads
-- an asset's bytes; what it knows is what the uploader declared: a free-form kind, the
-- platform the asset is for, and optional tags. The defaults are exactly what every row
-- already was, so nothing an existing release or client sees changes.
--
-- This is the expand half of renaming packs to assets: the table keeps its name and its
-- columns, and content_asset is the new name readers use. A later release can rename the
-- table behind the view (the contract half) once no deployed code writes content_pack by
-- name. Nothing is dropped or renamed here.
ALTER TABLE content_pack
    ADD COLUMN kind     text   NOT NULL DEFAULT 'godot-pck'
        CHECK (kind ~ '^[a-z0-9][a-z0-9._-]{0,31}$'),
    -- The closed platform list lives in the service (internal/asset), so adding a platform
    -- is a code change, not a migration; the database only holds the charset.
    ADD COLUMN platform text   NOT NULL DEFAULT 'any'
        CHECK (platform ~ '^[a-z][a-z0-9]{0,15}$'),
    ADD COLUMN tags     text[] NOT NULL DEFAULT '{}'
        CHECK (cardinality(tags) <= 16);

CREATE VIEW content_asset AS
    SELECT pack_id AS asset_id, name, sha256, size_bytes, kind, platform, tags,
           uploaded_by, uploaded_at
      FROM content_pack;

-- +goose Down
DROP VIEW content_asset;
ALTER TABLE content_pack
    DROP COLUMN tags,
    DROP COLUMN platform,
    DROP COLUMN kind;
