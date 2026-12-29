package fingerprint

import "testing"

func TestNormalizeFrame(t *testing.T) {
	cases := []struct{ in, want string }{
		{`at Game.Foo.Bar(Int32 x, String y) in C:\Users\bob\src\Foo.cs:line 42`, `Game.Foo.Bar`},
		{`Game.Foo.Bar() in /home/ci/build/Foo.cs:line 7`, `Game.Foo.Bar`},
		{`at Game.Foo.Bar() [0x0001a] in <abc123>:0`, `Game.Foo.Bar`},
		{`Game.Foo.Bar+0x1a`, `Game.Foo.Bar`},
		{`ntdll.dll!RtlUserThreadStart+0x21`, `ntdll.dll!RtlUserThreadStart`},
		{`Game.Foo.Bar (at res://scripts/Foo.cs:12)`, `Game.Foo.Bar`},
		{`Game.Util.Map` + "`2" + `<Int32, List<String>>.Get(Int32 k)`, `Game.Util.Map<>.Get`},
		{`Game.Foo.<Load>d__12.MoveNext()`, `Game.Foo.Load.MoveNext`},
		{`Game.Foo.<>c__DisplayClass4_0.<Tick>b__1()`, `Game.Foo.DisplayClass.Tick.lambda`},
		{`Game.Foo.<>c.<Tick>b__3_0(Object o)`, `Game.Foo.c.Tick.lambda`},
		{`Game.Foo.<Run>g__Helper|5_0(Int32 x)`, `Game.Foo.Run.Helper`},
		{`  at   Game.Foo.Bar()  `, `Game.Foo.Bar`},
	}
	for _, c := range cases {
		if got := NormalizeFrame(c.in); got != c.want {
			t.Errorf("NormalizeFrame(%q)\n got %q\nwant %q", c.in, got, c.want)
		}
	}
}

// Two machines, two builds, two usernames: one bug, one fingerprint.
func TestSameBugSameFingerprint(t *testing.T) {
	a := Of("System.NullReferenceException", []string{
		`at System.Collections.Generic.Dictionary` + "`2" + `.FindEntry(TKey key)`,
		`at Game.Inventory.Slot.Equip(Item item) in C:\Users\bob\proj\Slot.cs:line 88`,
		`at Game.UI.Menu.<OnClick>b__4_0() in C:\Users\bob\proj\Menu.cs:line 10`,
		`at Godot.Callable.Call()`,
	})
	b := Of("System.NullReferenceException", []string{
		`at System.Collections.Generic.Dictionary` + "`2" + `.FindEntry(TKey key)`,
		`at Game.Inventory.Slot.Equip(Item item) in /home/alice/build/Slot.cs:line 91`,
		`at Game.UI.Menu.<OnClick>b__7_2() in /home/alice/build/Menu.cs:line 12`,
		`at Godot.Callable.Call()`,
	})
	if a.Fingerprint != b.Fingerprint {
		t.Fatalf("fingerprints differ:\n a %v\n b %v", a.Frames, b.Frames)
	}
	if len(a.Fingerprint) != 64 {
		t.Fatalf("fingerprint is %d chars, want 64 hex", len(a.Fingerprint))
	}
}

func TestDifferentBugsDifferentFingerprints(t *testing.T) {
	base := []string{`at Game.Inventory.Slot.Equip()`, `at Game.UI.Menu.Click()`}
	if Of("System.NullReferenceException", base).Fingerprint == Of("System.InvalidOperationException", base).Fingerprint {
		t.Error("different exception types must not group")
	}
	other := []string{`at Game.Inventory.Slot.Unequip()`, `at Game.UI.Menu.Click()`}
	if Of("T", base).Fingerprint == Of("T", other).Fingerprint {
		t.Error("different top frames must not group")
	}
}

func TestOnlyTheTopFiveInAppFramesCount(t *testing.T) {
	frames := []string{`at System.Foo()`, `at Microsoft.Bar()`}
	for _, n := range []string{"A", "B", "C", "D", "E"} {
		frames = append(frames, "at Game."+n+"()")
	}
	short := Of("T", frames)
	if len(short.Frames) != TopFrames {
		t.Fatalf("used %d frames, want %d: %v", len(short.Frames), TopFrames, short.Frames)
	}
	// Frames below the fifth in-app frame, and runtime frames anywhere, do not change the answer.
	long := Of("T", append(append([]string{`at Mono.X()`}, frames...), `at Game.Deep.Recursion()`, `at Game.Deeper()`))
	if short.Fingerprint != long.Fingerprint {
		t.Error("frames beyond the top five in-app frames changed the fingerprint")
	}
	for _, f := range short.Frames {
		if !InApp(f) {
			t.Errorf("a runtime frame was used: %q", f)
		}
	}
}

func TestFallsBackWhenNothingIsInApp(t *testing.T) {
	r := Of("Native", []string{`ntdll.dll!A+0x10`, `kernel32.dll!B+0x20`})
	if len(r.Frames) != 2 || r.Fingerprint == "" {
		t.Fatalf("got %+v", r)
	}
	if Of("dirty_shutdown", nil).Fingerprint == "" {
		t.Error("a report with no frames must still have a fingerprint")
	}
	if Of("dirty_shutdown", nil).Fingerprint != Of("dirty_shutdown", []string{}).Fingerprint {
		t.Error("nil and empty frames must group together")
	}
}

func TestNormalizeTypeDropsGenerics(t *testing.T) {
	if got := NormalizeType("Game.Result`1<System.Int32>"); got != "Game.Result<>" {
		t.Errorf("got %q", got)
	}
}
