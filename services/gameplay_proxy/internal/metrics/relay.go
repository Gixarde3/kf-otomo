package metrics

import "github.com/prometheus/client_golang/prometheus"

// Relay-mode label values (design 31). Every label is a bounded enum: no room, player or
// address ever becomes a label.
const (
	DirectionToHost = "to_host"

	KindHost   = "host"
	KindClient = "client"
	KindProbe  = "probe"

	ResultHostNotReady = "host_not_ready"
	ResultRoomFull     = "room_full"
	ResultBadProof     = "bad_proof"
	ResultLimited      = "limited"

	ReportHeartbeat = "heartbeat"
	ReportEnded     = "ended"
	ReportEvents    = "events"
	ReportOK        = "ok"
	ReportRetry     = "retry"
	ReportDropped   = "dropped"
)

// Drop reasons for gameplay_proxy_relay_dropped_total.
var DropReasons = []string{
	"oversize", "bad_token", "short", "no_slot", "unknown_type", "host_absent",
	"client_budget", "host_budget", "room_budget", "closed", "write_error",
}

// RelayMetrics is relay mode's collectors. A nil *RelayMetrics records nothing.
type RelayMetrics struct {
	rooms      prometheus.Gauge
	legs       prometheus.Gauge
	packets    *prometheus.CounterVec
	bytes      *prometheus.CounterVec
	dropped    *prometheus.CounterVec
	handshakes *prometheus.CounterVec
	reports    *prometheus.CounterVec
	closed     *prometheus.CounterVec
}

// NewRelay builds and registers the relay collectors.
func NewRelay(reg prometheus.Registerer) *RelayMetrics {
	r := &RelayMetrics{
		rooms: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gameplay_proxy_relay_rooms", Help: "Rooms the relay holds state for.",
		}),
		legs: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "gameplay_proxy_relay_legs", Help: "Live host and client legs.",
		}),
		packets: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gameplay_proxy_relay_packets_total", Help: "Datagrams relayed, by direction.",
		}, []string{"direction"}),
		bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gameplay_proxy_relay_bytes_total", Help: "Payload bytes relayed (relay headers excluded), by direction.",
		}, []string{"direction"}),
		dropped: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gameplay_proxy_relay_dropped_total", Help: "Datagrams the relay dropped, by reason.",
		}, []string{"reason"}),
		handshakes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gameplay_proxy_relay_handshakes_total", Help: "Relay handshakes and probes answered, by kind and result.",
		}, []string{"kind", "result"}),
		reports: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gameplay_proxy_relay_reports_total", Help: "Reports to the Allocator, by kind and result.",
		}, []string{"kind", "result"}),
		closed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gameplay_proxy_relay_rooms_closed_total", Help: "Rooms closed, by reason (ended, host_lost, gone, unattached).",
		}, []string{"reason"}),
	}
	if reg != nil {
		reg.MustRegister(r.rooms, r.legs, r.packets, r.bytes, r.dropped, r.handshakes, r.reports, r.closed)
	}
	for _, d := range []string{DirectionToHost, DirectionToClient} {
		r.packets.WithLabelValues(d).Add(0)
		r.bytes.WithLabelValues(d).Add(0)
	}
	for _, reason := range DropReasons {
		r.dropped.WithLabelValues(reason).Add(0)
	}
	return r
}

func (r *RelayMetrics) SetRooms(n int) {
	if r != nil {
		r.rooms.Set(float64(n))
	}
}

func (r *RelayMetrics) SetLegs(n int) {
	if r != nil {
		r.legs.Set(float64(n))
	}
}

// Relayed counts one delivered datagram of n payload bytes.
func (r *RelayMetrics) Relayed(direction string, n int) {
	if r != nil {
		r.packets.WithLabelValues(direction).Inc()
		r.bytes.WithLabelValues(direction).Add(float64(n))
	}
}

func (r *RelayMetrics) Dropped(reason string) {
	if r != nil {
		r.dropped.WithLabelValues(reason).Inc()
	}
}

func (r *RelayMetrics) Handshake(kind, result string) {
	if r != nil {
		r.handshakes.WithLabelValues(kind, result).Inc()
	}
}

func (r *RelayMetrics) Report(kind, result string) {
	if r != nil {
		r.reports.WithLabelValues(kind, result).Inc()
	}
}

func (r *RelayMetrics) Closed(reason string) {
	if r != nil {
		r.closed.WithLabelValues(reason).Inc()
	}
}

// DroppedCounter exposes one drop series for tests.
func (r *RelayMetrics) DroppedCounter(reason string) prometheus.Counter {
	return r.dropped.WithLabelValues(reason)
}

// HandshakeCounter exposes one handshake series for tests.
func (r *RelayMetrics) HandshakeCounter(kind, result string) prometheus.Counter {
	return r.handshakes.WithLabelValues(kind, result)
}
