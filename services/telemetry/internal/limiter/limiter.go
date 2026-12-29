// Package limiter is the per-player rate limit and daily quota, kept in Valkey.
//
// The gateway limits per client address; that does not stop one account behind many addresses, and it
// charges every player on a shared address to one bucket. This is the second line: per player, keyed on
// the HMAC of the player id (never the id itself, so a Valkey dump says nothing about who).
//
// Two counters per scope, both fixed windows, both checked and charged in one Lua script so a request
// is charged or refused atomically:
//
//	rate   requests per minute          refused with Retry-After to the end of the minute
//	quota  units per UTC day            refused with Retry-After to the end of the day
//
// A unit is one event for batches and one report for crashes. The quota is charged for what was sent,
// not what was accepted, so a client cannot dodge it by sending garbage.
//
// It fails closed: if Valkey cannot answer, the request is refused with 503 and a Retry-After. The
// alternative, admitting the request, would turn a Valkey outage into an unmetered write path.
package limiter

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/valkey-io/valkey-go"
)

// Scope names what is being limited.
type Scope string

const (
	ScopeBatch Scope = "batch" // requests: one unit per batch, charged before the body is read
	// ScopeEvents is the per-player daily event quota. It is charged after the batch is parsed, with the number
	// of events in it, and has no per-minute limit of its own (the batch scope has it).
	ScopeEvents Scope = "events"
	ScopeCrash  Scope = "crash"
	// ScopeCrashGlobal is one budget for every player together, charged under the player "global". Per-player
	// limits mean little when accounts are free to make; this is the ceiling on what the service stores.
	ScopeCrashGlobal Scope = "crash_global"
)

// Limit is one scope's two budgets.
type Limit struct {
	RatePerMin int // requests per minute
	DailyQuota int // units per UTC day
}

// Verdict is the answer to one Allow.
type Verdict struct {
	OK         bool
	Reason     string        // "rate" or "quota" when !OK
	RetryAfter time.Duration // when !OK
}

// Limiter charges a player's budget.
type Limiter interface {
	Allow(ctx context.Context, scope Scope, player string, units int) (Verdict, error)
}

// ErrUnavailable wraps a backend failure.
var ErrUnavailable = errors.New("the rate limit store is unavailable")

// script: KEYS[1] rate counter, KEYS[2] quota counter. ARGV: rate limit, rate window seconds, units,
// quota limit, quota window seconds. Returns {0} when admitted, {1, ttl} for rate, {2, ttl} for quota.
// A refused request charges nothing.
const script = `
local r = tonumber(redis.call('GET', KEYS[1]) or '0')
if r + 1 > tonumber(ARGV[1]) then
  local t = redis.call('TTL', KEYS[1]); if t < 1 then t = tonumber(ARGV[2]) end
  return {1, t}
end
local q = tonumber(redis.call('GET', KEYS[2]) or '0')
if q + tonumber(ARGV[3]) > tonumber(ARGV[4]) then
  local t = redis.call('TTL', KEYS[2]); if t < 1 then t = tonumber(ARGV[5]) end
  return {2, t}
end
if redis.call('INCR', KEYS[1]) == 1 then redis.call('EXPIRE', KEYS[1], ARGV[2]) end
if redis.call('INCRBY', KEYS[2], ARGV[3]) == tonumber(ARGV[3]) then redis.call('EXPIRE', KEYS[2], ARGV[5]) end
return {0, 0}
`

// Valkey is the production Limiter.
type Valkey struct {
	client valkey.Client
	limits map[Scope]Limit
	now    func() time.Time
}

// NewValkey connects to url. limits must hold both scopes.
func NewValkey(url string, limits map[Scope]Limit) (*Valkey, error) {
	opt, err := valkey.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse TELEMETRY_VALKEY_URL: %w", err)
	}
	// A URL with ?master_set= names Valkey Sentinels (its host and every &addr=), which share
	// the servers' credentials: the client asks them for the primary and follows a failover
	// (design/46 §5).
	if opt.Sentinel.MasterSet != "" && opt.Sentinel.Password == "" {
		opt.Sentinel.Username, opt.Sentinel.Password = opt.Username, opt.Password
	}
	opt.DisableCache = true
	c, err := valkey.NewClient(opt)
	if err != nil {
		return nil, fmt.Errorf("open valkey: %w", err)
	}
	return &Valkey{client: c, limits: limits, now: time.Now}, nil
}

