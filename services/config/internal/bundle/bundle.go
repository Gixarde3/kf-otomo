// Package bundle assembles one published release's server configuration into a single
// gzipped tar artefact, for a game server that wants the whole configuration as one
// download rather than a file per namespace.
//
// The package exists to make one promise: **the same release always produces the same
// bytes**. A game server compares digests to decide whether anything changed, and the
// HTTP route in front of this package derives its ETag from the archive digest, so an
// assembly that varied run to run — because a tar header carried the wall clock, or
// because a Go map iterated in a different order — would defeat both. Every varying
// input is therefore pinned here:
//
//   - entries are sorted by namespace, so the order is a function of the release and
//     not of how the caller happened to collect them;
//   - tar headers carry a fixed modification time (the Unix epoch), uid 0, gid 0, no
//     owner names, mode 0644 and USTAR format, so no PAX extended header (which records
//     access and change times) is ever written;
//   - the gzip header carries the same fixed time and the "unknown OS" byte.
//
// Build is a pure function of its Source: it reads nothing from disk, the clock or the
// environment, which is what makes that promise testable by calling it twice.
package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

const (
	// ManifestName is the archive member holding the bundle manifest. It is written
	// first, so a consumer that streams the archive can read what is in it before it
	// has unwrapped a single document.
	ManifestName = "manifest.json"

	// configDir is the archive directory the namespace documents live under. A
	// namespace "balance.weapons" is the member "config/balance.weapons.json".
	configDir = "config"

	// Format is the version of the manifest document inside the archive. A consumer
	// that does not recognise it should reject the bundle rather than guess.
	Format = 1

	// fileMode is the permission every member is written with. A game server unpacks
	// into its own directory, so the mode is a formality; pinning it is what stops
	// the archive from depending on the umask of the process that built it.
	fileMode = 0o644
)

// epoch is the modification time stamped on every tar member and in the gzip header.
// The Unix epoch rather than time.Time{} because tar cannot encode a year before 1970:
// the zero time would fail to encode and force Go to emit a PAX header.
var epoch = time.Unix(0, 0).UTC()

// ErrInvalidSource is returned by Build for a source that cannot describe a bundle:
// no release id, a namespace name that could escape the archive, two documents for one
// namespace. It is a bug or a corrupted row rather than a client error, so the HTTP
// layer answers 500 rather than 400.
var ErrInvalidSource = errors.New("invalid bundle source")

// TooLargeError is returned when the artefact would exceed the ceiling it was built
// against. It carries the ceiling and the release so the HTTP layer can refuse with a
// message that names both, and it is returned *instead of* a partial archive: Build
// aborts at the first write that would cross the limit and returns no body at all,
// because a truncated archive that hashed correctly is worse than an error.
type TooLargeError struct {
	ReleaseID int64
	Limit     int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("release %d assembles to more than the %d-byte bundle ceiling", e.ReleaseID, e.Limit)
}

// Is makes errors.Is(err, ErrTooLarge) work, so a caller can switch on the class
// without an errors.As for the concrete type.
func (e *TooLargeError) Is(target error) bool { return target == ErrTooLarge }

// ErrTooLarge is TooLargeError's sentinel.
var ErrTooLarge = errors.New("bundle exceeds its size ceiling")

// Doc is one namespace document, exactly as it will appear in the archive.
// Audience is carried into the manifest, not used to filter: the caller decides which
// namespaces belong in a server bundle (the release's server manifest), and Build
// records what it was given so the consumer can see it too.
type Doc struct {
	Namespace string
	Audience  string
	Version   int
	SHA256    string
	Body      []byte
}

// Source is everything Build needs: the release's identity and its documents. Docs may
// arrive in any order; Build sorts them.
type Source struct {
	ReleaseID            int64
	Channel              string
	CreatedAt            time.Time
	MinClientVersion     string
	ServerManifestSHA256 string
	Docs                 []Doc
}

