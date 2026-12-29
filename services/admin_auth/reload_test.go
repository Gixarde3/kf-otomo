package main

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/store"
	"github.com/otomo-live/otomo/services/admin_auth/internal/token"
)

const (
	testIssuer   = "https://admin-auth.otomo.internal"
	testAudience = "otomo:staff"
)

// fakeKeys stands in for signing_key. The mutex lets a test change the table while a
// reload loop reads it, as `genkey` or a retire would on a running host.
type fakeKeys struct {
	mu   sync.Mutex
	keys []store.SigningKey
	err  error
}

func (f *fakeKeys) ListActiveSigningKeys(context.Context) ([]store.SigningKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]store.SigningKey(nil), f.keys...), f.err
}

func (f *fakeKeys) set(keys []store.SigningKey, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys, f.err = keys, err
}

// staffKey is one signing key: its row and a signer for it.
type staffKey struct {
	row    store.SigningKey
	signer *token.Signer
}

func newStaffKey(t *testing.T, kid string) staffKey {
	t.Helper()
	pub, priv, err := token.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return staffKey{
		row:    store.SigningKey{Kid: kid, PublicKey: pub},
		signer: &token.Signer{Kid: kid, PrivateKey: priv, Issuer: testIssuer, Audience: testAudience, TTL: time.Minute},
	}
}

func (k staffKey) token(t *testing.T) string {
	t.Helper()
	tok, err := k.signer.Issue("staff-1", "Staff One", []string{"admin"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// replica is what serve builds at boot from signing_key: the JWKS document and the /me
// verifier, from the same rows.
type replica struct {
	jwks     *token.JWKSCache
	verifier *token.Verifier
}

func bootReplica(t *testing.T, keys *fakeKeys) replica {
	t.Helper()
	active, err := keys.ListActiveSigningKeys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := token.BuildJWKS(publicKeys(active))
	if err != nil {
		t.Fatal(err)
	}
	r := replica{jwks: &token.JWKSCache{}, verifier: token.NewVerifier(testIssuer, testAudience, publicKeys(active))}
	r.jwks.Swap(raw)
	return r
}

func (r replica) accepts(tok string) bool {
	_, reason := r.verifier.Verify(tok)
	return reason == ""
}

// TestPeriodicReloadPicksUpANewKeyOnEveryCopy is design/38-replica-audit.md (admin_auth):
// two copies booted from one key set; a key is added (a copy restarted with a new
// signing key) and later the old one retired. Each still-running copy picks up both
// changes on its own timer, in its JWKS and in its verifier together, instead of
// rejecting the new key's tokens until it restarts.
func TestPeriodicReloadPicksUpANewKeyOnEveryCopy(t *testing.T) {
	oldKey, newKey := newStaffKey(t, "k-1"), newStaffKey(t, "k-2")
	keys := &fakeKeys{keys: []store.SigningKey{oldKey.row}}
	copies := []replica{bootReplica(t, keys), bootReplica(t, keys)}
	if copies[0].accepts(newKey.token(t)) {
		t.Fatal("a copy accepted a key it was never given")
	}

	ctx, cancel := context.WithCancel(context.Background())
	var loops sync.WaitGroup
	defer loops.Wait()
	defer cancel()
	for _, c := range copies {
		c := c
		loops.Add(1)
		go func() {
			defer loops.Done()
			reloadEvery(ctx, 10*time.Millisecond, func() {
				if _, _, err := reloadKeys(ctx, keys, c.jwks, c.verifier); err != nil {
					t.Errorf("reload: %v", err)
				}
			})
		}()
	}

	waitFor := func(what string, ok func(replica) bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for i := 0; i < len(copies); {
			if ok(copies[i]) {
				i++
				continue
			}
			if time.Now().After(deadline) {
				t.Fatalf("copy %d: %s never happened; JWKS %s", i, what, copies[i].jwks.Bytes())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	keys.set([]store.SigningKey{oldKey.row, newKey.row}, nil)
	newTok, oldTok := newKey.token(t), oldKey.token(t)
	waitFor("accepting the new key", func(r replica) bool {
		return r.accepts(newTok) && r.accepts(oldTok) && bytes.Contains(r.jwks.Bytes(), []byte(`"k-2"`))
	})

	keys.set([]store.SigningKey{newKey.row}, nil)
	waitFor("dropping the retired key", func(r replica) bool {
		return !r.accepts(oldTok) && r.accepts(newTok) && !bytes.Contains(r.jwks.Bytes(), []byte(`"k-1"`))
	})
	if !bytes.Equal(copies[0].jwks.Bytes(), copies[1].jwks.Bytes()) {
		t.Errorf("the copies publish different documents:\n%s\n%s", copies[0].jwks.Bytes(), copies[1].jwks.Bytes())
	}
}

// TestReloadKeysSwapsOnlyOnAChange: an unchanged key set swaps nothing, and a database
// error or an empty key set keeps the last good keys in both the JWKS and the verifier.
func TestReloadKeysSwapsOnlyOnAChange(t *testing.T) {
	k := newStaffKey(t, "k-1")
	keys := &fakeKeys{keys: []store.SigningKey{k.row}}
	r := bootReplica(t, keys)
	served := r.jwks.Bytes()
	tok := k.token(t)

	n, changed, err := reloadKeys(context.Background(), keys, r.jwks, r.verifier)
	if err != nil || changed || n != 1 {
		t.Fatalf("unchanged reload = %d, %v, %v; want 1, false, nil", n, changed, err)
	}
	for name, failure := range map[string]error{"database error": errors.New("connection refused"), "empty key set": nil} {
		keys.set(nil, failure)
		if _, changed, err := reloadKeys(context.Background(), keys, r.jwks, r.verifier); err == nil || changed {
			t.Errorf("%s: reload = %v, %v; want an error and no swap", name, changed, err)
		}
		if !bytes.Equal(served, r.jwks.Bytes()) || !r.accepts(tok) {
			t.Errorf("%s: the previous keys were not kept", name)
		}
	}

	other := newStaffKey(t, "k-2")
	keys.set([]store.SigningKey{k.row, other.row}, nil)
	if n, changed, err := reloadKeys(context.Background(), keys, r.jwks, r.verifier); err != nil || !changed || n != 2 {
		t.Fatalf("reload after a new key = %d, %v, %v; want 2, true, nil", n, changed, err)
	}
	if !r.accepts(other.token(t)) {
		t.Error("the verifier did not take the new key")
	}
}
