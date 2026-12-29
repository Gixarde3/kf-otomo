// HTTP surface for a player's own recordings: the host's upload, the visibility request, and
// the report.
//
// The internal upload route (recording.go) is a game server with a key; this one is a player
// with a token, and everything about it assumes the player is hostile:
//
//   - The caller must be the HOST of the match whose id the recording carries. Patch asks the
//     Allocator, which chose the host, and never takes the caller's word for it.
//   - The players the recording names must be a subset of the match roster, which the
//     Matchmaker holds. Anything else is refused, so an upload cannot put a recording in the
//     list of a player who was not in the match.
//   - Every size is bounded before bytes are read: the per-file cap is lower than the server
//     route's, the declared size is checked up front, a per-player daily quota is reserved
//     first and given back when the upload does not store, a per-player interval and a global
//     concurrency cap bound the rate, and the disk cap bounds the total.
//   - The bytes are hashed while they stream and are never read, parsed or sniffed. They are
//     stored under their digest and served back as an opaque attachment.
//   - meta, tags and ids are validated strictly (recording.ValidatePlayerMeta, PlayerTag).
//
// A player token never reaches an internal route: this is on the public listener and the
// internal listener keeps its service-key middleware.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/auth"
	"github.com/otomo-live/otomo/services/patch/internal/hostcheck"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
)

// matchIDPattern is the shape of a match id: the recording id of a player upload is the match
// id, so a replay is one-to-one with a match and a retry is idempotent.
var matchIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// PlayerStore is the slice of the recording index the player routes need. recording.Repo is the
// implementation; a test substitutes its own.
type PlayerStore interface {
	Put(ctx context.Context, rec recording.Recording) (recording.Recording, bool, error)
	Get(ctx context.Context, id string) (recording.Recording, error)
	GetVisible(ctx context.Context, id, player string) (recording.Recording, error)
	ReserveQuota(ctx context.Context, player string, size int64, maxUploads int, maxBytes int64) (bool, string, error)
	ReleaseQuota(ctx context.Context, player, day string, size int64) error
	StoredBytes(ctx context.Context) (int64, error)
	Tombstoned(ctx context.Context, id string) (bool, error)
	Delete(ctx context.Context, id string) (sha string, deleted bool, err error)
	SetVisibility(ctx context.Context, id, uploader, visibility string) (recording.Recording, error)
	AddReportWithin(ctx context.Context, id, reporter, reason, note string, limit int, since time.Time) (bool, error)
}

// PlayerUploadConfig is the policy of the player routes. The zero value disables the upload.
type PlayerUploadConfig struct {
	// MaxBytes is the per-recording cap. 0 disables player uploads.
	MaxBytes int64
	// Kinds is the list of accepted format strings; empty accepts any well-formed kind.
	Kinds []string
	// DailyUploads and DailyBytes are the per-player allowance per UTC day.
	DailyUploads int
	DailyBytes   int64
	// MinInterval is the shortest gap between two upload attempts by one player.
	MinInterval time.Duration
	// Concurrency bounds uploads in flight across all players on this replica.
	Concurrency int
	// Timeout bounds one upload's body read.
	Timeout time.Duration
	// Window is how long after a match ended its host may still upload.
	Window time.Duration
	// DiskCap is the total bytes the recording store may hold; 0 means no cap.
	DiskCap int64
	// ReportsPerDay bounds the reports one player may file in 24 hours.
	ReportsPerDay int
	// FieldTimeout bounds reading the form fields before the file (default 20s). A trickling
	// client is cut off here long before it can hold an upload slot.
	FieldTimeout time.Duration
	// MinRate is the slowest accepted body speed in bytes per second (default 128 KiB/s): the
	// file part gets 10 s plus size/MinRate, capped by Timeout. A client slower than that does
	// not keep a slot for the whole Timeout.
	MinRate int64
	// MaxMatchDuration is how long a match with no end time yet is assumed to run, for the
	// upload window (default 6h): the window then closes Window after allocation start plus this.
	MaxMatchDuration time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (c PlayerUploadConfig) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c PlayerUploadConfig) fieldTimeout() time.Duration {
	d := c.FieldTimeout
	if d <= 0 {
		d = 20 * time.Second
	}
	if c.Timeout > 0 && d > c.Timeout {
		d = c.Timeout
	}
	return d
}

