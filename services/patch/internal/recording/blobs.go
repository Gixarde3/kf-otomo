// Blob storage for recordings: one file per distinct content, addressed by its SHA-256.
//
// The layout mirrors Config's release-blob writer on purpose — <root>/blobs/<ab>/<cd>/<sha>
// with a <root>/tmp for in-flight uploads — so that an operator who knows the release tree
// can read this one, and so that the commit step is the same atomic rename. It is a
// separate root, mounted read-write, because these bytes are Patch's own: Config never
// writes them and the release volume stays read-only to Patch.
//
// Nothing here is reachable from a content digest the caller chose freely: every path is
// built from a validated 64-character lowercase hex digest, which is what keeps a request
// id or a client-supplied string from becoming a path component.
package recording

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// blobsDir and tmpDir are the two directories under PATCH_RECORDING_ROOT. tmp must be
	// on the same filesystem as blobs, because the commit step is a rename.
	blobsDir = "blobs"
	tmpDir   = "tmp"

	// tempMaxAge is how old a file in tmp/ must be before SweepTemps removes it. A live
	// upload is younger by a wide margin at the only moment the sweep runs (start-up).
	tempMaxAge = time.Hour

	// dirMode is owner-writable and world-readable, matching the fan-out directories of
	// the release volume so a debugging uid can read both.
	dirMode fs.FileMode = 0o755
)

// Errors the handlers translate into COM-5 codes, alongside the ones in recording.go.
var (
	// ErrTooLarge: the body was longer than the configured cap. The upload is refused
	// rather than truncated or split; see the README's "Recordings" section for why there
	// is no chunked upload.
	ErrTooLarge = errors.New("recording is larger than the configured cap")
	// ErrDigestMismatch: the bytes hashed to something other than the digest the caller
	// declared. Nothing is stored.
	ErrDigestMismatch = errors.New("the bytes do not match the declared sha256")
	// ErrSizeMismatch: the bytes were not the declared length. Nothing is stored.
	ErrSizeMismatch = errors.New("the bytes are not the declared size")
)

// Blobs is the recording content store rooted at one writable directory. It is safe for
// concurrent use: every upload writes its own temp file, and the only shared step — the
// rename onto a digest's path — is atomic and idempotent, so two uploads of identical
// bytes both succeed and the second replaces the first with the same content.
type Blobs struct {
	root  string
	blobs string
	tmp   string
	disk  atomic.Int64
}

// NewBlobs prepares root and proves it is writable.
//
// The writability probe is the point of doing this at start-up: a recording volume mounted
// read-only, or not mounted at all, is a deployment mistake, and the worst moment to
// discover it is the first match that tries to save a replay. Failing here makes the
// container refuse to start, which is a problem somebody notices.
func NewBlobs(root string) (*Blobs, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("recording: root must not be empty")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("recording: resolve %q: %w", root, err)
	}

	b := &Blobs{root: abs, blobs: filepath.Join(abs, blobsDir), tmp: filepath.Join(abs, tmpDir)}
	for _, dir := range []string{b.blobs, b.tmp} {
		if err := os.MkdirAll(dir, dirMode); err != nil {
			return nil, fmt.Errorf("recording: create %s: %w", dir, err)
		}
	}

	probe, err := os.CreateTemp(b.tmp, "probe-*")
	if err != nil {
		return nil, fmt.Errorf("recording: %s is not writable: %w", b.tmp, err)
	}
	name := probe.Name()
	if err := probe.Close(); err != nil {
		return nil, fmt.Errorf("recording: %s is not writable: %w", b.tmp, err)
	}
	if err := os.Remove(name); err != nil {
		return nil, fmt.Errorf("recording: %s is not writable: %w", b.tmp, err)
	}
	return b, nil
}

// Root returns the absolute directory the store was built on.
func (b *Blobs) Root() string { return b.root }

// Ready reports whether the two directories are still there. It is a stat, cheap enough
// for a readiness probe per request; it does not re-test writability, which NewBlobs
// proved once at start-up.
func (b *Blobs) Ready() error {
	for _, dir := range []string{b.blobs, b.tmp} {
		info, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("recording: %s unusable: %w", dir, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("recording: %s is not a directory", dir)
		}
	}
	return nil
}

