package bundle_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/bundle"
)

// fixture is one small release: two server-audience documents and everything else the
// manifest states. The bodies are canonical JSON because that is what a published version
// stores, and the hashes are computed from them so the digests in the manifest are real.
func fixture() bundle.Source {
	docs := []bundle.Doc{
		{
			Namespace: "balance.weapons",
			Audience:  "server",
			Version:   7,
			Body:      []byte(`{"damage":12,"range":40}`),
		},
		{
			Namespace: "features.flags",
			Audience:  "server",
			Version:   3,
			Body:      []byte(`{"double_xp":false}`),
		},
	}
	for i := range docs {
		sum := sha256.Sum256(docs[i].Body)
		docs[i].SHA256 = hex.EncodeToString(sum[:])
	}
	return bundle.Source{
		ReleaseID:            42,
		Channel:              "live",
		CreatedAt:            time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC),
		MinClientVersion:     "0.3.0",
		ServerManifestSHA256: strings.Repeat("ab", 32),
		Docs:                 docs,
	}
}

// readArchive unpacks the gzipped tar into its member names and bodies, in archive order.
func readArchive(t *testing.T, body []byte) ([]string, map[string][]byte) {
	t.Helper()

	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer zr.Close()

	tr := tar.NewReader(zr)
	names := make([]string, 0, 3)
	members := make(map[string][]byte, 3)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			t.Fatalf("member %q has type %q, want a regular file", hdr.Name, hdr.Typeflag)
		}
		// Every metadata field that could otherwise vary between two builds of the same
		// release is pinned; asserting them is what makes "deterministic" a property
		// rather than a hope.
		if !hdr.ModTime.Equal(time.Unix(0, 0).UTC()) {
			t.Errorf("member %q mtime is %s, want the Unix epoch", hdr.Name, hdr.ModTime)
		}
		if hdr.Mode != 0o644 {
			t.Errorf("member %q mode is %#o, want 0644", hdr.Name, hdr.Mode)
		}
		if hdr.Uid != 0 || hdr.Gid != 0 {
			t.Errorf("member %q owner is %d:%d, want 0:0", hdr.Name, hdr.Uid, hdr.Gid)
		}
		if hdr.Uname != "" || hdr.Gname != "" {
			t.Errorf("member %q carries owner names %q:%q, want empty", hdr.Name, hdr.Uname, hdr.Gname)
		}

		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read member %q: %v", hdr.Name, err)
		}
		names = append(names, hdr.Name)
		members[hdr.Name] = content
	}
	return names, members
}

// TestArchiveLayoutAndDeterminism is the table test for the layout: manifest first, every
// namespace document sorted by name after it, and the same release twice byte-for-byte
// identical — including when the documents are handed over in the other order, which is
// the input a publish path would produce from a Go map.
func TestArchiveLayoutAndDeterminism(t *testing.T) {
	src := fixture()

	first, err := bundle.Build(src, 1<<20)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	reversed := fixture()
	reversed.Docs[0], reversed.Docs[1] = reversed.Docs[1], reversed.Docs[0]
	second, err := bundle.Build(reversed, 1<<20)
	if err != nil {
		t.Fatalf("Build (reversed input): %v", err)
	}

	if !bytes.Equal(first.Body, second.Body) {
		t.Fatalf("two builds of one release differ (%d vs %d bytes)", len(first.Body), len(second.Body))
	}
	if first.Digest != second.Digest || first.ETag != second.ETag {
		t.Errorf("digests differ: %s/%s vs %s/%s", first.Digest, first.ETag, second.Digest, second.ETag)
	}

	sum := sha256.Sum256(first.Body)
	if got := hex.EncodeToString(sum[:]); got != first.Digest {
		t.Errorf("Digest is %s, want the sha256 of the body %s", first.Digest, got)
	}
	wantETag := `"` + src.ServerManifestSHA256 + "-" + first.Digest + `"`
	if first.ETag != wantETag {
		t.Errorf("ETag is %s, want %s", first.ETag, wantETag)
	}

	names, members := readArchive(t, first.Body)
	want := []string{"manifest.json", "config/balance.weapons.json", "config/features.flags.json"}
	if len(names) != len(want) {
		t.Fatalf("archive holds %v, want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("archive holds %v, want %v", names, want)
		}
	}

	// The documents are byte-identical to what the release stores: the archive is a
	// transport, not a re-encoding.
	for _, doc := range src.Docs {
		member := members["config/"+doc.Namespace+".json"]
		if !bytes.Equal(member, doc.Body) {
			t.Errorf("member for %s is %q, want %q", doc.Namespace, member, doc.Body)
		}
	}

	// The gzip header is an input to the digest, so it must not carry the build time or
	// the builder's platform either.
	zr, err := gzip.NewReader(bytes.NewReader(first.Body))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer zr.Close()
	if !zr.ModTime.IsZero() && !zr.ModTime.Equal(time.Unix(0, 0).UTC()) {
		t.Errorf("gzip header mtime is %s, want zero", zr.ModTime)
	}
	if zr.Name != "" || zr.Comment != "" {
		t.Errorf("gzip header carries a name %q or comment %q, want neither", zr.Name, zr.Comment)
	}
	if zr.OS != 255 {
		t.Errorf("gzip header OS byte is %d, want 255 (unknown)", zr.OS)
	}
}