// bodyDeadline is how long the file part of size bytes may take.
func (c PlayerUploadConfig) bodyDeadline(size int64) time.Duration {
	rate := c.MinRate
	if rate <= 0 {
		rate = 128 << 10
	}
	d := 10*time.Second + time.Duration(size/rate)*time.Second
	if c.Timeout > 0 && d > c.Timeout {
		d = c.Timeout
	}
	return d
}

func (c PlayerUploadConfig) matchDuration() time.Duration {
	if c.MaxMatchDuration > 0 {
		return c.MaxMatchDuration
	}
	return 6 * time.Hour
}

func (c PlayerUploadConfig) kindAllowed(kind string) bool {
	if len(c.Kinds) == 0 {
		return true
	}
	for _, k := range c.Kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// UploadGate is the per-replica rate state: a minimum interval per player and a bound on
// concurrent uploads. Build it with NewUploadGate.
type UploadGate struct {
	mu       sync.Mutex
	last     map[string]time.Time
	interval time.Duration
	slots    chan struct{}
}

// NewUploadGate returns a gate. concurrency < 1 is treated as 1.
func NewUploadGate(interval time.Duration, concurrency int) *UploadGate {
	if concurrency < 1 {
		concurrency = 1
	}
	return &UploadGate{last: make(map[string]time.Time), interval: interval, slots: make(chan struct{}, concurrency)}
}

// allow admits the player if their last attempt was long enough ago, and otherwise reports
// how long to wait. The map is trimmed when it grows, so a flood of distinct players cannot
// grow it without bound.
func (g *UploadGate) allow(player string, now time.Time) (time.Duration, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if at, ok := g.last[player]; ok {
		if wait := g.interval - now.Sub(at); wait > 0 {
			return wait, false
		}
	}
	if len(g.last) > 4096 {
		for p, at := range g.last {
			if now.Sub(at) > g.interval {
				delete(g.last, p)
			}
		}
	}
	g.last[player] = now
	return 0, true
}

// acquire takes an upload slot without waiting.
func (g *UploadGate) acquire() bool {
	select {
	case g.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (g *UploadGate) release() { <-g.slots }

// uploadError is a refusal the player upload can produce from any point, with the Retry-After a
// client should honour (0 for none).
type uploadError struct {
	status     int
	code       string
	message    string
	retryAfter int
}

func (e *uploadError) Error() string { return e.message }

func refuse(status int, code, format string, args ...any) *uploadError {
	return &uploadError{status: status, code: code, message: fmt.Sprintf(format, args...)}
}

func (e *uploadError) retry(seconds int) *uploadError {
	e.retryAfter = seconds
	return e
}

// UploadedBytesObserver is an optional extension of RecordingObserver: the observer is asked to
// count the bytes a player upload stored.
type UploadedBytesObserver interface {
	UploadedBytes(n int64)
}

// PlayerRecordingUpload serves PUT /patch/v1/recordings/{id}.
//
// The body is multipart/form-data: `kind`, `sha256`, `size`, `release_id`, optional `visibility`,
// optional `meta`, `players` and `tags` parts, then the bytes in a final `file` part. The id is
// the match id. 201 on create and 200 for an identical repeat, which neither re-stores nor
// charges the quota. 409 recording_conflict when the id holds a different recording.
func PlayerRecordingUpload(blobs *recording.Blobs, store PlayerStore, verifier *auth.Verifier,
	check hostcheck.Checker, gate *UploadGate, cfg PlayerUploadConfig, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "player_upload", rec) }()

		if err := serveUpload(rec, r, blobs, store, verifier, check, gate, cfg, obs); err != nil {
			var ue *uploadError
			if errors.As(err, &ue) {
				if ue.retryAfter > 0 {
					rec.Header().Set("Retry-After", strconv.Itoa(ue.retryAfter))
				}
				WriteError(rec, r, ue.status, ue.code, ue.message)
				return
			}
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				WriteError(rec, r, http.StatusRequestEntityTooLarge, "recording_too_large",
					fmt.Sprintf("the recording exceeds the %d byte cap", cfg.MaxBytes))
				return
			}
			WriteError(rec, r, http.StatusInternalServerError, "internal_error", "the recording could not be stored")
		}
	}
}