// Put streams r into the store and returns how many bytes it read. It is Stage followed by
// Commit, for callers that have no index row to write in between.
func (b *Blobs) Put(ctx context.Context, r io.Reader, want string, wantSize, maxBytes int64) (int64, error) {
	st, n, err := b.Stage(ctx, r, want, wantSize, maxBytes)
	if err != nil {
		return n, err
	}
	if err := st.Commit(); err != nil {
		return n, err
	}
	return n, nil
}

// Staged is a verified upload waiting in tmp/ to be renamed to its digest. Nothing is visible to
// readers until Commit.
type Staged struct {
	b    *Blobs
	name string
	sha  string
	done bool
}

// Stage streams r into a temp file inside the volume, hashing as it goes, and returns it
// verified but not yet in place.
//
// The split exists for one reason: the index row must exist before the bytes appear under their
// digest, never after. An upload that the index then refuses (a conflict, a lost race) is
// discarded without ever having been a blob, so it cannot leave an orphan, and the retention
// sweep, which deletes the row first and the bytes second, cannot delete bytes a concurrent
// upload has already indexed (see RemoveUnlessReferenced).
//
// The copy stops one byte past maxBytes, so an oversized upload costs one byte of disk beyond
// the cap. wantSize of 0 or less means "do not check the length".
func (b *Blobs) Stage(ctx context.Context, r io.Reader, want string, wantSize, maxBytes int64) (*Staged, int64, error) {
	if !ValidateSHA(want) {
		return nil, 0, ErrInvalidSHA
	}
	tmp, err := os.CreateTemp(b.tmp, "upload-*")
	if err != nil {
		return nil, 0, fmt.Errorf("recording: create temp file: %w", err)
	}
	name := tmp.Name()
	ok := false
	defer func() {
		_ = tmp.Close()
		if !ok {
			_ = os.Remove(name)
		}
	}()

	h := sha256.New()
	src := &contextReader{ctx: ctx, r: r}
	if maxBytes > 0 {
		src.r = &limitReader{r: r, remaining: maxBytes + 1}
	}
	n, err := io.Copy(io.MultiWriter(tmp, h), src)
	if err != nil {
		return nil, n, fmt.Errorf("recording: write: %w", err)
	}
	if maxBytes > 0 && n > maxBytes {
		return nil, n, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, maxBytes)
	}
	if wantSize > 0 && n != wantSize {
		return nil, n, fmt.Errorf("%w: read %d bytes, declared %d", ErrSizeMismatch, n, wantSize)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); sum != want {
		return nil, n, fmt.Errorf("%w: hashed %s", ErrDigestMismatch, sum)
	}
	if err := tmp.Sync(); err != nil {
		return nil, n, fmt.Errorf("recording: sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, n, fmt.Errorf("recording: close: %w", err)
	}
	ok = true
	return &Staged{b: b, name: name, sha: want}, n, nil
}

// Commit renames the staged file to its digest's path. Renaming over an existing copy is fine:
// the content is identical by construction.
func (s *Staged) Commit() error {
	if s.done {
		return nil
	}
	s.done = true
	dst := s.b.path(s.sha)
	if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
		_ = os.Remove(s.name)
		return fmt.Errorf("recording: create fan-out directory: %w", err)
	}
	// A rename onto a path another process is moving at that instant can fail transiently
	// (Windows reports "access denied"); the destination's content is identical, so retry briefly.
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if err = os.Rename(s.name, dst); err == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 5 * time.Millisecond)
	}
	_ = os.Remove(s.name)
	return fmt.Errorf("recording: commit: %w", err)
}

// Discard drops the staged file. Safe to call after Commit.
func (s *Staged) Discard() {
	if s == nil || s.done {
		return
	}
	s.done = true
	_ = os.Remove(s.name)
}

// Open opens one stored recording for reading and returns its FileInfo. The caller closes
// the file. A missing file, a directory planted at the name, or any other non-regular file
// is an error; the handler collapses all of them to a 404, because to a client there is
// simply no recording there.
func (b *Blobs) Open(sha string) (*os.File, fs.FileInfo, error) {
	if !ValidateSHA(sha) {
		return nil, nil, ErrInvalidSHA
	}
	f, err := os.Open(b.path(sha))
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("recording: stat %s: %w", sha, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("recording: %s is not a regular file", sha)
	}
	return f, info, nil
}

