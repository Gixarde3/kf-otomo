package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// TranslationConsent is a player's choice about machine translation of the messages they send:
// nil when they have not chosen, else whether they allow it.
func (s *Store) TranslationConsent(ctx context.Context, playerID string) (*bool, error) {
	var on bool
	err := s.DB.Pool.QueryRow(ctx, `SELECT translate_messages FROM chat_player_setting WHERE player_id = $1`, playerID).Scan(&on)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &on, nil
}

// SetTranslationConsent records a player's choice.
func (s *Store) SetTranslationConsent(ctx context.Context, playerID string, on bool) error {
	_, err := s.DB.Pool.Exec(ctx, `INSERT INTO chat_player_setting (player_id, translate_messages, updated_at)
		VALUES ($1, $2, now())
		ON CONFLICT (player_id) DO UPDATE SET translate_messages = $2, updated_at = now()`, playerID, on)
	return err
}

// SubjectSetting is a player's translation consent as an export shows it.
type SubjectSetting struct {
	TranslateMessages bool      `json:"translate_messages"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// SubjectSetting is playerID's stored consent for an export (design/41), nil when they never
// chose.
func (s *Store) SubjectSetting(ctx context.Context, playerID string) (*SubjectSetting, error) {
	var out SubjectSetting
	err := s.DB.Pool.QueryRow(ctx, `SELECT translate_messages, updated_at FROM chat_player_setting WHERE player_id = $1`,
		playerID).Scan(&out.TranslateMessages, &out.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.UpdatedAt = out.UpdatedAt.UTC()
	return &out, nil
}

// EraseSubjectSetting deletes playerID's consent for an erasure, and reports the rows removed.
func (s *Store) EraseSubjectSetting(ctx context.Context, playerID string) (int64, error) {
	tag, err := s.DB.Pool.Exec(ctx, `DELETE FROM chat_player_setting WHERE player_id = $1`, playerID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
