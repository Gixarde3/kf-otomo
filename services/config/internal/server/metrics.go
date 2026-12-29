package server

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/otomo-live/otomo/services/config/internal/api"
)

// metrics holds the service's Prometheus instruments and the registry they are
// registered on.
//
// Labels follow COM-10: route is the mux pattern with the method stripped, method and
// status are their own labels, and nothing here carries a namespace name, a staff
// identifier or a raw URL. `reason` on the rejection counter is the one label outside
// that document's list, and it is there because 05-gateway-techspec.md §8 defines the
// same series for Gateway: an operator comparing the two services' rejection counts
// should be reading the same vocabulary on both.
type metrics struct {
	registry        *prometheus.Registry
	requests        *prometheus.CounterVec
	duration        *prometheus.HistogramVec
	tokenRejected   *prometheus.CounterVec
	buildInfo       *prometheus.GaugeVec
	packUploadBytes prometheus.Counter
	publishTotal    *prometheus.CounterVec
	validationFails prometheus.Counter

	// The release bundle route's three: how it answered, how big the artefact was, and
	// how long assembling it took. result carries the status as a string for the same
	// reason statusLabel exists — a series of integers that look summable invites
	// somebody to sum them.
	bundleRequests *prometheus.CounterVec
	bundleBytes    prometheus.Histogram
	bundleBuild    prometheus.Histogram
}

// newMetrics builds a fresh registry rather than registering on the global default
// one, so two servers in a single test binary do not collide and neither inherits
// whatever else has been registered process-wide. version is published as
// config_build_info; it is set once here and never updated, so a new build needs a
// restart to be reflected — which a deploy is.
func newMetrics(version string) *metrics {
	reg := prometheus.NewRegistry()

	m := &metrics{
		registry: reg,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "config_http_requests_total",
			Help: "HTTP requests handled, by route, method and status.",
		}, []string{"route", "method", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "config_http_request_duration_seconds",
			Help:    "HTTP request latency in seconds, by route and method.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route", "method"}),
		tokenRejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "config_token_rejected_total",
			Help: "Staff tokens refused by this service, by reason.",
		}, []string{"reason"}),
		buildInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "config_build_info",
			Help: "Build information; the sample value is always 1.",
		}, []string{"version"}),
		packUploadBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "config_pack_upload_bytes_total",
			Help: "Bytes of content packs accepted by successful uploads.",
		}),
		publishTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "config_publish_total",
			Help: "Successful publishes, by channel.",
		}, []string{"channel"}),
		validationFails: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "config_validation_failures_total",
			Help: "Documents found invalid against their namespace schema.",
		}),
		bundleRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "config_bundle_requests_total",
			Help: "Release bundle requests, by result (an HTTP status, or 0 before one is chosen).",
		}, []string{"result"}),
		bundleBytes: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "config_bundle_bytes",
			Help: "Size in bytes of the released configuration bundle served.",
			// Spread across four orders of magnitude: a config release is normally
			// kilobytes, and the ceiling is 512 MiB, so equal-width buckets would put
			// every real bundle in the first one.
			Buckets: []float64{1 << 10, 16 << 10, 256 << 10, 1 << 20, 4 << 20, 16 << 20, 64 << 20, 256 << 20, 512 << 20},
		}),
		bundleBuild: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "config_bundle_build_duration_seconds",
			Help:    "Time to assemble a release bundle, including reading and verifying its documents.",
			Buckets: []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}),
	}

	m.buildInfo.WithLabelValues(version).Set(1)

	// Touch every channel so the series exist at 0 before the first publish: an
	// operator can alert on the series without waiting for one to be created.
	for _, ch := range []string{"dev", "staging", "live"} {
		m.publishTotal.WithLabelValues(ch)
	}
	// Same for the bundle route's outcomes: an alert on "413 is happening" should not
	// depend on somebody having hit the ceiling once already.
	for _, result := range api.BundleResults() {
		m.bundleRequests.WithLabelValues(result)
	}

	reg.MustRegister(
		collectors.NewGoCollector(),
		m.requests,
		m.duration,
		m.tokenRejected,
		m.buildInfo,
		m.packUploadBytes,
		m.publishTotal,
		m.validationFails,
		m.bundleRequests,
		m.bundleBytes,
		m.bundleBuild,
	)
	return m
}

// middleware records the request count and latency once the handler has returned, so a
// panicking request — which withRecover converts to a 500 rather than re-panicking — is
// still counted rather than vanishing from the metrics. It labels with routeLabel, the
// same value the access log uses, so logs and graphs can be read against each other.
//
// A request that is rejected for a missing or invalid token is labelled with the
// pattern of the route it was aimed at, not "unmatched": the token check runs after
// the mux has matched, so a 401 on a real route is attributed to that route, which is
// what makes "this route is rejecting everything" visible on a graph.
func (m *metrics) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recordWriter{ResponseWriter: w}

		next.ServeHTTP(rec, r)

		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		route := routeLabel(r)
		m.requests.WithLabelValues(route, r.Method, statusLabel(status)).Inc()
		m.duration.WithLabelValues(route, r.Method).Observe(time.Since(start).Seconds())
	})
}
