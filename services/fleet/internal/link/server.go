package link

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

const (
	maxBody      = 16 << 10
	checkTimeout = 3 * time.Second
	maxServices  = 32
	maxCapacity  = 16
	maxJWKSBytes = 64 << 10
)

var (
	shortText   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	capacityKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	proxyID     = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
)

// maxProxies bounds the proxies one heartbeat may list.
const maxProxies = 64

// Config is what the link listener needs besides the CA and the store.
type Config struct {
	// Jurisdiction is this control plane's jurisdiction id; a token or a certificate
	// naming another is refused.
	Jurisdiction string
	// Hosts are the names and addresses regions dial: the server certificate's SANs.
	Hosts []string
	// CertLifetime is a region certificate's validity.
	CertLifetime time.Duration
	// PlayerJWKSFile is the player JWKS Auth exports, served on /v1/player-jwks; ""
	// answers that route 404.
	PlayerJWKSFile string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	Log *slog.Logger

	// Hub carries the control plane's calls to the regions' Allocators (design/43 §6);
	// nil makes one.
	Hub *Hub
	// Callbacks maps a callback target (matchmaker, session) to the base URL of that
	// service's internal listener. A target with no URL answers 404 not_configured.
	Callbacks map[string]string
	// CallbackClient sends the callbacks; nil uses a client with a 10 s timeout.
	CallbackClient *http.Client
	// LocalRegion is the control plane's own region, which /internal/regions names but
	// never lists: it is reached through the local Allocator, not the link.
	LocalRegion string
	// Stale is how old a node's last heartbeat may be for its region to count as online
	// in /internal/regions (FLEET_HEARTBEAT_STALE).
	Stale time.Duration
}

// Server is the link listener's state.
type Server struct {
	cfg   Config
	ca    *pki.CA
	store store.Store
	log   *slog.Logger

	mu   sync.Mutex
	cert *tls.Certificate

	enrolments *prometheus.CounterVec
	refused    *prometheus.CounterVec
	heartbeats prometheus.Counter
	renewals   prometheus.Counter
	relayed    *prometheus.CounterVec
	callbacks  *prometheus.CounterVec
}

// New builds the link server.
func New(cfg Config, ca *pki.CA, st store.Store) (*Server, error) {
	if !pki.ValidID(cfg.Jurisdiction) {
		return nil, fmt.Errorf("jurisdiction %q is not a valid id", cfg.Jurisdiction)
	}
	if len(cfg.Hosts) == 0 {
		return nil, errors.New("the link needs at least one host name for its certificate")
	}
	if cfg.CertLifetime == 0 {
		cfg.CertLifetime = pki.DefaultClientLifetime
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Hub == nil {
		cfg.Hub = NewHub(cfg.Now)
	}
	if cfg.CallbackClient == nil {
		cfg.CallbackClient = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	if cfg.Stale <= 0 {
		cfg.Stale = 45 * time.Second
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	s := &Server{
		cfg: cfg, ca: ca, store: st, log: log,
		enrolments: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fleet_enrolments_total",
			Help: "Enrolment attempts on the regional link, by result.",
		}, []string{"result"}),
		refused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fleet_link_refused_total",
			Help: "Client certificates refused on the regional link, by reason.",
		}, []string{"reason"}),
		heartbeats: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "fleet_heartbeats_total",
			Help: "Heartbeats recorded from regional nodes.",
		}),
		renewals: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "fleet_renewals_total",
			Help: "Region certificates renewed.",
		}),
		relayed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fleet_relay_calls_total",
			Help: "Control-plane calls relayed to a region's Allocator, by region and result.",
		}, []string{"region", "result"}),
		callbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fleet_relay_callbacks_total",
			Help: "Region Allocator callbacks relayed to a control-plane service, by region, target and result.",
		}, []string{"region", "target", "result"}),
	}
	if _, err := s.certificate(nil); err != nil {
		return nil, err
	}
	return s, nil
}

// Collectors are the link's metrics.
func (s *Server) Collectors() []prometheus.Collector {
	return []prometheus.Collector{s.enrolments, s.refused, s.heartbeats, s.renewals, s.relayed, s.callbacks}
}

// certificate is tls.Config.GetCertificate: the link's own certificate, re-signed in
// memory once it is two thirds through its life.
func (s *Server) certificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	if s.cert != nil && now.Before(pki.RenewAt(s.cert.Leaf)) {
		return s.cert, nil
	}
	c, err := s.ca.IssueServer(s.cfg.Hosts, now)
	if err != nil {
		return nil, fmt.Errorf("issue the link certificate: %w", err)
	}
	s.cert = &c
	return s.cert, nil
}

