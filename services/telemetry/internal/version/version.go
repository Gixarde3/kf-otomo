// Package version compares client version strings well enough to decide whether a crash report
// comes from a newer client than the one a crash group was resolved in.
//
// A client version is a dotted run of numbers with an optional pre-release or build suffix
// ("1.4.2", "1.4.2-beta.1", "2.0.0+meta7"). Only the numeric run is compared: a suffix is ignored,
// so 1.4.2-beta.1 and 1.4.2 are equal. That is the conservative direction for a regression test
// (equal never reopens a group that was resolved after a version) and it keeps this package free
// of semver's precedence rules, which the platform does not need.
//
// A string with no numeric run is not comparable. Compare reports that rather than guessing, and
// callers treat "not comparable" as "do not reopen".
package version

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// maxParts bounds how many numeric parts are read, so a hostile 32-character string of dots does
// not matter and two versions always compare in constant time.
const maxParts = 6

// Parse extracts the numeric run of v. ok is false when v has no leading number.
func Parse(v string) (parts []int, ok bool) {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(strings.TrimPrefix(v, "v"), "V")
	// Cut the suffix at the first character that cannot belong to the numeric run.
	end := len(v)
	for i := 0; i < len(v); i++ {
		c := v[i]
		if (c < '0' || c > '9') && c != '.' {
			end = i
			break
		}
	}
	for _, p := range strings.Split(v[:end], ".") {
		if p == "" {
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil, false
		}
		parts = append(parts, n)
		if len(parts) == maxParts {
			break
		}
	}
	return parts, len(parts) > 0
}

// Compare returns -1, 0 or 1 as a is older than, equal to or newer than b. ok is false when
// either side is not a version.
func Compare(a, b string) (cmp int, ok bool) {
	pa, oka := Parse(a)
	pb, okb := Parse(b)
	if !oka || !okb {
		return 0, false
	}
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		switch {
		case x < y:
			return -1, true
		case x > y:
			return 1, true
		}
	}
	return 0, true
}

// Newer reports whether a is comparable to b and strictly newer.
func Newer(a, b string) bool {
	c, ok := Compare(a, b)
	return ok && c > 0
}

// Reopens is the regression rule. A group resolved in a release (resolvedIn) comes back when a
// report from `reported` is at or past the fix (inclusive: the fix shipped in resolvedIn, so a
// report from resolvedIn itself is a regression) or strictly past it (not inclusive: the group
// was resolved as of the last version that had it, so only a newer one is a regression).
// A version that does not parse never reopens.
func Reopens(reported, resolvedIn string, inclusive bool) bool {
	c, ok := Compare(reported, resolvedIn)
	if !ok {
		return false
	}
	if inclusive {
		return c >= 0
	}
	return c > 0
}

// Unknown and Other are what a version the policy does not recognise is stored as, for crash groups and for
// the session rollup respectively. Neither parses as a version, so neither can move a group's last version or
// reopen a resolved group.
const (
	Unknown = "unknown"
	Other   = "other"
)

// DefaultShape is the spelling of a release version the service will believe: two to four dotted numbers,
// each short, with an optional short suffix. "99999" and "1.0.0.0.0.0.0" are not releases.
const DefaultShape = `^[0-9]{1,3}(\.[0-9]{1,5}){1,3}(-[0-9A-Za-z.]{1,16})?$`

// Policy decides which client versions are real. A client reports its own version, and the service ships as
// a binary anyone can read, so a version is a claim: one that is not shaped like a release, or is newer than
// the newest release the operator has published, is not allowed to move a crash group's last version or to
// reopen a resolved group. The authority would be the release manifest; until that is wired in, the operator
// names the newest release (TELEMETRY_NEWEST_VERSION) and the shape is a pattern.
type Policy struct {
	shape  *regexp.Regexp
	newest string
}

// NewPolicy compiles shape (empty means DefaultShape) and records the newest release ("" means no bound).
func NewPolicy(shape, newest string) (*Policy, error) {
	if shape == "" {
		shape = DefaultShape
	}
	re, err := regexp.Compile(shape)
	if err != nil {
		return nil, fmt.Errorf("the version shape is not a pattern: %w", err)
	}
	if newest != "" {
		if _, ok := Parse(newest); !ok {
			return nil, fmt.Errorf("the newest version %q is not a version", newest)
		}
	}
	return &Policy{shape: re, newest: newest}, nil
}

// Known reports whether v is shaped like a release and not newer than the newest release. A nil policy
// believes nothing it cannot parse.
func (p *Policy) Known(v string) bool {
	if _, ok := Parse(v); !ok {
		return false
	}
	if p == nil {
		return true
	}
	if !p.shape.MatchString(v) {
		return false
	}
	return p.newest == "" || !Newer(v, p.newest)
}
