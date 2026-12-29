package modmanifest

import (
	"fmt"
	"strconv"
	"strings"
)

// Version is a semantic version (semver.org 2.0.0): MAJOR.MINOR.PATCH with an optional
// pre-release and build. Build metadata is kept but never compared.
type Version struct {
	Major, Minor, Patch uint64
	Pre                 []string
	Build               string
}

// ParseVersion reads a full semantic version. A leading "v", a missing part or a
// leading zero is refused: a manifest is read by programs, so it spells versions one way.
func ParseVersion(s string) (Version, error) {
	var v Version
	rest := s
	if i := strings.IndexByte(rest, '+'); i >= 0 {
		v.Build = rest[i+1:]
		rest = rest[:i]
		if err := checkIdents(v.Build, false); err != nil {
			return Version{}, fmt.Errorf("version %q: build: %w", s, err)
		}
	}
	if i := strings.IndexByte(rest, '-'); i >= 0 {
		pre := rest[i+1:]
		rest = rest[:i]
		if err := checkIdents(pre, true); err != nil {
			return Version{}, fmt.Errorf("version %q: pre-release: %w", s, err)
		}
		v.Pre = strings.Split(pre, ".")
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("version %q: want MAJOR.MINOR.PATCH", s)
	}
	nums := []*uint64{&v.Major, &v.Minor, &v.Patch}
	for i, p := range parts {
		n, err := parseNumeric(p)
		if err != nil {
			return Version{}, fmt.Errorf("version %q: %w", s, err)
		}
		*nums[i] = n
	}
	return v, nil
}

func parseNumeric(p string) (uint64, error) {
	if p == "" {
		return 0, fmt.Errorf("an empty number")
	}
	for _, c := range p {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("%q is not a number", p)
		}
	}
	if len(p) > 1 && p[0] == '0' {
		return 0, fmt.Errorf("%q has a leading zero", p)
	}
	return strconv.ParseUint(p, 10, 64)
}

func checkIdents(s string, numericNoLeadingZero bool) error {
	for _, id := range strings.Split(s, ".") {
		if id == "" {
			return fmt.Errorf("an empty identifier")
		}
		numeric := true
		for _, c := range id {
			switch {
			case c >= '0' && c <= '9':
			case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '-':
				numeric = false
			default:
				return fmt.Errorf("%q has a character outside [0-9A-Za-z-]", id)
			}
		}
		if numericNoLeadingZero && numeric && len(id) > 1 && id[0] == '0' {
			return fmt.Errorf("%q has a leading zero", id)
		}
	}
	return nil
}

func (v Version) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Major, v.Minor, v.Patch)
	if len(v.Pre) > 0 {
		s += "-" + strings.Join(v.Pre, ".")
	}
	if v.Build != "" {
		s += "+" + v.Build
	}
	return s
}

// Compare returns -1, 0 or 1 as v sorts before, with or after w (semver.org §11).
func (v Version) Compare(w Version) int {
	for _, d := range [][2]uint64{{v.Major, w.Major}, {v.Minor, w.Minor}, {v.Patch, w.Patch}} {
		if d[0] != d[1] {
			if d[0] < d[1] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(v.Pre) == 0 && len(w.Pre) == 0:
		return 0
	case len(v.Pre) == 0:
		return 1
	case len(w.Pre) == 0:
		return -1
	}
	for i := 0; i < len(v.Pre) && i < len(w.Pre); i++ {
		if c := compareIdent(v.Pre[i], w.Pre[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(v.Pre) < len(w.Pre):
		return -1
	case len(v.Pre) > len(w.Pre):
		return 1
	}
	return 0
}

func compareIdent(a, b string) int {
	an, aerr := strconv.ParseUint(a, 10, 64)
	bn, berr := strconv.ParseUint(b, 10, 64)
	switch {
	case aerr == nil && berr == nil:
		switch {
		case an < bn:
			return -1
		case an > bn:
			return 1
		}
		return 0
	case aerr == nil:
		return -1 // numeric identifiers sort before alphanumeric ones
	case berr == nil:
		return 1
	}
	return strings.Compare(a, b)
}

// Range is a version range: one or more comparator sets joined by "||", each set a
// space-separated list of comparators that must all hold. A comparator is an operator
// (>=, >, <=, <, =) or a caret (^) or tilde (~) followed by a full version; a bare
// version means "=". ^1.2.3 is >=1.2.3 <2.0.0 (^0.2.3 is >=0.2.3 <0.3.0, ^0.0.3 is
// >=0.0.3 <0.0.4) and ~1.2.3 is >=1.2.3 <1.3.0. Partial versions (1.x, 1.2) are not
// accepted: a manifest names the versions it was tested against.
type Range struct {
	sets [][]comparator
	text string
}

type comparator struct {
	op string // one of >= > <= < =
	v  Version
}

// ParseRange reads a version range.
func ParseRange(s string) (Range, error) {
	r := Range{text: s}
	if strings.TrimSpace(s) == "" {
		return Range{}, fmt.Errorf("an empty version range")
	}
	for _, set := range strings.Split(s, "||") {
		fields := strings.Fields(set)
		if len(fields) == 0 {
			return Range{}, fmt.Errorf("range %q: an empty comparator set", s)
		}
		var cs []comparator
		for _, f := range fields {
			parsed, err := parseComparator(f)
			if err != nil {
				return Range{}, fmt.Errorf("range %q: %w", s, err)
			}
			cs = append(cs, parsed...)
		}
		r.sets = append(r.sets, cs)
	}
	return r, nil
}

func parseComparator(f string) ([]comparator, error) {
	for _, op := range []string{">=", "<=", ">", "<", "="} {
		if strings.HasPrefix(f, op) {
			v, err := ParseVersion(f[len(op):])
			if err != nil {
				return nil, err
			}
			return []comparator{{op, v}}, nil
		}
	}
	if f[0] == '^' || f[0] == '~' {
		v, err := ParseVersion(f[1:])
		if err != nil {
			return nil, err
		}
		upper := Version{Major: v.Major, Minor: v.Minor + 1}
		if f[0] == '^' {
			switch {
			case v.Major > 0:
				upper = Version{Major: v.Major + 1}
			case v.Minor > 0:
				upper = Version{Minor: v.Minor + 1}
			default:
				upper = Version{Patch: v.Patch + 1}
			}
		}
		return []comparator{{">=", v}, {"<", upper}}, nil
	}
	v, err := ParseVersion(f)
	if err != nil {
		return nil, err
	}
	return []comparator{{"=", v}}, nil
}

// Contains reports whether v is in the range.
func (r Range) Contains(v Version) bool {
	for _, set := range r.sets {
		ok := true
		for _, c := range set {
			cmp := v.Compare(c.v)
			switch c.op {
			case ">=":
				ok = cmp >= 0
			case ">":
				ok = cmp > 0
			case "<=":
				ok = cmp <= 0
			case "<":
				ok = cmp < 0
			case "=":
				ok = cmp == 0
			}
			if !ok {
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func (r Range) String() string { return r.text }