// TLSConfig is the listener's TLS configuration: TLS 1.3, a client certificate
// optional at the handshake (enrolment has none) but verified against this CA and
// looked up in the store whenever one is presented.
func (s *Server) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS13,
		GetCertificate: s.certificate,
		ClientAuth:     tls.VerifyClientCertIfGiven,
		ClientCAs:      s.ca.Pool(),
		Time:           s.cfg.Now,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), checkTimeout)
			defer cancel()
			_, _, err := s.checkPeer(ctx, cs.PeerCertificates[0])
			return err
		},
	}
}

// checkPeer decides whether a verified client certificate may use the link: its
// shape is a region certificate of this jurisdiction, and the store knows its serial,
// for the same region and node, unrevoked, in an active region.
func (s *Server) checkPeer(ctx context.Context, cert *x509.Certificate) (pki.Identity, store.Cert, error) {
	id, err := pki.IdentityOf(cert)
	if err != nil {
		s.refused.WithLabelValues("shape").Inc()
		return id, store.Cert{}, err
	}
	if id.Jurisdiction != s.cfg.Jurisdiction {
		s.refused.WithLabelValues("jurisdiction").Inc()
		return id, store.Cert{}, fmt.Errorf("the certificate is for jurisdiction %q, this control plane is %q", id.Jurisdiction, s.cfg.Jurisdiction)
	}
	rec, err := s.store.CertStatus(ctx, pki.SerialHex(cert))
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.refused.WithLabelValues("unknown").Inc()
		return id, rec, errors.New("the certificate was not issued by this control plane")
	case errors.Is(err, store.ErrRevoked):
		s.refused.WithLabelValues("revoked").Inc()
		return id, rec, errors.New("the certificate has been revoked")
	case errors.Is(err, store.ErrRemoved):
		s.refused.WithLabelValues("region_removed").Inc()
		return id, rec, errors.New("the region has been removed")
	case err != nil:
		s.refused.WithLabelValues("store").Inc()
		return id, rec, fmt.Errorf("cannot check the certificate: %w", err)
	}
	if rec.Region != id.Region || rec.Node != id.Node {
		s.refused.WithLabelValues("mismatch").Inc()
		return id, rec, errors.New("the certificate does not match the record of its serial")
	}
	return id, rec, nil
}

// Handler is the link's router.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/enroll", s.enroll)
	mux.Handle("POST /v1/renew", s.peer(s.renew))
	mux.Handle("POST /v1/heartbeat", s.peer(s.heartbeat))
	mux.Handle("GET /v1/player-jwks", s.peer(s.playerJWKS))
	mux.Handle("POST /v1/relay/poll", s.peer(s.relayPoll))
	mux.Handle("POST /v1/relay/respond", s.peer(s.relayRespond))
	mux.Handle("POST /v1/relay/callback", s.peer(s.relayCallback))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "not_found", "no such route")
	})
	return mux
}

type peerKey struct{}

type peerInfo struct {
	id   pki.Identity
	rec  store.Cert
	cert *x509.Certificate
}

// peer admits only a request on a connection with a client certificate that still
// passes checkPeer now: the handshake check alone would let a keep-alive connection
// opened before a revocation keep working after it.
func (s *Server) peer(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			writeError(w, http.StatusUnauthorized, "certificate_required", "this route needs the region's client certificate")
			return
		}
		cert := r.TLS.PeerCertificates[0]
		id, rec, err := s.checkPeer(r.Context(), cert)
		if err != nil {
			writeError(w, http.StatusForbidden, "certificate_refused", err.Error())
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), peerKey{}, peerInfo{id: id, rec: rec, cert: cert})))
	})
}

