package scrub

import (
	"strings"
	"testing"
	"time"
)

func TestTextReplacesPersonalData(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"windows home", `at Game.Run() in C:\Users\bob\src\Game.cs:line 42`, `at Game.Run() in C:\Users\<user>\src\Game.cs:line 42`},
		{"windows home with a space in the name", `C:/Users/Alice Smith/AppData/x.log`, `C:/Users/<user>/AppData/x.log`},
		{"windows home doubled backslashes", `C:\\Users\\bob\\x.cs`, `C:\\Users\\<user>\\x.cs`},
		{"windows home lowercase drive", `d:\users\bob\x`, `d:\users\<user>\x`},
		{"unc style prefix", `\\?\C:\Users\bob\x`, `\\?\C:\Users\<user>\x`},
		{"documents and settings", `C:\Documents and Settings\bob\x`, `C:\Documents and Settings\<user>\x`},
		{"linux home", `/home/bob/.local/share/game/log.txt`, `/home/<user>/.local/share/game/log.txt`},
		{"macos home", `/Users/bob/Library/Logs/x`, `/Users/<user>/Library/Logs/x`},
		{"file url", `file:///C:/Users/bob/x.cs`, `file:///C:/Users/<user>/x.cs`},
		{"email", `contact bob.smith+game@example.co.uk now`, `contact <email> now`},
		{"ipv4", `connect to 203.0.113.7:7777 failed`, `connect to <ip>:7777 failed`},
		{"ipv6 full", `peer 2001:0db8:85a3:0000:0000:8a2e:0370:7334 closed`, `peer <ip> closed`},
		{"ipv6 compressed", `peer 2001:db8::1 closed`, `peer <ip> closed`},
		{"jwt", `auth eyJhbGciOiJFZERTQSJ9.eyJzdWIiOiJhYmMifQ.c2lnbmF0dXJl end`, `auth <token> end`},
		{"bearer", `Authorization: Bearer abcdef0123456789abcdef`, `Authorization: <redacted> <redacted>`},
		{"password assignment", `login password=hunter2 failed`, `login password=<redacted> failed`},
		{"api key", `api_key: sk-123456`, `api_key: <redacted>`},
		{"long token", `session 9f8e7d6c5b4a39281706f5e4d3c2b1a0 ok`, `session <token> ok`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Text(c.in); got != c.want {
				t.Errorf("Text(%q)\n got %q\nwant %q", c.in, got, c.want)
			}
		})
	}
}

func TestTextLeavesOrdinaryStuffAlone(t *testing.T) {
	for _, in := range []string{
		"System.NullReferenceException: Object reference not set to an instance of an object.",
		"Game.Foo.Bar(Int32 x) at 12:30:45",
		"loaded level 3 in 1.25 s",
		"SomeVeryLongClassNameWithoutAnyDigitsAtAllInIt.Method",
		"version 1.4.2",
		"",
	} {
		if got := Text(in); got != in {
			t.Errorf("Text(%q) changed it to %q", in, got)
		}
	}
}

func TestLabelKeepsVersionsButScrubsPaths(t *testing.T) {
	if got := Label("Windows 10.0.19045.0"); got != "Windows 10.0.19045.0" {
		t.Errorf("a 4-part OS version was mangled: %q", got)
	}
	if got := Label(`NVIDIA GeForce RTX 3060 (C:\Users\bob\driver)`); strings.Contains(got, "bob") {
		t.Errorf("a path in a label was not scrubbed: %q", got)
	}
}

func TestTextIsIdempotent(t *testing.T) {
	in := `C:\Users\bob\x.cs mail bob@example.com 10.1.2.3 /home/bob/y password=abc`
	once := Text(in)
	if twice := Text(once); twice != once {
		t.Errorf("scrubbing twice changed the result:\n once %q\ntwice %q", once, twice)
	}
}

func TestTextNeverLeavesTheUserName(t *testing.T) {
	for _, name := range []string{"bob", "x", "Zoe_the_great", "player.one"} {
		for _, in := range []string{`C:\Users\` + name + `\a`, `/home/` + name + `/a`, `/Users/` + name + `/a`} {
			if got := Text(in); strings.Contains(got, name) && name != "x" {
				t.Errorf("Text(%q) = %q still holds the name", in, got)
			}
		}
	}
}

func TestControlHandling(t *testing.T) {
	if !ControlFree("line one\nline two\ttabbed\r\n") {
		t.Error("newline, tab and carriage return should be allowed in free text")
	}
	for _, bad := range []string{"a\x00b", "a\x1bb", "a\x7fb", "a\u0085b", "\xff\xfe"} {
		if ControlFree(bad) {
			t.Errorf("ControlFree(%q) accepted it", bad)
		}
	}
	if Strict("a\nb") || Strict("a\tb") {
		t.Error("Strict must refuse newlines and tabs")
	}
	if got := SanitizeLog("ok\x1b[31mred\x00\xff\n"); strings.ContainsAny(got, "\x1b\x00") || !strings.Contains(got, "red") || !strings.HasSuffix(got, "\n") {
		t.Errorf("SanitizeLog = %q", got)
	}
}

// A log is hostile input too: pathological repetition must not take noticeable time.
func TestTextIsFastOnAdversarialInput(t *testing.T) {
	for _, in := range []string{
		strings.Repeat("a1", 130_000),
		strings.Repeat(":", 260_000),
		strings.Repeat("1.", 130_000),
		strings.Repeat("a:", 130_000),
		strings.Repeat(`C:\Users\`, 30_000),
		strings.Repeat("a@", 130_000),
	} {
		start := time.Now()
		_ = Text(in)
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("%d bytes took %v", len(in), d)
		}
	}
}
