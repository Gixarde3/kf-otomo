package clientgate

import (
	"encoding/json"
	"strings"
	"testing"
)

const validBlock = `{"latest_version":"1.4.2","min_version":{"default":"1.4.0","windows":"1.4.0","ios":"1.3.9"},
 "launcher":"custom","action":{"type":"url","url":"https://downloads.example.com/game"},
 "message":{"default":"This build is no longer supported. Update to 1.4.0 or newer.","ja":"更新してください。"},
 "support_url":"https://support.example.com","store_links":{"ios":"https://apps.example.com/app/id0"},"steam_appid":null}`

func mutate(t *testing.T, edit func(m map[string]any)) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(validBlock), &m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	raw, _ := json.Marshal(m)
	return raw
}

func TestValidateAcceptsTheSpecExample(t *testing.T) {
	cu, fe := Validate(json.RawMessage(validBlock))
	if fe != nil {
		t.Fatalf("Validate: %v", fe)
	}
	if cu.MinVersion["ios"] != "1.3.9" || cu.Action.URL == "" {
		t.Fatalf("block = %+v", cu)
	}
}

func TestValidateNamesTheFailingField(t *testing.T) {
	for want, edit := range map[string]func(m map[string]any){
		"client_update.action.url":          func(m map[string]any) { m["action"] = map[string]any{"type": "url", "url": "http://x.example"} },
		"client_update.action.type":         func(m map[string]any) { m["action"] = map[string]any{"type": "teleport"} },
		"client_update.latest_version":      func(m map[string]any) { m["latest_version"] = "1.4" },
		"client_update.min_version.default": func(m map[string]any) { m["min_version"] = map[string]any{"windows": "1.0.0"} },
		"client_update.min_version.windows": func(m map[string]any) { m["min_version"] = map[string]any{"default": "1.0.0", "windows": "9.0.0"} },
		"client_update.min_version.xbox":    func(m map[string]any) { m["min_version"] = map[string]any{"default": "1.0.0", "xbox": "1.0.0"} },
		"client_update.launcher":            func(m map[string]any) { m["launcher"] = "itch" },
		"client_update.message.default":     func(m map[string]any) { m["message"] = map[string]any{"ja": "x"} },
		"client_update.message.ja": func(m map[string]any) {
			m["message"] = map[string]any{"default": "x", "ja": strings.Repeat("あ", 501)}
		},
		"client_update.message.not a tag": func(m map[string]any) { m["message"] = map[string]any{"default": "x", "not a tag": "y"} },
		"client_update.support_url":       func(m map[string]any) { m["support_url"] = "ftp://support.example.com" },
		"client_update.store_links.ios": func(m map[string]any) {
			m["store_links"] = map[string]any{"ios": "https://" + strings.Repeat("a", 2048)}
		},
		"client_update.steam_appid": func(m map[string]any) { m["action"] = map[string]any{"type": "steam"} },
		"client_update.store_links": func(m map[string]any) {
			m["action"] = map[string]any{"type": "store"}
			m["store_links"] = map[string]any{}
		},
		"client_update": func(m map[string]any) { m["surprise"] = true },
	} {
		t.Run(want, func(t *testing.T) {
			_, fe := Validate(mutate(t, edit))
			if fe == nil || fe.Field != want {
				t.Fatalf("FieldError = %+v, want field %q", fe, want)
			}
		})
	}
}

