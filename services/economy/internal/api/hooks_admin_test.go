package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

type fakeHookAdmin struct {
	set []store.HookSwitch
}

func (f *fakeHookAdmin) Runs(context.Context, string, int) ([]hooks.Run, error) { return nil, nil }
func (f *fakeHookAdmin) Switches(context.Context) ([]store.HookSwitch, error) {
	return f.set, nil
}
func (f *fakeHookAdmin) SetSwitch(_ context.Context, hook string, disabled bool, reason, actor string) (store.HookSwitch, error) {
	sw := store.HookSwitch{Hook: hook, Disabled: disabled, Reason: reason, Actor: actor, UpdatedAt: time.Now()}
	f.set = append(f.set, sw)
	return sw, nil
}

type fakeReplayer struct{ got store.ReplayRequest }

func (f *fakeReplayer) Replay(_ context.Context, req store.ReplayRequest) (store.ReplayResult, error) {
	f.got = req
	return store.ReplayResult{Totals: []store.ReplayTotal{{Unit: "coin", Current: 1, Draft: 2, Delta: 1}},
		Changes: []store.ReplayChange{{Kind: "grant", PlayerID: uuid.New()}}}, nil
}

func hookRules(t *testing.T) func() *rules.Set {
	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules: []byte(`{"currencies": ["coin"], "classes": {"daily": [{"currency": "coin", "amount": 1}]}}`),
		rules.NamespaceHooks: []byte(`{"hooks": [{"name": "guard", "point": "before_grant", "url": "https://h.test/g", "secret": "g", "on_error": "block"}]}`),
	}, "7", "test")
	if err != nil {
		t.Fatal(err)
	}
	return func() *rules.Set { return set }
}

func TestAdminHookSwitchAndList(t *testing.T) {
	fake := &fakeHookAdmin{}
	d := Deps{Hooks: fake, Rules: hookRules(t)}
	staff := auth.WithIdentity(context.Background(), &auth.Identity{Actor: "staff-1"})

	put := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPut, "/api/admin/economy/hooks/guard/switch", strings.NewReader(body)).WithContext(staff)
		r.SetPathValue("name", "guard")
		w := httptest.NewRecorder()
		AdminHookSwitch(d)(w, r)
		return w
	}
	if w := put(`{"disabled": true}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "missing_reason") {
		t.Errorf("no reason: %d %s", w.Code, w.Body)
	}
	if w := put(`{"reason": "x"}`); w.Code != http.StatusBadRequest {
		t.Errorf("no disabled: %d %s", w.Code, w.Body)
	}
	w := put(`{"disabled": true, "reason": "studio outage"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"bound":true`) || fake.set[0].Actor != "staff-1" {
		t.Fatalf("switch: %d %s %+v", w.Code, w.Body, fake.set)
	}

	w = httptest.NewRecorder()
	AdminHooks(d)(w, httptest.NewRequest(http.MethodGet, "/", nil))
	var body struct {
		Release string     `json:"release"`
		Hooks   []hookView `json:"hooks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Hooks) != 1 || !body.Hooks[0].Disabled ||
		body.Hooks[0].OnError != "block" || body.Hooks[0].TimeoutMS != 500 || body.Release != "7" {
		t.Errorf("list: %s (%v)", w.Body, err)
	}
}

func TestAdminReplaySummaryNamesNoPlayer(t *testing.T) {
	fake := &fakeReplayer{}
	d := Deps{Replay: fake}
	body := `{"draft": {"economy.tasks": {"tracks": []}}, "since": "2026-11-20T00:00:00Z", "limit": 50}`

	w := httptest.NewRecorder()
	AdminReplay(d, true)(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "player_id") {
		t.Errorf("summary: %d %s", w.Code, w.Body)
	}
	if string(fake.got.Draft["economy.tasks"]) != `{"tracks": []}` || fake.got.Limit != 50 || fake.got.Since.IsZero() {
		t.Errorf("request reached the store as %+v", fake.got)
	}
	w = httptest.NewRecorder()
	AdminReplay(d, false)(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "player_id") {
		t.Errorf("full: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	AdminReplay(d, true)(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"player_id": "`+uuid.New().String()+`"}`)))
	if w.Code != http.StatusBadRequest {
		t.Errorf("summary for one player: %d", w.Code)
	}
}
