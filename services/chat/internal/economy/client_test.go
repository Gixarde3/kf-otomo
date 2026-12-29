package economy_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/otomo-live/otomo/services/chat/internal/economy"
)

const (
	player = "11111111-1111-4111-8111-111111111111"
	item   = "item.attachment.owned"
	key    = "not-a-real-key-but-never-sent-in-the-clear-in-a-test"
)

// TestOwns is the ownership read: the body's `owned` decides, an Economy that holds no record of
// the player says owned=false rather than 404, and a 404 is a route that is not deployed — which
// is not the same answer as "does not own" and must not be reported as one.
func TestOwns(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		owned   bool
		wantErr error
	}{
		{name: "an item the player holds", status: http.StatusOK,
			body: `{"player_id":"` + player + `","item_id":"` + item + `","owned":true}`, owned: true},
		{name: "an item the player does not hold", status: http.StatusOK,
			body: `{"player_id":"` + player + `","item_id":"` + item + `","owned":false}`, owned: false},
		{name: "a player with no inventory at all", status: http.StatusOK,
			body: `{"player_id":"` + player + `","item_id":"` + item + `","owned":false}`, owned: false},
		{name: "an Economy without the route", status: http.StatusNotFound,
			body: `404 page not found`, wantErr: economy.ErrNoRoute},
		{name: "a key Economy does not admit", status: http.StatusUnauthorized,
			body: `{"error":{"code":"unauthorized","message":"a service key is required"}}`, wantErr: economy.ErrRefused},
		{name: "a role Economy does not admit here", status: http.StatusForbidden,
			body: `{"error":{"code":"forbidden","message":"key is not valid for this route"}}`, wantErr: economy.ErrRefused},
		{name: "a body that is not an ownership answer", status: http.StatusOK, body: `<html>`, wantErr: economy.ErrRefused},
		{name: "Economy restarting", status: http.StatusServiceUnavailable, body: ``, wantErr: economy.ErrUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if want := "/internal/economy/players/" + player + "/items/" + item; r.URL.Path != want {
					t.Errorf("path = %q, want %q", r.URL.Path, want)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer "+key {
					t.Errorf("Authorization = %q, want the configured key", got)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			got, err := economy.New(srv.URL, key, 0).Owns(context.Background(), player, item)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if got {
					t.Error("a failed read reported ownership")
				}
				return
			}
			if err != nil {
				t.Fatalf("Owns: %v", err)
			}
			if got != tc.owned {
				t.Errorf("owned = %v, want %v", got, tc.owned)
			}
		})
	}
}

// TestOwnsRequiresBothIDs: an empty id is a caller's bug, and it must not become a request for an
// empty path on Economy.
func TestOwnsRequiresBothIDs(t *testing.T) {
	c := economy.New("http://economy:8081", key, 0)
	if _, err := c.Owns(context.Background(), "", item); err == nil {
		t.Error("an empty player id was accepted")
	}
	if _, err := c.Owns(context.Background(), player, ""); err == nil {
		t.Error("an empty item id was accepted")
	}
}
