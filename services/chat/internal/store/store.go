package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// Kind is what a channel is for. It is the one vocabulary the schema, the API and the
// fan-out topic share.
type Kind string

const (
	// KindGlobal is the instance's one public channel. It never expires.
	KindGlobal Kind = "global"
	// KindParty is a party's channel ("room" in a client's own words), scoped to a party id
	// and expiring with it.
	KindParty Kind = "party"
	// KindMatch is a match's channel (a client may call it "team"), scoped to a match id and
	// expiring shortly after the match ends.
	KindMatch Kind = "match"
)

// Valid reports whether k is one of the three kinds.
func (k Kind) Valid() bool {
	return k == KindGlobal || k == KindParty || k == KindMatch
}

// Scoped reports whether a channel of this kind needs a scope id and a lifetime.
func (k Kind) Scoped() bool { return k == KindParty || k == KindMatch }

// ChannelID is the id of the channel for a kind and scope: "global", "party:<id>",
// "match:<id>". It is derived rather than minted, so two adapters asking for the same
// party's channel cannot create two of them, and the id is also the fan-out topic.
func ChannelID(k Kind, scope string) string {
	if k == KindGlobal {
		return string(KindGlobal)
	}
	return string(k) + ":" + scope
}

// Channel is one row of chat_channel.
type Channel struct {
	ID       string
	Kind     Kind
	ScopeRef string // the party or match id; "" for global
	Title    string
	// CreatedAt and ExpiresAt bracket the channel's life. ExpiresAt is the zero time for
	// the global channel, which is the only channel without one.
	CreatedAt time.Time
	ExpiresAt time.Time
}

// Expired reports whether the channel's lifetime has passed at now. The global channel is
// never expired, whatever now is.
func (c Channel) Expired(now time.Time) bool {
	return !c.ExpiresAt.IsZero() && !now.Before(c.ExpiresAt)
}

// Message is one row of chat_message.
type Message struct {
	ChannelID  string
	Seq        int64
	SenderID   string
	Body       string // "" for an attachment-only message
	Attachment string // "" when the message carries no attachment
	SentAt     time.Time
	// Translation is the message's translation state: "" when the instance does not translate,
	// else one of the Translation* constants.
	Translation string
	// Translations holds one text per target language once the engine has answered.
	Translations map[string]string
}

// The translation states a message row may carry.
const (
	TranslationPending = "pending"
	TranslationDone    = "done"
	TranslationFailed  = "failed"
	TranslationSkipped = "skipped"
)

// Store is the message store. The zero value is not usable; build it from a *DB.
type Store struct {
	DB *DB
}

// New returns a Store over db.
func New(db *DB) *Store { return &Store{DB: db} }

// EnsureChannel returns the channel for (kind, scope), creating it when it does not exist.
//
// It is idempotent by construction: the id is derived from the kind and the scope, so the
// upsert below is a no-op for a channel that is already there. `created` says whether this
// call is what made it, which is what lets the caller publish a channel-created notice
// exactly once.
//
// A title the caller supplies replaces the stored one, because a party renames itself and
// the title is the party's own name; an empty one leaves it alone, because an adapter that
// is only resolving an id has nothing to say about the name.
//
// The `xmax = 0` in RETURNING is the documented way to tell an inserted row from one the
// ON CONFLICT clause reached: a freshly inserted tuple has no deleting transaction, an
// updated one does.
func (s *Store) EnsureChannel(ctx context.Context, kind Kind, scope, title string, ttl time.Duration) (Channel, bool, error) {
	if !kind.Valid() {
		return Channel{}, false, fmt.Errorf("channel kind %q is not one of global, party, match", kind)
	}
	if kind.Scoped() && scope == "" {
		return Channel{}, false, fmt.Errorf("a %s channel needs a scope id", kind)
	}
	if !kind.Scoped() && (scope != "" || ttl > 0) {
		return Channel{}, false, fmt.Errorf("the global channel takes no scope and no lifetime")
	}

	var expires any
	if ttl > 0 {
		expires = ttl.Seconds()
	}
	id := ChannelID(kind, scope)
	row := s.DB.Pool.QueryRow(ctx, `
		INSERT INTO chat_channel (id, kind, scope_ref, title, expires_at)
		VALUES ($1, $2, $3, NULLIF($4, ''), CASE WHEN $5::double precision IS NULL THEN NULL ELSE now() + make_interval(secs => $5::double precision) END)
		ON CONFLICT (id) DO UPDATE
		   SET title = COALESCE(NULLIF(EXCLUDED.title, ''), chat_channel.title)
		RETURNING id, kind, scope_ref, title, created_at, expires_at, (xmax = 0) AS inserted`,
		id, string(kind), nullText(scope), title, expires)

	ch, created, err := scanChannel(row)
	if err != nil {
		return Channel{}, false, fmt.Errorf("store: ensure channel %s: %w", id, err)
	}
	return ch, created, nil
}

