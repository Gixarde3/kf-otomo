// Package api is the AI egress service's HTTP surface: the route table, the wire formats and the
// handlers. Every 4xx and 5xx uses the COM-5 error envelope.
//
// Two groups call it. Staff reach /api/admin/ai/* through gateway_dev with admin-auth's token; chat
// reaches /internal/ai/* on the internal listener with its service key. Players never do: a player
// feature is called by the service that serves the player, so the deployment key never answers a
// client directly.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/ai_egress/internal/auth"
	"github.com/otomo-live/otomo/services/ai_egress/internal/drafts"
	"github.com/otomo-live/otomo/services/ai_egress/internal/egress"
	"github.com/otomo-live/otomo/services/ai_egress/internal/policy"
	"github.com/otomo-live/otomo/services/ai_egress/internal/provider"
	"github.com/otomo-live/otomo/services/ai_egress/internal/store"
	"github.com/otomo-live/otomo/services/ai_egress/internal/translate"
)

// Group names who may call a route.
type Group int

const (
	GroupStaff    Group = iota + 1 // admin-auth staff token, at MinRole
	GroupInternal                  // a service key, on the internal listener
)

// Route is one endpoint.
type Route struct {
	Method  string
	Path    string
	Group   Group
	MinRole auth.Role
	// Service is the service-key role an internal route admits.
	Service string
	// Class is the route class gateway_dev gives a staff route (02-ops-gates §9); "" for internal.
	Class string
}

// Pattern is the net/http.ServeMux pattern.
func (r Route) Pattern() string { return r.Method + " " + r.Path }

// The prefixes.
const (
	AdminPrefix    = "/api/admin/ai"
	InternalPrefix = "/internal/ai/v1"
)

// Routes is the route table.
func Routes() []Route {
	return []Route{
		{Method: http.MethodGet, Path: AdminPrefix + "/status", Group: GroupStaff, MinRole: auth.RoleViewer, Class: "admin.read"},
		{Method: http.MethodGet, Path: AdminPrefix + "/usage", Group: GroupStaff, MinRole: auth.RoleViewer, Class: "admin.read"},
		// A draft spends the team's money but changes nothing in the game; the role budget decides
		// how much each role may spend, so the route admits every role and the budget does the rest.
		{Method: http.MethodPost, Path: AdminPrefix + "/localization/drafts", Group: GroupStaff, MinRole: auth.RoleViewer, Class: "admin.write"},
		{Method: http.MethodPost, Path: AdminPrefix + "/kill", Group: GroupStaff, MinRole: auth.RoleAdmin, Class: "admin.write"},
		{Method: http.MethodPost, Path: AdminPrefix + "/resume", Group: GroupStaff, MinRole: auth.RoleAdmin, Class: "admin.write"},

		{Method: http.MethodPost, Path: InternalPrefix + "/translate", Group: GroupInternal, Service: "chat"},
	}
}

// Store is what the handlers read beyond the gateway.
type Store interface {
	Switch(ctx context.Context) (store.Switch, error)
	SetSwitch(ctx context.Context, killed bool, reason, by string) (store.Switch, error)
	SpentOn(ctx context.Context, day time.Time) ([]store.Spent, error)
	Recent(ctx context.Context, feature string, limit int) ([]store.Usage, error)
}

// Deps is what the handlers need.
type Deps struct {
	Gateway *egress.Gateway
	Store   Store
	Now     func() time.Time
}

// Handlers returns one handler per route pattern.
func Handlers(d Deps) map[string]http.Handler {
	if d.Now == nil {
		d.Now = time.Now
	}
	return map[string]http.Handler{
		"GET " + AdminPrefix + "/status":               http.HandlerFunc(d.status),
		"GET " + AdminPrefix + "/usage":                http.HandlerFunc(d.usage),
		"POST " + AdminPrefix + "/localization/drafts": http.HandlerFunc(d.draft),
		"POST " + AdminPrefix + "/kill":                http.HandlerFunc(d.kill),
		"POST " + AdminPrefix + "/resume":              http.HandlerFunc(d.resume),
		"POST " + InternalPrefix + "/translate":        http.HandlerFunc(d.translate),
	}
}

