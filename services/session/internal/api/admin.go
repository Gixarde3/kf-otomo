// Staff routes (SE-7): player lookup, force-disband and the audit feed, under
// /api/admin/session with PHP Admin Auth's tokens. The guard has already checked the
// route's minimum role: viewer for the reads, live_ops for force-disband.

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/authclient"
	"github.com/otomo-live/otomo/services/session/internal/presence"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// auditSource is the service name every audit entry carries, so the Dashboard's merged
// trail can attribute it to Session.
const auditSource = "session"

// The audit feed's page size: 50 by default, at most 200, as Config's.
const (
	defaultAuditLimit = 50
	maxAuditLimit     = 200
)

// The player list's page size, the same as the audit feed's, and how many rows one
// request reads while filtering by status.
const (
	defaultPlayerLimit = 50
	maxPlayerLimit     = 200
	maxPlayerScan      = 2000
)

// maxDisbandBody caps a force-disband body and maxDisbandReason its reason.
// minDisbandReason is 06-admin-webui rule 4, which every mutating staff action shares.
const (
	maxDisbandBody   = 1 << 10
	minDisbandReason = 8
	maxDisbandReason = 500
)

// AdminStore is the part of the store the staff routes use. *store.DB implements it.
type AdminStore interface {
	ListPlayers(ctx context.Context, q string, after *store.PlayerCursor, limit int) ([]store.PlayerRow, error)
	GetProfile(ctx context.Context, playerID uuid.UUID) (store.Profile, error)
	GetParty(ctx context.Context, player string) (*store.Party, error)
	ForceDisband(ctx context.Context, partyID string, expectedMembers int, actor store.Entry) (store.Disbanded, []store.Notice, error)
	ListAudit(ctx context.Context, q store.AuditQuery, limit int) ([]store.AuditRecord, *int64, error)
}

// playerRow is one row of GET /players (06-admin-webui §7.5). A status is the presence
// a player holds now, and last_seen_at is null once the lease has gone, because that is
// where the time lives.
type playerRow struct {
	PlayerID      string     `json:"player_id"`
	DisplayName   string     `json:"display_name"`
	Discriminator int        `json:"discriminator"`
	Status        string     `json:"status"`
	PartyID       *string    `json:"party_id"`
	LastSeenAt    *time.Time `json:"last_seen_at"`
}

type playerPage struct {
	Items      []playerRow `json:"items"`
	NextCursor *string     `json:"next_cursor"`
}

// adminMember and adminParty are a party as a support screen needs it. They are built
// field by field from the store's party, so nothing a client uses to connect reaches
// them (06-admin-webui rule 15).
type adminMember struct {
	PlayerID      string `json:"player_id"`
	DisplayName   string `json:"display_name"`
	Discriminator int    `json:"discriminator"`
	Status        string `json:"status"`
}

type adminParty struct {
	ID      string        `json:"id"`
	State   string        `json:"state"`
	Members []adminMember `json:"members"`
}

// playerDetail is GET /players/{id}. SessionStartedAt, Match and ClientRelease are in the
// contract and have no source yet, so they are always null (see the service README).
//
// CreatedAt and NameChangedAt are the profile row's own columns; NameChangedAt is null for a
// player who has never renamed. Ext is the stored ext object exactly as GET /me serves it
// (profileFrom), `{}` when nothing is written.
type playerDetail struct {
	PlayerID         string          `json:"player_id"`
	DisplayName      string          `json:"display_name"`
	Discriminator    int             `json:"discriminator"`
	CreatedAt        time.Time       `json:"created_at"`
	NameChangedAt    *time.Time      `json:"name_changed_at"`
	Ext              json.RawMessage `json:"ext"`
	Status           string          `json:"status"`
	LastSeenAt       *time.Time      `json:"last_seen_at"`
	SessionStartedAt *time.Time      `json:"session_started_at"`
	Party            *adminParty     `json:"party"`
	Match            *struct{}       `json:"match"`
	ClientRelease    *string         `json:"client_release"`
	// LinkedAccounts is the player's ways to sign in, read from Auth (design/21 §9):
	// an added field, so no existing one changed. Null means Auth could not be
	// asked; an empty list means it answered "none".
	LinkedAccounts []authclient.LinkedAccount `json:"linked_accounts"`
	// Age is the player's age and consent state (design/41 §3), an added field like
	// linked_accounts. Null only when this Session has no age store.
	Age *ageView `json:"age"`
}

// LinkedAccountsReader reads a player's linked accounts. *authclient.Client implements it.
type LinkedAccountsReader interface {
	LinkedAccounts(ctx context.Context, playerID string) ([]authclient.LinkedAccount, error)
}

