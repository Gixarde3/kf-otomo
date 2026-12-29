package rank

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

const testKey = "a-service-key-that-is-long-enough-0123456789"

// fakePatch serves a server manifest and its blobs the way Patch's internal listener does:
// behind the key, with an ETag, and 304 for a matching If-None-Match.
type fakePatch struct {
	mu       sync.Mutex
	manifest string
	blobs    map[string]string
	release  int
	*httptest.Server
}

func newFakePatch(t *testing.T) *fakePatch {
	t.Helper()
	f := &fakePatch{blobs: map[string]string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	f.publish(7, "") // a release that carries no session.rank
	return f
}

// publish makes release the channel head, with doc as its session.rank ("" for none).
func (f *fakePatch) publish(release int, doc string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	config := "{}"
	if doc != "" {
		sum := sha256.Sum256([]byte(doc))
		sha := hex.EncodeToString(sum[:])
		f.blobs[sha] = doc
		config = fmt.Sprintf(`{"session.rank":{"sha256":%q,"size":%d}}`, sha, len(doc))
	}
	f.manifest = fmt.Sprintf(`{"channel":"live","config":%s,"release_id":%d}`, config, release)
	f.release = release
}

func (f *fakePatch) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+testKey {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch path := r.URL.Path; {
	case path == "/internal/patch/server-manifest/live":
		sum := sha256.Sum256([]byte(f.manifest))
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set(ReleaseHeader, fmt.Sprint(f.release))
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = io.WriteString(w, f.manifest)
	case len(path) > len("/internal/patch/blob/"):
		doc, ok := f.blobs[path[len("/internal/patch/blob/"):]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, doc)
	default:
		http.NotFound(w, r)
	}
}

func testLoader(t *testing.T, f *fakePatch) *Loader {
	t.Helper()
	return NewLoader(LoaderConfig{
		PatchURL: f.URL,
		Channel:  "live",
		Key:      testKey,
		Interval: time.Hour,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
}

// TestLoaderStartsOnTheDefaults is the property that keeps the rank routes answering: a
// Session that has not polled yet, or one whose Patch key is unset, has a usable ladder.
func TestLoaderStartsOnTheDefaults(t *testing.T) {
	l := NewLoader(LoaderConfig{PatchURL: "http://127.0.0.1:1", Channel: "live", Key: testKey, Interval: time.Hour})
	if got := l.Current(); got == nil || got.LowestTier() != "bronze" || len(got.Tiers()) != 1 {
		t.Fatalf("a loader before its first poll is %+v, want the compiled-in defaults", got)
	}
}

// TestLoaderTakesThePublishedLadder is the whole point of the namespace: the thresholds in
// force are the ones in the release, not the ones in the binary.
func TestLoaderTakesThePublishedLadder(t *testing.T) {
	f := newFakePatch(t)
	l := testLoader(t, f)

	f.publish(8, ladder)
	if got := l.Poll(context.Background()); got != ResultLoaded {
		t.Fatalf("Poll() = %s, want %s", got, ResultLoaded)
	}
	table := l.Current()
	if len(table.Tiers()) != 3 || table.TierFor(1000) != "silver" || table.TierFor(2500) != "gold" {
		t.Errorf("the ladder in force is %+v, want the published three steps", table.Tiers())
	}
	if !table.KnowsRuleType("casual") {
		t.Errorf("rule types in force are %v, want the published ones", table.RuleTypes())
	}
}

// TestLoaderKeepsTheLastGoodLadder: a release with a broken document must not take the
// service's policy away. The ladder that was in force stays, as with session.rules.
func TestLoaderKeepsTheLastGoodLadder(t *testing.T) {
	f := newFakePatch(t)
	l := testLoader(t, f)

	f.publish(8, ladder)
	if got := l.Poll(context.Background()); got != ResultLoaded {
		t.Fatalf("Poll() = %s, want %s", got, ResultLoaded)
	}

	// A ladder whose first step is not zero: every parse fails on it.
	f.publish(9, `{"tiers":[{"key":"silver","min_points":100}]}`)
	if got := l.Poll(context.Background()); got != ResultRejected {
		t.Fatalf("Poll() = %s, want %s", got, ResultRejected)
	}
	if got := l.Current().TierFor(1000); got != "silver" {
		t.Errorf("TierFor(1000) = %q after a rejected document, want the last good ladder's silver", got)
	}
}

// TestLoaderReturnsToTheDefaultsWhenTheNamespaceIsDropped: a release that stops publishing
// session.rank puts the compiled-in policy back in force, rather than leaving a ladder no
// release claims.
func TestLoaderReturnsToTheDefaultsWhenTheNamespaceIsDropped(t *testing.T) {
	f := newFakePatch(t)
	l := testLoader(t, f)

	f.publish(8, ladder)
	if got := l.Poll(context.Background()); got != ResultLoaded {
		t.Fatalf("Poll() = %s, want %s", got, ResultLoaded)
	}

	f.publish(9, "")
	if got := l.Poll(context.Background()); got != ResultLoaded {
		t.Fatalf("Poll() after the namespace went away = %s, want %s", got, ResultLoaded)
	}
	if got := l.Current(); len(got.Tiers()) != 1 || got.LowestTier() != "bronze" {
		t.Errorf("the ladder in force is %+v, want the defaults", got.Tiers())
	}
}

// TestLoaderAsksAgainOnlyWhenTheManifestChanged: the second poll of an unchanged release is
// a 304 and fetches no blob, which is what keeps a per-instance poll cheap.
func TestLoaderAsksAgainOnlyWhenTheManifestChanged(t *testing.T) {
	f := newFakePatch(t)
	l := testLoader(t, f)

	f.publish(8, ladder)
	if got := l.Poll(context.Background()); got != ResultLoaded {
		t.Fatalf("first Poll() = %s, want %s", got, ResultLoaded)
	}
	if got := l.Poll(context.Background()); got != ResultNotModified {
		t.Errorf("second Poll() = %s, want %s", got, ResultNotModified)
	}
}
