package logstore

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"uuid"
)

func newStore(t *testing.T, max int64) *Store {
	t.Helper()
	s, err := New(t.TempDir(), max)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPutOpenDelete(t *testing.T) {
	s := newStore(t, 1<<20)
	id := uuid.New()
	if err := s.Put(id, []byte("hello log")); err != nil {
		t.Fatal(err)
	}
	if s.Used() != 9 {
		t.Errorf("used %d", s.Used())
	}
	f, info, err := s.Open(id)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "hello log" || info.Size() != 9 {
		t.Errorf("read %q size %d", b, info.Size())
	}
	// The file sits under the fan-out directory named after the uuid, and nowhere else.
	want := filepath.Join(s.root, "logs", id.String()[:2], id.String())
	if _, err := os.Stat(want); err != nil {
		t.Errorf("not at %s: %v", want, err)
	}
	s.Delete(id)
	if s.Used() != 0 {
		t.Errorf("used %d after delete", s.Used())
	}
	if f, _, err := s.Open(id); err == nil {
		f.Close()
		t.Error("opened a deleted log")
	}
	s.Delete(id) // deleting twice is not an error
}

func TestCapRefusesAndReleasesTheReservation(t *testing.T) {
	s := newStore(t, 100)
	if err := s.Put(uuid.New(), []byte(strings.Repeat("a", 60))); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(uuid.New(), []byte(strings.Repeat("b", 60))); !errors.Is(err, ErrFull) {
		t.Fatalf("got %v, want ErrFull", err)
	}
	if s.Used() != 60 {
		t.Errorf("a refused write changed used to %d", s.Used())
	}
	if err := s.Put(uuid.New(), []byte(strings.Repeat("c", 40))); err != nil {
		t.Errorf("a write that fits was refused: %v", err)
	}
}

func TestConcurrentWritesCannotPassTheCap(t *testing.T) {
	s := newStore(t, 1000)
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s.Put(uuid.New(), []byte(strings.Repeat("x", 100))) == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 10 || s.Used() != 1000 {
		t.Errorf("%d writes succeeded, used %d; want 10 and 1000", ok, s.Used())
	}
	total, err := s.Recount()
	if err != nil || total != 1000 {
		t.Errorf("recount %d %v", total, err)
	}
}

func TestNewCountsWhatIsThere(t *testing.T) {
	dir := t.TempDir()
	s1, _ := New(dir, 1<<20)
	_ = s1.Put(uuid.New(), []byte("12345"))
	s2, err := New(dir, 1<<20)
	if err != nil || s2.Used() != 5 {
		t.Fatalf("used %d err %v", s2.Used(), err)
	}
}

func TestWalkIgnoresFilesThatAreNotUUIDs(t *testing.T) {
	s := newStore(t, 1<<20)
	stray := filepath.Join(s.logs(), "ab", "not-a-uuid")
	_ = os.MkdirAll(filepath.Dir(stray), 0o750)
	_ = os.WriteFile(stray, []byte("x"), 0o640)
	id := uuid.New()
	_ = s.Put(id, []byte("y"))
	files, err := s.Walk()
	if err != nil || len(files) != 1 || files[0].ID != id {
		t.Fatalf("%v %v", files, err)
	}
	if _, err := os.Stat(stray); err != nil {
		t.Error("a file the store did not write was touched")
	}
}

func TestSweepTempsRemovesOnlyOldFiles(t *testing.T) {
	s := newStore(t, 1<<20)
	old := filepath.Join(s.tmp(), "log-old")
	fresh := filepath.Join(s.tmp(), "log-fresh")
	_ = os.WriteFile(old, []byte("x"), 0o640)
	_ = os.WriteFile(fresh, []byte("x"), 0o640)
	past := time.Now().Add(-2 * TempMaxAge)
	_ = os.Chtimes(old, past, past)
	if n := s.SweepTemps(time.Now()); n != 1 {
		t.Errorf("removed %d", n)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("a fresh temp file was removed")
	}
}

func TestPutLeavesNoTempFileBehind(t *testing.T) {
	s := newStore(t, 1<<20)
	_ = s.Put(uuid.New(), []byte("x"))
	entries, _ := os.ReadDir(s.tmp())
	if len(entries) != 0 {
		t.Errorf("%d files left in tmp", len(entries))
	}
}

func TestNewRefusesAnEmptyRoot(t *testing.T) {
	if _, err := New("  ", 1); err == nil {
		t.Error("accepted")
	}
}
