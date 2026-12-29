package loadout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testKey = "test-service-key"

// fakePatch stands in for Patch's internal listener: the server manifest, with an ETag, and
// the blobs it names. A test changes what it publishes with publish and breaks it with the
// fields below.
type fakePatch struct {
	mu       sync.Mutex
	docs     map[string]string // Config namespace -> document text
	version  int               // bumped on every publish; the manifest's ETag
	manifest int               // manifest requests that were not answered 304
	notMod   int               // manifest requests answered 304
	blobs    int
	down     bool // answer every request 503
	corrupt  bool // serve blobs that do not match their hash
}

func (f *fakePatch) publish(ns, doc string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.docs == nil {
		f.docs = map[string]string{}
	}
	if doc == "" {
		delete(f.docs, ns)
	} else {
		f.docs[ns] = doc
	}
	f.version++
}

func (f *fakePatch) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func hashOf(doc string) string {
	sum := sha256.Sum256([]byte(doc))
	return hex.EncodeToString(sum[:])
}

func (f *fakePatch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testKey {
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/internal/patch/server-manifest/live":
		etag := fmt.Sprintf(`"m%d"`, f.version)
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			f.notMod++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		f.manifest++
		entries := make([]string, 0, len(f.docs))
		for ns, doc := range f.docs {
			entries = append(entries, fmt.Sprintf(`%q:{"sha256":%q,"size":%d}`, ns, hashOf(doc), len(doc)))
		}
		fmt.Fprintf(w, `{"release_id":%d,"config":{%s}}`, f.version, strings.Join(entries, ","))
	case strings.HasPrefix(r.URL.Path, "/internal/patch/blob/"):
		f.blobs++
		want := strings.TrimPrefix(r.URL.Path, "/internal/patch/blob/")
		for _, doc := range f.docs {
			if hashOf(doc) == want {
				if f.corrupt {
					doc += " "
				}
				io.WriteString(w, doc)
				return
			}
		}
		http.NotFound(w, r)
	default:
		http.NotFound(w, r)
	}
}

