// The recording index: one row per recording, one row per player per recording.
//
// The index lives in Patch's own database as patch_rw, not in Config's. That is the whole
// reason the service now has a schema at all: a recording is produced at runtime and has to
// be inserted and deleted, and Config's database is reached here as the read-only patch_ro
// role precisely so that a compromised Patch cannot alter a release. Two databases keep
// both statements true.
//
// The SQL is the idempotency contract. An upload is an INSERT ... ON CONFLICT DO NOTHING
// followed by a comparison, so two producers racing on one id cannot both "win": one
// inserts, the other reads the winner back and either accepts it (same digest, same kind,
// same meta) or reports ErrConflict (anything else). Nothing ever updates a stored
// recording's bytes, so the blob a row names can never disagree with it.
package recording

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Listable is the SQL predicate (over the alias r) for a row another player may be shown in a
// list: not withdrawn by staff, and either a game server's (listed to everybody since recordings
// began) or a player upload that staff approved. Every list route and every curated list goes
// through it, so a recording nobody approved can never reach a tab by naming its id or its tag.
const Listable = `(NOT r.hidden AND (r.origin = 'server' OR r.visibility = 'public'))`

// recordingColumns is the row shape every read selects, in the order scanRecording
// expects. Kept as one constant so the list and the single read cannot drift apart.
const recordingColumns = `recording_id, kind, byte_size, sha256, meta, tags, created_at,
	       origin, COALESCE(uploader, ''), COALESCE(release_id, 0), visibility, hidden, pinned`

// playerList is the aggregated player column the list reads append after
// recordingColumns: every player in the recording, in a stable order, as an array so one
// query answers a whole page instead of one query per row.
const playerList = `
	       COALESCE((
	           SELECT array_agg(q.player_id ORDER BY q.player_id)
	           FROM recording_player q
	           WHERE q.recording_id = r.recording_id
	       ), '{}') AS players`

// errRetry is returned when the row an upload was comparing against disappeared between the
// insert and the read: a delete raced the upload. It never escapes Put, which retries once.
var errRetry = errors.New("recording: row vanished during upload")

// Repo is the Postgres-backed recording index. Build it with NewRepo; it holds no state of
// its own beyond the pool and is safe for concurrent use.
type Repo struct {
	pool *pgxpool.Pool
}

// NewRepo returns a Repo over pool.
func NewRepo(pool *pgxpool.Pool) *Repo { return &Repo{pool: pool} }

// Put stores rec and its player list, and reports whether it created the row.
//
// It is idempotent on rec.ID: the same bytes and the same metadata are accepted again and
// return created=false with the row as stored, while the same id with a different digest,
// kind or meta is ErrConflict. Players are unioned rather than replaced, so a retry that
// omits one (a truncated request, a producer that discovered a spectator late) cannot take
// a player's access away. Tags are unioned for the same reason: a retry that adds the tag a
// later pass discovered must not drop the ones already stored.
func (r *Repo) Put(ctx context.Context, rec Recording) (Recording, bool, error) {
	out, created, err := r.put(ctx, rec)
	if errors.Is(err, errRetry) {
		// The only way to get here is a delete of this id between the insert and the
		// comparison. One retry makes that race a successful upload; a second failure is
		// reported rather than looped on.
		out, created, err = r.put(ctx, rec)
	}
	return out, created, err
}

