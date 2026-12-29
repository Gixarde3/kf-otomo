package experiments

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakePatch serves a server manifest naming one experiments blob, or none.
type fakePatch struct {
	mu      sync.Mutex
	release int64
	doc     string // "" means the release carries no experiments document
}

func (f *fakePatch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer k" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	sum := sha256.Sum256([]byte(f.doc))
	sha := hex.EncodeToString(sum[:])
	switch r.URL.Path {
	case "/internal/patch/server-manifest/live":
		etag := fmt.Sprintf(`"%d-%s"`, f.release, sha)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		w.Header().Set(ReleaseHeader, fmt.Sprint(f.release))
		cfg := "{}"
		if f.doc != "" {
			cfg = fmt.Sprintf(`{%q:{"sha256":%q,"size":%d}}`, Namespace, sha, len(f.doc))
		}
		fmt.Fprintf(w, `{"release_id":%d,"config":%s}`, f.release, cfg)
	case "/internal/patch/blob/" + sha:
		fmt.Fprint(w, f.doc)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakePatch) set(release int64, doc string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.release, f.doc = release, doc
}

const oneExperiment = `{"experiments":[{"id":"tips","salt":"tips-salt-1","variants":[{"id":"control","weight":5000},{"id":"on","weight":5000}],
"starts_at":"2026-12-01T00:00:00Z","ends_at":"2026-12-29T00:00:00Z","metrics":["day1_retention"],
"minimum_detectable_effect":{"metric":"day1_retention","baseline":0.3,"absolute":0.05}}]}`

func TestLoaderFollowsTheRelease(t *testing.T) {
	patch := &fakePatch{}
	srv := httptest.NewServer(patch)
	defer srv.Close()
	l := NewLoader(LoaderConfig{PatchURL: srv.URL, Channel: "live", Key: "k", Interval: time.Hour})

	if got := l.Current(); got.ReleaseID != 0 || len(got.Doc.Experiments) != 0 {
		t.Fatalf("before a poll: %+v, want no experiments", got)
	}

	patch.set(7, oneExperiment)
	if r := l.Poll(t.Context()); r != ResultLoaded {
		t.Fatalf("Poll = %s, want loaded", r)
	}
	got := l.Current()
	if got.ReleaseID != 7 || len(got.Doc.Experiments) != 1 || got.Doc.Experiments[0].ID != "tips" {
		t.Fatalf("after release 7: %+v", got)
	}
	if r := l.Poll(t.Context()); r != ResultNotModified {
		t.Errorf("second poll = %s, want not_modified", r)
	}

	// The same document in a later release keeps the definitions and moves the release.
	patch.set(8, oneExperiment)
	l.Poll(t.Context())
	if got := l.Current(); got.ReleaseID != 8 || len(got.Doc.Experiments) != 1 {
		t.Errorf("after release 8: %+v, want the same definitions under release 8", got)
	}

	// A bad document keeps the last good definitions.
	patch.set(9, `{"experiments":"nope"}`)
	if r := l.Poll(t.Context()); r != ResultRejected {
		t.Errorf("bad document: Poll = %s, want rejected", r)
	}
	if got := l.Current(); len(got.Doc.Experiments) != 1 {
		t.Errorf("after a bad document: %+v, want the last good definitions", got)
	}

	// A release without the namespace serves none.
	patch.set(10, "")
	if r := l.Poll(t.Context()); r != ResultLoaded {
		t.Errorf("no document: Poll = %s, want loaded", r)
	}
	if got := l.Current(); got.ReleaseID != 10 || len(got.Doc.Experiments) != 0 {
		t.Errorf("after release 10: %+v, want none under release 10", got)
	}
}
