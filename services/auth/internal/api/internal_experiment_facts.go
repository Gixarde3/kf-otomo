// POST /internal/auth/experiment-facts/logins: successful sign-ins per player window, for
// Session's experiment metrics job (design/37 §11.2). Session asks with auth_session.key on
// Auth's internal listener; the answer is a count per window and nothing else, so no sign-in
// method, address or time leaves Auth.

package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// SignInCounter is the one store call the route makes. *store.DB satisfies it.
type SignInCounter interface {
	CountSignIns(ctx context.Context, windows []store.LoginWindow) ([]int64, error)
}

// MaxFactWindows is the most windows one request may ask about.
const MaxFactWindows = 2000

type factWindow struct {
	PlayerID string    `json:"player_id"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
}

// LoginFacts returns the POST /internal/auth/experiment-facts/logins handler. The service-key
// check is the caller's (servicekey.Keys.Require).
func LoginFacts(s SignInCounter, logger *slog.Logger) http.HandlerFunc {
	log := loggerOr(logger)
	return func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Windows []factWindow `json:"windows"`
		}
		if err := decodeBodyLimit(w, r, &body, 1<<20); err != nil {
			writeValidationFailed(w, r, "the body must be {\"windows\": [{player_id, from, to}]}")
			return
		}
		if len(body.Windows) > MaxFactWindows {
			writeValidationFailed(w, r, "at most 2000 windows per request")
			return
		}
		windows := make([]store.LoginWindow, len(body.Windows))
		for i, fw := range body.Windows {
			id, err := uuid.Parse(fw.PlayerID)
			if err != nil || !fw.To.After(fw.From) {
				writeValidationFailed(w, r, "every window needs a player_id UUID and a to after its from")
				return
			}
			windows[i] = store.LoginWindow{AccountID: id.String(), From: fw.From, To: fw.To}
		}
		counts, err := s.CountSignIns(r.Context(), windows)
		if err != nil {
			internalError(w, r, log, "count sign-ins for experiment metrics", err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"counts": counts})
	}
}