// linkedAccountsFor is a player's linked accounts, or nil when there is no reader or it
// failed: the staff page then says "unavailable" and keeps everything else (design/21 §9).
func (h *Handlers) linkedAccountsFor(r *http.Request, playerID string) []authclient.LinkedAccount {
	if h.LinkedAccounts == nil {
		return nil
	}
	list, err := h.LinkedAccounts.LinkedAccounts(r.Context(), playerID)
	if err != nil {
		if h.Log != nil {
			h.Log.LogAttrs(r.Context(), slog.LevelWarn, "linked accounts unavailable for the staff player detail",
				slog.String("error", err.Error()), slog.String("request_id", RequestID(r.Context())))
		}
		return nil
	}
	return list
}

type auditItem struct {
	ID        int64           `json:"id"`
	At        time.Time       `json:"at"`
	ActorID   string          `json:"actor_id"`
	ActorName string          `json:"actor_name"`
	Source    string          `json:"source"`
	Action    string          `json:"action"`
	Target    string          `json:"target"`
	Details   json.RawMessage `json:"details"`
}

type auditPage struct {
	Entries    []auditItem `json:"entries"`
	NextCursor *string     `json:"next_cursor"`
}

func (h *Handlers) adminStoreReady(w http.ResponseWriter, r *http.Request) bool {
	if h.Admin == nil {
		h.internalError(w, r, errors.New("no admin store configured"))
		return false
	}
	return true
}

// leases reads the presence of players. Without a presence service everyone is offline.
func (h *Handlers) leases(ctx context.Context, players []string) (map[string]presence.Lease, error) {
	if h.Presence == nil {
		return map[string]presence.Lease{}, nil
	}
	return h.Presence.Leases(ctx, players)
}

// statusOf is a lease's status, offline when there is no lease.
func statusOf(l presence.Lease) string {
	if l.Status == "" {
		return presence.StatusOffline
	}
	return l.Status
}

// lastSeen is a lease's last beat, nil when there is none.
func lastSeen(l presence.Lease) *time.Time {
	if l.LastBeat.IsZero() {
		return nil
	}
	return &l.LastBeat
}

// listPlayers serves GET /players?q=&status=&cursor=&limit=: a page of players, by name.
// q is a player id, Name#1234, or the start of a name; empty lists everyone.
//
// Presence is in Valkey, so status cannot be a condition on the query: rows are read in
// batches and filtered here, at most maxPlayerScan of them per request. A page can
// therefore come back short, or empty, with a next_cursor; "Load more" carries on from it.
func (h *Handlers) listPlayers(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := defaultPlayerLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxPlayerLimit {
			WriteError(w, r, http.StatusBadRequest, "validation_failed",
				fmt.Sprintf("limit must be an integer between 1 and %d", maxPlayerLimit))
			return
		}
		limit = n
	}
	status := q.Get("status")
	if status != "" && status != presence.StatusOffline && !presence.ValidStatus(status) {
		WriteError(w, r, http.StatusBadRequest, "validation_failed",
			"status must be online, in_menus, in_game, away or offline")
		return
	}
	var after *store.PlayerCursor
	if raw := q.Get("cursor"); raw != "" {
		c, err := decodePlayerCursor(raw)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "cursor is malformed")
			return
		}
		after = &c
	}
	if !h.adminStoreReady(w, r) {
		return
	}

	out := playerPage{Items: make([]playerRow, 0, limit)}
	for scanned := 0; ; {
		rows, err := h.Admin.ListPlayers(r.Context(), q.Get("q"), after, limit+1)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		more := len(rows) > limit
		if more {
			rows = rows[:limit]
		}
		ids := make([]string, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.PlayerID.String())
		}
		leases, err := h.leases(r.Context(), ids)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		for i, row := range rows {
			lease := leases[row.PlayerID.String()]
			if status != "" && statusOf(lease) != status {
				continue
			}
			if len(out.Items) == limit {
				// The page is full and this row is on the next one.
				if err := h.writePlayerPage(w, r, out, &rows[i-1]); err != nil {
					h.internalError(w, r, err)
				}
				return
			}
			item := playerRow{
				PlayerID: row.PlayerID.String(), DisplayName: row.DisplayName,
				Discriminator: row.Discriminator, Status: statusOf(lease), LastSeenAt: lastSeen(lease),
			}
			if row.PartyID != "" {
				item.PartyID = &row.PartyID
			}
			out.Items = append(out.Items, item)
		}
		scanned += len(rows)
		if !more {
			if err := h.writePlayerPage(w, r, out, nil); err != nil {
				h.internalError(w, r, err)
			}
			return
		}
		last := store.CursorOf(rows[len(rows)-1])
		after = &last
		if status == "" || scanned >= maxPlayerScan || len(out.Items) == limit {
			if err := h.writePlayerPage(w, r, out, &rows[len(rows)-1]); err != nil {
				h.internalError(w, r, err)
			}
			return
		}
	}
}

