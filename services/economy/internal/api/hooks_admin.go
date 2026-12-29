package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// Hooks and replay on the staff plane (design/44 §3, §5, §6).
//
//	GET  /api/admin/economy/hooks                  the bindings in force, with each one's kill switch
//	PUT  /api/admin/economy/hooks/{name}/switch    switch a hook off or back on, with a reason (live_ops)
//	GET  /api/admin/economy/hooks/runs             the audit: the newest runs, optionally of one hook
//	POST /api/admin/economy/replay                 a draft's effect on the recorded window, per record
//	POST /api/admin/economy/replay/summary         the same totals without per-record detail

// HookAdmin is the store's hook surface the staff routes use.
type HookAdmin interface {
	Runs(ctx context.Context, hook string, limit int) ([]hooks.Run, error)
	Switches(ctx context.Context) ([]store.HookSwitch, error)
	SetSwitch(ctx context.Context, hook string, disabled bool, reason, actor string) (store.HookSwitch, error)
}

// Replayer runs a replay.
type Replayer interface {
	Replay(ctx context.Context, req store.ReplayRequest) (store.ReplayResult, error)
}

type hookView struct {
	Name      string            `json:"name"`
	Point     hooks.Point       `json:"point"`
	URL       string            `json:"url"`
	TimeoutMS int64             `json:"timeout_ms"`
	OnError   string            `json:"on_error"`
	Match     []string          `json:"match"`
	Disabled  bool              `json:"disabled"`
	Switch    *store.HookSwitch `json:"switch,omitempty"`
}

// AdminHooks answers GET /api/admin/economy/hooks.
func AdminHooks(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.Hooks == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		switches, err := d.Hooks.Switches(r.Context())
		if err != nil {
			logFailure(d, r, "hook switch read failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		byName := map[string]store.HookSwitch{}
		for _, s := range switches {
			byName[s.Hook] = s
		}
		set := d.ruleSet()
		views := []hookView{}
		for _, b := range set.AllHooks() {
			v := hookView{Name: b.Name, Point: b.Point, URL: b.URL, TimeoutMS: b.Timeout.Milliseconds(),
				OnError: b.OnError, Match: b.Match}
			if v.Match == nil {
				v.Match = []string{}
			}
			if s, ok := byName[b.Name]; ok {
				s := s
				v.Switch, v.Disabled = &s, s.Disabled
				delete(byName, b.Name)
			}
			views = append(views, v)
		}
		// A switch for a hook the release no longer binds is still shown: switching a hook off and
		// then removing it from the rules leaves a row someone may wonder about.
		orphans := []store.HookSwitch{}
		for _, s := range switches {
			if _, left := byName[s.Hook]; left {
				orphans = append(orphans, s)
			}
		}
		writeJSON(w, map[string]any{"release": set.Release(), "hooks": views, "unbound_switches": orphans})
	}
}

type hookSwitchBody struct {
	Disabled *bool  `json:"disabled"`
	Reason   string `json:"reason"`
}

var hookNameInPath = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)

// AdminHookSwitch answers PUT /api/admin/economy/hooks/{name}/switch: the kill switch. It needs no
// release and takes effect on every copy of the service within seconds.
func AdminHookSwitch(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil || d.Hooks == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		name := r.PathValue("name")
		if !hookNameInPath.MatchString(name) {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "the hook name is not a hook name")
			return
		}
		var body hookSwitchBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid switch request: "+err.Error())
			return
		}
		if body.Disabled == nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "say disabled: true (switch off) or false (switch back on)")
			return
		}
		if body.Reason == "" || len(body.Reason) > 280 {
			WriteError(w, r, http.StatusBadRequest, "missing_reason", "a hook switch needs a reason of at most 280 characters: it is the record of why a studio's hook stopped being called")
			return
		}
		sw, err := d.Hooks.SetSwitch(r.Context(), name, *body.Disabled, body.Reason, id.Actor)
		if err != nil {
			logFailure(d, r, "hook switch write failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		if d.Logger != nil {
			d.Logger.LogAttrs(r.Context(), slog.LevelWarn, "hook switch changed",
				slog.String("hook", name), slog.Bool("disabled", sw.Disabled), slog.String("reason", sw.Reason),
				slog.String("actor", id.ActorName()), slog.String("request_id", RequestID(r.Context())))
		}
		bound := false
		for _, b := range d.ruleSet().AllHooks() {
			bound = bound || b.Name == name
		}
		writeJSON(w, map[string]any{"switch": sw, "bound": bound})
	}
}

// AdminHookRuns answers GET /api/admin/economy/hooks/runs?hook=&limit=.
func AdminHookRuns(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.Hooks == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		hook := r.URL.Query().Get("hook")
		if hook != "" && !hookNameInPath.MatchString(hook) {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "hook is not a hook name")
			return
		}
		limit := 100
		if s := r.URL.Query().Get("limit"); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 || n > 500 {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "limit must be 1-500")
				return
			}
			limit = n
		}
		runs, err := d.Hooks.Runs(r.Context(), hook, limit)
		if err != nil {
			logFailure(d, r, "hook run read failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		if runs == nil {
			runs = []hooks.Run{}
		}
		writeJSON(w, map[string]any{"runs": runs})
	}
}

// replayBody is store.ReplayRequest on the wire, with the window as text.
type replayBody struct {
	Draft    map[string]json.RawMessage `json:"draft"`
	Since    string                     `json:"since"`
	Limit    int                        `json:"limit"`
	PlayerID string                     `json:"player_id"`
}

// AdminReplay answers POST /api/admin/economy/replay (summary false) and /replay/summary (true).
// The summary leaves out the per-record changes, so its answer carries no player id: it is the
// form an agent's read-only tool is given (design/44 §5).
func AdminReplay(d Deps, summary bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.Replay == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		var body replayBody
		if err := decodeLarge(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid replay request: "+err.Error())
			return
		}
		req := store.ReplayRequest{Limit: body.Limit}
		if len(body.Draft) > 0 {
			req.Draft = body.Draft
		}
		if body.Since != "" {
			t, err := time.Parse(time.RFC3339, body.Since)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_body", "since must be an RFC 3339 time")
				return
			}
			req.Since = t
		}
		if body.PlayerID != "" {
			if summary {
				WriteError(w, r, http.StatusBadRequest, "invalid_body", "the summary replays every player; use /replay for one player")
				return
			}
			id, err := uuid.Parse(body.PlayerID)
			if err != nil {
				WriteError(w, r, http.StatusBadRequest, "invalid_body", "player_id must be a UUID")
				return
			}
			req.PlayerID = &id
		}
		res, err := d.Replay.Replay(r.Context(), req)
		if err != nil {
			if errors.Is(err, ledger.ErrInvalidRequest) {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
				return
			}
			logFailure(d, r, "replay failed", err)
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		if summary {
			res.Changes = nil
		}
		writeJSON(w, res)
	}
}

// maxReplayBodyBytes bounds a replay request, which carries whole draft documents.
const maxReplayBodyBytes = 4 << 20

// decodeLarge is decode with the replay's larger bound.
func decodeLarge(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, maxReplayBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("the body must carry exactly one JSON object")
	}
	return nil
}
