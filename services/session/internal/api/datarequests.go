// Export and erasure requests (design/41-player-data-rights.md §4): the player's own routes
// under /api/player/session/me/data-requests and the staff queue under
// /api/admin/session/data-requests. Both only record a request; internal/privacy works it.
//
// Neither route asks the player to sign in again (a player token carries no time of sign-in),
// so both wait out a cool-down instead, during which the request shows in the player's list on
// every device and can be cancelled: an erasure SESSION_DATA_ERASE_COOLDOWN (72 h by default),
// so a stolen session or a regretted tap cannot erase an account on the spot, and an export
// SESSION_DATA_EXPORT_COOLDOWN (24 h), so a stolen session cannot walk off with everything at
// once. A player's export may also be asked for only once per SESSION_DATA_EXPORT_INTERVAL. A
// staff request is made by an admin with a written reason, is audited, and is due at once.

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// DataRequestStore is the part of the store the request routes use. *store.DB implements it.
type DataRequestStore interface {
	CreateDataRequest(ctx context.Context, n store.NewDataRequest) (store.DataRequest, bool, error)
	GetDataRequest(ctx context.Context, id uuid.UUID) (store.DataRequest, error)
	ListDataRequests(ctx context.Context, q store.DataRequestQuery, limit int) ([]store.DataRequest, error)
	CancelDataRequest(ctx context.Context, id uuid.UUID, owner *uuid.UUID, audit *store.Entry) (store.DataRequest, error)
	RetryDataRequest(ctx context.Context, id uuid.UUID, audit store.Entry) (store.DataRequest, error)
	DataRequestBundle(ctx context.Context, id uuid.UUID, owner *uuid.UUID, now time.Time) ([]byte, error)
}

const (
	maxDataRequestBody   = 1 << 10
	playerRequestLimit   = 20
	defaultRequestLimit  = 50
	maxRequestQueueLimit = 200
)

type stepView struct {
	Service    string          `json:"service"`
	State      string          `json:"state"`
	Attempts   int             `json:"attempts"`
	Outcome    json.RawMessage `json:"outcome,omitempty"`
	LastError  string          `json:"last_error,omitempty"`
	FinishedAt *time.Time      `json:"finished_at"`
}

type requestView struct {
	RequestID       string     `json:"request_id"`
	PlayerID        string     `json:"player_id"`
	Kind            string     `json:"kind"`
	Origin          string     `json:"origin"`
	State           string     `json:"state"`
	NotBefore       time.Time  `json:"not_before"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	FinishedAt      *time.Time `json:"finished_at"`
	BundleAvailable bool       `json:"bundle_available"`
	BundleExpiresAt *time.Time `json:"bundle_expires_at"`
	Cancellable     bool       `json:"cancellable"`
	// Staff only.
	RequestedBy     string     `json:"requested_by,omitempty"`
	RequestedByName string     `json:"requested_by_name,omitempty"`
	Reason          string     `json:"reason,omitempty"`
	Attempts        *int       `json:"attempts,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
	Steps           []stepView `json:"steps,omitempty"`
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func viewRequest(r store.DataRequest, staff bool, now time.Time) requestView {
	v := requestView{
		RequestID: r.ID.String(), PlayerID: r.PlayerID.String(), Kind: r.Kind, Origin: r.Origin, State: r.State,
		NotBefore: r.NotBefore.UTC(), CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
		FinishedAt: utcPtr(r.FinishedAt), BundleExpiresAt: utcPtr(r.BundleExpiresAt),
		BundleAvailable: r.HasBundle && (r.BundleExpiresAt == nil || r.BundleExpiresAt.After(now)),
		Cancellable:     r.State == store.RequestQueued && r.Attempts == 0,
	}
	if staff {
		attempts := r.Attempts
		v.RequestedBy, v.RequestedByName, v.Reason, v.Attempts, v.LastError =
			r.RequestedBy, r.RequestedByName, r.Reason, &attempts, r.LastError
	}
	for _, s := range r.Steps {
		sv := stepView{Service: s.Service, State: s.State, Attempts: s.Attempts, FinishedAt: utcPtr(s.FinishedAt)}
		if staff {
			sv.Outcome, sv.LastError = s.Outcome, s.LastError
		}
		v.Steps = append(v.Steps, sv)
	}
	return v
}

func (h *Handlers) requestsReady(w http.ResponseWriter, r *http.Request) bool {
	if h.DataRequests == nil || h.DataRequestSteps == nil {
		WriteError(w, r, http.StatusServiceUnavailable, "data_requests_unavailable", "data requests are not configured on this deployment")
		return false
	}
	return true
}

func (h *Handlers) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func kindOK(w http.ResponseWriter, r *http.Request, kind string) bool {
	if kind != store.KindExport && kind != store.KindErase {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "kind must be export or erase", map[string]any{"field": "kind"})
		return false
	}
	return true
}

