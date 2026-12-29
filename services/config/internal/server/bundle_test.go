package server

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/api"
	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/bundle"
	"github.com/otomo-live/otomo/services/config/internal/config"
	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/servicekey"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// These tests run the bundle route over a real listener against a real Postgres and a real
// blob volume, because the properties under test — a stable archive over stored content, a
// 304, a refusal at the ceiling — are properties of the whole path, not of the handler's
// arguments. They skip when CONFIG_TEST_DATABASE_URL is unset, like the rest of this
// package's database tests.

// startBundleServer runs a server whose internal API listener carries the bundle route, and
// returns its address, the service key it accepts and a client for it. Use that client, not
// one of your own: it closes its pooled connections before the server is shut down. A
// transport can dial a spare connection while an earlier one is returned to the pool; that
// connection never carries a request, graceful shutdown waits for it up to ShutdownTimeout,
// and Run then returns "context deadline exceeded" and fails the test. Cleanups run last
// registered first, so the client's is registered after the server's.
func startBundleServer(t *testing.T, db *store.DB, blobs *blob.Store, maxBytes int64) (string, string, *http.Client) {
	t.Helper()

	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 7)
	}
	key := base64.RawURLEncoding.EncodeToString(raw)
	keyPath := t.TempDir() + "/config_gameserver.key"
	if err := os.WriteFile(keyPath, []byte(key), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleGameserver: keyPath})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}

	cfg := config.Config{
		ListenAddr:      ":0",
		MetricsAddr:     ":0",
		InternalAddr:    ":0",
		ReadTimeout:     10 * time.Second,
		WriteTimeout:    10 * time.Second,
		IdleTimeout:     30 * time.Second,
		ShutdownTimeout: 5 * time.Second,
		LogLevel:        slog.LevelError,
	}
	srv := New(cfg, Deps{
		Bundles: &api.BundleDeps{
			Keys:     keys,
			Releases: db,
			Blobs:    blobs,
			Cache:    bundle.NewCache(bundle.DefaultCacheBytes),
			MaxBytes: maxBytes,
		},
		Version: "test",
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	srv.SetReady(true)

	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() { runErr <- srv.Run(ctx) }()
	select {
	case <-srv.Started():
	case <-time.After(10 * time.Second):
		t.Fatal("the server never bound its listeners")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-runErr:
			if err != nil {
				t.Errorf("Run returned %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after the context was cancelled")
		}
	})

	client := &http.Client{Timeout: 20 * time.Second}
	t.Cleanup(client.CloseIdleConnections)

	return hostPort(t, srv.InternalAPIAddr()), key, client
}

// selection is one namespace a fixture release publishes, with the audience its namespace
// carries and the document it versions.
type selection struct {
	Namespace string
	Audience  string
	Version   int
}

// bundleFixture publishes one release on dev that selects the given namespaces, creating any
// that do not exist yet, and returns its release id.
func bundleFixture(t *testing.T, db *store.DB, blobs *blob.Store, ns []selection) int64 {
	t.Helper()

	ctx := context.Background()
	actor := store.Entry{ActorID: "staff-1", ActorName: "Bundle Operator"}

	versions := make([]store.PublishVersion, 0, len(ns))
	for _, s := range ns {
		versions = append(versions, store.PublishVersion{Namespace: s.Namespace, Version: s.Version})
	}

	rel, err := db.Publish(ctx, "dev", store.PublishRequest{
		BaseReleaseID:    devHead(t, db),
		Versions:         versions,
		AssetSHA256:      []string{},
		MinClientVersion: "1.0.0",
		Message:          "bundle fixture",
	}, actor, blobs)
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}
	return rel.ReleaseID
}

// createNamespaceAndVersion creates a namespace, schema, draft and one immutable version,
// writing the canonical document to the blob store the way the version handler does.
func createNamespaceAndVersion(t *testing.T, db *store.DB, blobs *blob.Store, name, audience, body string) int {
	t.Helper()

	ctx := context.Background()
	actor := store.Entry{ActorID: "staff-1", ActorName: "Bundle Operator"}
	if _, err := db.CreateNamespace(ctx, name, audience, "", actor); err != nil {
		t.Fatalf("CreateNamespace %s: %v", name, err)
	}
	if _, err := db.ReplaceSchema(ctx, name, []byte(`{"type":"object"}`), nil, actor); err != nil {
		t.Fatalf("ReplaceSchema %s: %v", name, err)
	}
	if _, err := db.SaveDraft(ctx, name, []byte(body), 1, actor); err != nil {
		t.Fatalf("SaveDraft %s: %v", name, err)
	}
	version, err := db.CreateVersion(ctx, name, 2, "bundle fixture", actor,
		func(document []byte, _ int, _ []byte) ([]byte, string, error) {
			canonical, err := schema.Canonical(document)
			if err != nil {
				return nil, "", err
			}
			ref, err := blobs.PutBytes(ctx, canonical)
			if err != nil {
				return nil, "", err
			}
			return canonical, ref.SHA256, nil
		})
	if err != nil {
		t.Fatalf("CreateVersion %s: %v", name, err)
	}
	return version.Version
}

