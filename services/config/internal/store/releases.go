package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/schema"
)

// sha256Hex returns the lowercase hex SHA-256 of b.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Release is one published manifest snapshot for a channel. Manifest and ServerManifest
// hold the exact canonical bytes that were hashed and stored, so the API can echo them
// without a round trip through Postgres' jsonb text form. ServerManifest is nil and
// ServerManifestSHA256 is "" for a row written before server manifests existed; such a
// row is treated as carrying an empty server manifest.
type Release struct {
	ReleaseID            int64
	Channel              string
	Manifest             json.RawMessage
	ManifestSHA256       string
	ServerManifest       json.RawMessage
	ServerManifestSHA256 string
	MinClientVersion     string
	Message              string
	CreatedBy            string
	CreatedAt            time.Time

	// SkippedArchived is set only on the result of Promote: the archived namespaces it
	// left out of the copy, sorted. Not stored on the row; the audit entry records it.
	SkippedArchived []string
}

// PublishVersion pairs a namespace with the immutable version a publish selects.
type PublishVersion struct {
	Namespace string
	Version   int
}

// PublishRequest is what a publish has to resolve. Message and MinClientVersion have
// already been validated by the API layer; the store trusts their shape.
type PublishRequest struct {
	BaseReleaseID int64
	Versions      []PublishVersion
	// AssetSHA256 selects the release's assets by digest (the request's "assets", or its
	// deprecated alias "packs").
	AssetSHA256      []string
	MinClientVersion string
	Message          string

	// ClientUpdate is the release's update gate (design/25-ops-gates.md), already
	// validated by the API layer, or nil for a release with no gate. It goes into the client
	// manifest only: a release without one keeps byte-identical manifests, and the server
	// manifest never carries it (design/23 UG-2).
	ClientUpdate json.RawMessage
	// AuditAction is the audit action; empty means "release.publish". The gate-only
	// republish (R14) records "release.client_update".
	AuditAction string
	// KeepArchived lets the selection include archived namespaces. Only a republish of the
	// head's own content sets it (the gate-only republish): it adds nothing new, and refusing
	// it would stop an operator fixing the update gate whenever the head still carries a
	// namespace archived since.
	KeepArchived bool
}

// ErrStaleRelease is returned by Publish when the channel's head is no longer the
// release the caller previewed. It is a sentinel so the API can map it to a 409 without
// inspecting the row it read.
var ErrStaleRelease = errors.New("channel head has moved")

// StaleReleaseError is the concrete form of ErrStaleRelease. It carries both release
// ids so the API's message can name where the channel moved from and to; errors.Is(err,
// ErrStaleRelease) still reports true.
type StaleReleaseError struct {
	Channel string
	Base    int64
	Current int64
}

func (e *StaleReleaseError) Error() string {
	return fmt.Sprintf("channel %s has moved from release %d to %d", e.Channel, e.Base, e.Current)
}

func (e *StaleReleaseError) Unwrap() error { return ErrStaleRelease }

// ErrReleaseTargetUnknown is returned by Publish when a selected version or pack cannot
// be resolved. It is a sentinel so the API can map it to a 404 without inspecting which
// lookup failed.
var ErrReleaseTargetUnknown = errors.New("release target not found")

// ArchivedTargetError is returned by Publish when a selected namespace is archived. It
// unwraps to ErrNamespaceArchived.
type ArchivedTargetError struct{ Namespace string }

func (e *ArchivedTargetError) Error() string {
	return fmt.Sprintf("namespace %q is archived", e.Namespace)
}

func (e *ArchivedTargetError) Unwrap() error { return ErrNamespaceArchived }

// UnknownTargetError is the concrete form of ErrReleaseTargetUnknown. Kind is one of
// "namespace", "version" or "asset"; Name identifies the value that did not resolve, so
// the API's 404 can name it.
type UnknownTargetError struct {
	Kind string
	Name string
}

func (e *UnknownTargetError) Error() string {
	return fmt.Sprintf("unknown %s %q", e.Kind, e.Name)
}

func (e *UnknownTargetError) Unwrap() error { return ErrReleaseTargetUnknown }

// blobSize returns the on-disk size of a blob, which is the byte length clients will
// download. A missing blob is a server fault: the release row must never point at
// content that is not there.
func blobSize(blobs *blob.Store, sha string) (int64, error) {
	if blobs == nil {
		return 0, errors.New("no blob store configured")
	}
	rc, size, err := blobs.Open(sha)
	if err != nil {
		return 0, err
	}
	if err := rc.Close(); err != nil {
		return 0, fmt.Errorf("close %s: %w", sha, err)
	}
	return size, nil
}

