package manifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
)

// FormatAssets is the manifest format a client gets when it asks for one by query
// (design/03-patch-minimal.md §4b): "assets" with kind, platform and tags, and no "packs".
// The stored manifest stays format 1 because every SDK shipped before format 2 refuses
// any other number, and it is what a request without a query still gets, byte for byte.
const FormatAssets = 2

// PlatformAny marks an asset every platform's view includes.
const PlatformAny = "any"

// Platforms is the closed set of platform values a client may ask for, PlatformAny
// first. It is Config's list (services/config/internal/asset); the two must change
// together. "any" is a valid request too: it is the view for a platform otomo has no
// name for, holding only what every platform gets.
var Platforms = []string{PlatformAny, "windows", "linux", "macos", "android", "ios", "web"}

// KnownPlatform reports whether p is one of Platforms.
func KnownPlatform(p string) bool {
	for _, q := range Platforms {
		if q == p {
			return true
		}
	}
	return false
}

// legacyKind is the kind a release written before assets existed gives its packs.
const legacyKind = "godot-pck"

// AssetDocuments derives a release's format-2 documents from its stored (format 1)
// canonical client manifest: the whole asset list, and one view per platform holding the
// assets for that platform plus those for "any". Every other member (config,
// client_update, release_id, ...) is carried over unchanged, so a view describes the same
// release, and Session's release check (an exact release_id) passes for a client on any
// view.
//
// A manifest with an "assets" member is read from it. One without (a release published
// before assets existed) has its "packs" read as Godot packs for every platform, which is
// what they were.
//
// The documents are derived, not stored: their integrity rests on the stored manifest's
// hash check, which runs before this, and each carries its own ETag, the SHA-256 of its
// canonical bytes, so every Patch replica serves the same validator for the same release
// and platform.
func AssetDocuments(body []byte) (Document, map[string]Document, error) {
	var fields map[string]jsontext.Value
	if err := unmarshalObject(jsontext.Value(body), &fields); err != nil {
		return Document{}, nil, err
	}

	type entry struct {
		raw      jsontext.Value
		platform string
	}
	var entries []entry

	if raw, ok := fields["assets"]; ok {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return Document{}, nil, fmt.Errorf("assets: %w", err)
		}
		for i, item := range items {
			var a struct {
				Platform string `json:"platform"`
			}
			if err := json.Unmarshal(item, &a); err != nil {
				return Document{}, nil, fmt.Errorf("asset %d: %w", i, err)
			}
			if a.Platform == "" {
				return Document{}, nil, fmt.Errorf("asset %d has no platform", i)
			}
			entries = append(entries, entry{raw: jsontext.Value(item), platform: a.Platform})
		}
	} else if raw, ok := fields["packs"]; ok && string(raw) != "null" {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return Document{}, nil, fmt.Errorf("packs: %w", err)
		}
		for i, item := range items {
			var members map[string]jsontext.Value
			if err := unmarshalObject(jsontext.Value(item), &members); err != nil {
				return Document{}, nil, fmt.Errorf("pack %d: %w", i, err)
			}
			members["kind"] = jsontext.Value(`"` + legacyKind + `"`)
			members["platform"] = jsontext.Value(`"` + PlatformAny + `"`)
			obj, err := encodeObject(members)
			if err != nil {
				return Document{}, nil, fmt.Errorf("pack %d: %w", i, err)
			}
			entries = append(entries, entry{raw: obj, platform: PlatformAny})
		}
	}

	delete(fields, "packs")
	delete(fields, "assets")
	fields["format"] = jsontext.Value(fmt.Sprint(FormatAssets))

	build := func(platform string) (Document, error) {
		var list bytes.Buffer
		list.WriteByte('[')
		n := 0
		for _, e := range entries {
			if platform != "" && e.platform != platform && e.platform != PlatformAny {
				continue
			}
			if n > 0 {
				list.WriteByte(',')
			}
			list.Write(e.raw)
			n++
		}
		list.WriteByte(']')

		doc := make(map[string]jsontext.Value, len(fields)+2)
		for k, v := range fields {
			doc[k] = v
		}
		doc["assets"] = jsontext.Value(list.Bytes())
		if platform != "" {
			doc["platform"] = jsontext.Value(`"` + platform + `"`)
		}
		raw, err := encodeObject(doc)
		if err != nil {
			return Document{}, err
		}
		canonical, err := Canonical(raw)
		if err != nil {
			return Document{}, err
		}
		sum := sha256.Sum256(canonical)
		return Document{Body: canonical, ETag: `"` + hex.EncodeToString(sum[:]) + `"`}, nil
	}

	full, err := build("")
	if err != nil {
		return Document{}, nil, err
	}
	views := make(map[string]Document, len(Platforms))
	for _, p := range Platforms {
		v, err := build(p)
		if err != nil {
			return Document{}, nil, err
		}
		views[p] = v
	}
	return full, views, nil
}

// encodeObject writes members as one JSON object. Member order is whatever the map
// gives; callers canonicalise the result.
func encodeObject(members map[string]jsontext.Value) ([]byte, error) {
	var buf bytes.Buffer
	enc := jsontext.NewEncoder(&buf)
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return nil, err
	}
	for name, v := range members {
		if err := enc.WriteToken(jsontext.String(name)); err != nil {
			return nil, err
		}
		if err := enc.WriteValue(v); err != nil {
			return nil, err
		}
	}
	if err := enc.WriteToken(jsontext.EndObject); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ErrUnknownView is returned by Entry.View for a platform outside Platforms.
var ErrUnknownView = errors.New("unknown platform")

// View returns the entry's format-2 document: the whole asset list when platform is
// empty, otherwise that platform's view. An entry built before views existed (a test's
// hand-made Entry) has none, which is reported as not ready rather than as a refusal.
func (e *Entry) View(platform string) (Document, bool, error) {
	if platform == "" {
		return e.Assets, len(e.Assets.Body) > 0, nil
	}
	if !KnownPlatform(platform) {
		return Document{}, false, ErrUnknownView
	}
	d, ok := e.Views[platform]
	return d, ok && len(d.Body) > 0, nil
}
