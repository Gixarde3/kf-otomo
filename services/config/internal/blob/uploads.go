package blob

// Partial files of chunked uploads (design/02-config.md §4c). They live in uploads/ under
// the store's root, beside blobs/ and tmp/ and on the same filesystem, so completing an
// upload is a rename. They are not in tmp/: SweepTemps clears tmp/ of anything older than an
// hour at start-up, and an upload session may legitimately last a day.

import (
	"context"
	"crypto/sha256"
	"encoding"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const uploadsDir = "uploads"

// ErrInvalidUploadID is returned for an upload id that is not 32 lowercase hex characters.
// Like the hash check, it is what keeps a caller-supplied id from naming a path elsewhere.
var ErrInvalidUploadID = errors.New("not an upload id")

// ValidUploadID reports whether id has the shape NewUploadID produces.
func ValidUploadID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (s *Store) uploadsRoot() string { return filepath.Join(s.root, uploadsDir) }

// PartPath is where the received bytes of upload id are kept.
func (s *Store) PartPath(id string) (string, error) {
	if !ValidUploadID(id) {
		return "", ErrInvalidUploadID
	}
	return filepath.Join(s.uploadsRoot(), id+".part"), nil
}

// StageChunk writes exactly n bytes of r to a new file beside the partial files and returns
// its path. The caller appends it with AppendChunk and removes it either way. A body shorter
// or longer than n is an error (io.ErrUnexpectedEOF or ErrChunkTooLong), and leaves nothing.
func (s *Store) StageChunk(ctx context.Context, id string, r io.Reader, n int64) (string, error) {
	if !ValidUploadID(id) {
		return "", ErrInvalidUploadID
	}
	if err := os.MkdirAll(s.uploadsRoot(), dirMode); err != nil {
		return "", fmt.Errorf("blob: create %s: %w", uploadsDir, err)
	}
	f, err := os.CreateTemp(s.uploadsRoot(), id+".chunk-*")
	if err != nil {
		return "", fmt.Errorf("blob: create chunk file: %w", err)
	}
	name := f.Name()
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(name)
		}
	}()

	got, err := io.Copy(f, io.LimitReader(&contextReader{ctx: ctx, r: r}, n))
	if err != nil {
		return "", fmt.Errorf("blob: write chunk: %w", err)
	}
	if got != n {
		return "", io.ErrUnexpectedEOF
	}
	// One byte more than announced is a client error, not something to truncate silently.
	var one [1]byte
	if m, _ := r.Read(one[:]); m > 0 {
		return "", ErrChunkTooLong
	}
	if err := f.Sync(); err != nil {
		return "", fmt.Errorf("blob: sync chunk: %w", err)
	}
	ok = true
	return name, nil
}

// ErrChunkTooLong is a chunk body longer than its Content-Range said.
var ErrChunkTooLong = errors.New("chunk body is longer than its range")

// AppendChunk appends the staged chunk file to upload id's partial file at offset (the
// bytes received so far), first cutting the partial file back to offset: a crash after an
// append but before the database recorded it leaves extra bytes there, which this drops.
// state is the marshalled SHA-256 state over the first offset bytes (nil at offset 0); the
// returned state covers the chunk too. The partial file is synced before returning.
func (s *Store) AppendChunk(id string, offset int64, state []byte, chunkPath string) ([]byte, error) {
	part, err := s.PartPath(id)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	if len(state) > 0 {
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
			return nil, fmt.Errorf("blob: restore hash state: %w", err)
		}
	}

	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("blob: open partial file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("blob: stat partial file: %w", err)
	}
	if info.Size() < offset {
		// The database says these bytes arrived and the disk does not have them: the volume
		// lost data. Nothing appended now could make the file right.
		return nil, fmt.Errorf("blob: partial file of %s holds %d bytes, %d were recorded: %w", id, info.Size(), offset, ErrPartialLost)
	}
	if err := f.Truncate(offset); err != nil {
		return nil, fmt.Errorf("blob: truncate partial file: %w", err)
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, fmt.Errorf("blob: seek partial file: %w", err)
	}

	chunk, err := os.Open(chunkPath)
	if err != nil {
		return nil, fmt.Errorf("blob: open chunk: %w", err)
	}
	defer chunk.Close()
	if _, err := io.Copy(io.MultiWriter(f, h), chunk); err != nil {
		return nil, fmt.Errorf("blob: append chunk: %w", err)
	}
	if err := f.Sync(); err != nil {
		return nil, fmt.Errorf("blob: sync partial file: %w", err)
	}
	return marshalHash(h)
}