// manifestConfig is one entry of a client manifest's "config" object.
type manifestConfig struct {
	Version int    `json:"version"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

// manifestPack is one entry of a client manifest's deprecated "packs" array: the shape
// clients from before typed assets read. Only legacy packs (asset.IsLegacyPack) appear
// in it.
type manifestPack struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// manifestAsset is one entry of a client manifest's "assets" array (§4a): the asset's
// name, digest and size, and the kind, platform and tags its uploader declared. Tags are
// omitted when there are none.
type manifestAsset struct {
	Name     string   `json:"name"`
	SHA256   string   `json:"sha256"`
	Size     int64    `json:"size"`
	Kind     string   `json:"kind"`
	Platform string   `json:"platform"`
	Tags     []string `json:"tags,omitempty"`
}

// manifestDoc is §4's manifest. Its field order does not matter because the value is
// canonicalised before it is hashed, but the names and types are the contract.
type manifestDoc struct {
	Format           int                       `json:"format"`
	Channel          string                    `json:"channel"`
	ReleaseID        int64                     `json:"release_id"`
	CreatedAt        string                    `json:"created_at"`
	MinClientVersion string                    `json:"min_client_version"`
	Config           map[string]manifestConfig `json:"config"`
	Packs            []manifestPack            `json:"packs"`
	// Assets is every asset the release carries, typed. It is a pointer so that absent
	// (a release written before assets existed, and every server manifest) is told from
	// an empty list; assetList reads the former's assets out of its packs.
	Assets *[]manifestAsset `json:"assets,omitempty"`
	// ClientUpdate is omitted when nil, so a release with no gate has the manifest it had
	// before the gate existed and keeps its manifest_sha256.
	ClientUpdate json.RawMessage `json:"client_update,omitempty"`
}

// Publish builds a new release for channel and moves the channel head to it, in one
// transaction.
//
// The channel_head row is locked FOR UPDATE first, which serialises publishes per
// channel: a caller that presents a base the channel has moved past gets
// ErrStaleRelease, and only one caller can reach the INSERT for a given base.
//
// Every selected version and pack is then resolved. An unknown namespace or version,
// and an unknown pack, return UnknownTargetError (a 404 at the API layer). A version
// from a server-audience namespace goes into the release's server manifest rather than
// its client manifest, so server-only tuning never reaches a client. Server namespaces
// are therefore allowed on every channel, and both manifests are written for every
// release.
//
// Each resolved item's blob is confirmed to exist and its size is read from disk, so
// the manifest describes the bytes the consumer will actually download. A missing blob
// is a server fault and aborts the transaction.
//
// Both manifests are canonicalised and hashed before the INSERT, and the sequence is
// read with nextval rather than the column default because the manifest states
// release_id. The audit entry and the pg_notify call share the transaction, so the
// notification is delivered only after the release is committed.
func (d *DB) Publish(ctx context.Context, channel string, req PublishRequest, actor Entry, blobs *blob.Store) (Release, error) {
	var rel Release
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var err error
		rel, err = publishTx(ctx, tx, channel, req, actor, blobs, nil)
		return err
	})
	if err != nil {
		return Release{}, err
	}
	return rel, nil
}

// publishTx is Publish's body, run inside a transaction the caller owns, so an approved
// proposal can apply its change in the same transaction that marks it applied. extra is
// merged into the audit entry's details (the proposal id and its author).
func publishTx(ctx context.Context, tx pgx.Tx, channel string, req PublishRequest, actor Entry, blobs *blob.Store, extra map[string]any) (Release, error) {
	var rel Release

	err := func() error {
		var current int64
		err := tx.QueryRow(ctx,
			`SELECT release_id FROM channel_head WHERE channel = $1 FOR UPDATE`,
			channel).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("store: channel %q has no head", channel)
		}
		if err != nil {
			return fmt.Errorf("store: lock channel head: %w", err)
		}
		if current != req.BaseReleaseID {
			return &StaleReleaseError{Channel: channel, Base: req.BaseReleaseID, Current: current}
		}

		clientConfigs := make(map[string]manifestConfig, len(req.Versions))
		serverConfigs := make(map[string]manifestConfig)
		serverVersions := make([]map[string]any, 0, len(req.Versions))
		for _, pv := range req.Versions {
			var (
				audience string
				archived bool
			)
			if err := tx.QueryRow(ctx,
				// FOR SHARE conflicts with the FOR UPDATE ArchiveNamespace takes, so an archive
				// either commits before this read (and refuses the publish) or waits until the
				// release has committed; it can never land inside one. Same rule as archivedGuard.
				`SELECT audience, archived_at IS NOT NULL FROM config_namespace WHERE name = $1 FOR SHARE`,
				pv.Namespace).Scan(&audience, &archived); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return &UnknownTargetError{Kind: "namespace", Name: pv.Namespace}
				}
				return fmt.Errorf("store: resolve namespace: %w", err)
			}
			if archived && !req.KeepArchived {
				// A release composed now leaves an archived namespace out; past releases
				// that include it are untouched.
				return &ArchivedTargetError{Namespace: pv.Namespace}
			}

			var sha string
			if err := tx.QueryRow(ctx,
				`SELECT sha256 FROM config_version WHERE namespace = $1 AND version = $2`,
				pv.Namespace, pv.Version).Scan(&sha); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return &UnknownTargetError{
						Kind: "version",
						Name: fmt.Sprintf("%s version %d", pv.Namespace, pv.Version),
					}
				}
				return fmt.Errorf("store: resolve version: %w", err)
			}

			size, err := blobSize(blobs, sha)
			if err != nil {
				return fmt.Errorf("store: version %s v%d blob %s: %w", pv.Namespace, pv.Version, sha, err)
			}
			entry := manifestConfig{Version: pv.Version, SHA256: sha, Size: size}
			if audience == "server" {
				serverConfigs[pv.Namespace] = entry
				serverVersions = append(serverVersions, map[string]any{"namespace": pv.Namespace, "version": pv.Version})
			} else {
				clientConfigs[pv.Namespace] = entry
			}
		}

		// Every reference must land on a row of a version in this same release
		// (design/17 CFG-F3). The gate-only republish (KeepArchived) re-sends the head's
		// own content and adds nothing new, so it is not held to a check the head may
		// predate: refusing it would block an operator fixing the update gate.
		if !req.KeepArchived {
			if err := checkReleaseRefs(ctx, tx, req.Versions); err != nil {
				return err
			}
		}

		assets := make([]manifestAsset, 0, len(req.AssetSHA256))
		for _, want := range req.AssetSHA256 {
			var a manifestAsset
			if err := tx.QueryRow(ctx,
				`SELECT name, sha256, kind, platform, tags FROM content_asset WHERE sha256 = $1`, want).Scan(
				&a.Name, &a.SHA256, &a.Kind, &a.Platform, &a.Tags); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return &UnknownTargetError{Kind: "asset", Name: want}
				}
				return fmt.Errorf("store: resolve asset: %w", err)
			}

			size, err := blobSize(blobs, a.SHA256)
			if err != nil {
				return fmt.Errorf("store: asset %s blob %s: %w", a.Name, a.SHA256, err)
			}
			a.Size = size
			assets = append(assets, a)
		}

		id, err := nextReleaseID(ctx, tx)
		if err != nil {
			return err
		}

		// Both manifests share one timestamp, so a release's client and server halves
		// agree on when it was published.
		createdAt := time.Now().UTC().Truncate(time.Second)

		_, canonical, sha, err := buildReleaseManifest(channel, id, createdAt, req.MinClientVersion, req.ClientUpdate, clientConfigs, assets)
		if err != nil {
			return err
		}
		_, serverCanonical, serverSHA, err := buildReleaseManifest(channel, id, createdAt, req.MinClientVersion, nil, serverConfigs, nil)
		if err != nil {
			return err
		}

		rel, err = insertRelease(ctx, tx, id, channel, req.MinClientVersion, req.Message, actor,
			canonical, sha, serverCanonical, serverSHA)
		if err != nil {
			return err
		}

		if err := moveChannelHead(ctx, tx, channel, id, actor); err != nil {
			return err
		}

		versions := make([]map[string]any, 0, len(req.Versions))
		for _, pv := range req.Versions {
			versions = append(versions, map[string]any{"namespace": pv.Namespace, "version": pv.Version})
		}
		audit := actor
		audit.Action = req.AuditAction
		if audit.Action == "" {
			audit.Action = "release.publish"
		}
		audit.Target = channel
		audit.Details = map[string]any{
			"release_id":      id,
			"base_release_id": req.BaseReleaseID,
			"versions":        versions,
			"server_versions": serverVersions,
			"assets":          req.AssetSHA256,
			"packs":           req.AssetSHA256,
		}
		// The gate's before and after, so an audit reader sees who raised or lowered a
		// minimum without diffing manifests (design/23 UG-5, 02-ops-gates R14).
		before, err := headClientUpdate(ctx, tx, current)
		if err != nil {
			return err
		}
		if before != nil || req.ClientUpdate != nil {
			audit.Details["client_update_before"] = before
			audit.Details["client_update_after"] = req.ClientUpdate
		}
		for k, v := range extra {
			audit.Details[k] = v
		}
		if err := WriteAudit(ctx, tx, audit); err != nil {
			return err
		}

		if err := notifyChannel(ctx, tx, channel); err != nil {
			return err
		}
		return nil
	}()
	if err != nil {
		return Release{}, err
	}
	return rel, nil
}

// nextReleaseID allocates the next release id from the table's sequence. The manifest
// states release_id, so the id has to be known before the row is inserted; the column's
// own default would be too late.
func nextReleaseID(ctx context.Context, tx pgx.Tx) (int64, error) {
	var id int64
	if err := tx.QueryRow(ctx,
		`SELECT nextval(pg_get_serial_sequence('release','release_id'))`).Scan(&id); err != nil {
		return 0, fmt.Errorf("store: next release id: %w", err)
	}
	return id, nil
}

// buildReleaseManifest is the one place a release manifest's canonical bytes and hash
// are computed. Publish and Promote both go through it — once for the client manifest
// and once for the server manifest — so a promoted manifest can never hash differently
// from the same content published directly. createdAt is a parameter rather than a call
// to time.Now so a release's two manifests carry the exact same timestamp.
//
// assets is the client manifest's asset list, or nil for a server manifest, which has
// no assets: its "packs" stays [] and "assets" is absent, exactly as before assets
// existed. A client manifest states every asset under "assets", sorted, and the legacy
// subset under the deprecated "packs", so a client from before assets existed is served
// exactly what it can mount and nothing it would misread as a Godot pack (§4a).
func buildReleaseManifest(channel string, id int64, createdAt time.Time, minClientVersion string,
	clientUpdate json.RawMessage, configs map[string]manifestConfig, assets []manifestAsset) (manifestDoc, []byte, string, error) {
	manifest := manifestDoc{
		Format:           1,
		Channel:          channel,
		ReleaseID:        id,
		CreatedAt:        createdAt.Format(time.RFC3339),
		MinClientVersion: minClientVersion,
		Config:           configs,
		Packs:            []manifestPack{},
		ClientUpdate:     clientUpdate,
	}
	if assets != nil {
		sorted := sortedAssets(assets)
		manifest.Assets = &sorted
		manifest.Packs = legacyPacks(sorted)
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return manifestDoc{}, nil, "", fmt.Errorf("store: marshal manifest: %w", err)
	}
	canonical, err := schema.Canonical(raw)
	if err != nil {
		return manifestDoc{}, nil, "", fmt.Errorf("store: canonicalize manifest: %w", err)
	}
	return manifest, canonical, sha256Hex(canonical), nil
}

// serverConfig decodes the config map from a stored server manifest. A nil document — a
// release written before server manifests existed — is treated as an empty map, the same
// shape a release with no server namespaces stores, so the two compare equal and a
// promotion from a legacy release duplicates an empty server config rather than NULL.
func serverConfig(raw *[]byte) (map[string]manifestConfig, error) {
	if raw == nil {
		return map[string]manifestConfig{}, nil
	}
	var doc manifestDoc
	if err := json.Unmarshal(*raw, &doc); err != nil {
		return nil, err
	}
	if doc.Config == nil {
		return map[string]manifestConfig{}, nil
	}
	return doc.Config, nil
}

// insertRelease writes a release row from two already built and hashed manifests,
// inside the caller's transaction, and returns it in the same shape Publish hands back.
func insertRelease(ctx context.Context, tx pgx.Tx, id int64, channel, minClientVersion, message string,
	actor Entry, canonical []byte, sha string, serverCanonical []byte, serverSHA string) (Release, error) {
	var createdAt time.Time
	if err := tx.QueryRow(ctx,
		`INSERT INTO release (release_id, channel, manifest, manifest_sha256,
		                      server_manifest, server_manifest_sha256,
		                      min_client_version, message, created_by)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 RETURNING created_at`,
		id, channel, canonical, sha, serverCanonical, serverSHA,
		minClientVersion, message, actor.ActorID).Scan(&createdAt); err != nil {
		return Release{}, fmt.Errorf("store: insert release: %w", err)
	}
	return Release{
		ReleaseID:            id,
		Channel:              channel,
		Manifest:             canonical,
		ManifestSHA256:       sha,
		ServerManifest:       serverCanonical,
		ServerManifestSHA256: serverSHA,
		MinClientVersion:     minClientVersion,
		Message:              message,
		CreatedBy:            actor.ActorID,
		CreatedAt:            createdAt,
	}, nil
}

// moveChannelHead points channel at id and records who moved it, inside the caller's
// transaction and behind the FOR UPDATE lock that transaction already holds.
func moveChannelHead(ctx context.Context, tx pgx.Tx, channel string, id int64, actor Entry) error {
	if _, err := tx.Exec(ctx,
		`UPDATE channel_head
		    SET release_id = $2, updated_by = $3, updated_at = now()
		  WHERE channel = $1`,
		channel, id, actor.ActorID); err != nil {
		return fmt.Errorf("store: move channel head: %w", err)
	}
	return nil
}

// notifyChannel asks Patch to refetch a channel once the transaction commits. Postgres
// delivers the notification only after the commit, which is the ordering the channel
// cache depends on.
func notifyChannel(ctx context.Context, tx pgx.Tx, channel string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_notify('config_release', $1)`, channel); err != nil {
		return fmt.Errorf("store: notify config_release: %w", err)
	}
	return nil
}

