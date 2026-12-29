package recording_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
)

// digest returns the lowercase hex SHA-256 of b, the only spelling a recording may be
// addressed by.
func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func newBlobs(t *testing.T) *recording.Blobs {
	t.Helper()
	b, err := recording.NewBlobs(t.TempDir())
	if err != nil {
		t.Fatalf("NewBlobs: %v", err)
	}
	return b
}

// TestBlobsPutThenOpenRoundTrips is the storage contract: what goes in comes back, under the
// digest the caller declared, with the size it actually read.
func TestBlobsPutThenOpenRoundTrips(t *testing.T) {
	blobs := newBlobs(t)
	content := []byte("replay bytes\x00\x01\x02 not text")

	n, err := blobs.Put(context.Background(), bytes.NewReader(content), digest(content), int64(len(content)), 1<<20)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if n != int64(len(content)) {
		t.Errorf("Put read %d bytes, want %d", n, len(content))
	}

	f, info, err := blobs.Open(digest(content))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("read back %q, want %q", got, content)
	}
	if info.Size() != int64(len(content)) {
		t.Errorf("stored size %d, want %d", info.Size(), len(content))
	}
}

// TestBlobsPutRefusesADigestMismatch is the integrity rule: bytes that do not hash to the
// declared digest are refused and nothing is stored under that name.
func TestBlobsPutRefusesADigestMismatch(t *testing.T) {
	blobs := newBlobs(t)
	content := []byte("the real bytes")
	want := digest([]byte("some other bytes"))

	if _, err := blobs.Put(context.Background(), bytes.NewReader(content), want, int64(len(content)), 1<<20); !errors.Is(err, recording.ErrDigestMismatch) {
		t.Fatalf("Put error = %v, want ErrDigestMismatch", err)
	}
	if _, _, err := blobs.Open(want); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Open after a refused upload = %v, want a missing file", err)
	}
}

// TestBlobsPutRefusesASizeMismatch: the declared length is part of the metadata, so a body
// of a different length is refused even when the digest is right — the two must agree.
func TestBlobsPutRefusesASizeMismatch(t *testing.T) {
	blobs := newBlobs(t)
	content := []byte("twelve bytes")

	if _, err := blobs.Put(context.Background(), bytes.NewReader(content), digest(content), int64(len(content))+1, 1<<20); !errors.Is(err, recording.ErrSizeMismatch) {
		t.Fatalf("Put error = %v, want ErrSizeMismatch", err)
	}
}

// TestBlobsPutRefusesOverTheCap: the cap is enforced while streaming, so an oversized body
// costs one byte of disk beyond the limit rather than as much as the client sends.
func TestBlobsPutRefusesOverTheCap(t *testing.T) {
	blobs := newBlobs(t)
	content := bytes.Repeat([]byte("x"), 4096)

	if _, err := blobs.Put(context.Background(), bytes.NewReader(content), digest(content), int64(len(content)), 1024); !errors.Is(err, recording.ErrTooLarge) {
		t.Fatalf("Put error = %v, want ErrTooLarge", err)
	}
	if _, _, err := blobs.Open(digest(content)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Open after an oversized upload = %v, want a missing file", err)
	}
}

// TestBlobsRemoveIsIdempotent: the delete route has to succeed on a retry, so removing bytes
// that are already gone is not an error.
func TestBlobsRemoveIsIdempotent(t *testing.T) {
	blobs := newBlobs(t)
	content := []byte("delete me")

	if _, err := blobs.Put(context.Background(), bytes.NewReader(content), digest(content), int64(len(content)), 1<<20); err != nil {
		t.Fatalf("Put: %v", err)
	}
	removed, err := blobs.Remove(digest(content))
	if err != nil || !removed {
		t.Fatalf("Remove = (%v, %v), want (true, nil)", removed, err)
	}
	removed, err = blobs.Remove(digest(content))
	if err != nil || removed {
		t.Fatalf("second Remove = (%v, %v), want (false, nil)", removed, err)
	}
}

// TestBlobsRejectMalformedDigests keeps a caller-supplied string out of the filesystem: a
// digest is a path component, so only the one spelling that can be one is accepted.
func TestBlobsRejectMalformedDigests(t *testing.T) {
	blobs := newBlobs(t)

	for _, sha := range []string{
		"",
		"../etc/passwd",
		strings.Repeat("a", 63),
		strings.Repeat("A", 64), // uppercase is a different name, not a synonym
		strings.Repeat("g", 64),
	} {
		if _, _, err := blobs.Open(sha); !errors.Is(err, recording.ErrInvalidSHA) {
			t.Errorf("Open(%q) error = %v, want ErrInvalidSHA", sha, err)
		}
		if _, err := blobs.Remove(sha); !errors.Is(err, recording.ErrInvalidSHA) {
			t.Errorf("Remove(%q) error = %v, want ErrInvalidSHA", sha, err)
		}
		if _, err := blobs.Put(context.Background(), strings.NewReader("x"), sha, 1, 1<<20); !errors.Is(err, recording.ErrInvalidSHA) {
			t.Errorf("Put(%q) error = %v, want ErrInvalidSHA", sha, err)
		}
	}
}

// TestBlobsSweepTempsRemovesOnlyStaleFiles: an upload killed by SIGKILL leaves a temp file
// that nothing else will ever look at, and the sweep must not touch one still in flight.
func TestBlobsSweepTempsRemovesOnlyStaleFiles(t *testing.T) {
	blobs := newBlobs(t)
	tmp := filepath.Join(blobs.Root(), "tmp")

	stale := filepath.Join(tmp, "upload-stale")
	fresh := filepath.Join(tmp, "upload-fresh")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("partial"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	// Two hours old is comfortably past the one-hour cutoff.
	old := mustStat(t, stale).ModTime().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	n, err := blobs.SweepTemps()
	if err != nil {
		t.Fatalf("SweepTemps: %v", err)
	}
	if n != 1 {
		t.Errorf("SweepTemps removed %d files, want 1", n)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Error("the stale temp file survived the sweep")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("the fresh temp file was removed: %v", err)
	}
}

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return info
}