// newSource returns a PatchSource on a fakePatch. FreshFor is 0 so every call checks,
// unless a test sets it, and its clock is one the test moves.
func newSource(t *testing.T) (*PatchSource, *fakePatch, *time.Time) {
	t.Helper()
	f := &fakePatch{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	s := NewPatchSource(PatchConfig{
		PatchURL: srv.URL,
		Channel:  "live",
		Key:      testKey,
		Client:   srv.Client(),
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	s.freshFor = 0
	now := time.Now()
	s.now = func() time.Time { return now }
	return s, f, &now
}

func TestTheRulesAreReadFromPatch(t *testing.T) {
	s, f, _ := newSource(t)
	f.publish(Namespace, rulesJSON(1, map[int]string{1: gameV1}))

	r, err := s.Rules(t.Context())
	if err != nil || r.Active() != 1 {
		t.Fatalf("Rules() = %v, %v; want active version 1", r, err)
	}
}

func TestNoRulesPublishedMeansNoLoadout(t *testing.T) {
	s, f, _ := newSource(t)
	f.publish("session.rules", `{}`) // some other document, but no loadout rules

	if _, err := s.Rules(t.Context()); !errors.Is(err, ErrNotEnabled) {
		t.Fatalf("error = %v, want ErrNotEnabled", err)
	}
}

func TestAnUnreachablePatchMeansRulesUnavailable(t *testing.T) {
	s, f, _ := newSource(t)
	f.set(func() { f.down = true })

	if _, err := s.Rules(t.Context()); !errors.Is(err, ErrRulesUnavailable) {
		t.Fatalf("error = %v, want ErrRulesUnavailable", err)
	}
}

// The rule from the design: if the rules cannot be read at the moment of the save, the save
// is refused, even though Session read them a moment ago.
func TestThereIsNoFallbackToOlderRules(t *testing.T) {
	s, f, _ := newSource(t)
	f.publish(Namespace, rulesJSON(1, map[int]string{1: gameV1}))
	if _, err := s.Rules(t.Context()); err != nil {
		t.Fatal(err)
	}

	f.set(func() { f.down = true })
	if _, err := s.Rules(t.Context()); !errors.Is(err, ErrRulesUnavailable) {
		t.Fatalf("with Patch down: error = %v, want ErrRulesUnavailable", err)
	}

	f.set(func() { f.down = false })
	if _, err := s.Rules(t.Context()); err != nil {
		t.Fatalf("once Patch is back: %v", err)
	}
}

func TestAWrongServiceKeyMeansRulesUnavailable(t *testing.T) {
	s, f, _ := newSource(t)
	f.publish(Namespace, rulesJSON(1, map[int]string{1: gameV1}))
	s.key = "not-the-key"

	if _, err := s.Rules(t.Context()); !errors.Is(err, ErrRulesUnavailable) {
		t.Fatalf("error = %v, want ErrRulesUnavailable", err)
	}
}

func TestAnUnchangedReleaseCostsOneConditionalRequest(t *testing.T) {
	s, f, now := newSource(t)
	s.freshFor = time.Hour
	f.publish(Namespace, rulesJSON(1, map[int]string{1: gameV1}))

	for range 3 { // inside the freshness window: answered from memory
		if _, err := s.Rules(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if f.manifest != 1 || f.notMod != 0 {
		t.Fatalf("inside the window: manifest %d, 304s %d; want 1 and 0", f.manifest, f.notMod)
	}

	*now = now.Add(2 * time.Hour) // past it: asks again, gets 304, fetches nothing
	if _, err := s.Rules(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.manifest != 1 || f.notMod != 1 || f.blobs != 1 {
		t.Fatalf("after the window: manifest %d, 304s %d, blobs %d; want 1, 1, 1", f.manifest, f.notMod, f.blobs)
	}
}

// The point of the ticket: a game publishes version 2 through Config and Session uses it on
// the next save, with no change to Session and no restart.
func TestANewSchemaVersionPublishedThroughPatchIsUsedWithoutACodeChange(t *testing.T) {
	s, f, _ := newSource(t)
	v := NewValidator(s)
	v2Doc := []byte(`{"schema_version":2,"stats":{"mana":5}}`)

	f.publish(Namespace, rulesJSON(1, map[int]string{1: gameV1}))
	var unknown *UnknownVersionError
	if err := v.Validate(t.Context(), v2Doc); !errors.As(err, &unknown) {
		t.Fatalf("before version 2 is published: error = %v, want UnknownVersionError", err)
	}

	f.publish(Namespace, rulesJSON(2, map[int]string{1: gameV1, 2: gameV2}))
	if err := v.Validate(t.Context(), v2Doc); err != nil {
		t.Fatalf("after version 2 is published: %v", err)
	}
	if got, err := v.ActiveVersion(t.Context()); err != nil || got != 2 {
		t.Fatalf("ActiveVersion = %d, %v; want 2", got, err)
	}
}

func TestABadDocumentKeepsTheLastRulesThatParsed(t *testing.T) {
	s, f, _ := newSource(t)
	f.publish(Namespace, rulesJSON(1, map[int]string{1: gameV1}))
	if _, err := s.Rules(t.Context()); err != nil {
		t.Fatal(err)
	}

	f.publish(Namespace, `{"active_version":9,"versions":{}}`) // does not parse as rules
	r, err := s.Rules(t.Context())
	if err != nil || r.Active() != 1 {
		t.Fatalf("after a bad publish: %v, %v; want the version 1 rules to stay in force", r, err)
	}
}

func TestABadDocumentAtTheStartMeansRulesUnavailable(t *testing.T) {
	s, f, _ := newSource(t)
	f.publish(Namespace, `{"active_version":9,"versions":{}}`)

	for i := 0; i < 2; i++ { // the second call goes through the 304 path
		if _, err := s.Rules(t.Context()); !errors.Is(err, ErrRulesUnavailable) {
			t.Fatalf("call %d: error = %v, want ErrRulesUnavailable", i+1, err)
		}
	}
}

func TestADocumentThatDoesNotMatchItsHashIsNotUsed(t *testing.T) {
	s, f, _ := newSource(t)
	f.publish(Namespace, rulesJSON(1, map[int]string{1: gameV1}))
	f.set(func() { f.corrupt = true })

	if _, err := s.Rules(t.Context()); !errors.Is(err, ErrRulesUnavailable) {
		t.Fatalf("error = %v, want ErrRulesUnavailable", err)
	}
}

func TestARulesRequestThatCannotBeAnsweredInTimeIsRefused(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s, f, _ := newSource(t)
	f.publish(Namespace, rulesJSON(1, map[int]string{1: gameV1}))

	if _, err := s.Rules(ctx); !errors.Is(err, ErrRulesUnavailable) {
		t.Fatalf("error = %v, want ErrRulesUnavailable", err)
	}
}
