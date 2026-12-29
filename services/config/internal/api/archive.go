// Archiving a namespace: POST /namespaces/{ns}/archive and /unarchive. There is no
// namespace delete; archiving hides one from the default list, stops writes to it and keeps
// it out of newly composed releases, while everything past releases reference stays.

package api

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/otomo-live/otomo/services/config/internal/store"
)

// archivePath and unarchivePath are registered in both the route table and
// Handlers.implemented; they are constants so the two cannot drift.
const (
	archivePath   = "/api/admin/config/namespaces/{ns}/archive"
	unarchivePath = "/api/admin/config/namespaces/{ns}/unarchive"
)

// maxArchiveReason bounds the optional reason, as a namespace description is bounded.
const maxArchiveReason = 500

// archiveRequest is the optional body of both routes.
type archiveRequest struct {
	Reason string `json:"reason"`
}

// includeArchived reads GET /namespaces' ?include_archived flag: "1" or "true".
func includeArchived(r *http.Request) bool {
	switch r.URL.Query().Get("include_archived") {
	case "1", "true":
		return true
	}
	return false
}

// writeArchived answers 409 namespace_archived when err says a write hit an archived
// namespace, and reports whether it was.
func writeArchived(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, store.ErrNamespaceArchived) {
		return false
	}
	WriteError(w, r, http.StatusConflict, "namespace_archived",
		"this namespace is archived; unarchive it to change it or release it")
	return true
}

func (h *Handlers) archiveNamespace(w http.ResponseWriter, r *http.Request) {
	h.setArchived(w, r, true)
}

func (h *Handlers) unarchiveNamespace(w http.ResponseWriter, r *http.Request) {
	h.setArchived(w, r, false)
}

// setArchived serves both routes. Both are idempotent and answer 200 with the namespace in
// the list's shape whether or not anything changed. The caller is admin (the route table).
func (h *Handlers) setArchived(w http.ResponseWriter, r *http.Request, archive bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxNamespaceBody)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			WriteError(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "request body is too large")
			return
		}
		WriteError(w, r, http.StatusBadRequest, "invalid_body", "could not read request body")
		return
	}

	// The body is optional: no body at all means no reason.
	var req archiveRequest
	if len(bytes.TrimSpace(raw)) > 0 {
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if !readStrictBody(w, r, &req, maxNamespaceBody) {
			return
		}
	}
	if utf8.RuneCountInString(req.Reason) > maxArchiveReason {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "reason must be at most 500 characters")
		return
	}

	if h.Store == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}

	op := h.Store.UnarchiveNamespace
	if archive {
		op = h.Store.ArchiveNamespace
	}
	ns, _, err := op(r.Context(), r.PathValue("ns"), req.Reason, actorFrom(r))
	if err != nil {
		if errors.Is(err, store.ErrNamespaceNotFound) {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such namespace")
			return
		}
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, namespaceItemFrom(ns))
}
