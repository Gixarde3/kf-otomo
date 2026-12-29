package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/auth"
	"github.com/otomo-live/otomo/services/telemetry/internal/ingest"
	"github.com/otomo-live/otomo/services/telemetry/internal/limiter"
	"github.com/otomo-live/otomo/services/telemetry/internal/logstore"
	"github.com/otomo-live/otomo/services/telemetry/internal/metrics"
	"github.com/otomo-live/otomo/services/telemetry/internal/schema"
	"github.com/otomo-live/otomo/services/telemetry/internal/scrub"
	"github.com/otomo-live/otomo/services/telemetry/internal/store"
	"github.com/otomo-live/otomo/services/telemetry/internal/upload"
	"github.com/otomo-live/otomo/services/telemetry/internal/version"
)

// Store is the database half of the handlers; *store.DB implements it and tests fake it.
type Store interface {
	WriteBatch(ctx context.Context, w store.BatchWrite) (store.BatchResult, error)
	WriteCrash(ctx context.Context, w store.CrashWrite) (store.CrashResult, error)
	ListGroups(ctx context.Context, f store.GroupFilter) ([]store.Group, int, error)
	GetGroup(ctx context.Context, id uuid.UUID) (store.GroupDetail, error)
	LogOf(ctx context.Context, groupID, eventID uuid.UUID) (bool, error)
	Resolve(ctx context.Context, id uuid.UUID, fixedIn, actor string) (store.Group, error)
	Ignore(ctx context.Context, id uuid.UUID, actor string) (store.Group, error)
	Reopen(ctx context.Context, id uuid.UUID, actor string) (store.Group, error)
	SessionOverview(ctx context.Context, days int) ([]store.SessionDay, error)
	EventOverview(ctx context.Context, days int) ([]store.EventDay, error)
	OldestLogEvents(ctx context.Context, volume string, limit int) ([]uuid.UUID, error)
	MarkLogsRemoved(ctx context.Context, ids []uuid.UUID) error
}

// Logs is the log-file half; *logstore.Store implements it.
type Logs interface {
	Put(id uuid.UUID, data []byte) error
	Open(id uuid.UUID) (*os.File, os.FileInfo, error)
	Delete(id uuid.UUID)
	Remove(id uuid.UUID) bool
	VolumeID() string
	Used() int64
	HighWater() int64
}

// Limits are the request bounds the handlers enforce.
type Limits struct {
	BatchMaxBytes  int64
	BatchMaxEvents int
	CrashReportMax int64
	CrashLogMax    int64
	CrashBodyMax   int64
	GroupEventCap  int
	// MaxConcurrentUploads bounds how many crash uploads are read and scrubbed at once. Scrubbing a
	// full-size log allocates several megabytes, so this is what keeps the service inside its memory
	// ceiling however many clients crash at the same moment. Zero means 4.
	MaxConcurrentUploads int
	// MaxConcurrentBatches bounds batches being read and parsed at once. Zero means 16.
	MaxConcurrentBatches int
	// BodyReadTimeout is how long a request body may take to arrive; a slot is held meanwhile. Zero means 3 s.
	BodyReadTimeout time.Duration
	// The caps design/36 puts on what one group keeps; zero values take the store's defaults.
	KeepFirst            int
	PerPlayerCap         int
	GroupLogCap          int
	RegressionMinPlayers int
}

// Deps is everything the handlers need.
type Deps struct {
	Store   Store
	Limiter limiter.Limiter
	Logs    Logs
	Schema  *schema.Schema
	// Versions decides which client versions are believed; nil believes any version that parses.
	Versions *version.Policy
	HMACKey  []byte
	Limits   Limits
	Metrics  *metrics.Metrics
	Now      func() time.Time
	Logger   *slog.Logger

	uploadSlots chan struct{}
	batchSlots  chan struct{}
	flight      *flight
}

// flight tracks what is in progress: which players have a crash upload open (one at a time each) and the
// lock that serialises log eviction.
type flight struct {
	mu      sync.Mutex
	players map[string]struct{}
	evict   sync.Mutex
}

func (f *flight) enter(player string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, busy := f.players[player]; busy {
		return false
	}
	f.players[player] = struct{}{}
	return true
}