// writePlayerPage answers with out, and a next_cursor after last when there is one.
func (h *Handlers) writePlayerPage(w http.ResponseWriter, _ *http.Request, out playerPage, last *store.PlayerRow) error {
	if last != nil {
		c, err := encodePlayerCursor(store.CursorOf(*last))
		if err != nil {
			return err
		}
		out.NextCursor = &c
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// getPlayer serves GET /players/{id}: the profile, presence and party (null when the
// player is in none).
func (h *Handlers) getPlayer(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "id must be a player UUID")
		return
	}
	if !h.adminStoreReady(w, r) {
		return
	}
	p, err := h.Admin.GetProfile(r.Context(), id)
	if errors.Is(err, store.ErrProfileNotFound) {
		WriteError(w, r, http.StatusNotFound, "player_not_found", "no such player")
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	party, err := h.Admin.GetParty(r.Context(), id.String())
	if errors.Is(err, store.ErrNotInParty) {
		party, err = nil, nil
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}

	ids := []string{id.String()}
	if party != nil {
		for _, m := range party.Members {
			ids = append(ids, m.PlayerID)
		}
	}
	leases, err := h.leases(r.Context(), ids)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	lease := leases[id.String()]
	out := playerDetail{
		PlayerID: p.PlayerID.String(), DisplayName: p.DisplayName, Discriminator: p.Discriminator,
		CreatedAt: p.CreatedAt, NameChangedAt: p.NameChangedAt, Ext: profileFrom(p).Ext,
		Status: statusOf(lease), LastSeenAt: lastSeen(lease),
		LinkedAccounts: h.linkedAccountsFor(r, id.String()),
	}
	if h.Ages != nil {
		a, err := h.Ages.GetAge(r.Context(), id)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		v := viewAge(a)
		out.Age = &v
	}
	if party != nil {
		out.Party = &adminParty{ID: party.ID, State: party.State, Members: make([]adminMember, 0, len(party.Members))}
		for _, m := range party.Members {
			out.Party.Members = append(out.Party.Members, adminMember{
				PlayerID: m.PlayerID, DisplayName: m.DisplayName, Discriminator: m.Discriminator,
				Status: statusOf(leases[m.PlayerID]),
			})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// disbandMember and disbandResponse are the answer to a force-disband. The body is what
// lets a staff screen say what happened and link the audit row without re-reading the
// feed (06-admin-webui §7.5).
type disbandMember struct {
	PlayerID      string `json:"player_id"`
	DisplayName   string `json:"display_name"`
	Discriminator int    `json:"discriminator"`
}

type disbandResponse struct {
	PartyID     string          `json:"party_id"`
	DisbandedAt time.Time       `json:"disbanded_at"`
	Members     []disbandMember `json:"members"`
	AuditID     string          `json:"audit_id"`
}

// forceDisband serves POST /parties/{party_id}/disband with {reason,
// expected_member_count}: live_ops. The party is deleted in any state and the audit row
// is written in the same transaction (SES-A5). A running match is not cancelled; the
// Allocator's later callback finds no party and is answered 204 (doc 14 §2 note 2).
// Every member gets party.disbanded.
//
// It answers 200 with the party's members and the audit id, 404 party_not_found, 409
// stale_party when the party no longer has the members the operator saw, or 422
// reason_required for a reason under 8 characters. The server is the check that matters
// here: a staff screen disabling its button is not (06-admin-webui rule 4).
func (h *Handlers) forceDisband(w http.ResponseWriter, r *http.Request) {
	partyID, ok := pathID(w, r, "party_id", "validation_failed")
	if !ok {
		return
	}
	var req struct {
		Reason              string `json:"reason"`
		ExpectedMemberCount *int   `json:"expected_member_count"`
	}
	if r.ContentLength != 0 {
		if !decodeBody(w, r, maxDisbandBody, &req) {
			return
		}
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if n := len([]rune(req.Reason)); n < minDisbandReason {
		WriteErrorDetails(w, r, http.StatusUnprocessableEntity, "reason_required",
			fmt.Sprintf("reason must be at least %d characters", minDisbandReason), map[string]any{"field": "reason"})
		return
	} else if n > maxDisbandReason {
		WriteError(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("reason must be at most %d characters", maxDisbandReason))
		return
	}
	if req.ExpectedMemberCount == nil || *req.ExpectedMemberCount < 1 {
		WriteErrorDetails(w, r, http.StatusUnprocessableEntity, "validation_failed",
			"expected_member_count must be at least 1", map[string]any{"field": "expected_member_count"})
		return
	}
	if !h.adminStoreReady(w, r) {
		return
	}
	who := auth.IdentityFrom(r.Context())
	if who == nil {
		h.internalError(w, r, errors.New("force-disband reached without a verified identity"))
		return
	}
	actor := store.Entry{ActorID: who.Subject, ActorName: who.ActorName(),
		Details: map[string]any{"reason": req.Reason}}
	gone, notices, err := h.Admin.ForceDisband(r.Context(), partyID, *req.ExpectedMemberCount, actor)
	var stale *store.StalePartyError
	switch {
	case errors.Is(err, store.ErrPartyNotFound):
		WriteError(w, r, http.StatusNotFound, "party_not_found", "no such party")
		return
	case errors.As(err, &stale):
		WriteErrorDetails(w, r, http.StatusConflict, "stale_party", "the party's members have changed",
			map[string]any{"current_member_count": stale.Members})
		return
	case err != nil:
		h.internalError(w, r, err)
		return
	}
	h.publish(r, notices)

	out := disbandResponse{
		PartyID: gone.Party.ID, DisbandedAt: gone.At.UTC(), AuditID: strconv.FormatInt(gone.AuditID, 10),
		Members: make([]disbandMember, 0, len(gone.Party.Members)),
	}
	for _, m := range gone.Party.Members {
		out.Members = append(out.Members, disbandMember{m.PlayerID, m.DisplayName, m.Discriminator})
	}
	writeJSON(w, http.StatusOK, out)
}

// listAudit serves GET /audit: Session's staff actions, newest first, in the shape
// Config's feed uses, so the Dashboard merges the two without translating. Parameters:
// limit (1 to 200, default 50), cursor (opaque, from next_cursor), actor (id or name),
// action, from and to (RFC 3339).
func (h *Handlers) listAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := defaultAuditLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxAuditLimit {
			WriteError(w, r, http.StatusBadRequest, "validation_failed",
				fmt.Sprintf("limit must be an integer between 1 and %d", maxAuditLimit))
			return
		}
		limit = n
	}
	var query store.AuditQuery
	if raw := q.Get("cursor"); raw != "" {
		before, err := decodeAuditCursor(raw)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "cursor is malformed")
			return
		}
		query.Before = &before
	}
	if v := q.Get("action"); v != "" {
		query.Action = &v
	}
	if v := q.Get("actor"); v != "" {
		query.Actor = &v
	}
	for _, f := range []struct {
		name string
		dst  **time.Time
	}{{"from", &query.From}, {"to", &query.To}} {
		if v := q.Get(f.name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "validation_failed", f.name+" must be an RFC3339 timestamp")
				return
			}
			*f.dst = &t
		}
	}
	if !h.adminStoreReady(w, r) {
		return
	}
	entries, next, err := h.Admin.ListAudit(r.Context(), query, limit)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	out := auditPage{Entries: make([]auditItem, 0, len(entries))}
	for _, e := range entries {
		out.Entries = append(out.Entries, auditItem{
			ID: e.ID, At: e.At, ActorID: e.ActorID, ActorName: e.ActorName,
			Source: auditSource, Action: e.Action, Target: e.Target, Details: e.Details,
		})
	}
	if next != nil {
		c := encodeAuditCursor(*next)
		out.NextCursor = &c
	}
	writeJSON(w, http.StatusOK, out)
}

