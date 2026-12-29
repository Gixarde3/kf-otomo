package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/token"
)

type erasure struct {
	account string
	hash    []byte
	event   store.LoginEvent
}

// fakeEraser erases each account once and records every call.
type fakeEraser struct {
	mu     sync.Mutex
	calls  []erasure
	erased map[string]bool
}

func (f *fakeEraser) EraseAccount(_ context.Context, account string, hash []byte, ev store.LoginEvent) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, erasure{account, hash, ev})
	if f.erased == nil {
		f.erased = map[string]bool{}
	}
	first := !f.erased[account]
	f.erased[account] = true
	return first, nil
}

// R28 and R29: DELETE /auth/account erases the token's own account, keyed in the
// tombstone by HMAC(pepper, "account:" || account_id), and answers 204 every time, the
// account already gone included. Nothing is erased without a valid bearer.
func TestErasingTheAccountIs204AndTombstonesTheHashOfItsID(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := token.BuildJWKS([]token.PublicKey{{Kid: "test", Key: pub}})
	if err != nil {
		t.Fatal(err)
	}
	cache := &token.JWKSCache{}
	cache.Swap(raw)
	eraser := &fakeEraser{}
	h := api.EraseAccount(api.EraseDeps{
		Accounts: eraser,
		Pepper:   testPepper(t, 1),
		Verifier: &token.Verifier{Keys: cache, Issuer: "https://auth.otomo.internal", Audience: "otomo:player", Leeway: 30 * time.Second},
	})
	account := uuid.New().String()
	access, err := testSigner(priv).Issue(account, uuid.New().String(), time.Now())
	if err != nil {
		t.Fatal(err)
	}

	erase := func(auth string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodDelete, "/auth/account", nil)
		r.RemoteAddr = "198.51.100.20:999"
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		h.ServeHTTP(w, r)
		return w
	}

	if w := erase(""); w.Code != http.StatusUnauthorized || errorCode(t, w) != "missing_token" || len(eraser.calls) != 0 {
		t.Fatalf("no bearer = %d %s with %d erasures, want 401 missing_token and none", w.Code, w.Body, len(eraser.calls))
	}
	for i := range 2 {
		if w := erase("Bearer " + access); w.Code != http.StatusNoContent || w.Body.Len() != 0 {
			t.Fatalf("erasure %d = %d %q, want 204 with no body", i+1, w.Code, w.Body)
		}
	}
	if len(eraser.calls) != 2 {
		t.Fatalf("%d store calls, want 2", len(eraser.calls))
	}
	c := eraser.calls[0]
	if c.account != account {
		t.Errorf("erased %s, want the token's sub %s", c.account, account)
	}
	if !bytes.Equal(c.hash, wantHash(1, "account", account)) {
		t.Error("the tombstone is not HMAC(pepper, \"account:\" || account_id)")
	}
	if !bytes.Equal(c.event.IPHash, wantHash(1, "ip", "198.51.100.20")) {
		t.Error("the erasure's audit row does not carry the address hash")
	}
}