func (f *flight) leave(player string) {
	f.mu.Lock()
	delete(f.players, player)
	f.mu.Unlock()
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// Handlers returns one handler per route pattern from Routes().
func Handlers(d Deps) map[string]http.Handler {
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	n := d.Limits.MaxConcurrentUploads
	if n <= 0 {
		n = 4
	}
	d.uploadSlots = make(chan struct{}, n)
	nb := d.Limits.MaxConcurrentBatches
	if nb <= 0 {
		nb = 16
	}
	d.batchSlots = make(chan struct{}, nb)
	if d.Limits.BodyReadTimeout <= 0 {
		d.Limits.BodyReadTimeout = 3 * time.Second
	}
	d.flight = &flight{players: map[string]struct{}{}}
	return map[string]http.Handler{
		"POST " + PlayerPrefix + "/batch":                            http.HandlerFunc(d.batch),
		"POST " + PlayerPrefix + "/crash":                            http.HandlerFunc(d.crash),
		"GET " + AdminPrefix + "/crashes":                            http.HandlerFunc(d.listCrashes),
		"GET " + AdminPrefix + "/crashes/{id}":                       http.HandlerFunc(d.getCrash),
		"GET " + AdminPrefix + "/crashes/{id}/events/{event_id}/log": http.HandlerFunc(d.crashLog),
		"GET " + AdminPrefix + "/overview":                           http.HandlerFunc(d.overview),
		"GET " + AdminPrefix + "/events":                             http.HandlerFunc(d.eventsOverview),
		"POST " + AdminPrefix + "/crashes/{id}/resolve":              http.HandlerFunc(d.resolve),
		"POST " + AdminPrefix + "/crashes/{id}/ignore":               http.HandlerFunc(d.ignore),
		"POST " + AdminPrefix + "/crashes/{id}/reopen":               http.HandlerFunc(d.reopen),
	}
}

// PlayerHMAC is how a player id is stored: HMAC-SHA256 under the operator's key, truncated to 128 bits.
func PlayerHMAC(key []byte, player uuid.UUID) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(player.String()))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// player returns the verified player's HMAC. A request with no identity can only reach here through a
// route table bug, and is refused.
func (d Deps) player(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := auth.IdentityFrom(r.Context())
	if id == nil || id.Subject == uuid.Nil() {
		WriteError(w, r, http.StatusUnauthorized, "invalid_token", "the access token is not valid")
		return "", false
	}
	return PlayerHMAC(d.HMACKey, id.Subject), true
}

// refuseEncoding is the whole of the decompression policy: none. A client that compressed its body is
// refused, so there is nothing to bound.
func refuseEncoding(w http.ResponseWriter, r *http.Request) bool {
	if enc := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding"))); enc != "" && enc != "identity" {
		WriteError(w, r, http.StatusUnsupportedMediaType, "unsupported_encoding", "request bodies must not be compressed")
		return true
	}
	return false
}

