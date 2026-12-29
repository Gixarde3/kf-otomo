package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

var (
	savedPlayer   = uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789f1")
	unsavedPlayer = uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789f2")
	noProfileID   = uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789f3")
)

// internalLoadoutHandlers has profiles for savedPlayer and unsavedPlayer, and a saved
// loadout for savedPlayer only.
func internalLoadoutHandlers(t *testing.T) (*Handlers, *memLoadouts, *fakeLoadoutRules) {
	t.Helper()
	h, mem, rules := loadoutHandlers()
	f := newFakeProfiles()
	for _, id := range []uuid.UUID{savedPlayer, unsavedPlayer} {
		f.profiles[id] = store.Profile{PlayerID: id, DisplayName: "Tanuki", Ext: []byte(`{}`)}
	}
	h.Profiles = f
	if _, err := mem.PutLive(t.Context(), savedPlayer, 1, 0, []byte(sampleLoadout), 0); err != nil {
		t.Fatal(err)
	}
	return h, mem, rules
}

func doPlayerLoadout(h *Handlers, id string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/internal/session/players/"+id+"/loadout", nil)
	req.SetPathValue("player_id", id)
	rec := httptest.NewRecorder()
	h.PlayerLoadout(rec, req)
	return rec
}

func doPlayerLoadouts(h *Handlers, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/internal/session/players/loadouts", strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.PlayerLoadouts(rec, req)
	return rec
}

func TestPlayerLoadoutAnswersWhatTheOwnReadAnswers(t *testing.T) {
	h, mem, _ := internalLoadoutHandlers(t)
	seeded := mem.puts
	rec := doPlayerLoadout(h, savedPlayer.String())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body)
	}
	own := loadoutCall(t, h, savedPlayer, http.MethodGet, "", "")
	if rec.Body.String() != own.Body.String() {
		t.Errorf("internal body %s\nown body      %s", rec.Body, own.Body)
	}
	if got := revisionOf(t, rec.Body.Bytes()); got != 1 {
		t.Errorf("revision = %d, want 1", got)
	}
	if rec.Header().Get("ETag") != `"1"` || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers = %v", rec.Header())
	}
	if !strings.Contains(rec.Body.String(), `"schema_version":1`) || !strings.Contains(rec.Body.String(), `"primary":"short_bow"`) {
		t.Errorf("body lacks the schema version or the document: %s", rec.Body)
	}
	if mem.puts != seeded {
		t.Errorf("the read wrote: %d puts", mem.puts-seeded)
	}
}

// The read goes through the LoadoutStore (loadoutcache.Repo in a running service, Valkey in
// front of Postgres), with the version and lifetime the rules name, and never past it.
func TestPlayerLoadoutReadsThroughTheStoreWithTheRulesLifetime(t *testing.T) {
	h, mem, rules := internalLoadoutHandlers(t)
	rules.lifetime = time.Hour
	mem.lifetimes = nil
	if rec := doPlayerLoadout(h, savedPlayer.String()); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if mem.gotID != savedPlayer || len(mem.lifetimes) != 1 || mem.lifetimes[0] != time.Hour {
		t.Errorf("GetLive saw player %s lifetimes %v, want %s [1h]", mem.gotID, mem.lifetimes, savedPlayer)
	}
}

func TestPlayerLoadoutExpiryReadsAsAbsent(t *testing.T) {
	h, mem, rules := internalLoadoutHandlers(t)
	rules.lifetime = time.Hour
	mem.now = mem.now.Add(2 * time.Hour)
	rec := doPlayerLoadout(h, savedPlayer.String())
	if rec.Code != http.StatusNotFound || errCode(t, rec) != "loadout_not_found" {
		t.Errorf("expired: %d %s", rec.Code, rec.Body)
	}
	if len(mem.rows) != 1 {
		t.Errorf("the read deleted the expired loadout")
	}
}

func TestPlayerLoadoutErrors(t *testing.T) {
	h, _, _ := internalLoadoutHandlers(t)
	for _, tc := range []struct {
		name, id, code string
		status         int
	}{
		{"no loadout saved", unsavedPlayer.String(), "loadout_not_found", http.StatusNotFound},
		{"no profile", noProfileID.String(), "player_not_found", http.StatusNotFound},
		{"malformed", "not-a-uuid", "invalid_player_id", http.StatusBadRequest},
		{"nil", "00000000-0000-0000-0000-000000000000", "invalid_player_id", http.StatusBadRequest},
	} {
		rec := doPlayerLoadout(h, tc.id)
		if rec.Code != tc.status || errCode(t, rec) != tc.code {
			t.Errorf("%s: %d %s, want %d %s", tc.name, rec.Code, rec.Body, tc.status, tc.code)
		}
	}
}

