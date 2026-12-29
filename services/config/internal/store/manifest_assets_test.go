package store

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	shaC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

var manifestTime = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

// TestManifestLegacyOnlyKeepsPacks: a release whose assets are all Godot packs for every
// platform states them under "packs" exactly as before assets existed, and also under
// "assets" with their kind and platform.
func TestManifestLegacyOnlyKeepsPacks(t *testing.T) {
	doc, canonical, sum, err := buildReleaseManifest("live", 42, manifestTime, "0.3.0", nil,
		map[string]manifestConfig{}, []manifestAsset{
			{Name: "season1_maps", SHA256: shaB, Size: 10, Kind: "godot-pck", Platform: "any"},
			{Name: "base", SHA256: shaA, Size: 5, Kind: "godot-pck", Platform: "any", Tags: []string{}},
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(sum) != 64 {
		t.Fatalf("sha = %q", sum)
	}
	want := `{"assets":[{"kind":"godot-pck","name":"base","platform":"any","sha256":"` + shaA + `","size":5},` +
		`{"kind":"godot-pck","name":"season1_maps","platform":"any","sha256":"` + shaB + `","size":10}],` +
		`"channel":"live","config":{},"created_at":"2026-10-01T09:00:00Z","format":1,"min_client_version":"0.3.0",` +
		`"packs":[{"name":"base","sha256":"` + shaA + `","size":5},{"name":"season1_maps","sha256":"` + shaB + `","size":10}],` +
		`"release_id":42}`
	if string(canonical) != want {
		t.Fatalf("canonical =\n%s\nwant\n%s", canonical, want)
	}
	if len(doc.Packs) != 2 {
		t.Fatalf("packs = %+v", doc.Packs)
	}
}

// TestManifestTypedAssetsStayOutOfPacks: an asset that is not a Godot pack, or that is
// for one platform, is in "assets" only. A client from before assets existed reads
// "packs" and mounts every entry, so it must never see one it cannot mount or one built
// for another platform.
func TestManifestTypedAssetsStayOutOfPacks(t *testing.T) {
	doc, canonical, _, err := buildReleaseManifest("live", 7, manifestTime, "1.0.0", nil,
		map[string]manifestConfig{}, []manifestAsset{
			{Name: "maps", SHA256: shaC, Size: 3, Kind: "godot-pck", Platform: "windows"},
			{Name: "maps", SHA256: shaB, Size: 2, Kind: "godot-pck", Platform: "any"},
			{Name: "intro", SHA256: shaA, Size: 1, Kind: "video", Platform: "any", Tags: []string{"hd"}},
		})
	if err != nil {
		t.Fatal(err)
	}
	if want := []manifestPack{{Name: "maps", SHA256: shaB, Size: 2}}; !reflect.DeepEqual(doc.Packs, want) {
		t.Fatalf("packs = %+v, want %+v", doc.Packs, want)
	}
	var back struct {
		Assets []manifestAsset `json:"assets"`
	}
	if err := json.Unmarshal(canonical, &back); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, a := range back.Assets {
		order = append(order, a.Name+"/"+a.Platform)
	}
	if got := strings.Join(order, ","); got != "intro/any,maps/any,maps/windows" {
		t.Fatalf("assets order = %s", got)
	}
	if !strings.Contains(string(canonical), `"tags":["hd"]`) {
		t.Fatalf("tags missing: %s", canonical)
	}
}

// TestManifestEmptySelection: no assets is "assets":[] and "packs":[], so a release
// written by this code is always told from one written before assets existed.
func TestManifestEmptySelection(t *testing.T) {
	_, canonical, _, err := buildReleaseManifest("dev", 1, manifestTime, "0.0.1", nil,
		map[string]manifestConfig{}, []manifestAsset{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(canonical), `"assets":[]`) || !strings.Contains(string(canonical), `"packs":[]`) {
		t.Fatalf("canonical = %s", canonical)
	}
}

// TestServerManifestUnchanged: the server manifest never carries assets and keeps the
// shape it had: "packs":[] and no "assets" member.
func TestServerManifestUnchanged(t *testing.T) {
	_, canonical, _, err := buildReleaseManifest("live", 9, manifestTime, "0.3.0", nil,
		map[string]manifestConfig{"rules": {Version: 1, SHA256: shaA, Size: 4}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"channel":"live","config":{"rules":{"sha256":"` + shaA + `","size":4,"version":1}},` +
		`"created_at":"2026-10-01T09:00:00Z","format":1,"min_client_version":"0.3.0","packs":[],"release_id":9}`
	if string(canonical) != want {
		t.Fatalf("canonical =\n%s\nwant\n%s", canonical, want)
	}
}

// TestAssetListReadsLegacyManifest: a manifest stored before assets existed has only
// "packs"; its assets are those packs as Godot packs for every platform, and it compares
// equal to a new manifest with the same content, so a promote between the two is a
// no-op rather than a spurious change.
func TestAssetListReadsLegacyManifest(t *testing.T) {
	var legacy manifestDoc
	if err := json.Unmarshal([]byte(`{"format":1,"packs":[{"name":"b","sha256":"`+shaB+`","size":2},{"name":"a","sha256":"`+shaA+`","size":1}]}`), &legacy); err != nil {
		t.Fatal(err)
	}
	got := legacy.assetList()
	want := []manifestAsset{
		{Name: "a", SHA256: shaA, Size: 1, Kind: "godot-pck", Platform: "any"},
		{Name: "b", SHA256: shaB, Size: 2, Kind: "godot-pck", Platform: "any"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("assetList = %+v, want %+v", got, want)
	}

	fresh, canonical, _, err := buildReleaseManifest("live", 2, manifestTime, "0.0.1", nil, map[string]manifestConfig{}, got)
	if err != nil {
		t.Fatal(err)
	}
	var reread manifestDoc
	if err := json.Unmarshal(canonical, &reread); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reread.assetList(), legacy.assetList()) || !reflect.DeepEqual(fresh.Packs, reread.Packs) {
		t.Fatalf("re-read %+v differs from legacy %+v", reread.assetList(), legacy.assetList())
	}
}