// --- the envelope ------------------------------------------------------------------------------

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

// WriteError writes the COM-5 envelope.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{
		"code": code, "message": message, "request_id": RequestID(r.Context()),
	}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// NotFound is the fallback for every path no route matches.
func NotFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "not_found", "no such route")
}

// Healthz is liveness.
func Healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}

// Readyz answers 200 when check passes, 503 otherwise.
func Readyz(check func(context.Context) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := check(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, err.Error()+"\n")
			return
		}
		_, _ = io.WriteString(w, "ready\n")
	})
}

// writeRefusal maps a gateway error onto a status.
func writeRefusal(w http.ResponseWriter, r *http.Request, err error) {
	var ref *egress.Refused
	if !errors.As(err, &ref) {
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	switch ref.Code {
	case egress.CodeBudget:
		WriteError(w, r, http.StatusTooManyRequests, ref.Code, ref.Message)
	case egress.CodeProvider:
		if ref.Retryable {
			secs := max(int(ref.RetryAfter.Seconds()), 1)
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			WriteError(w, r, http.StatusServiceUnavailable, ref.Code, "the provider is busy or failing")
			return
		}
		WriteError(w, r, http.StatusBadGateway, ref.Code, "the provider refused the request or answered unusably")
	default:
		WriteError(w, r, http.StatusForbidden, ref.Code, ref.Message)
	}
}

// decode reads a JSON body of at most limit bytes, refusing unknown fields.
func decode(w http.ResponseWriter, r *http.Request, limit int64, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not the documented JSON")
		return false
	}
	return true
}

// staffCaller is the team-key caller a staff identity is.
func staffCaller(id *auth.Identity) egress.Caller {
	role := "viewer"
	for _, r := range []auth.Role{auth.RoleAdmin, auth.RoleLiveOps} {
		if id.HasRoleAtLeast(r) {
			role = r.String()
			break
		}
	}
	return egress.Caller{Owner: policy.OwnerTeam, ID: id.Actor, Role: role}
}

// --- staff -------------------------------------------------------------------------------------

type featureStatus struct {
	Name        string        `json:"name"`
	Owner       policy.Owner  `json:"owner"`
	On          bool          `json:"on"`
	Model       string        `json:"model,omitempty"`
	Daily       policy.Budget `json:"daily"`
	SpentToday  store.Spent   `json:"spent_today"`
	ProviderSet bool          `json:"provider_configured"`
}

func (d Deps) status(w http.ResponseWriter, r *http.Request) {
	id := auth.IdentityFrom(r.Context())
	sw, err := d.Store.Switch(r.Context())
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	day := store.Day(d.Now())
	spent, err := d.Store.SpentOn(r.Context(), day)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	byKey := map[string]store.Spent{}
	for _, s := range spent {
		byKey[s.Scope+"/"+s.Key] = s
	}
	g := d.Gateway
	features := []featureStatus{}
	for _, name := range policy.FeatureNames() {
		f := g.Policy.Features[name]
		_, on := g.Policy.Feature(name)
		owner := policy.Features[name]
		features = append(features, featureStatus{
			Name: name, Owner: owner, On: on, Model: f.Model, Daily: f.Daily,
			SpentToday:  byKey["feature/"+name],
			ProviderSet: g.Clients[owner] != nil,
		})
	}
	me := staffCaller(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":        g.Enabled,
		"kill_switch":    sw,
		"day":            day.Format("2006-01-02"),
		"allowed_models": g.Policy.AllowedModels,
		"features":       features,
		"staff_daily":    g.Policy.StaffDaily,
		"you": map[string]any{
			"role": me.Role, "daily": g.Policy.StaffBudget(me.Role), "spent_today": byKey["staff/"+me.ID],
		},
	})
}

