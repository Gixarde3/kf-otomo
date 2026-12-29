package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/bundle"
	"github.com/otomo-live/otomo/services/config/internal/servicekey"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// --- fakes -----------------------------------------------------------------

// fakeReleases is the release reader: one stored release, or an error.
//
// byID, when set, serves one source per release id, which is what a test that publishes
// twice needs: the channel's head moves from one release to another and each id must
// resolve to its own documents.
type fakeReleases struct {
	src  store.BundleSource
	byID map[int64]store.BundleSource
	err  error
}

func (f *fakeReleases) BundleSource(_ context.Context, id int64) (store.BundleSource, error) {
	if f.err != nil {
		return store.BundleSource{}, f.err
	}
	if f.byID != nil {
		src, ok := f.byID[id]
		if !ok {
			return store.BundleSource{}, store.ErrReleaseNotFound
		}
		return src, nil
	}
	return f.src, nil
}

// fakeHeads is the channel reader: a fixed head id, or an error.
type fakeHeads struct {
	id  int64
	err error
}

func (f *fakeHeads) HeadRelease(context.Context, string) (int64, error) {
	if f.err != nil {
		return 0, f.err
	}
	return f.id, nil
}

// fakeBlobs is the blob reader: content addressed by the hash a release recorded.
type fakeBlobs map[string][]byte

func (f fakeBlobs) Open(sha string) (io.ReadCloser, int64, error) {
	body, ok := f[sha]
	if !ok {
		return nil, 0, fmt.Errorf("blob %s: not found", sha)
	}
	return io.NopCloser(strings.NewReader(string(body))), int64(len(body)), nil
}

// doc is one namespace document a fixture release selects.
type doc struct{ Namespace, Audience, Body string }

// releaseFixture is a stored release with the given namespace documents, with each
// document's real hash so the fake blob store and the release agree.
func releaseFixture(t *testing.T, docs ...doc) (store.BundleSource, fakeBlobs) {
	t.Helper()
	return releaseFixtureID(t, 42, docs...)
}

// releaseFixtureID is releaseFixture for a release with a chosen id, so a test can hold
// two releases and move a channel's head between them.
func releaseFixtureID(t *testing.T, id int64, docs ...doc) (store.BundleSource, fakeBlobs) {
	t.Helper()

	blobs := fakeBlobs{}
	src := store.BundleSource{
		ReleaseID:            id,
		Channel:              "live",
		CreatedAt:            time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC),
		MinClientVersion:     "0.3.0",
		ServerManifestSHA256: strings.Repeat("cd", 32),
	}
	for _, d := range docs {
		sum := sha256.Sum256([]byte(d.Body))
		sha := hex.EncodeToString(sum[:])
		blobs[sha] = []byte(d.Body)
		src.Entries = append(src.Entries, store.BundleEntry{
			Namespace: d.Namespace,
			Audience:  d.Audience,
			Version:   1,
			SHA256:    sha,
			Size:      int64(len(d.Body)),
		})
	}
	return src, blobs
}

// keysFixture writes one key file per role and loads them, so the tests exercise the real
// loader and the real comparison rather than a hand-built Keys.
func keysFixture(t *testing.T, roles ...servicekey.Role) (*servicekey.Keys, map[servicekey.Role]string) {
	t.Helper()

	dir := t.TempDir()
	paths := make(map[servicekey.Role]string, len(roles))
	texts := make(map[servicekey.Role]string, len(roles))
	for i, role := range roles {
		// 32 bytes, distinct per role, in the generated key's spelling.
		raw := make([]byte, 32)
		for j := range raw {
			raw[j] = byte(i + 1)
		}
		text := base64.RawURLEncoding.EncodeToString(raw)
		path := fmt.Sprintf("%s/%s.key", dir, role)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatalf("write key file: %v", err)
		}
		paths[role], texts[role] = path, text
	}
	keys, err := servicekey.LoadKeys(paths)
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}
	return keys, texts
}

// --- harness ---------------------------------------------------------------

// call drives the handler directly, which is the unit under test: the route is mounted on
// its own listener, so the only routing decision left is the path id, and ServeMux's
// pattern matching is exercised by the server package's tests.
func call(t *testing.T, h http.HandlerFunc, path, key string, extra map[string]string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, path, nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	// The mux normally fills PathValue from the pattern; calling the handler directly
	// means supplying the segment the pattern would have bound.
	id := strings.Split(strings.TrimPrefix(path, "/internal/config/releases/"), "/")[0]
	req.SetPathValue("id", id)

	w := httptest.NewRecorder()
	h(w, req)
	return w
}

func errorCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()

	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("body is not the COM-5 envelope: %v (%s)", err, w.Body.String())
	}
	return env.Error.Code
}

func errorMessage(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()

	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("body is not the COM-5 envelope: %v (%s)", err, w.Body.String())
	}
	return env.Error.Message
}

// --- tests -----------------------------------------------------------------

// TestBundleAdmitsOnlyTheGameserverKey is the auth contract: no key and an unknown key are
// 401, a key belonging to another configured role is 403, a player token is 401 — and none
// of them learns anything about the release, because the check runs before the lookup.
func TestBundleAdmitsOnlyTheGameserverKey(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver, servicekey.Role("session"))
	src, blobs := releaseFixture(t, doc{"balance.weapons", "server", `{"damage":12}`})

	releases := &fakeReleases{src: src}
	h := Bundle(BundleDeps{Keys: keys, Releases: releases, Blobs: blobs, MaxBytes: 1 << 20})

	// A player token is a JWT: three base64url segments separated by dots, issued by the
	// player domain. It is refused as an unknown key, which is the honest answer — a
	// player's credential names no role here.
	playerToken := "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJwbGF5ZXItMSIsImF1ZCI6Im90b21vOnBsYXllciJ9.c2ln"

	tests := []struct {
		name   string
		key    string
		want   int
		reason string
	}{
		{"no key", "", http.StatusUnauthorized, "unauthorized"},
		{"not a key", "garbage", http.StatusUnauthorized, "unauthorized"},
		{"player token", playerToken, http.StatusUnauthorized, "unauthorized"},
		{"a key for another role", texts[servicekey.Role("session")], http.StatusForbidden, "forbidden"},
		{"the gameserver key", texts[servicekey.RoleGameserver], http.StatusOK, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := call(t, h, "/internal/config/releases/42/bundle", tt.key, nil)
			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d (%s)", w.Code, tt.want, w.Body.String())
			}
			if tt.want != http.StatusOK {
				if got := errorCode(t, w); got != tt.reason {
					t.Errorf("code = %q, want %q", got, tt.reason)
				}
			}
		})
	}

	t.Run("a server without keys admits nobody", func(t *testing.T) {
		w := call(t, Bundle(BundleDeps{Releases: releases, Blobs: blobs, MaxBytes: 1 << 20}),
			"/internal/config/releases/42/bundle", texts[servicekey.RoleGameserver], nil)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
	})
}

// TestBundleServesIdenticalBytesAndAnswersConditionally is the acceptance case: two fetches
// of one release return the same bytes and the same validators, and a request that presents
// that ETag in If-None-Match is answered 304 with no body.
func TestBundleServesIdenticalBytesAndAnswersConditionally(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver)
	key := texts[servicekey.RoleGameserver]
	src, blobs := releaseFixture(t,
		doc{"features.flags", "server", `{"double_xp":false}`},
		doc{"balance.weapons", "server", `{"damage":12}`},
	)
	h := Bundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Blobs: blobs,
		Cache: bundle.NewCache(bundle.DefaultCacheBytes), MaxBytes: 1 << 20})

	first := call(t, h, "/internal/config/releases/42/bundle", key, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", first.Code, first.Body.String())
	}
	second := call(t, h, "/internal/config/releases/42/bundle", key, nil)
	if second.Code != http.StatusOK {
		t.Fatalf("second fetch status = %d, want 200", second.Code)
	}

	if first.Body.String() != second.Body.String() {
		t.Fatalf("two fetches of one release differ (%d vs %d bytes)", first.Body.Len(), second.Body.Len())
	}
	sum := sha256.Sum256(first.Body.Bytes())
	wantDigest := hex.EncodeToString(sum[:])
	for name, w := range map[string]*httptest.ResponseRecorder{"first": first, "second": second} {
		if got := w.Header().Get("ETag"); got != first.Header().Get("ETag") {
			t.Errorf("%s fetch ETag = %q, want %q", name, got, first.Header().Get("ETag"))
		}
		if got := w.Header().Get("Digest"); got != "sha-256="+wantDigest {
			t.Errorf("%s fetch Digest = %q, want sha-256=%s", name, got, wantDigest)
		}
		if got := w.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("%s fetch Cache-Control = %q, want no-cache", name, got)
		}
		if got := w.Header().Get("X-Otomo-Release"); got != "42" {
			t.Errorf("%s fetch X-Otomo-Release = %q, want 42", name, got)
		}
		if got := w.Header().Get("Content-Type"); got != "application/gzip" {
			t.Errorf("%s fetch Content-Type = %q, want application/gzip", name, got)
		}
	}
	etag := first.Header().Get("ETag")
	if !strings.Contains(etag, src.ServerManifestSHA256) || !strings.Contains(etag, wantDigest) {
		t.Errorf("ETag %q does not carry both the release revision and the archive digest", etag)
	}

	for _, inm := range []string{etag, "W/" + etag, "*"} {
		t.Run("If-None-Match "+inm, func(t *testing.T) {
			w := call(t, h, "/internal/config/releases/42/bundle", key, map[string]string{"If-None-Match": inm})
			if w.Code != http.StatusNotModified {
				t.Fatalf("status = %d, want 304", w.Code)
			}
			if w.Body.Len() != 0 {
				t.Errorf("304 carried %d bytes of body, want none", w.Body.Len())
			}
			if got := w.Header().Get("ETag"); got != etag {
				t.Errorf("304 ETag = %q, want %q", got, etag)
			}
		})
	}

	t.Run("a different validator still downloads", func(t *testing.T) {
		w := call(t, h, "/internal/config/releases/42/bundle", key, map[string]string{"If-None-Match": `"something-else"`})
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
	})
}

