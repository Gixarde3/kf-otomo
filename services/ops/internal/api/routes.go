package api

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

// Route is one route on ops's internal listener: what it serves, the keys it admits and
// its handler. The handler checks the key itself; Roles states the same set so the
// guard test and openapi/admin-ops.yaml can be held to it.
type Route struct {
	Method  string
	Path    string
	Roles   []servicekey.Role
	Handler http.Handler
}

// Pattern is the ServeMux pattern.
func (r Route) Pattern() string { return r.Method + " " + r.Path }

// Deps is every route's dependencies.
type Deps struct {
	Snapshot    SnapshotDeps
	Maintenance MaintenanceDeps
	UpdateGate  UpdateGateDeps
	Read        ReadDeps
	// Writes counts the admin writes by result (§18). Nil counts nothing.
	Writes *AdminWrites
}

// Routes is ops's internal listener (02-ops-gates §13): the snapshot behind the
// enforcers' keys, and the admin API behind the staff role keys gateway_dev presents.
// The public listener serves nothing in M2 (R3).
func Routes(d Deps) []Route {
	read, write := servicekey.MaintenanceReadRoles, servicekey.MaintenanceWriteRoles
	return []Route{
		{"GET", SnapshotPath, servicekey.SnapshotReaders(), Snapshot(d.Snapshot)},
		{"GET", MaintenancePath, read, MaintenanceGet(d.Maintenance)},
		{"PUT", MaintenancePath, write, d.Writes.count(MaintenancePut(d.Maintenance))},
		{"POST", PreviewPath, read, MaintenancePreview(d.Maintenance)},
		{"GET", StatusPath, read, Status(d.Read)},
		{"GET", UpdatePath, read, Update(d.Read)},
		{"GET", UpdateChannelPath, read, UpdateChannel(d.Read)},
		{"GET", ClassesPath, read, Classes(d.Read)},
		{"GET", AuditPath, read, Audit(d.Read)},
		{"GET", AuditFeedPath, read, AuditFeed(d.Read)},
		{"GET", UpdateGatePath, servicekey.UpdateGateReadRoles, UpdateGateGet(d.UpdateGate)},
		{"PUT", UpdateGatePath, servicekey.UpdateGateWriteRoles, d.Writes.count(UpdateGatePut(d.UpdateGate))},
	}
}

// Mux registers routes, and the COM-5 404 for every other path.
func Mux(routes []Route) *http.ServeMux {
	mux := http.NewServeMux()
	for _, rt := range routes {
		mux.Handle(rt.Pattern(), rt.Handler)
	}
	mux.HandleFunc("/", NotFound)
	return mux
}

// AdminWrites is ops_admin_writes_total{result} (§18): every maintenance and update gate
// write, by outcome. A 5xx is the service's failure, not an operator's, and is counted by
// ops_http_requests_total instead.
type AdminWrites struct{ total *prometheus.CounterVec }

// NewAdminWrites builds the counter with every result at zero, so a rate over it exists
// before the first write.
func NewAdminWrites() *AdminWrites {
	w := &AdminWrites{total: prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "ops_admin_writes_total",
		Help: "Maintenance and update gate writes by result: ok, stale, invalid or forbidden.",
	}, []string{"result"})}
	for _, result := range []string{"ok", "stale", "invalid", "forbidden"} {
		w.total.WithLabelValues(result)
	}
	return w
}

// Collector is the counter, for the server's registry.
func (w *AdminWrites) Collector() prometheus.Collector { return w.total }

// writeResult maps a write's status to its result label, "" for one not counted.
func writeResult(status int) string {
	switch {
	case status < 300:
		return "ok"
	case status == http.StatusConflict:
		return "stale"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return "forbidden"
	case status < 500:
		return "invalid"
	}
	return ""
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (w *AdminWrites) count(next http.Handler) http.Handler {
	if w == nil {
		return next
	}
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: rw}
		next.ServeHTTP(rec, r)
		if result := writeResult(rec.status); result != "" {
			w.total.WithLabelValues(result).Inc()
		}
	})
}

// MaintenanceGauges are ops_maintenance_mode{mode} and ops_maintenance_window_active
// (§18), read at scrape time from the served snapshot and the clock, so a window that
// opens on schedule shows without a write. The mode is the effective one: a hard window
// scheduled for tomorrow is not a hard close now, and MaintenanceActive must not fire on
// it. Before the first build every series is 0.
func MaintenanceGauges(current func() (snapshot.Built, bool), now func() time.Time) []prometheus.Collector {
	if now == nil {
		now = time.Now
	}
	effective := func() string {
		built, ok := current()
		if !ok {
			return ""
		}
		policy, err := Policy(built)
		if err != nil {
			return ""
		}
		return gatepolicy.EffectiveMode(policy.Maintenance, now())
	}
	out := []prometheus.Collector{prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "ops_maintenance_window_active",
		Help: "1 while the effective maintenance mode is warning or hard, else 0.",
	}, func() float64 {
		if m := effective(); m == gatepolicy.ModeWarning || m == gatepolicy.ModeHard {
			return 1
		}
		return 0
	})}
	for _, mode := range []string{gatepolicy.ModeOff, gatepolicy.ModeWarning, gatepolicy.ModeHard} {
		out = append(out, prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name:        "ops_maintenance_mode",
			Help:        "1 for the effective maintenance mode, 0 for the others.",
			ConstLabels: prometheus.Labels{"mode": mode},
		}, func() float64 {
			if effective() == mode {
				return 1
			}
			return 0
		}))
	}
	return out
}
