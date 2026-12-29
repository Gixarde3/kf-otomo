// Package logstore keeps uploaded crash logs as files on the service's own volume.
//
// One file per crash event, named by the event's server-minted UUID, under <root>/logs/<ab>/<uuid>.
// No client string is ever part of a path: the only name that reaches the filesystem is a UUID the
// service generated, and every read re-parses it as one. Writes go to <root>/tmp first and are renamed
// into place, so a crash of this process leaves a stray temp file (swept) and never a half-written log
// under a real name.
//
// The store has a total byte cap. A write that would pass it is refused with ErrFull, which the
// caller treats as "keep the report, drop the log". The cap is the second line of defence behind the
// per-player crash quota: even a fleet of accounts cannot fill the volume.
//
// Each volume has an identity: a random UUID written to <root>/volume-id the first time any copy of the
// service opens it. Copies that mount one shared volume read the same id; copies with a volume each
// have different ids. The id is stored with every log's row, so a copy only ever evicts logs on its
// own volume and never marks another volume's log removed because it could not see the file
// (design/38-replica-audit.md, risk 4). One volume shared by every copy is the supported shape: with
// separate volumes nothing is lost, but a log can only be downloaded through the copy that stored it.
package logstore

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"uuid"
)

const (
	logsDir    = "logs"
	tmpDir     = "tmp"
	volumeFile = "volume-id"

	dirMode  fs.FileMode = 0o750
	fileMode fs.FileMode = 0o640

	// TempMaxAge is how old a file in tmp/ must be before the sweep removes it.
	TempMaxAge = time.Hour
)

// ErrFull is returned when a write would pass the byte cap.
var ErrFull = errors.New("the log volume is at its cap")

// Store is safe for concurrent use.
type Store struct {
	root   string
	max    int64
	volume string
	used   atomic.Int64
}

// New prepares root and proves it is writable, then counts what is already there.
func New(root string, maxBytes int64) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("logstore: root must not be empty")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("logstore: resolve %q: %w", root, err)
	}
	s := &Store{root: abs, max: maxBytes}
	for _, d := range []string{s.logs(), s.tmp()} {
		if err := os.MkdirAll(d, dirMode); err != nil {
			return nil, fmt.Errorf("logstore: create %s: %w", d, err)
		}
	}
	probe, err := os.CreateTemp(s.tmp(), "probe-*")
	if err != nil {
		return nil, fmt.Errorf("logstore: %s is not writable: %w", s.tmp(), err)
	}
	name := probe.Name()
	_ = probe.Close()
	if err := os.Remove(name); err != nil {
		return nil, fmt.Errorf("logstore: %s is not writable: %w", s.tmp(), err)
	}
	if err := s.loadVolumeID(); err != nil {
		return nil, err
	}
	if _, err := s.Recount(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) logs() string { return filepath.Join(s.root, logsDir) }
func (s *Store) tmp() string  { return filepath.Join(s.root, tmpDir) }

// VolumeID is this volume's identity, the same for every copy that mounts it.
func (s *Store) VolumeID() string { return s.volume }

