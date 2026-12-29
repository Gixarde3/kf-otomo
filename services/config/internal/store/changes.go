package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/otomo-live/otomo/services/config/internal/schema"
)

// The change-set merge engine: design/18-concurrent-editing.md §2.1, pure Go.
//
// A save is a change set, not a document: the revision it was based on plus a list of
// operations, each addressing one JSON element and carrying the value the editor saw
// there (`was`) and the value the editor wants (`value`). Applying it is element-wise:
//
//   - a change to an object property, or to a value inside an array element, merges
//     cell by cell. If the element still holds `was`, the change applies and whatever
//     a colleague changed elsewhere in the document is kept;
//   - adding or deleting array elements is expressed as ONE whole-array `set`, because
//     the length changed and a single position can no longer be addressed. Any other
//     change to that array since the base is then a conflict.
//
// Two rules decide whether a change holds, for every element:
//
//  1. the current value at the path deep-equals `was`, and
//  2. no whole-array change touched an array on the path since the base.
//
// Both are checked against the CURRENT document — the one a colleague may already have
// saved on top of the base — never against the base itself, which is what lets disjoint
// edits merge.
//
// This file has no database in it on purpose. Which arrays moved since a given base
// comes from the save log (save.go), passed in as ArrayMoves, so the rule itself is
// testable without a Postgres.

// OpVerb is one of the three operations a change set can carry.
type OpVerb string

const (
	// OpSet replaces the value at a path. `was` is what the editor loaded there; it
	// may be absent, which means the editor loaded nothing (a property appearing).
	OpSet OpVerb = "set"
	// OpAdd creates an object property that does not exist yet.
	OpAdd OpVerb = "add"
	// OpRemove deletes an object property whose value is still `was`.
	OpRemove OpVerb = "remove"
)

// Segment is one step of a path: an object key, or a position in an array.
type Segment struct {
	Key   string
	Index int
	// IsIndex tells the two apart. A key is always a string, so the flag is needed
	// rather than inferring from an empty Key.
	IsIndex bool
}

// Key returns the path step for an object property.
func Key(k string) Segment { return Segment{Key: k} }

// Pos returns the path step for an array position.
func Pos(i int) Segment { return Segment{Index: i, IsIndex: true} }

// Value is a JSON value that distinguishes absent from null. A property that is not
// there and one that is explicitly `null` are different states — the editor keeps them
// apart, and rule 1 has to as well, because "the editor loaded nothing here" and "the
// editor loaded null here" resolve differently.
type Value struct {
	Present bool
	// JSON is the decoded value. It is only meaningful when Present is true; a
	// present null is JSON == nil.
	JSON any
}

// Nothing is the absent Value.
func Nothing() Value { return Value{} }

// Some wraps a present JSON value.
func Some(v any) Value { return Value{Present: true, JSON: v} }

// Change is one operation in a change set.
type Change struct {
	Op OpVerb
	// Path is the element, as decoded segments. The empty path is the document root.
	Path []Segment
	// Was is what the editor saw at Path when it loaded the document.
	Was Value
	// Value is what the editor wants Path to hold. Absent for a remove.
	Value Value
}

// IsWholeArray reports whether the change replaces an array as a whole: a `set` of an
// array over an array of a different length. Adding or removing rows is expressible
// only this way (§2.1), and it is what rule 2 warns later element edits about.
func (c Change) IsWholeArray() bool {
	if c.Op != OpSet || !c.Was.Present || !c.Value.Present {
		return false
	}
	was, ok := c.Was.JSON.([]any)
	if !ok {
		return false
	}
	now, ok := c.Value.JSON.([]any)
	if !ok {
		return false
	}
	return len(was) != len(now)
}

// Pointer renders the path as an RFC 6901 JSON Pointer, the form the save log stores and
// the audit feed shows. The empty path is the empty string.
func (c Change) Pointer() string { return Pointer(c.Path) }

// changeWire is the wire shape of one Change. Was and Value are raw so an absent key is
// distinguishable from an explicit null.
type changeWire struct {
	Op    string            `json:"op"`
	Path  []json.RawMessage `json:"path"`
	Was   json.RawMessage   `json:"was"`
	Value json.RawMessage   `json:"value"`
}

