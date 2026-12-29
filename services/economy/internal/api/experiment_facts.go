package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// POST /internal/economy/experiment-facts: for each player window Session's experiment metrics
// job asks about (design/37 §11.2), the money the player paid into the economy and the matches
// the platform recorded them finishing. Session's key alone may call it; it reads, and only sums
// and counts leave the service.

// ExperimentFacts is the store read behind the route. *store.DB implements it.
type ExperimentFacts interface {
	ExperimentFacts(ctx context.Context, windows []store.FactWindow) ([]store.ExperimentFact, error)
}

// maxFactWindows is the most windows one request may ask about, and maxFactBody the largest body.
const (
	maxFactWindows = 2000
	maxFactBody    = 1 << 20
)

// ReadExperimentFacts answers POST /internal/economy/experiment-facts.
func ReadExperimentFacts(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.ExperimentFacts == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		var body struct {
			Windows []struct {
				PlayerID string    `json:"player_id"`
				From     time.Time `json:"from"`
				To       time.Time `json:"to"`
			} `json:"windows"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxFactBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body must be {\"windows\": [{player_id, from, to}]}")
			return
		}
		if len(body.Windows) > maxFactWindows {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "at most 2000 windows per request")
			return
		}
		windows := make([]store.FactWindow, len(body.Windows))
		for i, fw := range body.Windows {
			id, err := uuid.Parse(fw.PlayerID)
			if err != nil || !fw.To.After(fw.From) {
				WriteError(w, r, http.StatusBadRequest, "invalid_body", "every window needs a player_id UUID and a to after its from")
				return
			}
			windows[i] = store.FactWindow{PlayerID: id, From: fw.From, To: fw.To}
		}
		facts, err := d.ExperimentFacts.ExperimentFacts(r.Context(), windows)
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, map[string]any{"facts": facts})
	}
}
