// Package sharedlimit keeps token buckets in Valkey, so a rate limit holds across every
// copy of a service instead of once per copy (design/38-replica-audit.md §4).
//
// It is the shared half of a limiter, never the whole of it. Each service keeps its own
// in-process limiter, which is what runs when no Valkey is configured (a single-host
// install changes nothing) and what the service falls back to when Valkey cannot answer.
// A Shared therefore answers "admitted", "refused for this long" or "ask your local
// limiter"; it never admits a request on a failure. Falling back to the local bucket is
// not failing open: each copy still enforces the full limit on what it sees, so during
// an outage a client gets at most N times its budget across N copies, and a single copy
// behaves exactly as before.
//
// The algorithm is the token bucket every in-process limiter here already uses
// (golang.org/x/time/rate in the gateways, a hand-written one in Auth and Admin-auth):
// burst tokens, refilled continuously at a fixed rate, a request costs one, and a check
// either takes the cost or reports how long until it would fit. Keeping the algorithm
// keeps the limits: the same RPS and burst settings mean the same thing in both modes.
// A fixed window would be cheaper but admits twice the limit across a window edge and
// would change what an existing burst setting allows.
//
// One Lua script reads, refills and charges a bucket, so two copies charging the same
// bucket at once cannot both spend its last token. The script reads the time from the
// Valkey server, not from the caller, so copies whose clocks disagree still agree on a
// bucket.
//
// This file is copied byte-for-byte into every service that uses it (gateway,
// gateway_dev, auth, admin_auth); ci/scripts/shared-package-drift.sh fails when the copies
// differ. It imports nothing from its service for that reason.
package sharedlimit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valkey-io/valkey-go"
)

// Bucket is the shape of one limit: Burst tokens at most, refilled at PerSecond.
// PerSecond 0 means no refill: the burst is all a client gets until its key expires,
// IdleTTL after its last charge (the in-process limiters' idle sweep).
type Bucket struct {
	Burst     float64
	PerSecond float64
	IdleTTL   time.Duration
}

// Store charges buckets atomically. Valkey is the production one; tests use a fake.
//
// Take charges cost to the bucket at key. With check set, a bucket that holds less than
// cost is not charged and the answer is how long until it would hold enough (always more
// than zero); without it the cost is taken regardless and the bucket may go below zero
// (the extra cost of a failed attempt). Zero means charged. An error means the store did
// not answer and nothing is known about the bucket.
type Store interface {
	Take(ctx context.Context, key string, b Bucket, cost float64, check bool) (time.Duration, error)
}

// ErrNotConnected is Take's error while the client has not connected yet.
var ErrNotConnected = errors.New("sharedlimit: valkey is not connected")

// take is the token bucket. The hash at KEYS[1] holds tok (tokens left) and at (the
// server time of the last charge, milliseconds). A missing hash is a full bucket, so the
// key expires once the bucket would have refilled: the same as no key.
//
// ARGV[1] burst, ARGV[2] tokens per second, ARGV[3] cost, ARGV[4] "1" to check,
// ARGV[5] the key's lifetime in milliseconds when there is no refill.
// Returns 0 when charged, or the milliseconds until the cost would fit.
const take = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local burst = tonumber(ARGV[1])
local rate = tonumber(ARGV[2]) / 1000
local cost = tonumber(ARGV[3])
local s = redis.call('HMGET', KEYS[1], 'tok', 'at')
local tok = tonumber(s[1]) or burst
local at = tonumber(s[2]) or now
if now > at then
  tok = math.min(burst, tok + (now - at) * rate)
end
if ARGV[4] == '1' and tok < cost then
  if rate <= 0 then
    local ttl = redis.call('PTTL', KEYS[1])
    if ttl < 1 then ttl = tonumber(ARGV[5]) end
    return ttl
  end
  return math.max(1, math.ceil((cost - tok) / rate))
end
tok = tok - cost
redis.call('HSET', KEYS[1], 'tok', string.format('%.17g', tok), 'at', string.format('%d', now))
local life = tonumber(ARGV[5])
if rate > 0 then
  life = math.ceil((burst - tok) / rate) + 1000
