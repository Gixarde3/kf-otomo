package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/auth/internal/store"
)

type fakeSignIns struct{ got []store.LoginWindow }

func (f *fakeSignIns) CountSignIns(_ context.Context, ws []store.LoginWindow) ([]int64, error) {
	f.got = ws
	out := make([]int64, len(ws))
	for i := range ws {
		out[i] = int64(i + 1)
	}
	return out, nil
}

func TestLoginFactsAnswersOneCountPerWindow(t *testing.T) {
	f := &fakeSignIns{}
	h := api.LoginFacts(f, nil)
	post := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodPost, "/internal/auth/experiment-facts/logins", strings.NewReader(body)))
		return rec
	}
	rec := post(`{"windows":[
		{"player_id":"0193a000-0000-7000-8000-000000000001","from":"2026-12-01T00:00:00Z","to":"2026-12-02T00:00:00Z"},
		{"player_id":"0193A000-0000-7000-8000-000000000002","from":"2026-12-01T00:00:00Z","to":"2026-12-08T00:00:00Z"}]}`)
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"counts":[1,2]}` {
		t.Fatalf("= %d %s", rec.Code, rec.Body)
	}
	if len(f.got) != 2 || f.got[1].AccountID != "0193a000-0000-7000-8000-000000000002" {
		t.Errorf("store asked %+v, want canonical ids", f.got)
	}
	for _, bad := range []string{
		`{"windows":[{"player_id":"nope","from":"2026-12-01T00:00:00Z","to":"2026-12-02T00:00:00Z"}]}`,
		`{"windows":[{"player_id":"0193a000-0000-7000-8000-000000000001","from":"2026-12-02T00:00:00Z","to":"2026-12-01T00:00:00Z"}]}`,
		`not json`,
	} {
		if rec := post(bad); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", bad, rec.Code)
		}
	}
}
