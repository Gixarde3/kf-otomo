// Package curated serves the recording lists an operator publishes, in the order the
// operator published them.
//
// A **list** is an ordered set of recording ids under a name ("featured", "staff-picks").
// The service's whole part in it is to serve that order: it does not rank, score, sample
// or refresh a list, and it has no notion of why an id is in one. Who fills a list — a
// person editing a Config document, or a job that opens a pull request against it — is
// outside this service, which is the point: the platform publishes an order and a client
// renders it.
//
// The document is a Config namespace, `patch.curated`, of the shape
//
//	{"featured": ["match-1", "match-2"], "staff-picks": ["match-9"]}
//
// so a list is policy-as-data like every other rule set in otomo: versioned, schema-checked
// by Config, and released rather than compiled in. Patch reads the version the live
// release names in its server manifest, hash-checks it exactly as it hash-checks a
// manifest, and keeps the last good document when a read, a hash or the shape fails.
//
// A deleted recording is not an error and not a hole: the store omits it and the list is
// served without that entry (see internal/api's curated path), because a retention sweep
// must not be able to break a published list.
package curated

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/patch/internal/manifest"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
)

const (
	// Namespace is the Config namespace the lists are published in. It is a fixed name
	// rather than configuration: the document's meaning is "the lists this Patch serves",
	// so pointing Patch at a different namespace would publish a document written for
	// something else.
	Namespace = "patch.curated"

	// Channel is the release channel the lists are read from. Curated lists are
	// player-facing content, and the public recording routes are not channel-scoped, so
	// there is exactly one answer to give: the live release's.
	Channel = "live"

	// MaxLists and MaxEntries bound the document. They are budgets for the same reason
	// every other limit here is: the document is rendered into one response per request
	// and read into memory on every reload, so its size is a quantity an operator could
	// otherwise choose for the service.
	MaxLists   = 32
	MaxEntries = 500

	// MaxDocumentBytes bounds the raw document before it is parsed, so a malformed or
	// accidental multi-megabyte body costs a refused read rather than a decode.
	MaxDocumentBytes = 256 << 10
)

// namePattern is the alphabet a list name may use. Lowercase, digits, "_.-" and starting
// with a letter or digit: a list name is a query parameter value and a log field, and one
// spelling of each name is enough.
var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)

// ErrInvalidDocument is the class every refusal of a curated document belongs to. It is
// returned instead of a partially parsed document, so a bad publication leaves the last
// good lists in place rather than replacing them with half of itself.
var ErrInvalidDocument = errors.New("invalid curated document")

// Document is one namespace body: list name → recording ids in the published order.
type Document map[string][]string

// ValidateName reports whether name may name a curated list.
func ValidateName(name string) bool {
	return namePattern.MatchString(name)
}

// Parse decodes and checks a curated document.
//
// Every rule here is a boundary rather than a preference: at most MaxLists lists, at most
// MaxEntries entries per list, each id in the recording alphabet (it is a primary key
// lookup and a JSON field), and no repeated id within one list (a repeat would render the
// same recording twice and there is no sensible reading of that). Nothing about the order
// is checked, because the order is the content.
func Parse(body []byte) (Document, error) {
	if len(body) == 0 {
		return nil, fmt.Errorf("%w: empty document", ErrInvalidDocument)
	}
	if len(body) > MaxDocumentBytes {
		return nil, fmt.Errorf("%w: %d bytes, at most %d", ErrInvalidDocument, len(body), MaxDocumentBytes)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidDocument, err)
	}
	if len(raw) > MaxLists {
		return nil, fmt.Errorf("%w: %d lists, at most %d", ErrInvalidDocument, len(raw), MaxLists)
	}

	doc := make(Document, len(raw))
	for name, value := range raw {
		if !ValidateName(name) {
			return nil, fmt.Errorf("%w: list name %q must match %s", ErrInvalidDocument, name, namePattern)
		}
		var ids []string
		if err := json.Unmarshal(value, &ids); err != nil {
			return nil, fmt.Errorf("%w: list %q is not an array of recording ids", ErrInvalidDocument, name)
		}
		if len(ids) > MaxEntries {
			return nil, fmt.Errorf("%w: list %q has %d entries, at most %d", ErrInvalidDocument, name, len(ids), MaxEntries)
		}
		seen := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			if !recording.ValidateID(id) {
				return nil, fmt.Errorf("%w: list %q names %q, which is not a recording id", ErrInvalidDocument, name, id)
			}
			if _, dup := seen[id]; dup {
				return nil, fmt.Errorf("%w: list %q names %q twice", ErrInvalidDocument, name, id)
			}
			seen[id] = struct{}{}
		}
		doc[name] = ids
	}
	return doc, nil
}

