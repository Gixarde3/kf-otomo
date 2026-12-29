package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/otomo-live/otomo/services/fleet/internal/store"
)

// relayPoll is POST /v1/relay/poll: the region's agent takes the calls waiting for it.
// The region is the certificate's, never the request's.
func (s *Server) relayPoll(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(peerKey{}).(peerInfo)
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxBody))
	reqs := s.cfg.Hub.Poll(r.Context(), p.id.Region, RelayHold)
	if reqs == nil {
		reqs = []RelayRequest{}
	}
	writeJSON(w, http.StatusOK, RelayPoll{Requests: reqs})
}

// relayRespond is POST /v1/relay/respond: the Allocator's answer to one call.
func (s *Server) relayRespond(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(peerKey{}).(peerInfo)
	var resp RelayResponse
	if !decodeLimited(w, r, &resp, MaxRelayBody*2) {
		return
	}
	if resp.Status < 100 || resp.Status > 599 {
		writeError(w, http.StatusBadRequest, "invalid_request", "status is not an HTTP status")
		return
	}
	if !s.cfg.Hub.Respond(p.id.Region, resp) {
		// The caller gave up, or the id was never this region's: nothing to deliver.
		writeError(w, http.StatusNotFound, "not_in_flight", "no call of this region is waiting for that answer")
		return
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// relayCallback is POST /v1/relay/callback: one call from the region's Allocator to a
// control-plane service, forwarded to that service's internal listener with the
// Allocator's own key, and its answer returned. X-Otomo-Region names the region the
// certificate proved, for the receiver's logs.
func (s *Server) relayCallback(w http.ResponseWriter, r *http.Request) {
	p := r.Context().Value(peerKey{}).(peerInfo)
	var cb CallbackRequest
	if !decodeLimited(w, r, &cb, MaxRelayBody*2) {
		return
	}
	routes, known := CallbackRoutes[cb.Target]
	if !known || !Allowed(routes, cb.Method, cb.Path) {
		s.callbacks.WithLabelValues(p.id.Region, "unknown", "not_relayed").Inc()
		writeError(w, http.StatusForbidden, "not_relayed", "the relay does not carry that callback")
		return
	}
	base := strings.TrimRight(s.cfg.Callbacks[cb.Target], "/")
	if base == "" {
		s.callbacks.WithLabelValues(p.id.Region, cb.Target, "not_configured").Inc()
		writeError(w, http.StatusNotFound, "not_configured", "this control plane does not forward callbacks to "+cb.Target)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), cb.Method, base+cb.Path, bytes.NewReader(cb.Body))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "the callback cannot be built")
		return
	}
	for _, k := range RelayHeaders {
		if v := cb.Header[k]; v != "" {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("X-Otomo-Region", p.id.Region)
	res, err := s.cfg.CallbackClient.Do(req)
	if err != nil {
		s.callbacks.WithLabelValues(p.id.Region, cb.Target, "unavailable").Inc()
		s.log.LogAttrs(r.Context(), slog.LevelWarn, "a region callback could not be delivered",
			slog.String("region", p.id.Region), slog.String("target", cb.Target), slog.Any("error", err))
		writeError(w, http.StatusBadGateway, "target_unavailable", cb.Target+" could not be reached")
		return
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, MaxRelayBody))
	s.callbacks.WithLabelValues(p.id.Region, cb.Target, strconv.Itoa(res.StatusCode/100)+"xx").Inc()
	writeJSON(w, http.StatusOK, RelayResponse{Status: res.StatusCode, Header: contentType(res.Header), Body: body})
}

// InternalPrefix is the control-plane side of the relay, on FLEET_LISTEN_ADDR: never
// forwarded by a gateway, reached by the control plane's own services only.
const InternalPrefix = "/internal/regions"

// InternalHandlers are the relay's routes for the control plane's services:
//
//	GET  /internal/regions                                 the regions, online or not, with
//	                                                       their proxies (probe targets)
//	ANY  /internal/regions/{region}/allocator/{path...}    one call to that region's
//	                                                       Allocator, relayed
//
// They carry no credential of their own: a relayed call keeps the caller's service key,
// which the region's Allocator checks as it checks any caller, and the region list holds
// public addresses and counts only.
func (s *Server) InternalHandlers() map[string]http.Handler {
	return map[string]http.Handler{
		"GET " + InternalPrefix:                          http.HandlerFunc(s.listRegions),
		InternalPrefix + "/{region}/allocator/{path...}": http.HandlerFunc(s.relayToAllocator),
	}
}

