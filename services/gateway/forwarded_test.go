package main

import (
	"net/http"
	"testing"
)

// sendAuth sends one request to the /auth/ route with the given forwarding headers and
// returns the headers the auth upstream received.
func (gw *testGW) sendAuth(t *testing.T, header http.Header) http.Header {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, gw.url+"/auth/anonymous", nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := gw.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /auth/anonymous = %d, want the upstream's 200", resp.StatusCode)
	}
	return *gw.upstreamHeader.Load()
}

// G3 and 01-auth R25: the /auth/ route forwards exactly the client address the gateway
// resolved, the one its login rate limiter keys on. From the trusted edge that is the
// edge's rightmost X-Forwarded-For entry; from anyone else it is the socket peer, and
// whatever the client claimed about itself, in any of the three headers, is dropped.
// Without SetForwarded a forged header would reach Auth with the peer appended, and
// Auth's creation quota would be charged to the forgery.
func TestTheAuthRouteForwardsTheAddressTheGatewayResolved(t *testing.T) {
	t.Run("from the trusted edge", func(t *testing.T) {
		// The test client connects from 127.0.0.1, which plays the edge here.
		gw := buildTestGW(t, map[string]string{"GATEWAY_TRUSTED_PROXIES": "127.0.0.1,::1"})
		got := gw.sendAuth(t, http.Header{"X-Forwarded-For": {"198.51.100.7, 203.0.113.9"}})
		if xff := got.Values("X-Forwarded-For"); len(xff) != 1 || xff[0] != "203.0.113.9" {
			t.Errorf("auth received X-Forwarded-For %q, want exactly the resolved client 203.0.113.9", xff)
		}
		if got.Get("X-Forwarded-Proto") != "http" {
			t.Errorf("X-Forwarded-Proto = %q, want http", got.Get("X-Forwarded-Proto"))
		}
	})

	t.Run("from an untrusted peer forging every header", func(t *testing.T) {
		gw := buildTestGW(t, nil)
		got := gw.sendAuth(t, http.Header{
			"X-Forwarded-For": {"1.2.3.4"},
			"X-Real-Ip":       {"1.2.3.4"},
			"Forwarded":       {"for=1.2.3.4"},
		})
		if xff := got.Values("X-Forwarded-For"); len(xff) != 1 || (xff[0] != "127.0.0.1" && xff[0] != "::1") {
			t.Errorf("auth received X-Forwarded-For %q, want only the socket peer", xff)
		}
		if got.Get("X-Real-Ip") != "" || got.Get("Forwarded") != "" {
			t.Errorf("a client-supplied address header reached auth: X-Real-Ip %q, Forwarded %q",
				got.Get("X-Real-Ip"), got.Get("Forwarded"))
		}
	})

	// The account-scoped routes behind /auth/ verify the bearer in Auth, so the
	// gateway passes it through on this public route.
	t.Run("the bearer reaches auth", func(t *testing.T) {
		gw := buildTestGW(t, nil)
		got := gw.sendAuth(t, http.Header{"Authorization": {"Bearer abc"}})
		if got.Get("Authorization") != "Bearer abc" {
			t.Errorf("Authorization at auth = %q, want it passed through", got.Get("Authorization"))
		}
	})
}

// The forwarded address and the login rate limiter's key are one value: two clients the
// edge names differently get a login bucket each, even though both arrive from the edge.
func TestTheLoginLimiterKeysOnTheForwardedClient(t *testing.T) {
	gw := buildTestGW(t, map[string]string{
		"GATEWAY_TRUSTED_PROXIES":        "127.0.0.1,::1",
		"GATEWAY_LOGIN_RATE_LIMIT_RPS":   "1",
		"GATEWAY_LOGIN_RATE_LIMIT_BURST": "1",
	})
	gw.sendAuth(t, http.Header{"X-Forwarded-For": {"203.0.113.10"}})
	gw.sendAuth(t, http.Header{"X-Forwarded-For": {"203.0.113.11"}})

	req, err := http.NewRequest(http.MethodPost, gw.url+"/auth/anonymous", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	resp, err := gw.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("a second login for 203.0.113.10 = %d, want 429 from its own bucket", resp.StatusCode)
	}
}