// ErrNoReleaseChanges is returned by Rollback and Promote when the requested operation
// would leave the channel head exactly as it already is. It is distinct from the
// draft-level ErrNoChanges because the two describe different subjects.
var ErrNoReleaseChanges = errors.New("release would not change the channel head")

// ErrChannelNotFound is returned when a channel has no channel_head row. Every channel
// seeded by the migration has one, so it means an unknown channel.
var ErrChannelNotFound = errors.New("channel not found")

// ErrReleaseNotInChannel is returned by Rollback when the named release exists but
// belongs to some other channel. A release can only be rolled back to on its own
// channel.
var ErrReleaseNotInChannel = errors.New("release is not a release of this channel")

// ReleaseNotInChannelError is the concrete form of ErrReleaseNotInChannel. It names the
// release and the channel so the API's 404 can be specific.
type ReleaseNotInChannelError struct {
	ReleaseID int64
	Channel   string
}

func (e *ReleaseNotInChannelError) Error() string {
	return fmt.Sprintf("release %d is not a release of channel %s", e.ReleaseID, e.Channel)
}

func (e *ReleaseNotInChannelError) Unwrap() error { return ErrReleaseNotInChannel }

// ErrReleaseNotFound is returned by BundleSource when no release has that id. It is a
// sentinel so the API can map it to a 404 without inspecting the row it read.
var ErrReleaseNotFound = errors.New("release not found")

