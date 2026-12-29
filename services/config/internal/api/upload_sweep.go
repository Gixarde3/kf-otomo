package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// uploadKeepFinished is how long a complete or failed session stays readable, so a client
// that lost the answer to its complete call can still ask how it ended.
const uploadKeepFinished = 7 * 24 * time.Hour

// uploadSweepBatch bounds one pass's deletes; the next pass takes the rest.
const uploadSweepBatch = 500

// UploadSweeper is what one sweep needs from the database.
type UploadSweeper interface {
	SweepUploads(ctx context.Context, keep time.Duration, limit int) ([]string, bool, error)
	LiveUploads(ctx context.Context, ids []string) (map[string]bool, error)
}

// SweepUploadsOnce runs one pass and returns how many sessions and stray files it removed.
// With several replicas only the one that gets the advisory lock sweeps; the others return
// (0, 0, nil). Files are matched against the database only after the lock was won, and a
// file is removed only when no session has its id and it is older than ttl (a session is
// created before its first byte is written, so a younger file may belong to a new one).
func SweepUploadsOnce(ctx context.Context, db UploadSweeper, blobs *blob.Store, ttl time.Duration, now time.Time) (sessions, files int, err error) {
	ids, locked, err := db.SweepUploads(ctx, uploadKeepFinished, uploadSweepBatch)
	if err != nil || !locked {
		return 0, 0, err
	}
	for _, id := range ids {
		if blobs.RemoveUpload(id) == nil {
			sessions++
		}
	}

	list, err := blobs.UploadFiles()
	if err != nil {
		return sessions, 0, err
	}
	var candidates []blob.UploadFile
	var ask []string
	for _, f := range list {
		if now.Sub(f.ModTime) < ttl {
			continue
		}
		candidates = append(candidates, f)
		if f.UploadID != "" {
			ask = append(ask, f.UploadID)
		}
	}
	live, err := db.LiveUploads(ctx, ask)
	if err != nil {
		return sessions, 0, err
	}
	for _, f := range candidates {
		if f.UploadID != "" && live[f.UploadID] {
			continue
		}
		if blobs.RemoveUploadFile(f.Name) == nil {
			files++
		}
	}
	return sessions, files, nil
}

// RunUploadSweeper sweeps once at start and then every interval until ctx ends.
func RunUploadSweeper(ctx context.Context, db *store.DB, blobs *blob.Store, interval, ttl time.Duration, log *slog.Logger) {
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	if ttl <= 0 {
		ttl = uploadTTLDefault
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		sessions, files, err := SweepUploadsOnce(ctx, db, blobs, ttl, time.Now())
		switch {
		case err != nil && ctx.Err() == nil:
			log.Warn("upload sweep failed; the next pass retries", slog.Any("error", err))
		case sessions > 0 || files > 0:
			log.Info("swept abandoned uploads", slog.Int("sessions", sessions), slog.Int("files", files))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
