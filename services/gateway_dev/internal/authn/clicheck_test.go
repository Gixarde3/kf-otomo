package authn

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPCLICheckerCachesAnswersForTheWindow(t *testing.T) {
	var hits atomic.Int64
	var revoked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Authorization") != "Bearer tok" || r.URL.Path != "/admin-auth/me" {
			t.Errorf("unexpected request %s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if revoked.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":"token_revoked"}}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL)
	c := NewHTTPCLIChecker(base)
	now := time.Unix(1_800_000_000, 0)
	c.Now = func() time.Time { return now }

	ctx := context.Background()
	if got := c.Check(ctx, "tok"); got != "" {
		t.Fatalf("live token: %q", got)
	}
	revoked.Store(true)
	if got := c.Check(ctx, "tok"); got != "" || hits.Load() != 1 {
		t.Fatalf("within the window the cached yes is reused: %q, hits %d", got, hits.Load())
	}
	now = now.Add(CLICacheTTL)
	if got := c.Check(ctx, "tok"); got != reasonCLIRevoked {
		t.Fatalf("after the window a revocation is seen: %q", got)
	}
	if got := c.Check(ctx, "tok"); got != reasonCLIRevoked || hits.Load() != 2 {
		t.Fatalf("the refusal is cached too: %q, hits %d", got, hits.Load())
	}
}

func TestHTTPCLICheckerUnknownRefusalIsInvalidToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`not json`))
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL)
	if got := NewHTTPCLIChecker(base).Check(context.Background(), "x"); got != reasonInvalidToken {
		t.Errorf("got %q, want invalid_token", got)
	}
	srv.Close()
	if got := NewHTTPCLIChecker(base).Check(context.Background(), "x"); got != reasonCLIUnavailable {
		t.Errorf("unreachable admin-auth: %q, want token_check_unavailable", got)
	}
}
