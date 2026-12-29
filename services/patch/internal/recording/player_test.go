package recording

import (
	"strings"
	"testing"
)

func TestPlayerMetaAcceptsPlainFacts(t *testing.T) {
	good := []string{
		``,
		`{}`,
		`{"map":"arena","score":12,"ranked":true,"teams":[1,2,3],"v":{"build":"0.9.1","opts":{"a":1}}}`,
		`{"ratio":0.5,"neg":-3,"big":999999999999999}`,
	}
	for _, g := range good {
		if _, err := ValidatePlayerMeta([]byte(g)); err != nil {
			t.Errorf("%q: %v", g, err)
		}
	}
	got, err := ValidatePlayerMeta([]byte(" {\n \"a\" : 1 } "))
	if err != nil || string(got) != `{"a":1}` {
		t.Errorf("compaction: %q %v", got, err)
	}
}

func TestPlayerMetaRefusesHostileShapes(t *testing.T) {
	deep := `{"a":{"b":{"c":{"d":1}}}}` // four levels
	manyKeys := func(n int) string {
		var b strings.Builder
		b.WriteString("{")
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`"k`)
			b.WriteString(strings.Repeat("x", i%5))
			b.WriteString(string(rune('a' + i%26)))
			b.WriteString(string(rune('a' + (i/26)%26)))
			b.WriteString(`":1`)
		}
		b.WriteString("}")
		return b.String()
	}
	bad := map[string]string{
		"array root":      `[1,2]`,
		"scalar root":     `1`,
		"null value":      `{"a":null}`,
		"null in array":   `{"a":[null]}`,
		"nested array":    `{"a":[[1]]}`,
		"object in array": `{"a":[{"b":1}]}`,
		"too deep":        deep,
		"duplicate key":   `{"a":1,"a":2}`,
		"bad key":         `{"a b":1}`,
		"path-ish key":    `{"../x":1}`,
		"key too long":    `{"` + strings.Repeat("k", 33) + `":1}`,
		"long string":     `{"a":"` + strings.Repeat("x", PlayerMaxMetaString+1) + `"}`,
		"control char":    "{\"a\":\"x\u0000y\"}",
		"huge number":     `{"a":1e300}`,
		"long array":      `{"a":[` + strings.Repeat("1,", PlayerMaxMetaArray) + `1]}`,
		"too many keys":   manyKeys(PlayerMaxMetaKeys + 2),
		"trailing data":   `{"a":1} {"b":2}`,
		"truncated":       `{"a":1`,
		"oversize":        `{"a":"` + strings.Repeat("y", PlayerMaxMetaBytes) + `"}`,
		"not json":        `<script>`,
	}
	for name, doc := range bad {
		if _, err := ValidatePlayerMeta([]byte(doc)); err == nil {
			t.Errorf("%s: accepted %.60q", name, doc)
		}
	}
}

func TestPlayerMetaDoesNotRecurseOnHugeNesting(t *testing.T) {
	doc := strings.Repeat(`{"a":`, 5000) + `1` + strings.Repeat(`}`, 5000)
	if _, err := ValidatePlayerMeta([]byte(doc)); err == nil {
		t.Error("deeply nested meta accepted")
	}
}

func TestPlayerTagsAreNamespaced(t *testing.T) {
	tag, err := PlayerTag("fun")
	if err != nil || tag != "u:fun" {
		t.Errorf("PlayerTag = %q, %v", tag, err)
	}
	// A player cannot type their way into a staff tag: the prefix is applied, never checked.
	tag, _ = PlayerTag("featured")
	if tag != "u:featured" {
		t.Errorf("tag = %q", tag)
	}
	for _, bad := range []string{"", "has space", "../x", strings.Repeat("a", 64), "-lead", "a/b"} {
		if _, err := PlayerTag(bad); err == nil {
			t.Errorf("PlayerTag(%q) accepted", bad)
		}
	}
}

func TestVisibilityRequestNeverAllowsPublic(t *testing.T) {
	if ValidateVisibilityRequest(VisibilityPublic) == nil {
		t.Error("a player may not ask for public")
	}
	for _, ok := range []string{VisibilityParticipants, VisibilityPending} {
		if err := ValidateVisibilityRequest(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
}

func TestReleaseIDAndReasons(t *testing.T) {
	for _, bad := range []string{"", "0", "-1", "1.5", "abc", "99999999999999999999"} {
		if _, err := ParseReleaseID(bad); err == nil {
			t.Errorf("ParseReleaseID(%q) accepted", bad)
		}
	}
	if n, err := ParseReleaseID("42"); err != nil || n != 42 {
		t.Error("42")
	}
	if !ValidReason("cheating") || ValidReason("anything") {
		t.Error("report reasons are a closed set")
	}
}
