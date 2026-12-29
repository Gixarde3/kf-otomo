package store_test

import (
	"errors"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
	"github.com/otomo-live/otomo/services/matchmaker/internal/testdb"
)

// formedMatch is the store with one formed match written under formedID, so the roster read is
// exercised against the tables formation writes rather than a stand-in. Only that id's rows are
// cleared first, never the whole table: go test ./... runs the formation package's database tests
// at the same time, and a TRUNCATE here deleted the matches they had just formed.
func formedMatch(t *testing.T, players ...string) (*store.Matches, *store.DB) {
	t.Helper()
	db, ctx := testdb.Open(t)
	for _, table := range []string{"match", "match_record"} {
		if _, err := db.Pool.Exec(ctx, `DELETE FROM `+table+` WHERE match_id = $1::uuid`, formedID); err != nil {
			t.Fatalf("clear %s %s: %v", table, formedID, err)
		}
	}
	// player_count is the match's declared size, and the schema floors it at 1: a match with no
	// match_player rows is a formed match whose roster was never written, not a match of zero.
	count := len(players)
	if count == 0 {
		count = 1
	}
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO match (match_id, pool_id, settings_key, status, player_count, transport, region)
		VALUES ($1::uuid, 'pool.solo', 'k', 'reserving', $2, 'websocket', 'default')`,
		formedID, count); err != nil {
		t.Fatalf("write the formed match: %v", err)
	}
	for _, playerID := range players {
		if _, err := db.Pool.Exec(ctx, `
			INSERT INTO match_player (match_id, party_id, player_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`,
			formedID, partyID, playerID); err != nil {
			t.Fatalf("write a match_player row: %v", err)
		}
	}
	return store.NewMatches(db, nil), db
}

const (
	formedID = "018f4a3e-1c2d-7abc-8def-00000000f001"
	partyID  = "018f4a3e-1c2d-7abc-8def-00000000f002"
	rosterA  = "018f4a3e-1c2d-7abc-8def-00000000f0a1"
	rosterB  = "018f4a3e-1c2d-7abc-8def-00000000f0b2"
)

// TestPlayersReadsTheFormedRoster: the players a match was formed with are what a chat channel's
// audience is decided on, so the read has to come from match_player — the rows formation writes
// in the same transaction as the match — in a stable order, or two reads of one match would
// answer the same players in a different order and a cached answer would disagree with a fresh
// one for no reason.
func TestPlayersReadsTheFormedRoster(t *testing.T) {
	matches, db := formedMatch(t, rosterB, rosterA)
	ctx := t.Context()

	got, err := matches.Players(ctx, formedID)
	if err != nil {
		t.Fatalf("Players: %v", err)
	}
	if len(got) != 2 || got[0] != rosterA || got[1] != rosterB {
		t.Fatalf("players = %v, want [%s %s]", got, rosterA, rosterB)
	}

	// And it reads match_player, not the Allocator's registration: a match_record row for the same
	// id would answer a different list, and the two facts must not be merged.
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO match_record (match_id, source) VALUES ($1::uuid, 'allocator')`, formedID); err != nil {
		t.Fatalf("write a match_record row: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `
		INSERT INTO match_record_player (match_id, player_id) VALUES ($1::uuid, $2::uuid)`,
		formedID, uuid.MustParse("018f4a3e-1c2d-7abc-8def-00000000f0c3")); err != nil {
		t.Fatalf("write a match_record_player row: %v", err)
	}
	got, err = matches.Players(ctx, formedID)
	if err != nil {
		t.Fatalf("Players after a registration: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("players = %v, want the two match_player rows and not the registration's", got)
	}
}

// TestPlayersAnswersAnEmptyMatch: a match row with no match_player rows is a formed match whose
// roster is empty, which is an answer. It must not be ErrMatchNotFound, because chat refuses a
// caller with 403 for "you were not in it" and would otherwise report an outage.
func TestPlayersAnswersAnEmptyMatch(t *testing.T) {
	matches, _ := formedMatch(t)

	got, err := matches.Players(t.Context(), formedID)
	if err != nil {
		t.Fatalf("Players on a match with no players: %v", err)
	}
	if got == nil {
		t.Fatal("players = nil, want an empty slice: a reader ranges over it")
	}
	if len(got) != 0 {
		t.Fatalf("players = %v, want none", got)
	}
}

// TestPlayersRefusesAMatchThisServiceNeverFormed: an id with no match row has no roster to answer,
// and a nil slice would read as "formed, with nobody in it".
func TestPlayersRefusesAMatchThisServiceNeverFormed(t *testing.T) {
	matches, _ := formedMatch(t, rosterA)

	_, err := matches.Players(t.Context(), "018f4a3e-1c2d-7abc-8def-0000000000ff")
	if !errors.Is(err, store.ErrMatchNotFound) {
		t.Fatalf("Players on an unknown match = %v, want ErrMatchNotFound", err)
	}
}
