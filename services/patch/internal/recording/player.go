// Validation for what a player's client may say about a recording it uploads.
//
// A game server is a machine with a key the operator generated. A host is a player, so every
// value that comes from its upload is hostile until proven otherwise: the metadata is read by
// curation rules and shown on staff screens, the tags are index keys other players can list
// by, and the bytes are served back to other players. This file is the one place those rules
// live. Patch never interprets the bytes, so the only thing between a malicious replay and a
// player who downloads it is the client's own parser; what Patch can do is bound everything it
// does touch, and say so in docs/guide/replays.md.
package recording

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"unicode/utf8"
)

// Origin values.
const (
	OriginServer = "server"
	OriginPlayer = "player"
)

// Visibility values. participants is the default and today's rule; public_pending is the
// uploader asking for a wider audience, which changes nothing for players; public is set only
// by staff approval.
const (
	VisibilityParticipants = "participants"
	VisibilityPending      = "public_pending"
	VisibilityPublic       = "public"
)

// Limits on a player upload's own fields. They are deliberately far below the server route's.
const (
	// PlayerMaxMetaBytes bounds the serialised meta object of a player upload.
	PlayerMaxMetaBytes = 4 << 10
	// PlayerMaxMetaDepth bounds object nesting. The top-level object is depth 1.
	PlayerMaxMetaDepth = 3
	// PlayerMaxMetaKeys bounds the number of object keys over the whole document.
	PlayerMaxMetaKeys = 48
	// PlayerMaxMetaArray bounds the length of any array, which holds scalars only.
	PlayerMaxMetaArray = 16
	// PlayerMaxMetaString bounds one string value, in bytes.
	PlayerMaxMetaString = 200
	// PlayerMaxTags bounds the tags a player may send.
	PlayerMaxTags = 6
	// PlayerTagPrefix namespaces a player's tags. A tag a staff member or a game server
	// assigns never starts with it, so a rule that selects "featured" cannot be satisfied by a
	// player typing "featured".
	PlayerTagPrefix = "u:"
	// MaxReportNote bounds a report's free text.
	MaxReportNote = 280
)

// metaKeyPattern is the alphabet of a player-supplied meta key.
var metaKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// ErrInvalidPlayerMeta: the player's meta breaks one of the bounds above.
var ErrInvalidPlayerMeta = errors.New("meta must be a JSON object of at most 4 KiB, 3 levels deep, 48 keys in all, with scalar or short-array values")

// ErrInvalidVisibility: not one of the three values a player may ask for.
var ErrInvalidVisibility = errors.New("visibility must be participants or public_pending")

// ErrInvalidReleaseID: release_id is not a positive integer.
var ErrInvalidReleaseID = errors.New("release_id must be a positive integer")

// ErrInvalidReason: not one of the closed report reasons.
var ErrInvalidReason = errors.New("reason must be one of cheating, abuse, inappropriate, spam, other")

// Reasons is the closed set of report reasons.
var Reasons = []string{"cheating", "abuse", "inappropriate", "spam", "other"}

// ValidReason reports whether reason is a report reason.
func ValidReason(reason string) bool {
	for _, r := range Reasons {
		if r == reason {
			return true
		}
	}
	return false
}

// ValidateVisibilityRequest checks the visibility a player may ask for at upload or later.
// A player can never ask for "public": that is staff's decision.
func ValidateVisibilityRequest(v string) error {
	if v == VisibilityParticipants || v == VisibilityPending {
		return nil
	}
	return ErrInvalidVisibility
}

// ParseReleaseID parses a player upload's release_id.
func ParseReleaseID(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0, ErrInvalidReleaseID
	}
	return n, nil
}

// PlayerTag turns a tag the player sent into the stored, namespaced one. The remainder has to
// be a valid tag by itself and the result has to stay inside the tag budget.
func PlayerTag(raw string) (string, error) {
	tag := PlayerTagPrefix + raw
	if !ValidateTag(raw) || !ValidateTag(tag) {
		return "", fmt.Errorf("%w: %q", ErrInvalidTags, raw)
	}
	return tag, nil
}

