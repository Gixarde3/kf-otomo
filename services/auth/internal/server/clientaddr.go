// The client address (01-auth R25): who a request is from, for the creation quota and
// the login audit.

package server

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// withClientAddress rewrites r.RemoteAddr to the client the gateway named in
// X-Forwarded-For, but only when the socket peer is inside trusted (AUTH_TRUSTED_PROXIES,
// the gateway's address). From any other peer the header is a claim the client made
// about itself, and believing it would let one client spread its account creations over
// addresses it invented; so the peer is the client. The header is removed either way, so
// nothing below can trust it by mistake.
//
// The rightmost entry is the one the nearest trusted hop wrote: the gateway's /auth/
// route drops whatever the client sent and writes the address it resolved itself, which
// is the address its own login rate limiter keys on.
func withClientAddress(trusted []netip.Prefix, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		if forwarded == "" {
			next.ServeHTTP(w, r)
			return
		}
		clone := r.Clone(r.Context())
		clone.Header.Del("X-Forwarded-For")
		if peer, ok := peerAddr(r.RemoteAddr); ok && isTrusted(trusted, peer) {
			if client, ok := rightmost(forwarded); ok {
				clone.RemoteAddr = net.JoinHostPort(client.String(), "0")
			}
		}
		next.ServeHTTP(w, clone)
	})
}

func peerAddr(remoteAddr string) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}

func isTrusted(trusted []netip.Prefix, peer netip.Addr) bool {
	for _, p := range trusted {
		if p.Contains(peer) {
			return true
		}
	}
	return false
}

// rightmost returns the last non-empty entry of an X-Forwarded-For list, when it is an
// address.
func rightmost(list string) (netip.Addr, bool) {
	entries := strings.Split(list, ",")
	for i := len(entries) - 1; i >= 0; i-- {
		e := strings.TrimSpace(entries[i])
		if e == "" {
			continue
		}
		ip, err := netip.ParseAddr(e)
		if err != nil {
			return netip.Addr{}, false
		}
		return ip.Unmap(), true
	}
	return netip.Addr{}, false
}
