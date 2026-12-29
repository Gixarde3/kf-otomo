// Experiment routes (design/37 §10, §11).
//
// The player plane serves a player their own variants and records that they saw one. The
// player is always the token's subject: no route names a player, and the variant is computed
// here from the published definition, never taken from the client, so an exposure cannot claim
// a variant the player is not in.
//
// The staff plane reads the definitions in force and the results the metrics job has computed.

package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/experiment"
	"github.com/otomo-live/otomo/services/session/internal/experiments"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// ExperimentStore is the part of the store the experiment routes use. *store.DB implements it.
type ExperimentStore interface {
	RecordExposure(ctx context.Context, e store.Exposure) (bool, error)
	ExperimentDays(ctx context.Context, experiment string) (store.ExperimentHistory, error)
	EnrolledVariants(ctx context.Context, playerID uuid.UUID) (map[string]string, error)
}

// The request headers a client sends with its platform and build, which an eligibility
// expression can read as player.platform and player.client_version.
const (
	platformHeader      = "X-Otomo-Platform"
	clientVersionHeader = "X-Otomo-Client-Version"
)

// assignmentsFor is the caller's assignments at now (experiments.Snapshot.AssignmentsFor). r is
// the player's own request, whose headers name their platform and build; nil (the economy's
// internal read) serves a conditional experiment only to players already enrolled in it.
func (h *Handlers) assignmentsFor(ctx context.Context, r *http.Request, snap *experiments.Snapshot, player uuid.UUID, now time.Time) ([]experiment.Assignment, error) {
	conditional := false
	for _, d := range snap.Doc.Experiments {
		if d.Conditional() && d.Serving(now) {
			conditional = true
			break
		}
	}
	var enrolled map[string]string
	if conditional && h.ExperimentData != nil {
		var err error
		if enrolled, err = h.ExperimentData.EnrolledVariants(ctx, player); err != nil {
			return nil, err
		}
	}
	var facts experiments.Facts
	if conditional && r != nil && h.Profiles != nil {
		facts = func(ctx context.Context) (experiment.Player, error) {
			p, err := h.Profiles.GetProfile(ctx, player)
			if err != nil {
				return experiment.Player{}, err
			}
			return experiments.PlayerFacts(player.String(), p.CreatedAt, p.Ext,
				r.Header.Get(platformHeader), r.Header.Get(clientVersionHeader), h.ExperimentChannel, now), nil
		}
	}
	return snap.AssignmentsFor(ctx, player.String(), now, enrolled, facts, h.Log), nil
}

// experimentNow is the clock the experiment routes read; a test replaces it.
var experimentNow = time.Now

// assignmentsView is the body of GET /experiments.
type assignmentsView struct {
	// ReleaseID is the release the definitions came with. The client's release is the head
	// (the release check), so this is the release whose variant values it holds.
	ReleaseID   int64                   `json:"release_id"`
	Experiments []experiment.Assignment `json:"experiments"`
}

func (h *Handlers) experimentSnapshot() *experiments.Snapshot {
	if h.Experiments == nil {
		return experiments.Static{}.Current()
	}
	return h.Experiments.Current()
}

// getAssignments serves GET /experiments: every experiment the caller is enrolled in now and
// their variant in it. An experiment the player is not in is absent; the game shows its
// default behaviour for it.
func (h *Handlers) getAssignments(w http.ResponseWriter, r *http.Request) {
	snap := h.experimentSnapshot()
	player := auth.IdentityFrom(r.Context()).PlayerUUID()
	as, err := h.assignmentsFor(r.Context(), r, snap, player, experimentNow())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if as == nil {
		as = []experiment.Assignment{}
	}
	writeJSON(w, http.StatusOK, assignmentsView{ReleaseID: snap.ReleaseID, Experiments: as})
}

// exposureView is the body of POST /experiments/{experiment}/exposure.
type exposureView struct {
	Experiment string `json:"experiment"`
	Variant    string `json:"variant"`
	// Recorded is false when the player's exposure to this experiment was already recorded
	// today: the call is idempotent per player, experiment and UTC day.
	Recorded bool `json:"recorded"`
}

