package authn

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/apierr"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/obslog"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// Agent hand-off tokens (admin-auth's POST /api/admin/auth/cli-tokens) are ordinary
// staff tokens with a `cli: true` claim. They verify here with the same keys, issuer
// and audience, and the route's role bar is applied to their roles claim exactly as to
// a browser token. What a browser token does not need and a CLI token does is a
// liveness check: it lives up to 8 h, cannot be refreshed, and can be revoked or
// out-ranked by a demotion of its owner. So after the local verification passes, the
// edge asks admin-auth's GET /admin-auth/me — which re-reads the token's row and its
// owner — and admits the token only on a 200.
//
// This is the one exception to "Gateway never calls Auth to ask whether a token is
// still valid" (06-auth-identity-contract.md §1), and it is scoped to tokens that opt
// into it by carrying the claim: browser tokens are untouched. Answers are cached per
// token for CLICacheTTL, so a revocation or demotion takes effect at the edge within
// that window and admin-auth sees at most one check per token per window. A check that
// cannot be made fails closed (503 token_check_unavailable): an unverifiable agent
// token is refused rather than trusted.

// CLI refusal reasons. token_revoked and role_changed come from admin-auth's answer;
// token_check_unavailable is the edge's own when admin-auth cannot be asked.
const (
	reasonCLIRevoked     = "token_revoked"
	reasonCLIRoleChanged = "role_changed"
	reasonCLIUnavailable = "token_check_unavailable"
)

// RequireGroupWithCLICheck is RequireGroup that also asks cli whether an agent
// hand-off token (claim cli:true) is still live. A nil cli refuses every CLI token with
// token_check_unavailable, so an edge with no way to check one fails closed instead of
// trusting it for its whole lifetime.
//
// It wraps RequireGroup rather than changing it because middleware.go and claims.go are
// kept identical to services/gateway's copies (ci/scripts/shared-package-drift.sh). The
// order is the same as if it were inline: the token is verified and role-checked first,
// then a CLI token is checked, then the route's handler runs.
func RequireGroupWithCLICheck(reg *Registry, issuers map[router.Group]Issuer, clockSkew time.Duration, cli CLIChecker) Middleware {
	base := RequireGroup(reg, issuers, clockSkew)
	return func(route router.Route, next http.Handler) http.Handler {
		if route.Group == router.GroupPublic {
			return base(route, next)
		}
		gated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims := ClaimsFrom(r.Context())
			if claims == nil || !claims.CLI {
				next.ServeHTTP(w, r)
				return
			}
			reason := reasonCLIUnavailable
			if cli != nil {
				reason = cli.Check(r.Context(), bearerToken(r))
			}
			if reason == "" {
				next.ServeHTTP(w, r)
				return
			}
			obslog.TokenRejected.WithLabelValues(reason, route.Group.String()).Inc()
			obslog.SetReason(r.Context(), reason)
			status := http.StatusUnauthorized
			if reason == reasonCLIUnavailable {
				status = http.StatusServiceUnavailable
			}
			apierr.WriteError(w, r, status, reason, cliMessageFor(reason))
		})
		return base(route, gated)
	}
}

// cliMessageFor is messageFor for the CLI refusal reasons.
func cliMessageFor(reason string) string {
	switch reason {
	case reasonCLIRevoked:
		return "this agent token was revoked or has expired; mint a new one in the admin UI"
	case reasonCLIRoleChanged:
		return "the token's owner no longer holds the role it was minted with; mint a new one in the admin UI"
	case reasonCLIUnavailable:
		return "the agent token could not be checked right now; try again shortly"
	default:
		return messageFor(reason)
	}
}

// CLICacheTTL is how long one admin-auth answer about a CLI token is reused.
const CLICacheTTL = 30 * time.Second

// cliCacheMax bounds the cache; past it, expired entries are swept and, if that is not
// enough, the cache is reset. Agent tokens are few, so this is a guard, not a tuning knob.
const cliCacheMax = 4096

// CLIChecker answers whether a verified CLI token is still usable.
type CLIChecker interface {
	// Check returns "" when the token may be used, or a rejection reason.
	Check(ctx context.Context, rawToken string) string
}

// HTTPCLIChecker asks admin-auth's /admin-auth/me.
type HTTPCLIChecker struct {
	MeURL  string
	Client *http.Client
	TTL    time.Duration
	Now    func() time.Time

	mu    sync.Mutex
	cache map[[32]byte]cliEntry
}

type cliEntry struct {
	reason string
	until  time.Time
}

// NewHTTPCLIChecker builds a checker against admin-auth's base URL.
func NewHTTPCLIChecker(adminAuth *url.URL) *HTTPCLIChecker {
	me := adminAuth.JoinPath("/admin-auth/me")
	return &HTTPCLIChecker{
		MeURL:  me.String(),
		Client: &http.Client{Timeout: 3 * time.Second},
		TTL:    CLICacheTTL,
	}
}

func (c *HTTPCLIChecker) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Check implements CLIChecker.
func (c *HTTPCLIChecker) Check(ctx context.Context, raw string) string {
	key := sha256.Sum256([]byte(raw))
	now := c.now()
	c.mu.Lock()
	if e, ok := c.cache[key]; ok && now.Before(e.until) {
		c.mu.Unlock()
		return e.reason
	}
	c.mu.Unlock()

	reason, cacheable := c.ask(ctx, raw)
	if cacheable {
		c.mu.Lock()
		if c.cache == nil {
			c.cache = make(map[[32]byte]cliEntry)
		}
		if len(c.cache) >= cliCacheMax {
			for k, e := range c.cache {
				if !now.Before(e.until) {
					delete(c.cache, k)
				}
			}
			if len(c.cache) >= cliCacheMax {
				c.cache = make(map[[32]byte]cliEntry)
			}
		}
		ttl := c.TTL
		if ttl <= 0 {
			ttl = CLICacheTTL
		}
		c.cache[key] = cliEntry{reason: reason, until: now.Add(ttl)}
		c.mu.Unlock()
	}
	return reason
}

// ask makes one request. It reports whether the answer is cacheable: a definite yes or
// no is, a transport failure or a 5xx is not, so the next request asks again.
func (c *HTTPCLIChecker) ask(ctx context.Context, raw string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.MeURL, nil)
	if err != nil {
		return reasonCLIUnavailable, false
	}
	req.Header.Set("Authorization", "Bearer "+raw)
	req.Header.Set("Accept", "application/json")
	client := c.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return reasonCLIUnavailable, false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	switch {
	case resp.StatusCode == http.StatusOK:
		return "", true
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(body, &env)
		switch env.Error.Code {
		case reasonCLIRevoked, reasonCLIRoleChanged, reasonExpired:
			return env.Error.Code, true
		default:
			return reasonInvalidToken, true
		}
	default:
		return reasonCLIUnavailable, false
	}
}
