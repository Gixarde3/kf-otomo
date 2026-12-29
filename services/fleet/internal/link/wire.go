// Package link is the control plane's end of the regional link: the mutual-TLS
// listener regions connect out to (design/40-regions-and-topology.md §6).
//
// Four routes, all JSON over HTTPS on FLEET_LINK_ADDR:
//
//	POST /v1/enroll         no client certificate: an enrolment token and a CSR in,
//	                        a certificate and the CA bundle out. The token is spent.
//	POST /v1/renew          client certificate: a CSR for the same node in, a fresh
//	                        certificate out.
//	POST /v1/heartbeat      client certificate: version, health and capacity in; the
//	                        server's time, when to renew and the CA bundle out.
//	GET  /v1/player-jwks    client certificate: the player token verification keys
//	                        (public keys only), for a regional gateway.
//	POST /v1/relay/poll     client certificate: the control plane's calls waiting for
//	                        the region's Allocator, held up to RelayHold (design/43 §6).
//	POST /v1/relay/respond  client certificate: the Allocator's answer to one of them.
//	POST /v1/relay/callback client certificate: one call from the region's Allocator to
//	                        the control plane's Matchmaker or Session, answered inline.
//
// Every client certificate is looked up by serial at the handshake and again on every
// request, so a removed region or a revoked node is refused even on a connection that
// was opened before the removal.
package link

import "time"

// Version is the link protocol's version, the /v1/ in every path. A control plane
// keeps serving the previous version for one minor release after it adds a new one, so
// regions can be upgraded after their control plane (design/40 §6.5).
const Version = "v1"

// EnrollRequest is POST /v1/enroll's body.
type EnrollRequest struct {
	Token string `json:"token"`
	CSR   string `json:"csr"` // PEM
}

// RenewRequest is POST /v1/renew's body.
type RenewRequest struct {
	CSR string `json:"csr"` // PEM
}

// CertResponse answers an enrolment and a renewal.
type CertResponse struct {
	Certificate  string    `json:"certificate"` // PEM, the leaf
	CABundle     string    `json:"ca_bundle"`   // PEM, every CA a region should trust
	Jurisdiction string    `json:"jurisdiction"`
	Region       string    `json:"region"`
	Node         string    `json:"node"`
	NotAfter     time.Time `json:"not_after"`
	RenewAfter   time.Time `json:"renew_after"`
	ServerTime   time.Time `json:"server_time"`
}

// Heartbeat is POST /v1/heartbeat's body.
type Heartbeat struct {
	Version  string           `json:"version"` // the agent's build
	Health   string           `json:"health"`  // ok, degraded or down
	Services []ServiceStatus  `json:"services"`
	Capacity map[string]int64 `json:"capacity"`
	SentAt   time.Time        `json:"sent_at"` // the agent's clock
	// Proxies are the Gameplay Proxies registered with the region's Allocator. Omitted
	// by an agent that does not read them, so an older control plane still takes the
	// heartbeat of a region that has none to report.
	Proxies []ProxyStatus `json:"proxies,omitempty"`
}

// ServiceStatus is one regional service as the agent probed it.
type ServiceStatus struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Healthy bool   `json:"healthy"`
	Detail  string `json:"detail,omitempty"`
}

// HeartbeatResponse answers a heartbeat.
type HeartbeatResponse struct {
	ServerTime time.Time `json:"server_time"`
	RenewAfter time.Time `json:"renew_after"`
	CABundle   string    `json:"ca_bundle"`
}

// ErrorBody is the COM-5 envelope.
type ErrorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// ProxyStatus is one Gameplay Proxy registered with the region's Allocator, as a
// heartbeat reports it (design/43 §5): the region's latency-probe targets and their load.
type ProxyStatus struct {
	ProxyID     string `json:"proxy_id"`
	Address     string `json:"address"`
	Port        int    `json:"port"`
	Sessions    int    `json:"sessions"`
	Assigned    int    `json:"assigned"`
	MaxSessions int    `json:"max_sessions"`
	Relay       bool   `json:"relay"`
	Draining    bool   `json:"draining"`
	Healthy     bool   `json:"healthy"`
}

// RelayRequest is one control-plane call to the region's Allocator, carried to the
// region's agent over the link (design/43 §6). Path is an allow-listed Allocator route
// with its query; Header carries only Authorization, Content-Type and X-Request-Id.
type RelayRequest struct {
	ID     string            `json:"id"`
	Method string            `json:"method"`
	Path   string            `json:"path"`
	Header map[string]string `json:"header,omitempty"`
	Body   []byte            `json:"body,omitempty"`
}

// RelayPoll answers POST /v1/relay/poll: the calls waiting for this region, possibly
// none when the hold ran out.
type RelayPoll struct {
	Requests []RelayRequest `json:"requests"`
}

// RelayResponse is what the region's Allocator answered one RelayRequest (POST
// /v1/relay/respond), and what the control plane's service answered one callback.
type RelayResponse struct {
	ID     string            `json:"id"`
	Status int               `json:"status"`
	Header map[string]string `json:"header,omitempty"`
	Body   []byte            `json:"body,omitempty"`
}

// CallbackRequest is one call from the region's Allocator to a control-plane service
// (POST /v1/relay/callback): Target names the service (matchmaker or session) and Path
// one of its allow-listed callback routes.
type CallbackRequest struct {
	Target string            `json:"target"`
	Method string            `json:"method"`
	Path   string            `json:"path"`
	Header map[string]string `json:"header,omitempty"`
	Body   []byte            `json:"body,omitempty"`
}
