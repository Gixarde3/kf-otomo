package otomo_test

import (
	"encoding/json"
	"strings"
	"testing"
)

const testGate = `{"latest_version":"1.0.0","min_version":{"default":"1.0.0"},"launcher":"custom",` +
	`"action":{"type":"url","url":"https://downloads.example.com/game"},"message":{"default":"Update to keep playing."},` +
	`"support_url":null,"store_links":{},"steam_appid":null}`

// stageHead gives the staging head a content pack and an update gate, as a channel that
// players run on has.
func stageHead(t *testing.T, h *harness) {
	t.Helper()
	var gate any
	if err := json.Unmarshal([]byte(testGate), &gate); err != nil {
		t.Fatal(err)
	}
	head := h.srv.Releases["staging"][len(h.srv.Releases["staging"])-1]
	packs := []any{map[string]any{"name": "levels.pck", "sha256": strings.Repeat("ab", 32)}}
	m := head["manifest"].(map[string]any)
	m["packs"], m["assets"], m["client_update"] = packs, packs, gate
	head["client_update"] = gate
}

// A publish is a whole snapshot, so it must carry what the head carries: its packs and
// its update gate. The head is read with its manifests (Config sends them only when
// asked), and the gate is never dropped as a side effect.
func TestPublishCarriesTheHeadsPacksAndUpdateGate(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	stageHead(t, h)

	exit, env := h.run("config", "releases", "publish", "--channel", "staging", "--env", "staging")
	if exit != 0 {
		t.Fatalf("publish exit %d %+v", exit, env.Error)
	}
	w := h.srv.Writes()
	if len(w) != 1 {
		t.Fatalf("writes %+v", w)
	}
	body := w[0].Body
	packs, _ := body["packs"].([]any)
	if len(packs) != 1 || packs[0].(map[string]any)["sha256"] != strings.Repeat("ab", 32) {
		t.Errorf("the publish dropped the head's pack: %v", body["packs"])
	}
	cu, _ := body["client_update"].(map[string]any)
	if cu == nil || cu["latest_version"] != "1.0.0" {
		t.Errorf("the publish dropped the head's update gate: %v", body["client_update"])
	}
	if _, set := body["confirm_removals"]; set {
		t.Errorf("a release that removes nothing sent confirm_removals: %v", body)
	}
	asked := false
	for _, c := range h.srv.Calls {
		if strings.HasSuffix(c.Path, "/channels/staging/releases") && c.Method == "GET" {
			asked = asked || strings.Contains(c.Query, "include=manifests")
		}
	}
	if !asked {
		t.Error("the head was read without include=manifests")
	}
}

// A Config that does not send the head's manifest must not be read as "the head carries
// nothing": that is the release that deletes every player's content.
func TestPublishRefusesAHeadWithoutItsManifest(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	stageHead(t, h)
	h.srv.NoManifests = true

	exit, env := h.run("config", "releases", "publish", "--channel", "staging", "--env", "staging")
	if exit == 0 || env.Error == nil || !strings.Contains(env.Error.Message, "did not send the manifest") {
		t.Fatalf("exit %d %+v, want a refusal naming the missing manifest", exit, env.Error)
	}
	if n := len(h.srv.Writes()); n != 0 {
		t.Fatalf("sent %d writes", n)
	}
}

// The minimum stays the gate's while the release keeps the gate, and --confirm_removals
// passes through to Config only when given.
func TestPublishGateMinimumAndRemovalFlag(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	stageHead(t, h)

	exit, env := h.run("config", "releases", "publish", "--channel", "staging", "--env", "staging", "--min_client_version", "2.0.0")
	if exit == 0 || env.Error == nil || env.Error.Code != "usage" || !strings.Contains(env.Error.Message, "update gate") {
		t.Fatalf("exit %d %+v, want a usage error about the gate's minimum", exit, env.Error)
	}

	exit, env = h.run("config", "releases", "publish", "--channel", "staging", "--env", "staging", "--confirm_removals")
	if exit != 0 {
		t.Fatalf("publish exit %d %+v", exit, env.Error)
	}
	w := h.srv.Writes()
	if len(w) != 1 || w[0].Body["confirm_removals"] != true {
		t.Errorf("writes %+v, want confirm_removals true", w)
	}
}
