package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/auth"
	"github.com/otomo-live/otomo/services/telemetry/internal/store"
)

// The staff surface. Everything it returns that came from a client is text, marked "text_encoding":
// "plain" on the object that carries it; a UI renders it as text, never as HTML or Markdown. Its query
// parameters are validated against fixed sets and bounds, and reach SQL only as bound parameters.

const (
	defaultLimit = 50
	maxLimit     = 200
	maxOffset    = 100000
	maxDays      = 365
	staffBodyMax = 4 << 10
)

var versionParam = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,31}$`)

func (d Deps) listCrashes(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.GroupFilter{Sort: "last_seen", Desc: true, Limit: defaultLimit}

	switch s := q.Get("status"); s {
	case "", "open", "resolved", "ignored", "regressed":
		f.Status = s
	default:
		WriteError(w, r, http.StatusBadRequest, "invalid_status", "status is open, resolved, ignored or regressed")
		return
	}
	if v := q.Get("version"); v != "" {
		if !versionParam.MatchString(v) {
			WriteError(w, r, http.StatusBadRequest, "invalid_version", "version is not a version string")
			return
		}
		f.Version = v
	}
	switch s := q.Get("sort"); s {
	case "":
	case "count", "last_seen", "first_seen":
		f.Sort = s
	default:
		WriteError(w, r, http.StatusBadRequest, "invalid_sort", "sort is count, last_seen or first_seen")
		return
	}
	switch o := q.Get("order"); o {
	case "":
	case "asc":
		f.Desc = false
	case "desc":
		f.Desc = true
	default:
		WriteError(w, r, http.StatusBadRequest, "invalid_order", "order is asc or desc")
		return
	}
	var ok bool
	if f.Limit, ok = intParam(q.Get("limit"), defaultLimit, 1, maxLimit); !ok {
		WriteError(w, r, http.StatusBadRequest, "invalid_limit", "limit is 1 to 200")
		return
	}
	if f.Offset, ok = intParam(q.Get("offset"), 0, 0, maxOffset); !ok {
		WriteError(w, r, http.StatusBadRequest, "invalid_offset", "offset is 0 to 100000")
		return
	}
	groups, total, err := d.Store.ListGroups(r.Context(), f)
	if err != nil {
		d.internal(w, r, "list crash groups", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"groups": groups, "total": total, "limit": f.Limit, "offset": f.Offset, "text_encoding": "plain",
	})
}

func (d Deps) getCrash(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	det, err := d.Store.GetGroup(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, http.StatusNotFound, "not_found", "no such crash group")
		return
	}
	if err != nil {
		d.internal(w, r, "get crash group", err)
		return
	}
	writeJSON(w, http.StatusOK, det)
}

// crashLog serves one event's log as a download. The bytes were scrubbed and control-neutralised on
// the way in; they are served as text/plain and an attachment, with nosniff, so a browser never renders
// them as a page.
func (d Deps) crashLog(w http.ResponseWriter, r *http.Request) {
	gid, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	eid, ok := pathUUID(w, r, "event_id")
	if !ok {
		return
	}
	stored, err := d.Store.LogOf(r.Context(), gid, eid)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !stored) {
		WriteError(w, r, http.StatusNotFound, "not_found", "no such log")
		return
	}
	if err != nil {
		d.internal(w, r, "look up crash log", err)
		return
	}
	f, info, err := d.Logs.Open(eid)
	if err != nil {
		WriteError(w, r, http.StatusNotFound, "not_found", "no such log")
		return
	}
	defer f.Close()
	setCommon(w)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="crash-`+eid.String()+`.log"`)
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	_, _ = io.Copy(w, f)
}

func (d Deps) overview(w http.ResponseWriter, r *http.Request) {
	days, ok := intParam(r.URL.Query().Get("days"), 30, 1, maxDays)
	if !ok {
		WriteError(w, r, http.StatusBadRequest, "invalid_days", "days is 1 to 365")
		return
	}
	rows, err := d.Store.SessionOverview(r.Context(), days)
	if err != nil {
		d.internal(w, r, "session overview", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": days, "rows": rows, "text_encoding": "plain"})
}

func (d Deps) eventsOverview(w http.ResponseWriter, r *http.Request) {
	days, ok := intParam(r.URL.Query().Get("days"), 30, 1, maxDays)
	if !ok {
		WriteError(w, r, http.StatusBadRequest, "invalid_days", "days is 1 to 365")
		return
	}
	rows, err := d.Store.EventOverview(r.Context(), days)
	if err != nil {
		d.internal(w, r, "event overview", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": days, "rows": rows, "text_encoding": "plain"})
}

func (d Deps) resolve(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	var in struct {
		FixedIn string `json:"fixed_in"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, staffBodyMax))
	if err != nil {
		WriteError(w, r, http.StatusRequestEntityTooLarge, "too_large", "the body is larger than the limit")
		return
	}
	if len(bytes.TrimSpace(body)) > 0 { // an empty body means "resolved as of the last version seen"
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields() // staff bodies are strict: a typo must not silently resolve differently
		if err := dec.Decode(&in); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body must be {\"fixed_in\": \"<version>\"} or empty")
			return
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body must be one JSON object")
			return
		}
	}
	if in.FixedIn != "" && !versionParam.MatchString(in.FixedIn) {
		WriteError(w, r, http.StatusBadRequest, "invalid_version", "fixed_in is not a version string")
		return
	}
	g, err := d.Store.Resolve(r.Context(), id, in.FixedIn, actor(r))
	d.finishTransition(w, r, g, err)
}

func (d Deps) ignore(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	g, err := d.Store.Ignore(r.Context(), id, actor(r))
	d.finishTransition(w, r, g, err)
}

func (d Deps) reopen(w http.ResponseWriter, r *http.Request) {
	id, ok := pathUUID(w, r, "id")
	if !ok {
		return
	}
	g, err := d.Store.Reopen(r.Context(), id, actor(r))
	d.finishTransition(w, r, g, err)
}

func (d Deps) finishTransition(w http.ResponseWriter, r *http.Request, g store.Group, err error) {
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, http.StatusNotFound, "not_found", "no such crash group")
		return
	}
	if err != nil {
		d.internal(w, r, "crash group transition", err)
		return
	}
	writeJSON(w, http.StatusOK, g)
}

func actor(r *http.Request) string {
	if id := auth.IdentityFrom(r.Context()); id != nil {
		if a := id.ActorName(); a != "" {
			return a
		}
	}
	return "unknown"
}

func (d Deps) internal(w http.ResponseWriter, r *http.Request, what string, err error) {
	d.Logger.ErrorContext(r.Context(), what+" failed", slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
	WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
}

func pathUUID(w http.ResponseWriter, r *http.Request, name string) (uuid.UUID, bool) {
	raw := r.PathValue(name)
	id, err := uuid.Parse(raw)
	if err != nil || len(raw) != 36 {
		WriteError(w, r, http.StatusBadRequest, "invalid_id", name+" must be a UUID")
		return uuid.UUID{}, false
	}
	return id, true
}

// intParam parses an optional integer query parameter in [lo, hi].
func intParam(raw string, def, lo, hi int) (int, bool) {
	if raw == "" {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < lo || n > hi {
		return def, false
	}
	return n, true
}
