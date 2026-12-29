// The update gate's admin API: GET and PUT /api/admin/ops/update-gate
// (02-ops-gates OG-9, R25, R6).
//
// The page it serves is the operator's half of the update gate. The other half - what
// each channel's release says, copied by the reconciler - is read out beside it in the
// same body, so a person can see whether the policy they are about to save agrees with
// the release it will be enforced beside.
//
// Nothing here knows a game: a channel is one of the deployment's three, a platform is
// a slug the operator types, and a version is three numbers. The service stores what it
// is given, so a platform that ships next year needs no change here.

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
	"github.com/otomo-live/otomo/services/ops/internal/store"
)

// UpdateGatePath is the admin route for the update gate document. The gateway forwards
// /api/admin/... unstripped, so this is both the path the console requests and the path
// registered here.
const UpdateGatePath = "/api/admin/ops/update-gate"

// The limits an update gate edit is held to. They are the same numbers the screen states
// in its own validation, so a value the form accepts is never refused here for a reason
// the person could not see.
const (
	// MaxGates bounds the document. A deployment has three channels and a handful of
	// platforms; anything near this is a mistake or a probe.
	MaxGates = 64
	// MaxPlatform is the longest platform slug, in characters.
	MaxPlatform = 32
	// MaxStoreURL is the longest store URL accepted, in characters (design/23 §2.1).
	MaxStoreURL = 2048
	// MaxGateMessage is the longest single locale's message, in characters.
	MaxGateMessage = 500
	// MaxGateLocales caps the locales one gate's message may carry (design/23 §2.1).
	MaxGateLocales = 10
	// updateGateMaxBody is the largest PUT body accepted.
	updateGateMaxBody = 64 << 10
)

// minVersionRE is the grammar for a minimum client version: three dot-separated decimal
// components. It mirrors Config's min_client_version validator
// (services/config/internal/api/releases.go), because a gate naming a version the
// release writer could not have written would be a comparison with no meaning.
var minVersionRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// platformRE is a platform slug: lower case, digits, one separator allowed, starting
// with a letter or digit. Deliberately a shape and not a list - the platforms are a
// game's, and otomo is not the place that decides what one is.
var platformRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// validChannel reports whether ch is one of the three channels the deployment has. It is
// the same ladder Config and the reconciler's cache use.
func validChannel(ch string) bool {
	return ch == "dev" || ch == "staging" || ch == "live"
}

// UpdateGate is the wire form of the one update gate document.
type UpdateGate struct {
	Revision  int64           `json:"revision"`
	Gates     []snapshot.Gate `json:"gates"`
	UpdatedBy string          `json:"updated_by"`
	UpdatedAt string          `json:"updated_at"`
}

// updateGateRequest is one gate in the PUT body. It is separate from snapshot.Gate so a
// field renamed on the wire is a compile error here rather than a field the service
// silently ignored: the endpoint rejects unknown members on purpose.
type updateGateRequest struct {
	Channel    string            `json:"channel"`
	Platform   string            `json:"platform"`
	MinVersion string            `json:"min_version"`
	StoreURL   *string           `json:"store_url"`
	Message    map[string]string `json:"message"`
	Enforce    bool              `json:"enforce"`
}

// updateGateUpdate is the PUT body: the whole list, plus the note for the audit trail.
// Gates is a pointer so an absent list is distinguishable from an explicit empty one:
// the first is a client that meant to change something else, the second is how every
// gate is cleared.
type updateGateUpdate struct {
	Gates  *[]updateGateRequest `json:"gates"`
	Reason string               `json:"reason"`
}

// updateCacheItem is one channel's reconciler cache, as the page shows it (OG-9's
// "read-only sync status and release id"). It is not editable here: the reconciler
// writes it from the channel's release, and a second writer would make the two halves of
// the page disagree about which one is the release.
type updateCacheItem struct {
	Channel          string `json:"channel"`
	ReleaseID        int64  `json:"release_id"`
	MinClientVersion string `json:"min_client_version"`
	ManifestETag     string `json:"manifest_etag"`
	SyncedAt         string `json:"synced_at"`
}

// updateGateResponse is the GET and PUT body. One wrapper rather than the document at
// the top level, so a later member beside it cannot be mistaken for one of the
// document's own.
type updateGateResponse struct {
	UpdateGate UpdateGate        `json:"update_gate"`
	Cache      []updateCacheItem `json:"cache"`
}

// UpdateGateStore is the persistence the handlers need. *store.DB satisfies it.
type UpdateGateStore interface {
	ReadUpdateGate(ctx context.Context) (snapshot.UpdateGateRow, error)
	WriteUpdateGate(ctx context.Context, w store.UpdateGateWrite) (snapshot.UpdateGateRow, error)
}

// UpdateCacheStore is the reconciler's cache, read for the page's sync-status panel.
type UpdateCacheStore interface {
	ReadUpdateCache(ctx context.Context) ([]snapshot.ChannelRow, error)
}

