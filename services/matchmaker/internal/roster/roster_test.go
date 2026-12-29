package roster

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
)

type fakePlayers struct {
	ids   []string
	err   error
	calls int
}

func (f *fakePlayers) Players(context.Context, string) ([]string, error) {
	f.calls++
	return f.ids, f.err
}

type fakeNames struct {
	mu   sync.Mutex
	err  error
	asks []string
}

func (f *fakeNames) DisplayName(_ context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asks = append(f.asks, id)
	return "name-" + id, f.err
}

type fakeOwned struct {
	gotPrefix string
	answer    map[string][]string
	err       error
}

func (f *fakeOwned) OwnedItems(_ context.Context, _ []string, prefix string) (map[string][]string, error) {
	f.gotPrefix = prefix
	return f.answer, f.err
}

type fakeSigner struct {
	got   []allocation.RosterMember
	err   error
	calls int
}

func (f *fakeSigner) SignRoster(_ context.Context, matchID string, m []allocation.RosterMember) (json.RawMessage, error) {
	f.calls++
	f.got = m
	if f.err != nil {
		return nil, f.err
	}
	return json.RawMessage(`{"match":"` + matchID + `"}`), nil
}

func builder(now *time.Time) (*Builder, *fakePlayers, *fakeNames, *fakeOwned, *fakeSigner) {
	p := &fakePlayers{ids: []string{"a", "b"}}
	n := &fakeNames{}
	o := &fakeOwned{answer: map[string][]string{"a": {"item.alpha"}, "b": {}}}
	s := &fakeSigner{}
	return &Builder{Players: p, Names: n, Owned: o, ItemPrefix: "item.", Signer: s, Now: func() time.Time { return *now }}, p, n, o, s
}

// TestSignedGathersEveryPlayer: names for each player, items under the prefix, lists never nil.
func TestSignedGathersEveryPlayer(t *testing.T) {
	now := time.Unix(1000, 0)
	b, _, names, owned, signer := builder(&now)
	env, err := b.Signed(context.Background(), "m1")
	if err != nil || string(env) != `{"match":"m1"}` {
		t.Fatalf("Signed = %s, %v", env, err)
	}
	if len(names.asks) != 2 || owned.gotPrefix != "item." || len(signer.got) != 2 {
		t.Fatalf("names %v, prefix %q, members %d", names.asks, owned.gotPrefix, len(signer.got))
	}
	a, bm := signer.got[0], signer.got[1]
	if a.PlayerID != "a" || a.DisplayName != "name-a" || len(a.OwnedItems) != 1 || a.Loadout == nil {
		t.Fatalf("member a = %+v", a)
	}
	if bm.OwnedItems == nil || len(bm.OwnedItems) != 0 {
		t.Fatalf("member b = %+v", bm)
	}
}

// TestSignedReusesARecentRoster: the players of a match all ask within seconds; one gather serves
// them, and a stale cache entry is rebuilt.
func TestSignedReusesARecentRoster(t *testing.T) {
	now := time.Unix(1000, 0)
	b, players, _, _, signer := builder(&now)
	for range 3 {
		if _, err := b.Signed(context.Background(), "m1"); err != nil {
			t.Fatal(err)
		}
	}
	if players.calls != 1 || signer.calls != 1 {
		t.Fatalf("players read %d times, signed %d times; want 1", players.calls, signer.calls)
	}
	now = now.Add(CacheFor)
	if _, err := b.Signed(context.Background(), "m1"); err != nil || signer.calls != 2 {
		t.Fatalf("after CacheFor: signed %d times (%v), want 2", signer.calls, err)
	}
}

// TestSignedWithoutAPrefixListsNoItems: the setting off means no Economy read and empty lists.
func TestSignedWithoutAPrefixListsNoItems(t *testing.T) {
	now := time.Unix(1000, 0)
	b, _, _, owned, signer := builder(&now)
	b.ItemPrefix = ""
	if _, err := b.Signed(context.Background(), "m1"); err != nil {
		t.Fatal(err)
	}
	if owned.gotPrefix != "" || len(signer.got[0].OwnedItems) != 0 {
		t.Fatalf("economy asked (%q) or items listed %v", owned.gotPrefix, signer.got[0].OwnedItems)
	}
}

// TestSignedFailsWholeAndCachesNothing: a missing name or inventory is not a roster with a hole in
// it, and a failure is not remembered.
func TestSignedFailsWholeAndCachesNothing(t *testing.T) {
	now := time.Unix(1000, 0)
	for name, mutate := range map[string]func(*fakePlayers, *fakeNames, *fakeOwned, *fakeSigner){
		"players": func(p *fakePlayers, _ *fakeNames, _ *fakeOwned, _ *fakeSigner) { p.err = errors.New("db") },
		"empty":   func(p *fakePlayers, _ *fakeNames, _ *fakeOwned, _ *fakeSigner) { p.ids = nil },
		"names":   func(_ *fakePlayers, n *fakeNames, _ *fakeOwned, _ *fakeSigner) { n.err = errors.New("session") },
		"owned":   func(_ *fakePlayers, _ *fakeNames, o *fakeOwned, _ *fakeSigner) { o.err = errors.New("economy") },
		"signer":  func(_ *fakePlayers, _ *fakeNames, _ *fakeOwned, s *fakeSigner) { s.err = allocation.ErrMatchOver },
	} {
		b, p, n, o, s := builder(&now)
		mutate(p, n, o, s)
		if _, err := b.Signed(context.Background(), "m1"); err == nil {
			t.Errorf("%s: no error", name)
		}
		if len(b.cache) != 0 {
			t.Errorf("%s: a failure was cached", name)
		}
	}
	b, _, _, _, s := builder(&now)
	s.err = allocation.ErrMatchOver
	if _, err := b.Signed(context.Background(), "m1"); !errors.Is(err, allocation.ErrMatchOver) {
		t.Errorf("signer error not passed through: %v", err)
	}
}