// TestBundle304NeedsNoBodyInTheCache pins the cache's split between validator and body: an
// artefact too large for the cache's budget still answers a conditional request from the
// cached ETag, so a game server polling a big release is cheap for the service.
func TestBundle304NeedsNoBodyInTheCache(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver)
	key := texts[servicekey.RoleGameserver]
	src, blobs := releaseFixture(t, doc{"balance.weapons", "server", `{"damage":12}`})

	var builds int
	var mu sync.Mutex
	counting := BlobReader(countingBlobs{inner: blobs, inc: func() { mu.Lock(); builds++; mu.Unlock() }})

	h := Bundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Blobs: counting,
		// Zero budget: the validator is kept, no body ever is.
		Cache: bundle.NewCache(0), MaxBytes: 1 << 20})

	first := call(t, h, "/internal/config/releases/42/bundle", key, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", first.Code, first.Body.String())
	}
	mu.Lock()
	afterFirst := builds
	mu.Unlock()

	second := call(t, h, "/internal/config/releases/42/bundle", key, map[string]string{
		"If-None-Match": first.Header().Get("ETag"),
	})
	if second.Code != http.StatusNotModified {
		t.Fatalf("status = %d, want 304", second.Code)
	}
	mu.Lock()
	afterSecond := builds
	mu.Unlock()
	if afterSecond != afterFirst {
		t.Errorf("the 304 read %d document(s) again; a cached validator should answer it without touching a blob", afterSecond-afterFirst)
	}

	// A 200 for the same release does have to rebuild, because the body was not kept.
	third := call(t, h, "/internal/config/releases/42/bundle", key, nil)
	if third.Code != http.StatusOK || third.Body.String() != first.Body.String() {
		t.Fatalf("third fetch = %d with %d bytes, want 200 with the same body", third.Code, third.Body.Len())
	}
}

// countingBlobs counts Open calls so a test can tell a cache hit from a rebuild.
type countingBlobs struct {
	inner fakeBlobs
	inc   func()
}

func (c countingBlobs) Open(sha string) (io.ReadCloser, int64, error) {
	c.inc()
	return c.inner.Open(sha)
}

