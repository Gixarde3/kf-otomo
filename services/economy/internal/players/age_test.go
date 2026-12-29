package players

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"uuid"
)

func TestAgeStateReadsSessionsAnswer(t *testing.T) {
	id := uuid.New()
	var calls atomic.Int64
	c, _ := client(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/internal/session/players/"+id.String()+"/age" || r.Header.Get("Authorization") != "Bearer "+testKey {
			http.Error(w, "wrong request", http.StatusTeapot)
			return
		}
		_, _ = w.Write([]byte(`{"schema_version":1,"player_id":"` + id.String() + `","age_state":"minor","consent":{"granted":false,"by":null,"at":null},"restricted":true}`))
	}))
	st, err := c.AgeState(context.Background(), id)
	if err != nil || st.State != AgeMinor || !st.Restricted {
		t.Fatalf("AgeState = %+v, %v", st, err)
	}

	cache := NewAgeCache(c, time.Minute)
	for range 3 {
		if st, err := cache.AgeState(context.Background(), id); err != nil || st.State != AgeMinor {
			t.Fatalf("cached AgeState = %+v, %v", st, err)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("Session asked %d times, want 2 (one direct, one for the cache)", n)
	}
}

func TestAgeStateFailsClosed(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"500":           func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"404":           func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) },
		"not json":      func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) },
		"unknown state": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"age_state":"teen"}`)) },
	} {
		c, _ := client(t, h)
		if _, err := NewAgeCache(c, 0).AgeState(context.Background(), uuid.New()); !errors.Is(err, ErrAgeUnavailable) {
			t.Errorf("%s: err = %v, want ErrAgeUnavailable", name, err)
		}
	}
}