func requestPathID(w http.ResponseWriter, r *http.Request) (uuid.UUID, bool) {
	id, err := uuid.Parse(r.PathValue("request_id"))
	if err != nil || id == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "request_id must be a UUID")
		return uuid.UUID{}, false
	}
	return id, true
}

// createMyDataRequest serves POST /api/player/session/me/data-requests {kind}. 202 with the
// new request; 200 with the open one when the player already has one of that kind; 429
// data_request_too_soon for an export inside the interval since the last finished one.
func (h *Handlers) createMyDataRequest(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind string `json:"kind"`
	}
	if !decodeBody(w, r, maxDataRequestBody, &req) || !kindOK(w, r, req.Kind) || !h.requestsReady(w, r) {
		return
	}
	player := auth.IdentityFrom(r.Context()).PlayerUUID()
	now := h.now()
	notBefore := now
	if req.Kind == store.KindErase {
		notBefore = now.Add(h.EraseCooldown)
	} else {
		notBefore = now.Add(h.ExportCooldown)
		recent, err := h.DataRequests.ListDataRequests(r.Context(), store.DataRequestQuery{PlayerID: &player, State: store.RequestDone}, playerRequestLimit)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		interval := h.ExportInterval
		for _, x := range recent {
			if x.Kind == store.KindExport && x.Origin == store.OriginPlayer && x.FinishedAt != nil && now.Sub(*x.FinishedAt) < interval {
				retry := x.FinishedAt.Add(interval).Sub(now)
				w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
				WriteErrorDetails(w, r, http.StatusTooManyRequests, "data_request_too_soon",
					"an export was made recently; ask again later", map[string]any{"retry_after_seconds": int(retry.Seconds()) + 1})
				return
			}
		}
	}
	got, created, err := h.DataRequests.CreateDataRequest(r.Context(), store.NewDataRequest{
		PlayerID: player, Kind: req.Kind, Origin: store.OriginPlayer, RequestedBy: player.String(),
		NotBefore: notBefore, Steps: h.DataRequestSteps(req.Kind),
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	status := http.StatusAccepted
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, viewRequest(got, false, now))
}

// listMyDataRequests serves GET /api/player/session/me/data-requests: the player's last 20.
func (h *Handlers) listMyDataRequests(w http.ResponseWriter, r *http.Request) {
	if !h.requestsReady(w, r) {
		return
	}
	player := auth.IdentityFrom(r.Context()).PlayerUUID()
	items, err := h.DataRequests.ListDataRequests(r.Context(), store.DataRequestQuery{PlayerID: &player}, playerRequestLimit)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	now := h.now()
	out := make([]requestView, 0, len(items))
	for _, x := range items {
		out = append(out, viewRequest(x, false, now))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out})
}