// RegionView is one region in GET /internal/regions.
type RegionView struct {
	Region string `json:"region"`
	// Online: a node of the region sent a heartbeat within FLEET_HEARTBEAT_STALE.
	Online bool `json:"online"`
	// Relay: the region's agent is polling for calls, so its Allocator can be reached.
	Relay   bool                `json:"relay"`
	Servers map[string]int64    `json:"servers"`
	Proxies []store.ProxyStatus `json:"proxies"`
}

// RegionsView is GET /internal/regions's answer.
type RegionsView struct {
	LocalRegion string       `json:"local_region"`
	Regions     []RegionView `json:"regions"`
}

func (s *Server) listRegions(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), checkTimeout)
	defer cancel()
	regions, err := s.store.ListRegions(ctx)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "the region list cannot be read")
		return
	}
	nodes, err := s.store.ListNodes(ctx)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "the region list cannot be read")
		return
	}
	now := s.cfg.Now()
	out := RegionsView{LocalRegion: s.cfg.LocalRegion, Regions: []RegionView{}}
	for _, rg := range regions {
		if !rg.Active() || rg.ID == s.cfg.LocalRegion {
			continue
		}
		v := RegionView{Region: rg.ID, Relay: s.cfg.Hub.Connected(rg.ID), Servers: map[string]int64{}, Proxies: []store.ProxyStatus{}}
		for _, n := range nodes {
			if n.Region != rg.ID || n.RevokedAt != nil || now.Sub(n.ReceivedAt) > s.cfg.Stale {
				continue
			}
			v.Online = true
			for k, c := range n.Capacity {
				if name, ok := strings.CutPrefix(k, "servers_"); ok {
					v.Servers[name] += c
				}
			}
			v.Proxies = append(v.Proxies, n.Proxies...)
		}
		// Least loaded first, the order the Allocator lists them in.
		slices.SortStableFunc(v.Proxies, func(a, b store.ProxyStatus) int {
			la, lb := load(a), load(b)
			switch {
			case la < lb:
				return -1
			case la > lb:
				return 1
			}
			return strings.Compare(a.ProxyID, b.ProxyID)
		})
		out.Regions = append(out.Regions, v)
	}
	writeJSON(w, http.StatusOK, out)
}

func load(p store.ProxyStatus) float64 {
	if p.MaxSessions <= 0 {
		return 1
	}
	return float64(max(p.Sessions, p.Assigned)) / float64(p.MaxSessions)
}

// relayToAllocator carries one control-plane call to the region's Allocator and writes
// its answer back as it came: status, Content-Type and body. A call no agent took is
// 503 region_unreachable (it was not executed); one taken and not answered in time is
// 504 region_timeout (it may have been).
func (s *Server) relayToAllocator(w http.ResponseWriter, r *http.Request) {
	region := r.PathValue("region")
	path := "/" + r.PathValue("path")
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRelayBody))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "the relayed body is too large")
		return
	}
	resp, err := s.cfg.Hub.Do(r.Context(), region, RelayRequest{
		Method: r.Method, Path: path, Header: CopyRelayHeaders(r.Header), Body: body,
	})
	switch {
	case errors.Is(err, ErrNotRelayed):
		s.relayed.WithLabelValues(region, "not_relayed").Inc()
		writeError(w, http.StatusForbidden, "not_relayed", "the relay does not carry that route")
		return
	case errors.Is(err, ErrRegionUnreachable):
		s.relayed.WithLabelValues(region, "unreachable").Inc()
		writeError(w, http.StatusServiceUnavailable, "region_unreachable", "region "+region+" is not connected")
		return
	case errors.Is(err, ErrRelayTimeout):
		s.relayed.WithLabelValues(region, "timeout").Inc()
		writeError(w, http.StatusGatewayTimeout, "region_timeout", "region "+region+" did not answer in time")
		return
	case err != nil:
		s.relayed.WithLabelValues(region, "cancelled").Inc()
		writeError(w, http.StatusServiceUnavailable, "region_unreachable", "the call was abandoned")
		return
	}
	s.relayed.WithLabelValues(region, strconv.Itoa(resp.Status/100)+"xx").Inc()
	if ct := resp.Header["Content-Type"]; ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

func contentType(h http.Header) map[string]string {
	if ct := h.Get("Content-Type"); ct != "" {
		return map[string]string{"Content-Type": ct}
	}
	return nil
}

func decodeLimited(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "the body is not the expected JSON")
		return false
	}
	return true
}