// ValidatePlayerMeta checks a player upload's meta strictly and returns it compacted.
//
// The document is walked token by token rather than decoded into a map, so a deeply nested
// or enormous one is refused after reading a few bytes instead of being built first. Objects
// may nest to PlayerMaxMetaDepth; keys are plain identifiers and may not repeat; values are
// strings (valid UTF-8, no control characters, short), finite numbers, booleans, or arrays of
// those. null is refused: it means "absent" to a rule's `exists` and has no use here.
//
// Nothing in meta is trusted. It is host-claimed: a rule may sort a list by it and a staff
// screen shows it, but it must never decide a reward.
func ValidatePlayerMeta(raw []byte) (json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(`{}`), nil
	}
	if len(raw) > PlayerMaxMetaBytes {
		return nil, fmt.Errorf("%w: %d bytes", ErrInvalidPlayerMeta, len(raw))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	keys := 0
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, fmt.Errorf("%w: not an object", ErrInvalidPlayerMeta)
	}
	if err := walkObject(dec, 1, &keys); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: trailing data", ErrInvalidPlayerMeta)
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidPlayerMeta, err)
	}
	return json.RawMessage(buf.Bytes()), nil
}

// walkObject reads the members of an object whose '{' was just consumed.
func walkObject(dec *json.Decoder, depth int, keys *int) error {
	if depth > PlayerMaxMetaDepth {
		return fmt.Errorf("%w: nested deeper than %d", ErrInvalidPlayerMeta, PlayerMaxMetaDepth)
	}
	seen := map[string]bool{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidPlayerMeta, err)
		}
		key, ok := kt.(string)
		if !ok || !metaKeyPattern.MatchString(key) {
			return fmt.Errorf("%w: bad key", ErrInvalidPlayerMeta)
		}
		if seen[key] {
			return fmt.Errorf("%w: key %q repeats", ErrInvalidPlayerMeta, key)
		}
		seen[key] = true
		*keys++
		if *keys > PlayerMaxMetaKeys {
			return fmt.Errorf("%w: more than %d keys", ErrInvalidPlayerMeta, PlayerMaxMetaKeys)
		}
		if err := walkValue(dec, depth, keys, true); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil { // the closing '}'
		return fmt.Errorf("%w: %v", ErrInvalidPlayerMeta, err)
	}
	return nil
}

// walkValue reads one value. allowContainer is false inside an array, which holds scalars.
func walkValue(dec *json.Decoder, depth int, keys *int, allowContainer bool) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPlayerMeta, err)
	}
	switch v := tok.(type) {
	case json.Delim:
		if !allowContainer {
			return fmt.Errorf("%w: arrays hold scalars only", ErrInvalidPlayerMeta)
		}
		if v == '{' {
			return walkObject(dec, depth+1, keys)
		}
		n := 0
		for dec.More() {
			n++
			if n > PlayerMaxMetaArray {
				return fmt.Errorf("%w: array longer than %d", ErrInvalidPlayerMeta, PlayerMaxMetaArray)
			}
			if err := walkValue(dec, depth, keys, false); err != nil {
				return err
			}
		}
		if _, err := dec.Token(); err != nil { // the closing ']'
			return fmt.Errorf("%w: %v", ErrInvalidPlayerMeta, err)
		}
		return nil
	case string:
		if len(v) > PlayerMaxMetaString || !utf8.ValidString(v) {
			return fmt.Errorf("%w: a string is too long or not UTF-8", ErrInvalidPlayerMeta)
		}
		for _, r := range v {
			if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
				return fmt.Errorf("%w: a string has a control character", ErrInvalidPlayerMeta)
			}
		}
		return nil
	case json.Number:
		f, err := v.Float64()
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || math.Abs(f) > 1e15 {
			return fmt.Errorf("%w: a number is out of range", ErrInvalidPlayerMeta)
		}
		return nil
	case bool:
		return nil
	default: // nil: JSON null
		return fmt.Errorf("%w: null is not allowed", ErrInvalidPlayerMeta)
	}
}