func serveUpload(w *statusWriter, r *http.Request, blobs *recording.Blobs, store PlayerStore, verifier *auth.Verifier,
	check hostcheck.Checker, gate *UploadGate, cfg PlayerUploadConfig, obs RecordingObserver) error {
	player, ok := playerFrom(w, r, verifier)
	if !ok {
		return nil
	}
	if cfg.MaxBytes <= 0 || check == nil || blobs == nil || gate == nil {
		return refuse(http.StatusServiceUnavailable, "not_configured", "player replay uploads are not enabled on this instance")
	}
	id := r.PathValue("id")
	if !matchIDPattern.MatchString(id) {
		return refuse(http.StatusBadRequest, "validation_failed",
			"the recording id of a player upload is the match id, a lowercase UUID")
	}
	player = strings.ToLower(player)
	now := cfg.now()

	if wait, ok := gate.allow(player, now); !ok {
		return refuse(http.StatusTooManyRequests, "rate_limited", "uploads are limited to one every %s", gate.interval).
			retry(int(wait.Seconds()) + 1)
	}
	if !gate.acquire() {
		return refuse(http.StatusServiceUnavailable, "busy", "too many uploads are in flight, retry shortly").retry(5)
	}
	defer gate.release()

	// A player upload is a body of unknown speed, so the public listener's 10 s read budget is
	// replaced with the configured one, not removed: a stalled client still times out.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(cfg.fieldTimeout()))
	_ = rc.SetWriteDeadline(time.Now().Add(cfg.Timeout + 15*time.Second))

	// Authorisation first, before a byte of the body is read.
	info, err := check.Host(r.Context(), id)
	switch {
	case errors.Is(err, hostcheck.ErrNoMatch):
		return refuse(http.StatusNotFound, "no_match", "no such match")
	case errors.Is(err, hostcheck.ErrNotP2P):
		return refuse(http.StatusConflict, "not_p2p", "only the host of a peer-hosted match uploads its replay")
	case err != nil:
		return refuse(http.StatusServiceUnavailable, "host_check_unavailable", "the match could not be verified, retry shortly").retry(5)
	}
	if strings.ToLower(info.HostPlayerID) != player {
		return refuse(http.StatusForbidden, "not_host", "only the host of the match may upload its replay")
	}
	// The window runs from the end of the match. A match with no end yet is assumed to last at
	// most MaxMatchDuration from its allocation, so the window is never unbounded.
	var windowStart time.Time
	switch {
	case info.EndedAt != nil:
		windowStart = *info.EndedAt
	case !info.CreatedAt.IsZero():
		windowStart = info.CreatedAt.Add(cfg.matchDuration())
	default:
		return refuse(http.StatusServiceUnavailable, "host_check_unavailable", "the match could not be verified, retry shortly").retry(5)
	}
	if now.Sub(windowStart) > cfg.Window {
		return refuse(http.StatusForbidden, "upload_window_closed", "the match ended more than %s ago", cfg.Window)
	}
	if gone, err := store.Tombstoned(r.Context(), id); err != nil {
		return err
	} else if gone {
		return refuse(http.StatusForbidden, "recording_removed", "staff removed this recording; it cannot be uploaded again")
	}
	if existing, err := store.Get(r.Context(), id); err == nil {
		if existing.Origin != recording.OriginPlayer || existing.Uploader != player {
			return refuse(http.StatusConflict, "recording_conflict", "this match already holds a recording from another source")
		}
	} else if !errors.Is(err, recording.ErrNotFound) {
		return err
	}

	r.Body = http.MaxBytesReader(w, r.Body, cfg.MaxBytes+multipartOverhead)
	mr, err := r.MultipartReader()
	if err != nil {
		return refuse(http.StatusBadRequest, "validation_failed", "the body must be multipart/form-data")
	}

	f := &playerForm{id: id, host: player, seen: make(map[string]bool)}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return refuse(http.StatusBadRequest, "validation_failed", "the body must carry the recording bytes in a final %q part", "file")
		}
		if err != nil {
			return refuse(http.StatusBadRequest, "validation_failed", "the multipart body is malformed")
		}
		name := part.FormName()
		if name == "file" {
			return f.storeFile(w, r, part, blobs, store, check, cfg, obs, now)
		}
		limit := int64(maxFieldBytes)
		if name == "meta" {
			limit = recording.PlayerMaxMetaBytes
		}
		value, err := readField(part, limit)
		if err != nil {
			var fe *formError
			if errors.As(err, &fe) {
				return refuse(fe.status, fe.code, "%s", fe.message)
			}
			return err
		}
		if err := f.set(name, value, cfg); err != nil {
			return err
		}
	}
}