// Channel reads one channel. ErrNotFound is a channel that does not exist — including one
// the sweep has already deleted.
func (s *Store) Channel(ctx context.Context, id string) (Channel, error) {
	row := s.DB.Pool.QueryRow(ctx, `
		SELECT id, kind, scope_ref, title, created_at, expires_at, false AS inserted
		  FROM chat_channel WHERE id = $1`, id)
	ch, _, err := scanChannel(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Channel{}, ErrNotFound
	}
	if err != nil {
		return Channel{}, fmt.Errorf("store: read channel %s: %w", id, err)
	}
	return ch, nil
}

// Append stores one message and returns it with its sequence number.
//
// Three things happen in one transaction, in this order:
//
//  1. A message this sender already wrote under the same key is returned as it stands, and
//     `created` is false. That is the idempotency the caller needs: a client that retried a
//     send must not end up with two messages, or with one at a second sequence number that
//     readers would see again.
//  2. The channel's next sequence number is taken, by incrementing the counter on the
//     channel row. One UPDATE per channel is what makes the sequence strictly increasing
//     per channel and independent across channels: writers to a busy global channel
//     serialise with each other and never with a quiet party channel.
//  3. Retention is applied: everything older than the newest `retention` messages of that
//     channel is deleted. The boundary is the seq of the (retention+1)-th newest row, so
//     gaps in the sequence (an idempotent replay consumes a number, a trimmed history
//     starts mid-sequence) cannot make the trim delete more or fewer than it should.
//
// ttl, when positive, pushes the channel's expiry out to now + ttl: a party still talking
// keeps its channel, and one that has gone quiet is swept.
func (s *Store) Append(ctx context.Context, m Message, key string, retention int, ttl time.Duration) (Message, bool, error) {
	if retention < 1 {
		return Message{}, false, fmt.Errorf("retention %d is not positive", retention)
	}
	if m.SenderID == "" || key == "" {
		return Message{}, false, errors.New("a message needs a sender and an idempotency key")
	}

	var (
		saved   Message
		created bool
	)
	err := pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
		existing, err := messageByKey(ctx, tx, m.ChannelID, m.SenderID, key)
		switch {
		case err == nil:
			saved, created = existing, false
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}

		// NULL means "leave the expiry alone", which is the global channel's only state; a
		// global channel is also guarded by kind here, so a caller that passes a lifetime for it
		// cannot push a row into violating the schema's rule that only scoped channels expire.
		var ttlSeconds any
		if ttl > 0 {
			ttlSeconds = ttl.Seconds()
		}
		var seq int64
		if err := tx.QueryRow(ctx, `
			UPDATE chat_channel
			   SET next_seq = next_seq + 1,
			       expires_at = CASE WHEN kind = 'global' OR $2::double precision IS NULL
			                         THEN expires_at
			                         ELSE now() + make_interval(secs => $2::double precision) END
			 WHERE id = $1
			 RETURNING next_seq - 1`, m.ChannelID, ttlSeconds).Scan(&seq); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: take the next sequence: %w", err)
		}

		row := tx.QueryRow(ctx, `
			INSERT INTO chat_message (channel_id, seq, sender_id, body, attachment, send_key, translation)
			VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, NULLIF($7, ''))
			ON CONFLICT (channel_id, sender_id, send_key) DO NOTHING
			RETURNING `+messageColumns,
			m.ChannelID, seq, m.SenderID, m.Body, m.Attachment, key, m.Translation)
		saved, created, err = scanMessage(row)
		if err == nil {
			return trim(ctx, tx, m.ChannelID, retention)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("store: insert message: %w", err)
		}
		// Two sends with one key raced: the other one won, and this transaction returns the
		// message it wrote. The sequence number taken above is simply unused.
		existing, err = messageByKey(ctx, tx, m.ChannelID, m.SenderID, key)
		if err != nil {
			return err
		}
		saved, created = existing, false
		return nil
	})
	if err != nil {
		return Message{}, false, err
	}
	return saved, created, nil
}

