// GET /players/{id}/timeline: what happened to a player lately, for support.
//
// This is the smallest version 06-admin-webui §7.5 can have: it reads the player's own
// event stream, the one the long-poll serves, so it reaches back only as far as that
// stream does (events.EventCap events, events.EventTTL since the last one) and is empty
// for a player who has been quiet. A durable log is §13 question 5.

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/events"
)

// The timeline's page size. It cannot be more than the stream holds.
const (
	defaultTimelineLimit = 50
	maxTimelineLimit     = events.EventCap
)

// EventHistory is the part of the event client the timeline uses. *events.Client
// implements it.
type EventHistory interface {
	Retained(ctx context.Context, playerID string) ([]events.Event, error)
}

// timelineKinds maps an event type to its fixed kind. A type that is not here is left
// off the timeline: friend requests and invites are not about the player's session, and
// party.updated says nothing about what changed.
var timelineKinds = map[string]string{
	events.TypePresenceChange:      "presence_changed",
	events.TypePartyKicked:         "party_left",
	events.TypePartyDisbanded:      "party_disbanded",
	events.TypePartyLaunching:      "match_started",
	events.TypePartyReturned:       "match_ended",
	events.TypePartyLoadoutChanged: "loadout_changed",
	events.TypeMatchFound:          "matched",
	events.TypeMatchReturned:       "match_ended",
}

// timelineDetail names the only payload fields a timeline shows. It is a closed struct,
// and an event's payload is decoded into it, never copied, because party.launching and
// match.found carry a player's join credential (06-admin-webui rule 15).
type timelineDetail struct {
	PartyID string `json:"party_id,omitempty"`
	MatchID string `json:"match_id,omitempty"`
	Status  string `json:"status,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

type timelineEvent struct {
	At     time.Time      `json:"at"`
	Kind   string         `json:"kind"`
	Detail timelineDetail `json:"detail"`
}

type timelinePage struct {
	Events     []timelineEvent `json:"events"`
	NextCursor *string         `json:"next_cursor"`
}

// timelineFrom turns one stream event into a timeline row. It reports false for an event
// that is not about this player: the stream also carries what happens to their friends
// and party members, and those name the player they are about.
func timelineFrom(player string, ev events.Event) (timelineEvent, bool) {
	kind, ok := timelineKinds[ev.Type]
	if !ok {
		return timelineEvent{}, false
	}
	var payload struct {
		timelineDetail
		PlayerID string `json:"player_id"`
	}
	if len(ev.Payload) > 0 {
		if err := json.Unmarshal(ev.Payload, &payload); err != nil {
			return timelineEvent{}, false
		}
	}
	if payload.PlayerID != "" && payload.PlayerID != player {
		return timelineEvent{}, false
	}
	return timelineEvent{At: ev.Time(), Kind: kind, Detail: payload.timelineDetail}, true
}

// playerTimeline serves GET /players/{id}/timeline?cursor=&limit=, newest first. The
// cursor is the audit feed's, {"before":seq}. An unknown player has an empty timeline
// rather than a 404, because the stream is not tied to a profile and reading a profile
// here would tell support nothing the detail route does not.
func (h *Handlers) playerTimeline(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "id must be a player UUID")
		return
	}
	q := r.URL.Query()
	limit := defaultTimelineLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxTimelineLimit {
			WriteError(w, r, http.StatusBadRequest, "validation_failed",
				fmt.Sprintf("limit must be an integer between 1 and %d", maxTimelineLimit))
			return
		}
		limit = n
	}
	var before int64
	if raw := q.Get("cursor"); raw != "" {
		if before, err = decodeAuditCursor(raw); err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "cursor is malformed")
			return
		}
	}

	out := timelinePage{Events: make([]timelineEvent, 0, limit)}
	if h.History == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	stream, err := h.History.Retained(r.Context(), id.String())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	for i := len(stream) - 1; i >= 0; i-- {
		ev := stream[i]
		if before != 0 && ev.Seq >= before {
			continue
		}
		row, ok := timelineFrom(id.String(), ev)
		if !ok {
			continue
		}
		if len(out.Events) == limit {
			c := encodeAuditCursor(ev.Seq + 1)
			out.NextCursor = &c
			break
		}
		out.Events = append(out.Events, row)
	}
	writeJSON(w, http.StatusOK, out)
}
