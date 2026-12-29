// Package api holds the fleet service's staff HTTP handlers: the fleet view, and adding a region,
// minting its enrolment tokens, removing it and revoking one of its nodes.
//
// Every route is a staff route, proxied by gateway_dev under /api/admin/fleet; regions never call
// these, they use the link listener (internal/link) with their certificates.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/otomo-live/otomo/services/fleet/internal/auth"
	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// AdminPrefix is the external prefix; gateway_dev forwards it unchanged.
const AdminPrefix = "/api/admin/fleet"

// Route is one endpoint with the least staff role it admits.
type Route struct {
	Method  string
	Path    string
	MinRole auth.Role
	// Class is the route class gateway_dev gives it (02-ops-gates §9), recorded so the table states it.
	Class string
}

// Pattern is the ServeMux pattern.
func (r Route) Pattern() string { return r.Method + " " + r.Path }

// Routes is the service's whole route table.
//
// Reads are viewer. Every write is admin: adding a region and minting a token decide which hosts may
// join this control plane's link, and removing a region stops its gameplay.
func Routes() []Route {
	return []Route{
		{Method: http.MethodGet, Path: AdminPrefix, MinRole: auth.RoleViewer, Class: "admin.read"},
		{Method: http.MethodPost, Path: AdminPrefix + "/regions", MinRole: auth.RoleAdmin, Class: "admin.write"},
		{Method: http.MethodPost, Path: AdminPrefix + "/regions/{region}/tokens", MinRole: auth.RoleAdmin, Class: "admin.write"},
		{Method: http.MethodDelete, Path: AdminPrefix + "/regions/{region}", MinRole: auth.RoleAdmin, Class: "admin.write"},
		{Method: http.MethodPost, Path: AdminPrefix + "/regions/{region}/nodes/{node}/revoke", MinRole: auth.RoleAdmin, Class: "admin.write"},
	}
}

// Deps is what the handlers need.
type Deps struct {
	Store             store.Store
	CA                *pki.CA
	Jurisdiction      string
	JurisdictionLabel string
	LocalRegion       string
	LinkURL           string
	Version           string
	TokenTTL          time.Duration
	TokenMaxTTL       time.Duration
	Stale, Offline    time.Duration
	Now               func() time.Time
	Log               *slog.Logger
	// Federation is console federation (design/48); nil answers its routes 404 not_available.
	Federation *FederationDeps
}

// Handlers returns one handler per route pattern.
func Handlers(d Deps) map[string]http.Handler {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	r := Routes()
	out := map[string]http.Handler{
		r[0].Pattern(): http.HandlerFunc(d.view),
		r[1].Pattern(): http.HandlerFunc(d.createRegion),
		r[2].Pattern(): http.HandlerFunc(d.mintToken),
		r[3].Pattern(): http.HandlerFunc(d.removeRegion),
		r[4].Pattern(): http.HandlerFunc(d.revokeNode),
	}
	for p, h := range federationHandlers(d) {
		out[p] = h
	}
	return out
}

func (d Deps) view(w http.ResponseWriter, r *http.Request) {
	regions, err := d.Store.ListRegions(r.Context())
	if err != nil {
		d.internal(w, r, "list regions", err)
		return
	}
	nodes, err := d.Store.ListNodes(r.Context())
	if err != nil {
		d.internal(w, r, "list nodes", err)
		return
	}
	writeJSON(w, http.StatusOK, BuildView(regions, nodes, ViewOptions{
		Jurisdiction: d.Jurisdiction, JurisdictionLabel: d.JurisdictionLabel, LocalRegion: d.LocalRegion,
		Version: d.Version, LinkURL: d.LinkURL, CAPin: d.CA.Pin(),
		Stale: d.Stale, Offline: d.Offline, Now: d.Now(),
	}))
}

type regionBody struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type regionOut struct {
	ID        string     `json:"id"`
	Label     string     `json:"label"`
	CreatedAt time.Time  `json:"created_at"`
	RemovedAt *time.Time `json:"removed_at"`
}

func (d Deps) createRegion(w http.ResponseWriter, r *http.Request) {
	var body regionBody
	if !decode(w, r, &body) {
		return
	}
	if !pki.ValidID(body.ID) {
		WriteError(w, r, http.StatusBadRequest, "invalid_region", "a region id is 1-32 lowercase letters, digits and dashes, starting and ending with a letter or digit")
		return
	}
	if body.ID == d.LocalRegion {
		WriteError(w, r, http.StatusConflict, "region_exists", "that is the region this control plane's own stack serves")
		return
	}
	label := strings.TrimSpace(body.Label)
	if len(label) > 80 || strings.IndexFunc(label, func(c rune) bool { return !unicode.IsPrint(c) }) >= 0 {
		WriteError(w, r, http.StatusBadRequest, "invalid_label", "a label is at most 80 printable characters")
		return
	}
	reg := store.Region{ID: body.ID, Label: label, CreatedAt: d.Now(), CreatedBy: actor(r)}
	switch err := d.Store.CreateRegion(r.Context(), reg); {
	case errors.Is(err, store.ErrExists):
		WriteError(w, r, http.StatusConflict, "region_exists", "a region with this id exists or existed; ids are not reused")
		return
	case err != nil:
		d.internal(w, r, "create region", err)
		return
	}
	d.Log.LogAttrs(r.Context(), slog.LevelInfo, "region added", slog.String("region", reg.ID), slog.String("actor", reg.CreatedBy))
	writeJSON(w, http.StatusCreated, regionOut{ID: reg.ID, Label: reg.Label, CreatedAt: reg.CreatedAt})
}