// playerForm accumulates a player upload's fields.
type playerForm struct {
	id, host   string
	kind, sha  string
	size       int64
	releaseID  int64
	visibility string
	meta       string
	players    []string
	tags       []string
	seen       map[string]bool
}

func (f *playerForm) once(name string) *uploadError {
	if f.seen[name] {
		return refuse(http.StatusBadRequest, "validation_failed", "the body carries more than one %q field", name)
	}
	f.seen[name] = true
	return nil
}

func (f *playerForm) set(name, value string, cfg PlayerUploadConfig) error {
	if name != "players" && name != "tags" {
		if e := f.once(name); e != nil {
			return e
		}
	}
	bad := func(err error) error { return refuse(http.StatusBadRequest, "validation_failed", "%v", err) }
	switch name {
	case "kind":
		if !recording.ValidateKind(value) {
			return bad(recording.ErrInvalidKind)
		}
		if !cfg.kindAllowed(value) {
			return refuse(http.StatusBadRequest, "unsupported_kind", "this instance does not accept the %q format", value)
		}
		f.kind = value
	case "sha256":
		if !recording.ValidateSHA(value) {
			return bad(recording.ErrInvalidSHA)
		}
		f.sha = value
	case "size":
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n <= 0 {
			return bad(recording.ErrInvalidSize)
		}
		if n > cfg.MaxBytes {
			return refuse(http.StatusRequestEntityTooLarge, "recording_too_large",
				"the recording exceeds the %d byte cap", cfg.MaxBytes)
		}
		f.size = n
	case "release_id":
		n, err := recording.ParseReleaseID(value)
		if err != nil {
			return bad(err)
		}
		f.releaseID = n
	case "visibility":
		if err := recording.ValidateVisibilityRequest(value); err != nil {
			return bad(err)
		}
		f.visibility = value
	case "meta":
		f.meta = value
	case "players":
		if len(f.players) >= recording.MaxPlayers {
			return bad(recording.ErrInvalidPlayers)
		}
		f.players = append(f.players, value)
	case "tags":
		if len(f.tags) >= recording.PlayerMaxTags {
			return bad(fmt.Errorf("a player upload carries at most %d tags", recording.PlayerMaxTags))
		}
		f.tags = append(f.tags, value)
	default:
		return refuse(http.StatusBadRequest, "validation_failed", "unknown form field %q", name)
	}
	return nil
}