// recordExposure serves POST /experiments/{experiment}/exposure: the game calls it when the
// player actually sees what their variant changes. The variant is the one Session computes; a
// player not enrolled in a serving experiment gets 404 not_enrolled, and nothing is written.
func (h *Handlers) recordExposure(w http.ResponseWriter, r *http.Request) {
	if h.ExperimentData == nil {
		h.internalError(w, r, errors.New("no experiment store configured"))
		return
	}
	id := r.PathValue("experiment")
	snap := h.experimentSnapshot()
	now := experimentNow()
	player := auth.IdentityFrom(r.Context()).PlayerUUID()
	as, err := h.assignmentsFor(r.Context(), r, snap, player, now)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	variant := ""
	for _, a := range as {
		if a.Experiment == id {
			variant = a.Variant
		}
	}
	if variant == "" {
		WriteError(w, r, http.StatusNotFound, "not_enrolled",
			"the player is not enrolled in that experiment now")
		return
	}
	recorded, err := h.ExperimentData.RecordExposure(r.Context(), store.Exposure{
		Experiment: id, PlayerID: player, Variant: variant, ReleaseID: snap.ReleaseID, At: now,
	})
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, exposureView{Experiment: id, Variant: variant, Recorded: recorded})
}

// experimentSummary is one definition as the staff list shows it.
type experimentSummary struct {
	ID            string               `json:"id"`
	Description   string               `json:"description"`
	Status        string               `json:"status"`
	StartsAt      time.Time            `json:"starts_at"`
	EndsAt        time.Time            `json:"ends_at"`
	PrimaryMetric string               `json:"primary_metric"`
	Metrics       []string             `json:"metrics"`
	Variants      []experiment.Variant `json:"variants"`
	Targets       []string             `json:"targets"`
}

// listExperiments serves the staff GET /experiments: the definitions in force.
func (h *Handlers) listExperiments(w http.ResponseWriter, r *http.Request) {
	snap := h.experimentSnapshot()
	now := experimentNow()
	out := make([]experimentSummary, 0, len(snap.Doc.Experiments))
	for _, d := range snap.Doc.Experiments {
		s := experimentSummary{
			ID: d.ID, Description: d.Description, StartsAt: d.StartsAt, EndsAt: d.EndsAt,
			Metrics: d.Metrics, Variants: d.Variants, Targets: d.Targets,
			Status: experiments.ComputeResults(d, store.ExperimentHistory{}, now).Status,
		}
		if len(d.Metrics) > 0 {
			s.PrimaryMetric = d.Metrics[0]
		}
		if s.Targets == nil {
			s.Targets = []string{}
		}
		out = append(out, s)
	}
	writeJSON(w, http.StatusOK, map[string]any{"release_id": snap.ReleaseID, "experiments": out})
}

// experimentResults serves the staff GET /experiments/{id}/results: the statistics of
// design/37 §6 over the aggregates the metrics job stored. 404 for an id the definitions in
// force do not hold.
func (h *Handlers) experimentResults(w http.ResponseWriter, r *http.Request) {
	if h.ExperimentData == nil {
		h.internalError(w, r, errors.New("no experiment store configured"))
		return
	}
	d, ok := h.experimentSnapshot().Doc.Find(r.PathValue("id"))
	if !ok {
		WriteError(w, r, http.StatusNotFound, "not_found", "no experiment with that id is published")
		return
	}
	hist, err := h.ExperimentData.ExperimentDays(r.Context(), d.ID)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, experiments.ComputeResults(d, hist, experimentNow()))
}

// PlayerExperimentsPattern is the economy's read of one player's assignments on the internal
// listener (design/37 §10.3): it resolves a price or a reward of a conditional experiment from
// it. A conditional experiment answers only for a player already enrolled in it, because the
// economy has no request headers to evaluate an expression with and must agree with what the
// player was shown.
const PlayerExperimentsPattern = "GET /internal/session/players/{player_id}/experiments"

// PlayerExperiments serves PlayerExperimentsPattern.
func (h *Handlers) PlayerExperiments(w http.ResponseWriter, r *http.Request) {
	player, err := uuid.Parse(r.PathValue("player_id"))
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_player_id", "player_id must be a UUID")
		return
	}
	snap := h.experimentSnapshot()
	as, err := h.assignmentsFor(r.Context(), nil, snap, player, experimentNow())
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	if as == nil {
		as = []experiment.Assignment{}
	}
	writeJSON(w, http.StatusOK, assignmentsView{ReleaseID: snap.ReleaseID, Experiments: as})
}
