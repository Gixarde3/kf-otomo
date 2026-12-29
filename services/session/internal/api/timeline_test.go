package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/session/internal/events"
)

// fakeHistory is a player's stream, oldest first.
type fakeHistory struct {
	stream []events.Event
	err    error
}

func (f *fakeHistory) Retained(context.Context, string) ([]events.Event, error) {
	return f.stream, f.err
}

func event(seq int64, typ, payload string) events.Event {
	return events.Event{Seq: seq, At: 1_800_000_000_000 + seq, Type: typ, Payload: json.RawMessage(payload)}
}

func timeline(t *testing.T, h *Handlers, query string) (*httptest.ResponseRecorder, timelinePage) {
	t.Helper()
	rec := staffCall(t, h, http.MethodGet, "/players/{id}/timeline", "/players/"+testPlayer.String()+"/timeline"+query, "")
	var got timelinePage
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode %s: %v", rec.Body, err)
		}
	}
	return rec, got
}

// The kinds are 06-admin-webui §7.5's fixed enum, newest first, and an event that is not
// on the map is left off rather than shown under a type name staff never agreed.
func TestTimelineMapsEventsToTheFixedKinds(t *testing.T) {
	h := &Handlers{History: &fakeHistory{stream: []events.Event{
		event(1, events.TypeFriendRequest, `{"from":"someone"}`),
		event(2, events.TypePartyUpdated, `{"party_id":"p1"}`),
		event(3, events.TypePartyKicked, `{"party_id":"p1"}`),
		event(4, events.TypeMatchFound, `{"match_id":"m1","party_id":"p2"}`),
		event(5, events.TypeMatchReturned, `{"match_id":"m1","reason":"ended"}`),
		event(6, events.TypePartyDisbanded, `{"party_id":"p2"}`),
	}}}
	rec, got := timeline(t, h, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("timeline = %d %s", rec.Code, rec.Body)
	}
	want := []string{"party_disbanded", "match_ended", "matched", "party_left"}
	if len(got.Events) != len(want) {
		t.Fatalf("events = %+v, want kinds %v", got.Events, want)
	}
	for i, kind := range want {
		if got.Events[i].Kind != kind {
			t.Errorf("event %d = %s, want %s", i, got.Events[i].Kind, kind)
		}
	}
	if d := got.Events[1].Detail; d.MatchID != "m1" || d.Reason != "ended" {
		t.Errorf("detail = %+v", d)
	}
	if got.NextCursor != nil {
		t.Errorf("next_cursor = %q on the only page", *got.NextCursor)
	}
}

// Rule 15: match.found and party.launching carry a join credential. The detail is a
// closed struct, so it cannot reach the response.
func TestTimelineNeverCarriesAJoinCredential(t *testing.T) {
	h := &Handlers{History: &fakeHistory{stream: []events.Event{
		event(1, events.TypeMatchFound, `{"match_id":"m1","placement":{"endpoint":{"address":"play.example.com"},"credential":{"value":"eyJ-secret"}}}`),
		event(2, events.TypePartyLaunching, `{"party_id":"p1","ticket":"eyJ-secret","address":"play.example.com","port":27000}`),
	}}}
	rec, got := timeline(t, h, "")
	if len(got.Events) != 2 {
		t.Fatalf("events = %+v", got.Events)
	}
	for _, leak := range []string{"eyJ", "credential", "ticket", "play.example.com", "27000"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("the timeline carries %q: %s", leak, rec.Body)
		}
	}
}

// A player's stream also holds what happens to their friends and party members, and those
// are not this player's timeline.
func TestTimelineKeepsOnlyThePlayersOwnEvents(t *testing.T) {
	h := &Handlers{History: &fakeHistory{stream: []events.Event{
		event(1, events.TypePresenceChange, `{"player_id":"`+otherPlayer+`","status":"away"}`),
		event(2, events.TypePartyLoadoutChanged, `{"player_id":"`+otherPlayer+`","party_id":"p1"}`),
		event(3, events.TypePresenceChange, `{"player_id":"`+testPlayer.String()+`","status":"in_game"}`),
	}}}
	_, got := timeline(t, h, "")
	if len(got.Events) != 1 || got.Events[0].Detail.Status != "in_game" {
		t.Errorf("events = %+v", got.Events)
	}
}

func TestTimelinePagesNewestFirstWithoutRepeats(t *testing.T) {
	var stream []events.Event
	for i := int64(1); i <= 5; i++ {
		stream = append(stream, event(i, events.TypePartyDisbanded, `{"party_id":"p`+string(rune('0'+i))+`"}`))
	}
	h := &Handlers{History: &fakeHistory{stream: stream}}

	var parties []string
	query := "?limit=2"
	for pages := 0; ; pages++ {
		if pages > 4 {
			t.Fatal("the cursor never ended")
		}
		_, got := timeline(t, h, query)
		for _, ev := range got.Events {
			parties = append(parties, ev.Detail.PartyID)
		}
		if got.NextCursor == nil {
			break
		}
		query = "?limit=2&cursor=" + *got.NextCursor
	}
	if strings.Join(parties, ",") != "p5,p4,p3,p2,p1" {
		t.Errorf("paged %v", parties)
	}
}

func TestTimelineRefusals(t *testing.T) {
	h := &Handlers{History: &fakeHistory{}}
	for _, q := range []string{"?limit=0", "?limit=101", "?limit=x", "?cursor=!!"} {
		if rec, _ := timeline(t, h, q); rec.Code != http.StatusBadRequest {
			t.Errorf("timeline%s = %d, want 400", q, rec.Code)
		}
	}
	rec := staffCall(t, h, http.MethodGet, "/players/{id}/timeline", "/players/not-a-uuid/timeline", "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a bad id = %d, want 400", rec.Code)
	}

	h = &Handlers{History: &fakeHistory{err: errors.New("valkey is down")}}
	if rec, _ := timeline(t, h, ""); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "valkey") {
		t.Errorf("an unreadable stream = %d %s", rec.Code, rec.Body)
	}

	// A quiet player is an empty list, not an error.
	h = &Handlers{History: &fakeHistory{}}
	if rec, got := timeline(t, h, ""); rec.Code != http.StatusOK || got.Events == nil || !strings.Contains(rec.Body.String(), `"events":[]`) {
		t.Errorf("a quiet player = %d %s", rec.Code, rec.Body)
	}
}