// storeFile runs when the final part arrives: everything is known, so it validates the lot,
// checks the roster, reserves the quota, and only then reads the bytes.
func (f *playerForm) storeFile(w http.ResponseWriter, r *http.Request, part io.Reader, blobs *recording.Blobs,
	store PlayerStore, check hostcheck.Checker, cfg PlayerUploadConfig, obs RecordingObserver, now time.Time) error {
	for _, need := range []struct {
		name string
		ok   bool
	}{{"kind", f.kind != ""}, {"sha256", f.sha != ""}, {"size", f.size > 0}, {"release_id", f.releaseID > 0}} {
		if !need.ok {
			return refuse(http.StatusBadRequest, "validation_failed", "the %q field is required and must come before the file", need.name)
		}
	}
	bad := func(err error) error { return refuse(http.StatusBadRequest, "validation_failed", "%v", err) }

	meta, err := recording.ValidatePlayerMeta([]byte(f.meta))
	if err != nil {
		return bad(err)
	}
	tags := make([]string, 0, len(f.tags))
	for _, raw := range f.tags {
		tag, err := recording.PlayerTag(raw)
		if err != nil {
			return bad(err)
		}
		tags = append(tags, tag)
	}
	if err := recording.ValidateTags(tags); err != nil {
		return bad(err)
	}

	// The roster: the players the recording names must all have been in the match, and so must
	// the host. Ids are compared lowercase; the roster's are.
	roster, err := check.Players(r.Context(), f.id)
	switch {
	case errors.Is(err, hostcheck.ErrNoMatch):
		return refuse(http.StatusNotFound, "no_match", "no such match")
	case err != nil:
		return refuse(http.StatusServiceUnavailable, "host_check_unavailable", "the roster could not be verified, retry shortly").retry(5)
	}
	inRoster := make(map[string]bool, len(roster))
	for _, p := range roster {
		inRoster[strings.ToLower(p)] = true
	}
	if !inRoster[f.host] {
		return refuse(http.StatusForbidden, "not_host", "the host is not on the match roster")
	}
	players := []string{f.host}
	seen := map[string]bool{f.host: true}
	for _, raw := range f.players {
		p := strings.ToLower(raw)
		if !recording.ValidateID(p) {
			return bad(recording.ErrInvalidPlayers)
		}
		if !inRoster[p] {
			return refuse(http.StatusForbidden, "players_not_in_match", "a named player was not in the match")
		}
		if !seen[p] {
			seen[p] = true
			players = append(players, p)
		}
	}

	visibility := f.visibility
	if visibility == "" {
		visibility = recording.VisibilityParticipants
	}
	rec := recording.Recording{
		ID: f.id, Kind: f.kind, Size: f.size, SHA256: f.sha, Meta: meta, Players: players, Tags: tags,
		Origin: recording.OriginPlayer, Uploader: f.host, ReleaseID: f.releaseID, Visibility: visibility,
	}
	if err := rec.Validate(); err != nil {
		return bad(err)
	}

	// A match holds one recording. A retry that is identical in everything the uploader controls
	// (bytes, format, meta, the player tags, the players) stores nothing and costs nothing; one
	// that differs in any of them is refused here, BEFORE a byte of the body is read, so it can
	// neither spend disk nor change a row staff may already have approved.
	if existing, err := store.Get(r.Context(), f.id); err == nil {
		if existing.Origin != recording.OriginPlayer || existing.Uploader != f.host ||
			!sameUpload(existing, rec) {
			return refuse(http.StatusConflict, "recording_conflict", "this match already holds a different recording")
		}
		writeJSON(w, http.StatusOK, recordingBody{Recording: withTags(existing)})
		return nil
	} else if !errors.Is(err, recording.ErrNotFound) {
		return err
	}

	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(cfg.bodyDeadline(f.size)))

	if cfg.DiskCap > 0 {
		used, err := store.StoredBytes(r.Context())
		if err != nil {
			return err
		}
		// Orphans count: the larger of the index's total and the volume's measured size.
		if disk := blobs.DiskBytes(); disk > used {
			used = disk
		}
		if used+f.size > cfg.DiskCap {
			return refuse(http.StatusServiceUnavailable, "storage_full", "the recording store is full").retry(300)
		}
	}

	ok, day, err := store.ReserveQuota(r.Context(), f.host, f.size, cfg.DailyUploads, cfg.DailyBytes)
	if err != nil {
		return err
	}
	if !ok {
		next := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		return refuse(http.StatusTooManyRequests, "quota_exceeded", "the daily replay upload allowance is used up").
			retry(int(next.Sub(now).Seconds()) + 1)
	}
	// Once the body has been read the bytes were spent whether or not the upload ends up stored,
	// so a failure then gives back the upload count but not the bytes.
	stored, bytesRead := false, false
	defer func() {
		if !stored {
			refund := f.size
			if bytesRead {
				refund = 0
			}
			_ = store.ReleaseQuota(context.WithoutCancel(r.Context()), f.host, day, refund)
		}
	}()

	bytesRead = true
	staged, _, err := blobs.Stage(r.Context(), part, f.sha, f.size, cfg.MaxBytes)
	if err != nil {
		switch {
		case errors.Is(err, recording.ErrTooLarge):
			return refuse(http.StatusRequestEntityTooLarge, "recording_too_large", "the recording exceeds the %d byte cap", cfg.MaxBytes)
		case errors.Is(err, recording.ErrDigestMismatch):
			return refuse(http.StatusBadRequest, "digest_mismatch", "the bytes do not match the declared sha256")
		case errors.Is(err, recording.ErrSizeMismatch):
			return refuse(http.StatusBadRequest, "size_mismatch", "the bytes are not the declared size")
		}
		return err
	}

	// The index row first, the bytes' final name second: an upload the index refuses is
	// discarded without ever having been a blob, so nothing is orphaned, and a sweep that is
	// removing the same digest finds the row before it decides (see Blobs.RemoveUnlessReferenced).
	out, created, err := store.Put(r.Context(), rec)
	if err != nil {
		staged.Discard()
		return mapPutError(err)
	}
	if err := staged.Commit(); err != nil {
		if created {
			_, _, _ = store.Delete(context.WithoutCancel(r.Context()), f.id)
		}
		return err
	}
	stored = created
	if created {
		if u, ok := obs.(UploadedBytesObserver); ok {
			u.UploadedBytes(f.size)
		}
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, recordingBody{Recording: withTags(out)})
	return nil
}

