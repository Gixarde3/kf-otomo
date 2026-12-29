// GET /internal/ops/snapshot (02-ops-gates §6, R4 to R8).

package api

import (
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

// SnapshotPath is the snapshot route on the internal listener.
const SnapshotPath = "/internal/ops/snapshot"

// Results of ops_snapshot_requests_total. 503 is added to the spec's list for the window
// before the first snapshot is built.
var snapshotResults = []string{"200", "304", "401", "403", "500", "503"}

// NewSnapshotRequests returns ops_snapshot_requests_total{result}, every series present
// from the first scrape.
func NewSnapshotRequests() *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ops_snapshot_requests_total",
		Help: "Snapshot requests, by result (200, 304, 401, 403, 500, 503).",
	}, []string{"result"})
	for _, r := range snapshotResults {
		c.WithLabelValues(r)
	}
	return c
}

// SnapshotDeps is everything the snapshot handler needs.
type SnapshotDeps struct {
	Keys     *servicekey.Keys
	Current  func() (snapshot.Built, bool)
	Now      func() time.Time // nil means time.Now
	Requests *prometheus.CounterVec
	Logger   *slog.Logger
	// Enforcers, when set, records which revision each polling enforcer holds, for the
	// status route's applied flag. Nil records nothing.
	Enforcers *enforcers.Tracker
}

// Snapshot returns the handler.
//
// The ETag is the revision, strong (R7): an equal revision is byte-identical policy, and
// only server_time differs between two 200s for it. A matching If-None-Match is a 304
// with no body. Both carry Cache-Control: no-cache, as Patch's manifest does, so nothing
// between here and an enforcer serves a copy without asking.
func Snapshot(deps SnapshotDeps) http.HandlerFunc {
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	log := deps.Logger
	if log == nil {
		log = slog.Default()
	}
	count := func(result int) {
		if deps.Requests != nil {
			deps.Requests.WithLabelValues(strconv.Itoa(result)).Inc()
		}
	}

	return func(w http.ResponseWriter, r *http.Request) {
		role, status := deps.Keys.Authorize(r.Header.Get("Authorization"), servicekey.SnapshotReaders()...)
		switch status {
		case http.StatusUnauthorized:
			count(status)
			WriteError(w, r, status, "unauthorized", "a service key is required")
			return
		case http.StatusForbidden:
			count(status)
			WriteError(w, r, status, "forbidden", "this key is not valid for the snapshot")
			return
		}

		// Only an authenticated enforcer is recorded, and before the build check: an
		// enforcer polling a cold ops is still one the console should see.
		deps.Enforcers.Observe(role, r.Header.Get(enforcers.HeaderInstance), r.Header.Get("If-None-Match"), now())

		built, ok := deps.Current()
		if !ok {
			count(http.StatusServiceUnavailable)
			WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "the snapshot has not been built yet")
			return
		}

		etag := `"` + strconv.FormatInt(built.Snapshot.Revision, 10) + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			count(http.StatusNotModified)
			w.WriteHeader(http.StatusNotModified)
			return
		}

		body, err := snapshot.Marshal(built.Snapshot, now())
		if err != nil {
			count(http.StatusInternalServerError)
			log.LogAttrs(r.Context(), slog.LevelError, "internal error",
				slog.String("operation", "marshal snapshot"), slog.Any("error", err),
				slog.String("request_id", RequestID(r.Context())))
			w.Header().Del("ETag")
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		count(http.StatusOK)
	}
}

// etagMatches applies If-None-Match's weak comparison (RFC 9110 §13.1.2): "*" matches,
// and a W/ prefix on either side is ignored.
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if candidate == "*" || candidate == etag {
			return true
		}
	}
	return false
}