func (s *Server) enroll(w http.ResponseWriter, r *http.Request) {
	var req EnrollRequest
	if !decode(w, r, &req) {
		return
	}
	tok, err := token.Parse(req.Token)
	if err != nil {
		s.enrolments.WithLabelValues("bad_token").Inc()
		writeError(w, http.StatusUnauthorized, "invalid_token", "the enrolment token is not valid")
		return
	}
	// A token minted by another control plane names another CA or jurisdiction. It is
	// refused here, before the store, with the same answer as any other bad token.
	if tok.Jurisdiction != s.cfg.Jurisdiction || tok.Pin != s.ca.Pin() {
		s.enrolments.WithLabelValues("foreign_token").Inc()
		writeError(w, http.StatusUnauthorized, "invalid_token", "the enrolment token is not valid")
		return
	}
	node, err := csrNode([]byte(req.CSR))
	if err != nil {
		s.enrolments.WithLabelValues("bad_csr").Inc()
		writeError(w, http.StatusBadRequest, "invalid_csr", err.Error())
		return
	}
	want := pki.Identity{Jurisdiction: s.cfg.Jurisdiction, Region: tok.Region, Node: node}
	csr, err := pki.ValidateCSR([]byte(req.CSR), want)
	if err != nil {
		s.enrolments.WithLabelValues("bad_csr").Inc()
		writeError(w, http.StatusBadRequest, "invalid_csr", err.Error())
		return
	}
	now := s.cfg.Now()
	var issued *x509.Certificate
	rec, err := s.store.Enrol(r.Context(), tok.ID, tok.Secret, node, now, func(region store.Region) (store.Cert, error) {
		// The store's row, not the token's self-description, says which region the
		// token was minted for; a token whose region field was edited is refused.
		if region.ID != tok.Region {
			return store.Cert{}, store.ErrTokenUnknown
		}
		c, err := s.ca.IssueClient(csr, want, s.cfg.CertLifetime, now)
		if err != nil {
			return store.Cert{}, err
		}
		issued = c
		return certRecord(c, want, "enrol", now), nil
	})
	switch {
	case errors.Is(err, store.ErrTokenUnknown), errors.Is(err, store.ErrTokenUsed),
		errors.Is(err, store.ErrTokenExpired), errors.Is(err, store.ErrRemoved), errors.Is(err, store.ErrNotFound):
		reason := tokenReason(err)
		s.enrolments.WithLabelValues(reason).Inc()
		s.log.LogAttrs(r.Context(), slog.LevelWarn, "enrolment refused",
			slog.String("reason", reason), slog.String("region", tok.Region), slog.String("node", node))
		writeError(w, http.StatusUnauthorized, "invalid_token", "the enrolment token is not valid")
		return
	case err != nil:
		s.enrolments.WithLabelValues("error").Inc()
		s.log.LogAttrs(r.Context(), slog.LevelError, "enrolment failed", slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	s.enrolments.WithLabelValues("ok").Inc()
	s.log.LogAttrs(r.Context(), slog.LevelInfo, "region node enrolled",
		slog.String("region", rec.Region), slog.String("node", rec.Node), slog.String("serial", rec.Serial))
	writeJSON(w, http.StatusOK, s.certResponse(issued, want, now))
}

func (s *Server) renew(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(peerKey{}).(peerInfo)
	var req RenewRequest
	if !decode(w, r, &req) {
		return
	}
	csr, err := pki.ValidateCSR([]byte(req.CSR), p.id)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_csr", err.Error())
		return
	}
	now := s.cfg.Now()
	var issued *x509.Certificate
	_, err = s.store.Renew(r.Context(), p.rec.Serial, now, func(store.Region) (store.Cert, error) {
		c, err := s.ca.IssueClient(csr, p.id, s.cfg.CertLifetime, now)
		if err != nil {
			return store.Cert{}, err
		}
		issued = c
		return certRecord(c, p.id, "renew", now), nil
	})
	if err != nil {
		if errors.Is(err, store.ErrRevoked) || errors.Is(err, store.ErrRemoved) || errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusForbidden, "certificate_refused", err.Error())
			return
		}
		s.log.LogAttrs(r.Context(), slog.LevelError, "renewal failed", slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	s.renewals.Inc()
	s.log.LogAttrs(r.Context(), slog.LevelInfo, "region certificate renewed",
		slog.String("region", p.id.Region), slog.String("node", p.id.Node), slog.String("serial", pki.SerialHex(issued)))
	writeJSON(w, http.StatusOK, s.certResponse(issued, p.id, now))
}

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(peerKey{}).(peerInfo)
	var hb Heartbeat
	if !decode(w, r, &hb) {
		return
	}
	if err := validHeartbeat(hb); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_heartbeat", err.Error())
		return
	}
	now := s.cfg.Now()
	node := store.Node{
		Region: p.id.Region, Node: p.id.Node, Version: hb.Version, Health: hb.Health,
		Capacity: hb.Capacity, ReceivedAt: now, CertNotAfter: p.cert.NotAfter,
	}
	if !hb.SentAt.IsZero() {
		node.ClockSkew = hb.SentAt.Sub(now)
	}
	for _, sv := range hb.Services {
		node.Services = append(node.Services, store.ServiceStatus(sv))
	}
	for _, px := range hb.Proxies {
		node.Proxies = append(node.Proxies, store.ProxyStatus(px))
	}
	if err := s.store.RecordHeartbeat(r.Context(), node); err != nil {
		s.log.LogAttrs(r.Context(), slog.LevelError, "cannot record a heartbeat", slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	s.heartbeats.Inc()
	writeJSON(w, http.StatusOK, HeartbeatResponse{ServerTime: now, RenewAfter: pki.RenewAt(p.cert), CABundle: string(s.ca.BundlePEM())})
}

// playerJWKS serves Auth's exported player key set to a region. Only public keys ever
// leave: a key set with any private member ("d", "p", "q", ...) is refused whole.
func (s *Server) playerJWKS(w http.ResponseWriter, r *http.Request) {
	if s.cfg.PlayerJWKSFile == "" {
		writeError(w, http.StatusNotFound, "not_configured", "this control plane does not serve the player key set")
		return
	}
	raw, err := readLimited(s.cfg.PlayerJWKSFile, maxJWKSBytes)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "the player key set cannot be read yet")
		return
	}
	if err := PublicOnly(raw); err != nil {
		s.log.LogAttrs(r.Context(), slog.LevelError, "refusing to serve the player key set", slog.Any("error", err))
		writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

// PublicOnly checks raw is a JWKS with at least one key and no private key material.
func PublicOnly(raw []byte) error {
	var set struct {
		Keys []map[string]json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(raw, &set); err != nil {
		return fmt.Errorf("not a JWKS: %w", err)
	}
	if len(set.Keys) == 0 {
		return errors.New("the JWKS has no keys")
	}
	for _, k := range set.Keys {
		for _, private := range []string{"d", "p", "q", "dp", "dq", "qi", "k"} {
			if _, ok := k[private]; ok {
				return fmt.Errorf("the JWKS carries private member %q", private)
			}
		}
	}
	return nil
}

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("too large")
	}
	return raw, nil
}