// Close releases the connection.
func (v *Valkey) Close() { v.client.Close() }

// Ping is the readiness probe.
func (v *Valkey) Ping(ctx context.Context) error {
	return v.client.Do(ctx, v.client.B().Ping().Build()).Error()
}

// Allow implements Limiter.
func (v *Valkey) Allow(ctx context.Context, scope Scope, player string, units int) (Verdict, error) {
	lim, ok := v.limits[scope]
	if !ok {
		return Verdict{}, fmt.Errorf("no limit configured for scope %q", scope)
	}
	now := v.now().UTC()
	// Both keys carry the player in a {hash tag}, so they hash to one slot: the client refuses a
	// multi-key command otherwise, and a clustered Valkey would too.
	minuteKey := "tel:{" + player + "}:" + string(scope) + ":r:" + strconv.FormatInt(now.Unix()/60, 10)
	dayKey := "tel:{" + player + "}:" + string(scope) + ":d:" + now.Format("20060102")
	minuteLeft := 60 - int(now.Unix()%60)
	dayLeft := int(time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC).Sub(now).Seconds()) + 1

	cmd := v.client.B().Eval().Script(script).Numkeys(2).Key(minuteKey, dayKey).
		Arg(strconv.Itoa(lim.RatePerMin), strconv.Itoa(minuteLeft+1), strconv.Itoa(units), strconv.Itoa(lim.DailyQuota), strconv.Itoa(dayLeft)).Build()
	res, err := v.client.Do(ctx, cmd).ToArray()
	if err != nil {
		return Verdict{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if len(res) != 2 {
		return Verdict{}, fmt.Errorf("%w: unexpected reply", ErrUnavailable)
	}
	code, _ := res[0].AsInt64()
	ttl, _ := res[1].AsInt64()
	switch code {
	case 0:
		return Verdict{OK: true}, nil
	case 1:
		return Verdict{Reason: "rate", RetryAfter: time.Duration(ttl) * time.Second}, nil
	default:
		return Verdict{Reason: "quota", RetryAfter: time.Duration(ttl) * time.Second}, nil
	}
}

// Memory is an in-process Limiter with the same semantics, for tests and for a developer's run without
// Valkey (never selected in a deployment: its counters are per process).
type Memory struct {
	mu     sync.Mutex
	limits map[Scope]Limit
	now    func() time.Time
	rate   map[string]int
	quota  map[string]int
}

// NewMemory returns a Memory limiter. now may be nil.
func NewMemory(limits map[Scope]Limit, now func() time.Time) *Memory {
	if now == nil {
		now = time.Now
	}
	return &Memory{limits: limits, now: now, rate: map[string]int{}, quota: map[string]int{}}
}

// Allow implements Limiter.
func (m *Memory) Allow(_ context.Context, scope Scope, player string, units int) (Verdict, error) {
	lim, ok := m.limits[scope]
	if !ok {
		return Verdict{}, fmt.Errorf("no limit configured for scope %q", scope)
	}
	now := m.now().UTC()
	rk := string(scope) + player + strconv.FormatInt(now.Unix()/60, 10)
	qk := string(scope) + player + now.Format("20060102")
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rate[rk]+1 > lim.RatePerMin {
		return Verdict{Reason: "rate", RetryAfter: time.Duration(60-now.Unix()%60) * time.Second}, nil
	}
	if m.quota[qk]+units > lim.DailyQuota {
		end := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		return Verdict{Reason: "quota", RetryAfter: end.Sub(now)}, nil
	}
	m.rate[rk]++
	m.quota[qk] += units
	return Verdict{OK: true}, nil
}