func (r *Repo) put(ctx context.Context, rec Recording) (Recording, bool, error) {
	// A nil slice would be encoded as SQL NULL, which the column refuses. "No tags" is an
	// empty array, not an absent one.
	tags := rec.Tags
	if tags == nil {
		tags = []string{}
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Recording{}, false, fmt.Errorf("recording: begin: %w", err)
	}
	// Rollback after a successful commit is a no-op, so one defer covers every path.
	defer func() { _ = tx.Rollback(ctx) }()

	origin, visibility := rec.Origin, rec.Visibility
	if origin == "" {
		origin = OriginServer
	}
	if visibility == "" {
		visibility = VisibilityParticipants
	}
	var uploader, releaseID any // NULL unless the upload names them
	if rec.Uploader != "" {
		uploader = rec.Uploader
	}
	if rec.ReleaseID > 0 {
		releaseID = rec.ReleaseID
	}

	created := true
	err = tx.QueryRow(ctx, `
		INSERT INTO recording (recording_id, kind, byte_size, sha256, meta, tags, origin, uploader, release_id, visibility)
		VALUES ($1, $2, $3, $4, $5::jsonb, $6::text[], $7, $8, $9, $10)
		ON CONFLICT (recording_id) DO NOTHING
		RETURNING true`,
		rec.ID, rec.Kind, rec.Size, rec.SHA256, string(rec.Meta), tags,
		origin, uploader, releaseID, visibility).Scan(&created)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		created = false
	case err != nil:
		return Recording{}, false, fmt.Errorf("recording: insert: %w", err)
	}

	var (
		beforeTags    []string
		beforePlayers int
		beforeVis     string
		beforeOrigin  string
	)
	if !created {
		if err := tx.QueryRow(ctx, `
			SELECT tags, (SELECT count(*) FROM recording_player WHERE recording_id = $1), visibility, origin
			FROM recording WHERE recording_id = $1`, rec.ID).
			Scan(&beforeTags, &beforePlayers, &beforeVis, &beforeOrigin); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Recording{}, false, fmt.Errorf("recording: read before: %w", err)
		}
	}

	if !created {
		var (
			gotSHA      string
			gotKind     string
			gotOrigin   string
			gotUploader string
			metaEq      bool
		)
		// meta is compared as jsonb, so a re-upload that spells the same object with
		// different whitespace or key order is the same metadata, not a conflict.
		err := tx.QueryRow(ctx, `
			SELECT sha256, kind, meta = $2::jsonb, origin, COALESCE(uploader, '')
			FROM recording
			WHERE recording_id = $1`,
			rec.ID, string(rec.Meta)).Scan(&gotSHA, &gotKind, &metaEq, &gotOrigin, &gotUploader)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return Recording{}, false, errRetry
		case err != nil:
			return Recording{}, false, fmt.Errorf("recording: read existing: %w", err)
		case gotSHA != rec.SHA256 || gotKind != rec.Kind || !metaEq || gotOrigin != origin || gotUploader != rec.Uploader:
			return Recording{}, false, fmt.Errorf("%w: %s", ErrConflict, rec.ID)
		}
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO recording_player (recording_id, player_id)
		SELECT $1, p FROM unnest($2::text[]) AS p
		ON CONFLICT DO NOTHING`,
		rec.ID, rec.Players); err != nil {
		return Recording{}, false, fmt.Errorf("recording: insert players: %w", err)
	}

	// Tags are the one mutable part of a stored recording, and only ever additively: the
	// union is what makes a retry that names one more tag a success instead of silently
	// discarding it, and the array is kept sorted so two uploads of the same tags store the
	// same row.
	if _, err := tx.Exec(ctx, `
		UPDATE recording
		SET tags = ARRAY(SELECT DISTINCT t FROM unnest(tags || $2::text[]) AS u(t) ORDER BY t)
		WHERE recording_id = $1`,
		rec.ID, tags); err != nil {
		return Recording{}, false, fmt.Errorf("recording: store tags: %w", err)
	}

	// Anything staff can see that changes on a recording they already approved sends it back to
	// review: approval was of what they looked at. (The player upload route refuses such a retry
	// outright; this is the backstop for any other caller of Put.)
	if !created && beforeOrigin == OriginPlayer && beforeVis == VisibilityPublic {
		var tagsNow []string
		var playersNow int
		if err := tx.QueryRow(ctx, `
			SELECT tags, (SELECT count(*) FROM recording_player WHERE recording_id = $1)
			FROM recording WHERE recording_id = $1`, rec.ID).Scan(&tagsNow, &playersNow); err != nil {
			return Recording{}, false, fmt.Errorf("recording: read after: %w", err)
		}
		if playersNow != beforePlayers || len(tagsNow) != len(beforeTags) {
			if _, err := tx.Exec(ctx,
				`UPDATE recording SET visibility = 'public_pending' WHERE recording_id = $1`, rec.ID); err != nil {
				return Recording{}, false, fmt.Errorf("recording: reset visibility: %w", err)
			}
		}
	}

	out, err := scanRecording(tx.QueryRow(ctx,
		`SELECT `+recordingColumns+` FROM recording WHERE recording_id = $1`, rec.ID))
	if err != nil {
		return Recording{}, false, fmt.Errorf("recording: read back: %w", err)
	}
	if out.Players, err = queryPlayers(ctx, tx, rec.ID); err != nil {
		return Recording{}, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return Recording{}, false, fmt.Errorf("recording: commit: %w", err)
	}
	return out, created, nil
}

// Get returns one recording by id, whoever was in it. It is for the producer's internal
// read; anything a player can reach goes through GetForPlayer.
func (r *Repo) Get(ctx context.Context, id string) (Recording, error) {
	out, err := scanRecording(r.pool.QueryRow(ctx, `
		SELECT `+prefixed("r.")+`
		FROM recording r
		WHERE r.recording_id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Recording{}, ErrNotFound
	}
	if err != nil {
		return Recording{}, fmt.Errorf("recording: get: %w", err)
	}
	if out.Players, err = queryPlayers(ctx, r.pool, id); err != nil {
		return Recording{}, err
	}
	return out, nil
}