// TestManifestListsEveryNamespace is the manifest entry's contract: one row per document,
// sorted, stating the namespace, its audience, the version, the document's own digest and
// size, and the archive path to read it from.
func TestManifestListsEveryNamespace(t *testing.T) {
	src := fixture()

	built, err := bundle.Build(src, 1<<20)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	_, members := readArchive(t, built.Body)

	var manifest bundle.Manifest
	if err := json.Unmarshal(members[bundle.ManifestName], &manifest); err != nil {
		t.Fatalf("manifest.json is not JSON: %v", err)
	}
	if manifest.Format != bundle.Format {
		t.Errorf("format is %d, want %d", manifest.Format, bundle.Format)
	}
	if manifest.ReleaseID != 42 || manifest.Channel != "live" || manifest.MinClientVersion != "0.3.0" {
		t.Errorf("manifest identity is %+v, want release 42 on live with min_client_version 0.3.0", manifest)
	}
	if manifest.ServerManifestSHA256 != src.ServerManifestSHA256 {
		t.Errorf("server manifest hash is %q, want %q", manifest.ServerManifestSHA256, src.ServerManifestSHA256)
	}
	if manifest.CreatedAt != "2026-10-01T09:00:00Z" {
		t.Errorf("created_at is %q, want the release's timestamp", manifest.CreatedAt)
	}

	if len(manifest.Entries) != 2 {
		t.Fatalf("manifest lists %d entries, want 2", len(manifest.Entries))
	}
	wantOrder := []string{"balance.weapons", "features.flags"}
	for i, entry := range manifest.Entries {
		if entry.Namespace != wantOrder[i] {
			t.Errorf("entry %d is %q, want %q (sorted)", i, entry.Namespace, wantOrder[i])
		}
		if entry.Audience != "server" {
			t.Errorf("entry %s audience is %q, want server", entry.Namespace, entry.Audience)
		}
		if entry.Path != "config/"+entry.Namespace+".json" {
			t.Errorf("entry %s path is %q", entry.Namespace, entry.Path)
		}
		body, ok := members[entry.Path]
		if !ok {
			t.Errorf("entry %s names a member the archive does not hold", entry.Namespace)
			continue
		}
		if entry.Size != int64(len(body)) {
			t.Errorf("entry %s size is %d, want %d", entry.Namespace, entry.Size, len(body))
		}
		sum := sha256.Sum256(body)
		if got := hex.EncodeToString(sum[:]); got != entry.SHA256 {
			t.Errorf("entry %s sha256 is %s, want %s", entry.Namespace, entry.SHA256, got)
		}
		if entry.Version < 1 {
			t.Errorf("entry %s version is %d", entry.Namespace, entry.Version)
		}
	}
}

// TestReleaseWithNoServerNamespaces covers the older release whose server manifest is NULL
// and the release that selected no server namespace: both assemble to an archive that is
// just its manifest, not an error. A game server asking for such a release has a valid,
// empty configuration.
func TestReleaseWithNoServerNamespaces(t *testing.T) {
	src := bundle.Source{
		ReleaseID:            7,
		Channel:              "dev",
		CreatedAt:            time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC),
		MinClientVersion:     "1.0.0",
		ServerManifestSHA256: "",
	}

	built, err := bundle.Build(src, 1<<20)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	names, members := readArchive(t, built.Body)
	if len(names) != 1 || names[0] != bundle.ManifestName {
		t.Fatalf("archive holds %v, want only %s", names, bundle.ManifestName)
	}
	if built.ETag != `"`+built.Digest+`"` {
		t.Errorf("ETag is %s, want the digest alone when the release has no revision", built.ETag)
	}
	var manifest bundle.Manifest
	if err := json.Unmarshal(members[bundle.ManifestName], &manifest); err != nil {
		t.Fatalf("manifest.json is not JSON: %v", err)
	}
	if len(manifest.Entries) != 0 {
		t.Errorf("manifest lists %d entries for a release with no server namespaces", len(manifest.Entries))
	}
}

