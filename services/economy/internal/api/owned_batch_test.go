package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
	"uuid"
)

// fakeOwnedLister is a Possessions that also lists, so the batch route has its read.
type fakeOwnedLister struct {
	fakePossessions
	answer    map[string][]string
	err       error
	calls     int
	gotIDs    []uuid.UUID
	gotPrefix string
}

func (f *fakeOwnedLister) OwnedItems(_ context.Context, ids []uuid.UUID, prefix string) (map[string][]string, error) {
	f.calls++
	f.gotIDs, f.gotPrefix = ids, prefix
	return f.answer, f.err
}

func ownedBatch(t *testing.T, d Deps, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	for _, rt := range Routes() {
		if rt.Path == InternalPrefix+"/players/owned" {
			mux.Handle(rt.Pattern(), Handlers(d)[rt.Pattern()])
		}
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/internal/economy/players/owned", strings.NewReader(body)))
	return rec
}

// TestOwnedBatchListsEachPlayersItems: every named player comes back, and the store is asked once
// with the players and the prefix exactly as given.
func TestOwnedBatchListsEachPlayersItems(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	f := &fakeOwnedLister{answer: map[string][]string{a.String(): {"spell.fireball"}, b.String(): {}}}
	rec := ownedBatch(t, Deps{Possessions: f}, `{"player_ids":["`+a.String()+`","`+b.String()+`"],"prefix":"spell."}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var got ownedBatchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Prefix != "spell." || len(got.Players[a.String()]) != 1 || got.Players[b.String()] == nil {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if f.calls != 1 || f.gotPrefix != "spell." || len(f.gotIDs) != 2 {
		t.Fatalf("store saw %d calls, prefix %q, %d ids", f.calls, f.gotPrefix, len(f.gotIDs))
	}
}

// TestOwnedBatchRefusesBadBodies: nothing malformed reaches the store.
func TestOwnedBatchRefusesBadBodies(t *testing.T) {
	a := uuid.New().String()
	many := make([]string, MaxOwnedBatch+1)
	for i := range many {
		many[i] = `"` + uuid.New().String() + `"`
	}
	for name, body := range map[string]string{
		"no players":    `{"player_ids":[],"prefix":"spell."}`,
		"too many":      `{"player_ids":[` + strings.Join(many, ",") + `],"prefix":"spell."}`,
		"not a uuid":    `{"player_ids":["x"],"prefix":"spell."}`,
		"duplicate":     `{"player_ids":["` + a + `","` + a + `"],"prefix":"spell."}`,
		"empty prefix":  `{"player_ids":["` + a + `"],"prefix":""}`,
		"unknown field": `{"player_ids":["` + a + `"],"prefix":"spell.","all":true}`,
		"not an object": `[]`,
	} {
		f := &fakeOwnedLister{}
		rec := ownedBatch(t, Deps{Possessions: f}, body)
		if rec.Code != http.StatusBadRequest || f.calls != 0 {
			t.Errorf("%s: status %d, %d store calls; want 400 and none", name, rec.Code, f.calls)
		}
	}
}

// TestOwnedBatchIs500WithoutTheRead: a Possessions that cannot list, or a failing read, is this
// service's fault, never an empty inventory.
func TestOwnedBatchIs500WithoutTheRead(t *testing.T) {
	body := `{"player_ids":["` + uuid.New().String() + `"],"prefix":"spell."}`
	if rec := ownedBatch(t, Deps{Possessions: &fakePossessions{}}, body); rec.Code != http.StatusInternalServerError {
		t.Errorf("no lister: status %d, want 500", rec.Code)
	}
	if rec := ownedBatch(t, Deps{Possessions: &fakeOwnedLister{err: errors.New("db down")}}, body); rec.Code != http.StatusInternalServerError {
		t.Errorf("failing read: status %d, want 500", rec.Code)
	}
}

// TestOwnedBatchIsTheMatchmakersAlone: the roster's source of truth is admitted to one caller.
func TestOwnedBatchIsTheMatchmakersAlone(t *testing.T) {
	for _, rt := range Routes() {
		if rt.Path == InternalPrefix+"/players/owned" {
			if len(rt.Roles) != 1 || rt.Roles[0] != servicekey.RoleMatchmaker || rt.Group != GroupInternal {
				t.Fatalf("route = %+v, want internal and matchmaker only", rt)
			}
			return
		}
	}
	t.Fatal("no /players/owned route")
}
