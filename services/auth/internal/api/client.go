// What the login audit knows about the caller: an address and a User-Agent, each kept
// only as an HMAC under the deployment pepper (01-auth §5.6).

package api

import (
	"net"
	"net/http"

	"github.com/otomo-live/otomo/services/auth/internal/pepper"
)

// clientAddress is the address the request came from: the socket peer, without its
// port.
func clientAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// hashOf is HMAC(pepper, namespace ":" value), or nil for an empty value, so a request
// with no User-Agent stores NULL rather than the hash of nothing.
func hashOf(p *pepper.Pepper, namespace, value string) []byte {
	if value == "" {
		return nil
	}
	return p.Derive(namespace, value)
}
