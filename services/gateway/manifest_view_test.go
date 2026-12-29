package main

import (
	"net/http"
	"testing"
)

// TestManifestPlatformViewThroughTheGateway: a platform view is the manifest route with a
// query (design/03-patch-minimal.md §4b), not a new route, so it is held to exactly the
// manifest's issuer rules: live is public, dev and staging take a staff token and refuse
// a player token. The query reaches Patch untouched, because it is what selects the view.
func TestManifestPlatformViewThroughTheGateway(t *testing.T) {
	gw := buildTestGW(t, nil)

	for _, q := range []string{"?platform=windows", "?format=2", "?format=2&platform=linux"} {
		status, _, proxied := gw.doProxied(t, http.MethodGet, "/patch/v1/live/manifest"+q, "")
		if status != http.StatusOK || !proxied {
			t.Fatalf("live %s: status %d proxied %v", q, status, proxied)
		}
		if got := *gw.upstreamQuery.Load(); "?"+got != q {
			t.Fatalf("live %s reached Patch as ?%s", q, got)
		}
	}

	for _, ch := range []string{"dev", "staging"} {
		path := "/patch/v1/" + ch + "/manifest?platform=windows"
		if status, _, proxied := gw.doProxied(t, http.MethodGet, path, ""); status != http.StatusUnauthorized || proxied {
			t.Errorf("%s without a token: status %d proxied %v", path, status, proxied)
		}
		if status, _, proxied := gw.doProxied(t, http.MethodGet, path, gw.playerTok); status < 400 || proxied {
			t.Errorf("%s with a player token: status %d proxied %v", path, status, proxied)
		}
		if status, _, proxied := gw.doProxied(t, http.MethodGet, path, gw.staffTok); status != http.StatusOK || !proxied {
			t.Errorf("%s with a staff token: status %d proxied %v", path, status, proxied)
		}
	}
}
