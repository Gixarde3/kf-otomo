// The per-address limit on the routes that call an external provider (design/21 §7).
// Every Steam or Google request costs an outbound call, and Steam rate
// limits each publisher key, so these routes have a bucket of their own in Auth as well
// as at the gateway. Auth's is the looser one on purpose: it is the backstop for a
// request that bypasses the gateway.
//
// A refused request writes no audit row: it never became an attempt, and writing one
// would let a flood fill the table.

package api

import (
	"context"
	"encoding/hex"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/sharedlimit"
)

// maxLimiterKeys bounds the limiter's memory: past it, buckets that have refilled are
// dropped, since a full bucket is the same as no bucket.
const maxLimiterKeys = 100_000

// ProviderLimiter is a token bucket per client address. The zero value, and one with a
// rate of 0, allows everything.
//
// In-process by default. Share keeps the buckets in Valkey so the budget holds across
// every copy of Auth; while Valkey cannot answer, the in-process buckets decide, so an
// outage at worst multiplies the budget by the number of copies (the gateway's provider
// bucket still stands in front) and never removes it.
type ProviderLimiter struct {
	perSecond float64
	burst     float64

	mu      sync.Mutex
	buckets map[string]*bucket

	shared *sharedlimit.Shared // nil: in-process only
}

type bucket struct {
	tokens float64
	at     time.Time
}

// NewProviderLimiter allows perMinute requests a minute per address, with bursts of
// burst. perMinute 0 turns the limit off.
func NewProviderLimiter(perMinute, burst int) *ProviderLimiter {
	if burst < 1 {
		burst = 1
	}
	return &ProviderLimiter{perSecond: float64(perMinute) / 60, burst: float64(burst), buckets: map[string]*bucket{}}
}

// Share keeps the buckets in s, with the same rate and burst.
func (l *ProviderLimiter) Share(s *sharedlimit.Shared) { l.shared = s }

// AllowShared is Allow through the shared buckets when there are any, and through the
// in-process ones when there are none or they cannot answer.
func (l *ProviderLimiter) AllowShared(ctx context.Context, key string, now time.Time) (bool, time.Duration) {
	if l == nil || l.perSecond <= 0 {
		return true, 0
	}
	if l.shared != nil {
		b := sharedlimit.Bucket{Burst: l.burst, PerSecond: l.perSecond, IdleTTL: time.Hour}
		if wait, ok := l.shared.Take(ctx, key, b, 1, true); ok {
			return wait == 0, wait
		}
	}
	return l.Allow(key, now)
}

// Allow takes one token from key's in-process bucket at now, or reports how long until
// one is free.
func (l *ProviderLimiter) Allow(key string, now time.Time) (bool, time.Duration) {
	if l == nil || l.perSecond <= 0 {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= maxLimiterKeys {
			l.dropFull(now)
		}
		b = &bucket{tokens: l.burst, at: now}
		l.buckets[key] = b
	}
	b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.at).Seconds()*l.perSecond)
	b.at = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.perSecond * float64(time.Second))
}

// dropFull removes every bucket that has refilled by now. Called with mu held.
func (l *ProviderLimiter) dropFull(now time.Time) {
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.at).Seconds()*l.perSecond >= l.burst {
			delete(l.buckets, k)
		}
	}
}

// LimitProvider wraps a sign-in or link route for method in the limiter, keyed on the
// HMAC of the client address, never the address. A refusal is 429 rate_limit_exceeded
// with Retry-After, the gateway's own code for the same condition.
func LimitProvider(l *ProviderLimiter, p *pepper.Pepper, method string, checks identity.Observer, next http.Handler) http.Handler {
	if l == nil || l.perSecond <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := hex.EncodeToString(hashOf(p, pepper.NamespaceIP, clientAddress(r)))
		ok, wait := l.AllowShared(r.Context(), key, time.Now())
		if !ok {
			if checks != nil {
				checks.ProviderCheck(method, identity.CheckRateLimited)
			}
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Max(1, math.Ceil(wait.Seconds())))))
			WriteError(w, r, http.StatusTooManyRequests, "rate_limit_exceeded", "too many requests")
			return
		}
		next.ServeHTTP(w, r)
	})
}