// Entry is one namespace in the bundle manifest.
type Entry struct {
	Namespace string `json:"namespace"`
	Audience  string `json:"audience"`
	Version   int    `json:"version"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	Path      string `json:"path"`
}

// Manifest is the document written to ManifestName. It states what the archive holds
// and what each document hashed to when the release was published, so a consumer can
// verify every member against the manifest it found inside the same archive, without a
// second request.
type Manifest struct {
	Format               int     `json:"format"`
	ReleaseID            int64   `json:"release_id"`
	Channel              string  `json:"channel"`
	CreatedAt            string  `json:"created_at"`
	MinClientVersion     string  `json:"min_client_version"`
	ServerManifestSHA256 string  `json:"server_manifest_sha256"`
	Entries              []Entry `json:"entries"`
}

// Built is a finished artefact. Body is immutable once returned, which is what lets the
// cache in this package hand the same slice to concurrent readers.
type Built struct {
	Body     []byte
	Digest   string // lowercase hex SHA-256 of Body
	ETag     string // strong validator: the release revision and Digest
	Manifest Manifest
}

// Build assembles src into a gzipped tar and returns it with its digest and ETag.
// maxBytes is the ceiling on the compressed artefact — the bytes a consumer downloads —
// and must be positive; crossing it returns a *TooLargeError and no body.
func Build(src Source, maxBytes int64) (Built, error) {
	if maxBytes <= 0 {
		return Built{}, fmt.Errorf("%w: ceiling %d is not positive", ErrInvalidSource, maxBytes)
	}
	if src.ReleaseID < 1 {
		return Built{}, fmt.Errorf("%w: release id %d is not positive", ErrInvalidSource, src.ReleaseID)
	}

	docs := append([]Doc(nil), src.Docs...)
	sort.Slice(docs, func(i, j int) bool { return docs[i].Namespace < docs[j].Namespace })

	manifest := Manifest{
		Format:               Format,
		ReleaseID:            src.ReleaseID,
		Channel:              src.Channel,
		CreatedAt:            src.CreatedAt.UTC().Format(time.RFC3339),
		MinClientVersion:     src.MinClientVersion,
		ServerManifestSHA256: src.ServerManifestSHA256,
		Entries:              make([]Entry, 0, len(docs)),
	}
	for i, d := range docs {
		if err := validateNamespace(d.Namespace); err != nil {
			return Built{}, err
		}
		if i > 0 && docs[i-1].Namespace == d.Namespace {
			return Built{}, fmt.Errorf("%w: namespace %q appears twice", ErrInvalidSource, d.Namespace)
		}
		manifest.Entries = append(manifest.Entries, Entry{
			Namespace: d.Namespace,
			Audience:  d.Audience,
			Version:   d.Version,
			SHA256:    d.SHA256,
			Size:      int64(len(d.Body)),
			Path:      memberName(d.Namespace),
		})
	}

	// The manifest is marshalled by encoding/json, which sorts map keys and writes
	// struct fields in declaration order; both are fixed, so this is deterministic. It
	// is not canonicalised the way a published document is: nothing hashes this
	// document on its own, and the archive digest covers it as bytes.
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return Built{}, fmt.Errorf("marshal bundle manifest: %w", err)
	}

	var buf bytes.Buffer
	capped := &capWriter{w: &buf, max: maxBytes, releaseID: src.ReleaseID}

	zw, err := gzip.NewWriterLevel(capped, gzip.DefaultCompression)
	if err != nil {
		return Built{}, fmt.Errorf("gzip: %w", err)
	}
	zw.Header.ModTime = epoch
	zw.Header.OS = 255 // "unknown", so the byte does not name the builder's platform

	tw := tar.NewWriter(zw)
	if err := writeMember(tw, ManifestName, manifestBytes); err != nil {
		return Built{}, err
	}
	for _, d := range docs {
		if err := writeMember(tw, memberName(d.Namespace), d.Body); err != nil {
			return Built{}, err
		}
	}
	// Close order matters and each close can fail: tar.Close writes the two
	// end-of-archive blocks and gzip.Close flushes the compressed stream into the cap
	// writer, so an oversized artefact is caught here as well as on any earlier write.
	if err := tw.Close(); err != nil {
		return Built{}, wrapWrite(err)
	}
	if err := zw.Close(); err != nil {
		return Built{}, wrapWrite(err)
	}

	digest := digestHex(buf.Bytes())
	return Built{
		Body:     buf.Bytes(),
		Digest:   digest,
		ETag:     etag(src.ServerManifestSHA256, digest),
		Manifest: manifest,
	}, nil
}

// DigestHex returns the lowercase hex SHA-256 of b. It is the spelling every digest in
// this service uses: blob names, manifest hashes and the Digest response header.
func DigestHex(b []byte) string { return digestHex(b) }

func digestHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// etag builds the strong validator from the release's revision and the archive digest.
// The revision is the stored server-manifest hash: a release is immutable, so that hash
// changes exactly when the release's server-visible content does, and pairing it with
// the digest means a validator can never collide across two releases that happened to
// assemble to the same bytes. A release written before server manifests existed has no
// revision, and then the digest alone is the validator.
func etag(revision, digest string) string {
	if revision == "" {
		return `"` + digest + `"`
	}
	return `"` + revision + "-" + digest + `"`
}

// memberName is the archive path for a namespace document.
func memberName(namespace string) string {
	return configDir + "/" + namespace + ".json"
}

// validateNamespace rejects a name that could escape the archive or collide with the
// manifest. The service's own rule (internal/api's namespaceNameRE) is stricter than
// this; repeating the safe subset here keeps the package's promise — no member path
// built from a stored value can point outside the archive — true on its own.
func validateNamespace(namespace string) error {
	switch {
	case namespace == "":
		return fmt.Errorf("%w: empty namespace", ErrInvalidSource)
	case namespace == "." || namespace == "..":
		return fmt.Errorf("%w: namespace %q is a path element", ErrInvalidSource, namespace)
	case strings.HasPrefix(namespace, "."):
		return fmt.Errorf("%w: namespace %q starts with a dot", ErrInvalidSource, namespace)
	case strings.ContainsAny(namespace, "/\\\x00"):
		return fmt.Errorf("%w: namespace %q contains a path separator or NUL", ErrInvalidSource, namespace)
	}
	return nil
}

// writeMember appends one regular file. Format is stated as USTAR rather than left to
// the writer's default, which would silently fall back to a PAX header — and a PAX
// header records access and change times, which are not inputs to this function and
// would make two builds of one release differ.
func writeMember(tw *tar.Writer, name string, body []byte) error {
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     fileMode,
		Size:     int64(len(body)),
		ModTime:  epoch,
		Format:   tar.FormatUSTAR,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("tar header %q: %w", name, err)
	}
	if _, err := tw.Write(body); err != nil {
		return wrapWrite(fmt.Errorf("tar member %q: %w", name, err))
	}
	return nil
}

// capWriter enforces the ceiling while the archive is being written, so an oversized
// release is refused at the first byte past the limit rather than after the whole body
// has been held in memory. It refuses the write as a whole — it never writes a prefix
// and then reports the error — because a partially written member is exactly the
// truncated archive this refusal exists to avoid.
type capWriter struct {
	w         io.Writer
	max       int64
	written   int64
	releaseID int64
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.written+int64(len(p)) > c.max {
		return 0, &TooLargeError{ReleaseID: c.releaseID, Limit: c.max}
	}
	n, err := c.w.Write(p)
	c.written += int64(n)
	return n, err
}

// wrapWrite turns the cap writer's error into the typed refusal even when it arrives
// wrapped by tar or gzip, which both return the underlying write error unchanged but
// may add context of their own.
func wrapWrite(err error) error {
	var tooLarge *TooLargeError
	if errors.As(err, &tooLarge) {
		return tooLarge
	}
	return err
}
