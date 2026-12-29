// Package attrs is the state an instance hangs on a possession, and the declaration that says
// what that state may contain.
//
// The economy records possession: one inventory_item row per player and item, with a quantity.
// What it did not record was the state a game hangs on the *thing* rather than on the player — a
// level an item has been raised to, how worn it is, when it is next available. That state lived
// in the game adapter's save document, where nothing in the ledger could see it, a save that
// failed to write lost it, and "how did this item become level 7" had no answer that did not start
// with the game's own logs.
//
// attrs is where it lives now: a jsonb column on the possession row, read by the player route
// beside the quantity and written by the game server through an internal route, in the same
// transaction as the item and money it costs to change.
//
// # The declaration
//
// Which attributes exist is the instance's decision, published in economy.rules as `item_attrs`
// (the way ext.session.player declares a player's fields). See Declare and Schema:
//
//	"item_attrs": {
//	  "level":          {"type": "integer",   "min": 0, "max": 50},
//	  "durability":     {"type": "integer",   "min": 0, "max": 100},
//	  "cooldown_until": {"type": "timestamp"}
//	}
//
// Names are [a-z][a-z0-9_]{0,31}, at most 16 of them, and the type is integer or timestamp. The
// set is closed: a write naming anything else is refused with the field named, because a typo that
// is stored is a bug nobody sees until a reader looks for the key it thought it wrote.
//
// When the document has no `item_attrs`, the declared set is Default — level, counter and
// available_at — which is what this service accepted before the set was a declaration.
//
// # Reads and removed fields
//
// A read returns whatever the possession holds. Removing a field from the declaration does not
// erase it from rows that already carry it: it is still returned as stored, and it can no longer
// be written or advanced. Decoding never fails on a key it does not know, so an older build still
// reads a row a newer one wrote.
//
// # What this package does not decide
//
// Whether an item may level, what a level costs and what a ceiling on it is are rules' business
// (design/34 §2). This package decides only the shape a possession's state has. It does not
// enforce a timestamp either: one a game sets is one the game — or a worker that does not exist
// yet — acts on. Entitlements have their own available_at column and do not read these.
package attrs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// MaxValue bounds an integer attribute. It is a sanity bound, not a game rule: a value this large
// is a bug in the caller rather than a grind.
const MaxValue = 1_000_000_000

var (
	// ErrInvalid is returned for a patch or an advance that does not satisfy the schema. The
	// message names the field; the API maps it to 400.
	ErrInvalid = errors.New("invalid attrs")
	// ErrAboveMax is returned when an advance would take a value past the ceiling its caller set
	// or the field's declared max. The transaction rolls back, so nothing of the call is written.
	ErrAboveMax = errors.New("attrs above max")
	// ErrUnknown is returned for a field the instance has not declared. It is also an ErrInvalid,
	// so a caller that only distinguishes "the schema refused this" still matches; the API maps it
	// to 422 attr_unknown.
	ErrUnknown error = unknownError{}
)

// unknownError is ErrUnknown's type, so errors.Is(err, ErrInvalid) holds for it too.
type unknownError struct{}

func (unknownError) Error() string        { return "attr not declared" }
func (unknownError) Is(target error) bool { return target == ErrInvalid }

func undeclared(s *Schema, kind, name string) error {
	if s == nil {
		s = defaultSchema
	}
	return fmt.Errorf("%w: %s %q is not an item attribute this instance declares (%s)", ErrUnknown, kind, name, s.listNames())
}

// Attrs is the state of one possession: the stored value of each attribute it holds, as JSON
// (a number for an integer, an RFC 3339 string for a timestamp). The zero value is "nothing set",
// which is what every row that predates the column reads as.
type Attrs map[string]json.RawMessage

// MarshalJSON renders nil as an object, so a reader never has to check for null.
func (a Attrs) MarshalJSON() ([]byte, error) {
	if a == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(map[string]json.RawMessage(a))
}

// IsZero reports whether nothing has been recorded. It is what makes an empty object and a NULL
// column the same state.
func (a Attrs) IsZero() bool { return len(a) == 0 }

// Int returns an integer attribute, and 0 when it is not set or not an integer.
func (a Attrs) Int(name string) int64 {
	var v int64
	if raw, ok := a[name]; ok {
		_ = json.Unmarshal(raw, &v)
	}
	return v
}