// cancelMyDataRequest serves DELETE /api/player/session/me/data-requests/{request_id}: 200
// with the cancelled request, 404 data_request_not_found (also for another player's), 409
// data_request_started once any service has been asked.
func (h *Handlers) cancelMyDataRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := requestPathID(w, r)
	if !ok || !h.requestsReady(w, r) {
		return
	}
	player := auth.IdentityFrom(r.Context()).PlayerUUID()
	got, err := h.DataRequests.CancelDataRequest(r.Context(), id, &player, nil)
	if !h.requestError(w, r, err) {
		return
	}
	writeJSON(w, http.StatusOK, viewRequest(got, false, h.now()))
}

// myDataRequestBundle serves GET /api/player/session/me/data-requests/{request_id}/bundle.
func (h *Handlers) myDataRequestBundle(w http.ResponseWriter, r *http.Request) {
	id, ok := requestPathID(w, r)
	if !ok || !h.requestsReady(w, r) {
		return
	}
	player := auth.IdentityFrom(r.Context()).PlayerUUID()
	h.serveBundle(w, r, id, &player)
}

func (h *Handlers) serveBundle(w http.ResponseWriter, r *http.Request, id uuid.UUID, owner *uuid.UUID) {
	body, err := h.DataRequests.DataRequestBundle(r.Context(), id, owner, h.now())
	if !h.requestError(w, r, err) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="player-data-%s.json"`, id.String()))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// requestError answers a store error and reports whether there was none.
func (h *Handlers) requestError(w http.ResponseWriter, r *http.Request, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrDataRequestNotFound):
		WriteError(w, r, http.StatusNotFound, "data_request_not_found", "no such data request")
	case errors.Is(err, store.ErrDataRequestState):
		WriteError(w, r, http.StatusConflict, "data_request_started", "the data request is not in a state that allows this")
	case errors.Is(err, store.ErrNoBundle):
		WriteError(w, r, http.StatusNotFound, "bundle_not_available", "the export is not finished, has expired, or this is not an export")
	default:
		h.internalError(w, r, err)
	}
	return false
}

// staffActor is the audit actor of a staff request route.
func (h *Handlers) staffActor(w http.ResponseWriter, r *http.Request, action string) (store.Entry, bool) {
	who := auth.IdentityFrom(r.Context())
	if who == nil {
		h.internalError(w, r, errors.New("staff data request reached without a verified identity"))
		return store.Entry{}, false
	}
	return store.Entry{ActorID: who.Subject, ActorName: who.ActorName(), Action: action}, true
}

// staffCreateDataRequest serves POST /api/admin/session/players/{id}/data-requests {kind,
// reason}: admin. Due at once, audited. 202, or 200 with the open request of that kind.
func (h *Handlers) staffCreateDataRequest(w http.ResponseWriter, r *http.Request) {
	player, err := uuid.Parse(r.PathValue("id"))
	if err != nil || player == uuid.Nil() {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "id must be a UUID")
		return
	}
	var req struct {
		Kind   string `json:"kind"`
		Reason string `json:"reason"`
	}
	if !decodeBody(w, r, maxDataRequestBody, &req) || !kindOK(w, r, req.Kind) || !reasonOK(w, r, req.Reason) || !h.requestsReady(w, r) {
		return
	}
	actor, ok := h.staffActor(w, r, "player.data_"+req.Kind+"_requested")
	if !ok {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	actor.Details = map[string]any{"reason": reason}
	got, created, err := h.DataRequests.CreateDataRequest(r.Context(), store.NewDataRequest{
		PlayerID: player, Kind: req.Kind, Origin: store.OriginStaff, RequestedBy: actor.ActorID,
		RequestedByName: actor.ActorName, Reason: reason, NotBefore: h.now(), Steps: h.DataRequestSteps(req.Kind),
		Audit: &actor,
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	status := http.StatusAccepted
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, viewRequest(got, true, h.now()))
}

// staffListDataRequests serves GET /api/admin/session/data-requests: the queue, newest first.
// Filters: state, player_id; paging: limit (1-200), cursor.
func (h *Handlers) staffListDataRequests(w http.ResponseWriter, r *http.Request) {
	if !h.requestsReady(w, r) {
		return
	}
	q := r.URL.Query()
	limit := defaultRequestLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxRequestQueueLimit {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "limit must be an integer between 1 and 200")
			return
		}
		limit = n
	}
	var query store.DataRequestQuery
	switch s := q.Get("state"); s {
	case "", store.RequestQueued, store.RequestRunning, store.RequestDone, store.RequestFailed, store.RequestCancelled:
		query.State = s
	default:
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "state must be queued, running, done, failed or cancelled")
		return
	}
	if raw := q.Get("player_id"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "player_id must be a UUID")
			return
		}
		query.PlayerID = &id
	}
	if raw := q.Get("cursor"); raw != "" {
		at, id, err := decodeRequestCursor(raw)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "cursor is malformed")
			return
		}
		query.Before, query.BeforeID = &at, &id
	}
	items, err := h.DataRequests.ListDataRequests(r.Context(), query, limit+1)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		c := encodeRequestCursor(last.CreatedAt, last.ID)
		next = &c
	}
	now := h.now()
	out := make([]requestView, 0, len(items))
	for _, x := range items {
		out = append(out, viewRequest(x, true, now))
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out, "next_cursor": next})
}

func encodeRequestCursor(at time.Time, id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(at.UTC().Format(time.RFC3339Nano) + "|" + id.String()))
}

func decodeRequestCursor(raw string) (time.Time, uuid.UUID, error) {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return time.Time{}, uuid.UUID{}, err
	}
	at, id, ok := strings.Cut(string(b), "|")
	if !ok {
		return time.Time{}, uuid.UUID{}, errors.New("no separator")
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return time.Time{}, uuid.UUID{}, err
	}
	u, err := uuid.Parse(id)
	return t, u, err
}

// staffGetDataRequest serves GET /api/admin/session/data-requests/{request_id}: one request
// with every step's outcome, which is the audit of what each service did.
func (h *Handlers) staffGetDataRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := requestPathID(w, r)
	if !ok || !h.requestsReady(w, r) {
		return
	}
	got, err := h.DataRequests.GetDataRequest(r.Context(), id)
	if !h.requestError(w, r, err) {
		return
	}
	writeJSON(w, http.StatusOK, viewRequest(got, true, h.now()))
}

// staffDataRequestBundle serves GET /api/admin/session/data-requests/{request_id}/bundle: admin.
func (h *Handlers) staffDataRequestBundle(w http.ResponseWriter, r *http.Request) {
	id, ok := requestPathID(w, r)
	if !ok || !h.requestsReady(w, r) {
		return
	}
	h.serveBundle(w, r, id, nil)
}

// staffCancelDataRequest serves POST /api/admin/session/data-requests/{request_id}/cancel: admin.
func (h *Handlers) staffCancelDataRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := requestPathID(w, r)
	if !ok || !h.requestsReady(w, r) {
		return
	}
	actor, ok := h.staffActor(w, r, "player.data_request_cancelled")
	if !ok {
		return
	}
	got, err := h.DataRequests.CancelDataRequest(r.Context(), id, nil, &actor)
	if !h.requestError(w, r, err) {
		return
	}
	writeJSON(w, http.StatusOK, viewRequest(got, true, h.now()))
}

// staffRetryDataRequest serves POST /api/admin/session/data-requests/{request_id}/retry: admin.
// Only a failed request; its failed steps run again and its finished ones do not.
func (h *Handlers) staffRetryDataRequest(w http.ResponseWriter, r *http.Request) {
	id, ok := requestPathID(w, r)
	if !ok || !h.requestsReady(w, r) {
		return
	}
	actor, ok := h.staffActor(w, r, "player.data_request_retried")
	if !ok {
		return
	}
	got, err := h.DataRequests.RetryDataRequest(r.Context(), id, actor)
	if !h.requestError(w, r, err) {
		return
	}
	writeJSON(w, http.StatusOK, viewRequest(got, true, h.now()))
}