// The player list's cursor is the row it follows, base64url and unpadded like the audit
// feed's, so a page is a keyset range and never an offset.
func encodePlayerCursor(c store.PlayerCursor) (string, error) {
	body, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode player cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(body), nil
}

func decodePlayerCursor(raw string) (store.PlayerCursor, error) {
	var c store.PlayerCursor
	body, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return c, fmt.Errorf("cursor is not base64url: %w", err)
	}
	if err := json.Unmarshal(body, &c); err != nil {
		return c, fmt.Errorf("cursor is not a JSON object: %w", err)
	}
	if c.Discriminator < 1 || c.Discriminator > 9999 {
		return c, errors.New("cursor discriminator is out of range")
	}
	return c, nil
}

// The cursor is Config's: base64url, unpadded, of {"before":id}.
type auditCursor struct {
	Before int64 `json:"before"`
}

func encodeAuditCursor(id int64) string {
	body, _ := json.Marshal(auditCursor{Before: id})
	return base64.RawURLEncoding.EncodeToString(body)
}

func decodeAuditCursor(raw string) (int64, error) {
	body, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return 0, fmt.Errorf("cursor is not base64url: %w", err)
	}
	var c auditCursor
	if err := json.Unmarshal(body, &c); err != nil {
		return 0, fmt.Errorf("cursor is not a JSON object: %w", err)
	}
	if c.Before < 1 {
		return 0, errors.New("cursor before must be at least 1")
	}
	return c.Before, nil
}