// Time returns a timestamp attribute, and false when it is not set or not a timestamp.
func (a Attrs) Time(name string) (time.Time, bool) {
	raw, ok := a[name]
	if !ok {
		return time.Time{}, false
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func (a Attrs) clone() Attrs {
	out := make(Attrs, len(a)+1)
	for k, v := range a {
		out[k] = v
	}
	return out
}

// Stored renders the value for the jsonb column: "{}" when nothing is set, so an untouched
// possession does not carry a row full of zeroes that read as decisions.
func (a Attrs) Stored() string {
	if a.IsZero() {
		return "{}"
	}
	raw, err := json.Marshal(map[string]json.RawMessage(a))
	if err != nil {
		// Every value is itself valid JSON; "nothing set" is the only safe answer if that ever
		// stops being true.
		return "{}"
	}
	return string(raw)
}

// Decode reads a stored jsonb value. NULL, the empty string and "{}" all mean "nothing set", and
// decoding is tolerant of any key so a row written by a newer build, or under a declaration that
// has since changed, still reads: a read must never fail a player's inventory because of a field
// it does not know.
func Decode(raw []byte) (Attrs, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return Attrs{}, nil
	}
	var out Attrs
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, fmt.Errorf("%w: stored value: %v", ErrInvalid, err)
	}
	if out == nil {
		out = Attrs{}
	}
	return out, nil
}

// Patch is a partial update: the keys it names change, the ones it does not are left alone. A
// timestamp key may be null, which clears it ("usable now, no lock left"). A patch of no keys is
// refused rather than treated as a no-op, because a caller that sent one meant to change
// something and should be told it did not.
//
// A patch is decoded without a schema, because the body decoder cannot know the instance's
// declaration; Validate is where it meets it.
type Patch map[string]json.RawMessage

// P builds a patch from name, value pairs, for callers and tests that hold typed values. An int,
// int64 or time.Time becomes the matching stored form and nil is a clear.
func P(pairs ...any) Patch {
	if len(pairs)%2 != 0 {
		panic("attrs.P: odd number of arguments")
	}
	p := Patch{}
	for i := 0; i < len(pairs); i += 2 {
		name := pairs[i].(string)
		var raw []byte
		switch v := pairs[i+1].(type) {
		case nil:
			raw = []byte("null")
		case int:
			raw, _ = json.Marshal(int64(v))
		case int64:
			raw, _ = json.Marshal(v)
		case time.Time:
			raw, _ = json.Marshal(v.UTC().Truncate(time.Second).Format(time.RFC3339))
		default:
			panic(fmt.Sprintf("attrs.P: unsupported value %T", v))
		}
		p[name] = raw
	}
	return p
}

// Empty reports whether the patch names nothing.
func (p Patch) Empty() bool { return len(p) == 0 }

// parsed is one patch value after type-checking: an integer, a timestamp, or a clear.
type parsed struct {
	raw   json.RawMessage // the normalised stored form; nil for a clear
	clear bool
}

