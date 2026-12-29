package version

import "testing"

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
		ok   bool
	}{
		{"1.4.2", "1.4.2", 0, true},
		{"1.4.3", "1.4.2", 1, true},
		{"1.10.0", "1.9.9", 1, true},
		{"1.4", "1.4.0", 0, true},
		{"2", "1.99.99", 1, true},
		{"v1.4.2", "1.4.2", 0, true},
		{"1.4.2-beta.1", "1.4.2", 0, true},
		{"1.4.2+meta7", "1.4.1", 1, true},
		{"1.4.2.5", "1.4.2.4", 1, true},
		{"1.0.0", "1.0.1", -1, true},
		{"abc", "1.0.0", 0, false},
		{"", "1.0.0", 0, false},
		{"1.0.0", "-", 0, false},
	}
	for _, c := range cases {
		got, ok := Compare(c.a, c.b)
		if got != c.want || ok != c.ok {
			t.Errorf("Compare(%q, %q) = %d, %v; want %d, %v", c.a, c.b, got, ok, c.want, c.ok)
		}
	}
}

func TestParseIsBounded(t *testing.T) {
	p, ok := Parse("1.2.3.4.5.6.7.8.9.10")
	if !ok || len(p) != maxParts {
		t.Errorf("got %v, %v", p, ok)
	}
	if _, ok := Parse("99999999999999999999.1"); ok {
		t.Error("an overflowing number must not parse")
	}
}

func TestReopens(t *testing.T) {
	cases := []struct {
		reported, resolvedIn string
		inclusive, want      bool
	}{
		// Resolved "as of the last version that had it" (1.4.2): only a newer client reopens it.
		{"1.4.2", "1.4.2", false, false},
		{"1.4.1", "1.4.2", false, false},
		{"1.4.3", "1.4.2", false, true},
		// Resolved with a fix that shipped in 1.4.3: a report from 1.4.3 or newer is a regression.
		{"1.4.2", "1.4.3", true, false},
		{"1.4.3", "1.4.3", true, true},
		{"1.5.0", "1.4.3", true, true},
		// Not comparable: never reopens.
		{"nightly", "1.4.3", true, false},
		{"1.4.3", "nightly", false, false},
	}
	for _, c := range cases {
		if got := Reopens(c.reported, c.resolvedIn, c.inclusive); got != c.want {
			t.Errorf("Reopens(%q, %q, %v) = %v, want %v", c.reported, c.resolvedIn, c.inclusive, got, c.want)
		}
	}
}

func TestPolicyKnown(t *testing.T) {
	p, err := NewPolicy("", "1.5.0")
	if err != nil {
		t.Fatal(err)
	}
	for v, want := range map[string]bool{
		"1.4.2": true, "1.5.0": true, "1.5.0-beta.1": true, "0.9": true,
		"1.5.1": false, "99999": false, "999.0.0": false, "1.2.3.4.5": false, "": false, "nightly": false,
		"1.0.0 ": false, "12345.0.0": false,
	} {
		if got := p.Known(v); got != want {
			t.Errorf("Known(%q) = %v, want %v", v, got, want)
		}
	}
	open, _ := NewPolicy("", "")
	if !open.Known("500.0.0") || open.Known("99999") {
		t.Error("with no newest bound only the shape applies")
	}
	if _, err := NewPolicy("(", ""); err == nil {
		t.Error("a bad pattern was accepted")
	}
	if _, err := NewPolicy("", "latest"); err == nil {
		t.Error("a bad newest version was accepted")
	}
}
