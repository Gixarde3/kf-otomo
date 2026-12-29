package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// TestPublishSelectionAlias: a publish names its assets under "assets" or under the
// deprecated "packs", or under both when they name the same set (in any order). The
// selection is the same either way.
func TestPublishSelectionAlias(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	head := `{"base_release_id":1,"versions":[],"min_client_version":"1.0.0","message":"m",`
	for _, tt := range []struct {
		name string
		body string
		want []string
		bad  bool
	}{
		{"assets", head + `"assets":[{"sha256":"` + a + `"},{"sha256":"` + b + `"}]}`, []string{a, b}, false},
		{"packs", head + `"packs":[{"sha256":"` + a + `"}]}`, []string{a}, false},
		{"both equal", head + `"assets":[{"sha256":"` + a + `"},{"sha256":"` + b + `"}],"packs":[{"sha256":"` + b + `"},{"sha256":"` + a + `"}]}`, []string{a, b}, false},
		{"both empty", head + `"assets":[],"packs":[]}`, []string{}, false},
		{"both differ", head + `"assets":[{"sha256":"` + a + `"}],"packs":[{"sha256":"` + b + `"}]}`, nil, true},
		{"neither", head[:len(head)-1] + `}`, nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var req publishRequest
			if err := decodePayload(json.RawMessage(tt.body), &req); err != nil {
				t.Fatalf("decode: %v", err)
			}
			ve := validatePublish("dev", req)
			if tt.bad {
				if ve == nil || ve.field != "assets" {
					t.Fatalf("validatePublish = %v, want an assets error", ve)
				}
				return
			}
			if ve != nil {
				t.Fatalf("validatePublish: %s", ve.message)
			}
			if got := packSHAs(req.selection()); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("selection = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestAssetRoutesMirrorPackRoutes: every /packs route has an /assets twin at the same
// role and class, so the alias can never be more or less open than the name.
func TestAssetRoutesMirrorPackRoutes(t *testing.T) {
	byKey := map[string]Route{}
	for _, rt := range Routes() {
		byKey[rt.Method+" "+rt.Path] = rt
	}
	for _, m := range []string{http.MethodGet, http.MethodPost} {
		p, okP := byKey[m+" "+packsPath]
		a, okA := byKey[m+" "+assetsPath]
		if !okP || !okA {
			t.Fatalf("%s: packs route %v, assets route %v", m, okP, okA)
		}
		if p.MinRole != a.MinRole || p.Class != a.Class {
			t.Fatalf("%s: packs %+v and assets %+v differ", m, p, a)
		}
	}
}