func (p Patch) names() []string {
	out := make([]string, 0, len(p))
	for n := range p {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// check type-checks one value against its declared field.
func check(f Field, raw json.RawMessage) (parsed, error) {
	switch f.Type {
	case TypeInteger:
		var v int64
		// encoding/json reads null into an int64 as "no change", which would store a 0 the
		// caller never sent.
		if string(bytes.TrimSpace(raw)) == "null" || json.Unmarshal(raw, &v) != nil {
			return parsed{}, fmt.Errorf("%w: %s must be an integer", ErrInvalid, f.Name)
		}
		if v < f.Lo() || v > f.Hi() {
			return parsed{}, fmt.Errorf("%w: %s must be %d-%d", ErrInvalid, f.Name, f.Lo(), f.Hi())
		}
		out, _ := json.Marshal(v)
		return parsed{raw: out}, nil
	case TypeTimestamp:
		if string(bytes.TrimSpace(raw)) == "null" {
			return parsed{clear: true}, nil
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return parsed{}, fmt.Errorf("%w: %s must be an RFC 3339 string or null", ErrInvalid, f.Name)
		}
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return parsed{}, fmt.Errorf("%w: %s %q is not RFC 3339", ErrInvalid, f.Name, s)
		}
		if err := checkTime(f.Name, t); err != nil {
			return parsed{}, err
		}
		out, _ := json.Marshal(t.UTC().Truncate(time.Second).Format(time.RFC3339))
		return parsed{raw: out}, nil
	}
	return parsed{}, fmt.Errorf("%w: %s has no usable type", ErrInvalid, f.Name)
}

// Validate checks a patch against the instance's declaration without applying it, so a route can
// refuse a bad value before a transaction is opened. A field the declaration does not name is
// ErrUnknown; everything else is ErrInvalid.
func (p Patch) Validate(s *Schema) error {
	if p.Empty() {
		return fmt.Errorf("%w: a patch must name at least one declared field", ErrInvalid)
	}
	for _, name := range p.names() {
		f, ok := s.Field(name)
		if !ok {
			return undeclared(s, "attrs field", name)
		}
		if _, err := check(f, p[name]); err != nil {
			return err
		}
	}
	return nil
}

// Apply returns the state the patch produces. It does not check its own validity: Validate is the
// caller's step, and doing both here would hide which one refused. Keys the patch does not name —
// including ones the declaration no longer lists — are carried over untouched.
func (p Patch) Apply(s *Schema, a Attrs) Attrs {
	out := a.clone()
	for name, raw := range p {
		f, ok := s.Field(name)
		if !ok {
			continue
		}
		v, err := check(f, raw)
		if err != nil {
			continue
		}
		if v.clear {
			delete(out, name)
			continue
		}
		out[name] = v.raw
	}
	return out
}

// checkTime bounds a timestamp to something a game could mean. A zero time is "unset" and belongs
// in a null; a year before the epoch or after 3000 is a unit mistake (milliseconds, nanoseconds, a
// literal zero) that would otherwise store a lock no player could ever outwait.
func checkTime(name string, t time.Time) error {
	if t.IsZero() {
		return fmt.Errorf("%w: %s is zero; send null to clear it", ErrInvalid, name)
	}
	if y := t.UTC().Year(); y < 1970 || y > 3000 {
		return fmt.Errorf("%w: %s %s is outside 1970-3000", ErrInvalid, name, t.UTC().Format(time.RFC3339))
	}
	return nil
}

// Advance moves one integer attribute by a positive amount, optionally refusing to pass a ceiling.
// It is the upgrade's shape: "one more level, no higher than 10", answered atomically.
type Advance struct {
	// Field names a declared integer attribute. Anything else is refused, so a typo cannot
	// silently move another one.
	Field string `json:"field"`
	// By is how much to add. Always positive: a caller that wants to lower a value sets it.
	By int64 `json:"by"`
	// Max, when positive, is a ceiling on the value after the advance — an item's max level, a
	// counter's stop. 0 means no ceiling beyond the field's own declared max.
	Max int64 `json:"max,omitempty"`
}

// Validate checks an advance against the declaration.
func (a Advance) Validate(s *Schema) error {
	if a.Field == "" {
		return fmt.Errorf("%w: advance.field is required (%s)", ErrInvalid, listOf(s))
	}
	f, ok := s.Field(a.Field)
	if !ok {
		return undeclared(s, "advance.field", a.Field)
	}
	if f.Type != TypeInteger {
		return fmt.Errorf("%w: advance.field %q is a %s; only integer fields advance", ErrInvalid, a.Field, f.Type)
	}
	if a.By <= 0 {
		return fmt.Errorf("%w: advance.by must be positive", ErrInvalid)
	}
	if a.By > MaxValue {
		return fmt.Errorf("%w: advance.by must not exceed %d", ErrInvalid, int64(MaxValue))
	}
	if a.Max < 0 || a.Max > MaxValue {
		return fmt.Errorf("%w: advance.max must be 0-%d", ErrInvalid, int64(MaxValue))
	}
	return nil
}

func listOf(s *Schema) string {
	if s == nil {
		s = defaultSchema
	}
	return s.listNames()
}

// Apply returns the advanced state and the value it now holds. The ceiling is the lower of Max and
// the field's declared max. It refuses to pass it, rather than wrapping or clamping: an advance
// that cannot be honoured is a refusal the caller can act on, and it leaves the state unchanged.
func (a Advance) Apply(s *Schema, at Attrs) (Attrs, int64, error) {
	f, ok := s.Field(a.Field)
	if !ok {
		return at, 0, undeclared(s, "advance.field", a.Field)
	}
	if f.Type != TypeInteger {
		return at, 0, fmt.Errorf("%w: advance.field %q is a %s; only integer fields advance", ErrInvalid, a.Field, f.Type)
	}
	cur := at.Int(a.Field)
	if hi := f.Hi(); a.By > hi-cur {
		return at, cur, fmt.Errorf("%w: %s %d + %d is past the field's maximum %d", ErrAboveMax, a.Field, cur, a.By, hi)
	}
	next := cur + a.By
	if a.Max > 0 && next > a.Max {
		return at, cur, fmt.Errorf("%w: %s is %d and one more would pass %d", ErrAboveMax, a.Field, cur, a.Max)
	}
	if next < f.Lo() {
		return at, cur, fmt.Errorf("%w: %s %d + %d is below the field's minimum %d", ErrInvalid, a.Field, cur, a.By, f.Lo())
	}
	out := at.clone()
	out[a.Field], _ = json.Marshal(next)
	return out, next, nil
}
