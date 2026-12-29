package cdn

import (
	"encoding/json"
	"fmt"
	"regexp"
)

// Ref is one content-addressed file a release names: its digest and its byte size.
type Ref struct {
	SHA256 string
	Size   int64
}

var shaPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

type manifestFile struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type manifestDoc struct {
	Config map[string]manifestFile `json:"config"`
	Packs  []manifestFile          `json:"packs"`
	Assets []manifestFile          `json:"assets"`
}

// RefsFromManifest lists every blob a client manifest names: each config document and
// each asset, for every platform (the deprecated "packs" array is a subset of "assets"
// in a manifest that has both, and the whole list in one written before assets existed).
// The same blob and size named twice is listed once. A malformed digest is an error rather than a skipped
// entry, because a manifest Patch would serve but could not fully mirror must be visible,
// not silently partial.
func RefsFromManifest(body []byte) ([]Ref, error) {
	var m manifestDoc
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("cdn: parse manifest: %w", err)
	}
	var refs []Ref
	seen := map[Ref]bool{}
	add := func(what string, f manifestFile) error {
		if !shaPattern.MatchString(f.SHA256) {
			return fmt.Errorf("cdn: %s has a malformed sha256 %q", what, f.SHA256)
		}
		if f.Size < 0 {
			return fmt.Errorf("cdn: %s has a negative size", what)
		}
		if seen[Ref{SHA256: f.SHA256, Size: f.Size}] {
			return nil
		}
		seen[Ref{SHA256: f.SHA256, Size: f.Size}] = true
		refs = append(refs, Ref{SHA256: f.SHA256, Size: f.Size})
		return nil
	}
	for name, f := range m.Config {
		if err := add("config "+name, f); err != nil {
			return nil, err
		}
	}
	for i, f := range m.Packs {
		if err := add(fmt.Sprintf("pack %d", i), f); err != nil {
			return nil, err
		}
	}
	for i, f := range m.Assets {
		if err := add(fmt.Sprintf("asset %d", i), f); err != nil {
			return nil, err
		}
	}
	return refs, nil
}

// BlobKey is the object key a blob is stored under. It mirrors the origin volume's
// layout (blobs/ab/cd/<sha>), so the two read the same.
func BlobKey(sha string) string {
	return "blobs/" + sha[0:2] + "/" + sha[2:4] + "/" + sha
}
