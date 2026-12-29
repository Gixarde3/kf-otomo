package server

import (
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/otomo-live/otomo/services/patch/internal/cdn"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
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
	registry       *prometheus.Registry
	requests       *prometheus.CounterVec
	duration       *prometheus.HistogramVec
	tokenRejected  *prometheus.CounterVec
	buildInfo      *prometheus.GaugeVec
	currentRelease *prometheus.GaugeVec
	manifestReload *prometheus.CounterVec
	manifests      *prometheus.CounterVec
	clientDocs     *prometheus.CounterVec
	blobs          *prometheus.CounterVec
	recordings     *prometheus.CounterVec

	uploadedBytes prometheus.Counter
	sweepPasses   *prometheus.CounterVec
	sweptTotal    prometheus.Counter
	orphansTotal  prometheus.Counter
	storedBytes   prometheus.Gauge
	storedCount   prometheus.Gauge
	openReports   prometheus.Gauge
	pendingReview prometheus.Gauge
	cdnUploads    *prometheus.CounterVec
	cdnBytes      prometheus.Counter
	cdnPresent    prometheus.Gauge
	cdnHealthy    prometheus.Gauge
	cdnOnce       sync.Once // the CDN series are registered only on a deployment that uses a CDN
}

// newMetrics builds a fresh registry rather than registering on the global default
// one, so two servers in a single test binary do not collide and neither inherits
// whatever else has been registered process-wide. version is published as
// patch_build_info; it is set once here and never updated, so a new build needs a
// restart to be reflected — which a deploy is.
func newMetrics(version string) *metrics {
	reg := prometheus.NewRegistry()

	m := &metrics{
		registry: reg,
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "patch_http_requests_total",
			Help: "HTTP requests handled, by route, method and status.",
		}, []string{"route", "method", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "patch_http_request_duration_seconds",
			Help:    "HTTP request latency in seconds, by route and method.",
			Buckets: prometheus.DefBuckets,
		}, []string{"route", "method"}),
		tokenRejected: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "patch_token_rejected_total",
			Help: "Staff tokens refused by this service, by reason.",
		}, []string{"reason"}),
		buildInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "patch_build_info",
			Help: "Build information; the sample value is always 1.",
		}, []string{"version"}),
		currentRelease: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "patch_current_release_id",
			Help: "Release ID currently loaded per channel.",
		}, []string{"channel"}),
		manifestReload: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "patch_manifest_reload_total",
			Help: "Manifest reloads published, by source (notify, poll or reconnect).",
		}, []string{"source"}),
		manifests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "patch_manifest_requests_total",
			Help: "Manifest responses served, by channel and result (200 or 304).",
		}, []string{"channel", "result"}),
		clientDocs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "patch_client_doc_requests_total",
			Help: "Launcher document requests, by channel and result (200, 304 or 401).",
		}, []string{"channel", "result"}),
		blobs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "patch_blob_requests_total",
			Help: "Blob responses served, by result status (200, 206, 304, 302 CDN redirect, 404 or 400).",
		}, []string{"result"}),
		recordings: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "patch_recording_requests_total",
			Help: "Recording API responses, by operation (upload, player_upload, delete, list, blob, internal_blob, report, visibility, moderate, staff_blob, erase) and status.",
		}, []string{"operation", "result"}),
		uploadedBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "patch_recording_player_uploaded_bytes_total",
			Help: "Bytes stored from player (host) replay uploads.",
		}),
		sweepPasses: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "patch_recording_sweep_runs_total",
			Help: "Retention sweep passes, by result (ok, error, or skipped when what to spare could not be established).",
		}, []string{"result"}),
		sweptTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "patch_recording_swept_total",
			Help: "Recordings the retention sweep deleted.",
		}),
		orphansTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "patch_recording_orphan_blobs_removed_total",
			Help: "Blob files removed because no recording names them.",
		}),
		storedBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "patch_recording_stored_bytes",
			Help: "Bytes of distinct recording blobs the index names (the disk cap is measured against this).",
		}),
		storedCount: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "patch_recording_stored_count",
			Help: "Recordings in the index.",
		}),
		openReports: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "patch_recording_reported_open",
			Help: "Recordings with at least one unresolved player report.",
		}),
		pendingReview: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "patch_recording_pending_review",
			Help: "Recordings whose uploader asked for public visibility and that staff have not decided.",
		}),
		cdnUploads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "patch_cdn_upload_total",
			Help: "Blobs mirrored to the CDN, by result (ok, skipped or error).",
		}, []string{"result"}),
		cdnBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "patch_cdn_upload_bytes_total",
			Help: "Bytes uploaded to the CDN.",
		}),
		cdnPresent: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "patch_cdn_present_blobs",
			Help: "Blobs confirmed present on the CDN.",
		}),
		cdnHealthy: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "patch_cdn_public_healthy",
			Help: "1 when the CDN public address served the canary on the last probe, else 0.",
		}),
	}

	m.buildInfo.WithLabelValues(version).Set(1)

	reg.MustRegister(
		collectors.NewGoCollector(),
		m.requests,
		m.duration,
		m.tokenRejected,
		m.buildInfo,
		m.currentRelease,
		m.manifestReload,
		m.manifests,
		m.clientDocs,
		m.blobs,
		m.recordings,
		m.uploadedBytes,
		m.sweepPasses,
		m.sweptTotal,
		m.orphansTotal,
		m.storedBytes,
		m.storedCount,
		m.openReports,
		m.pendingReview,
	)
	return m
}