// ReleaseSummary is one row of a channel's release history. By default it omits the
// manifest bodies: the history endpoint lists up to 200 rows and a reader that pages it
// needs only the hashes and metadata. ListReleasesWithManifests fills Manifest and
// ServerManifest for a reader that builds on a release (the release composer reads the
// head this way). ServerManifestSHA256 is "" for a row written before server manifests
// existed.
type ReleaseSummary struct {
	ReleaseID            int64
	ManifestSHA256       string
	ServerManifestSHA256 string
	MinClientVersion     string
	Message              string
	CreatedBy            string
	CreatedAt            time.Time
	IsHead               bool
	// ClientUpdate is the release's update gate, or nil when it has none (02-ops-gates R51).
	ClientUpdate json.RawMessage
	// Manifest and ServerManifest are the canonical manifest documents, set only by
	// ListReleasesWithManifests. ServerManifest stays nil for a row written before server
	// manifests existed.
	Manifest       json.RawMessage
	ServerManifest json.RawMessage
}

// HeadRelease returns the id of the release a channel currently serves.
//
// It is the one read a server needs to follow a channel: the head id names an immutable
// release, and that release's artefact is what the server loads. Kept as its own method
// rather than folded into ListReleases so a caller that only wants the id does not pay for
// a page of history, and so the bundle route's dependency is one query wide.
//
// A channel with no head row has never been published to, which is ErrChannelNotFound —
// the same sentinel ListReleases uses, because from a caller's side "no such channel" and
// "nothing on that channel" are one answer: there is no release to name.
func (d *DB) HeadRelease(ctx context.Context, channel string) (int64, error) {
	var head int64
	err := d.Pool.QueryRow(ctx,
		`SELECT release_id FROM channel_head WHERE channel = $1`, channel).Scan(&head)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrChannelNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("store: read channel head: %w", err)
	}
	return head, nil
}

