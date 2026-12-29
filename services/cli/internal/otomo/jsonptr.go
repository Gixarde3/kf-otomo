package otomo

import (
	"fmt"
	"strconv"
	"strings"
)

// A change set entry as Config's PATCH /draft takes it: path is a list of segments,
// a string for an object property and an integer for an array index.
type draftChange struct {
	Op    string `json:"op"`
	Path  []any  `json:"path"`
	Was   any    `json:"was,omitempty"`
	Value any    `json:"value,omitempty"`
}

// parsePointer splits an RFC 6901 JSON Pointer ("/a/0/b") into raw tokens.
func parsePointer(p string) ([]string, error) {
	if p == "" {
		return nil, nil
	}
	if !strings.HasPrefix(p, "/") {
		return nil, fmt.Errorf("pointer %q must start with /", p)
	}
	parts := strings.Split(p[1:], "/")
	for i, s := range parts {
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(s, "~1", "/"), "~0", "~")
	}
	return parts, nil
}

// resolvePath walks doc along the pointer, typing each segment by the container it
// indexes (an array index becomes an integer), and returns the typed path and the
// value currently there (present=false when the last segment does not exist yet).
func resolvePath(doc any, pointer string) (path []any, current any, present bool, err error) {
	toks, err := parsePointer(pointer)
	if err != nil {
		return nil, nil, false, err
	}
	cur, ok := doc, true
	for i, t := range toks {
		last := i == len(toks)-1
		switch c := cur.(type) {
		case map[string]any:
			path = append(path, t)
			cur, ok = c[t]
		case []any:
			n, convErr := strconv.Atoi(t)
			if t == "-" {
				n, convErr = len(c), nil
			}
			if convErr != nil || n < 0 || n > len(c) {
				return nil, nil, false, fmt.Errorf("%q is not an index of the array at segment %d", t, i+1)
			}
			path = append(path, n)
			if n == len(c) {
				cur, ok = nil, false
			} else {
				cur, ok = c[n], true
			}
		default:
			if !ok {
				return nil, nil, false, fmt.Errorf("pointer %s: segment %d's parent does not exist", pointer, i+1)
			}
			return nil, nil, false, fmt.Errorf("pointer %s: segment %d indexes a value that is not an object or array", pointer, i+1)
		}
		if !ok && !last {
			return nil, nil, false, fmt.Errorf("pointer %s: %q does not exist", pointer, t)
		}
	}
	return path, cur, ok, nil
}

// buildChanges turns pointer edits into a change set against doc.
func buildChanges(doc any, edits []any) ([]draftChange, error) {
	out := make([]draftChange, 0, len(edits))
	for i, raw := range edits {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("change %d must be an object {op, pointer, value}", i+1)
		}
		op, _ := m["op"].(string)
		ptr, _ := m["pointer"].(string)
		if op == "" {
			op = "set"
		}
		if op != "set" && op != "remove" {
			return nil, fmt.Errorf("change %d: op must be set or remove", i+1)
		}
		path, cur, present, err := resolvePath(doc, ptr)
		if err != nil {
			return nil, fmt.Errorf("change %d: %v", i+1, err)
		}
		ch := draftChange{Op: op, Path: path}
		if present {
			ch.Was = cur
			if cur == nil {
				ch.Was = jsonNull{}
			}
		}
		if op == "set" {
			v, has := m["value"]
			if !has {
				return nil, fmt.Errorf("change %d: set needs a value", i+1)
			}
			ch.Value = v
			if v == nil {
				ch.Value = jsonNull{}
			}
		} else if !present {
			return nil, fmt.Errorf("change %d: nothing at %s to remove", i+1, ptr)
		}
		if ch.Path == nil {
			ch.Path = []any{}
		}
		out = append(out, ch)
	}
	return out, nil
}

// jsonNull marshals as null even inside an omitempty field.
type jsonNull struct{}

func (jsonNull) MarshalJSON() ([]byte, error) { return []byte("null"), nil }