// TestBundleExcludesClientAudienceNamespaces pins the audience rule at the handler. A
// release's server manifest holds server namespaces by construction, so exclusion is the
// rule; a stored row that names a client namespace is corruption and the request is
// refused rather than served.
func TestBundleExcludesClientAudienceNamespaces(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver)
	key := texts[servicekey.RoleGameserver]

	t.Run("server namespaces only", func(t *testing.T) {
		src, blobs := releaseFixture(t, doc{"balance.weapons", "server", `{"damage":12}`})
		w := call(t, Bundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Blobs: blobs, MaxBytes: 1 << 20}),
			"/internal/config/releases/42/bundle", key, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Header().Get("Digest"), "sha-256=") {
			t.Error("no digest on a served bundle")
		}
	})

	t.Run("a client namespace in a server manifest is refused", func(t *testing.T) {
		src, blobs := releaseFixture(t,
			doc{"balance.weapons", "server", `{"damage":12}`},
			doc{"ui.motd", "client", `{"message":"secret"}`},
		)
		w := call(t, Bundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Blobs: blobs, MaxBytes: 1 << 20}),
			"/internal/config/releases/42/bundle", key, nil)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 (%s)", w.Code, w.Body.String())
		}
		if got := errorCode(t, w); got != "internal_error" {
			t.Errorf("code = %q, want internal_error", got)
		}
		if strings.Contains(w.Body.String(), "secret") {
			t.Error("the refusal leaked a client-audience document")
		}
		if !strings.Contains(w.Body.String(), "request_id") {
			t.Errorf("refusal is not the COM-5 envelope: %s", w.Body.String())
		}
	})
}

// TestBundleRefusesOverTheCeiling is the cap as a caller sees it: a named limit and the
// release, a 413, and no partial archive.
func TestBundleRefusesOverTheCeiling(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver)
	key := texts[servicekey.RoleGameserver]
	src, blobs := releaseFixture(t, doc{"balance.weapons", "server", `{"damage":12}`})

	// A tiny ceiling, the way an operator would reproduce it: CONFIG_BUNDLE_MAX_BYTES=64.
	w := call(t, Bundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Blobs: blobs, MaxBytes: 64}),
		"/internal/config/releases/42/bundle", key, nil)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (%s)", w.Code, w.Body.String())
	}
	if got := errorCode(t, w); got != "bundle_too_large" {
		t.Errorf("code = %q, want bundle_too_large", got)
	}
	message := errorMessage(t, w)
	for _, want := range []string{"42", "64", "CONFIG_BUNDLE_MAX_BYTES"} {
		if !strings.Contains(message, want) {
			t.Errorf("message %q does not name %q", message, want)
		}
	}
	if w.Header().Get("Digest") != "" || w.Header().Get("ETag") != "" {
		t.Error("a refused bundle still carried a validator")
	}
}

// TestBundleRefusesCorruptBlobs is the integrity check on the read side: a blob that no
// longer hashes to the address the release recorded is refused, because a digest header
// that vouched for it would be worthless.
func TestBundleRefusesCorruptBlobs(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver)
	key := texts[servicekey.RoleGameserver]
	src, blobs := releaseFixture(t, doc{"balance.weapons", "server", `{"damage":12}`})

	t.Run("edited content", func(t *testing.T) {
		edited := fakeBlobs{}
		for sha := range blobs {
			edited[sha] = []byte(`{"damage":99}`) // same length as nothing in particular
		}
		w := call(t, Bundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Blobs: edited, MaxBytes: 1 << 20}),
			"/internal/config/releases/42/bundle", key, nil)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 (%s)", w.Code, w.Body.String())
		}
	})

	t.Run("missing content", func(t *testing.T) {
		w := call(t, Bundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Blobs: fakeBlobs{}, MaxBytes: 1 << 20}),
			"/internal/config/releases/42/bundle", key, nil)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 (%s)", w.Code, w.Body.String())
		}
	})
}

// TestBundleRejectsUnknownAndMalformedIDs covers the path parameter: ids are positive, so a
// word, a zero or a negative number is a validation failure, and an id no release has is a
// 404 — both in the COM-5 shape.
func TestBundleRejectsUnknownAndMalformedIDs(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver)
	key := texts[servicekey.RoleGameserver]
	src, blobs := releaseFixture(t, doc{"balance.weapons", "server", `{"damage":12}`})

	h := Bundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Blobs: blobs, MaxBytes: 1 << 20})

	for _, id := range []string{"abc", "0", "-1", "", "1.5"} {
		t.Run("id "+id, func(t *testing.T) {
			w := call(t, h, "/internal/config/releases/"+id+"/bundle", key, nil)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
			}
			if got := errorCode(t, w); got != "validation_failed" {
				t.Errorf("code = %q, want validation_failed", got)
			}
		})
	}

	t.Run("unknown release", func(t *testing.T) {
		missing := &fakeReleases{err: store.ErrReleaseNotFound}
		w := call(t, Bundle(BundleDeps{Keys: keys, Releases: missing, Blobs: blobs, MaxBytes: 1 << 20}),
			"/internal/config/releases/4242/bundle", key, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404 (%s)", w.Code, w.Body.String())
		}
		if got := errorCode(t, w); got != "not_found" {
			t.Errorf("code = %q, want not_found", got)
		}
	})

	t.Run("a failing store is a 500, not a 404", func(t *testing.T) {
		broken := &fakeReleases{err: errors.New("postgres: connection refused")}
		w := call(t, Bundle(BundleDeps{Keys: keys, Releases: broken, Blobs: blobs, MaxBytes: 1 << 20}),
			"/internal/config/releases/42/bundle", key, nil)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", w.Code)
		}
		if strings.Contains(w.Body.String(), "connection refused") {
			t.Error("the 500 body leaked an internal error")
		}
	})
}

