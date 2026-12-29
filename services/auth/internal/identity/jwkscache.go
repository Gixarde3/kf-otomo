// A provider's published signing keys, fetched over HTTPS and cached (design/21 §3.3).
//
// This is a second trust root next to Auth's own JWKS file, and it is kept apart from it
// on purpose: a key here verifies only that provider's ID tokens, never a player token,
// and the player JWKS never verifies a provider token. The URL is operator configuration
// (never taken from a request or from a token), the response is size-capped, redirects
// are refused, and a forged kid cannot make Auth hammer the provider: an unknown kid
// refetches at most once a minute.

package identity

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Bounds of the JWKS cache (design/21 §3.3).
const (
	minJWKSTTL        = time.Minute
	maxJWKSTTL        = 24 * time.Hour
	defaultJWKSTTL    = time.Hour
	jwksRefetchGap    = time.Minute
	maxJWKSBody       = 128 << 10
	maxJWKSKeys       = 32
	minRSAModulusBits = 2048
)

// Why a key could not be returned.
var (
	// ErrUnknownKey is a kid the provider's key set does not hold.
	ErrUnknownKey = errors.New("identity: no key with that kid")
	// ErrKeysUnavailable is a key set that could not be fetched and no fresh copy is held.
	ErrKeysUnavailable = errors.New("identity: the provider's keys could not be fetched")
)

// JWKSCache holds one provider's RSA signing keys.
//
// At most one fetch is ever in flight, and a new one starts at most once a minute whether
// or not the held keys are fresh, so a provider that is down or slow costs one call a
// minute and every other request is answered at once (503 for an expired set, an unknown
// kid for a fresh one). The fetch runs on its own deadline, not on the request that
// started it: a client hanging up neither cancels it nor burns the minute.
type JWKSCache struct {
	url     string
	client  *http.Client
	timeout time.Duration
	now     func() time.Time

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey
	expires   time.Time
	lastFetch time.Time
	inflight  *jwksFlight
}

type jwksFlight struct {
	done chan struct{}
	err  error
}

// NewJWKSCache returns a cache of the key set at url. client may be nil (a client that
// follows no redirects); timeout bounds each fetch.
func NewJWKSCache(url string, client *http.Client, timeout time.Duration) *JWKSCache {
	return &JWKSCache{url: url, client: noRedirectClient(client), timeout: timeout, now: time.Now}
}

// Key returns the key for kid, fetching or refetching the set when the cache is empty,
// expired, or does not hold the kid, subject to the once-a-minute limit above. A failed
// fetch keeps the held set, but only a still-fresh set may answer: an expired one stops
// verifying (a key the provider rotated out must stop working, design/21 §3.3).
func (c *JWKSCache) Key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	c.mu.Lock()
	now := c.now()
	fresh := c.keys != nil && now.Before(c.expires)
	if fresh {
		if k, ok := c.keys[kid]; ok {
			c.mu.Unlock()
			return k, nil
		}
	}
	f := c.inflight
	if f == nil {
		if !c.lastFetch.IsZero() && now.Sub(c.lastFetch) < jwksRefetchGap {
			c.mu.Unlock()
			if fresh {
				return nil, ErrUnknownKey // a forged or not-yet-published kid
			}
			return nil, ErrKeysUnavailable
		}
		f = &jwksFlight{done: make(chan struct{})}
		c.inflight = f
		c.lastFetch = now
		go c.runFetch(f, now)
	}
	c.mu.Unlock()

	select {
	case <-f.done:
	case <-ctx.Done():
		return nil, ErrKeysUnavailable
	}
	if f.err != nil {
		return nil, ErrKeysUnavailable
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if k, ok := c.keys[kid]; ok {
		return k, nil
	}
	return nil, ErrUnknownKey
}

// runFetch is the one fetch in flight. It owns its deadline (c.timeout) and replaces the
// held set only on success.
func (c *JWKSCache) runFetch(f *jwksFlight, now time.Time) {
	keys, ttl, err := c.fetch()
	c.mu.Lock()
	if err == nil {
		c.keys = keys
		c.expires = now.Add(ttl)
	}
	c.inflight = nil
	f.err = err
	c.mu.Unlock()
	close(f.done)
}

// fetch asks the provider for its key set.
func (c *JWKSCache) fetch() (map[string]*rsa.PublicKey, time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, errors.New("status")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBody+1))
	if err != nil || len(raw) > maxJWKSBody {
		return nil, 0, errors.New("body")
	}
	keys, err := parseRSAJWKS(raw)
	if err != nil {
		return nil, 0, err
	}
	return keys, jwksTTL(resp.Header.Get("Cache-Control")), nil
}

// jwksTTL reads max-age from a Cache-Control header, clamped to [1 minute, 24 hours],
// and defaults to an hour when there is none.
func jwksTTL(cacheControl string) time.Duration {
	for _, part := range strings.Split(cacheControl, ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		if v, ok := strings.CutPrefix(part, "max-age="); ok {
			secs, err := strconv.ParseInt(strings.Trim(v, `"`), 10, 64)
			if err != nil || secs < 0 {
				break
			}
			ttl := time.Duration(secs) * time.Second
			return min(max(ttl, minJWKSTTL), maxJWKSTTL)
		}
	}
	return defaultJWKSTTL
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// parseRSAJWKS keeps the usable RSA signature keys of a JWKS document. A key of another
// type, another purpose, another algorithm or under 2048 bits is skipped, not an error:
// providers publish other keys beside the ones that sign ID tokens. A document with no
// usable key is an error, so an empty answer never replaces a good set.
func parseRSAJWKS(raw []byte) (map[string]*rsa.PublicKey, error) {
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	out := map[string]*rsa.PublicKey{}
	for _, k := range doc.Keys {
		if len(out) >= maxJWKSKeys {
			break
		}
		if k.Kty != "RSA" || k.Kid == "" || (k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "RS256") {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		mod := new(big.Int).SetBytes(n)
		exp := new(big.Int).SetBytes(e)
		if mod.BitLen() < minRSAModulusBits || !exp.IsInt64() || exp.Int64() < 3 {
			continue
		}
		out[k.Kid] = &rsa.PublicKey{N: mod, E: int(exp.Int64())}
	}
	if len(out) == 0 {
		return nil, errors.New("no usable key")
	}
	return out, nil
}

// noRedirectClient returns c, or a fresh client, with redirects refused: a provider's
// token and key endpoints do not redirect, and following one would let a compromised
// endpoint steer Auth to another host.
func noRedirectClient(c *http.Client) *http.Client {
	if c == nil {
		return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	cp := *c
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}