// ManifestRequest implements api.ManifestObserver. It counts only the results that
// carried a manifest or a revalidation: a 401, 403, 404 or 503 is a different series,
// and mixing them in would make the 304 ratio meaningless.
func (m *metrics) ManifestRequest(channel, result string) {
	m.manifests.WithLabelValues(channel, result).Inc()
}

// ClientDocRequest implements api.ClientDocObserver.
func (m *metrics) ClientDocRequest(channel, result string) {
	m.clientDocs.WithLabelValues(channel, result).Inc()
}

// TokenRejected implements api.ManifestObserver and reuses the same
// patch_token_rejected_total series every other token refusal in this service records
// to, so one graph covers all of them.
func (m *metrics) TokenRejected(reason string) {
	m.tokenRejected.WithLabelValues(reason).Inc()
}

// BlobRequest implements api.BlobObserver. The result is the HTTP status the handler
// actually wrote, so 200, 206, 304, 404 and 400 each get their own series.
func (m *metrics) BlobRequest(result string) {
	m.blobs.WithLabelValues(result).Inc()
}

// RecordingRequest implements api.RecordingObserver. operation is the route family
// ("upload", "delete", "list", "blob", "internal_blob") and result is the status the handler wrote, so one
// series answers "are producers succeeding" and "are players downloading" at once.
func (m *metrics) RecordingRequest(operation, result string) {
	m.recordings.WithLabelValues(operation, result).Inc()
}

// UploadedBytes implements api.UploadedBytesObserver.
func (m *metrics) UploadedBytes(n int64) { m.uploadedBytes.Add(float64(n)) }

// SweepPass implements recording.SweepObserver.
func (m *metrics) SweepPass(result string, removed int) {
	m.sweepPasses.WithLabelValues(result).Inc()
	m.sweptTotal.Add(float64(removed))
}

// Orphans implements recording.SweepObserver.
func (m *metrics) Orphans(removed int) { m.orphansTotal.Add(float64(removed)) }

// Storage implements recording.SweepObserver.
func (m *metrics) Storage(s recording.Stats) {
	m.storedBytes.Set(float64(s.Bytes))
	m.storedCount.Set(float64(s.Recordings))
	m.openReports.Set(float64(s.OpenReports))
	m.pendingReview.Set(float64(s.Pending))
}

// SweepObserver returns the registry's sweep observer, for the sweeper main starts.
func (s *Server) SweepObserver() recording.SweepObserver { return s.metrics }

// RecordManifestReload counts one manifest reload by the source that triggered it:
// "notify" for a LISTEN/NOTIFY message, "poll" for the fallback ticker and
// "reconnect" for the LoadAll that follows a listener (re)connect.
func (s *Server) RecordManifestReload(source string) {
	s.metrics.manifestReload.WithLabelValues(source).Inc()
}

// SetCurrentRelease records the release a channel was last loaded at. It is called for
// every entry of every published Set, so the gauge tracks what Patch is actually
// serving rather than what channel_head currently points at.
func (s *Server) SetCurrentRelease(channel string, releaseID int64) {
	s.metrics.currentRelease.WithLabelValues(channel).Set(float64(releaseID))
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

// Upload implements cdn.Observer.
func (m *metrics) Upload(result string) { m.cdnUploads.WithLabelValues(result).Inc() }

// UploadBytes implements cdn.Observer.
func (m *metrics) UploadBytes(n int64) { m.cdnBytes.Add(float64(n)) }

// Present implements cdn.Observer.
func (m *metrics) Present(n int) { m.cdnPresent.Set(float64(n)) }

// Probe implements cdn.Observer.
func (m *metrics) Probe(ok bool) {
	if ok {
		m.cdnHealthy.Set(1)
		return
	}
	m.cdnHealthy.Set(0)
}

// CDNObserver is the metrics registry as the CDN syncer sees it.
func (s *Server) CDNObserver() cdn.Observer {
	s.metrics.cdnOnce.Do(func() {
		s.metrics.registry.MustRegister(s.metrics.cdnUploads, s.metrics.cdnBytes, s.metrics.cdnPresent, s.metrics.cdnHealthy)
	})
	return s.metrics
}