// Messages returns up to limit messages with seq > after, oldest first.
//
// The read is newest-first inside the query and re-sorted on the way out: `after` is a
// cursor, and the interesting window is always the one nearest the newest message, so
// LIMIT has to be applied to the descending order for a client that is behind by more than
// one page.
func (s *Store) Messages(ctx context.Context, channelID string, after int64, limit int) ([]Message, error) {
	rows, err := s.DB.Pool.Query(ctx, `
		SELECT `+messageColumns+`
		  FROM (SELECT * FROM chat_message
		         WHERE channel_id = $1 AND seq > $2
		         ORDER BY seq DESC
		         LIMIT $3) newest
		 ORDER BY seq ASC`, channelID, after, limit)
	if err != nil {
		return nil, fmt.Errorf("store: read messages: %w", err)
	}
	defer rows.Close()

	out := make([]Message, 0, limit)
	for rows.Next() {
		m, _, err := scanMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("store: read messages: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read messages: %w", err)
	}
	return out, nil
}

// SweepExpired deletes every channel whose lifetime has passed, returning the ids it
// deleted. The messages go with them through chat_message's ON DELETE CASCADE, so an
// expiring channel does not leave a history behind for a scope that no longer exists.
func (s *Store) SweepExpired(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := s.DB.Pool.Query(ctx, `
		DELETE FROM chat_channel
		 WHERE expires_at IS NOT NULL AND expires_at <= $1
		 RETURNING id`, now)
	if err != nil {
		return nil, fmt.Errorf("store: sweep expired channels: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: sweep expired channels: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: sweep expired channels: %w", err)
	}
	return ids, nil
}

