package scrub

import (
	"strings"
	"testing"
	"time"
)

// Names with spaces, shares, encodings and non-ASCII letters: each case names the person, and the person
// must not survive.
func TestTextRemovesNamesInTheHardForms(t *testing.T) {
	cases := []struct{ name, in, secret string }{
		{"windows name with a space", `at X in C:\Users\John Smith\src\a.cs:line 3`, "John"},
		{"windows name with two spaces", `C:\Users\Mary Ann Jones\AppData`, "Ann"},
		{"already cut at the space by an older client", `C:\Users\<user> Smith\x.cs`, "Smith"},
		{"UNC home share", `\\srv\home$\jsmith\docs\a.txt`, "jsmith"},
		{"UNC with a dotted server", `\\files.corp.example\users\jsmith\a`, "jsmith"},
		{"URL-encoded windows path", `file=C%3A%5CUsers%5Cjsmith%5Csave.dat`, "jsmith"},
		{"URL-encoded with an encoded space", `C%3A%5CUsers%5CJohn%20Smith%5Cx`, "Smith"},
		{"URL-encoded unix path", `path=%2Fhome%2Fjsmith%2Fx`, "jsmith"},
		{"removable media", `/run/media/jsmith/USB/saves/a`, "jsmith"},
		{"media mount", `/media/jsmith/disk/a`, "jsmith"},
		{"domain login", `login failed for CORP\jsmith at start`, "jsmith"},
		{"non-ASCII e-mail", `contact josé@example.com please`, "josé"},
		{"CJK e-mail", `連絡 田中@example.jp まで`, "田中"},
	}
	for _, c := range cases {
		if got := Text(c.in); strings.Contains(got, c.secret) {
			t.Errorf("%s: %q still holds %q in %q", c.name, c.in, c.secret, got)
		}
	}
}

func TestPlaceholdersAreNotRescrubbedIntoSomethingElse(t *testing.T) {
	in := `C:\Users\John Smith\a /home/bob/b \\srv\home$\jsmith\c CORP\jsmith josé@example.com`
	once := Text(in)
	if twice := Text(once); twice != once {
		t.Errorf("not idempotent:\n once %q\ntwice %q", once, twice)
	}
}

func TestNamesWithSpacesNeverSurvive(t *testing.T) {
	for _, name := range []string{"John Smith", "Mary Ann Jones", "Zoe the great", "player one"} {
		for _, in := range []string{`C:\Users\` + name + `\a`, `C:/Users/` + name + `/a`} {
			got := Text(in)
			for _, w := range strings.Fields(name) {
				if strings.Contains(got, w) {
					t.Errorf("Text(%q) = %q still holds %q", in, got, w)
				}
			}
		}
	}
}

// The scrub is a linear-time pass: a hostile 256 KiB log must finish within a fixed budget, asserted.
func TestTextTimeIsBoundedOnAdversarialInput(t *testing.T) {
	for name, in := range map[string]string{
		"digits and letters": strings.Repeat("a1", 130_000),
		"colons":             strings.Repeat(":", 260_000),
		"dotted":             strings.Repeat("1.", 130_000),
		"hex groups":         strings.Repeat("a:", 130_000),
		"home paths":         strings.Repeat(`C:\Users\`, 30_000),
		"at signs":           strings.Repeat("a@", 130_000),
		"domain slashes":     strings.Repeat(`AB\a`, 65_000),
		"unc":                strings.Repeat(`\\a\b\c`, 40_000),
	} {
		start := time.Now()
		_ = Text(in)
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("%s: %v for %d bytes", name, d, len(in))
		}
	}
}
