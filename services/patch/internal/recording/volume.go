package recording

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Every copy of Patch must see the same recording volume. A recording is indexed in the shared
// database but its bytes are a file on the volume of the copy that stored it, so with one
// volume per copy a recording one copy stored is a 404 on every other, and each copy's orphan
// walk would treat the others' bytes as its own business (design/38-replica-audit.md, the patch
// section). Several copies are supported on one host sharing one volume, or on several hosts
// sharing one filesystem; nothing else.
//
// VolumeCheck makes a wrong deployment visible instead of letting it fail one request in N. Each
// copy writes a marker file named by its id under <root>/copies/ and records the id in the
// database; a copy that finds a live copy in the database whose marker it cannot see is not on
// the same volume, and logs that as an error. The check only reports: it cannot tell which copy
// has the right volume, so it never takes a copy out of service.

// copiesDir is the directory under the recording root that holds the copies' markers.
const copiesDir = "copies"

// markerMaxAge is how old a marker may get before any copy removes it. Live copies rewrite
// theirs every Interval; an older one belongs to a copy that was killed without cleaning up.
const markerMaxAge = 24 * time.Hour

// copyStore is the slice of Repo the check uses.
type copyStore interface {
	CheckInCopy(ctx context.Context, copyID string) error
	LiveCopies(ctx context.Context, self string, ttl time.Duration) ([]string, error)
	ForgetCopy(ctx context.Context, copyID string) error
}

// NewCopyID returns a random id for one running copy of Patch.
func NewCopyID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// validCopyID accepts the ids NewCopyID makes, so an id read from the database can only ever
// name a file directly inside copiesDir.
func validCopyID(id string) bool {
	if len(id) != 16 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// VolumeCheck verifies that this copy shares its recording volume with every other live copy.
type VolumeCheck struct {
	Store    copyStore
	Blobs    *Blobs
	ID       string        // this copy, from NewCopyID
	Interval time.Duration // between checks; 0 = one minute
	Log      *slog.Logger

	missing   []string
	lastAlarm time.Time
}

func (v *VolumeCheck) interval() time.Duration {
	if v.Interval > 0 {
		return v.Interval
	}
	return time.Minute
}

func (v *VolumeCheck) log() *slog.Logger {
	if v.Log != nil {
		return v.Log
	}
	return slog.Default()
}

func (v *VolumeCheck) marker(id string) string {
	return filepath.Join(v.Blobs.root, copiesDir, id)
}

// Run checks once, then every Interval until ctx ends, and then removes this copy's row and
// marker so the others stop looking for it.
func (v *VolumeCheck) Run(ctx context.Context) {
	t := time.NewTicker(v.interval())
	defer t.Stop()
	for {
		if _, err := v.Check(ctx); err != nil && ctx.Err() == nil {
			v.log().Warn("could not check that the recording volume is shared with the other copies", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			// The row first: a copy that still sees the row but not the marker would raise a
			// false alarm.
			_ = v.Store.ForgetCopy(stop, v.ID)
			cancel()
			_ = os.Remove(v.marker(v.ID))
			return
		case <-t.C:
		}
	}
}

// Check runs one round and returns the live copies whose markers this copy cannot see: empty
// when the volume is shared as it must be. The marker is written before the row, so a copy that
// another one finds in the database always has its marker on the volume already.
func (v *VolumeCheck) Check(ctx context.Context) ([]string, error) {
	if !validCopyID(v.ID) {
		return nil, fmt.Errorf("recording: copy id %q is not one NewCopyID makes", v.ID)
	}
	dir := filepath.Join(v.Blobs.root, copiesDir)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return nil, fmt.Errorf("recording: create %s: %w", dir, err)
	}
	if err := os.WriteFile(v.marker(v.ID), []byte(v.ID+"\n"), 0o644); err != nil {
		return nil, fmt.Errorf("recording: write the copy marker: %w", err)
	}
	if err := v.Store.CheckInCopy(ctx, v.ID); err != nil {
		return nil, err
	}
	live, err := v.Store.LiveCopies(ctx, v.ID, 3*v.interval())
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, id := range live {
		if !validCopyID(id) {
			continue
		}
		if _, err := os.Stat(v.marker(id)); errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, id)
		}
	}
	v.removeOldMarkers(dir)
	v.report(missing)
	return missing, nil
}

// report logs an error when copies are missing, again when the set changes and every 15
// minutes while it lasts, and a line when it clears.
func (v *VolumeCheck) report(missing []string) {
	now := time.Now()
	switch {
	case len(missing) > 0 && (!slices.Equal(missing, v.missing) || now.Sub(v.lastAlarm) >= 15*time.Minute):
		v.lastAlarm = now
		v.log().Error("the recording volume is not shared with other running copies of Patch: recordings they store are 404 here and the other way round; every copy must mount the same volume (one host, or one shared filesystem)",
			slog.String("copy", v.ID), slog.Any("not_visible", missing), slog.String("root", v.Blobs.root))
	case len(missing) == 0 && len(v.missing) > 0:
		v.log().Info("the recording volume is shared with every running copy of Patch again", slog.String("copy", v.ID))
	}
	v.missing = missing
}

// removeOldMarkers deletes markers no copy has rewritten for markerMaxAge.
func (v *VolumeCheck) removeOldMarkers(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-markerMaxAge)
	for _, e := range entries {
		if e.IsDir() || !validCopyID(e.Name()) || e.Name() == v.ID {
			continue
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