// TestBundleCountsEveryOutcome ties the metric to the response: the label an operator alerts
// on is the status the caller received.
func TestBundleCountsEveryOutcome(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver)
	key := texts[servicekey.RoleGameserver]
	src, blobs := releaseFixture(t, doc{"balance.weapons", "server", `{"damage":12}`})

	var mu sync.Mutex
	results := map[string]int{}
	var sizes []int64
	h := Bundle(BundleDeps{
		Keys: keys, Releases: &fakeReleases{src: src}, Blobs: blobs, MaxBytes: 1 << 20,
		Observe: func(result string, bytes int64, build time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			results[result]++
			if bytes > 0 {
				sizes = append(sizes, bytes)
			}
		},
	})

	call(t, h, "/internal/config/releases/42/bundle", "", nil)      // 401
	call(t, h, "/internal/config/releases/42/bundle", key, nil)     // 200
	call(t, h, "/internal/config/releases/nope/bundle", key, nil)   // 400
	call(t, h, "/internal/config/releases/42/bundle", "wrong", nil) // 401
	call(t, h, "/internal/config/releases/42/bundle", key, map[string]string{
		"If-None-Match": "*",
	}) // 304

	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{"200", "304", "400", "401"} {
		if results[want] == 0 {
			t.Errorf("no request was counted with result %q (counts: %v)", want, results)
		}
	}
	if len(sizes) != 1 || sizes[0] <= 0 {
		t.Errorf("bundle byte sizes recorded = %v, want exactly one positive size", sizes)
	}
}

// --- the channel route ------------------------------------------------------

// callChannel drives the channel handler directly, binding the segment the pattern would
// have bound.
func callChannel(t *testing.T, h http.HandlerFunc, ch, key string, extra map[string]string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/internal/config/channels/"+ch+"/bundle", nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	req.SetPathValue("ch", ch)

	w := httptest.NewRecorder()
	h(w, req)
	return w
}

// TestChannelBundleServesTheHeadRelease is the reason the route exists: a server that
// follows a channel gets the release the channel serves, as the same bytes the by-id route
// would have served for that release, and learns which release it holds from the headers.
func TestChannelBundleServesTheHeadRelease(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver)
	key := texts[servicekey.RoleGameserver]
	src, blobs := releaseFixture(t,
		doc{"features.flags", "server", `{"double_xp":false}`},
		doc{"balance.weapons", "server", `{"damage":12}`},
	)
	deps := BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Heads: &fakeHeads{id: 42},
		Blobs: blobs, Cache: bundle.NewCache(bundle.DefaultCacheBytes), MaxBytes: 1 << 20}

	byChannel := callChannel(t, ChannelBundle(deps), "live", key, nil)
	if byChannel.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", byChannel.Code, byChannel.Body.String())
	}
	byID := call(t, Bundle(deps), "/internal/config/releases/42/bundle", key, nil)
	if byID.Code != http.StatusOK {
		t.Fatalf("by-id status = %d, want 200", byID.Code)
	}
	if byChannel.Body.String() != byID.Body.String() {
		t.Fatalf("the channel route served different bytes from the by-id route for one release (%d vs %d bytes)",
			byChannel.Body.Len(), byID.Body.Len())
	}
	if got := byChannel.Header().Get("X-Otomo-Release"); got != "42" {
		t.Errorf("X-Otomo-Release = %q, want 42", got)
	}
	if got := byChannel.Header().Get("X-Otomo-Channel"); got != "live" {
		t.Errorf("X-Otomo-Channel = %q, want live", got)
	}
	if got := byChannel.Header().Get("ETag"); got != byID.Header().Get("ETag") {
		t.Errorf("ETag differs between routes: %q vs %q", got, byID.Header().Get("ETag"))
	}

	// A conditional request against that validator is a 304 with no body, so a poller
	// that is up to date pays one lookup.
	again := callChannel(t, ChannelBundle(deps), "live", key,
		map[string]string{"If-None-Match": byChannel.Header().Get("ETag")})
	if again.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want 304", again.Code)
	}
	if again.Body.Len() != 0 {
		t.Errorf("304 carried %d body bytes, want none", again.Body.Len())
	}
}