// Empty is the document a release that does not carry the namespace publishes: no lists
// at all, which is a well-defined state rather than an error. A release published before
// the namespace existed is exactly that release.
func Empty() Document { return Document{} }

// Holder is the in-memory document every reader shares. It is replaced wholesale on a
// successful reload, so a reader either sees the previous publication or the new one and
// never a half-updated map.
type Holder struct {
	p atomic.Pointer[Document]
}

// NewHolder returns a Holder with no document published. Its List reports nothing, which
// is what a service that has not loaded a release yet should answer.
func NewHolder() *Holder { return &Holder{} }

// Publish replaces the document. Callers must not mutate d afterwards.
func (h *Holder) Publish(d Document) {
	if h == nil {
		return
	}
	if d == nil {
		d = Empty()
	}
	h.p.Store(&d)
}

// List returns one published list's ids in order. The second result is false when no
// document has been published or the document does not name that list — the caller turns
// that into a 404, because a list that was never published is not an empty list.
//
// The slice is a copy: a caller cannot mutate what every other request reads.
func (h *Holder) List(name string) ([]string, bool) {
	if h == nil {
		return nil, false
	}
	doc := h.p.Load()
	if doc == nil {
		return nil, false
	}
	ids, ok := (*doc)[name]
	if !ok {
		return nil, false
	}
	return append([]string(nil), ids...), true
}

// Loaded reports whether a document has been published, even an empty one: false means the
// loader has not yet read the release, or could not.
func (h *Holder) Loaded() bool { return h != nil && h.p.Load() != nil }

