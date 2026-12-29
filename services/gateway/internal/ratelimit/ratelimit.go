package ratelimit

import (
	"context"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"gateway/gateway/internal/apierr"
	"gateway/gateway/internal/sharedlimit"
)

type entry struct {
	limiter  *rate.Limiter
	lastSeen atomic.Int64 // UnixNano
}

// Limiter is a per-IP token-bucket rate limiter backed by a sync.Map. A
// background sweeper (StartSweeper) evicts entries idle longer than the
// configured maximum idle age.
//
// In-process by default. Share moves the buckets to Valkey so the limit holds across
// every copy of the gateway; the in-process buckets then serve only while Valkey
// cannot answer (design/38-replica-audit.md §4).
type Limiter struct {
	rps   rate.Limit
	burst int
	ips   sync.Map // map[string]*entry

	shared *sharedlimit.Shared // nil: in-process only
	bucket sharedlimit.Bucket

	// The key is the client IP resolved by internal/clientip from the peer,
	// controlled by GATEWAY_TRUSTED_PROXIES. That middleware runs outermost and
	// rewrites RemoteAddr only for trusted peers, deleting X-Forwarded-For
	// afterwards, so this limiter never reads the raw header and a client
	// cannot choose its own bucket.
}

// New creates a rate limiter with the given requests-per-second and burst.
func New(rps int, burst int) *Limiter {
	return &Limiter{
		rps:   rate.Limit(rps),
		burst: burst,
	}
}

// Share keeps this limiter's buckets in s, with the same rate and burst; idle is how
// long an untouched bucket lives there (the sweeper's idle age). While s cannot answer,
// the in-process buckets decide, so a Valkey outage never admits a request that the
// local limit would refuse.
func (l *Limiter) Share(s *sharedlimit.Shared, idle time.Duration) {
	l.shared = s
	l.bucket = sharedlimit.Bucket{Burst: float64(l.burst), PerSecond: float64(l.rps), IdleTTL: idle}
}

// StartSweeper starts a background goroutine that evicts entries idle longer
// than maxIdleAge. It ticks every sweepInterval and stops when ctx is cancelled.
func (l *Limiter) StartSweeper(ctx context.Context, sweepInterval, maxIdleAge time.Duration) {
	go func() {
		ticker := time.NewTicker(sweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				l.ips.Range(func(key, value any) bool {
					e := value.(*entry)
					if now.Sub(time.Unix(0, e.lastSeen.Load())) > maxIdleAge {
						l.ips.Delete(key)
					}
					return true
				})
			}
		}
	}()
}

// Wrap returns middleware that enforces the rate limit on the resolved client
// IP in RemoteAddr (port stripped); internal/clientip writes that value for
// requests from a trusted proxy and leaves the peer address otherwise. 429
// responses go through apierr in the COM-5 shape.
func (l *Limiter) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := clientIP(r)
		if l.shared != nil {
			if wait, ok := l.shared.Take(r.Context(), ip, l.bucket, 1, true); ok {
				if wait > 0 {
					apierr.WriteError(w, r, http.StatusTooManyRequests,
						"rate_limit_exceeded", "too many requests")
					return
				}
				next.ServeHTTP(w, r)
				return
			}
		}
		lim := l.limiterFor(ip)
		if !lim.Allow() {
			apierr.WriteError(w, r, http.StatusTooManyRequests,
				"rate_limit_exceeded", "too many requests")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (l *Limiter) limiterFor(ip string) *rate.Limiter {
	now := time.Now().UnixNano()
	if v, ok := l.ips.Load(ip); ok {
		e := v.(*entry)
		e.lastSeen.Store(now)
		return e.limiter
	}
	lim := rate.NewLimiter(l.rps, l.burst)
	e := &entry{limiter: lim}
	e.lastSeen.Store(now)
	actual, _ := l.ips.LoadOrStore(ip, e)
	return actual.(*entry).limiter
}

// clientIP extracts the IP from RemoteAddr with the port stripped.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
