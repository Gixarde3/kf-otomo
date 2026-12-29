package registry

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
)

// TestRunReportsThenDrains: the loop reports at once with the live session count, keeps
// reporting, and its last report after shutdown says draining.
func TestRunReportsThenDrains(t *testing.T) {
	var mu sync.Mutex
	var got []Report
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/proxies/heartbeat" {
			http.NotFound(w, r)
			return
		}
		var rep Report
		_ = json.NewDecoder(r.Body).Decode(&rep)
		mu.Lock()
		got = append(got, rep)
		auth = r.Header.Get("Authorization")
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	m := metrics.New(prometheus.NewRegistry())
	sessions := 3
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Run(ctx, Config{
			BaseURL: srv.URL + "/", Key: "proxy-key",
			Report:   Report{ProxyID: "proxy-a", Region: "eu-west", Address: "203.0.113.7", Port: 27001, MaxSessions: 100, Relay: true},
			Sessions: func() int { return sessions },
			Interval: 20 * time.Millisecond, Client: srv.Client(), Metrics: m,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fewer than two reports arrived")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	first, last := got[0], got[len(got)-1]
	want := Report{ProxyID: "proxy-a", Region: "eu-west", Address: "203.0.113.7", Port: 27001, MaxSessions: 100, Sessions: 3, Relay: true}
	if first != want {
		t.Errorf("first report = %+v, want %+v", first, want)
	}
	if !last.Draining || last.ProxyID != "proxy-a" {
		t.Errorf("last report = %+v, want draining", last)
	}
	for _, r := range got[:len(got)-1] {
		if r.Draining {
			t.Errorf("a report before shutdown said draining: %+v", r)
		}
	}
	if auth != "Bearer proxy-key" {
		t.Errorf("Authorization = %q", auth)
	}
	if n := testutil.ToFloat64(m.RegistrationCounter(metrics.RegisterOK)); int(n) != len(got) {
		t.Errorf("ok registrations = %v, want %d", n, len(got))
	}
}

// TestAnOldAllocatorIsCountedAsAFailure: an Allocator without the registry answers 404;
// the loop keeps running and counts the failures.
func TestAnOldAllocatorIsCountedAsAFailure(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	m := metrics.New(prometheus.NewRegistry())
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	Run(ctx, Config{BaseURL: srv.URL, Key: "k", Report: Report{ProxyID: "proxy-a"}, Interval: 20 * time.Millisecond,
		Client: srv.Client(), Metrics: m, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if n := testutil.ToFloat64(m.RegistrationCounter(metrics.RegisterError)); n < 2 {
		t.Errorf("error registrations = %v, want at least 2", n)
	}
}