func (d Deps) usage(w http.ResponseWriter, r *http.Request) {
	feature := r.URL.Query().Get("feature")
	if feature != "" {
		if _, ok := policy.Features[feature]; !ok {
			WriteError(w, r, http.StatusBadRequest, "invalid_feature", "no such feature")
			return
		}
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 1000 {
			WriteError(w, r, http.StatusBadRequest, "invalid_limit", "limit is 1 to 1000")
			return
		}
		limit = n
	}
	rows, err := d.Store.Recent(r.Context(), feature, limit)
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"usage": rows})
}

func (d Deps) kill(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	if !decode(w, r, 4<<10, &body) {
		return
	}
	body.Reason = strings.TrimSpace(body.Reason)
	if body.Reason == "" || len(body.Reason) > 500 {
		WriteError(w, r, http.StatusBadRequest, "invalid_reason", "say why, in 1 to 500 characters")
		return
	}
	d.setSwitch(w, r, true, body.Reason)
}

func (d Deps) resume(w http.ResponseWriter, r *http.Request) {
	d.setSwitch(w, r, false, "")
}

func (d Deps) setSwitch(w http.ResponseWriter, r *http.Request, killed bool, reason string) {
	id := auth.IdentityFrom(r.Context())
	sw, err := d.Store.SetSwitch(r.Context(), killed, reason, id.ActorName())
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"kill_switch": sw})
}

func (d Deps) draft(w http.ResponseWriter, r *http.Request) {
	var req drafts.Request
	if !decode(w, r, 512<<10, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		WriteError(w, r, http.StatusUnprocessableEntity, "validation_failed", err.Error())
		return
	}
	caller := staffCaller(auth.IdentityFrom(r.Context()))
	resp, err := d.Gateway.Complete(r.Context(), policy.FeatureLocalizationDraft, caller, provider.Request{
		System: drafts.System(req), User: drafts.User(req), Schema: drafts.Schema(req),
	})
	if err != nil {
		writeRefusal(w, r, err)
		return
	}
	draft, err := drafts.Parse(resp.Text, req)
	if err != nil {
		WriteError(w, r, http.StatusBadGateway, egress.CodeProvider, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"draft":  draft,
		"usage":  map[string]any{"input_tokens": resp.Usage.InputTokens, "output_tokens": resp.Usage.OutputTokens, "estimated": resp.Usage.Estimated},
		"review": "This is a draft. Nothing is published until a person approves it as a config proposal.",
	})
}

// --- internal ----------------------------------------------------------------------------------

// TranslateRequest is chat's call.
type TranslateRequest struct {
	Languages       []string `json:"languages"`
	Instructions    string   `json:"instructions"`
	Author          string   `json:"author"`
	Text            string   `json:"text"`
	Context         []Line   `json:"context"`
	MaxOutputTokens int      `json:"max_output_tokens"`
}

// Line is one line of context.
type Line struct {
	Author string `json:"author"`
	Text   string `json:"text"`
}

func (d Deps) translate(w http.ResponseWriter, r *http.Request) {
	var body TranslateRequest
	if !decode(w, r, 256<<10, &body) {
		return
	}
	if len(body.Languages) == 0 || len(body.Languages) > 20 || body.Text == "" || len(body.Context) > 50 {
		WriteError(w, r, http.StatusUnprocessableEntity, "validation_failed", "1 to 20 languages, a text, and at most 50 lines of context")
		return
	}
	req := translate.Request{
		Languages: body.Languages, Instructions: body.Instructions, Author: body.Author, Text: body.Text,
		MaxOutputTokens: body.MaxOutputTokens,
	}
	for _, l := range body.Context {
		req.Context = append(req.Context, translate.Line{Author: l.Author, Text: l.Text})
	}
	texts, err := d.Gateway.Translate(r.Context(), egress.Caller{Owner: policy.OwnerDeployment, ID: "service:chat", Role: "chat"}, req)
	if err != nil {
		writeRefusal(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"translations": texts})
}