// UpdateGateDeps is everything the handlers need.
type UpdateGateDeps struct {
	// Keys authenticates the caller. A nil *Keys admits nothing, so a deployment
	// without OPS_ADMIN_KEY_PATHS refuses every call rather than opening the route.
	Keys  *servicekey.Keys
	Store UpdateGateStore
	// Cache is the reconciler's cache. A nil Cache serves the document alone, with an
	// empty cache list: the panel is a diagnostic and must not be the reason an
	// operator cannot fix a gate.
	Cache UpdateCacheStore
	// Rebuilt is called after a successful write, so the enforcers see the new policy
	// on their next request instead of on the next periodic rebuild. Nil is allowed:
	// the ticker still picks it up.
	Rebuilt func(ctx context.Context) error
	Now     func() time.Time
	Log     *slog.Logger
}

// UpdateGateGet serves the document and the cache beside it to any staff role.
func UpdateGateGet(deps UpdateGateDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := authorizeStaff(w, r, deps.Keys, servicekey.UpdateGateReadRoles, "the update gate"); !ok {
			return
		}
		if deps.Store == nil {
			WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "the update gate is not available")
			return
		}
		row, err := deps.Store.ReadUpdateGate(r.Context())
		if err != nil {
			writeUpdateGateStoreError(w, r, deps.Log, "read update gate", err)
			return
		}
		body, err := updateGateResponseFrom(r.Context(), row, deps)
		if err != nil {
			writeUpdateGateStoreError(w, r, deps.Log, "read update cache", err)
			return
		}
		writeJSON(w, r, http.StatusOK, body)
	}
}

// UpdateGatePut replaces the document, then rebuilds the snapshot so enforcers see it at
// once. Every accepted write leaves one ops_audit row (R25).
func UpdateGatePut(deps UpdateGateDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		role, ok := authorizeStaff(w, r, deps.Keys, servicekey.UpdateGateWriteRoles, "the update gate")
		if !ok {
			return
		}
		if deps.Store == nil {
			WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "the update gate is not available")
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, updateGateMaxBody)
		dec := json.NewDecoder(r.Body)
		// An unknown field is a client that believes a gate has something it does not:
		// silently dropping it would save a policy nobody asked for.
		dec.DisallowUnknownFields()
		var update updateGateUpdate
		if err := dec.Decode(&update); err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed",
				fmt.Sprintf("the body could not be read: %v", err))
			return
		}

		write, problems := updateGateWriteFrom(update, actorFrom(r, role))
		if len(problems) > 0 {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", strings.Join(problems, "; "))
			return
		}

		row, err := deps.Store.WriteUpdateGate(r.Context(), write)
		if err != nil {
			writeUpdateGateStoreError(w, r, deps.Log, "write update gate", err)
			return
		}

		if deps.Rebuilt != nil {
			// A failed rebuild is not a failed write: the row is committed and the
			// periodic rebuild will pick it up within RebuildInterval, so the caller is
			// told the truth (saved) and the failure is left in the log.
			if err := deps.Rebuilt(r.Context()); err != nil && deps.Log != nil {
				deps.Log.Warn("update gate saved but the snapshot rebuild failed; the next rebuild will pick it up",
					slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
			}
		}

		body, err := updateGateResponseFrom(r.Context(), row, deps)
		if err != nil {
			writeUpdateGateStoreError(w, r, deps.Log, "read update cache", err)
			return
		}
		writeJSON(w, r, http.StatusOK, body)
	}
}

// updateGateResponseFrom renders a stored row and the cache beside it.
func updateGateResponseFrom(ctx context.Context, row snapshot.UpdateGateRow, deps UpdateGateDeps) (updateGateResponse, error) {
	gates, err := snapshot.DecodeGates(row.Gates)
	if err != nil {
		// The column is written only through this package, so this is a hand-edited
		// row. Reporting it beats serving a page that quietly drops the gate.
		return updateGateResponse{}, err
	}
	cache := []updateCacheItem{}
	if deps.Cache != nil {
		rows, err := deps.Cache.ReadUpdateCache(ctx)
		if err != nil {
			return updateGateResponse{}, err
		}
		for _, c := range rows {
			cache = append(cache, updateCacheItem{
				Channel:          c.Channel,
				ReleaseID:        c.ReleaseID,
				MinClientVersion: c.MinClientVersion,
				ManifestETag:     c.ManifestETag,
				SyncedAt:         c.SyncedAt.UTC().Format(time.RFC3339),
			})
		}
	}
	return updateGateResponse{
		UpdateGate: UpdateGate{
			Revision:  row.Revision,
			Gates:     gates,
			UpdatedBy: row.UpdatedBy,
			UpdatedAt: row.UpdatedAt.UTC().Format(time.RFC3339),
		},
		Cache: cache,
	}, nil
}