// ErrPartialLost is a partial file shorter than the bytes recorded for it.
var ErrPartialLost = errors.New("partial upload file lost bytes")

// HashState returns the SHA-256 digest (lowercase hex) a marshalled state stands for.
func HashState(state []byte) (string, error) {
	h := sha256.New()
	if len(state) > 0 {
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
			return "", fmt.Errorf("blob: restore hash state: %w", err)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func marshalHash(h hash.Hash) ([]byte, error) {
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return nil, errors.New("blob: sha256 state cannot be saved")
	}
	return m.MarshalBinary()
}

// Adopt moves upload id's complete partial file into the store under sha, whose size it
// must have. It does not re-hash: the caller verified sha from the saved hash state over
// exactly these bytes. If the content is already stored, the partial file is dropped.
func (s *Store) Adopt(id, sha string, size int64) (Ref, error) {
	part, err := s.PartPath(id)
	if err != nil {
		return Ref{}, err
	}
	dst, err := s.validPath(sha)
	if err != nil {
		return Ref{}, err
	}
	info, err := os.Stat(part)
	if err != nil {
		return Ref{}, fmt.Errorf("blob: stat partial file: %w", err)
	}
	if info.Size() != size {
		return Ref{}, fmt.Errorf("blob: partial file of %s holds %d bytes, want %d: %w", id, info.Size(), size, ErrPartialLost)
	}
	if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
		return Ref{}, fmt.Errorf("blob: create fan-out directory: %w", err)
	}
	if _, err := os.Stat(dst); err == nil {
		_ = os.Remove(part)
		return Ref{SHA256: sha, Size: size}, nil
	}
	if err := os.Chmod(part, 0o644); err != nil {
		return Ref{}, fmt.Errorf("blob: chmod partial file: %w", err)
	}
	if err := os.Rename(part, dst); err != nil {
		return Ref{}, fmt.Errorf("blob: commit upload: %w", err)
	}
	return Ref{SHA256: sha, Size: size}, nil
}

// RemoveUpload deletes upload id's partial file and any staged chunks. A missing file is
// not an error.
func (s *Store) RemoveUpload(id string) error {
	if !ValidUploadID(id) {
		return ErrInvalidUploadID
	}
	entries, err := os.ReadDir(s.uploadsRoot())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("blob: read %s: %w", uploadsDir, err)
	}
	var failed []error
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), id+".") {
			if err := os.Remove(filepath.Join(s.uploadsRoot(), e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				failed = append(failed, err)
			}
		}
	}
	return errors.Join(failed...)
}

// UploadFile is one file in uploads/: the upload it belongs to and when it last changed.
type UploadFile struct {
	UploadID string
	Name     string
	ModTime  time.Time
}

// UploadFiles lists the files in uploads/, for the sweeper to match against the sessions
// the database still has. Names that belong to no valid upload id are listed too (with an
// empty UploadID), so they can be removed.
func (s *Store) UploadFiles() ([]UploadFile, error) {
	entries, err := os.ReadDir(s.uploadsRoot())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("blob: read %s: %w", uploadsDir, err)
	}
	out := make([]UploadFile, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		id, _, _ := strings.Cut(e.Name(), ".")
		if !ValidUploadID(id) {
			id = ""
		}
		out = append(out, UploadFile{UploadID: id, Name: e.Name(), ModTime: info.ModTime()})
	}
	return out, nil
}

// RemoveUploadFile removes one file UploadFiles listed.
func (s *Store) RemoveUploadFile(name string) error {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return fmt.Errorf("blob: %q is not an upload file name", name)
	}
	err := os.Remove(filepath.Join(s.uploadsRoot(), name))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