func (d Deps) limited(w http.ResponseWriter, r *http.Request, scope limiter.Scope, player string, units int) bool {
	v, err := d.Limiter.Allow(r.Context(), scope, player, units)
	if err != nil {
		d.Logger.WarnContext(r.Context(), "rate limit store unavailable", slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
		writeRetry(w, r, http.StatusServiceUnavailable, "unavailable", "telemetry is temporarily unavailable", 30*time.Second)
		return true
	}
	if v.OK {
		return false
	}
	d.Metrics.Limited.WithLabelValues(string(scope), v.Reason).Inc()
	code, msg := "rate_limited", "too many requests"
	if v.Reason == "quota" {
		code, msg = "quota_exceeded", "the daily quota is used up"
	}
	writeRetry(w, r, http.StatusTooManyRequests, code, msg, v.RetryAfter)
	return true
}

// batch is POST /api/player/telemetry/batch.
//
// What a request costs is charged before the body is read: one batch unit (and one of the player's
// per-minute requests), whether or not the body turns out to be valid. A refusal that cost nothing would be
// a free probe of the parser. The events it carries are charged afterwards, against the daily event quota,
// once they have been counted.
func (d Deps) batch(w http.ResponseWriter, r *http.Request) {
	player, ok := d.player(w, r)
	if !ok {
		return
	}
	if d.limited(w, r, limiter.ScopeBatch, player, 1) {
		d.Metrics.Batches.WithLabelValues("limited").Inc()
		return
	}
	select {
	case d.batchSlots <- struct{}{}:
		defer func() { <-d.batchSlots }()
	default:
		d.Metrics.Batches.WithLabelValues("busy").Inc()
		d.Metrics.Busy.WithLabelValues("batch").Inc()
		writeRetry(w, r, http.StatusServiceUnavailable, "busy", "too many batches are being processed; retry shortly", 5*time.Second)
		return
	}
	if refuseEncoding(w, r) {
		d.Metrics.Batches.WithLabelValues("rejected").Inc()
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		d.Metrics.Batches.WithLabelValues("rejected").Inc()
		WriteError(w, r, http.StatusUnsupportedMediaType, "unsupported_media_type", "send application/json")
		return
	}
	if r.ContentLength > d.Limits.BatchMaxBytes {
		d.Metrics.Batches.WithLabelValues("rejected").Inc()
		WriteError(w, r, http.StatusRequestEntityTooLarge, "too_large", "the batch is larger than the limit")
		return
	}
	d.readDeadline(w)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, d.Limits.BatchMaxBytes))
	if err != nil {
		d.Metrics.Batches.WithLabelValues("rejected").Inc()
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &tooBig):
			WriteError(w, r, http.StatusRequestEntityTooLarge, "too_large", "the batch is larger than the limit")
		case errors.Is(err, os.ErrDeadlineExceeded):
			WriteError(w, r, http.StatusRequestTimeout, "request_timeout", "the body took too long to arrive")
		default:
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body could not be read")
		}
		return
	}
	b, err := ingest.ParseBatch(body, d.Schema, d.Limits.BatchMaxEvents)
	if err != nil {
		d.Metrics.Batches.WithLabelValues("rejected").Inc()
		var ie *ingest.Error
		if errors.As(err, &ie) {
			WriteError(w, r, ie.Status, ie.Code, ie.Message)
			return
		}
		WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a valid batch")
		return
	}
	if b.Start != nil && !d.Versions.Known(b.Start.ClientVersion) {
		b.Start.ClientVersion = version.Other // a claim the policy does not believe is counted, under one label
	}
	units := b.Accepted + b.DroppedTotal()
	if units < 1 {
		units = 1
	}
	if d.limited(w, r, limiter.ScopeEvents, player, units) {
		d.Metrics.Batches.WithLabelValues("limited").Inc()
		return
	}
	res, err := d.Store.WriteBatch(r.Context(), store.BatchWrite{PlayerHMAC: player, Now: d.now(), Batch: b})
	if err != nil {
		d.Metrics.Batches.WithLabelValues("unavailable").Inc()
		d.Logger.ErrorContext(r.Context(), "batch write failed", slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
		writeRetry(w, r, http.StatusServiceUnavailable, "unavailable", "telemetry is temporarily unavailable", 30*time.Second)
		return
	}
	accepted, dropped := b.Accepted-res.Orphans, b.DroppedTotal()+res.Orphans
	d.Metrics.Batches.WithLabelValues("accepted").Inc()
	if res.Orphans > 0 {
		d.Metrics.Dropped.WithLabelValues(ingest.DropOrphan).Add(float64(res.Orphans))
	}
	for reason, n := range b.Dropped {
		d.Metrics.Dropped.WithLabelValues(reason).Add(float64(n))
	}
	d.countKinds(b, res)
	writeJSON(w, http.StatusAccepted, map[string]int{"accepted": accepted, "dropped": dropped})
}

// readDeadline bounds how long the body of this request may take to arrive. A connection that trickles
// bytes holds a processing slot and a goroutine for as long as the server's own read timeout allows
// (ten seconds); a few such connections would starve everyone, so the body gets a short deadline of its own.
// A ResponseWriter that cannot set one (a test recorder) is left alone.
func (d Deps) readDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(d.Limits.BodyReadTimeout))
}

func (d Deps) countKinds(b *ingest.Batch, res store.BatchResult) {
	if b.Start != nil {
		d.Metrics.Events.WithLabelValues("session_start", "accepted").Inc()
	}
	if b.End != nil {
		result := "accepted"
		if res.Orphans > 0 {
			result = "dropped"
		}
		d.Metrics.Events.WithLabelValues("session_end", result).Inc()
	}
	if n := len(b.Events); n > 0 {
		d.Metrics.Events.WithLabelValues("event", "accepted").Add(float64(n))
	}
	if n := b.DroppedTotal(); n > 0 {
		d.Metrics.Events.WithLabelValues("any", "dropped").Add(float64(n))
	}
}

