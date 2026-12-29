package session_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/otomo-live/otomo/services/chat/internal/session"
)

// TestAgeRestricted is the age-state read: the path, the key, and how each answer maps to the
// gate's yes, no or failure.
func TestAgeRestricted(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		unknown bool
		want    bool
		wantErr error
	}{
		{name: "a minor without consent", status: 200, body: `{"player_id":"` + player + `","age_state":"minor","restricted":true}`, want: true},
		{name: "a minor with consent", status: 200, body: `{"player_id":"` + player + `","age_state":"minor","restricted":false}`},
		{name: "an adult", status: 200, body: `{"age_state":"verified_adult","restricted":false}`},
		{name: "unknown, not restricted by default", status: 200, body: `{"age_state":"unknown","restricted":false}`},
		{name: "unknown, restricted when configured", status: 200, body: `{"age_state":"unknown","restricted":false}`, unknown: true, want: true},
		{name: "an adult is not restricted when unknown is", status: 200, body: `{"age_state":"verified_adult","restricted":false}`, unknown: true},
		{name: "a refused key", status: 403, body: `{"error":{"code":"forbidden"}}`, wantErr: session.ErrRefused},
		{name: "not an age state", status: 200, body: `{}`, wantErr: session.ErrRefused},
		{name: "session down", status: 503, body: ``, wantErr: session.ErrUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/internal/session/players/"+player+"/age" || r.Method != http.MethodGet {
					t.Errorf("request %s %s", r.Method, r.URL.Path)
				}
				if r.Header.Get("Authorization") != "Bearer "+key {
					t.Errorf("authorization %q", r.Header.Get("Authorization"))
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			gate := session.Age{Client: session.New(srv.URL, key, 0), UnknownRestricted: tc.unknown}
			got, err := gate.Restricted(context.Background(), player)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("Restricted = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}
