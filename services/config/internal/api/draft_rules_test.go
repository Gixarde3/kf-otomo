package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDraftCheckIsRegisteredForAnnouncementsOnly(t *testing.T) {
	if draftCheck("announcements") == nil {
		t.Fatal("announcements has no check")
	}
	for _, ns := range []string{"ui.motd", "session.rules", "balance.weapons"} {
		if draftCheck(ns) != nil {
			t.Errorf("%s unexpectedly has a check", ns)
		}
	}
}

func TestDraftCheckAcceptsAValidDocument(t *testing.T) {
	doc := `{"announcements":[{"id":"a","locale":"en","starts_at":"2026-01-01T00:00:00Z","ends_at":"2026-01-02T00:00:00Z"}]}`
	if err := draftCheck("announcements")([]byte(doc)); err != nil {
		t.Fatalf("check = %v, want nil", err)
	}
}

// TestRulesErrorRendersAs422 pins the wire shape a client switches on: 422, the
// validation_failed code, and every broken rule under details.errors.
func TestRulesErrorRendersAs422(t *testing.T) {
	doc := `{"announcements":[{"id":"a","locale":"en","starts_at":"2026-01-02T00:00:00Z","ends_at":"2026-01-01T00:00:00Z"},{"id":"a","locale":"en"}]}`
	err := draftCheck("announcements")([]byte(doc))
	if err == nil {
		t.Fatal("check accepted a broken document")
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPut, "/x", nil)
	if !writeRulesError(w, r, fmt.Errorf("wrapped: %w", err)) {
		t.Fatal("writeRulesError did not recognise the error")
	}
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", w.Code)
	}
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				Errors []struct {
					Pointer string `json:"pointer"`
					Message string `json:"message"`
				} `json:"errors"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Error.Code != "validation_failed" {
		t.Errorf("code = %q", env.Error.Code)
	}
	got := env.Error.Details.Errors
	if len(got) != 2 || got[0].Pointer != "/announcements/0/ends_at" || got[1].Pointer != "/announcements/1/locale" {
		t.Errorf("details.errors = %+v", got)
	}
}

func TestWriteRulesErrorIgnoresOtherErrors(t *testing.T) {
	w := httptest.NewRecorder()
	if writeRulesError(w, httptest.NewRequest(http.MethodPut, "/x", nil), fmt.Errorf("boom")) {
		t.Fatal("claimed an unrelated error")
	}
	if w.Body.Len() != 0 {
		t.Fatal("wrote a body for an unrelated error")
	}
}
