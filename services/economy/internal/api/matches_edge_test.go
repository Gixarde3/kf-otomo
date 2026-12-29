package api

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestMatchesRefusesWithoutAPartialWrite: a request refused as malformed writes nothing, even when
// the bad id comes after a good one. A 400 tells the caller not to retry, so a row written before
// the refusal would be a claim recorded from a request the caller was told failed.
func TestMatchesRefusesWithoutAPartialWrite(t *testing.T) {
	f := &fakeClaims{}
	rec := serve(t, Matches(Deps{Claims: f}), claimBody(matchID.String(), "allocator", playerID.String(), "nope"), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
	}
	if code := errorCode(t, rec); code != "invalid_player_id" {
		t.Errorf("code = %q, want invalid_player_id", code)
	}
	if f.calls != 0 {
		t.Fatalf("ObserveMatch called %d times before the request was refused, want 0", f.calls)
	}
}

// TestMatchesRefusesANilID: the nil UUID parses, but the store refuses it, so letting it through
// turns a caller's mistake into a 500 — which a producer reads as "retry", forever.
func TestMatchesRefusesANilID(t *testing.T) {
	const nilID = "00000000-0000-0000-0000-000000000000"
	cases := []struct {
		name, body, code string
	}{
		{"nil match id", claimBody(nilID, "allocator", playerID.String()), "invalid_match_id"},
		{"nil player id", claimBody(matchID.String(), "allocator", playerID.String(), nilID), "invalid_player_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeClaims{}
			rec := serve(t, Matches(Deps{Claims: f}), tc.body, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body.String())
			}
			if code := errorCode(t, rec); code != tc.code {
				t.Errorf("code = %q, want %q", code, tc.code)
			}
			if f.calls != 0 {
				t.Errorf("ObserveMatch called %d times, want 0", f.calls)
			}
		})
	}
}

// TestMatchesEndedAt: a given ended_at reaches every row as the same instant, offset and all; an
// omitted one is passed as the zero time, which the store reads as "now".
func TestMatchesEndedAt(t *testing.T) {
	other := "018f4a3e-1c2d-7abc-8def-0123456789ef"
	body := `{"match_id":"` + matchID.String() + `","source":"allocator","player_ids":["` + playerID.String() + `","` + other + `"],"ended_at":"2026-10-28T12:00:00+08:00"}`
	f := &fakeClaims{}
	if rec := serve(t, Matches(Deps{Claims: f}), body, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body %s)", rec.Code, rec.Body.String())
	}
	want := time.Date(2026, 10, 28, 4, 0, 0, 0, time.UTC)
	for i, c := range f.got {
		if !c.EndedAt.Equal(want) {
			t.Errorf("row %d: ended_at = %v, want %v", i, c.EndedAt, want)
		}
	}

	f = &fakeClaims{}
	if rec := serve(t, Matches(Deps{Claims: f}), claimBody(matchID.String(), "allocator", playerID.String()), nil); rec.Code != http.StatusNoContent {
		t.Fatalf("omitted ended_at: status = %d, want 204", rec.Code)
	}
	if len(f.got) != 1 || !f.got[0].EndedAt.IsZero() {
		t.Errorf("omitted ended_at reached the store as %v, want the zero time", f.got)
	}
}

// TestMatchesCollapsesADuplicateSpelledDifferently: the same player in upper and lower case is
// one player, so it is one row, not a second call the store happens to absorb.
func TestMatchesCollapsesADuplicateSpelledDifferently(t *testing.T) {
	f := &fakeClaims{}
	rec := serve(t, Matches(Deps{Claims: f}), claimBody(matchID.String(), "allocator", playerID.String(), strings.ToUpper(playerID.String())), nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204 (body %s)", rec.Code, rec.Body.String())
	}
	if f.calls != 1 {
		t.Fatalf("ObserveMatch calls = %d, want 1", f.calls)
	}
}

// TestMatchesDecodesStrictly: the shapes decode must refuse on this route, beyond an unknown
// field. Each is 400 invalid_body and writes nothing.
func TestMatchesDecodesStrictly(t *testing.T) {
	one := `{"match_id":"` + matchID.String() + `","source":"s","player_ids":["` + playerID.String() + `"]}`
	cases := map[string]string{
		"two objects":           one + one,
		"trailing garbage":      one + "x",
		"player_ids not a list": `{"match_id":"` + matchID.String() + `","source":"s","player_ids":"` + playerID.String() + `"}`,
		"a number for an id":    `{"match_id":"` + matchID.String() + `","source":"s","player_ids":[1]}`,
		"not an object":         `[` + one + `]`,
		"over the size limit":   `{"match_id":"` + matchID.String() + `","source":"` + strings.Repeat("s", maxBodyBytes) + `","player_ids":["` + playerID.String() + `"]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fakeClaims{}
			rec := serve(t, Matches(Deps{Claims: f}), body, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %.200s)", rec.Code, rec.Body.String())
			}
			if code := errorCode(t, rec); code != "invalid_body" {
				t.Errorf("code = %q, want invalid_body", code)
			}
			if f.calls != 0 {
				t.Errorf("ObserveMatch called %d times, want 0", f.calls)
			}
		})
	}

	// A null list is not a decode error but is still no players.
	f := &fakeClaims{}
	rec := serve(t, Matches(Deps{Claims: f}), `{"match_id":"`+matchID.String()+`","source":"s","player_ids":null}`, nil)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "no_players" {
		t.Errorf("null player_ids: status = %d, body %s, want 400 no_players", rec.Code, rec.Body.String())
	}
}
