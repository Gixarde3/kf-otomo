package rules

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

const goodRules = `{
  "default_pool": "default",
  "pools": {
    "default": {"match_size": 8, "party_max_size": 4,
      "lobby": {"mode": ["standard", "practice"], "region": ["region_1"]},
      "transport": "otomo-udp", "meta": {"protocol": "enet"},
      "queue": {"expand_after_seconds": 30, "max_wait_seconds": 180, "expand_to": ["duo"]}},
    "duo": {"match_size": 2, "party_max_size": 2,
      "lobby": {"mode": ["standard", "practice"]},
      "transport": "otomo-udp",
      "queue": {"expand_after_seconds": 30, "max_wait_seconds": 60, "expand_to": []}}
  }
}`

var lobby = map[string][]string{"mode": {"standard", "practice"}, "region": {"region_1"}}

func TestParseReadsTheDocument(t *testing.T) {
	r, err := Parse([]byte(goodRules), lobby)
	if err != nil {
		t.Fatal(err)
	}
	def := r.Pools["default"]
	if r.DefaultPool != "default" || def.MatchSize != 8 || def.PartyMaxSize != 4 || def.Transport != "otomo-udp" ||
		def.ExpandAfter() != 30*time.Second || def.MaxWait() != 3*time.Minute || def.Queue.ExpandTo[0] != "duo" {
		t.Errorf("rules = %+v", r)
	}
}

// §8.1: everything a schema cannot say. Each case changes one thing in a good document.
func TestParseRefusesWhatASchemaCannotSay(t *testing.T) {
	cases := []struct{ name, from, to, want string }{
		{"default pool missing", `"default_pool": "default"`, `"default_pool": "nope"`, `default_pool "nope"`},
		{"party larger than its match", `"match_size": 2, "party_max_size": 2`, `"match_size": 2, "party_max_size": 3`, "party_max_size 3"},
		{"match size over 64", `"match_size": 8`, `"match_size": 65`, "match_size 65"},
		{"max wait under expand", `"expand_after_seconds": 30, "max_wait_seconds": 60`, `"expand_after_seconds": 90, "max_wait_seconds": 60`, "under expand_after_seconds"},
		{"expand to an unknown pool", `"expand_to": ["duo"]`, `"expand_to": ["trio"]`, `"trio"`},
		{"expand to itself", `"expand_to": ["duo"]`, `"expand_to": ["default"]`, "names itself"},
		{"expansion loops", `"expand_to": []`, `"expand_to": ["default"]`, "loops"},
		{"unknown lobby setting", `"mode": ["standard", "practice"], "region"`, `"mood": ["calm"], "region"`, `"mood"`},
		{"value session.rules forbids", `"region": ["region_1"]`, `"region": ["region_9"]`, `"region_9"`},
		{"no transport", `"transport": "otomo-udp", "meta"`, `"transport": "", "meta"`, "no transport"},
		{"an unknown field", `"default_pool"`, `"stray": 1, "default_pool"`, "stray"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc := strings.Replace(goodRules, c.from, c.to, 1)
			if doc == goodRules {
				t.Fatal("the case changed nothing")
			}
			if _, err := Parse([]byte(doc), lobby); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Parse = %v, want an error naming %s", err, c.want)
			}
		})
	}
}

// The document that ships is one the Matchmaker accepts, against the session.rules that
// ships beside it.
func TestTheSeededDocumentLoads(t *testing.T) {
	doc, err := os.ReadFile("../../../config/internal/seed/seed/matchmaking.rules/draft.json")
	if err != nil {
		t.Fatal(err)
	}
	session, err := os.ReadFile("../../../config/internal/seed/seed/session.rules/draft.json")
	if err != nil {
		t.Fatal(err)
	}
	settings, err := lobbySettings(session)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(doc, settings); err != nil {
		t.Fatal(err)
	}
}

func TestAcceptsIsAFilter(t *testing.T) {
	r, err := Parse([]byte(goodRules), lobby)
	if err != nil {
		t.Fatal(err)
	}
	def := r.Pools["default"]
	for key, want := range map[string]bool{
		"mode=practice&region=region_1": true,
		"mode=standard&region=region_1": true,
		"mode=unlisted&region=region_1": false,
		"mode=practice":                 false,
		"":                              false,
		"mode":                          false,
	} {
		if got := def.Accepts(key); got != want {
			t.Errorf("Accepts(%q) = %v, want %v", key, got, want)
		}
	}
}

// fakePatch serves a server manifest and blobs, as Patch's internal listener does.
type fakePatch struct {
	mu     sync.Mutex
	blobs  map[string][]byte
	config map[string]string // namespace to sha256
	id     int64
	down   bool
}

func newFakePatch() *fakePatch {
	return &fakePatch{blobs: map[string][]byte{}, config: map[string]string{}, id: 1}
}