// UnmarshalJSON decodes one change, rejecting unknown members and anything §2.1 does not
// allow, so a malformed change fails the whole request with a 400 rather than
// half-applying.
func (c *Change) UnmarshalJSON(raw []byte) error {
	var wire changeWire
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return fmt.Errorf("change: %w", err)
	}

	switch OpVerb(wire.Op) {
	case OpSet, OpAdd, OpRemove:
		c.Op = OpVerb(wire.Op)
	case "":
		return fmt.Errorf("change: op is required")
	default:
		return fmt.Errorf("change: unknown op %q", wire.Op)
	}

	path, err := decodePath(wire.Path)
	if err != nil {
		return err
	}
	c.Path = path

	if wire.Was != nil {
		var v any
		if err := decodeValue(wire.Was, &v); err != nil {
			return fmt.Errorf("change: was: %w", err)
		}
		c.Was = Some(v)
	}
	if wire.Value != nil {
		var v any
		if err := decodeValue(wire.Value, &v); err != nil {
			return fmt.Errorf("change: value: %w", err)
		}
		c.Value = Some(v)
	}

	switch c.Op {
	case OpSet:
		if !c.Value.Present {
			return fmt.Errorf("change: set needs a value")
		}
	case OpAdd:
		if !c.Value.Present {
			return fmt.Errorf("change: add needs a value")
		}
		if c.Was.Present {
			// An add says "there was nothing here". Carrying a `was` would make
			// it a set wearing the wrong name, and the two have different
			// conflict rules.
			return fmt.Errorf("change: add must not carry was")
		}
	case OpRemove:
		if !c.Was.Present {
			return fmt.Errorf("change: remove needs was")
		}
		if c.Value.Present {
			return fmt.Errorf("change: remove must not carry a value")
		}
		if len(c.Path) == 0 {
			return fmt.Errorf("change: cannot remove the document root")
		}
		if last := c.Path[len(c.Path)-1]; last.IsIndex {
			// Removing a row moves every row after it, so it is a whole-array
			// set (§2.1, E3).
			return fmt.Errorf("change: removing an array element is a whole-array set")
		}
	}
	return nil
}

// MarshalJSON reverses UnmarshalJSON, which the merge editor's resend path relies on.
// An absent `was` or `value` is omitted rather than written as null: the two mean
// different things to the rule above.
func (c Change) MarshalJSON() ([]byte, error) {
	segs := make([]any, 0, len(c.Path))
	for _, s := range c.Path {
		if s.IsIndex {
			segs = append(segs, s.Index)
		} else {
			segs = append(segs, s.Key)
		}
	}
	// An absent `was` or `value` is omitted rather than written as null: the
	// difference is the rule's, so the wire has to keep it.
	switch {
	case c.Was.Present && c.Value.Present:
		return json.Marshal(struct {
			Op    OpVerb `json:"op"`
			Path  []any  `json:"path"`
			Was   any    `json:"was"`
			Value any    `json:"value"`
		}{c.Op, segs, c.Was.JSON, c.Value.JSON})
	case c.Was.Present:
		return json.Marshal(struct {
			Op   OpVerb `json:"op"`
			Path []any  `json:"path"`
			Was  any    `json:"was"`
		}{c.Op, segs, c.Was.JSON})
	default:
		return json.Marshal(struct {
			Op    OpVerb `json:"op"`
			Path  []any  `json:"path"`
			Value any    `json:"value"`
		}{c.Op, segs, c.Value.JSON})
	}
}

// decodePath turns the wire's segment list — strings for object keys, integers for
// array positions — into segments. Anything else is a malformed path.
func decodePath(raw []json.RawMessage) ([]Segment, error) {
	if raw == nil {
		return nil, fmt.Errorf("change: path is required")
	}
	segs := make([]Segment, 0, len(raw))
	for _, item := range raw {
		var v any
		if err := decodeValue(item, &v); err != nil {
			return nil, fmt.Errorf("change: path segment: %w", err)
		}
		switch tv := v.(type) {
		case string:
			segs = append(segs, Key(tv))
		case json.Number:
			n, err := strconv.Atoi(tv.String())
			if err != nil || n < 0 {
				return nil, fmt.Errorf("change: path segment %q is not an array position", tv.String())
			}
			segs = append(segs, Pos(n))
		default:
			return nil, fmt.Errorf("change: path segment must be a string or an array position")
		}
	}
	return segs, nil
}

// decodeValue parses a JSON value, keeping numbers as json.Number so 1 and 1.0 compare
// equal (jsonEqual) without losing the source text of a large integer.
func decodeValue(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}

// ChangeSet is one save. Exactly one of BaseRevision (a draft) and BaseSchemaVersion (a
// schema) is set; UnmarshalJSON rejects a body that carries both, and the API layer
// rejects a draft save that carries only the schema one.
type ChangeSet struct {
	BaseRevision      int
	BaseSchemaVersion int
	Changes           []Change
}