func TestPlayerLoadoutFailures(t *testing.T) {
	h, _, _ := internalLoadoutHandlers(t)
	if rec := doPlayerLoadout(&Handlers{Profiles: h.Profiles}, savedPlayer.String()); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no loadout storage: %d, want 503", rec.Code)
	}
	if rec := doPlayerLoadout(&Handlers{Loadouts: h.Loadouts, LoadoutRules: h.LoadoutRules}, savedPlayer.String()); rec.Code != http.StatusInternalServerError {
		t.Errorf("no profile store: %d, want 500", rec.Code)
	}
	h.Profiles = failingProfiles{newFakeProfiles()}
	if rec := doPlayerLoadout(h, savedPlayer.String()); rec.Code != http.StatusInternalServerError {
		t.Errorf("profile store down: %d, want 500", rec.Code)
	}
	h2, _, rules2 := internalLoadoutHandlers(t)
	rules2.activeErr = errors.New("rules down")
	if rec := doPlayerLoadout(h2, savedPlayer.String()); rec.Code != http.StatusInternalServerError {
		t.Errorf("rules error: %d, want 500", rec.Code)
	}
}

func TestPlayerLoadoutsBatch(t *testing.T) {
	h, mem, _ := internalLoadoutHandlers(t)
	mem.lifetimes = nil
	rec := doPlayerLoadouts(h, `{"player_ids":["`+savedPlayer.String()+`","`+unsavedPlayer.String()+`","`+noProfileID.String()+`","`+savedPlayer.String()+`"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d %s", rec.Code, rec.Body)
	}
	one := strings.TrimSpace(doPlayerLoadout(h, savedPlayer.String()).Body.String())
	want := `{"loadouts":{"` + savedPlayer.String() + `":` + one + `,"` + unsavedPlayer.String() + `":null,"` + noProfileID.String() + `":null}}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s\nwant   %s", got, want)
	}
}

func TestPlayerLoadoutsBatchUsesTheStoreAndExpiry(t *testing.T) {
	h, mem, rules := internalLoadoutHandlers(t)
	rules.lifetime = time.Hour
	mem.lifetimes = nil
	rec := doPlayerLoadouts(h, `{"player_ids":["`+savedPlayer.String()+`","`+savedPlayer.String()+`"]}`)
	if rec.Code != http.StatusOK || len(mem.lifetimes) != 1 || mem.lifetimes[0] != time.Hour {
		t.Fatalf("%d, lifetimes %v (a repeated id is read once)", rec.Code, mem.lifetimes)
	}
	mem.now = mem.now.Add(2 * time.Hour)
	rec = doPlayerLoadouts(h, `{"player_ids":["`+savedPlayer.String()+`"]}`)
	if got := strings.TrimSpace(rec.Body.String()); got != `{"loadouts":{"`+savedPlayer.String()+`":null}}` {
		t.Errorf("expired: %s", got)
	}
}

func TestPlayerLoadoutsBatchRefusals(t *testing.T) {
	h, _, _ := internalLoadoutHandlers(t)
	many := make([]string, MaxLoadoutBatch+1)
	for i := range many {
		many[i] = `"` + savedPlayer.String() + `"`
	}
	exact := strings.Join(many[:MaxLoadoutBatch], ",")
	if rec := doPlayerLoadouts(h, `{"player_ids":[`+exact+`]}`); rec.Code != http.StatusOK {
		t.Errorf("exactly %d ids: %d, want 200", MaxLoadoutBatch, rec.Code)
	}
	for _, tc := range []struct {
		name, body, code string
	}{
		{"over the limit", `{"player_ids":[` + strings.Join(many, ",") + `]}`, "invalid_player_ids"},
		{"empty", `{"player_ids":[]}`, "invalid_player_ids"},
		{"absent", `{}`, "invalid_player_ids"},
		{"malformed id", `{"player_ids":["nope"]}`, "invalid_player_id"},
		{"nil id", `{"player_ids":["00000000-0000-0000-0000-000000000000"]}`, "invalid_player_id"},
	} {
		rec := doPlayerLoadouts(h, tc.body)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != tc.code {
			t.Errorf("%s: %d %s, want 400 %s", tc.name, rec.Code, rec.Body, tc.code)
		}
	}
	if rec := doPlayerLoadouts(&Handlers{}, `{"player_ids":["`+savedPlayer.String()+`"]}`); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no storage: %d, want 503", rec.Code)
	}
}