func mapPutError(err error) error {
	if errors.Is(err, recording.ErrConflict) {
		return refuse(http.StatusConflict, "recording_conflict", "this match already holds a different recording")
	}
	return err
}

// RecordingVisibility serves PUT /patch/v1/recordings/{id}/visibility: the uploader asks for
// public_pending (to be reviewed for the public lists) or withdraws back to participants. A
// player can never set public: that is staff's approval.
func RecordingVisibility(store PlayerStore, verifier *auth.Verifier, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "visibility", rec) }()
		player, ok := playerFrom(rec, r, verifier)
		if !ok {
			return
		}
		id := r.PathValue("id")
		if !recording.ValidateID(id) {
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
			return
		}
		var body struct {
			Visibility string `json:"visibility"`
		}
		if !decodeSmallJSON(rec, r, &body) {
			return
		}
		out, err := store.SetVisibility(r.Context(), id, strings.ToLower(player), body.Visibility)
		switch {
		case errors.Is(err, recording.ErrInvalidVisibility):
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", err.Error())
		case errors.Is(err, recording.ErrNotFound):
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
		case err != nil:
			internalError(rec, r)
		default:
			writeJSON(rec, http.StatusOK, recordingBody{Recording: withTags(out)})
		}
	}
}

// RecordingReport serves POST /patch/v1/recordings/{id}/report: `{"reason": "...", "note": "..."}`
// from a player who can see the recording. Reporting twice is a 200 no-op. A player files at
// most cfg.ReportsPerDay reports in 24 hours.
func RecordingReport(store PlayerStore, verifier *auth.Verifier, cfg PlayerUploadConfig, obs RecordingObserver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusWriter{ResponseWriter: w}
		defer func() { observe(obs, "report", rec) }()
		player, ok := playerFrom(rec, r, verifier)
		if !ok {
			return
		}
		id := r.PathValue("id")
		if !recording.ValidateID(id) {
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
			return
		}
		var body struct {
			Reason string `json:"reason"`
			Note   string `json:"note"`
		}
		if !decodeSmallJSON(rec, r, &body) {
			return
		}
		if !recording.ValidReason(body.Reason) {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", recording.ErrInvalidReason.Error())
			return
		}
		if msg := checkNote(body.Note); msg != "" {
			WriteError(rec, r, http.StatusBadRequest, "validation_failed", msg)
			return
		}
		player = strings.ToLower(player)
		if _, err := store.GetVisible(r.Context(), id, player); err != nil {
			if errors.Is(err, recording.ErrNotFound) {
				WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
				return
			}
			internalError(rec, r)
			return
		}
		// The limit is counted and the report inserted under one lock on the player, so parallel
		// requests (on any copy) cannot each find room and overshoot it.
		created, err := store.AddReportWithin(r.Context(), id, player, body.Reason, strings.TrimSpace(body.Note),
			cfg.ReportsPerDay, cfg.now().Add(-24*time.Hour))
		switch {
		case errors.Is(err, recording.ErrReportLimit):
			rec.Header().Set("Retry-After", "3600")
			WriteError(rec, r, http.StatusTooManyRequests, "report_limit", "too many reports today")
		case errors.Is(err, recording.ErrNotFound):
			WriteError(rec, r, http.StatusNotFound, "not_found", "no such recording")
		case err != nil:
			internalError(rec, r)
		case created:
			writeJSON(rec, http.StatusCreated, map[string]bool{"reported": true})
		default:
			writeJSON(rec, http.StatusOK, map[string]bool{"reported": true})
		}
	}
}

