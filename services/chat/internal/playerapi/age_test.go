package playerapi

import (
	"context"
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/chat/internal/chat"
)

// onlyAlice is the fake age gate: alice is a minor without consent.
type onlyAlice struct{}

func (onlyAlice) Restricted(_ context.Context, player string) (bool, error) {
	return player == alice, nil
}

// TestReadOnlyPolicyOnTheWire: under read_only, a restricted player reads but cannot send or
// type, and the refusal is 403 chat_restricted; another player is unaffected.
func TestReadOnlyPolicyOnTheWire(t *testing.T) {
	h := newHarness(t, false)
	h.svc.EnableAgeGate(onlyAlice{}, chat.MinorPolicyReadOnly, 0)

	if rec := h.send("alice", "hi", "k1"); rec.Code != http.StatusForbidden || code(t, rec) != chat.CodeChatRestricted {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do(http.MethodPost, base+"/typing", "alice", `{"typing":true}`); rec.Code != http.StatusForbidden || code(t, rec) != chat.CodeChatRestricted {
		t.Fatalf("typing: %d %s", rec.Code, rec.Body)
	}
	if rec := h.send("bob", "hi", "k2"); rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("bob's send: %d %s", rec.Code, rec.Body)
	}
	if r := h.read("alice", ""); len(r.Messages) != 1 {
		t.Fatalf("alice reads %+v", r)
	}
}