// ListReleases returns a channel's releases newest first, at most limit of them, the
// channel's current head id and the next page's cursor when more rows exist. before,
// when non-nil, restricts the page to releases below it.
//
// An unknown channel returns ErrChannelNotFound, which the API maps onto a 400 because
// the channel set is fixed.
func (d *DB) ListReleases(ctx context.Context, channel string, before *int64, limit int) (int64, []ReleaseSummary, *int64, error) {
	return d.listReleases(ctx, channel, before, limit, false)
}

// ListReleasesWithManifests is ListReleases with each row's manifest documents, in the
// canonical form whose hashes are the row's manifest_sha256 and server_manifest_sha256.
// It is for a reader that builds a release on one it read: without the documents it
// cannot know what the release carries, and a reader that took "no documents" for "no
// content" would publish a release without the head's assets.
func (d *DB) ListReleasesWithManifests(ctx context.Context, channel string, before *int64, limit int) (int64, []ReleaseSummary, *int64, error) {
	return d.listReleases(ctx, channel, before, limit, true)
}

func (d *DB) listReleases(ctx context.Context, channel string, before *int64, limit int, withManifests bool) (int64, []ReleaseSummary, *int64, error) {
	head, err := d.HeadRelease(ctx, channel)
	if err != nil {
		return 0, nil, nil, err
	}

	// The documents are selected only when asked for; otherwise both columns are NULL.
	// One extra row tells a full page from the last page; it is not returned.
	rows, err := d.Pool.Query(ctx,
		`SELECT release_id, manifest_sha256, server_manifest_sha256,
		        min_client_version, message, created_by, created_at, manifest->'client_update',
		        CASE WHEN $4::boolean THEN manifest END,
		        CASE WHEN $4::boolean THEN server_manifest END
		   FROM release
		  WHERE channel = $1 AND ($2::bigint IS NULL OR release_id < $2)
		  ORDER BY release_id DESC
		  LIMIT $3`, channel, before, limit+1, withManifests)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("store: list releases: %w", err)
	}
	defer rows.Close()

	releases := make([]ReleaseSummary, 0, limit)
	for rows.Next() {
		var (
			s         ReleaseSummary
			serverSHA *string
			cu        []byte
			manifest  []byte
			serverDoc []byte
		)
		if err := rows.Scan(&s.ReleaseID, &s.ManifestSHA256, &serverSHA, &s.MinClientVersion,
			&s.Message, &s.CreatedBy, &s.CreatedAt, &cu, &manifest, &serverDoc); err != nil {
			return 0, nil, nil, fmt.Errorf("store: scan release: %w", err)
		}
		if manifest != nil {
			canonical, err := schema.Canonical(manifest)
			if err != nil {
				return 0, nil, nil, fmt.Errorf("store: canonicalize stored manifest: %w", err)
			}
			s.Manifest = canonical
		}
		if serverDoc != nil {
			canonical, err := schema.Canonical(serverDoc)
			if err != nil {
				return 0, nil, nil, fmt.Errorf("store: canonicalize stored server manifest: %w", err)
			}
			s.ServerManifest = canonical
		}
		if serverSHA != nil {
			s.ServerManifestSHA256 = *serverSHA
		}
		if cu != nil {
			s.ClientUpdate = json.RawMessage(cu)
		}
		s.IsHead = s.ReleaseID == head
		releases = append(releases, s)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, nil, fmt.Errorf("store: list releases: %w", err)
	}

	var next *int64
	if len(releases) > limit {
		releases = releases[:limit]
		last := releases[len(releases)-1].ReleaseID
		next = &last
	}
	return head, releases, next, nil
}