// fetchBundle is one GET of the bundle route, with an optional conditional header.
func fetchBundle(t *testing.T, client *http.Client, addr, key string, id int64, ifNoneMatch string) response {
	t.Helper()

	resp, err := getBundle(t.Context(), client, addr, key, id, ifNoneMatch)
	if err != nil {
		t.Fatalf("GET bundle: %v", err)
	}
	return resp
}

// getBundle is fetchBundle without a *testing.T, so a publisher/reader test can call it from
// a goroutine and report the error to the test through a channel instead of t.Fatalf.
func getBundle(ctx context.Context, client *http.Client, addr, key string, id int64, ifNoneMatch string) (response, error) {
	url := fmt.Sprintf("http://%s/internal/config/releases/%d/bundle", addr, id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return response{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}

	resp, err := client.Do(req)
	if err != nil {
		return response{}, fmt.Errorf("GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return response{}, fmt.Errorf("read body: %w", err)
	}
	return response{status: resp.StatusCode, headers: resp.Header, body: string(body)}, nil
}

// members unpacks a bundle into its member names, in archive order, and their contents.
func members(t *testing.T, body string) ([]string, map[string][]byte) {
	t.Helper()

	zr, err := gzip.NewReader(bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer zr.Close()

	tr := tar.NewReader(zr)
	var names []string
	content := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read %q: %v", hdr.Name, err)
		}
		names = append(names, hdr.Name)
		content[hdr.Name] = body
	}
	return names, content
}

// newTestBlobs returns a blob store on a fresh temporary directory, so a test never writes
// into the deployment's volume.
func newTestBlobs(t *testing.T) *blob.Store {
	t.Helper()

	s, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("blob.NewStore: %v", err)
	}
	return s
}

// uniqueNamespace returns a namespace name no earlier run of the suite has used. A test
// that reused a literal name would pass once and then fail with "namespace already exists"
// on the next run against the same developer database, which is a property of the database
// rather than of the code under test.
var uniqueSeq int

func uniqueNamespace(t *testing.T, prefix string) string {
	t.Helper()
	uniqueSeq++
	return fmt.Sprintf("bundle.%s_%d_%d", prefix, time.Now().UnixNano(), uniqueSeq)
}

// devHeadID is devHead without a *testing.T, for the publisher goroutines in the concurrency
// test: a goroutine that cannot read the head has to report an error, not fail the test from
// the wrong goroutine.
func devHeadID(ctx context.Context, db *store.DB) (int64, error) {
	var id int64
	err := db.Pool.QueryRow(ctx, `SELECT release_id FROM channel_head WHERE channel = 'dev'`).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("read dev head: %w", err)
	}
	return id, nil
}

