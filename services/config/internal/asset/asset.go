// Package asset holds the rules for a release asset's operator-declared metadata: its kind,
// the platform it is for, and its tags (design/02-config.md §4a). Config never interprets
// an asset's bytes; these fields are the only thing it knows about one beyond its name,
// digest and size, so they are validated here once and trusted everywhere after.
package asset

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// DefaultKind is the kind an asset gets when the uploader names none. It is what every
// upload was before kinds existed, so a row written by older code and an upload from an
// older tool both read as the Godot resource pack they are.
const DefaultKind = "godot-pck"

// PlatformAny marks an asset every platform's view includes. It is the default.
const PlatformAny = "any"

// Platforms is the closed set of platform values, PlatformAny first. A platform is the key
// a client and an uploader must agree on without ever talking to each other, so a closed
// set turns a typo on either side into a 400 instead of content that silently never
// reaches anyone. Patch keeps the same list (services/patch/internal/manifest); adding a
// platform means adding it to both and to the SDK's detection.
var Platforms = []string{PlatformAny, "windows", "linux", "macos", "android", "ios", "web"}

// MaxTags bounds how many tags one asset may carry.
const MaxTags = 16

// kindRE and tagRE are the charset and length rules: lowercase ASCII letters and digits,
// then up to 31 more of those or '.', '_' and '-'. Short, case-free and safe in a URL
// query, a file name and a log line without escaping.
var (
	kindRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	tagRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
)

// Meta is an asset's declared metadata, already validated and normalised by Parse.
type Meta struct {
	Kind     string
	Platform string
	Tags     []string // sorted, no duplicates, never nil
}

// Error is a validation failure naming the field that failed.
type Error struct {
	Field   string
	Message string
}

func (e *Error) Error() string { return e.Message }

// KnownPlatform reports whether p is one of Platforms.
func KnownPlatform(p string) bool {
	for _, q := range Platforms {
		if p == q {
			return true
		}
	}
	return false
}

// Parse validates and normalises declared metadata. An empty kind is DefaultKind and an
// empty platform is PlatformAny, so a caller that declares nothing gets exactly what an
// upload was before these fields existed. Tags may come as repeated values, comma lists,
// or both; they are trimmed, sorted and deduplicated, so the same set always produces the
// same manifest bytes.
func Parse(kind, platform string, tags []string) (Meta, *Error) {
	m := Meta{Kind: kind, Platform: platform, Tags: []string{}}
	if m.Kind == "" {
		m.Kind = DefaultKind
	}
	if m.Platform == "" {
		m.Platform = PlatformAny
	}
	if !kindRE.MatchString(m.Kind) {
		return Meta{}, &Error{"kind", "kind must match " + kindRE.String()}
	}
	if !KnownPlatform(m.Platform) {
		return Meta{}, &Error{"platform", "platform must be one of " + strings.Join(Platforms, ", ")}
	}

	seen := map[string]bool{}
	for _, raw := range tags {
		for _, t := range strings.Split(raw, ",") {
			t = strings.TrimSpace(t)
			if t == "" {
				continue
			}
			if !tagRE.MatchString(t) {
				return Meta{}, &Error{"tags", fmt.Sprintf("tag %q must match %s", t, tagRE.String())}
			}
			if !seen[t] {
				seen[t] = true
				m.Tags = append(m.Tags, t)
			}
		}
	}
	if len(m.Tags) > MaxTags {
		return Meta{}, &Error{"tags", fmt.Sprintf("at most %d tags", MaxTags)}
	}
	sort.Strings(m.Tags)
	return m, nil
}

// IsLegacyPack reports whether an asset with this kind and platform belongs in a
// manifest's deprecated "packs" array: a Godot pack meant for every platform. That array
// is what clients from before assets existed read and mount, and such a client has no
// notion of platform or kind, so it must see only what it could have seen before.
func IsLegacyPack(kind, platform string) bool {
	return kind == DefaultKind && platform == PlatformAny
}
