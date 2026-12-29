package report

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestEndIsRetriedUntilAccepted: a failing Allocator is retried with backoff; a 4xx is
// dropped rather than retried forever.
func TestEndIsRetriedUntilAccepted(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/internal/rooms/room-a/ended":
			if calls.Add(1) < 3 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/internal/rooms/room-b/ended":
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(`{"ended":[]}`))
		}
	}))
	defer srv.Close()

	now := time.Unix(1000, 0)
	c := New(Config{BaseURL: srv.URL, Key: "k", RelayID: "r", Now: func() time.Time { return now }})
	c.Ended("room-a", "host_lost")
	c.Ended("room-b", "ended")
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		c.sendEnds(ctx)
		now = now.Add(time.Minute)
	}
	if ends, _ := c.Pending(); ends != 0 {
		t.Fatalf("ends still queued: %d", ends)
	}
	if calls.Load() != 3 {
		t.Fatalf("room-a attempts = %d, want 3", calls.Load())
	}
}

func TestQueuesAreBounded(t *testing.T) {
	c := New(Config{BaseURL: "http://127.0.0.1:1", Key: "k"})
	for i := 0; i < maxQueuedEvents+100; i++ {
		c.Event(Event{RoomID: "r", Type: "joined", At: time.Now()})
	}
	for i := 0; i < maxQueuedEnds+10; i++ {
		c.Ended("r", "ended")
	}
	ends, events := c.Pending()
	if events != maxQueuedEvents || ends != maxQueuedEnds {
		t.Fatalf("queued ends %d events %d", ends, events)
	}
}

// TestEndGivesUpAfterTenMinutes bounds how long a dead Allocator costs the relay.
func TestEndGivesUpAfterTenMinutes(t *testing.T) {
	now := time.Unix(1000, 0)
	c := New(Config{BaseURL: "http://127.0.0.1:1", Key: "k", Now: func() time.Time { return now },
		Client: &http.Client{Timeout: 100 * time.Millisecond}})
	c.Ended("room-a", "ended")
	c.sendEnds(context.Background())
	now = now.Add(endGiveUp + time.Second)
	c.sendEnds(context.Background())
	if ends, _ := c.Pending(); ends != 0 {
		t.Fatalf("an end was kept past the give-up window")
	}
}