// GetForPlayer returns one recording only if player is in it.
//
// Membership is part of the query rather than a second check in the handler, so there is
// exactly one place that can answer "may this player see this recording". A recording the
// player is not in is ErrNotFound, the same error as one that does not exist: a client must
// not be able to probe the index for ids it is not entitled to.
func (r *Repo) GetForPlayer(ctx context.Context, id, player string) (Recording, error) {
	out, err := scanRecording(r.pool.QueryRow(ctx, `
		SELECT `+prefixed("r.")+`
		FROM recording r
		WHERE r.recording_id = $1 AND NOT r.hidden
		  AND (r.visibility = 'public'
		       OR EXISTS (SELECT 1 FROM recording_player p WHERE p.recording_id = r.recording_id AND p.player_id = $2))`,
		id, player))
	if errors.Is(err, pgx.ErrNoRows) {
		return Recording{}, ErrNotFound
	}
	if err != nil {
		return Recording{}, fmt.Errorf("recording: get: %w", err)
	}
	if out.Players, err = queryPlayers(ctx, r.pool, id); err != nil {
		return Recording{}, err
	}
	return out, nil
}

// ListForPlayer returns the recordings player was in, newest first.
//
// The join is the access control: a caller can only ever list rows its own player_id
// appears in, so there is no filter for a handler to forget. Newest-first is what a client
// wants — "my last match" — and recording_id breaks the tie so paging a page's worth of
// recordings made in the same second is stable.
func (r *Repo) ListForPlayer(ctx context.Context, player string, limit int) ([]Recording, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+prefixed("r.")+`,`+playerList+`
		FROM recording r
		JOIN recording_player me ON me.recording_id = r.recording_id AND me.player_id = $1
		WHERE NOT r.hidden
		ORDER BY r.created_at DESC, r.recording_id
		LIMIT $2`, player, limit)
	if err != nil {
		return nil, fmt.Errorf("recording: list: %w", err)
	}
	return scanList(rows)
}

// ListByTag returns the newest limit recordings carrying tag.
//
// This is the open-index query a replay screen's per-subject tab is built on: one tag in,
// that tag's newest rows out, the same row shape the player list returns (players included)
// so a client renders every tab from one decoder. It is a containment test against the GIN
// index rather than a filter over the table; `tags @> ARRAY[$1]` is the form GIN answers,
// and the tag's own shape was validated before this is called.
//
// The order and the tie-break are the player list's, deliberately: two tabs of the same
// screen must not disagree about which of two same-second recordings comes first.
func (r *Repo) ListByTag(ctx context.Context, tag string, limit int) ([]Recording, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+prefixed("r.")+`,`+playerList+`
		FROM recording r
		WHERE r.tags @> ARRAY[$1]::text[] AND `+Listable+`
		ORDER BY r.created_at DESC, r.recording_id
		LIMIT $2`, tag, limit)
	if err != nil {
		return nil, fmt.Errorf("recording: list by tag: %w", err)
	}
	return scanList(rows)
}

