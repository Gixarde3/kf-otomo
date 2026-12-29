package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
)

// TestAppendChunkDropsBytesTheDatabaseNeverRecorded: a crash after an append but before
// the database recorded it leaves the partial file longer than received_bytes. The next
// chunk starts at the recorded offset, so the leftover bytes must not survive.
func TestAppendChunkDropsBytesTheDatabaseNeverRecorded(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "00112233445566778899aabbccddeeff"
	ctx := context.Background()
	var staged []string
	stage := func(b []byte) string {
		p, err := s.StageChunk(ctx, id, bytes.NewReader(b), int64(len(b)))
		if err != nil {
			t.Fatal(err)
		}
		staged = append(staged, p) // the handler removes each after appending it
		return p
	}

	state, err := s.AppendChunk(id, 0, nil, stage([]byte("hello ")))
	if err != nil {
		t.Fatal(err)
	}
	// The lost append: on disk, never recorded.
	if _, err := s.AppendChunk(id, 6, state, stage([]byte("GARBAGE"))); err != nil {
		t.Fatal(err)
	}
	state, err = s.AppendChunk(id, 6, state, stage([]byte("world")))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("hello world"))
	want := hex.EncodeToString(sum[:])
	if got, _ := HashState(state); got != want {
		t.Fatalf("hash state = %s, want %s", got, want)
	}
	ref, err := s.Adopt(id, want, 11)
	if err != nil {
		t.Fatal(err)
	}
	f, n, err := s.Open(ref.SHA256)
	if err != nil || n != 11 {
		t.Fatalf("open = %v, %d", err, n)
	}
	f.Close()

	for _, p := range staged {
		_ = os.Remove(p)
	}

	// A chunk body of the wrong length leaves nothing behind.
	if _, err := s.StageChunk(ctx, id, bytes.NewReader([]byte("abc")), 5); err == nil {
		t.Fatal("a short chunk was accepted")
	}
	if _, err := s.StageChunk(ctx, id, bytes.NewReader([]byte("abcdef")), 5); err != ErrChunkTooLong {
		t.Fatalf("a long chunk = %v", err)
	}
	if files, _ := s.UploadFiles(); len(files) != 0 {
		t.Fatalf("left %d files", len(files))
	}
	if _, err := s.PartPath("../../etc"); err != ErrInvalidUploadID {
		t.Fatal("an id with a path in it was accepted")
	}
}
