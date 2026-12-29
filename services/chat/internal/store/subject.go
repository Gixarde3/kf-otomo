// Player data rights (design/41-player-data-rights.md): export and erase one player's chat
// data, and the time-based retention sweep.

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// SubjectExportLimit is the most messages one export carries: the newest ones. A player who has
// sent more is told the section was truncated.
const SubjectExportLimit = 10000

// SubjectMessage is one message a player sent, as the export shows it.
type SubjectMessage struct {
	ChannelID    string            `json:"channel_id"`
	Seq          int64             `json:"seq"`
	SentAt       time.Time         `json:"sent_at"`
	Body         string            `json:"body,omitempty"`
	Attachment   string            `json:"attachment,omitempty"`
	Translation  string            `json:"translation,omitempty"`
	Translations map[string]string `json:"translations,omitempty"`
}

// ExportSubject returns the newest SubjectExportLimit messages playerID sent, newest first, and
// whether there were more.
func (s *Store) ExportSubject(ctx context.Context, playerID string) ([]SubjectMessage, bool, error) {
	rows, err := s.DB.Pool.Query(ctx, `
		SELECT channel_id, seq, sent_at, body, attachment, translation, translations
		  FROM chat_message
		 WHERE sender_id = $1
		 ORDER BY sent_at DESC, channel_id, seq DESC
		 LIMIT $2`, playerID, SubjectExportLimit+1)
	if err != nil {
		return nil, false, fmt.Errorf("store: export a subject: %w", err)
	}
	defer rows.Close()
	out := []SubjectMessage{}
	for rows.Next() {
		var (
			m                         SubjectMessage
			body, attach, translation *string
			translations              []byte
		)
		if err := rows.Scan(&m.ChannelID, &m.Seq, &m.SentAt, &body, &attach, &translation, &translations); err != nil {
			return nil, false, fmt.Errorf("store: export a subject: %w", err)
		}
		m.SentAt = m.SentAt.UTC()
		if body != nil {
			m.Body = *body
		}
		if attach != nil {
			m.Attachment = *attach
		}
		if translation != nil {
			m.Translation = *translation
		}
		if len(translations) > 0 {
			_ = json.Unmarshal(translations, &m.Translations)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("store: export a subject: %w", err)
	}
	truncated := len(out) > SubjectExportLimit
	if truncated {
		out = out[:SubjectExportLimit]
	}
	return out, truncated, nil
}

// EraseSubject deletes every message playerID sent, in every channel, and reports how many. A
// player with nothing stored deletes nothing, so a repeat is harmless. The other players'
// messages in the same channels stay; the sequence simply has gaps, which a reader's cursor
// already tolerates (trimming makes the same gaps).
func (s *Store) EraseSubject(ctx context.Context, playerID string) (int64, error) {
	tag, err := s.DB.Pool.Exec(ctx, `DELETE FROM chat_message WHERE sender_id = $1`, playerID)
	if err != nil {
		return 0, fmt.Errorf("store: erase a subject: %w", err)
	}
	return tag.RowsAffected(), nil
}

// RetentionLockKey is the Postgres advisory lock a retention sweep holds, so several copies of
// chat do not sweep the same rows at once ("chatret1" as a number).
const RetentionLockKey int64 = 0x6368617472657431

// SweepOldMessages deletes messages sent before `before`, at most batch per transaction, until
// none are left. Each batch runs under RetentionLockKey taken with pg_try_advisory_xact_lock:
// when another copy holds it, this one stops and reports locked=false, leaving the work to it.
func (s *Store) SweepOldMessages(ctx context.Context, before time.Time, batch int) (deleted int64, locked bool, err error) {
	if batch <= 0 {
		batch = 1000
	}
	for {
		var n int64
		got := false
		err := pgx.BeginFunc(ctx, s.DB.Pool, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, RetentionLockKey).Scan(&got); err != nil {
				return err
			}
			if !got {
				return nil
			}
			tag, err := tx.Exec(ctx, `
				DELETE FROM chat_message
				 WHERE ctid IN (SELECT ctid FROM chat_message WHERE sent_at < $1 LIMIT $2)`, before, batch)
			if err != nil {
				return err
			}
			n = tag.RowsAffected()
			return nil
		})
		if err != nil {
			return deleted, locked, fmt.Errorf("store: retention sweep: %w", err)
		}
		if !got {
			return deleted, locked, nil
		}
		locked = true
		deleted += n
		if n < int64(batch) {
			return deleted, true, nil
		}
	}
}