func TestCompareIsNumeric(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{{"1.10.0", "1.9.9", 1}, {"1.4.0", "1.4.0", 0}, {"0.9.12", "1.0.0", -1}} {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func policy(t *testing.T) *Policy {
	t.Helper()
	cu, fe := Validate(json.RawMessage(validBlock))
	if fe != nil {
		t.Fatal(fe)
	}
	return &Policy{Channel: "live", ReleaseID: 42, MinClientVersion: "1.4.0", ClientUpdate: cu}
}

func TestDecide(t *testing.T) {
	p := policy(t)
	for _, c := range []struct {
		name   string
		p      *Policy
		f      Facts
		result string
		min    string
	}{
		{"unarmed enforcer", nil, Facts{Version: "0.0.1"}, ResultUnchecked, ""},
		{"current on windows", p, Facts{Version: "1.4.0", Platform: "windows"}, ResultCurrent, "1.4.0"},
		{"old on windows", p, Facts{Version: "1.3.9", Platform: "windows"}, ResultOutdated, "1.4.0"},
		{"ios has its own minimum", p, Facts{Version: "1.3.9", Platform: "iOS"}, ResultCurrent, "1.3.9"},
		{"unknown platform is default", p, Facts{Version: "1.3.9", Platform: "switch"}, ResultOutdated, "1.4.0"},
		{"no version header", p, Facts{Platform: "windows"}, ResultMissing, "1.4.0"},
		{"unparsable version counts as outdated", p, Facts{Version: "latest"}, ResultInvalid, "1.4.0"},
		{"no block, min_client_version gates default (R11)", &Policy{ReleaseID: 1, MinClientVersion: "2.0.0"}, Facts{Version: "1.9.0", Platform: "linux"}, ResultOutdated, "2.0.0"},
		{"no block, no minimum is no gate", &Policy{ReleaseID: 1}, Facts{}, ResultCurrent, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := Decide(c.p, c.f)
			if d.Result != c.result || d.Minimum != c.min {
				t.Fatalf("Decide = %+v, want result %s minimum %q", d, c.result, c.min)
			}
		})
	}
}

// TestRenderIsTheSpecBody pins the 426 details byte for byte. Session and Auth send this
// body and Config's preview shows it; the copies are drift-checked, so this one golden
// value is what makes the preview equal what a blocked player receives.
func TestRenderIsTheSpecBody(t *testing.T) {
	p := policy(t)
	f := Facts{Version: "1.3.8", Platform: "windows", Locale: "fr;q=0.9, ja"}
	out := Render(Decide(p, f), p, f)
	got, _ := json.Marshal(out.Details)
	want := `{"reason":"below_minimum","platform":"windows","have":"1.3.8","minimum":"1.4.0","latest":"1.4.2","release_id":42,` +
		`"client_update":{"latest_version":"1.4.2","min_version":{"default":"1.4.0","ios":"1.3.9","windows":"1.4.0"},` +
		`"launcher":"custom","action":{"type":"url","url":"https://downloads.example.com/game"},` +
		`"message":{"default":"This build is no longer supported. Update to 1.4.0 or newer.","ja":"更新してください。"},` +
		`"support_url":"https://support.example.com","store_links":{"ios":"https://apps.example.com/app/id0"},"steam_appid":null}}`
	if string(got) != want {
		t.Fatalf("details =\n%s\nwant\n%s", got, want)
	}
	if out.Message != "更新してください。" || out.Unmapped {
		t.Fatalf("message %q unmapped %v", out.Message, out.Unmapped)
	}
}

func TestRenderStoreWithoutALinkFallsBackToNone(t *testing.T) {
	p := policy(t)
	p.ClientUpdate.Action = Action{Type: "store"}
	out := Render(Decide(p, Facts{Version: "1.0.0", Platform: "windows"}), p, Facts{})
	if out.Details.ClientUpdate.Action.Type != "none" || !out.Unmapped {
		t.Fatalf("action %+v unmapped %v, want none and counted", out.Details.ClientUpdate.Action, out.Unmapped)
	}
	if p.ClientUpdate.Action.Type != "store" {
		t.Fatal("Render changed the held policy")
	}
	ios := Render(Decide(p, Facts{Version: "1.0.0", Platform: "ios"}), p, Facts{})
	if ios.Details.ClientUpdate.Action.Type != "store" || ios.Unmapped {
		t.Fatalf("ios has a link: action %+v", ios.Details.ClientUpdate.Action)
	}
}

func TestRenderWithoutABlockStillSaysWhatToDo(t *testing.T) {
	p := &Policy{ReleaseID: 7, MinClientVersion: "2.0.0"}
	out := Render(Decide(p, Facts{Version: "1.0.0"}), p, Facts{})
	if out.Details.ClientUpdate != nil || out.Details.Minimum != "2.0.0" || !strings.Contains(out.Message, "2.0.0") {
		t.Fatalf("out = %+v", out)
	}
}

func TestLocaliseFallsBackToDefault(t *testing.T) {
	m := map[string]string{"default": "d", "ja": "j", "pt-BR": "p"}
	for header, want := range map[string]string{"": "d", "de": "d", "ja-JP": "j", "pt-br": "p", "de, ja;q=0.1": "j", "ja;q=0": "d"} {
		if got := Localise(m, header); got != want {
			t.Errorf("Localise(%q) = %q, want %q", header, got, want)
		}
	}
}

func TestRaisesAndChangesVersions(t *testing.T) {
	p := policy(t).ClientUpdate
	higher := *p
	higher.MinVersion = map[string]string{"default": "1.4.0", "windows": "1.4.1", "ios": "1.3.9"}
	if !Raises(p, "1.4.0", &higher, "1.4.0") || Raises(&higher, "1.4.0", p, "1.4.0") {
		t.Fatal("raising windows to 1.4.1 must count as raising, and lowering it must not")
	}
	if !Raises(nil, "1.0.0", p, "1.4.0") {
		t.Fatal("adding a block above the old default minimum raises it")
	}
	msg := *p
	msg.Message = map[string]string{"default": "new words"}
	if ChangesVersions(p, &msg) || !ChangesVersions(p, &higher) || !ChangesVersions(nil, p) {
		t.Fatal("ChangesVersions must ignore the message and see a minimum change")
	}
}

func TestParseModeRejectsAnythingElse(t *testing.T) {
	for raw, want := range map[string]Mode{"": ModeOff, "off": ModeOff, "WARN": ModeWarn, "enforce": ModeEnforce} {
		if m, err := ParseMode(raw); err != nil || m != want {
			t.Errorf("ParseMode(%q) = %q, %v", raw, m, err)
		}
	}
	if _, err := ParseMode("on"); err == nil {
		t.Error("ParseMode accepted on")
	}
}

// TestPreviewIDNamesExactlyWhatWasPreviewed: Config's preview and ops's mint it and
// Config's publish checks it (06-admin-webui §7.6), so it must change with the block, the
// minimum and the base release, and only with them. The constant pins the formula Config
// has used since #197, so a preview minted before this moved still matches.
func TestPreviewIDNamesExactlyWhatWasPreviewed(t *testing.T) {
	cu, fe := Validate(json.RawMessage(validBlock))
	if fe != nil {
		t.Fatal(fe)
	}
	id := PreviewID(cu, "1.4.0", 42)
	if !strings.HasPrefix(id, "sha256:") || len(id) != len("sha256:")+64 || id != PreviewID(cu, "1.4.0", 42) {
		t.Fatalf("id %q", id)
	}
	other, _ := Validate(mutate(t, func(m map[string]any) { m["latest_version"] = "1.4.3" }))
	for name, got := range map[string]string{
		"another block":   PreviewID(other, "1.4.0", 42),
		"another minimum": PreviewID(cu, "1.4.1", 42),
		"another base":    PreviewID(cu, "1.4.0", 43),
		"no block":        PreviewID(nil, "1.4.0", 42),
	} {
		if got == id {
			t.Errorf("%s gives the same id", name)
		}
	}
	// sha256("\n\n7"): no block, no minimum, base release 7.
	if got := PreviewID(nil, "", 7); got != "sha256:5c7923d1f9745303c3ab718f2f8fdac0636ea915870c5845f5cab7d34a7a8715" {
		t.Errorf("PreviewID(nil, \"\", 7) = %s: the formula changed", got)
	}
}
