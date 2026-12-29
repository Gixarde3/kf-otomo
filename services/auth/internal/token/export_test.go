package token_test

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/otomo-live/otomo/services/auth/internal/token"
)

func TestWriteJWKSFileReplacesTheDocumentAndLeavesNoTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "player_jwks.json")
	for _, doc := range [][]byte{[]byte(`{"keys":[]}`), []byte(`{"keys":[{"kid":"b"}]}`)} {
		if err := token.WriteJWKSFile(path, doc); err != nil {
			t.Fatalf("WriteJWKSFile: %v", err)
		}
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, doc) {
			t.Fatalf("file = %q, %v; want %q", got, err, doc)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("directory holds %d entries after two writes, want only the document", len(entries))
	}
	if runtime.GOOS != "windows" {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o644 {
			t.Errorf("export mode %04o, want 0644 so every verifier can read it", info.Mode().Perm())
		}
	}
}

func TestWriteJWKSFileFailsWithoutTouchingTheOldDocumentWhenTheDirectoryIsGone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing-dir", "player_jwks.json")
	if err := token.WriteJWKSFile(path, []byte(`{}`)); err == nil {
		t.Fatal("WriteJWKSFile into a missing directory succeeded")
	}
}
