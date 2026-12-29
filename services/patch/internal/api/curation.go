package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/otomo-live/otomo/services/patch/internal/auth"
	"github.com/otomo-live/otomo/services/patch/internal/curation"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
)

// Curation is what the staff routes need from the curation engine. *curation.Service is the
// implementation; the interface keeps the handlers testable without a database.
type Curation interface {
	Status(ctx context.Context) (curation.Status, error)
	Preview(ctx context.Context, rule []byte) ([]curation.Row, error)
	Recent(ctx context.Context, tag string, limit int) ([]curation.Row, error)
	Keys(ctx context.Context, last int) (curation.Keys, error)
}

// maxRuleBody bounds a posted rule. A rule is at most 16 filters of short values, so this is
// generous; it exists so the body is a bounded read rather than whatever a client sends.
const maxRuleBody = 64 << 10

// Staff wraps a handler in the staff-plane check: a valid admin-auth token (401 otherwise)
// carrying at least min (403 `insufficient_role` otherwise).
//
// Gateway has already verified the same token. This is the in-service second check
// (00-common-stack.md §1a): a private network is not authorization, so the routes that read
// every recording's tags and metadata do not rely on being reached only through the edge.
func Staff(verifier *auth.Verifier, min auth.Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if verifier == nil {
			// Not "no authentication required": a server without a verifier refuses.
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		claims, reason := verifier.Verify(r.Context(), auth.BearerToken(r))
		if reason != "" {
			WriteError(w, r, http.StatusUnauthorized, reason, auth.MessageFor(reason))
			return
		}
		if !claims.HasRoleAtLeast(min) {
			WriteError(w, r, http.StatusForbidden, auth.ReasonInsufficientRole, auth.MessageFor(auth.ReasonInsufficientRole))
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithClaims(r.Context(), claims)))
	})
}

// CurationStatus serves GET /api/admin/patch/curation: every rule of the live document with
// its state, last computation, size, next refresh and any load error.
func CurationStatus(c Curation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st, err := c.Status(r.Context())
		if err != nil {
			internalError(w, r)
			return
		}
		writeJSON(w, http.StatusOK, st)
	}
}

// CurationPreview serves POST /api/admin/patch/curation/preview: the body is one rule, and
// the answer is what it selects right now, in order. Nothing is stored. A rule that fails
// validation is a 400 listing every field error.
func CurationPreview(c Curation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRuleBody))
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				WriteError(w, r, http.StatusRequestEntityTooLarge, "validation_failed", "the rule is larger than 64 KiB")
				return
			}
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "the request body could not be read")
			return
		}
		rows, err := c.Preview(r.Context(), body)
		if err != nil {
			var invalid *curation.ErrInvalidRule
			if errors.As(err, &invalid) {
				writeFieldErrors(w, r, invalid.Errors)
				return
			}
			var pg *pgconn.PgError
			if errors.As(err, &pg) && pg.Code == "57014" {
				WriteError(w, r, http.StatusUnprocessableEntity, "rule_too_expensive",
					"the rule took too long to evaluate: narrow the window or add a tag filter")
				return
			}
			internalError(w, r)
			return
		}
		writeJSON(w, http.StatusOK, previewBody{Recordings: rows, Count: len(rows)})
	}
}

// RecordingsBrowse serves GET /api/admin/patch/recordings?tag=&limit=: the newest recordings
// with their tags and a meta excerpt.
func RecordingsBrowse(c Curation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		tag := q.Get("tag")
		if tag != "" && !recording.ValidateTag(tag) {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", recording.ErrInvalidTags.Error())
			return
		}
		limit, ok := intParam(w, r, "limit", curation.DefaultBrowseLimit)
		if !ok {
			return
		}
		if limit < 1 || limit > curation.MaxBrowseLimit {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "limit must be between 1 and 200")
			return
		}
		rows, err := c.Recent(r.Context(), tag, limit)
		if err != nil {
			internalError(w, r)
			return
		}
		writeJSON(w, http.StatusOK, previewBody{Recordings: rows, Count: len(rows)})
	}
}

// RecordingsKeys serves GET /api/admin/patch/recordings/keys?last=: the tag prefixes, tags
// and top-level meta keys seen in the newest `last` recordings.
func RecordingsKeys(c Curation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		last, ok := intParam(w, r, "last", curation.DefaultKeySample)
		if !ok {
			return
		}
		if last < 1 || last > curation.MaxKeySample {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", "last must be between 1 and 2000")
			return
		}
		keys, err := c.Keys(r.Context(), last)
		if err != nil {
			internalError(w, r)
			return
		}
		writeJSON(w, http.StatusOK, keys)
	}
}

type previewBody struct {
	Recordings []curation.Row `json:"recordings"`
	Count      int            `json:"count"`
}

func intParam(w http.ResponseWriter, r *http.Request, name string, def int) (int, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", name+" must be a whole number")
		return 0, false
	}
	return n, true
}

func internalError(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusInternalServerError, "internal_error", "the recording index could not be read")
}

// writeFieldErrors answers 400 validation_failed with the COM-5 envelope plus `details.fields`
// naming every faulty field, so an editor can mark each one.
func writeFieldErrors(w http.ResponseWriter, r *http.Request, errs []curation.FieldError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code":       "validation_failed",
		"message":    "the rule is not valid",
		"request_id": RequestID(r.Context()),
		"details":    map[string]any{"fields": errs},
	}})
}