// updateGateWriteFrom validates an update and turns it into the store's input. The
// problems are all reported at once, so a person fixes the form in one pass.
func updateGateWriteFrom(update updateGateUpdate, actor actor) (store.UpdateGateWrite, []string) {
	var problems []string
	if update.Gates == nil {
		problems = append(problems, "gates is required; send an empty list to clear every gate")
	}
	reason := strings.TrimSpace(update.Reason)
	if len([]rune(reason)) > MaxAuditReason {
		problems = append(problems, fmt.Sprintf("reason must be at most %d characters", MaxAuditReason))
	}
	if actor.id == "" {
		problems = append(problems, "the caller did not identify an actor")
	}
	if len(problems) > 0 {
		return store.UpdateGateWrite{}, problems
	}

	gates, problems := checkGates(*update.Gates)
	if len(problems) > 0 {
		return store.UpdateGateWrite{}, problems
	}

	encoded, err := snapshot.EncodeGates(gates)
	if err != nil {
		return store.UpdateGateWrite{}, []string{"the gates could not be encoded"}
	}
	if reason == "" {
		reason = "update gate changed from the admin API"
	}
	return store.UpdateGateWrite{
		Gates:     encoded,
		ActorID:   actor.id,
		ActorName: actor.name,
		Reason:    reason,
	}, nil
}

// checkGates validates every gate, trims it, and refuses two gates for the same channel
// and platform: the pair is the key, and a second entry would be a policy the enforcer
// could read either way.
func checkGates(in []updateGateRequest) ([]snapshot.Gate, []string) {
	if len(in) > MaxGates {
		return nil, []string{fmt.Sprintf("gates holds %d entries, the limit is %d", len(in), MaxGates)}
	}

	var problems []string
	out := make([]snapshot.Gate, 0, len(in))
	seen := map[string]bool{}
	for index, raw := range in {
		channel := strings.TrimSpace(raw.Channel)
		platform := strings.TrimSpace(raw.Platform)
		version := strings.TrimSpace(raw.MinVersion)
		label := fmt.Sprintf("gate %d", index+1)
		if channel != "" && platform != "" {
			label = channel + "/" + platform
		}

		if !validChannel(channel) {
			problems = append(problems, fmt.Sprintf("%s: channel must be one of dev, staging, live (got %q)", label, raw.Channel))
		}
		if !platformRE.MatchString(platform) {
			problems = append(problems, fmt.Sprintf("%s: platform must be a lower-case slug of at most %d characters (got %q)", label, MaxPlatform, raw.Platform))
		}
		if !minVersionRE.MatchString(version) {
			problems = append(problems, fmt.Sprintf("%s: min_version must be three dot-separated numbers such as 1.2.3 (got %q)", label, raw.MinVersion))
		}
		key := channel + "\x00" + platform
		if seen[key] {
			problems = append(problems, fmt.Sprintf("%s is named twice; there is one gate per channel and platform", label))
		}
		seen[key] = true

		storeURL, urlProblems := checkStoreURL(label, raw.StoreURL)
		problems = append(problems, urlProblems...)
		message, messageProblems := checkGateMessage(label, raw.Message)
		problems = append(problems, messageProblems...)
		if raw.Enforce && !hasText(message) {
			problems = append(problems, fmt.Sprintf("%s: a gate that enforces must carry a message, because a refused player is shown it", label))
		}

		out = append(out, snapshot.Gate{
			Channel:    channel,
			Platform:   platform,
			MinVersion: version,
			StoreURL:   storeURL,
			Message:    message,
			Enforce:    raw.Enforce,
		})
	}
	return out, problems
}

// checkStoreURL trims an optional store URL and requires it to be an absolute https URL.
// http is refused rather than upgraded: a player sent to fetch an executable over plain
// http is a downgrade waiting to happen.
func checkStoreURL(label string, raw *string) (*string, []string) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, nil
	}
	if len([]rune(trimmed)) > MaxStoreURL {
		return nil, []string{fmt.Sprintf("%s: store_url is longer than %d characters", label, MaxStoreURL)}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, []string{fmt.Sprintf("%s: store_url must be an https URL (got %q)", label, trimmed)}
	}
	return &trimmed, nil
}

// checkGateMessage validates the localised message: the tag and length rules a
// maintenance notice has, plus the locale cap design/23 §2.1 sets for this object.
func checkGateMessage(label string, in map[string]string) (map[string]string, []string) {
	if len(in) > MaxGateLocales {
		return map[string]string{}, []string{
			fmt.Sprintf("%s: message holds %d locales, the limit is %d", label, len(in), MaxGateLocales),
		}
	}
	message, problems := checkLocales(label+": message", in, MaxGateMessage)
	if message == nil {
		message = map[string]string{}
	}
	return message, problems
}

// writeUpdateGateStoreError maps a store failure to the COM-5 envelope. A missing row is
// "unavailable", the same as an unbuilt snapshot: the schema is not the one this binary
// expects, and no retry from the console will fix it.
func writeUpdateGateStoreError(w http.ResponseWriter, r *http.Request, log *slog.Logger, operation string, err error) {
	if errors.Is(err, store.ErrNotFound) {
		WriteError(w, r, http.StatusServiceUnavailable, "unavailable",
			"the update gate is missing; run ops migrate")
		return
	}
	if log != nil {
		log.LogAttrs(r.Context(), slog.LevelError, "internal error",
			slog.String("operation", operation), slog.Any("error", err),
			slog.String("request_id", RequestID(r.Context())))
	}
	WriteError(w, r, http.StatusInternalServerError, "internal_error", "internal server error")
}