// trim deletes everything in the channel older than its newest retention messages.
func trim(ctx context.Context, tx pgx.Tx, channelID string, retention int) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM chat_message
		 WHERE channel_id = $1
		   AND seq <= COALESCE((SELECT seq FROM chat_message
		                         WHERE channel_id = $1
		                         ORDER BY seq DESC
		                         OFFSET $2 LIMIT 1), 0)`, channelID, retention); err != nil {
		return fmt.Errorf("store: trim to the last %d messages: %w", retention, err)
	}
	return nil
}

// messageByKey reads the message one sender already wrote under key.
func messageByKey(ctx context.Context, tx pgx.Tx, channelID, senderID, key string) (Message, error) {
	row := tx.QueryRow(ctx, `
		SELECT `+messageColumns+`
		  FROM chat_message
		 WHERE channel_id = $1 AND sender_id = $2 AND send_key = $3`, channelID, senderID, key)
	m, _, err := scanMessage(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	if err != nil {
		return Message{}, fmt.Errorf("store: read the message for a key: %w", err)
	}
	return m, nil
}

// row is the subset of pgx.Row both scanners need.
type row interface {
	Scan(dest ...any) error
}

// scanChannel reads a channel row, reporting the upsert's `inserted` column as created.
func scanChannel(r row) (Channel, bool, error) {
	var (
		ch      Channel
		kind    string
		scope   *string
		title   *string
		expires *time.Time
		created bool
	)
	if err := r.Scan(&ch.ID, &kind, &scope, &title, &ch.CreatedAt, &expires, &created); err != nil {
		return Channel{}, false, err
	}
	ch.Kind = Kind(kind)
	if scope != nil {
		ch.ScopeRef = *scope
	}
	if title != nil {
		ch.Title = *title
	}
	if expires != nil {
		ch.ExpiresAt = *expires
	}
	return ch, created, nil
}

// messageColumns is the column list every message read selects, in scanMessage's order.
const messageColumns = `channel_id, seq, sender_id, body, attachment, sent_at, translation, translations`

// scanMessage reads a message row. The `inserted` result is the row error: pgx.ErrNoRows
// means the ON CONFLICT clause suppressed the insert.
func scanMessage(r row) (Message, bool, error) {
	var (
		m            Message
		body         *string
		attachment   *string
		translation  *string
		translations []byte
	)
	if err := r.Scan(&m.ChannelID, &m.Seq, &m.SenderID, &body, &attachment, &m.SentAt, &translation, &translations); err != nil {
		return Message{}, false, err
	}
	if translation != nil {
		m.Translation = *translation
	}
	if len(translations) > 0 {
		if err := json.Unmarshal(translations, &m.Translations); err != nil {
			return Message{}, false, fmt.Errorf("store: a message's translations are not a JSON object: %w", err)
		}
	}
	if body != nil {
		m.Body = *body
	}
	if attachment != nil {
		m.Attachment = *attachment
	}
	return m, true, nil
}

// nullText turns "" into SQL NULL, for the columns where empty and absent differ.
func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// SetTranslation records the engine's answer for one claimed message: its final state and, for
// "done", the text per language. It touches the row only while it is still pending and still
// carries claim, the token ClaimPending handed this copy, so exactly one result is ever written:
// a late answer cannot overwrite a state another writer already settled, and a copy whose lease
// ran out cannot overwrite the copy that re-claimed the row. It reports whether a row changed. A
// message trimmed or swept in the meantime is simply not there (false, nil).
func (s *Store) SetTranslation(ctx context.Context, channelID string, seq int64, claim, state string, texts map[string]string) (Message, bool, error) {
	var payload any
	if len(texts) > 0 {
		raw, err := json.Marshal(texts)
		if err != nil {
			return Message{}, false, fmt.Errorf("store: encode translations: %w", err)
		}
		payload = raw
	}
	row := s.DB.Pool.QueryRow(ctx, `
		UPDATE chat_message
		   SET translation = $4, translations = $5::jsonb,
		       translation_claimed_at = NULL, translation_claim = NULL
		 WHERE channel_id = $1 AND seq = $2 AND translation = 'pending' AND translation_claim = $3::uuid
		 RETURNING `+messageColumns, channelID, seq, claim, state, payload)
	m, _, err := scanMessage(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, fmt.Errorf("store: record a translation: %w", err)
	}
	return m, true, nil
}

// Before returns up to limit messages of a channel with seq < before, oldest first: the
// context an engine is given for the message at `before`.
func (s *Store) Before(ctx context.Context, channelID string, before int64, limit int) ([]Message, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.DB.Pool.Query(ctx, `
		SELECT `+messageColumns+`
		  FROM (SELECT * FROM chat_message
		         WHERE channel_id = $1 AND seq < $2
		         ORDER BY seq DESC
		         LIMIT $3) earlier
		 ORDER BY seq ASC`, channelID, before, limit)
	if err != nil {
		return nil, fmt.Errorf("store: read context: %w", err)
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, _, err := scanMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("store: read context: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Claimed is a pending message this copy holds the lease on, and the token that proves it.
type Claimed struct {
	Message
	// Claim is the token SetTranslation and ReleaseClaim must present.
	Claim string
}

// The translation queue is chat_message itself (design/38-replica-audit.md, risk 1): a pending
// row is a job, and any copy may claim it. Times are the database's now(), so copies with
// skewed clocks agree about whose lease has run out.

// ClaimPending claims up to limit pending messages for this copy, oldest first: rows nobody
// holds and rows whose claim is older than lease (their claimer died or hung). Each claimed row
// gets a fresh token. FOR UPDATE SKIP LOCKED means two copies claiming at once never take the
// same row; a row another claim committed in the meantime is re-checked and skipped, because its
// claim is no longer old. Messages older than staleAfter are left for FailStale.
func (s *Store) ClaimPending(ctx context.Context, lease, staleAfter time.Duration, limit int) ([]Claimed, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.DB.Pool.Query(ctx, `
		WITH c AS (
			SELECT channel_id, seq
			  FROM chat_message
			 WHERE translation = 'pending'
			   AND (translation_claimed_at IS NULL OR translation_claimed_at < now() - $1::bigint * interval '1 microsecond')
			   AND sent_at >= now() - $2::bigint * interval '1 microsecond'
			 ORDER BY sent_at ASC
			 LIMIT $3
			   FOR UPDATE SKIP LOCKED
		)
		UPDATE chat_message m
		   SET translation_claimed_at = now(), translation_claim = gen_random_uuid()
		  FROM c
		 WHERE m.channel_id = c.channel_id AND m.seq = c.seq
		 RETURNING m.channel_id, m.seq, m.sender_id, m.body, m.attachment, m.sent_at, m.translation, m.translations,
		           m.translation_claim::text`,
		lease.Microseconds(), staleAfter.Microseconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("store: claim pending translations: %w", err)
	}
	defer rows.Close()
	var out []Claimed
	for rows.Next() {
		var c Claimed
		m, _, err := scanMessage(claimRow{rows, &c.Claim})
		if err != nil {
			return nil, fmt.Errorf("store: claim pending translations: %w", err)
		}
		c.Message = m
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: claim pending translations: %w", err)
	}
	slices.SortFunc(out, func(a, b Claimed) int { return a.SentAt.Compare(b.SentAt) })
	return out, nil
}

// claimRow scans a message row followed by its claim token.
type claimRow struct {
	r     row
	claim *string
}

func (c claimRow) Scan(dest ...any) error { return c.r.Scan(append(dest, c.claim)...) }

// FailStale settles as failed up to limit pending messages older than staleAfter that nobody
// holds a live lease on, and returns them: no reader is still waiting for their translation,
// and a reader holding a message back for it should stop. The state change is conditional on
// 'pending', so each one is failed once, by one copy, whichever copies run it at once.
func (s *Store) FailStale(ctx context.Context, lease, staleAfter time.Duration, limit int) ([]Message, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.DB.Pool.Query(ctx, `
		WITH c AS (
			SELECT channel_id, seq
			  FROM chat_message
			 WHERE translation = 'pending'
			   AND sent_at < now() - $2::bigint * interval '1 microsecond'
			   AND (translation_claimed_at IS NULL OR translation_claimed_at < now() - $1::bigint * interval '1 microsecond')
			 ORDER BY sent_at ASC
			 LIMIT $3
			   FOR UPDATE SKIP LOCKED
		)
		UPDATE chat_message m
		   SET translation = 'failed', translation_claimed_at = NULL, translation_claim = NULL
		  FROM c
		 WHERE m.channel_id = c.channel_id AND m.seq = c.seq
		 RETURNING m.channel_id, m.seq, m.sender_id, m.body, m.attachment, m.sent_at, m.translation, m.translations`,
		lease.Microseconds(), staleAfter.Microseconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("store: fail stale translations: %w", err)
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, _, err := scanMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("store: fail stale translations: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ReleaseClaim gives a claimed message back to the queue at once, for a copy shutting down with
// the job unfinished: another copy may claim it on its next poll instead of after the lease. It
// does nothing if the claim is no longer this copy's.
func (s *Store) ReleaseClaim(ctx context.Context, channelID string, seq int64, claim string) error {
	_, err := s.DB.Pool.Exec(ctx, `
		UPDATE chat_message
		   SET translation_claimed_at = NULL, translation_claim = NULL
		 WHERE channel_id = $1 AND seq = $2 AND translation = 'pending' AND translation_claim = $3::uuid`,
		channelID, seq, claim)
	if err != nil {
		return fmt.Errorf("store: release a translation claim: %w", err)
	}
	return nil
}
