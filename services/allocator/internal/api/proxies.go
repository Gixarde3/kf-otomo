// Gameplay proxy registry routes (design/39-proxy-fleet-and-event-fanout.md §3).
//
// Two routes. The proxy's heartbeat, behind the proxy key: each proxy that runs with
// PROXY_ID reports its region, its public address and its load every few seconds, and the
// reservation paths bind new placements to the least loaded healthy one of their region.
// And the fleet read, behind the matchmaker key: "which proxies are in region R and how
// loaded are they", which region-aware matchmaking and latency probes build on.
package api

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/otomo-live/otomo/services/allocator/internal/pool"
	"github.com/otomo-live/otomo/services/allocator/internal/servicekey"
)

// ProxyStore is the slice of the registry the proxy routes need. pool.Pool satisfies it.
type ProxyStore interface {
	ProxyHeartbeat(ctx context.Context, r pool.ProxyReport) error
	Proxies(ctx context.Context, region string) ([]pool.ProxyInfo, error)
}

var _ ProxyStore = (*pool.Pool)(nil)

// maxProxyBodyBytes bounds a proxy heartbeat, a handful of short fields.
const maxProxyBodyBytes = 4 << 10

// proxyRoutes are the registry's routes. A nil store mounts none.
func proxyRoutes(proxies ProxyStore, log *slog.Logger) []Route {
	if proxies == nil {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	return []Route{
		{Pattern: "POST /internal/proxies/heartbeat", Role: servicekey.RoleProxy, Handler: handleProxyHeartbeat(proxies, log)},
		{Pattern: "GET /internal/proxies", Role: servicekey.RoleMatchmaker, Handler: handleListProxies(proxies, log)},
	}
}

// proxyHeartbeatAnswer is empty today; it is an object so the Allocator can tell a proxy
// something later without a new route.
type proxyHeartbeatAnswer struct{}

func handleProxyHeartbeat(proxies ProxyStore, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req pool.ProxyReport
		if !decodeBodyLimit(w, r, &req, maxProxyBodyBytes) {
			return
		}
		if err := pool.ValidateProxyReport(req); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if err := proxies.ProxyHeartbeat(r.Context(), req); err != nil {
			log.ErrorContext(r.Context(), "proxy heartbeat failed", slog.Any("error", err),
				slog.String("proxy_id", req.ProxyID), slog.String("request_id", RequestID(r.Context())))
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		WriteJSON(w, http.StatusOK, proxyHeartbeatAnswer{})
	}
}

// proxiesAnswer is the fleet read. Proxies is never null.
type proxiesAnswer struct {
	Proxies []pool.ProxyInfo `json:"proxies"`
}

// handleListProxies answers GET /internal/proxies?region=R: every registered proxy of R (of
// every region without the parameter), least loaded first, each with whether a new
// placement may be bound to it.
func handleListProxies(proxies ProxyStore, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		region := r.URL.Query().Get("region")
		if region != "" && !pool.ValidRegion(region) {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "region must be 1-63 lowercase letters, digits and dashes")
			return
		}
		list, err := proxies.Proxies(r.Context(), region)
		if err != nil {
			log.ErrorContext(r.Context(), "listing proxies failed", slog.Any("error", err),
				slog.String("request_id", RequestID(r.Context())))
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		if list == nil {
			list = []pool.ProxyInfo{}
		}
		WriteJSON(w, http.StatusOK, proxiesAnswer{Proxies: list})
	}
}