// readReleaseTx loads one release and canonicalises its stored manifests so the bytes
// the API echoes hash to the stored hashes exactly, regardless of how Postgres rendered
// the jsonb text. A NULL server manifest (a row written before server manifests existed)
// stays nil.
func readReleaseTx(ctx context.Context, tx pgx.Tx, id int64) (Release, error) {
	var (
		rel            Release
		manifest       []byte
		serverManifest *[]byte
		serverSHA      *string
	)
	err := tx.QueryRow(ctx,
		`SELECT release_id, channel, manifest, manifest_sha256, server_manifest,
		        server_manifest_sha256, min_client_version, message, created_by, created_at
		   FROM release WHERE release_id = $1`, id).Scan(
		&rel.ReleaseID, &rel.Channel, &manifest, &rel.ManifestSHA256, &serverManifest,
		&serverSHA, &rel.MinClientVersion, &rel.Message, &rel.CreatedBy, &rel.CreatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Release{}, pgx.ErrNoRows
		}
		return Release{}, fmt.Errorf("store: read release: %w", err)
	}
	canonical, err := schema.Canonical(manifest)
	if err != nil {
		return Release{}, fmt.Errorf("store: canonicalize stored manifest: %w", err)
	}
	rel.Manifest = canonical
	if serverManifest != nil {
		serverCanonical, err := schema.Canonical(*serverManifest)
		if err != nil {
			return Release{}, fmt.Errorf("store: canonicalize stored server manifest: %w", err)
		}
		rel.ServerManifest = serverCanonical
		if serverSHA != nil {
			rel.ServerManifestSHA256 = *serverSHA
		}
	}
	return rel, nil
}

// BundleEntry is one namespace a release's server manifest selects, together with the
// audience the namespace carries and the content address its version was stored under.
//
// Audience is read from config_namespace rather than from the manifest because the
// manifest does not record it: §4 defines the server manifest as holding the server
// namespaces, and the reader re-checks that claim against the namespace table instead of
// believing it.
type BundleEntry struct {
	Namespace string
	Audience  string
	Version   int
	SHA256    string
	Size      int64
}

// BundleSource is one published release as the bundle route reads it: everything the
// artefact needs about the release, and the documents it selects.
type BundleSource struct {
	ReleaseID            int64
	Channel              string
	CreatedAt            time.Time
	MinClientVersion     string
	ServerManifestSHA256 string
	Entries              []BundleEntry
}

// BundleSource reads one release and the server-audience namespaces its server manifest
// selects, sorted by namespace so the caller does not have to sort again.
//
// It is a read-only query with no transaction of its own: a release is immutable and its
// versions are immutable, so the only thing a snapshot could add is the guarantee that
// the release row and the namespace table agree — and they cannot disagree in a way that
// matters here, because a namespace's audience is fixed once it has a version (CFG-B1).
//
// A release written before server manifests existed has a NULL server manifest and
// therefore selects nothing; it returns an empty entry list, which the bundle route
// serves as a manifest-only artefact. A manifest that names a namespace the table does
// not have is a corrupted row and an error, not an empty bundle.
//
// With a read replica configured it reads there first. A release and the namespaces it selects
// never change once written, so the replica's copy is either the primary's or missing (it has
// not been replayed yet); any error from the replica, missing rows included, is answered by
// asking the primary, so replica lag can delay nothing and a replica outage fails nothing.
func (d *DB) BundleSource(ctx context.Context, releaseID int64) (BundleSource, error) {
	if d.Read != nil {
		if src, err := bundleSource(ctx, d.Read, releaseID); err == nil {
			return src, nil
		}
	}
	return bundleSource(ctx, d.Pool, releaseID)
}

// bundleQuerier is what bundleSource reads through: the primary's pool or the replica's.
type bundleQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func bundleSource(ctx context.Context, q bundleQuerier, releaseID int64) (BundleSource, error) {
	var (
		src BundleSource
		raw *[]byte
		sha *string
	)
	err := q.QueryRow(ctx,
		`SELECT release_id, channel, created_at, min_client_version,
		        server_manifest_sha256, server_manifest
		   FROM release WHERE release_id = $1`, releaseID).Scan(
		&src.ReleaseID, &src.Channel, &src.CreatedAt, &src.MinClientVersion, &sha, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return BundleSource{}, ErrReleaseNotFound
	}
	if err != nil {
		return BundleSource{}, fmt.Errorf("store: read release %d for a bundle: %w", releaseID, err)
	}
	if sha != nil {
		src.ServerManifestSHA256 = *sha
	}

	configs, err := serverConfig(raw)
	if err != nil {
		return BundleSource{}, fmt.Errorf("store: decode release %d server manifest: %w", releaseID, err)
	}
	if len(configs) == 0 {
		return src, nil
	}

	names := make([]string, 0, len(configs))
	for name := range configs {
		names = append(names, name)
	}
	sort.Strings(names)

	rows, err := q.Query(ctx,
		`SELECT name, audience FROM config_namespace WHERE name = ANY($1)`, names)
	if err != nil {
		return BundleSource{}, fmt.Errorf("store: read audiences for release %d: %w", releaseID, err)
	}
	defer rows.Close()

	audiences := make(map[string]string, len(names))
	for rows.Next() {
		var name, audience string
		if err := rows.Scan(&name, &audience); err != nil {
			return BundleSource{}, fmt.Errorf("store: scan namespace audience: %w", err)
		}
		audiences[name] = audience
	}
	if err := rows.Err(); err != nil {
		return BundleSource{}, fmt.Errorf("store: read audiences for release %d: %w", releaseID, err)
	}

	src.Entries = make([]BundleEntry, 0, len(names))
	for _, name := range names {
		audience, ok := audiences[name]
		if !ok {
			return BundleSource{}, fmt.Errorf("store: release %d names namespace %q, which does not exist", releaseID, name)
		}
		entry := configs[name]
		src.Entries = append(src.Entries, BundleEntry{
			Namespace: name,
			Audience:  audience,
			Version:   entry.Version,
			SHA256:    entry.SHA256,
			Size:      entry.Size,
		})
	}
	return src, nil
}

