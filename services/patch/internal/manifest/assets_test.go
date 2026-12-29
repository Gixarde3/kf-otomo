package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

const (
	shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	shaC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	shaD = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

// typedManifest is a stored (format 1) client manifest as Config now writes it: every
// asset under "assets", the legacy subset under "packs".
func typedManifest(t *testing.T) []byte {
	t.Helper()
	raw := `{"format":1,"channel":"live","release_id":42,"created_at":"2026-10-01T09:00:00Z",` +
		`"min_client_version":"0.3.0","config":{"ui.motd":{"version":3,"sha256":"` + shaD + `","size":12}},` +
		`"client_update":{"latest":"1.0.0"},` +
		`"assets":[` +
		`{"name":"base","sha256":"` + shaA + `","size":5,"kind":"godot-pck","platform":"any"},` +
		`{"name":"maps","sha256":"` + shaB + `","size":9007199254740993,"kind":"godot-pck","platform":"windows","tags":["hd"]},` +
		`{"name":"maps","sha256":"` + shaC + `","size":7,"kind":"godot-pck","platform":"linux"}],` +
		`"packs":[{"name":"base","sha256":"` + shaA + `","size":5}]}`
	body, err := Canonical([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return body
}

type viewDoc struct {
	Format    int    `json:"format"`
	ReleaseID int64  `json:"release_id"`
	Platform  string `json:"platform"`
	Assets    []struct {
		Name     string   `json:"name"`
		SHA256   string   `json:"sha256"`
		Kind     string   `json:"kind"`
		Platform string   `json:"platform"`
		Tags     []string `json:"tags"`
	} `json:"assets"`
	Packs        json.RawMessage `json:"packs"`
	Config       map[string]any  `json:"config"`
	ClientUpdate map[string]any  `json:"client_update"`
}

func decodeView(t *testing.T, b []byte) viewDoc {
	t.Helper()
	var v viewDoc
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("view is not JSON: %v (%s)", err, b)
	}
	return v
}

func shas(v viewDoc) []string {
	out := []string{}
	for _, a := range v.Assets {
		out = append(out, a.SHA256[:1]+"/"+a.Platform)
	}
	return out
}

// TestAssetViewsFilterByPlatform: a platform's view holds that platform's assets plus
// "any"'s; the full document holds every asset; "any" holds only "any"'s.
func TestAssetViewsFilterByPlatform(t *testing.T) {
	full, views, err := AssetDocuments(typedManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := shas(decodeView(t, full.Body)); !reflect.DeepEqual(got, []string{"a/any", "b/windows", "c/linux"}) {
		t.Fatalf("full = %v", got)
	}
	for p, want := range map[string][]string{
		"windows": {"a/any", "b/windows"},
		"linux":   {"a/any", "c/linux"},
		"macos":   {"a/any"},
		"any":     {"a/any"},
		"web":     {"a/any"},
	} {
		v := decodeView(t, views[p].Body)
		if got := shas(v); !reflect.DeepEqual(got, want) {
			t.Errorf("%s view = %v, want %v", p, got, want)
		}
		if v.Platform != p {
			t.Errorf("%s view states platform %q", p, v.Platform)
		}
	}
	if len(views) != len(Platforms) {
		t.Fatalf("%d views, want one per platform (%d)", len(views), len(Platforms))
	}
}

// TestAssetViewsShape: format 2, no "packs", the rest of the release carried over, tags
// and large sizes kept exactly, and an ETag that is the hash of the canonical bytes.
func TestAssetViewsShape(t *testing.T) {
	full, views, err := AssetDocuments(typedManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]Document{"full": full, "windows": views["windows"]} {
		v := decodeView(t, d.Body)
		if v.Format != 2 || v.ReleaseID != 42 || v.Packs != nil || v.Config["ui.motd"] == nil || v.ClientUpdate["latest"] != "1.0.0" {
			t.Errorf("%s = %s", name, d.Body)
		}
		canon, err := Canonical(d.Body)
		if err != nil || string(canon) != string(d.Body) {
			t.Errorf("%s is not canonical", name)
		}
		sum := sha256.Sum256(d.Body)
		if d.ETag != `"`+hex.EncodeToString(sum[:])+`"` {
			t.Errorf("%s ETag %s is not the hash of its bytes", name, d.ETag)
		}
	}
	if !strings.Contains(string(views["windows"].Body), `"size":9007199254740993`) {
		t.Errorf("large size was not kept exactly: %s", views["windows"].Body)
	}
	if !strings.Contains(string(views["windows"].Body), `"tags":["hd"]`) {
		t.Errorf("tags lost: %s", views["windows"].Body)
	}
	if strings.Contains(string(full.Body), `"platform":"`+"all") {
		t.Errorf("full document names a platform: %s", full.Body)
	}
	var top map[string]json.RawMessage
	_ = json.Unmarshal(full.Body, &top)
	if _, ok := top["platform"]; ok {
		t.Errorf("the full document must not carry a platform member: %s", full.Body)
	}
}

// TestAssetViewsAreDeterministic: the same stored manifest always produces the same
// views and ETags, so two Patch replicas agree and a 304 works across them.
func TestAssetViewsAreDeterministic(t *testing.T) {
	f1, v1, err := AssetDocuments(typedManifest(t))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		f2, v2, err := AssetDocuments(typedManifest(t))
		if err != nil {
			t.Fatal(err)
		}
		if f1.ETag != f2.ETag || !reflect.DeepEqual(v1, v2) {
			t.Fatal("views differ between two derivations of one manifest")
		}
	}
	if v1["windows"].ETag == v1["linux"].ETag || v1["windows"].ETag == f1.ETag {
		t.Fatal("different views share an ETag")
	}
}

// TestAssetViewsFromALegacyManifest: a release stored before assets existed has only
// "packs"; its format-2 documents present them as Godot packs for every platform, so
// every platform's view holds all of them.
func TestAssetViewsFromALegacyManifest(t *testing.T) {
	raw := `{"format":1,"channel":"live","release_id":3,"created_at":"2026-01-01T00:00:00Z","min_client_version":"0.1.0",` +
		`"config":{},"packs":[{"name":"season1_maps","sha256":"` + shaA + `","size":48211934}]}`
	body, err := Canonical([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	full, views, err := AssetDocuments(body)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"assets":[{"kind":"godot-pck","name":"season1_maps","platform":"any","sha256":"` + shaA + `","size":48211934}],` +
		`"channel":"live","config":{},"created_at":"2026-01-01T00:00:00Z","format":2,"min_client_version":"0.1.0","release_id":3}`
	if string(full.Body) != want {
		t.Fatalf("full =\n%s\nwant\n%s", full.Body, want)
	}
	for _, p := range Platforms {
		if got := shas(decodeView(t, views[p].Body)); !reflect.DeepEqual(got, []string{"a/any"}) {
			t.Errorf("%s view = %v", p, got)
		}
	}

	// The bootstrap manifest has "packs":[] and no assets: views are empty, not errors.
	empty, err := Canonical([]byte(`{"format":1,"channel":"dev","release_id":1,"config":{},"packs":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	full, _, err = AssetDocuments(empty)
	if err != nil || !strings.Contains(string(full.Body), `"assets":[]`) {
		t.Fatalf("empty: %s %v", full.Body, err)
	}
}

// TestBuildEntryCarriesViews: the loader's one entry builder derives the views, and the
// format-1 body stays exactly the stored manifest.
func TestBuildEntryCarriesViews(t *testing.T) {
	body := typedManifest(t)
	sum := sha256.Sum256(body)
	e, err := buildEntry("live", 42, string(body), hex.EncodeToString(sum[:]), "0.3.0", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(e.Body) != string(body) {
		t.Fatal("format-1 body changed")
	}
	d, ok, err := e.View("windows")
	if err != nil || !ok || !strings.Contains(string(d.Body), shaB) || strings.Contains(string(d.Body), shaC) {
		t.Fatalf("windows view: ok=%v err=%v %s", ok, err, d.Body)
	}
	if _, _, err := e.View("switch"); err != ErrUnknownView {
		t.Fatalf("unknown platform err = %v", err)
	}
	if d, ok, _ := e.View(""); !ok || !strings.Contains(string(d.Body), shaC) {
		t.Fatalf("full view: %s", d.Body)
	}
	// The server manifest derived for a legacy row carries no assets.
	if strings.Contains(string(e.Server.Body), `"assets"`) {
		t.Fatalf("server manifest carries assets: %s", e.Server.Body)
	}
}

// TestPlatformListMatchesConfig pins the list Config validates uploads against.
func TestPlatformListMatchesConfig(t *testing.T) {
	want := []string{"any", "windows", "linux", "macos", "android", "ios", "web"}
	if !reflect.DeepEqual(Platforms, want) {
		t.Fatalf("Platforms = %v, want %v (services/config/internal/asset)", Platforms, want)
	}
}
