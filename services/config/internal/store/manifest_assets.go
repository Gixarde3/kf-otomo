package store

import (
	"sort"

	"github.com/otomo-live/otomo/services/config/internal/asset"
)

// assetList is the release's assets whichever way its manifest states them: the
// "assets" array when present, otherwise (a release written before assets existed) its
// "packs" read as Godot packs for every platform, which is what they were. Every reader
// that needs a release's content (promote, the gate-only republish, a proposal's diff)
// goes through this, so a legacy release and a new one with the same content compare
// equal.
func (m manifestDoc) assetList() []manifestAsset {
	if m.Assets != nil {
		return sortedAssets(*m.Assets)
	}
	out := make([]manifestAsset, 0, len(m.Packs))
	for _, p := range m.Packs {
		out = append(out, manifestAsset{
			Name: p.Name, SHA256: p.SHA256, Size: p.Size,
			Kind: asset.DefaultKind, Platform: asset.PlatformAny,
		})
	}
	return sortedAssets(out)
}

// sortedAssets returns a sorted copy: by name, then platform, then digest, so two
// publishes of the same selection produce the same manifest bytes. An entry's empty tag
// list is normalised to nil so it is omitted from the JSON, whichever way it was read.
func sortedAssets(in []manifestAsset) []manifestAsset {
	out := make([]manifestAsset, len(in))
	copy(out, in)
	for i := range out {
		if len(out[i].Tags) == 0 {
			out[i].Tags = nil
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		if a.Platform != b.Platform {
			return a.Platform < b.Platform
		}
		return a.SHA256 < b.SHA256
	})
	return out
}

// legacyPacks is the deprecated "packs" array for a sorted asset list: the Godot packs
// meant for every platform, in the old shape. The order is by name then digest, which
// is the order §4 always fixed for packs.
func legacyPacks(sorted []manifestAsset) []manifestPack {
	out := make([]manifestPack, 0, len(sorted))
	for _, a := range sorted {
		if asset.IsLegacyPack(a.Kind, a.Platform) {
			out = append(out, manifestPack{Name: a.Name, SHA256: a.SHA256, Size: a.Size})
		}
	}
	return out
}
