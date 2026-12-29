package store_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/api"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// claimRow reads the one match_claim row for (match, player), and how many there are.
func (f fixture) claimRow(t *testing.T, match, player uuid.UUID) (count int, source string, ended time.Time) {
	t.Helper()
	if err := f.db.Pool.QueryRow(f.ctx, `
		SELECT count(*)::int, COALESCE(max(source), ''), COALESCE(max(ended_at), 'epoch'::timestamptz)
		FROM match_claim WHERE match_id = $1::uuid AND player_id = $2::uuid`,
		match.String(), player.String()).Scan(&count, &source, &ended); err != nil {
		t.Fatalf("read match_claim: %v", err)
	}
	return count, source, ended
}

// TestObserveMatchIsIdempotentAndTheOracleAgrees is the write side and the read side of T1 against
// the real table: a re-observation is a no-op that cannot rewrite the first record, and
// ClaimTable.Observed answers true for exactly the (match, player) pairs that were written.
func TestObserveMatchIsIdempotentAndTheOracleAgrees(t *testing.T) {
	f := newFixture(t, testCeilings)
	match, player, stranger, otherMatch := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	oracle := store.ClaimTable{}

	if ok, err := oracle.Observed(f.ctx, f.db.Pool, match, player); err != nil || ok {
		t.Fatalf("before any claim: Observed = %t, %v; want false", ok, err)
	}

	first := time.Date(2026, 10, 28, 4, 0, 0, 0, time.UTC)
	if err := f.db.ObserveMatch(f.ctx, store.MatchClaim{MatchID: match, PlayerID: player, EndedAt: first, Source: "allocator"}); err != nil {
		t.Fatalf("first ObserveMatch: %v", err)
	}
	// A retry, and a later producer with a different story: both are accepted and change nothing.
	for _, c := range []store.MatchClaim{
		{MatchID: match, PlayerID: player, EndedAt: first, Source: "allocator"},
		{MatchID: match, PlayerID: player, EndedAt: first.Add(time.Hour), Source: "replay"},
	} {
		if err := f.db.ObserveMatch(f.ctx, c); err != nil {
			t.Fatalf("re-observation %+v: %v", c, err)
		}
	}
	count, source, ended := f.claimRow(t, match, player)
	if count != 1 || source != "allocator" || !ended.Equal(first) {
		t.Errorf("after three observations: %d rows, source %q, ended_at %v; want 1, allocator, %v", count, source, ended, first)
	}

	for _, tc := range []struct {
		name          string
		match, player uuid.UUID
		want          bool
	}{
		{"the observed pair", match, player, true},
		{"another player in the same match", match, stranger, false},
		{"the same player in another match", otherMatch, player, false},
	} {
		got, err := oracle.Observed(f.ctx, f.db.Pool, tc.match, tc.player)
		if err != nil {
			t.Fatalf("%s: Observed: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: Observed = %t, want %t", tc.name, got, tc.want)
		}
	}

	// An omitted ended_at is "now", in the database's clock as well as ours.
	before := time.Now().Add(-time.Minute)
	if err := f.db.ObserveMatch(f.ctx, store.MatchClaim{MatchID: otherMatch, PlayerID: stranger, Source: "allocator"}); err != nil {
		t.Fatalf("ObserveMatch without ended_at: %v", err)
	}
	if _, _, ended := f.claimRow(t, otherMatch, stranger); ended.Before(before) || ended.After(time.Now().Add(time.Minute)) {
		t.Errorf("omitted ended_at stored as %v, want about now", ended)
	}

	// What the store refuses writes nothing.
	for name, c := range map[string]store.MatchClaim{
		"nil match":  {MatchID: uuid.Nil(), PlayerID: player, Source: "s"},
		"nil player": {MatchID: match, PlayerID: uuid.Nil(), Source: "s"},
		"no source":  {MatchID: uuid.New(), PlayerID: player},
	} {
		if err := f.db.ObserveMatch(f.ctx, c); err == nil {
			t.Errorf("%s: ObserveMatch accepted it", name)
		}
	}
	var total int
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*)::int FROM match_claim`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Errorf("match_claim holds %d rows, want 2", total)
	}
}

// TestLootPaysAfterTheMatchRouteRecordsIt is the change's whole claim, end to end through both
// handlers and the real tables: a match payout is refused until the claim route records the match,
// and paid once after, for the players it named and nobody else.
func TestLootPaysAfterTheMatchRouteRecordsIt(t *testing.T) {
	f := newFixture(t, testCeilings)
	match, player, stranger := uuid.New(), uuid.New(), uuid.New()
	deps := api.Deps{Ledger: f.ledger, Claims: f.db}

	call := func(h http.HandlerFunc, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		return rec
	}
	loot := func(p uuid.UUID) *httptest.ResponseRecorder {
		return call(api.Loot(deps), `{"player_id":"`+p.String()+`","match_id":"`+match.String()+`","class":"match.default"}`)
	}

	if rec := loot(player); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "match_not_observed") {
		t.Fatalf("loot before the claim: %d %s, want 409 match_not_observed", rec.Code, rec.Body.String())
	}

	claim := `{"match_id":"` + match.String() + `","source":"allocator","player_ids":["` + player.String() + `"]}`
	for i := range 2 { // the producer's retry is a no-op
		if rec := call(api.Matches(deps), claim); rec.Code != http.StatusNoContent {
			t.Fatalf("claim %d: %d %s, want 204", i, rec.Code, rec.Body.String())
		}
	}

	if rec := loot(player); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"replayed":false`) {
		t.Fatalf("loot after the claim: %d %s, want a fresh 200", rec.Code, rec.Body.String())
	}
	if rec := loot(player); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"replayed":true`) {
		t.Errorf("retried loot: %d %s, want a replay", rec.Code, rec.Body.String())
	}
	if got := f.balanceOf(t, player); got != 100 {
		t.Errorf("balance = %d, want 100 once", got)
	}
	if rec := loot(stranger); rec.Code != http.StatusConflict {
		t.Errorf("loot for a player the claim did not name: %d, want 409", rec.Code)
	}
}