// Rollback moves a channel's head pointer to an earlier release of the same channel, in
// one transaction. It does not write a release row: rollback changes which snapshot is
// current, it does not create a snapshot.
//
// The channel_head row is locked FOR UPDATE first, so a caller whose base is no longer
// the head gets StaleReleaseError. releaseID must belong to channel, or the call returns
// ReleaseNotInChannelError. Rolling back to the current head returns ErrNoReleaseChanges.
func (d *DB) Rollback(ctx context.Context, channel string, releaseID, baseReleaseID int64, actor Entry) (Release, error) {
	var rel Release
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var err error
		rel, err = rollbackTx(ctx, tx, channel, releaseID, baseReleaseID, actor, nil)
		return err
	})
	if err != nil {
		return Release{}, err
	}
	return rel, nil
}

// rollbackTx is Rollback's body inside the caller's transaction; see publishTx.
func rollbackTx(ctx context.Context, tx pgx.Tx, channel string, releaseID, baseReleaseID int64, actor Entry, extra map[string]any) (Release, error) {
	var rel Release

	err := func() error {
		var current int64
		err := tx.QueryRow(ctx,
			`SELECT release_id FROM channel_head WHERE channel = $1 FOR UPDATE`,
			channel).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrChannelNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock channel head: %w", err)
		}
		if current != baseReleaseID {
			return &StaleReleaseError{Channel: channel, Base: baseReleaseID, Current: current}
		}

		target, err := readReleaseTx(ctx, tx, releaseID)
		if errors.Is(err, pgx.ErrNoRows) {
			return &ReleaseNotInChannelError{ReleaseID: releaseID, Channel: channel}
		}
		if err != nil {
			return err
		}
		if target.Channel != channel {
			return &ReleaseNotInChannelError{ReleaseID: releaseID, Channel: channel}
		}
		if releaseID == current {
			return ErrNoReleaseChanges
		}

		if err := moveChannelHead(ctx, tx, channel, releaseID, actor); err != nil {
			return err
		}

		audit := actor
		audit.Action = "release.rollback"
		audit.Target = channel
		audit.Details = map[string]any{"from": current, "to": releaseID}
		for k, v := range extra {
			audit.Details[k] = v
		}
		if err := WriteAudit(ctx, tx, audit); err != nil {
			return err
		}

		if err := notifyChannel(ctx, tx, channel); err != nil {
			return err
		}
		rel = target
		return nil
	}()
	if err != nil {
		return Release{}, err
	}
	return rel, nil
}

// archivedAmong returns, sorted, the names in the given manifests' config maps whose
// namespace is archived. It takes FOR SHARE on those rows so an archive cannot commit
// between the check and the release the caller then writes.
func archivedAmong(ctx context.Context, tx pgx.Tx, maps ...map[string]manifestConfig) ([]string, error) {
	var names []string
	for _, m := range maps {
		for name := range m {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx,
		`SELECT name FROM config_namespace
		  WHERE name = ANY($1) AND archived_at IS NOT NULL
		  ORDER BY name FOR SHARE`, names)
	if err != nil {
		return nil, fmt.Errorf("store: find archived namespaces: %w", err)
	}
	defer rows.Close()
	var archived []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("store: scan archived namespace: %w", err)
		}
		archived = append(archived, n)
	}
	return archived, rows.Err()
}

// Promote copies the current head release of from onto channel as a new release, in one
// transaction. The new release keeps from's config map, packs and min_client_version;
// only channel, release_id and created_at differ, so the promoted content is byte-for-
// byte the content that was validated on the lower channel.
//
// channel's head is locked FOR UPDATE and from's is locked FOR SHARE, so a promotion
// reads a stable source and cannot race a publish to the target. A base that is no
// longer channel's head is StaleReleaseError. If the new content equals channel's
// current head content, the call returns ErrNoReleaseChanges.
//
// Namespaces that are archived at promote time are left out of the copy (the source release
// is unchanged), returned in Release.SkippedArchived and recorded in the audit entry as
// skipped_archived. A head that still carries one therefore loses it on the next promote.
func (d *DB) Promote(ctx context.Context, channel, from string, baseReleaseID int64, message string, actor Entry) (Release, error) {
	var rel Release
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		var err error
		rel, err = promoteTx(ctx, tx, channel, from, baseReleaseID, message, actor, nil)
		return err
	})
	if err != nil {
		return Release{}, err
	}
	return rel, nil
}

