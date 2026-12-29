package ext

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
	f.publish(7, "") // a release that carries no ext.session.player
	return f
}

// publish makes release the channel head, with doc as its ext.session.player ("" for none).
func (f *fakePatch) publish(release int, doc string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	config := "{}"
	if doc != "" {
		sum := sha256.Sum256([]byte(doc))
		sha := hex.EncodeToString(sum[:])
		f.blobs[sha] = doc
		config = fmt.Sprintf(`{%q:{"sha256":%q,"size":%d}}`, Namespace, sha, len(doc))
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

// TestLoaderStartsOnTheDefault is the property that keeps the ext route answering: a Session
// that has not polled yet, or one whose Patch key is unset, has a document — one that
// declares nothing.
func TestLoaderStartsOnTheDefault(t *testing.T) {
	l := NewLoader(LoaderConfig{PatchURL: "http://127.0.0.1:1", Channel: "live", Key: testKey, Interval: time.Hour})
	if l.Current() == nil {
		t.Fatal("a loader before its first poll has no document")
	}
	if err := l.Current().Validate([]byte(`{"elo":1}`)); err == nil {
		t.Fatal("a loader before its first poll accepted a non-empty value; the default must declare nothing")
	}
}

// TestLoaderTakesThePublishedDocument is the whole point of the namespace: the fields in
// force are the ones in the release, not the ones in the binary.
func TestLoaderTakesThePublishedDocument(t *testing.T) {
	f := newFakePatch(t)
	l := testLoader(t, f)

	f.publish(8, published)
	if got := l.Poll(context.Background()); got != ResultLoaded {
		t.Fatalf("Poll() = %s, want %s", got, ResultLoaded)
	}
	if err := l.Current().Validate([]byte(`{"elo":1200.5,"streak":2}`)); err != nil {
		t.Errorf("the published document refused a value it declares: %v", err)
	}
	if got := len(l.Current().Indexes()); got != 1 {
		t.Errorf("indexes in force = %d, want the published one", got)
	}
}

// TestLoaderKeepsTheLastGoodDocument: a rejected release leaves the previous schema in force,
// which is what makes a bad publish a no-op rather than an outage — and never a loosening,
// because the fallback is the last good document and not the default.
func TestLoaderKeepsTheLastGoodDocument(t *testing.T) {
	f := newFakePatch(t)
	l := testLoader(t, f)

	f.publish(8, published)
	if got := l.Poll(context.Background()); got != ResultLoaded {
		t.Fatalf("the first poll = %s, want %s", got, ResultLoaded)
	}
	// A document whose schema refuses the empty object: every player with no extensions
	// would be unreadable, so it cannot be used.
	f.publish(9, `{"schema":{"type":"object","required":["elo"],"properties":{"elo":{"type":"number"}}}}`)
	if got := l.Poll(context.Background()); got != ResultRejected {
		t.Fatalf("the poll of a bad document = %s, want %s", got, ResultRejected)
	}
	if err := l.Current().Validate([]byte(`{"elo":1}`)); err != nil {
		t.Errorf("the last good document is not in force: %v", err)
	}
}

// TestLoaderFallsBackToTheDefaultWhenTheReleaseDropsTheDocument: withdrawing the namespace
// withdraws the fields, and the next write is refused rather than accepted under the old
// schema.
func TestLoaderFallsBackToTheDefaultWhenTheReleaseDropsTheDocument(t *testing.T) {
	f := newFakePatch(t)
	l := testLoader(t, f)

	f.publish(8, published)
	if got := l.Poll(context.Background()); got != ResultLoaded {
		t.Fatalf("the first poll = %s, want %s", got, ResultLoaded)
	}
	f.publish(9, "")
	if got := l.Poll(context.Background()); got != ResultLoaded {
		t.Fatalf("the poll that withdrew the document = %s, want %s", got, ResultLoaded)
	}
	if err := l.Current().Validate([]byte(`{"elo":1}`)); err == nil {
		t.Error("a withdrawn document left its fields writable")
	}
}

// TestLoaderPollsOnceWhenNothingChanged is the 304 path: a release that has not moved costs
// one request, and the document in force is the same object.
func TestLoaderPollsOnceWhenNothingChanged(t *testing.T) {
	f := newFakePatch(t)
	l := testLoader(t, f)
	f.publish(8, published)
	if got := l.Poll(context.Background()); got != ResultLoaded {
		t.Fatalf("the first poll = %s, want %s", got, ResultLoaded)
	}
	before := l.Current()
	if got := l.Poll(context.Background()); got != ResultNotModified {
		t.Fatalf("the second poll = %s, want %s", got, ResultNotModified)
	}
	if l.Current() != before {
		t.Error("a 304 replaced the document in force")
	}
}

// TestLoaderAnnouncesEachChangeOnce is what index reconciliation hangs off: the hook runs when
// a document comes into force, not on every poll of an unchanged release.
func TestLoaderAnnouncesEachChangeOnce(t *testing.T) {
	f := newFakePatch(t)
	var mu sync.Mutex
	var seen []int
	l := NewLoader(LoaderConfig{
		PatchURL: f.URL, Channel: "live", Key: testKey, Interval: time.Hour,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnDocument: func(_ context.Context, d *Document) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, len(d.Indexes()))
		},
	})

	f.publish(8, published)
	l.Poll(context.Background())
	l.Poll(context.Background()) // 304: nothing changed, so nothing is announced
	f.publish(9, `{"schema":{"type":"object"},"indexes":[{"path":"a","type":"string"}]}`)
	l.Poll(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != 1 || seen[1] != 1 {
		t.Fatalf("announcements = %v, want two (the published document, then the second)", seen)
	}
}
