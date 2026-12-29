package authclient_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/authclient"
)

// The client asks Auth's internal route for exactly the player it was given, with Session's
// key, and returns Auth's list; an empty answer is an empty list, not nil.
func TestLinkedAccountsReadsAuthsAnswer(t *testing.T) {
	var path, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		if r.URL.Path == "/internal/auth/accounts/none/identities" {
			_, _ = w.Write([]byte(`{"schema_version":1,"account_id":"none","identities":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"schema_version":1,"account_id":"p1","identities":[
			{"method":"device","linked_at":"2026-11-02T08:14:03Z","last_login_at":null,"display_hint":null},
			{"method":"steam","linked_at":"2026-11-17T09:31:40Z","last_login_at":"2026-11-18T10:00:00Z","display_hint":"76561197960287930"}]}`))
	}))
	defer srv.Close()

	c := authclient.New(srv.URL+"/", "SESSIONKEY", time.Second, nil)
	list, err := c.LinkedAccounts(context.Background(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	if path != "/internal/auth/accounts/p1/identities" || auth != "Bearer SESSIONKEY" {
		t.Errorf("asked %s with %q", path, auth)
	}
	if len(list) != 2 || list[1].Method != "steam" || list[1].DisplayHint == nil || *list[1].DisplayHint != "76561197960287930" ||
		list[1].LastLoginAt == nil || list[0].DisplayHint != nil {
		t.Errorf("list = %+v", list)
	}
	empty, err := c.LinkedAccounts(context.Background(), "none")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Errorf("none = %v, %v; want an empty, non-nil list", empty, err)
	}
}

// Any answer the client cannot use is an error, so the staff page says "unavailable": a
// refused key, a server error, a body that is not JSON, Auth too slow, or no configuration.
func TestLinkedAccountsFailures(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"401":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"500":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"not JSON": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"too slow": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(time.Second):
			case <-r.Context().Done():
			}
		},
	} {
		srv := httptest.NewServer(handler)
		c := authclient.New(srv.URL, "K", 50*time.Millisecond, nil)
		if list, err := c.LinkedAccounts(context.Background(), "p1"); err == nil || list != nil {
			t.Errorf("%s: %v, %v; want an error", name, list, err)
		}
		srv.Close()
	}
	var none *authclient.Client
	if _, err := none.LinkedAccounts(context.Background(), "p1"); !errors.Is(err, authclient.ErrNotConfigured) {
		t.Errorf("a nil client: %v", err)
	}
	if _, err := authclient.New("", "K", 0, nil).LinkedAccounts(context.Background(), "p1"); !errors.Is(err, authclient.ErrNotConfigured) {
		t.Errorf("no URL: %v", err)
	}
}