// UnmarshalJSON decodes a change set from either save body: §2.1's `base_revision` for a
// draft, §2.6's `base_schema_version` for a schema.
func (cs *ChangeSet) UnmarshalJSON(raw []byte) error {
	var wire struct {
		BaseRevision      *int     `json:"base_revision"`
		BaseSchemaVersion *int     `json:"base_schema_version"`
		Changes           []Change `json:"changes"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return fmt.Errorf("change set: %w", err)
	}
	if wire.BaseRevision != nil && wire.BaseSchemaVersion != nil {
		return fmt.Errorf("change set: send base_revision or base_schema_version, not both")
	}
	if wire.BaseRevision != nil {
		cs.BaseRevision = *wire.BaseRevision
	}
	if wire.BaseSchemaVersion != nil {
		cs.BaseSchemaVersion = *wire.BaseSchemaVersion
	}
	if wire.Changes == nil {
		return fmt.Errorf("change set: changes is required")
	}
	cs.Changes = wire.Changes
	return nil
}

// MarshalJSON reverses UnmarshalJSON; a resolved change set is resent as JSON.
func (cs ChangeSet) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		BaseRevision      int      `json:"base_revision,omitempty"`
		BaseSchemaVersion int      `json:"base_schema_version,omitempty"`
		Changes           []Change `json:"changes"`
	}{cs.BaseRevision, cs.BaseSchemaVersion, cs.Changes})
}

// ArrayMoves is the set of arrays that moved as a whole since a change set's base: the
// union of the `whole` paths in the save log's entries after that base. All means the
// log was truncated, so any array on a path counts as moved — the conservative reading,
// and the one §2.3 asks for past the 500-path cap.
type ArrayMoves struct {
	All   bool
	Paths map[string]struct{}
}

// Has reports whether the array at pointer moved as a whole.
func (m ArrayMoves) Has(pointer string) bool {
	if m.All {
		return true
	}
	_, ok := m.Paths[pointer]
	return ok
}

// Add records a moved array. A whole-array change recorded at the root means the log was
// truncated rather than that the document itself is an array, so it widens to All.
func (m *ArrayMoves) Add(pointer string) {
	if pointer == "" {
		m.All = true
		return
	}
	if m.Paths == nil {
		m.Paths = make(map[string]struct{})
	}
	m.Paths[pointer] = struct{}{}
}

// Conflict is one change that does not hold, with the three values a reader needs to
// resolve it: what the editor saw, what the store now holds, and where that came from.
type Conflict struct {
	// Index is the position of the change in the set, so a client can map a
	// resolution back onto the change it resolves.
	Index int
	Op    OpVerb
	Path  []Segment
	Was   Value
	// Current is the value the store holds at Path now.
	Current Value
	// WholeArray is set when the change replaced an array as a whole (§2.5 renders
	// those side by side as JSON).
	WholeArray bool
	// Reason is a sentence for the merge editor's heading and for a log line.
	Reason string
}

// SaveResult is the outcome of applying a change set: either the merged document, or
// every change that did not hold. Nothing is applied when Conflicts is non-empty (E4).
type SaveResult struct {
	Body      []byte
	Applied   bool
	Conflicts []Conflict
}

// ApplyChangeSet merges cs into current. moved is the set of arrays that moved as a whole
// since cs's base; with an empty set the rules reduce to per-element comparison, which is
// correct when the base IS the current document.
func ApplyChangeSet(current []byte, cs *ChangeSet, moved ArrayMoves) (*SaveResult, error) {
	doc, err := decodeDocument(current)
	if err != nil {
		return nil, fmt.Errorf("decode current document: %w", err)
	}

	working := doc
	conflicts := make([]Conflict, 0)
	for i, c := range cs.Changes {
		next, conflict := applyOne(working, i, c, moved)
		if conflict != nil {
			conflicts = append(conflicts, *conflict)
			continue
		}
		working = next
	}

	if len(conflicts) > 0 {
		// Stable and in path order: the merge editor lists conflicts, and a
		// deterministic order makes an assertion about one of several possible.
		sort.SliceStable(conflicts, func(i, j int) bool {
			return Pointer(conflicts[i].Path) < Pointer(conflicts[j].Path)
		})
		return &SaveResult{Applied: false, Conflicts: conflicts}, nil
	}

	body, err := json.Marshal(working)
	if err != nil {
		return nil, fmt.Errorf("encode merged document: %w", err)
	}
	return &SaveResult{Applied: true, Body: body}, nil
}

// applyOne applies one change to doc, or returns the conflict that stops it. The returned
// document may share structure with doc; the caller's doc is already its own copy, so
// mutating it is safe.
func applyOne(doc any, index int, c Change, moved ArrayMoves) (any, *Conflict) {
	conflict := func(reason string, current Value) *Conflict {
		return &Conflict{
			Index:      index,
			Op:         c.Op,
			Path:       c.Path,
			Was:        c.Was,
			Current:    current,
			WholeArray: c.IsWholeArray(),
			Reason:     reason,
		}
	}

	// Rule 2 first: an array on the path moved as a whole, so this position may name
	// a different element than it did when the editor loaded the document.
	for _, array := range ancestorArrays(c.Path) {
		if moved.Has(array) {
			current, _ := lookupValue(doc, c.Path)
			return doc, conflict(
				"the array "+describePointer(array)+" changed since this editor loaded it",
				Some(current))
		}
	}

	// Rule 1: the element still holds what the editor saw.
	current, present := lookupValue(doc, c.Path)
	if c.Was.Present != present || (present && !jsonEqual(current, c.Was.JSON)) {
		if present {
			return doc, conflict("this element changed since this editor loaded it", Some(current))
		}
		return doc, conflict("this element changed since this editor loaded it", Nothing())
	}

	switch c.Op {
	case OpRemove:
		if !removeKey(doc, c.Path) {
			return doc, conflict("could not remove this property", Some(current))
		}
		return doc, nil

	case OpSet, OpAdd:
		if len(c.Path) == 0 {
			// The whole document: a set at the root is a replace, which rule 1
			// has already checked against the document as loaded.
			return c.Value.JSON, nil
		}
		if !setValue(doc, c.Path, c.Value.JSON) {
			return doc, conflict(
				"this position does not exist; adding or removing rows is one whole-array change",
				Some(current))
		}
		return doc, nil
	}

	return doc, conflict("unknown op", Some(current))
}

// ancestorArrays returns the pointers of every array that contains the element at path:
// the array an index names, and every array further out. A document's root is an object,
// so an empty path has no ancestor array here.
func ancestorArrays(path []Segment) []string {
	var out []string
	for i := 0; i < len(path); i++ {
		if path[i].IsIndex {
			out = append(out, Pointer(path[:i]))
		}
	}
	return out
}

// describePointer names a path in a sentence: the root reads as "the document".
func describePointer(pointer string) string {
	if pointer == "" {
		return "the document"
	}
	return pointer
}

// Pointer renders segments as an RFC 6901 JSON Pointer, escaping ~ and / in keys.
func Pointer(path []Segment) string {
	var b strings.Builder
	for _, seg := range path {
		b.WriteByte('/')
		if seg.IsIndex {
			b.WriteString(strconv.Itoa(seg.Index))
			continue
		}
		b.WriteString(strings.ReplaceAll(strings.ReplaceAll(seg.Key, "~", "~0"), "/", "~1"))
	}
	return b.String()
}

// lookupValue returns the value at path and whether it is present. A path that runs off
// the end of an array, or into a scalar, is absent rather than an error: absence is what
// the rule compares.
func lookupValue(doc any, path []Segment) (any, bool) {
	current := doc
	for _, seg := range path {
		if seg.IsIndex {
			arr, ok := current.([]any)
			if !ok || seg.Index < 0 || seg.Index >= len(arr) {
				return nil, false
			}
			current = arr[seg.Index]
			continue
		}
		obj, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		value, has := obj[seg.Key]
		if !has {
			return nil, false
		}
		current = value
	}
	return current, true
}

// setValue writes value at path, creating object properties as needed. It reports false
// when the parent is not the right kind or when the path names an array position past the
// end — appending is a whole-array change, never an element set.
func setValue(doc any, path []Segment, value any) bool {
	var parent any
	if len(path) > 1 {
		var ok bool
		parent, ok = lookupValue(doc, path[:len(path)-1])
		if !ok {
			return false
		}
	} else {
		parent = doc
	}

	last := path[len(path)-1]
	if last.IsIndex {
		arr, ok := parent.([]any)
		if !ok || last.Index < 0 || last.Index >= len(arr) {
			return false
		}
		arr[last.Index] = value
		return true
	}
	obj, ok := parent.(map[string]any)
	if !ok {
		return false
	}
	obj[last.Key] = value
	return true
}

// removeKey deletes the object property at path. Array positions are never removed one at
// a time (UnmarshalJSON refuses them), so only the last segment can be a key.
func removeKey(doc any, path []Segment) bool {
	if len(path) == 0 {
		return false
	}
	parent, ok := lookupValue(doc, path[:len(path)-1])
	if !ok {
		return false
	}
	obj, ok := parent.(map[string]any)
	if !ok {
		return false
	}
	delete(obj, path[len(path)-1].Key)
	return true
}

// decodeDocument parses a document, treating an empty body as an empty object.
func decodeDocument(raw []byte) (any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]any{}, nil
	}
	var v any
	err := decodeValue(raw, &v)
	return v, err
}

// jsonEqual is structural equality with numbers compared by value: 1 equals 1.0, as
// design/02-config.md's canonical form has it.
func jsonEqual(a, b any) bool {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for k, v := range av {
			other, has := bv[k]
			if !has || !jsonEqual(v, other) {
				return false
			}
		}
		return true
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !jsonEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	case json.Number:
		bv, ok := b.(json.Number)
		return ok && canonicalNumber(av) == canonicalNumber(bv)
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	case nil:
		return b == nil
	}
	return false
}

// canonicalNumber returns a number's canonical text, reusing the rule the service hashes
// documents by. A number that will not canonicalise falls back to its source text, which
// at worst makes two equal numbers compare unequal.
func canonicalNumber(n json.Number) string {
	if canonical, err := schema.Canonical([]byte(n.String())); err == nil {
		return string(canonical)
	}
	return n.String()
}

// DiffChanges returns the change set that turns base into next, by §2.1's rules. It is
// what a whole-document PUT is logged with (E5), so a later change set is checked element
// by element against it instead of conflicting on everything.
func DiffChanges(base, next []byte) ([]Change, error) {
	from, err := decodeDocument(base)
	if err != nil {
		return nil, fmt.Errorf("decode base document: %w", err)
	}
	to, err := decodeDocument(next)
	if err != nil {
		return nil, fmt.Errorf("decode new document: %w", err)
	}

	changes := make([]Change, 0)
	diffValue(from, to, nil, &changes)
	return changes, nil
}

// diffValue appends the changes between from and to at path. Objects are visited in
// sorted key order so the log is deterministic; arrays of different length are one
// whole-array set, arrays of the same length are compared element by element.
func diffValue(from, to any, path []Segment, out *[]Change) {
	switch fv := from.(type) {
	case map[string]any:
		tv, ok := to.(map[string]any)
		if !ok {
			*out = append(*out, Change{Op: OpSet, Path: path, Was: Some(from), Value: Some(to)})
			return
		}
		keys := make([]string, 0, len(fv)+len(tv))
		for k := range fv {
			keys = append(keys, k)
		}
		for k := range tv {
			if _, has := fv[k]; !has {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			childPath := appendSegment(path, Key(k))
			before, hadBefore := fv[k]
			after, hasAfter := tv[k]
			switch {
			case hadBefore && hasAfter:
				diffValue(before, after, childPath, out)
			case hadBefore:
				*out = append(*out, Change{Op: OpRemove, Path: childPath, Was: Some(before)})
			default:
				*out = append(*out, Change{Op: OpAdd, Path: childPath, Value: Some(after)})
			}
		}
	case []any:
		tv, ok := to.([]any)
		if !ok || len(fv) != len(tv) {
			*out = append(*out, Change{Op: OpSet, Path: path, Was: Some(from), Value: Some(to)})
			return
		}
		for i := range fv {
			diffValue(fv[i], tv[i], appendSegment(path, Pos(i)), out)
		}
	default:
		if jsonEqual(from, to) {
			return
		}
		*out = append(*out, Change{Op: OpSet, Path: path, Was: Some(from), Value: Some(to)})
	}
}

// appendSegment returns a path with one more segment, copying so sibling changes cannot
// share and overwrite one backing array.
func appendSegment(path []Segment, seg Segment) []Segment {
	out := make([]Segment, len(path)+1)
	copy(out, path)
	out[len(path)] = seg
	return out
}

// WholeArrays returns the pointers of the changes that replace an array as a whole.
func WholeArrays(changes []Change) []string {
	whole := make([]string, 0)
	for _, c := range changes {
		if c.IsWholeArray() {
			whole = append(whole, c.Pointer())
		}
	}
	return whole
}

// Pointers returns the wire paths of the changes, in order.
func Pointers(changes []Change) []string {
	paths := make([]string, 0, len(changes))
	for _, c := range changes {
		paths = append(paths, c.Pointer())
	}
	return paths
}