func (s *Server) certResponse(c *x509.Certificate, id pki.Identity, now time.Time) CertResponse {
	return CertResponse{
		Certificate: string(pki.EncodeCertificate(c)), CABundle: string(s.ca.BundlePEM()),
		Jurisdiction: id.Jurisdiction, Region: id.Region, Node: id.Node,
		NotAfter: c.NotAfter, RenewAfter: pki.RenewAt(c), ServerTime: now,
	}
}

func certRecord(c *x509.Certificate, id pki.Identity, reason string, now time.Time) store.Cert {
	return store.Cert{
		Serial: pki.SerialHex(c), Region: id.Region, Node: id.Node, Reason: reason,
		IssuedAt: now, NotBefore: c.NotBefore, NotAfter: c.NotAfter,
	}
}

// csrNode reads the node id (the subject CN) out of a CSR, so the full check can be
// made against the identity it completes.
func csrNode(raw []byte) (string, error) { return pki.CSRCommonName(raw) }

func tokenReason(err error) string {
	switch {
	case errors.Is(err, store.ErrTokenUsed):
		return "token_used"
	case errors.Is(err, store.ErrTokenExpired):
		return "token_expired"
	case errors.Is(err, store.ErrRemoved), errors.Is(err, store.ErrNotFound):
		return "region_removed"
	default:
		return "token_unknown"
	}
}

func validHeartbeat(hb Heartbeat) error {
	switch hb.Health {
	case "ok", "degraded", "down":
	default:
		return errors.New("health is ok, degraded or down")
	}
	if hb.Version != "" && !shortText.MatchString(hb.Version) {
		return errors.New("version is not a version string")
	}
	if len(hb.Services) > maxServices {
		return fmt.Errorf("at most %d services", maxServices)
	}
	for _, sv := range hb.Services {
		if !shortText.MatchString(sv.Name) || sv.Version != "" && !shortText.MatchString(sv.Version) || len(sv.Detail) > 200 {
			return errors.New("a service has a bad name, version or detail")
		}
	}
	if len(hb.Capacity) > maxCapacity {
		return fmt.Errorf("at most %d capacity counts", maxCapacity)
	}
	for k, v := range hb.Capacity {
		if !capacityKey.MatchString(k) || v < 0 {
			return errors.New("a capacity count has a bad name or a negative value")
		}
	}
	if len(hb.Proxies) > maxProxies {
		return fmt.Errorf("at most %d proxies", maxProxies)
	}
	for _, px := range hb.Proxies {
		if !proxyID.MatchString(px.ProxyID) || px.Address == "" || len(px.Address) > 253 ||
			strings.ContainsAny(px.Address, " /\\\"'<>") ||
			px.Port < 1 || px.Port > 65535 || px.Sessions < 0 || px.Assigned < 0 || px.MaxSessions < 0 {
			return errors.New("a proxy has a bad id, address, port or count")
		}
	}
	return nil
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "the body is not the expected JSON")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	var body ErrorBody
	body.Error.Code, body.Error.Message = code, strings.TrimSpace(message)
	writeJSON(w, status, body)
}