type tokenBody struct {
	// TTL is a Go duration ("24h", "30m"); "" is the configured default.
	TTL string `json:"ttl"`
}

type tokenOut struct {
	Token        string    `json:"token"`
	TokenID      string    `json:"token_id"`
	Jurisdiction string    `json:"jurisdiction"`
	Region       string    `json:"region"`
	ExpiresAt    time.Time `json:"expires_at"`
	LinkURL      string    `json:"link_url"`
}

// mintToken makes a one-time enrolment token. The token is in this response and nowhere else: the
// store keeps only a hash of its secret, so a lost token is replaced by minting another.
func (d Deps) mintToken(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")
	var body tokenBody
	if r.ContentLength != 0 && !decode(w, r, &body) {
		return
	}
	ttl := d.TokenTTL
	if body.TTL != "" {
		v, err := time.ParseDuration(body.TTL)
		if err != nil || v < 5*time.Minute || v > d.TokenMaxTTL {
			WriteError(w, r, http.StatusBadRequest, "invalid_ttl", "ttl is a duration from 5m to "+d.TokenMaxTTL.String())
			return
		}
		ttl = v
	}
	tok, err := token.New(d.Jurisdiction, region, d.CA.Pin(), d.LinkURL)
	if err != nil {
		WriteError(w, r, http.StatusNotFound, "region_not_found", "no such region")
		return
	}
	now := d.Now()
	rec := store.Token{ID: tok.ID, Region: region, SecretHash: token.SecretHash(tok.Secret), CreatedAt: now, CreatedBy: actor(r), ExpiresAt: now.Add(ttl)}
	switch err := d.Store.CreateToken(r.Context(), rec); {
	case errors.Is(err, store.ErrNotFound):
		WriteError(w, r, http.StatusNotFound, "region_not_found", "no such region")
		return
	case errors.Is(err, store.ErrRemoved):
		WriteError(w, r, http.StatusConflict, "region_removed", "the region has been removed")
		return
	case err != nil:
		d.internal(w, r, "create token", err)
		return
	}
	d.Log.LogAttrs(r.Context(), slog.LevelInfo, "enrolment token minted",
		slog.String("region", region), slog.String("token_id", tok.ID), slog.Time("expires_at", rec.ExpiresAt), slog.String("actor", rec.CreatedBy))
	writeJSON(w, http.StatusCreated, tokenOut{
		Token: tok.Encode(), TokenID: tok.ID, Jurisdiction: d.Jurisdiction, Region: region, ExpiresAt: rec.ExpiresAt, LinkURL: d.LinkURL,
	})
}

func (d Deps) removeRegion(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")
	now := d.Now()
	switch err := d.Store.RemoveRegion(r.Context(), region, actor(r), now); {
	case errors.Is(err, store.ErrNotFound):
		WriteError(w, r, http.StatusNotFound, "region_not_found", "no such region")
		return
	case errors.Is(err, store.ErrRemoved):
		WriteError(w, r, http.StatusConflict, "region_removed", "the region has already been removed")
		return
	case err != nil:
		d.internal(w, r, "remove region", err)
		return
	}
	d.Log.LogAttrs(r.Context(), slog.LevelWarn, "region removed: its certificates are refused from now on",
		slog.String("region", region), slog.String("actor", actor(r)))
	reg, err := d.Store.GetRegion(r.Context(), region)
	if err != nil {
		d.internal(w, r, "read region", err)
		return
	}
	writeJSON(w, http.StatusOK, regionOut{ID: reg.ID, Label: reg.Label, CreatedAt: reg.CreatedAt, RemovedAt: reg.RemovedAt})
}

func (d Deps) revokeNode(w http.ResponseWriter, r *http.Request) {
	region, node := r.PathValue("region"), r.PathValue("node")
	n, err := d.Store.RevokeNode(r.Context(), region, node, d.Now())
	switch {
	case errors.Is(err, store.ErrNotFound):
		WriteError(w, r, http.StatusNotFound, "node_not_found", "no such node in that region")
		return
	case err != nil:
		d.internal(w, r, "revoke node", err)
		return
	}
	d.Log.LogAttrs(r.Context(), slog.LevelWarn, "node revoked", slog.String("region", region), slog.String("node", node),
		slog.Int("certificates", n), slog.String("actor", actor(r)))
	writeJSON(w, http.StatusOK, map[string]any{"region": region, "node": node, "revoked_certificates": n})
}

func actor(r *http.Request) string {
	if id := auth.IdentityFrom(r.Context()); id != nil {
		return id.ActorName()
	}
	return ""
}

func (d Deps) internal(w http.ResponseWriter, r *http.Request, what string, err error) {
	d.Log.LogAttrs(r.Context(), slog.LevelError, what+" failed", slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
	WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", "the body is not the expected JSON")
		return false
	}
	return true
}

// --- the COM-5 envelope and the small helpers every service carries ---

type requestIDKey struct{}

// WithRequestID returns a copy of ctx carrying id.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the ID stored by WithRequestID, or "".
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

// WriteError writes the COM-5 envelope.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	setCommon(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: errorDetail{Code: code, Message: message, RequestID: RequestID(r.Context())}})
}

// NotFound is the fallback for every path no route matches.
func NotFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "not_found", "no such route")
}

func setCommon(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	setCommon(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Healthz is liveness.
func Healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

// Readyz returns the readiness handler: 200 when check returns nil, otherwise 503 with the error text.
func Readyz(check func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if err := check(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(err.Error() + "\n"))
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	}
}
