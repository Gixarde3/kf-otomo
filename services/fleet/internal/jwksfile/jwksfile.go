// Package jwksfile keeps a verification key set loaded from a JWKS file that Auth exports
// into a shared, read-only mount (plans/otomo/01-auth.md §5.2). The file is the trust root:
// nothing is fetched over the network, so a container that answers as auth:8080 cannot add a
// key.
//
// The file is read at start-up and re-stat'ed every interval; it is reloaded only when its
// modification time or size changes. A missing or unparseable file never blanks the set: the
// last good one stays in force and one warning is logged for that file state. A loader that
// has never loaded a set reports not ready, and its Keyfunc is nil, which callers treat as
// "reject every token".
//
// This is services/session/internal/jwksfile, copied rather than imported because internal
// packages cannot be shared across modules (design/00-common-stack.md COM-13's `platform`
// module is the eventual home for it).
package jwksfile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MicahParks/keyfunc/v3"
)

// DefaultInterval is how often the file is re-stat'ed (01-auth §5.2).
const DefaultInterval = 30 * time.Second

// Loader is one JWKS file and the last good key set read from it. Safe for concurrent use:
// verifiers read through Keyfunc while Reload runs on its own goroutine.
type Loader struct {
	path     string
	interval time.Duration
	log      *slog.Logger

	kf atomic.Pointer[keyfunc.Keyfunc]

	mu        sync.Mutex // serialises Reload and guards the two fields below
	seen      fileState  // the file state of the last reload attempt
	attempted bool
}

// fileState is what a stat says about the file; a change in it triggers a reload.
type fileState struct {
	missing bool
	modTime time.Time
	size    int64
}

// New returns a loader for path. interval <= 0 means DefaultInterval; a nil log means
// slog.Default.
func New(path string, interval time.Duration, log *slog.Logger) *Loader {
	if interval <= 0 {
		interval = DefaultInterval
	}
	if log == nil {
		log = slog.Default()
	}
	return &Loader{path: path, interval: interval, log: log}
}

// Path is the file this loader reads, for readiness messages and logs.
func (l *Loader) Path() string { return l.path }

// Start loads the file now and then re-checks it every interval until ctx ends. It returns
// immediately.
func (l *Loader) Start(ctx context.Context) {
	l.Reload(ctx)
	go func() {
		t := time.NewTicker(l.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				l.Reload(ctx)
			}
		}
	}()
}

// Keyfunc returns the last good key set, or nil before the first successful load.
func (l *Loader) Keyfunc() keyfunc.Keyfunc {
	if kf := l.kf.Load(); kf != nil {
		return *kf
	}
	return nil
}

// Ready reports whether a key set has ever loaded. A later failed reload keeps the set, so it
// keeps the loader ready.
func (l *Loader) Ready() bool { return l.kf.Load() != nil }

// Reload checks the file once and, if its state changed since the last attempt, reads and
// parses it. It reports whether a new key set was installed.
func (l *Loader) Reload(ctx context.Context) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	var st fileState
	info, statErr := os.Stat(l.path)
	if statErr != nil {
		st = fileState{missing: true}
	} else {
		st = fileState{modTime: info.ModTime(), size: info.Size()}
	}
	if l.attempted && st == l.seen {
		return false
	}

	if statErr != nil {
		l.attempted, l.seen = true, st
		l.warnKept(ctx, "jwks file is not readable", statErr)
		return false
	}
	raw, err := os.ReadFile(l.path)
	if err != nil {
		// Not recorded as attempted: a read that failed for a transient reason is retried on
		// the next tick even if the stat has not changed.
		l.warnKept(ctx, "jwks file is not readable", err)
		return false
	}
	l.attempted, l.seen = true, st

	kf, ignored, err := Parse(raw)
	if len(ignored) > 0 {
		l.log.WarnContext(ctx, "jwks file: ignoring keys that are not kty OKP, crv Ed25519, alg EdDSA",
			slog.String("path", l.path), slog.String("ignored", strings.Join(ignored, ", ")))
	}
	if err != nil {
		l.warnKept(ctx, "jwks file is not a usable key set", err)
		return false
	}
	l.kf.Store(&kf)
	n := 0
	if keys, err := kf.Storage().KeyReadAll(ctx); err == nil {
		n = len(keys)
	}
	l.log.InfoContext(ctx, "jwks file loaded", slog.String("path", l.path), slog.Int("keys", n))
	return true
}

// warnKept logs the one warning for a failed reload. What happens next depends on whether
// anything has ever loaded, and the line says which.
func (l *Loader) warnKept(ctx context.Context, msg string, err error) {
	effect := "keeping the last good key set"
	if !l.Ready() {
		effect = "no key set has loaded yet; every token on this domain is rejected"
	}
	l.log.WarnContext(ctx, msg+"; "+effect, slog.String("path", l.path), slog.Any("error", err))
}

// errNoUsableKey is returned when a file parses but carries no key a player token could
// verify against.
var errNoUsableKey = errors.New("the file has no OKP/Ed25519/EdDSA key")

// Parse builds a key set from a JWK Set document, keeping only keys whose kty is "OKP", crv
// "Ed25519" and alg "EdDSA" (01-auth R2). ignored names each dropped key as
// "<kid> (<kty>/<alg>)". A document that is not a JWK Set, or keeps no key, is an error; a
// caller keeps its previous set in that case.
func Parse(raw []byte) (keyfunc.Keyfunc, []string, error) {
	var doc struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, fmt.Errorf("not a JWK Set: %w", err)
	}
	var keep []json.RawMessage
	var ignored []string
	for _, k := range doc.Keys {
		var h struct {
			Kty string `json:"kty"`
			Crv string `json:"crv"`
			Alg string `json:"alg"`
			Kid string `json:"kid"`
		}
		if err := json.Unmarshal(k, &h); err != nil {
			ignored = append(ignored, "(unparseable key)")
			continue
		}
		if h.Kty != "OKP" || h.Crv != "Ed25519" || h.Alg != "EdDSA" {
			ignored = append(ignored, fmt.Sprintf("%s (%s/%s)", h.Kid, h.Kty, h.Alg))
			continue
		}
		keep = append(keep, k)
	}
	if len(keep) == 0 {
		return nil, ignored, errNoUsableKey
	}
	filtered, err := json.Marshal(struct {
		Keys []json.RawMessage `json:"keys"`
	}{keep})
	if err != nil {
		return nil, ignored, err
	}
	kf, err := keyfunc.NewJWKSetJSON(filtered)
	if err != nil {
		return nil, ignored, fmt.Errorf("build key set: %w", err)
	}
	return kf, ignored, nil
}
