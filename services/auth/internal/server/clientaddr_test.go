package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// R25: the client address is the gateway's X-Forwarded-For only when the socket peer is
// a trusted proxy; otherwise it is the peer, and a client-supplied header is ignored.
// Either way the header does not reach the handlers.
func TestTheClientAddressTrustsForwardedForOnlyFromATrustedPeer(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("172.31.251.2/32"), netip.MustParsePrefix("fd00::/8")}
	for name, tc := range map[string]struct {
		peer, forwarded, want string
	}{
		"trusted peer, one entry":         {"172.31.251.2:40000", "203.0.113.5", "203.0.113.5"},
		"trusted peer, rightmost wins":    {"172.31.251.2:40000", "198.51.100.1, 203.0.113.5", "203.0.113.5"},
		"trusted peer, two header lines":  {"172.31.251.2:40000", "198.51.100.1\n203.0.113.6", "203.0.113.6"},
		"trusted peer, no header":         {"172.31.251.2:40000", "", "172.31.251.2"},
		"trusted peer, garbage header":    {"172.31.251.2:40000", "not-an-address", "172.31.251.2"},
		"trusted IPv6 peer":               {"[fd00::7]:443", "2001:db8::9", "2001:db8::9"},
		"untrusted peer forging a header": {"198.51.100.9:5000", "1.2.3.4", "198.51.100.9"},
		"untrusted peer, no header":       {"198.51.100.9:5000", "", "198.51.100.9"},
	} {
		var gotAddr, gotHeader string
		h := withClientAddress(trusted, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAddr, gotHeader = clientHost(r), r.Header.Get("X-Forwarded-For")
		}))
		r := httptest.NewRequest(http.MethodPost, "/auth/anonymous", nil)
		r.RemoteAddr = tc.peer
		for _, line := range splitLines(tc.forwarded) {
			r.Header.Add("X-Forwarded-For", line)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
		if gotAddr != tc.want {
			t.Errorf("%s: client address = %q, want %q", name, gotAddr, tc.want)
		}
		if gotHeader != "" {
			t.Errorf("%s: X-Forwarded-For %q reached the handler", name, gotHeader)
		}
	}
}

// With no trusted proxies (the default), every request is its socket peer.
func TestWithNoTrustedProxiesTheClientIsThePeer(t *testing.T) {
	var got string
	h := withClientAddress(nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = clientHost(r) }))
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.RemoteAddr = "172.31.251.2:40000"
	r.Header.Set("X-Forwarded-For", "203.0.113.5")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if got != "172.31.251.2" {
		t.Errorf("client = %q, want the peer", got)
	}
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func clientHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
