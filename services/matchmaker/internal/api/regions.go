package api

import (
	"context"
	"fmt"
	"net/http"

	"github.com/otomo-live/otomo/services/matchmaker/internal/player"
	"github.com/otomo-live/otomo/services/matchmaker/internal/regions"
	"github.com/otomo-live/otomo/services/matchmaker/internal/session"
)

// Region-aware matchmaking's player surface (design/43 §2): where to send latency probes,
// and where to report what they measured. Both are under the gateway's /api/player/match/
// subtree, so they share its player issuer and the matchmaker rate-limit bucket.

// PlayerRegionsPath answers the probe targets: GET, any player.
const PlayerRegionsPath = PlayerMatchPath + "/regions"

// PlayerLatenciesPath takes the caller's measured latencies: PUT, any player. A party's
// members report here; the leader may also send them with the enqueue itself.
const PlayerLatenciesPath = PlayerMatchPath + "/latencies"

// latencyMaxAgeSeconds is how long a client should keep a measurement before probing again.
const latencyMaxAgeSeconds = 300

// maxReportedRegions bounds a latency report.
const maxReportedRegions = 32

// maxLatencyMs is the largest figure accepted; anything slower is not a region to play in.
const maxLatencyMs = 10_000

// RegionCatalog is the region view the player routes need. *regions.Catalog implements it.
type RegionCatalog interface {
	Fleet() bool
	Local() string
	Known(region string) bool
	Targets() []regions.RegionTargets
}

// LatencyStore keeps each player's last report. *store.Latencies implements it.
type LatencyStore interface {
	Put(ctx context.Context, playerID string, ms map[string]int) error
	Get(ctx context.Context, playerIDs []string) ([]map[string]int, error)
}

// regionsView is GET /api/player/match/regions.
type regionsView struct {
	// DefaultRegion is where a player without measurements plays.
	DefaultRegion string `json:"default_region"`
	// Regions are the regions a match can be placed in now, each with up to three proxies to
	// probe (OTL1, docs/reference/protocol/latency-probes.md). A single-region deployment
	// lists one region, and a client need not probe at all.
	Regions []regions.RegionTargets `json:"regions"`
	// MaxAgeSeconds is how long a client should reuse a measurement before probing again.
	MaxAgeSeconds int `json:"max_age_seconds"`
}

// latenciesBody is PUT /api/player/match/latencies, and the latencies field of an enqueue.
type latenciesBody struct {
	Latencies map[string]int `json:"latencies"`
}

// validLatencies refuses a report no client could have measured: too many regions, a name
// that is not a region id, or a figure outside 0 to 10 s.
func validLatencies(ms map[string]int) error {
	if len(ms) > maxReportedRegions {
		return fmt.Errorf("latencies: at most %d regions", maxReportedRegions)
	}
	for region, v := range ms {
		if !regionID(region) {
			return fmt.Errorf("latencies: %q is not a region id", region)
		}
		if v < 0 || v > maxLatencyMs {
			return fmt.Errorf("latencies: %s must be 0 to %d ms", region, maxLatencyMs)
		}
	}
	return nil
}

func regionID(s string) bool {
	if s == "" || len(s) > 63 {
		return false
	}
	for i, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' && i > 0) {
			return false
		}
	}
	return true
}

// known keeps the figures of regions this deployment places in; the rest are noise.
func known(c RegionCatalog, ms map[string]int) map[string]int {
	out := map[string]int{}
	for r, v := range ms {
		if c.Known(r) {
			out[r] = v
		}
	}
	return out
}

// MatchRegions answers GET /api/player/match/regions.
func MatchRegions(d PlayerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.Regions == nil {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "the region catalogue is not wired")
			return
		}
		w.Header().Set("Cache-Control", "private, max-age=30")
		writeJSONStatus(w, http.StatusOK, regionsView{
			DefaultRegion: d.Regions.Local(), Regions: d.Regions.Targets(), MaxAgeSeconds: latencyMaxAgeSeconds,
		})
	}
}

// ReportLatencies answers PUT /api/player/match/latencies: the caller's own figures, kept
// for ten minutes and read when their party queues. A deployment of one region accepts and
// keeps nothing: there is no choice for them to inform.
func ReportLatencies(d PlayerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body latenciesBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", err.Error())
			return
		}
		if err := validLatencies(body.Latencies); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if d.Regions != nil && d.Regions.Fleet() && d.Latencies != nil {
			id := player.IdentityFrom(r.Context())
			if err := d.Latencies.Put(r.Context(), id.Subject, known(d.Regions, body.Latencies)); err != nil {
				WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "the latencies could not be kept; try again")
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// partyLatency is the party's worst-member latency per region for an enqueue (design/43 §3):
// the leader's figures from the request (kept like any report), every member's last report,
// folded with regions.Worst. nil when the deployment is not region-aware, or any member has
// no figures: the party then plays in the default region.
func partyLatency(ctx context.Context, d PlayerDeps, roster session.Roster, leader string, sent map[string]int) (map[string]int, error) {
	if d.Regions == nil || !d.Regions.Fleet() || d.Latencies == nil {
		return nil, nil
	}
	if len(sent) > 0 {
		if err := d.Latencies.Put(ctx, leader, known(d.Regions, sent)); err != nil {
			return nil, err
		}
	}
	members, err := d.Latencies.Get(ctx, roster.Players)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, nil
	}
	return regions.Worst(members), nil
}