func (f *fakePatch) publish(namespace, doc string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sum := sha256.Sum256([]byte(doc))
	sha := hex.EncodeToString(sum[:])
	f.blobs[sha] = []byte(doc)
	f.config[namespace] = sha
	f.id++
}

func (f *fakePatch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.down:
		w.WriteHeader(http.StatusServiceUnavailable)
	case r.Header.Get("Authorization") != "Bearer the-key":
		w.WriteHeader(http.StatusUnauthorized)
	case strings.HasPrefix(r.URL.Path, "/internal/patch/server-manifest/"):
		cfg := map[string]map[string]string{}
		for ns, sha := range f.config {
			cfg[ns] = map[string]string{"sha256": sha}
		}
		body, _ := json.Marshal(map[string]any{"release_id": f.id, "config": cfg})
		sum := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(sum[:]) + `"`
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_, _ = w.Write(body)
	case strings.HasPrefix(r.URL.Path, "/internal/patch/blob/"):
		doc, ok := f.blobs[strings.TrimPrefix(r.URL.Path, "/internal/patch/blob/")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(doc)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

const sessionRules = `{"lobby":{"settings":{"mode":{"allowed":["standard","practice"]},"region":{"allowed":["region_1"]}}}}`

func newLoader(t *testing.T) (*Loader, *fakePatch) {
	t.Helper()
	patch := newFakePatch()
	srv := httptest.NewServer(patch)
	t.Cleanup(srv.Close)
	return NewLoader(srv.URL, "live", "the-key", time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil))), patch
}

func TestLoaderLoadsAndThenHasNothingToDo(t *testing.T) {
	l, patch := newLoader(t)
	if l.Current() != nil {
		t.Fatal("rules before the first load")
	}
	patch.publish(sessionNamespace, sessionRules)
	patch.publish(Namespace, goodRules)

	if got := l.Poll(t.Context()); got != ResultLoaded {
		t.Fatalf("Poll = %s", got)
	}
	if l.Current() == nil || l.Current().Pools["default"].MatchSize != 8 {
		t.Fatalf("Current = %+v", l.Current())
	}
	if got := testutil.ToFloat64(l.release); got != 3 {
		t.Errorf("release = %v, want 3", got)
	}
	if got := l.Poll(t.Context()); got != ResultNotModified {
		t.Errorf("second Poll = %s", got)
	}
}

// A bad document, a torn blob or an outage all leave the last good rules in force.
func TestLoaderKeepsTheLastGoodRules(t *testing.T) {
	l, patch := newLoader(t)
	patch.publish(sessionNamespace, sessionRules)
	patch.publish(Namespace, goodRules)
	l.Poll(t.Context())
	good := l.Current()

	patch.publish(Namespace, `{"default_pool":"gone","pools":{}}`)
	if got := l.Poll(t.Context()); got != ResultRejected {
		t.Errorf("bad document = %s", got)
	}
	if l.Current() != good {
		t.Error("a bad document replaced the rules")
	}

	// The same bad release is not fetched and rejected again on every poll.
	if got := l.Poll(t.Context()); got != ResultNotModified {
		t.Errorf("the same bad release = %s", got)
	}

	patch.mu.Lock()
	patch.blobs[patch.config[Namespace]] = []byte(strings.Replace(goodRules, `"match_size": 8`, `"match_size": 6`, 1))
	patch.id++
	patch.mu.Unlock()
	// A good document under the wrong name is refused: only the hash can tell.
	if got := l.Poll(t.Context()); got != ResultRejected {
		t.Errorf("a blob that does not match its hash = %s", got)
	}

	patch.mu.Lock()
	patch.down = true
	patch.mu.Unlock()
	if got := l.Poll(t.Context()); got != ResultError {
		t.Errorf("outage = %s", got)
	}
	if l.Current() != good {
		t.Error("the rules moved")
	}
}

// A setting the release's session.rules no longer allows refuses the document.
func TestLoaderChecksTheLobbyAgainstSessionRules(t *testing.T) {
	l, patch := newLoader(t)
	patch.publish(sessionNamespace, `{"lobby":{"settings":{"mode":{"allowed":["standard"]}}}}`)
	patch.publish(Namespace, goodRules)
	if got := l.Poll(t.Context()); got != ResultRejected {
		t.Errorf("Poll = %s", got)
	}
	if l.Current() != nil {
		t.Error("rules that session.rules refuses were loaded")
	}
}

// A release that drops the namespace keeps the rules: there are no defaults to go back to.
func TestLoaderKeepsTheRulesWhenAReleaseHasNone(t *testing.T) {
	l, patch := newLoader(t)
	patch.publish(sessionNamespace, sessionRules)
	patch.publish(Namespace, goodRules)
	l.Poll(t.Context())

	patch.mu.Lock()
	delete(patch.config, Namespace)
	patch.id++
	patch.mu.Unlock()
	l.Poll(t.Context())
	if l.Current() == nil {
		t.Error("the rules were dropped")
	}
}

func TestRunStopsWithItsContext(t *testing.T) {
	l, _ := newLoader(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}