// checkNote validates the optional free text of a report or a moderation note: short, valid
// UTF-8, no control characters. The text is stored and shown as text; it is never interpreted.
func checkNote(note string) string {
	if len(note) > recording.MaxReportNote {
		return fmt.Sprintf("note must be at most %d bytes", recording.MaxReportNote)
	}
	for _, r := range note {
		if r == '�' || r < 0x20 && r != '\n' || r == 0x7f {
			return "note must be plain text"
		}
	}
	return ""
}

// sameUpload reports whether the stored recording is what rec describes, in everything the
// uploader controls: bytes, format, meta, the player's own tags (staff-added tags are ignored)
// and the set of players.
func sameUpload(existing, rec recording.Recording) bool {
	if existing.SHA256 != rec.SHA256 || existing.Kind != rec.Kind {
		return false
	}
	var a, b any
	if json.Unmarshal(existing.Meta, &a) != nil || json.Unmarshal(rec.Meta, &b) != nil || !reflect.DeepEqual(a, b) {
		return false
	}
	var own []string
	for _, t := range existing.Tags {
		if strings.HasPrefix(t, recording.PlayerTagPrefix) {
			own = append(own, t)
		}
	}
	return sameSet(own, rec.Tags) && sameSet(existing.Players, rec.Players)
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]bool, len(a))
	for _, x := range a {
		seen[x] = true
	}
	for _, x := range b {
		if !seen[x] {
			return false
		}
	}
	return true
}
