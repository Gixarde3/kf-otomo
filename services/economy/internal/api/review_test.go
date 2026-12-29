package api

// Review test (2026-10-28): what a staff grant records about who made it.

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
)

func TestReviewStaffGrantAttribution(t *testing.T) {
	// A hand-made grant records who made it, from the verified token — never from the body — and it
	// insists on an idempotency key so a double click and two grants are different requests.
	body := func(ref, key string) string {
		return `{"player_id":"018f4a3e-1c2d-7abc-8def-0123456789ab","class":"match.default","reason":"ticket 123"` +
			ref + key + `}`
	}
	named := &auth.Identity{Roles: []string{"live_ops"}, Name: "alice", Actor: "acct-1"}

	f := &fakeLedger{}
	rec := serve(t, AdminGrant(Deps{Ledger: f}), body("", `,"idempotency_key":"k1"`), auth.WithIdentity(context.Background(), named))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if want := "staff:acct-1"; f.got.Ref != want {
		t.Errorf("ref = %q, want %q: the actor is the account id from the token", f.got.Ref, want)
	}
	if f.got.Key != "k1" {
		t.Errorf("key = %q, want the caller's key", f.got.Key)
	}

	// A body ref cannot impersonate: it is appended as context, after the actor.
	f = &fakeLedger{}
	serve(t, AdminGrant(Deps{Ledger: f}), body(`,"ref":"staff:bob"`, `,"idempotency_key":"k2"`), auth.WithIdentity(context.Background(), named))
	if !strings.HasPrefix(f.got.Ref, "staff:acct-1") || !strings.Contains(f.got.Ref, "staff:bob") {
		t.Errorf("ref = %q, want the actor first and the caller's text as context", f.got.Ref)
	}

	// Control characters are stripped: a ref reaches a column and a log line.
	f = &fakeLedger{}
	serve(t, AdminGrant(Deps{Ledger: f}), body(`,"ref":"a\nb"`, `,"idempotency_key":"k3"`), auth.WithIdentity(context.Background(), named))
	if strings.ContainsAny(f.got.Ref, "\n\r\t") {
		t.Errorf("ref = %q carries a control character", f.got.Ref)
	}

	// No key is a refusal, not a silent fresh one.
	f = &fakeLedger{}
	rec = serve(t, AdminGrant(Deps{Ledger: f}), body("", ""), auth.WithIdentity(context.Background(), named))
	if rec.Code != http.StatusBadRequest || f.calls != 0 {
		t.Errorf("a grant with no key: status=%d ledger calls=%d, want 400 and none", rec.Code, f.calls)
	}
}