// ByIDs returns the recordings with those ids, in no particular order, and omits the ones
// that no longer exist.
//
// It is what a published order is rendered from: the list decides the order, this decides
// which entries are still there, and a missing id is simply absent from the result rather
// than an error. The caller drops the entry, which is what keeps a curated list from
// serving a hole where a deleted or expired recording used to be.
func (r *Repo) ByIDs(ctx context.Context, ids []string) ([]Recording, error) {
	if len(ids) == 0 {
		return []Recording{}, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT `+prefixed("r.")+`,`+playerList+`
		FROM recording r
		WHERE r.recording_id = ANY($1::text[]) AND `+Listable, ids)
	if err != nil {
		return nil, fmt.Errorf("recording: list by id: %w", err)
	}
	return scanList(rows)
}

// Delete removes one recording and its player rows, and returns the digest of the bytes it
// named so the caller can drop the blob if nothing else refers to it.
//
// Deleting an id that is not there is not an error: the delete route is idempotent, and a
// producer retrying a delete after a timeout has to succeed.
func (r *Repo) Delete(ctx context.Context, id string) (sha string, deleted bool, err error) {
	err = r.pool.QueryRow(ctx,
		`DELETE FROM recording WHERE recording_id = $1 RETURNING sha256`, id).Scan(&sha)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("recording: delete: %w", err)
	}
	return sha, true, nil
}

// SHAReferenced reports whether any recording still names sha. It is what keeps a delete
// from removing bytes that a second recording (a retry stored under a new id) still needs.
func (r *Repo) SHAReferenced(ctx context.Context, sha string) (bool, error) {
	var exists bool
	if err := r.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM recording WHERE sha256 = $1)`, sha).Scan(&exists); err != nil {
		return false, fmt.Errorf("recording: check references: %w", err)
	}
	return exists, nil
}

// querier is the slice of pgx.Tx and *pgxpool.Pool the reads below need, so the same query
// can run inside the upload's transaction or on its own.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// queryPlayers returns a recording's players in a stable order.
func queryPlayers(ctx context.Context, q querier, id string) ([]string, error) {
	rows, err := q.Query(ctx,
		`SELECT player_id FROM recording_player WHERE recording_id = $1 ORDER BY player_id`, id)
	if err != nil {
		return nil, fmt.Errorf("recording: read players: %w", err)
	}
	defer rows.Close()

	players := make([]string, 0, 4)
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("recording: scan player: %w", err)
		}
		players = append(players, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recording: read players: %w", err)
	}
	return players, nil
}

// scanRecording reads one row in recordingColumns order.
func scanRecording(row pgx.Row) (Recording, error) {
	var (
		rec  Recording
		meta []byte
	)
	if err := row.Scan(&rec.ID, &rec.Kind, &rec.Size, &rec.SHA256, &meta, &rec.Tags, &rec.CreatedAt,
		&rec.Origin, &rec.Uploader, &rec.ReleaseID, &rec.Visibility, &rec.Hidden, &rec.Pinned); err != nil {
		return Recording{}, err
	}
	rec.Meta = json.RawMessage(meta)
	return rec, nil
}

// scanList reads a whole page of rows selected as recordingColumns + playerList, and
// closes them. It is shared by every list query so a new one cannot scan a column out of
// order and corrupt a neighbouring field.
func scanList(rows pgx.Rows) ([]Recording, error) {
	defer rows.Close()

	out := make([]Recording, 0, 8)
	for rows.Next() {
		var (
			rec  Recording
			meta []byte
		)
		if err := rows.Scan(&rec.ID, &rec.Kind, &rec.Size, &rec.SHA256, &meta, &rec.Tags,
			&rec.CreatedAt, &rec.Origin, &rec.Uploader, &rec.ReleaseID, &rec.Visibility, &rec.Hidden,
			&rec.Pinned, &rec.Players); err != nil {
			return nil, fmt.Errorf("recording: scan list: %w", err)
		}
		rec.Meta = json.RawMessage(meta)
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("recording: list: %w", err)
	}
	return out, nil
}

// prefixed qualifies recordingColumns for a query that joins, where an unqualified
// recording_id would be ambiguous.
func prefixed(prefix string) string {
	return prefix + "recording_id, " + prefix + "kind, " + prefix + "byte_size, " +
		prefix + "sha256, " + prefix + "meta, " + prefix + "tags, " + prefix + "created_at, " +
		prefix + "origin, COALESCE(" + prefix + "uploader, ''), COALESCE(" + prefix + "release_id, 0), " +
		prefix + "visibility, " + prefix + "hidden, " + prefix + "pinned"
}
