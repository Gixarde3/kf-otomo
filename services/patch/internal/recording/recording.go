// Package recording is Patch's store for recorded content: the blobs a game server
// produces while a match is running (replays, demos, log bundles) and the index that
// answers "which recordings was this player in".
//
// It is deliberately a second, separate store from the release path. A release blob is
// written by Config, named in a manifest and mounted read-only here; it is immutable
// because its content is its name, and it is public because every client downloads it. A
// recording arrives after the fact, is never part of a manifest, is addressed by an id
// the producer chose (a match id, not a digest) and is private to the players who were in
// it. Sharing one volume or one database between the two would mean giving the release
// path write access it must never have.
//
// The package holds no HTTP. internal/api has the handlers; Blobs is the content store on
// disk and Repo is the index in Postgres, and splitting them is what lets the handlers be
// exercised without a database.
package recording

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// Limits on one recording's metadata. They are boundaries rather than tuning: every value
// here can end up in a log line, a JSON response or a database row, and an unbounded one
// would let a producer choose how much of the platform's memory and disk a single request
// can cost.
const (
	// MaxPlayers is the most players one recording may name. It is the same order as the
	// largest party the Allocator will place, with room to spare for a spectator or a
	// server-side extra; a recording with more is a producer bug, not a match.
	MaxPlayers = 64
	// MaxMetaBytes bounds the opaque meta object.
	MaxMetaBytes = 64 << 10
	// MaxTags is the most tags one recording may carry. A tag is an index key, not a
	// payload: a producer that wants a recording found under more subjects than this is
	// describing something the platform does not model, and the array is stored on every
	// row it appears in.
	MaxTags = 16
)

// idPattern is the alphabet a recording id and a player id may use: a letter or digit
// first, then letters, digits and "_.:-", at most 128 characters. It is deliberately
// narrow. Both values arrive from a caller and both are used as a URL path segment, a
// database primary key and a log field, so the cheapest way to keep every one of those
// safe is to accept one spelling and refuse everything else rather than to escape at each
// use. A uuid, a match id and a "battle:1234" style id all fit.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// kindPattern is the alphabet for the kind/format string: lowercase, dotted or dashed,
// so that "replay", "replay.v2" and "demo-2024" are all one family and no producer can
// smuggle a path separator or a space into what reads like a mime type.
var kindPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)

// tagPattern is the alphabet for a tag: the recording id alphabet, but capped at 64
// characters rather than 128 and with no leading underscore or colon.
//
// A tag is opaque — the platform stores it, indexes it and never interprets it, so
// "replay", "season:3" and "player-1" are all equally valid and none of them means
// anything to Patch. The pattern is a budget rather than a vocabulary: bounded length and
// one conservative alphabet keep a tag usable as a log field and a URL query value, and
// they are the only rules a producer has to satisfy. There is deliberately no closed list
// of permitted tags: which subjects exist is the instance's business.
var tagPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)

// shaPattern is the only shape a digest may take: what hex.EncodeToString(sha256) yields.
var shaPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// The sentinel errors the handlers translate into COM-5 codes. They are values rather
// than strings so a caller can test for them with errors.Is after the store has wrapped
// them with the id or the size that made them fail.
var (
	// ErrInvalidID: the recording id is not idPattern.
	ErrInvalidID = errors.New("recording id must be 1-128 characters of letters, digits, '_.:-', starting with a letter or digit")
	// ErrInvalidKind: the kind is not kindPattern.
	ErrInvalidKind = errors.New("kind must be 1-64 characters of lowercase letters, digits, '_', '.' or '-', starting with a letter or digit")
	// ErrInvalidSHA: the digest is not 64 lowercase hex characters.
	ErrInvalidSHA = errors.New("sha256 must be 64 lowercase hex characters")
	// ErrInvalidMeta: the meta object is not a JSON object, or is larger than MaxMetaBytes.
	ErrInvalidMeta = errors.New("meta must be a JSON object of at most 64 KiB")
	// ErrInvalidPlayers: the player list is empty, too long, or has a repeated or malformed id.
	ErrInvalidPlayers = errors.New("players must be 1-64 distinct ids, each in the recording id alphabet")
	// ErrInvalidTags: the tag list is too long, or has a repeated or malformed tag.
	ErrInvalidTags = errors.New("tags must be at most 16 distinct values of 1-64 characters from [A-Za-z0-9_.:-], starting with a letter or digit")
	// ErrInvalidSize: the declared byte size is not positive.
	ErrInvalidSize = errors.New("size must be a positive byte count")
	// ErrNotFound: no recording with that id exists, or the caller is not in it. The two
	// are one error on purpose: a player must not be able to tell a recording they are not
	// in from one that does not exist.
	ErrNotFound = errors.New("no such recording")
	// ErrConflict: the id exists and holds different content or metadata. A recording is
	// never overwritten: a producer that reuses an id gets this and has to choose a new one.
	ErrConflict = errors.New("recording id is already taken by different content")
)

