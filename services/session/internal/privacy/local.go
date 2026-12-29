package privacy

import (
	"context"
	"encoding/json"
	"fmt"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

// LocalStore is the part of Session's store its own subject uses. *store.DB implements it.
type LocalStore interface {
	ExportSubject(ctx context.Context, playerID uuid.UUID) (map[string][]map[string]any, []string, error)
	EraseSubject(ctx context.Context, playerID uuid.UUID) ([]store.SubjectAction, []store.Notice, error)
}

// StreamEraser deletes a player's event stream (*events.Client).
type StreamEraser interface {
	ErasePlayer(ctx context.Context, playerID string) (int64, error)
}

// PresenceForgetter removes a player's presence (*presence.Store).
type PresenceForgetter interface {
	Forget(ctx context.Context, player string) (int64, error)
}

// NoticePublisher sends the events an erasure owes the player's party (*events.Client via
// the api package's publisher). Nil publishes nothing.
type NoticePublisher func(ctx context.Context, notices []store.Notice)

// Local is Session's own subject: the database, and the player's keys in Valkey.
type Local struct {
	Store    LocalStore
	Streams  StreamEraser
	Presence PresenceForgetter
	Publish  NoticePublisher
}

type section struct {
	SchemaVersion int                         `json:"schema_version"`
	Service       string                      `json:"service"`
	PlayerID      string                      `json:"player_id"`
	Data          map[string][]map[string]any `json:"data"`
	Truncated     map[string]bool             `json:"truncated,omitempty"`
	Actions       []store.SubjectAction       `json:"actions,omitempty"`
}

// Export returns Session's section in the same shape the other services answer.
func (l Local) Export(ctx context.Context, player uuid.UUID) (json.RawMessage, error) {
	data, truncated, err := l.Store.ExportSubject(ctx, player)
	if err != nil {
		return nil, err
	}
	s := section{SchemaVersion: 1, Service: "session", PlayerID: player.String(), Data: data}
	if len(truncated) > 0 {
		s.Truncated = map[string]bool{}
		for _, t := range truncated {
			s.Truncated[t] = true
		}
	}
	return json.Marshal(s)
}

// Erase removes the player from the database, then from Valkey, and says what it did.
func (l Local) Erase(ctx context.Context, player uuid.UUID) (json.RawMessage, error) {
	actions, notices, err := l.Store.EraseSubject(ctx, player)
	if err != nil {
		return nil, err
	}
	if l.Publish != nil && len(notices) > 0 {
		l.Publish(ctx, notices)
	}
	if l.Streams != nil {
		n, err := l.Streams.ErasePlayer(ctx, player.String())
		if err != nil {
			return nil, fmt.Errorf("erase event stream: %w", err)
		}
		actions = append(actions, store.SubjectAction{Table: "valkey:events", Rule: "deleted", Rows: n, Note: "the event stream and its counter"})
	}
	if l.Presence != nil {
		n, err := l.Presence.Forget(ctx, player.String())
		if err != nil {
			return nil, fmt.Errorf("erase presence: %w", err)
		}
		actions = append(actions, store.SubjectAction{Table: "valkey:presence", Rule: "deleted", Rows: n, Note: "the presence lease and online-set entry"})
	}
	return json.Marshal(section{SchemaVersion: 1, Service: "session", PlayerID: player.String(), Actions: actions})
}