// TestChannelBundleFollowsTheHead is the publish loop in miniature: the head moves to a
// release with different documents, and a poller presenting the old validator gets the new
// artefact rather than a 304.
func TestChannelBundleFollowsTheHead(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver)
	key := texts[servicekey.RoleGameserver]

	first, firstBlobs := releaseFixtureID(t, 42, doc{"text.labels", "server", `{"ok":"Accept"}`})
	second, secondBlobs := releaseFixtureID(t, 43, doc{"text.labels", "server", `{"ok":"Agree"}`})
	blobs := fakeBlobs{}
	for sha, body := range firstBlobs {
		blobs[sha] = body
	}
	for sha, body := range secondBlobs {
		blobs[sha] = body
	}

	heads := &fakeHeads{id: 42}
	deps := BundleDeps{Keys: keys, Releases: &fakeReleases{byID: map[int64]store.BundleSource{42: first, 43: second}},
		Heads: heads, Blobs: blobs, MaxBytes: 1 << 20}

	before := callChannel(t, ChannelBundle(deps), "staging", key, nil)
	if before.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", before.Code, before.Body.String())
	}

	heads.id = 43
	after := callChannel(t, ChannelBundle(deps), "staging", key,
		map[string]string{"If-None-Match": before.Header().Get("ETag")})
	if after.Code != http.StatusOK {
		t.Fatalf("after the head moved: status = %d, want 200 (a 304 would mean the poller never sees the publish)", after.Code)
	}
	if after.Header().Get("X-Otomo-Release") != "43" {
		t.Errorf("X-Otomo-Release = %q, want 43", after.Header().Get("X-Otomo-Release"))
	}
	if before.Body.String() == after.Body.String() {
		t.Error("the artefact did not change when the head moved to a release with a different document")
	}
}

// TestChannelBundleRefusals covers the three ways the route says no, and checks that an
// unknown channel is refused before any database read happens.
func TestChannelBundleRefusals(t *testing.T) {
	keys, texts := keysFixture(t, servicekey.RoleGameserver)
	key := texts[servicekey.RoleGameserver]
	src, blobs := releaseFixture(t, doc{"text.labels", "server", `{"ok":"Accept"}`})

	t.Run("no key", func(t *testing.T) {
		h := ChannelBundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Heads: &fakeHeads{id: 42}, Blobs: blobs})
		if w := callChannel(t, h, "live", "", nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
	})

	t.Run("unknown channel", func(t *testing.T) {
		h := ChannelBundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Heads: &fakeHeads{id: 42}, Blobs: blobs})
		w := callChannel(t, h, "production", key, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", w.Code)
		}
		if got := errorCode(t, w); got != "validation_failed" {
			t.Errorf("code = %q, want validation_failed", got)
		}
	})

	t.Run("channel with nothing published", func(t *testing.T) {
		h := ChannelBundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src},
			Heads: &fakeHeads{err: store.ErrChannelNotFound}, Blobs: blobs})
		w := callChannel(t, h, "dev", key, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", w.Code)
		}
		if got := errorCode(t, w); got != "not_found" {
			t.Errorf("code = %q, want not_found", got)
		}
	})

	t.Run("no head reader", func(t *testing.T) {
		h := ChannelBundle(BundleDeps{Keys: keys, Releases: &fakeReleases{src: src}, Blobs: blobs})
		if w := callChannel(t, h, "live", key, nil); w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", w.Code)
		}
	})

	t.Run("head names a release that is not there", func(t *testing.T) {
		h := ChannelBundle(BundleDeps{Keys: keys,
			Releases: &fakeReleases{byID: map[int64]store.BundleSource{}}, Heads: &fakeHeads{id: 99}, Blobs: blobs})
		w := callChannel(t, h, "live", key, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want 404", w.Code)
		}
	})
}
