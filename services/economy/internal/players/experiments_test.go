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

func TestExperimentsReadsSessionsAnswerBehindACache(t *testing.T) {
	id := uuid.New()
	var calls atomic.Int64
	fail := false
	c, _ := client(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if fail {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path != "/internal/session/players/"+id.String()+"/experiments" || r.Header.Get("Authorization") != "Bearer "+testKey {
			http.Error(w, "wrong request", http.StatusTeapot)
			return
		}
		_, _ = w.Write([]byte(`{"release_id":7,"experiments":[{"experiment":"price_test","variant":"cheap"}]}`))
	}))
	cache := NewExperimentCache(c, time.Minute)
	for range 3 {
		got, err := cache.Experiments(context.Background(), id)
		if err != nil || got["price_test"] != "cheap" {
			t.Fatalf("Experiments = %v, %v", got, err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("Session asked %d times, want 1", n)
	}
	fail = true
	if _, err := c.Experiments(context.Background(), uuid.New()); !errors.Is(err, ErrExperimentsUnavailable) {
		t.Errorf("a failing Session = %v, want ErrExperimentsUnavailable", err)
	}
}
