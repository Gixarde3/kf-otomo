package playerapi

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/otomo-live/otomo/services/chat/internal/store"
)

type memSettings struct {
	mu sync.Mutex
	m  map[string]bool
}

func (s *memSettings) TranslationConsent(_ context.Context, player string) (*bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.m[player]; ok {
		return &v, nil
	}
	return nil, nil
}

func (s *memSettings) SetTranslationConsent(_ context.Context, player string, on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[player] = on
	return nil
}

// A player reads and sets their own translation choice, and a send follows it.
func TestSettingsSetTheSendersTranslationChoice(t *testing.T) {
	h := newHarness(t, true)
	settings := &memSettings{m: map[string]bool{}}
	h.api.Settings = settings
	h.svc.Consent = settings

	if rec := h.do(http.MethodGet, Prefix+"/settings", "alice", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"translate_messages":null`) {
		t.Fatalf("GET before choosing = %d %s", rec.Code, rec.Body)
	}
	if rec := h.do(http.MethodPut, Prefix+"/settings", "alice", `{"translate_messages":"yes"}`); rec.Code != 400 {
		t.Fatalf("PUT with a string = %d", rec.Code)
	}
	if rec := h.do(http.MethodPut, Prefix+"/settings", "", `{"translate_messages":false}`); rec.Code != 401 {
		t.Fatalf("PUT without a token = %d", rec.Code)
	}
	if rec := h.do(http.MethodPut, Prefix+"/settings", "alice", `{"translate_messages":false}`); rec.Code != 200 {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	if rec := h.do(http.MethodGet, Prefix+"/settings", "alice", ""); !strings.Contains(rec.Body.String(), `"translate_messages":false`) {
		t.Fatalf("GET after opting out = %s", rec.Body)
	}
	// Bob's choice is his own.
	if rec := h.do(http.MethodGet, Prefix+"/settings", "bob", ""); !strings.Contains(rec.Body.String(), `null`) {
		t.Fatalf("bob sees alice's choice: %s", rec.Body)
	}
	if rec := h.send("alice", "hello there", "k1"); rec.Code != 200 && rec.Code != 201 {
		t.Fatalf("send = %d %s", rec.Code, rec.Body)
	}
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	if len(h.store.byKey) != 1 {
		t.Fatalf("stored %d messages, want 1", len(h.store.byKey))
	}
	for _, m := range h.store.byKey {
		if m.Translation == store.TranslationPending {
			t.Fatalf("an opted-out sender's message is pending translation: %+v", m)
		}
	}
}