// AllIDs returns every recording id any published list names, without duplicates. The
// retention sweep spares them: a recording an operator put in a list is curated.
func (h *Holder) AllIDs() []string {
	if h == nil {
		return nil
	}
	doc := h.p.Load()
	if doc == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, ids := range *doc {
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// Names returns the published list names, sorted, for a log line or a diagnostic. It is
// not served: which lists exist is the operator's publication, not an inventory the
// service advertises.
func (h *Holder) Names() []string {
	if h == nil {
		return nil
	}
	doc := h.p.Load()
	if doc == nil {
		return nil
	}
	out := make([]string, 0, len(*doc))
	for name := range *doc {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// querier is the slice of pgx the loader needs. *pgxpool.Pool satisfies it, and a test can
// substitute its own.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// pin is the release's description of the namespace version it was published with, taken
// from the server manifest's config map: the same {version, sha256} pair Config writes for
// every namespace a release carries.
type pin struct {
	Version int    `json:"version"`
	SHA256  string `json:"sha256"`
}

// Loader reads the pinned version of the curated namespace and publishes it.
type Loader struct {
	DB     querier
	Holder *Holder
	Log    *slog.Logger

	// Channel overrides Channel. It exists for tests; production leaves it empty.
	Channel string
}

const selectPin = `
	SELECT COALESCE(r.server_manifest -> 'config' -> $2, 'null'::jsonb)::text
	  FROM channel_head h
	  JOIN release r USING (release_id)
	 WHERE h.channel = $1`

const selectDocument = `
	SELECT body::text, sha256
	  FROM config_version
	 WHERE namespace = $1 AND version = $2`

// Querier is the slice of pgx the loader needs. *pgxpool.Pool satisfies it, and a test can
// substitute its own.
type Querier = querier

// FetchPinned reads the canonical body of one server-audience namespace as the channel's
// current release pins it: the pin from the release's server manifest, the body from
// config_version, and the SHA-256 the release names checked against the canonical bytes.
//
// found is false when the release does not carry the namespace, which is a well-defined
// state and not an error: a release published before a namespace existed is exactly that
// release. Every other failure (no channel head, a pin that is malformed, a version that
// is missing, a digest that disagrees) is an error and publishes nothing, which is what
// lets each caller keep its last good document.
//
// It is the one place that reads a namespace this way, shared by this package's lists and
// by the rule-driven curation document, so the two cannot disagree about what "the
// published version" means.
func FetchPinned(ctx context.Context, db Querier, channel, namespace string) (body []byte, version int, found bool, err error) {
	var pinBody []byte
	err = db.QueryRow(ctx, selectPin, channel, namespace).Scan(&pinBody)
	return fetchPinnedBody(ctx, db, channel, namespace, pinBody, err)
}

// selectPinAt is selectPin plus the time the channel head last moved, read in the same
// statement so the time and the pin describe the same head.
const selectPinAt = `
	SELECT COALESCE(r.server_manifest -> 'config' -> $2, 'null'::jsonb)::text, h.updated_at
	  FROM channel_head h
	  JOIN release r USING (release_id)
	 WHERE h.channel = $1`

// FetchPinnedAt is FetchPinned that also returns when the channel head last moved
// (channel_head.updated_at). Config sets that on every move of the head, a publish and a
// rollback alike, so unlike the release id or the namespace version it moves forward when an
// operator rolls back. The curation worker uses it to tell which of several Patch copies has
// read the newer rules (design/38-replica-audit.md, risk 3).
func FetchPinnedAt(ctx context.Context, db Querier, channel, namespace string) (body []byte, version int, headAt time.Time, found bool, err error) {
	var pinBody []byte
	err = db.QueryRow(ctx, selectPinAt, channel, namespace).Scan(&pinBody, &headAt)
	body, version, found, err = fetchPinnedBody(ctx, db, channel, namespace, pinBody, err)
	return body, version, headAt, found, err
}

// fetchPinnedBody is the part of FetchPinned after the pin has been read: decode it, read the
// version it names and check the digest. err is the pin query's error.
func fetchPinnedBody(ctx context.Context, db Querier, channel, namespace string, pinBody []byte, err error) (body []byte, version int, found bool, _ error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, false, fmt.Errorf("curated: channel %q has no head", channel)
	}
	if err != nil {
		return nil, 0, false, fmt.Errorf("curated: read channel head: %w", err)
	}

	var p *pin
	if err := json.Unmarshal(pinBody, &p); err != nil {
		return nil, 0, false, fmt.Errorf("curated: decode %s pin: %w", namespace, err)
	}
	if p == nil {
		return nil, 0, false, nil
	}
	if p.Version < 1 || len(p.SHA256) != 64 {
		return nil, 0, false, fmt.Errorf("curated: %s pin has version %d and sha %q", namespace, p.Version, p.SHA256)
	}

	var (
		raw []byte
		sum string
	)
	if err := db.QueryRow(ctx, selectDocument, namespace, p.Version).Scan(&raw, &sum); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, 0, false, fmt.Errorf("curated: %s version %d is not in the database", namespace, p.Version)
		}
		return nil, 0, false, fmt.Errorf("curated: read %s version %d: %w", namespace, p.Version, err)
	}

	canonical, err := manifest.Canonical(raw)
	if err != nil {
		return nil, 0, false, fmt.Errorf("curated: canonicalize %s version %d: %w", namespace, p.Version, err)
	}
	got := sha256.Sum256(canonical)
	if !strings.EqualFold(hex.EncodeToString(got[:]), sum) {
		return nil, 0, false, fmt.Errorf("curated: %s version %d hashes to %s, want %s",
			namespace, p.Version, hex.EncodeToString(got[:]), sum)
	}
	return canonical, p.Version, true, nil
}

// Load reads the live release's pinned curated document once and publishes it.
//
// Nothing is published on failure: a missing release, a namespace version that is not
// there, a body that does not hash to the digest the release names, and a document that
// does not parse all keep the previous publication. That is the same last-good rule the
// manifest loader follows, and it is why a bad publication cannot empty a client's
// featured tab.
func (l *Loader) Load(ctx context.Context) error {
	channel := l.Channel
	if channel == "" {
		channel = Channel
	}

	canonical, version, found, err := FetchPinned(ctx, l.DB, channel, Namespace)
	if err != nil {
		return err
	}
	if !found {
		// The release does not carry the namespace: no lists, deliberately, not an error.
		l.Holder.Publish(Empty())
		l.logger().Info("no curated lists in this release", slog.String("channel", channel))
		return nil
	}

	doc, err := Parse(canonical)
	if err != nil {
		return fmt.Errorf("curated: %s version %d: %w", Namespace, version, err)
	}
	l.Holder.Publish(doc)
	l.logger().Info("curated lists published",
		slog.String("channel", channel),
		slog.Int("version", version),
		slog.Int("lists", len(doc)),
		slog.String("names", strings.Join(l.Holder.Names(), ",")))
	return nil
}

// Run loads once and then re-reads on every tick until ctx is cancelled. A failed reload
// is logged and the previous lists stay in place, which is the only behaviour a client can
// be given: an empty featured tab because Config was briefly unreachable would be worse
// than a slightly stale one.
func (l *Loader) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	l.refresh(ctx)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.refresh(ctx)
		}
	}
}

func (l *Loader) refresh(ctx context.Context) {
	if err := l.Load(ctx); err != nil {
		l.logger().Error("curated lists not reloaded; keeping the previous publication",
			slog.Any("error", err))
	}
}

func (l *Loader) logger() *slog.Logger {
	if l.Log != nil {
		return l.Log
	}
	return slog.Default()
}