// TestBundleOverTheLiveListener is the acceptance case from the outside: one published
// release, fetched twice with a real service key, returns byte-identical archives and the
// same validators; a conditional request is a 304; the archive carries only the
// server-audience namespaces; and a player token is refused.
//
// It logs what it asserts, so a run of this test is also the evidence that two fetches
// agreed.
func TestBundleOverTheLiveListener(t *testing.T) {
	db := openTestDB(t)
	lockDevHead(t, db)
	original := devHead(t, db)
	t.Cleanup(func() { restoreDevHead(t, db, original) })

	blobs := newTestBlobs(t)
	addr, key, client := startBundleServer(t, db, blobs, 1<<20)

	weaponsNS := uniqueNamespace(t, "weapons")
	flagsNS := uniqueNamespace(t, "flags")
	motdNS := uniqueNamespace(t, "motd")
	weapons := createNamespaceAndVersion(t, db, blobs, weaponsNS, "server", `{"damage":12,"range":40}`)
	flags := createNamespaceAndVersion(t, db, blobs, flagsNS, "server", `{"double_xp":false}`)
	motd := createNamespaceAndVersion(t, db, blobs, motdNS, "client", `{"message":"client only"}`)

	id := bundleFixture(t, db, blobs, []selection{
		{weaponsNS, "server", weapons},
		{flagsNS, "server", flags},
		{motdNS, "client", motd},
	})
	t.Logf("published release %d (2 server namespaces, 1 client namespace)", id)

	first := fetchBundle(t, client, addr, key, id, "")
	if first.status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", first.status, first.body)
	}
	second := fetchBundle(t, client, addr, key, id, "")
	if second.status != http.StatusOK {
		t.Fatalf("second fetch status = %d, want 200", second.status)
	}

	sum := sha256.Sum256([]byte(first.body))
	digest := hex.EncodeToString(sum[:])
	t.Logf("fetch 1: %d bytes, ETag %s, Digest %s", len(first.body), first.headers.Get("ETag"), first.headers.Get("Digest"))
	t.Logf("fetch 2: %d bytes, ETag %s", len(second.body), second.headers.Get("ETag"))

	if first.body != second.body {
		t.Fatalf("two fetches of release %d differ (%d vs %d bytes)", id, len(first.body), len(second.body))
	}
	if got, want := first.headers.Get("ETag"), second.headers.Get("ETag"); got != want {
		t.Errorf("ETags differ: %q vs %q", got, want)
	}
	if got := first.headers.Get("ETag"); got == "" {
		t.Error("no ETag")
	}
	if got := first.headers.Get("Digest"); got != "sha-256="+digest {
		t.Errorf("Digest = %q, want sha-256=%s (the sha256 of the body)", got, digest)
	}
	if got := first.headers.Get("Cache-Control"); got != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", got)
	}
	if got := first.headers.Get("X-Otomo-Release"); got != fmt.Sprintf("%d", id) {
		t.Errorf("X-Otomo-Release = %q, want %d", got, id)
	}

	// The audience split, over a release that published both halves in one go: the
	// server-audience namespaces are in the archive and the client-only one is not.
	names, content := members(t, first.body)
	t.Logf("archive members: %v", names)
	weaponsMember := "config/" + weaponsNS + ".json"
	for _, want := range []string{"manifest.json", weaponsMember, "config/" + flagsNS + ".json"} {
		if _, ok := content[want]; !ok {
			t.Errorf("archive is missing %q (has %v)", want, names)
		}
	}
	clientMember := "config/" + motdNS + ".json"
	for _, name := range names {
		if name == clientMember {
			t.Error("archive carries a client-audience namespace")
		}
	}
	if names[0] != "manifest.json" {
		t.Errorf("first member is %q, want manifest.json", names[0])
	}
	if !bytes.Contains(content[weaponsMember], []byte(`"damage"`)) {
		t.Errorf("%s is %q", weaponsMember, content[weaponsMember])
	}

	// Conditional request: the validator the server just gave is enough for a 304.
	notModified := fetchBundle(t, client, addr, key, id, first.headers.Get("ETag"))
	if notModified.status != http.StatusNotModified {
		t.Fatalf("conditional fetch status = %d, want 304", notModified.status)
	}
	if notModified.body != "" {
		t.Errorf("304 carried %d bytes of body", len(notModified.body))
	}
	if got := notModified.headers.Get("ETag"); got != first.headers.Get("ETag") {
		t.Errorf("304 ETag = %q, want %q", got, first.headers.Get("ETag"))
	}

	// A player token is not a service key. It is refused before the release is looked up.
	playerToken := "eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJwbGF5ZXItMSIsImF1ZCI6Im90b21vOnBsYXllciJ9.c2ln"
	refused := fetchBundle(t, client, addr, playerToken, id, "")
	if refused.status != http.StatusUnauthorized {
		t.Fatalf("player token status = %d, want 401 (%s)", refused.status, refused.body)
	}
	if got := refused.code(t); got != "unauthorized" {
		t.Errorf("player token code = %q, want unauthorized", got)
	}
}

// TestBundleCeilingOverTheLiveListener is the cap as an operator reproduces it: the limit is
// lowered to 64 bytes and the release is refused with the limit and the release named,
// rather than a truncated archive. The test logs the refusal so the message is visible.
func TestBundleCeilingOverTheLiveListener(t *testing.T) {
	db := openTestDB(t)
	lockDevHead(t, db)
	original := devHead(t, db)
	t.Cleanup(func() { restoreDevHead(t, db, original) })

	blobs := newTestBlobs(t)
	addr, key, client := startBundleServer(t, db, blobs, 64)

	weaponsNS := uniqueNamespace(t, "weapons")
	weapons := createNamespaceAndVersion(t, db, blobs, weaponsNS, "server", `{"damage":12,"range":40}`)
	id := bundleFixture(t, db, blobs, []selection{{weaponsNS, "server", weapons}})

	resp := fetchBundle(t, client, addr, key, id, "")
	t.Logf("release %d with a 64-byte ceiling: %d %s", id, resp.status, resp.body)

	if resp.status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413 (%s)", resp.status, resp.body)
	}
	if got := resp.code(t); got != "bundle_too_large" {
		t.Errorf("code = %q, want bundle_too_large", got)
	}
	for _, want := range []string{fmt.Sprintf("release %d", id), "64", "CONFIG_BUNDLE_MAX_BYTES"} {
		if !strings.Contains(resp.body, want) {
			t.Errorf("refusal %q does not name %q", resp.body, want)
		}
	}
	if resp.headers.Get("Digest") != "" || resp.headers.Get("ETag") != "" {
		t.Error("a refused bundle carried a validator")
	}
}

