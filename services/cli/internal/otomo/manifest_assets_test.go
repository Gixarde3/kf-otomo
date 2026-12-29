package otomo

import (
	"encoding/json"
	"testing"
)

// TestManifestAssetsPrefersAssets: a selection built on a release must carry every asset.
// A release written since assets were typed lists them all under "assets" and only the
// legacy subset under "packs"; an older release has only "packs".
func TestManifestAssetsPrefersAssets(t *testing.T) {
	for _, tt := range []struct {
		body string
		want []string
	}{
		{`{"packs":[{"name":"a","sha256":"1"}],"assets":[{"name":"a","sha256":"1"},{"name":"w","sha256":"2"}]}`, []string{"1", "2"}},
		{`{"packs":[{"name":"a","sha256":"1"}]}`, []string{"1"}},
		{`{"packs":[{"name":"a","sha256":"1"}],"assets":[]}`, []string{}},
	} {
		var m manifest
		if err := json.Unmarshal([]byte(tt.body), &m); err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, a := range m.assets() {
			got = append(got, a.SHA256)
		}
		if len(got) != len(tt.want) {
			t.Fatalf("%s: assets = %v, want %v", tt.body, got, tt.want)
		}
		for i := range got {
			if got[i] != tt.want[i] {
				t.Fatalf("%s: assets = %v, want %v", tt.body, got, tt.want)
			}
		}
	}
}
