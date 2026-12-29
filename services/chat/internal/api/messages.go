// The three routes chat serves: resolve a channel, read it, and post to it.

package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/chat"
	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// The route patterns, in one place so the server's table and the tests that drive it agree.
const (
	// ResolveChannelPattern creates a channel on first use and returns it afterwards.
	ResolveChannelPattern = "POST /internal/chat/channels"
	// ReadMessagesPattern returns a channel's messages after a cursor, oldest first.
	ReadMessagesPattern = "GET /internal/chat/channels/{channel_id}/messages"
	// SendMessagePattern stores one message, or returns the one the caller's key already made.
	SendMessagePattern = "POST /internal/chat/channels/{channel_id}/messages"
)

// channelBody is the body of a channel resolve.
//
// scope is the party or match id and is required for those kinds, refused for global: a global
// channel scoped to anything would be a second global channel, which cannot exist.
type channelBody struct {
	Kind  string `json:"kind"`
	Scope string `json:"scope"`
	Title string `json:"title"`
}

// channelView is a channel on the wire.
type channelView struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	ScopeRef  string `json:"scope_ref,omitempty"`
	Title     string `json:"title,omitempty"`
	CreatedAt string `json:"created_at"`
	// ExpiresAt is absent for the global channel, which has no lifetime.
	ExpiresAt string `json:"expires_at,omitempty"`
}

func viewOfChannel(ch store.Channel) channelView {
	v := channelView{
		ID:        ch.ID,
		Kind:      string(ch.Kind),
		ScopeRef:  ch.ScopeRef,
		Title:     ch.Title,
		CreatedAt: ch.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	if !ch.ExpiresAt.IsZero() {
		v.ExpiresAt = ch.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	return v
}

// ResolveChannel serves POST /internal/chat/channels. It answers 200 with the channel, which
// is the same answer whether this call created it or found it: an adapter that retries must not
// have to care which happened.
func ResolveChannel(svc *chat.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := Player(w, r)
		if !ok {
			return
		}
		var body channelBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "request body is not the documented JSON: "+err.Error())
			return
		}
		ch, err := svc.Resolve(r.Context(), playerID, store.Kind(body.Kind), body.Scope, body.Title)
		if err != nil {
			if WriteRefusal(w, r, err) {
				return
			}
			WriteInternal(w, r)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Channel channelView `json:"channel"`
		}{viewOfChannel(ch)})
	}
}

// messageView is a message on the wire. body and attachment are omitted when empty rather than
// serialised as "", so an attachment-only message is one field and not two.
type messageView struct {
	ChannelID  string `json:"channel_id"`
	Seq        int64  `json:"seq"`
	SenderID   string `json:"sender_id"`
	Body       string `json:"body,omitempty"`
	Attachment string `json:"attachment,omitempty"`
	SentAt     string `json:"sent_at"`
	// Translation is "pending", "done", "failed" or "skipped"; absent when the instance does
	// not translate or the message predates it. Translations holds one text per language of
	// chat.rules' translation block; the adapter picks its reader's, or the body when absent.
	Translation  string            `json:"translation,omitempty"`
	Translations map[string]string `json:"translations,omitempty"`
}

func viewOfMessage(m store.Message) messageView {
	return messageView{
		ChannelID:    m.ChannelID,
		Seq:          m.Seq,
		SenderID:     m.SenderID,
		Body:         m.Body,
		Attachment:   m.Attachment,
		SentAt:       m.SentAt.UTC().Format(time.RFC3339Nano),
		Translation:  m.Translation,
		Translations: m.Translations,
	}
}

// ReadMessages serves GET /internal/chat/channels/{id}/messages?after=<seq>&limit=<n>.
//
// The result is ascending and `after` is exclusive, which is what makes the adapter's loop
// simple: read with the highest seq it has seen, push what comes back, repeat.
func ReadMessages(svc *chat.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := Player(w, r)
		if !ok {
			return
		}
		query := r.URL.Query()
		var after int64
		if raw := query.Get("after"); raw != "" {
			parsed, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || parsed < 0 {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "after must be a non-negative sequence number")
				return
			}
			after = parsed
		}
		limit := 0
		if raw := query.Get("limit"); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed <= 0 {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "limit must be a positive number")
				return
			}
			limit = parsed
		}

		channelID := r.PathValue("channel_id")
		msgs, err := svc.Read(r.Context(), playerID, channelID, after, limit)
		if err != nil {
			if WriteRefusal(w, r, err) {
				return
			}
			WriteInternal(w, r)
			return
		}
		views := make([]messageView, 0, len(msgs))
		for _, m := range msgs {
			views = append(views, viewOfMessage(m))
		}
		writeJSON(w, http.StatusOK, struct {
			ChannelID string        `json:"channel_id"`
			Messages  []messageView `json:"messages"`
		}{channelID, views})
	}
}

// sendBody is the body of a send.
//
// key is the caller's idempotency key and is required: a client that retries a send over a
// flaky link must not post the same message twice, and chat cannot tell a retry from a
// deliberate repeat without one. It is the adapter's key, not the model's.
type sendBody struct {
	Body       string `json:"body"`
	Attachment string `json:"attachment"`
	Key        string `json:"key"`
}

// SendMessage serves POST /internal/chat/channels/{id}/messages.
//
// A replay answers 200 with the message it already stored; a first send answers 201. Both
// carry `replayed`, so a caller that logs can tell which happened without comparing seqs.
func SendMessage(svc *chat.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		playerID, ok := Player(w, r)
		if !ok {
			return
		}
		var body sendBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "request body is not the documented JSON: "+err.Error())
			return
		}
		m, replayed, err := svc.Send(r.Context(), playerID, r.PathValue("channel_id"), body.Body, body.Attachment, body.Key)
		if err != nil {
			if WriteRefusal(w, r, err) {
				return
			}
			WriteInternal(w, r)
			return
		}
		status := http.StatusCreated
		if replayed {
			status = http.StatusOK
		}
		writeJSON(w, status, struct {
			Message  messageView `json:"message"`
			Replayed bool        `json:"replayed"`
		}{viewOfMessage(m), replayed})
	}
}

// writeJSON writes one JSON object with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