// Remove deletes the content stored under sha and reports whether a file was removed.
// Deleting what is already gone is not an error: the delete route is idempotent, and a
// retried delete has to succeed.
//
// The caller decides whether the content is still referenced. A digest may be shared by
// two recordings (a retry under a new id), so removing the file unconditionally would
// break the other one; internal/api asks the index first.
func (b *Blobs) Remove(sha string) (bool, error) {
	if !ValidateSHA(sha) {
		return false, ErrInvalidSHA
	}
	err := os.Remove(b.path(sha))
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("recording: remove %s: %w", sha, err)
	}
}

// RemoveUnlessReferenced deletes the content stored under sha unless the index names it, and
// reports whether it was deleted.
//
// A plain "check the index, then remove the file" can destroy bytes a concurrent upload has just
// indexed. So the file is first moved aside into tmp/, the index is asked after that, and the file
// is moved back (or, if the upload already put a fresh copy in place, the spare is dropped) when
// the answer is "referenced". An upload writes its index row before it renames its bytes into
// place, so whichever order the two interleave in, a row never ends up without bytes.
func (b *Blobs) RemoveUnlessReferenced(sha string, referenced func() (bool, error)) (bool, error) {
	if !ValidateSHA(sha) {
		return false, ErrInvalidSHA
	}
	src := b.path(sha)
	trash := filepath.Join(b.tmp, fmt.Sprintf("trash-%s-%d", sha, time.Now().UnixNano()))
	if err := os.Rename(src, trash); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("recording: move %s aside: %w", sha, err)
	}
	ref, err := referenced()
	if err != nil || ref {
		if _, statErr := os.Stat(src); statErr == nil {
			_ = os.Remove(trash) // an upload already restored a copy
		} else {
			_ = os.MkdirAll(filepath.Dir(src), dirMode)
			if renameErr := os.Rename(trash, src); renameErr != nil {
				return false, errors.Join(err, fmt.Errorf("recording: restore %s: %w", sha, renameErr))
			}
		}
		return false, err
	}
	_ = os.Remove(trash)
	return true, nil
}

// BlobFile is one stored file found by Walk.
type BlobFile struct {
	SHA     string
	Size    int64
	ModTime time.Time
}

// Walk lists every regular file under blobs/ whose name is a digest, and records the total size
// as DiskBytes. Files that are not digests are ignored.
func (b *Blobs) Walk() ([]BlobFile, error) {
	var out []BlobFile
	var total int64
	err := filepath.WalkDir(b.blobs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !ValidateSHA(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		total += info.Size()
		out = append(out, BlobFile{SHA: d.Name(), Size: info.Size(), ModTime: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("recording: walk %s: %w", b.blobs, err)
	}
	b.disk.Store(total)
	return out, nil
}

// DiskBytes is the total size of the blob files at the last Walk, including any no row names.
// The disk cap uses the larger of this and the index's own total, so orphans count against it.
func (b *Blobs) DiskBytes() int64 { return b.disk.Load() }

// SetDiskBytes sets the figure DiskBytes reports, for a copy that takes it from another copy's
// walk of the same volume instead of walking itself.
func (b *Blobs) SetDiskBytes(n int64) { b.disk.Store(n) }

// SweepTemps removes upload temp files older than tempMaxAge and reports how many it
// removed. Run once at start-up.
//
// It exists because the deferred cleanup in Put cannot run if the process is killed: a
// container that is OOM-killed mid-upload leaves its temp file behind, and a service that
// is killed often would slowly fill the volume. An upload in flight when this runs is
// younger than an hour by a wide margin, so it is safe.
func (b *Blobs) SweepTemps() (int, error) {
	entries, err := os.ReadDir(b.tmp)
	if err != nil {
		return 0, fmt.Errorf("recording: read %s: %w", b.tmp, err)
	}
	cutoff := time.Now().Add(-tempMaxAge)
	removed := 0
	var failed []error
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			failed = append(failed, err)
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(b.tmp, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failed = append(failed, err)
			continue
		}
		removed++
	}
	return removed, errors.Join(failed...)
}

// path returns the storage path for a digest, fanning out on its first two byte pairs:
// blobs/ab/cd/abcd…. Two levels keep any one directory to a manageable number of entries
// on a volume that accumulates every recording ever made.
func (b *Blobs) path(sha string) string {
	return filepath.Join(b.blobs, sha[0:2], sha[2:4], sha)
}

// limitReader stops after remaining bytes, so io.Copy ends at the cap instead of reading
// whatever the client is willing to send.
type limitReader struct {
	r         io.Reader
	remaining int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

// contextReader makes a plain io.Reader honour a context, so a client that disconnects
// aborts an upload that io.Copy would otherwise run to completion.
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