// loadVolumeID reads the volume's id, minting it if this is the volume's first start. Two copies
// starting at once on a fresh shared volume both try to create the file exclusively; the loser reads
// the winner's id. A reader can catch the file between its creation and its one write, so an empty
// or short read is retried briefly before it counts as damage.
func (s *Store) loadVolumeID() error {
	p := filepath.Join(s.root, volumeFile)
	for attempt := 0; attempt < 20; attempt++ {
		b, err := os.ReadFile(p)
		switch {
		case err == nil:
			text := strings.TrimSpace(string(b))
			if id, perr := uuid.Parse(text); perr == nil && id.String() == text {
				s.volume = text
				return nil
			}
			if len(text) < 36 && attempt < 19 {
				time.Sleep(50 * time.Millisecond) // being written by another copy
				continue
			}
			// Deleting the file mints a new id; logs already stored under the old one are then never
			// evicted by this volume's copies (retention still removes them), so it is not done here.
			return fmt.Errorf("logstore: %s does not hold a volume id", p)
		case !errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("logstore: read %s: %w", p, err)
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
		if errors.Is(err, fs.ErrExist) {
			continue // another copy got there first; read its id
		}
		if err != nil {
			return fmt.Errorf("logstore: create %s: %w", p, err)
		}
		_, werr := f.WriteString(uuid.New().String() + "\n")
		cerr := f.Close()
		if err := errors.Join(werr, cerr); err != nil {
			_ = os.Remove(p) // a half-written id would stop every later start
			return fmt.Errorf("logstore: write %s: %w", p, err)
		}
	}
	return fmt.Errorf("logstore: %s could not be read", p)
}

// Used is the bytes held, as last counted and adjusted.
func (s *Store) Used() int64 { return s.used.Load() }

// Max is the cap.
func (s *Store) Max() int64 { return s.max }

// HighWater is 90% of the cap. Callers evict the oldest logs when a write would pass it, so that the cap
// itself is never what refuses a new log: a store that fills up and then refuses everything keeps the
// oldest logs for as long as retention allows and never sees a new one.
func (s *Store) HighWater() int64 { return s.max / 10 * 9 }

// Ready reports whether the directories are still there.
func (s *Store) Ready() error {
	for _, d := range []string{s.logs(), s.tmp()} {
		info, err := os.Stat(d)
		if err != nil || !info.IsDir() {
			return fmt.Errorf("logstore: %s is unusable", d)
		}
	}
	return nil
}

func (s *Store) path(id uuid.UUID) string {
	str := id.String()
	return filepath.Join(s.logs(), str[:2], str)
}

// Put stores data as the log of event id. The cap is reserved before anything is written, so two
// concurrent uploads cannot both pass a cap only one fits under.
func (s *Store) Put(id uuid.UUID, data []byte) error {
	n := int64(len(data))
	if s.used.Add(n) > s.max {
		s.used.Add(-n)
		return ErrFull
	}
	ok := false
	defer func() {
		if !ok {
			s.used.Add(-n)
		}
	}()

	tmp, err := os.CreateTemp(s.tmp(), "log-*")
	if err != nil {
		return fmt.Errorf("logstore: create temp file: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }() // after a successful rename there is nothing to remove
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("logstore: write: %w", err)
	}
	if err := tmp.Chmod(fileMode); err != nil && !errors.Is(err, fs.ErrPermission) {
		_ = tmp.Close()
		return fmt.Errorf("logstore: chmod: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("logstore: close: %w", err)
	}
	dst := s.path(id)
	if err := os.MkdirAll(filepath.Dir(dst), dirMode); err != nil {
		return fmt.Errorf("logstore: create fan-out directory: %w", err)
	}
	if err := os.Rename(name, dst); err != nil {
		return fmt.Errorf("logstore: commit: %w", err)
	}
	ok = true
	return nil
}

// Open returns the file of event id. The caller closes it.
func (s *Store) Open(id uuid.UUID) (*os.File, fs.FileInfo, error) {
	f, err := os.Open(s.path(id))
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fs.ErrNotExist
	}
	return f, info, nil
}

// Delete removes event id's log. A log that is not there is not an error.
func (s *Store) Delete(id uuid.UUID) { s.Remove(id) }

// Remove removes event id's log and reports whether it is now absent from this volume: true when it
// was deleted or was not there, false when it is there and could not be deleted (or cannot be
// checked). Eviction marks a row removed only on true.
func (s *Store) Remove(id uuid.UUID) bool {
	p := s.path(id)
	info, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if err := os.Remove(p); err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	s.used.Add(-info.Size())
	return true
}

// File is one stored log, as Walk reports it.
type File struct {
	ID      uuid.UUID
	Size    int64
	ModTime time.Time
}

// Walk lists every stored log. A file whose name is not a UUID is ignored (and never deleted).
func (s *Store) Walk() ([]File, error) {
	var out []File
	err := filepath.WalkDir(s.logs(), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		id, perr := uuid.Parse(d.Name())
		if perr != nil || id.String() != d.Name() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || !info.Mode().IsRegular() {
			return nil
		}
		out = append(out, File{ID: id, Size: info.Size(), ModTime: info.ModTime()})
		return nil
	})
	return out, err
}

// Recount sets Used from what is on disk and returns it.
func (s *Store) Recount() (int64, error) {
	files, err := s.Walk()
	if err != nil {
		return 0, fmt.Errorf("logstore: count: %w", err)
	}
	var total int64
	for _, f := range files {
		total += f.Size
	}
	s.used.Store(total)
	return total, nil
}

// SweepTemps removes temp files older than TempMaxAge and returns how many.
func (s *Store) SweepTemps(now time.Time) int {
	entries, err := os.ReadDir(s.tmp())
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || now.Sub(info.ModTime()) < TempMaxAge {
			continue
		}
		if os.Remove(filepath.Join(s.tmp(), e.Name())) == nil {
			n++
		}
	}
	return n
}