end
redis.call('PEXPIRE', KEYS[1], string.format('%d', life))
return 0
`

// Valkey is the Store on a Valkey server. Build it with Connect.
type Valkey struct {
	client atomic.Pointer[valkey.Client]
	lua    *valkey.Lua
	done   chan struct{}
	once   sync.Once
}

// ParseURL checks a Valkey URL without connecting, so a malformed setting fails at
// start-up as a configuration error. name is the variable it came from, for the message.
func ParseURL(name, url string) error {
	if _, err := valkey.ParseURL(url); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// ClientOptions parses a Valkey URL into client options. A URL with ?master_set=<name> names
// Sentinels rather than a server: its host and every &addr= are Sentinel addresses, and the
// client asks them which server is the primary of <name> and follows a failover
// (design/46 §5). The Sentinels share the servers' credentials (deploy/valkey/sentinel-entrypoint.sh),
// so the URL's user and password are used for both. A URL without master_set is a single
// server, as before.
func ClientOptions(url string) (valkey.ClientOption, error) {
	opt, err := valkey.ParseURL(url)
	if err != nil {
		return opt, err
	}
	if opt.Sentinel.MasterSet != "" && opt.Sentinel.Password == "" {
		opt.Sentinel.Username, opt.Sentinel.Password = opt.Username, opt.Password
	}
	return opt, nil
}

// Connect returns a Valkey store and connects it in the background, retrying with a
// growing delay (up to 30 seconds) until it succeeds or ctx ends. It never blocks and
// never fails on an unreachable server: until the first connection, Take returns
// ErrNotConnected and the caller uses its local limiter, so a service that limits through
// Valkey still starts while Valkey is down. logf, which may be nil, hears each failed
// attempt and the first success.
func Connect(ctx context.Context, url string, logf func(msg string, err error)) (*Valkey, error) {
	opt, err := ClientOptions(url)
	if err != nil {
		return nil, fmt.Errorf("sharedlimit: parse valkey url: %w", err)
	}
	opt.DisableCache = true
	v := &Valkey{lua: valkey.NewLuaScript(take), done: make(chan struct{})}
	go v.dial(ctx, opt, logf)
	return v, nil
}

// NewWithClient wraps a client that is already connected (tests, or a service that has
// one for something else).
func NewWithClient(c valkey.Client) *Valkey {
	v := &Valkey{lua: valkey.NewLuaScript(take), done: make(chan struct{})}
	v.client.Store(&c)
	v.once.Do(func() { close(v.done) })
	return v
}

func (v *Valkey) dial(ctx context.Context, opt valkey.ClientOption, logf func(string, error)) {
	delay := time.Second
	for {
		c, err := valkey.NewClient(opt)
		if err == nil {
			v.client.Store(&c)
			v.once.Do(func() { close(v.done) })
			if logf != nil {
				logf("sharedlimit: connected to valkey", nil)
			}
			return
		}
		if logf != nil {
			logf("sharedlimit: valkey connection failed; using the local limiter", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, 30*time.Second)
	}
}

// Connected is closed once the store has connected.
func (v *Valkey) Connected() <-chan struct{} { return v.done }

// Close releases the connection, if there is one.
func (v *Valkey) Close() {
	if c := v.client.Load(); c != nil {
		(*c).Close()
	}
}

// Take implements Store.
func (v *Valkey) Take(ctx context.Context, key string, b Bucket, cost float64, check bool) (time.Duration, error) {
	c := v.client.Load()
	if c == nil {
		return 0, ErrNotConnected
	}
	chk := "0"
	if check {
		chk = "1"
	}
	idle := b.IdleTTL
	if idle <= 0 {
		idle = 10 * time.Minute
	}
	ms, err := v.lua.Exec(ctx, *c, []string{key}, []string{
		strconv.FormatFloat(b.Burst, 'g', -1, 64),
		strconv.FormatFloat(math.Max(0, b.PerSecond), 'g', -1, 64),
		strconv.FormatFloat(cost, 'g', -1, 64),
		chk,
		strconv.FormatInt(idle.Milliseconds(), 10),
	}).AsInt64()
	if err != nil {
		return 0, fmt.Errorf("sharedlimit: take %s: %w", key, err)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// Shared charges buckets in a Store and says when the store could not answer. After a
// failure it stops asking the store for Cooldown, so an outage costs one timeout per
// cooldown rather than one per request.
type Shared struct {
	store    Store
	prefix   string
	timeout  time.Duration
	cooldown time.Duration
	now      func() time.Time
	onChange func(degraded bool, err error)

	downUntil atomic.Int64 // UnixNano; zero while healthy
	degraded  atomic.Bool
}

// Options tunes a Shared. The zero value is usable.
type Options struct {
	// Timeout bounds one call to the store. Default 100ms: Valkey answers in well under
	// a millisecond on the same network, so a slow answer is an outage.
	Timeout time.Duration
	// Cooldown is how long the local limiter is used after a failure before the store is
	// tried again. Default 2s.
	Cooldown time.Duration
	// OnChange hears each switch between the store and the local limiter (degraded true,
	// with the error that caused it) and back (false, nil). Use it to log and count.
	OnChange func(degraded bool, err error)
	// Now is the clock for the cooldown; nil is time.Now.
	Now func() time.Time
}

// New returns a Shared over store. prefix starts every key it charges, and names the
// service and the route class, so "rl:gateway:login:" + client and
// "rl:gateway:general:" + client are separate buckets.
func New(store Store, prefix string, o Options) *Shared {
	if o.Timeout <= 0 {
		o.Timeout = 100 * time.Millisecond
	}
	if o.Cooldown <= 0 {
		o.Cooldown = 2 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Shared{store: store, prefix: prefix, timeout: o.Timeout, cooldown: o.Cooldown, now: o.Now, onChange: o.OnChange}
}

// Take charges cost to client's bucket, as Store.Take does. answered is false when the
// store did not answer (or is cooling down after a failure): the caller must then decide
// with its local limiter, and wait means nothing.
func (s *Shared) Take(ctx context.Context, client string, b Bucket, cost float64, check bool) (wait time.Duration, answered bool) {
	if until := s.downUntil.Load(); until != 0 && s.now().UnixNano() < until {
		return 0, false
	}
	call, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	wait, err := s.store.Take(call, s.prefix+client, b, cost, check)
	if err != nil {
		if ctx.Err() != nil {
			// The request itself went away; that says nothing about the store.
			return 0, false
		}
		s.downUntil.Store(s.now().Add(s.cooldown).UnixNano())
		if s.degraded.CompareAndSwap(false, true) && s.onChange != nil {
			s.onChange(true, err)
		}
		return 0, false
	}
	s.downUntil.Store(0)
	if s.degraded.CompareAndSwap(true, false) && s.onChange != nil {
		s.onChange(false, nil)
	}
	return wait, true
}

// Degraded reports whether the last call fell back to the local limiter.
func (s *Shared) Degraded() bool { return s.degraded.Load() }
