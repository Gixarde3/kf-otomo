package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/session/internal/authclient"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

type fakeLinked struct {
	list  []authclient.LinkedAccount
	err   error
	asked []string
}

func (f *fakeLinked) LinkedAccounts(_ context.Context, playerID string) ([]authclient.LinkedAccount, error) {
	f.asked = append(f.asked, playerID)
	return f.list, f.err
}

// design/21 §9: the staff player detail gains linked_accounts, read from Auth for
// that player. It is an added field: every field the admin UI already reads is still there.
// When Auth answers, the list is passed through; "none" is an empty list; when Auth cannot be
// asked, or Session has no reader configured, the field is null and the rest of the detail
// is served unchanged.
func TestGetPlayerListsLinkedAccounts(t *testing.T) {
	hint := "76561197960287930"
	fa := &fakeAdmin{profiles: []store.Profile{{PlayerID: testPlayer, DisplayName: "Tanuki", Discriminator: 4417}}}
	path := "/players/" + testPlayer.String()
	detail := func(h *Handlers) map[string]any {
		t.Helper()
		rec := staffCall(t, h, http.MethodGet, "/players/{id}", path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /players/{id} = %d %s", rec.Code, rec.Body)
		}
		var got map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"player_id", "display_name", "discriminator", "created_at", "name_changed_at",
			"ext", "status", "last_seen_at", "session_started_at", "party", "match", "client_release"} {
			if _, ok := got[field]; !ok {
				t.Errorf("the detail lost %s", field)
			}
		}
		return got
	}

	reader := &fakeLinked{list: []authclient.LinkedAccount{
		{Method: "device", LinkedAt: "2026-11-02T08:14:03Z"},
		{Method: "steam", LinkedAt: "2026-11-17T09:31:40Z", DisplayHint: &hint},
	}}
	got := detail(&Handlers{Admin: fa, Presence: &fakePresence{}, LinkedAccounts: reader})
	linked, ok := got["linked_accounts"].([]any)
	if !ok || len(linked) != 2 {
		t.Fatalf("linked_accounts = %v", got["linked_accounts"])
	}
	steam, _ := linked[1].(map[string]any)
	if steam["method"] != "steam" || steam["display_hint"] != hint || steam["linked_at"] != "2026-11-17T09:31:40Z" {
		t.Errorf("the Steam row = %v", steam)
	}
	if device, _ := linked[0].(map[string]any); device["display_hint"] != nil || device["last_login_at"] != nil {
		t.Errorf("the device row = %v, want a null hint and last_login_at", device)
	}
	if len(reader.asked) != 1 || reader.asked[0] != testPlayer.String() {
		t.Errorf("Auth was asked about %v, want only %s", reader.asked, testPlayer)
	}

	none := detail(&Handlers{Admin: fa, Presence: &fakePresence{}, LinkedAccounts: &fakeLinked{list: []authclient.LinkedAccount{}}})
	if list, ok := none["linked_accounts"].([]any); !ok || len(list) != 0 {
		t.Errorf("an account with nothing linked = %v, want []", none["linked_accounts"])
	}

	for name, h := range map[string]*Handlers{
		"Auth failing": {Admin: fa, Presence: &fakePresence{}, LinkedAccounts: &fakeLinked{err: errors.New("auth: timeout")}},
		"no reader":    {Admin: fa, Presence: &fakePresence{}},
	} {
		got := detail(h)
		if v, present := got["linked_accounts"]; !present || v != nil {
			t.Errorf("%s: linked_accounts = %v (present %v), want null", name, v, present)
		}
		if got["display_name"] != "Tanuki" {
			t.Errorf("%s: the rest of the detail changed: %v", name, got)
		}
	}
}

// The linked accounts never carry anything but the method, the times and the hint: no
// external_id, so a device's stored HMAC can never reach a staff screen.
func TestGetPlayerLinkedAccountsCarryNoExternalID(t *testing.T) {
	fa := &fakeAdmin{profiles: []store.Profile{{PlayerID: testPlayer, DisplayName: "Tanuki", Discriminator: 4417}}}
	h := &Handlers{Admin: fa, Presence: &fakePresence{}, LinkedAccounts: &fakeLinked{list: []authclient.LinkedAccount{{Method: "device", LinkedAt: "2026-11-02T08:14:03Z"}}}}
	rec := staffCall(t, h, http.MethodGet, "/players/{id}", "/players/"+testPlayer.String(), "")
	if strings.Contains(rec.Body.String(), "external_id") {
		t.Errorf("the detail carries an external_id: %s", rec.Body)
	}
}
