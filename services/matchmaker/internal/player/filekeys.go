package player

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MicahParks/keyfunc/v3"
)

// fileInterval is how often the JWKS file is re-stat'ed (01-auth §5.2). Auth writes the file
// once at boot and again when it rotates its key, so a stat every half minute is enough and
// costs nothing.
const fileInterval = 30 * time.Second

// fileKeys keeps one JWKS file and the last good key set read from it. The file is the trust
// root: nothing is fetched over the network, so a container that answers as auth:8080 cannot add
// a key. Safe for concurrent use — verifiers read through keyfunc while reload runs on its own
// goroutine.
type fileKeys struct {
	path     string
	interval time.Duration

	kf atomic.Pointer[keyfunc.Keyfunc]

	mu        sync.Mutex // serialises reload and guards the two fields below
	seen      fileState  // the file state of the last reload attempt
	attempted bool
}

// fileState is what a stat says about the file; a change triggers a reload.
type fileState struct {
	missing bool
	modTime time.Time
	size    int64
}

// start loads the file now and then re-checks it every interval until ctx ends.
func (f *fileKeys) start(ctx context.Context) {
	f.reload(ctx)
	go func() {
		interval := f.interval
		if interval <= 0 {
			interval = fileInterval
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				f.reload(ctx)
			}
		}
	}()
}

// ready reports whether a key set has ever loaded. A later failed reload keeps the set, so it
// keeps the loader ready.
func (f *fileKeys) ready() bool { return f.kf.Load() != nil }

// keyfunc returns the last good key set, or nil before the first successful load. A nil here is
// what makes every token a 401 until Auth has written its file.
func (f *fileKeys) keyfunc() keyfunc.Keyfunc {
	if built := f.kf.Load(); built != nil {
		return *built
	}
	return nil
}

// reload checks the file once and, when its state changed since the last attempt, reads and
// parses it. A missing or unparseable file never blanks the set: the last good one stays in
// force, and one warning is logged per file state rather than per interval.
func (f *fileKeys) reload(ctx context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	var st fileState
	info, statErr := os.Stat(f.path)
	if statErr != nil {
		st = fileState{missing: true}
	} else {
		st = fileState{modTime: info.ModTime(), size: info.Size()}
	}
	if f.attempted && st == f.seen {
		return false
	}
	if statErr != nil {
		f.attempted, f.seen = true, st
		slog.WarnContext(ctx, "the player jwks file is not readable; keeping the last good key set",
			"path", f.path, "err", statErr)
		return false
	}

	raw, err := os.ReadFile(f.path)
	if err != nil {
		f.attempted, f.seen = true, st
		slog.WarnContext(ctx, "the player jwks file cannot be read; keeping the last good key set",
			"path", f.path, "err", err)
		return false
	}
	built, err := keyfunc.NewJWKSetJSON(raw)
	if err != nil {
		f.attempted, f.seen = true, st
		slog.WarnContext(ctx, "the player jwks file is not a usable key set; keeping the last good one",
			"path", f.path, "err", err)
		return false
	}
	f.attempted, f.seen = true, st
	f.kf.Store(&built)
	slog.InfoContext(ctx, "player jwks loaded", "path", f.path, "bytes", len(raw))
	return true
}