// promoteTx is Promote's body inside the caller's transaction; see publishTx.
func promoteTx(ctx context.Context, tx pgx.Tx, channel, from string, baseReleaseID int64, message string, actor Entry, extra map[string]any) (Release, error) {
	var rel Release

	err := func() error {
		var current int64
		err := tx.QueryRow(ctx,
			`SELECT release_id FROM channel_head WHERE channel = $1 FOR UPDATE`,
			channel).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrChannelNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock channel head: %w", err)
		}
		if current != baseReleaseID {
			return &StaleReleaseError{Channel: channel, Base: baseReleaseID, Current: current}
		}

		var sourceID int64
		err = tx.QueryRow(ctx,
			`SELECT release_id FROM channel_head WHERE channel = $1 FOR SHARE`,
			from).Scan(&sourceID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrChannelNotFound
		}
		if err != nil {
			return fmt.Errorf("store: lock source channel head: %w", err)
		}

		var (
			sourceRaw       []byte
			sourceServerRaw *[]byte
		)
		if err := tx.QueryRow(ctx,
			`SELECT manifest, server_manifest FROM release WHERE release_id = $1`, sourceID).Scan(&sourceRaw, &sourceServerRaw); err != nil {
			return fmt.Errorf("store: read source release: %w", err)
		}
		var source manifestDoc
		if err := json.Unmarshal(sourceRaw, &source); err != nil {
			return fmt.Errorf("store: decode source manifest: %w", err)
		}
		sourceServer, err := serverConfig(sourceServerRaw)
		if err != nil {
			return fmt.Errorf("store: decode source server manifest: %w", err)
		}

		// A promotion composes a new release, and an archived namespace is left out of new
		// releases (migration 00005). The source release is untouched; only the copy drops it.
		// FOR SHARE for the reason Publish documents: an archive cannot slip in unseen.
		skipped, err := archivedAmong(ctx, tx, source.Config, sourceServer)
		if err != nil {
			return err
		}
		for _, name := range skipped {
			delete(source.Config, name)
			delete(sourceServer, name)
		}

		// §4 compares the content that determines what consumers receive: the client
		// config map, the server config map, the assets and the minimum client version.
		// release_id, channel and created_at always differ, so comparing the whole
		// manifest would never be equal.
		var (
			headRaw       []byte
			headServerRaw *[]byte
		)
		if err := tx.QueryRow(ctx,
			`SELECT manifest, server_manifest FROM release WHERE release_id = $1`, current).Scan(&headRaw, &headServerRaw); err != nil {
			return fmt.Errorf("store: read head release: %w", err)
		}
		var head manifestDoc
		if err := json.Unmarshal(headRaw, &head); err != nil {
			return fmt.Errorf("store: decode head manifest: %w", err)
		}
		headServer, err := serverConfig(headServerRaw)
		if err != nil {
			return fmt.Errorf("store: decode head server manifest: %w", err)
		}
		if head.MinClientVersion == source.MinClientVersion &&
			SameJSON(head.ClientUpdate, source.ClientUpdate) &&
			reflect.DeepEqual(head.Config, source.Config) &&
			reflect.DeepEqual(head.assetList(), source.assetList()) &&
			reflect.DeepEqual(headServer, sourceServer) {
			return ErrNoReleaseChanges
		}

		id, err := nextReleaseID(ctx, tx)
		if err != nil {
			return err
		}

		// Both new manifests share one timestamp, exactly as Publish does it.
		createdAt := time.Now().UTC().Truncate(time.Second)
		_, canonical, sha, err := buildReleaseManifest(channel, id, createdAt, source.MinClientVersion, source.ClientUpdate, source.Config, source.assetList())
		if err != nil {
			return err
		}
		_, serverCanonical, serverSHA, err := buildReleaseManifest(channel, id, createdAt, source.MinClientVersion, nil, sourceServer, nil)
		if err != nil {
			return err
		}

		if message == "" {
			message = fmt.Sprintf("promote %s release %d", from, sourceID)
		}
		rel, err = insertRelease(ctx, tx, id, channel, source.MinClientVersion, message, actor,
			canonical, sha, serverCanonical, serverSHA)
		if err != nil {
			return err
		}
		rel.SkippedArchived = skipped

		if err := moveChannelHead(ctx, tx, channel, id, actor); err != nil {
			return err
		}

		audit := actor
		audit.Action = "release.promote"
		audit.Target = channel
		audit.Details = map[string]any{
			"from_channel":      from,
			"source_release_id": sourceID,
			"release_id":        id,
		}
		for k, v := range extra {
			audit.Details[k] = v
		}
		if len(skipped) > 0 {
			audit.Details["skipped_archived"] = skipped
		}
		if err := WriteAudit(ctx, tx, audit); err != nil {
			return err
		}

		if err := notifyChannel(ctx, tx, channel); err != nil {
			return err
		}
		return nil
	}()
	if err != nil {
		return Release{}, err
	}
	return rel, nil
}

// headClientUpdate returns the client_update of release id's client manifest, or nil
// when it carries none.
func headClientUpdate(ctx context.Context, tx pgx.Tx, id int64) (json.RawMessage, error) {
	var raw []byte
	if err := tx.QueryRow(ctx,
		`SELECT manifest->'client_update' FROM release WHERE release_id = $1`, id).Scan(&raw); err != nil {
		return nil, fmt.Errorf("store: read head client_update: %w", err)
	}
	if raw == nil {
		return nil, nil
	}
	return json.RawMessage(raw), nil
}

// SameJSON reports whether two JSON documents are equal as values, so formatting and
// key order do not matter. Two absent documents are equal; an absent and a present one
// are not.
func SameJSON(a, b json.RawMessage) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}