// TestCeilingRefusesAtTheBoundary pins the cap in both directions: an artefact exactly at
// the ceiling is served, and one byte past it is refused with the release and the limit
// named — and with no body at all, because a truncated archive is the one outcome the
// refusal exists to prevent.
func TestCeilingRefusesAtTheBoundary(t *testing.T) {
	src := fixture()

	unbounded, err := bundle.Build(src, 1<<20)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	size := int64(len(unbounded.Body))

	t.Run("exactly at the ceiling", func(t *testing.T) {
		built, err := bundle.Build(src, size)
		if err != nil {
			t.Fatalf("Build at the ceiling of %d bytes: %v", size, err)
		}
		if len(built.Body) != int(size) {
			t.Errorf("built %d bytes, want %d", len(built.Body), size)
		}
		if !bytes.Equal(built.Body, unbounded.Body) {
			t.Error("the capped build differs from the unbounded one")
		}
	})

	t.Run("one byte under", func(t *testing.T) {
		built, err := bundle.Build(src, size-1)
		if err == nil {
			t.Fatalf("Build with a ceiling of %d bytes succeeded with a %d-byte artefact", size-1, len(built.Body))
		}
		var tooLarge *bundle.TooLargeError
		if !errors.As(err, &tooLarge) {
			t.Fatalf("error is %T (%v), want *bundle.TooLargeError", err, err)
		}
		if !errors.Is(err, bundle.ErrTooLarge) {
			t.Error("errors.Is(err, bundle.ErrTooLarge) is false")
		}
		if tooLarge.Limit != size-1 || tooLarge.ReleaseID != 42 {
			t.Errorf("refusal names release %d and limit %d, want 42 and %d", tooLarge.ReleaseID, tooLarge.Limit, size-1)
		}
		if len(built.Body) != 0 {
			t.Errorf("refusal returned %d bytes of body, want none", len(built.Body))
		}
		if !strings.Contains(err.Error(), "42") {
			t.Errorf("message %q does not name the release", err)
		}
	})
}

// TestRejectsUnsafeOrDuplicateNamespaces is the boundary that keeps an archive member path
// from being built out of a stored value: a name with a separator, a dot element, a NUL or
// a duplicate is a corrupted row, and it is refused rather than written.
func TestRejectsUnsafeOrDuplicateNamespaces(t *testing.T) {
	tests := []struct {
		name string
		docs []bundle.Doc
	}{
		{"parent directory", []bundle.Doc{{Namespace: "..", Body: []byte(`{}`)}}},
		{"traversal", []bundle.Doc{{Namespace: "../../etc/passwd", Body: []byte(`{}`)}}},
		{"absolute", []bundle.Doc{{Namespace: "/etc/passwd", Body: []byte(`{}`)}}},
		{"hidden", []bundle.Doc{{Namespace: ".git", Body: []byte(`{}`)}}},
		{"empty", []bundle.Doc{{Namespace: "", Body: []byte(`{}`)}}},
		{"NUL", []bundle.Doc{{Namespace: "a\x00b", Body: []byte(`{}`)}}},
		{"duplicate", []bundle.Doc{
			{Namespace: "a.b", Body: []byte(`{}`)},
			{Namespace: "a.b", Body: []byte(`{"x":1}`)},
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := bundle.Build(bundle.Source{
				ReleaseID:            1,
				Channel:              "dev",
				CreatedAt:            time.Unix(0, 0).UTC(),
				ServerManifestSHA256: "00",
				Docs:                 tt.docs,
			}, 1<<20)
			if err == nil {
				t.Fatal("Build accepted a namespace name it must refuse")
			}
			if !errors.Is(err, bundle.ErrInvalidSource) {
				t.Errorf("error is %v, want it to wrap ErrInvalidSource", err)
			}
		})
	}
}

// TestCacheKeepsValidatorForOversizedBodies covers the cache's one interesting rule: a
// bundle bigger than the budget is still cached for its validator, so a polling game
// server gets its 304 without the service rebuilding an artefact it cannot hold.
func TestCacheKeepsValidatorForOversizedBodies(t *testing.T) {
	built, err := bundle.Build(fixture(), 1<<20)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	cache := bundle.NewCache(int64(len(built.Body)) - 1)
	key := bundle.Key(42, "rev")
	if _, ok := cache.Lookup(key); ok {
		t.Fatal("an empty cache answered a lookup")
	}
	cache.Put(key, built)

	got, ok := cache.Lookup(key)
	if !ok {
		t.Fatal("cache dropped an entry it was given")
	}
	if got.ETag != built.ETag || got.Digest != built.Digest {
		t.Errorf("cached validator is %s/%s, want %s/%s", got.ETag, got.Digest, built.ETag, built.Digest)
	}
	if got.Body != nil {
		t.Errorf("cache retained %d bytes of a body that does not fit its budget", len(got.Body))
	}

	// A body that does fit is retained, so the common case answers a 200 from memory.
	roomy := bundle.NewCache(int64(len(built.Body)))
	roomy.Put(key, built)
	if got, ok := roomy.Lookup(key); !ok || len(got.Body) != len(built.Body) {
		t.Errorf("cache did not retain a body that fits its budget (%d bytes)", len(got.Body))
	}
}

// TestNilCacheIsUsable keeps the "not configured" case honest: a nil *Cache is what a test
// or a half-wired server has, and it must behave as a cache that never hits rather than
// panic.
func TestNilCacheIsUsable(t *testing.T) {
	var cache *bundle.Cache
	if _, ok := cache.Lookup("k"); ok {
		t.Error("a nil cache answered a lookup")
	}
	cache.Put("k", bundle.Built{})
	if cache.Len() != 0 {
		t.Error("a nil cache holds entries")
	}
}