// TestBundleReadsAreStableWhilePublishing is the concurrency test: readers of one release
// keep getting the same bytes and the same ETag while other publishes move the dev head.
// Releases are immutable, so this must hold without any locking on the read path — the test
// is what would catch a cache or a store query that let a concurrent publish bleed into a
// bundle. Run under -race it also covers the cache.
func TestBundleReadsAreStableWhilePublishing(t *testing.T) {
	db := openTestDB(t)
	lockDevHead(t, db)
	original := devHead(t, db)
	t.Cleanup(func() { restoreDevHead(t, db, original) })

	blobs := newTestBlobs(t)
	addr, key, client := startBundleServer(t, db, blobs, 1<<20)

	weaponsNS := uniqueNamespace(t, "weapons")
	weapons := createNamespaceAndVersion(t, db, blobs, weaponsNS, "server", `{"damage":12}`)
	id := bundleFixture(t, db, blobs, []selection{{weaponsNS, "server", weapons}})

	// The publisher goroutines' namespaces exist before the goroutines start, so nothing in
	// a goroutine has to create a namespace (and fail the test from the wrong goroutine).
	const writers = 3
	rounds := make([][]selection, writers)
	for w := 0; w < writers; w++ {
		for i := 0; i < 3; i++ {
			name := uniqueNamespace(t, fmt.Sprintf("writer_%d", w))
			version := createNamespaceAndVersion(t, db, blobs, name, "server", fmt.Sprintf(`{"i":%d}`, i))
			rounds[w] = append(rounds[w], selection{name, "server", version})
		}
	}

	baseline := fetchBundle(t, client, addr, key, id, "")
	if baseline.status != http.StatusOK {
		t.Fatalf("baseline status = %d, want 200 (%s)", baseline.status, baseline.body)
	}

	const readers, fetches = 8, 5
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		failures  []string
		published int
	)

	// Publishers move the dev head while the readers fetch. A publish that loses the head
	// race is retried from the new head; the test is about reads staying stable, not about
	// every publisher winning.
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			ctx := context.Background()
			actor := store.Entry{ActorID: "staff-2", ActorName: "Concurrent Publisher"}
			for _, sel := range rounds[w] {
				for attempt := 0; attempt < 3; attempt++ {
					head, err := devHeadID(ctx, db)
					if err != nil {
						mu.Lock()
						failures = append(failures, err.Error())
						mu.Unlock()
						return
					}
					_, err = db.Publish(ctx, "dev", store.PublishRequest{
						BaseReleaseID:    head,
						Versions:         []store.PublishVersion{{Namespace: sel.Namespace, Version: sel.Version}},
						AssetSHA256:      []string{},
						MinClientVersion: "1.0.0",
						Message:          "concurrent publish",
					}, actor, blobs)
					if err == nil {
						mu.Lock()
						published++
						mu.Unlock()
						break
					}
					var stale *store.StaleReleaseError
					if !errors.As(err, &stale) {
						mu.Lock()
						failures = append(failures, fmt.Sprintf("publish: %v", err))
						mu.Unlock()
						return
					}
				}
			}
		}(w)
	}

	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < fetches; i++ {
				got, err := getBundle(context.Background(), client, addr, key, id, "")
				mu.Lock()
				switch {
				case err != nil:
					failures = append(failures, err.Error())
				case got.status != http.StatusOK:
					failures = append(failures, fmt.Sprintf("status %d: %s", got.status, got.body))
				case got.body != baseline.body:
					failures = append(failures, fmt.Sprintf("body changed: %d vs %d bytes", len(got.body), len(baseline.body)))
				case got.headers.Get("ETag") != baseline.headers.Get("ETag"):
					failures = append(failures, fmt.Sprintf("ETag changed: %q vs %q",
						got.headers.Get("ETag"), baseline.headers.Get("ETag")))
				}
				mu.Unlock()
			}
		}()
	}

	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if len(failures) > 0 {
		t.Fatalf("%d failure(s) while publishing; first: %s", len(failures), failures[0])
	}
	if published == 0 {
		t.Fatal("no publish succeeded, so nothing raced the readers")
	}
	t.Logf("%d readers x %d fetches stayed identical to the baseline (%d bytes, ETag %s) while %d publishes landed",
		readers, fetches, len(baseline.body), baseline.headers.Get("ETag"), published)
}