// Recording is one stored recording: the metadata a producer supplied plus what the
// platform added. It is both the wire shape and the database row.
//
// Meta is stored verbatim. The platform never interprets it — it is the game's own
// payload (teams, map, score, engine version) and the only rule is that it is a JSON
// object, because that is what makes an idempotent re-upload comparable.
//
// Tags are the open index: opaque strings the producer chooses, stored as an array and
// indexed with GIN so "every recording tagged X, newest first" is a lookup rather than a
// scan. The platform does not interpret them either, which is what lets an instance model
// whatever subjects its replay screen is keyed by without a platform change.
type Recording struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	Size      int64           `json:"size"`
	SHA256    string          `json:"sha256"`
	Meta      json.RawMessage `json:"meta"`
	Players   []string        `json:"players"`
	Tags      []string        `json:"tags"`
	CreatedAt time.Time       `json:"created_at"`

	// Origin is how the recording arrived: OriginServer (the internal route, the default and
	// what every older row is) or OriginPlayer (the host's upload). Uploader is the player who
	// stored it, set only for a player upload. Both are set by the platform, never read from a
	// request field.
	Origin   string `json:"origin"`
	Uploader string `json:"uploader,omitempty"`
	// ReleaseID is the release the uploading client ran, 0 when not recorded. It is the
	// client's claim and is never used to authorise anything.
	ReleaseID int64 `json:"release_id,omitempty"`
	// Visibility is VisibilityParticipants (default), VisibilityPending or VisibilityPublic.
	Visibility string `json:"visibility"`
	// Hidden and Pinned are staff switches. They are not part of the player-facing shape.
	Hidden bool `json:"-"`
	Pinned bool `json:"-"`
}

// ValidateID reports whether id may name a recording or a player.
func ValidateID(id string) bool {
	return idPattern.MatchString(id)
}

// ValidateTag reports whether tag is a usable tag: 1-64 characters of the tag alphabet,
// starting with a letter or digit. Nothing about the value is interpreted beyond that.
func ValidateTag(tag string) bool {
	return tagPattern.MatchString(tag)
}

// ValidateKind reports whether kind is a usable format string.
func ValidateKind(kind string) bool {
	return kindPattern.MatchString(kind)
}

// ValidateSHA reports whether sha is a lowercase hex SHA-256 digest.
func ValidateSHA(sha string) bool {
	return shaPattern.MatchString(sha)
}

// ValidateMeta checks that meta is a JSON object within the size limit. An empty value
// means "no metadata" and is accepted; the caller stores {} for it.
//
// Only the outer shape is checked. The contents belong to the game, and interpreting them
// here would make every new field in a replay's metadata a platform change.
func ValidateMeta(meta json.RawMessage) error {
	if len(meta) == 0 {
		return nil
	}
	if len(meta) > MaxMetaBytes {
		return fmt.Errorf("%w: %d bytes", ErrInvalidMeta, len(meta))
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(meta, &obj); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidMeta, err)
	}
	return nil
}

// ValidatePlayers checks that players is a non-empty, bounded list of distinct ids.
//
// Distinctness is enforced here as well as by the recording_player primary key, because
// the duplicate would otherwise be silently dropped by the insert and a producer would
// have no way to learn that its list was wrong.
func ValidatePlayers(players []string) error {
	if len(players) == 0 || len(players) > MaxPlayers {
		return fmt.Errorf("%w: %d players", ErrInvalidPlayers, len(players))
	}
	seen := make(map[string]struct{}, len(players))
	for _, p := range players {
		if !ValidateID(p) {
			return fmt.Errorf("%w: %q", ErrInvalidPlayers, p)
		}
		if _, dup := seen[p]; dup {
			return fmt.Errorf("%w: %q appears twice", ErrInvalidPlayers, p)
		}
		seen[p] = struct{}{}
	}
	return nil
}

// ValidateTags checks that tags is a bounded list of distinct, well-formed tags. An empty
// list is valid: a recording the producer wants found only by id and by the players in it
// needs no tags.
//
// Distinctness is enforced here as well as by the store's union, for the same reason
// ValidatePlayers enforces it: a duplicate would be silently collapsed, and a producer
// would have no way to learn that its list was wrong.
func ValidateTags(tags []string) error {
	if len(tags) > MaxTags {
		return fmt.Errorf("%w: %d tags", ErrInvalidTags, len(tags))
	}
	seen := make(map[string]struct{}, len(tags))
	for _, t := range tags {
		if !ValidateTag(t) {
			return fmt.Errorf("%w: %q", ErrInvalidTags, t)
		}
		if _, dup := seen[t]; dup {
			return fmt.Errorf("%w: %q appears twice", ErrInvalidTags, t)
		}
		seen[t] = struct{}{}
	}
	return nil
}

// Validate checks everything a new recording must satisfy except its bytes, which are
// checked against the digest and the size while they stream in. It is the one function a
// handler calls, so validation cannot be applied to some fields and forgotten for others.
func (r Recording) Validate() error {
	switch {
	case !ValidateID(r.ID):
		return ErrInvalidID
	case !ValidateKind(r.Kind):
		return ErrInvalidKind
	case !ValidateSHA(r.SHA256):
		return ErrInvalidSHA
	case r.Size <= 0:
		return ErrInvalidSize
	}
	if err := ValidateMeta(r.Meta); err != nil {
		return err
	}
	if err := ValidateTags(r.Tags); err != nil {
		return err
	}
	return ValidatePlayers(r.Players)
}