// crash is POST /api/player/telemetry/crash.
func (d Deps) crash(w http.ResponseWriter, r *http.Request) {
	player, ok := d.player(w, r)
	if !ok {
		return
	}
	if refuseEncoding(w, r) {
		d.Metrics.Crashes.WithLabelValues("rejected").Inc()
		return
	}
	// Charged before the body is read: a client that sends garbage still spends its budget.
	if d.limited(w, r, limiter.ScopeCrash, player, 1) {
		d.Metrics.Crashes.WithLabelValues("limited").Inc()
		return
	}
	// Per-player limits mean little when accounts are free to make, so there is also one budget for all
	// players together: the ceiling on what the service will store in a day.
	if d.limited(w, r, limiter.ScopeCrashGlobal, "global", 1) {
		d.Metrics.Crashes.WithLabelValues("limited").Inc()
		return
	}
	// One upload per player at a time, and only so many in all; the rest are told to come back shortly. The
	// rate limit above is per player, so it does not bound a crowd of players crashing together, and a
	// slot is held for as long as the body takes to arrive.
	if !d.flight.enter(player) {
		d.Metrics.Crashes.WithLabelValues("busy").Inc()
		d.Metrics.Busy.WithLabelValues("crash_player").Inc()
		writeRetry(w, r, http.StatusServiceUnavailable, "busy", "a crash report from this player is already being processed", 5*time.Second)
		return
	}
	defer d.flight.leave(player)
	select {
	case d.uploadSlots <- struct{}{}:
		defer func() { <-d.uploadSlots }()
	default:
		d.Metrics.Crashes.WithLabelValues("busy").Inc()
		d.Metrics.Busy.WithLabelValues("crash").Inc()
		writeRetry(w, r, http.StatusServiceUnavailable, "busy", "too many crash reports are being processed; retry shortly", 5*time.Second)
		return
	}
	d.readDeadline(w)
	up, err := upload.ReadCrash(w, r, upload.Limits{Body: d.Limits.CrashBodyMax, Report: d.Limits.CrashReportMax, Log: d.Limits.CrashLogMax})
	if err != nil {
		d.Metrics.Crashes.WithLabelValues("rejected").Inc()
		status, code := http.StatusBadRequest, "invalid_upload"
		switch {
		case errors.Is(err, upload.ErrNotMultipart):
			status, code = http.StatusUnsupportedMediaType, "unsupported_media_type"
		case errors.Is(err, upload.ErrTooLarge):
			status, code = http.StatusRequestEntityTooLarge, "too_large"
		case errors.Is(err, upload.ErrTimeout):
			status, code = http.StatusRequestTimeout, "request_timeout"
		case errors.Is(err, upload.ErrDigestMismatch):
			code = "digest_mismatch"
		case errors.Is(err, upload.ErrBadDigest):
			code = "invalid_digest"
		case errors.Is(err, upload.ErrNoReport):
			code = "report_required"
		case errors.Is(err, upload.ErrEncodedPart):
			status, code = http.StatusUnsupportedMediaType, "unsupported_encoding"
		}
		WriteError(w, r, status, code, err.Error())
		return
	}
	rep, err := ingest.ParseCrash(up.Report)
	if err != nil {
		d.Metrics.Crashes.WithLabelValues("rejected").Inc()
		var ie *ingest.Error
		if errors.As(err, &ie) {
			WriteError(w, r, ie.Status, ie.Code, ie.Message)
			return
		}
		WriteError(w, r, http.StatusBadRequest, "invalid_report", "the report is not valid")
		return
	}
	if !d.Versions.Known(rep.ClientVersion) {
		rep.ClientVersion = version.Unknown // never moves a group's last version, never reopens one
	}
	stored, err := rep.Marshal()
	if err != nil {
		d.Metrics.Crashes.WithLabelValues("rejected").Inc()
		WriteError(w, r, http.StatusBadRequest, "report_too_large", "the report cannot be reduced to the stored size")
		return
	}
	fp := rep.Fingerprint()

	eventID := uuid.New()
	var logBytes int
	var logSHA, logVolume string
	logStored := false
	if up.HasLog && len(up.Log) > 0 {
		clean := []byte(scrubLog(string(up.Log), int(d.Limits.CrashLogMax)))
		d.makeRoom(r.Context(), int64(len(clean)))
		switch err := d.Logs.Put(eventID, clean); {
		case err == nil:
			logStored, logBytes, logVolume = true, len(clean), d.Logs.VolumeID()
			sum := sha256.Sum256(clean)
			logSHA = hex.EncodeToString(sum[:])
		case errors.Is(err, logstore.ErrFull):
			d.Metrics.LogsDropped.WithLabelValues("full").Inc()
		default:
			d.Metrics.LogsDropped.WithLabelValues("error").Inc()
			d.Logger.WarnContext(r.Context(), "crash log not stored", slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
		}
	}

	res, err := d.Store.WriteCrash(r.Context(), store.CrashWrite{
		EventID: eventID, PlayerHMAC: player, Now: d.now(), Report: rep, ReportJSON: stored,
		Fingerprint: fp.Fingerprint, Frames: fp.Frames,
		LogStored: logStored, LogBytes: logBytes, LogSHA256: logSHA, GroupEventCap: d.Limits.GroupEventCap,
		LogVolume: logVolume, KeepFirst: d.Limits.KeepFirst, PerPlayerCap: d.Limits.PerPlayerCap, GroupLogCap: d.Limits.GroupLogCap,
		RegressionMinPlayers: d.Limits.RegressionMinPlayers,
	})
	if err != nil {
		if logStored {
			d.Logs.Delete(eventID)
		}
		d.Metrics.Crashes.WithLabelValues("unavailable").Inc()
		d.Logger.ErrorContext(r.Context(), "crash write failed", slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
		writeRetry(w, r, http.StatusServiceUnavailable, "unavailable", "telemetry is temporarily unavailable", 30*time.Second)
		return
	}
	for _, id := range res.TrimmedLog {
		d.Logs.Delete(id) // includes the new event's own log when its player was over their share
	}
	if res.LogDropped {
		logStored = false
	}
	d.Metrics.Crashes.WithLabelValues("stored").Inc()
	d.Metrics.CrashKinds.WithLabelValues(rep.Kind).Inc()
	if res.NewGroup {
		d.Metrics.NewGroups.Inc()
	}
	if res.Regressed {
		d.Metrics.Regressions.Inc()
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"id": eventID.String(), "stored_log": logStored})
}

// scrubLog makes an uploaded log storable: control characters neutralised, personal data replaced, and
// the tail kept if it is still over max bytes (a log is read from the bottom).
func scrubLog(raw string, max int) string {
	s := scrub.Text(scrub.SanitizeLog(raw))
	if len(s) > max {
		s = s[len(s)-max:]
		for len(s) > 1 && !utf8.RuneStart(s[0]) { // do not start in the middle of a rune
			s = s[1:]
		}
	}
	return s
}

// makeRoom evicts the oldest stored logs until a log of need bytes fits under the high-water mark. The
// volume's cap is a last resort, not the policy: if it were, the volume would fill with whatever arrived
// first (hostile or not) and refuse every later log until retention freed some. Evicted logs keep their
// reports.
//
// Only this volume's logs are candidates, and a log is marked removed only once it is gone from this
// volume: with a volume per copy, the globally oldest logs may be another copy's, and marking those
// removed would have that copy delete them as orphans (design/38-replica-audit.md, risk 4). Copies
// sharing a volume may evict the same rows at once; both find the file gone and mark it, which is the
// same outcome.
func (d Deps) makeRoom(ctx context.Context, need int64) {
	hw := d.Logs.HighWater()
	if d.Logs.Used()+need <= hw {
		return
	}
	d.flight.evict.Lock()
	defer d.flight.evict.Unlock()
	for round := 0; round < 20 && d.Logs.Used()+need > hw; round++ {
		old, err := d.Store.OldestLogEvents(ctx, d.Logs.VolumeID(), 50)
		if err != nil || len(old) == 0 {
			if err != nil {
				d.Logger.WarnContext(ctx, "cannot list old logs to evict", slog.Any("error", err))
			}
			return
		}
		var removed []uuid.UUID
		for _, id := range old {
			if !d.Logs.Remove(id) {
				continue // still there; the next sweep retries it, and its row keeps saying so
			}
			removed = append(removed, id)
			d.Metrics.LogsEvicted.Inc()
			if d.Logs.Used()+need <= hw {
				break
			}
		}
		if len(removed) == 0 {
			d.Logger.WarnContext(ctx, "cannot delete old logs to make room")
			return
		}
		if err := d.Store.MarkLogsRemoved(ctx, removed); err != nil {
			d.Logger.WarnContext(ctx, "cannot mark evicted logs", slog.Any("error", err))
			return
		}
	}
}
