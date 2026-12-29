package asset

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseDefaultsAreTheLegacyPack(t *testing.T) {
	m, err := Parse("", "", nil)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if m.Kind != "godot-pck" || m.Platform != "any" || m.Tags == nil || len(m.Tags) != 0 {
		t.Fatalf("defaults = %+v, want godot-pck/any/[]", m)
	}
	if !IsLegacyPack(m.Kind, m.Platform) {
		t.Fatal("the default metadata is not a legacy pack")
	}
}

func TestParseKind(t *testing.T) {
	for _, tt := range []struct {
		kind string
		ok   bool
	}{
		{"godot-pck", true},
		{"unity-bundle", true},
		{"raw", true},
		{"7z", true},
		{"pak.v2", true},
		{"a_b", true},
		{strings.Repeat("k", 32), true},
		{strings.Repeat("k", 33), false},
		{"Godot", false},
		{"-x", false},
		{".x", false},
		{"image/png", false},
		{"has space", false},
		{"é", false},
	} {
		_, err := Parse(tt.kind, "", nil)
		if (err == nil) != tt.ok {
			t.Errorf("Parse(kind %q) err = %v, want ok=%v", tt.kind, err, tt.ok)
		}
		if err != nil && err.Field != "kind" {
			t.Errorf("Parse(kind %q) field = %q, want kind", tt.kind, err.Field)
		}
	}
}

func TestParsePlatformIsClosed(t *testing.T) {
	for _, p := range Platforms {
		if _, err := Parse("", p, nil); err != nil {
			t.Errorf("Parse(platform %q): %v", p, err)
		}
	}
	for _, p := range []string{"Windows", "win", "osx", "darwin", "switch", "any ", "*"} {
		_, err := Parse("", p, nil)
		if err == nil || err.Field != "platform" {
			t.Errorf("Parse(platform %q) err = %v, want a platform error", p, err)
		}
	}
}

// TestPlatformList pins the closed set. Patch and the SDK keep their own copies; a change
// here that is not made there too fails their matching tests, not this one, so this test
// exists to make the change deliberate.
func TestPlatformList(t *testing.T) {
	want := []string{"any", "windows", "linux", "macos", "android", "ios", "web"}
	if !reflect.DeepEqual(Platforms, want) {
		t.Fatalf("Platforms = %v, want %v", Platforms, want)
	}
}

func TestParseTagsNormalise(t *testing.T) {
	m, err := Parse("", "", []string{"hd, season-1", "dlc", "hd", " ", ""})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if want := []string{"dlc", "hd", "season-1"}; !reflect.DeepEqual(m.Tags, want) {
		t.Fatalf("tags = %v, want %v", m.Tags, want)
	}
}

func TestParseTagsRejects(t *testing.T) {
	for _, tags := range [][]string{
		{"Bad"},
		{"has space"},
		{strings.Repeat("t", 33)},
		{"ok", "-lead"},
	} {
		_, err := Parse("", "", tags)
		if err == nil || err.Field != "tags" {
			t.Errorf("Parse(tags %q) err = %v, want a tags error", tags, err)
		}
	}

	many := make([]string, 0, MaxTags+1)
	for i := 0; i <= MaxTags; i++ {
		many = append(many, "t"+string(rune('a'+i)))
	}
	if _, err := Parse("", "", many); err == nil {
		t.Fatalf("%d tags accepted", len(many))
	}
	if _, err := Parse("", "", many[:MaxTags]); err != nil {
		t.Fatalf("%d tags refused: %v", MaxTags, err)
	}
}

func TestIsLegacyPack(t *testing.T) {
	for _, tt := range []struct {
		kind, platform string
		want           bool
	}{
		{"godot-pck", "any", true},
		{"godot-pck", "windows", false},
		{"raw", "any", false},
		{"raw", "linux", false},
	} {
		if got := IsLegacyPack(tt.kind, tt.platform); got != tt.want {
			t.Errorf("IsLegacyPack(%q, %q) = %v, want %v", tt.kind, tt.platform, got, tt.want)
		}
	}
}
