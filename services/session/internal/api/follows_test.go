package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// fakeFollows records who each change was made for and returns canned answers, so the
// status mapping and the response shapes can be checked without Postgres.
type fakeFollows struct {
	err       error
	found     string
	lookedUp  []string // "name#disc" as resolved
	actors    []string // the follower every write was made for
	targets   []string
	since     time.Time
	followers []store.Follow
	following []store.Follow
	counts    [2]int
}

func (f *fakeFollows) FindPlayer(_ context.Context, name string, disc int) (string, error) {
	f.lookedUp = append(f.lookedUp, fmt.Sprintf("%s#%d", name, disc))
	if f.found == "" {
		return "", store.ErrPlayerNotFound
	}
	return f.found, nil
}

func (f *fakeFollows) Follow(_ context.Context, actor, target string) (store.Follow, error) {
	f.actors, f.targets = append(f.actors, actor), append(f.targets, target)
	return store.Follow{PlayerID: target, DisplayName: "Kitsune", Discriminator: 12, Since: f.since}, f.err
}

func (f *fakeFollows) Unfollow(_ context.Context, actor, target string) error {
	f.actors, f.targets = append(f.actors, actor), append(f.targets, target)
	return f.err
}

func (f *fakeFollows) ListFollowers(context.Context, string) ([]store.Follow, error) {
	return f.followers, f.err
}

func (f *fakeFollows) ListFollowing(context.Context, string) ([]store.Follow, error) {
	return f.following, f.err
}

func (f *fakeFollows) FollowCounts(context.Context, string) (int, int, error) {
	return f.counts[0], f.counts[1], f.err
}

// TestFollowPlayerByTag: a follow is addressed by display name and discriminator, resolved
// by the same lookup the friend request uses, and the store is told the token's subject is
// the follower — never an id from the request.
func TestFollowPlayerByTag(t *testing.T) {
	ff := &fakeFollows{found: friendID, since: time.Unix(1700000000, 0).UTC()}
	h := &Handlers{Follows: ff}

	rec := partyCall(t, h, t.Context(), http.MethodPost, "/follows", "/follows",
		`{"display_name":" Kitsune ","discriminator":12}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("follow = %d %s", rec.Code, rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["player_id"] != friendID || body["display_name"] != "Kitsune" || body["discriminator"] != float64(12) {
		t.Errorf("body = %v, want the player followed", body)
	}
	if _, ok := body["since"].(string); !ok {
		t.Errorf("since = %#v, want a timestamp", body["since"])
	}
	if len(ff.lookedUp) != 1 || ff.lookedUp[0] != "Kitsune#12" {
		t.Errorf("looked up %v, want [Kitsune#12]", ff.lookedUp)
	}
	if len(ff.actors) != 1 || ff.actors[0] != testPlayer.String() || ff.targets[0] != friendID {
		t.Errorf("follow made for %v -> %v, want the token's subject -> the resolved player", ff.actors, ff.targets)
	}
}

// TestFollowBodyCannotNameTheSubject: the follower is the token, so a body that tries to
// name one is not a body this route accepts. Unknown fields are refused outright, which is
// what stops "follow as someone else" from being expressible at all. player_id is not such a
// field: it names the *target* (the id form of a follow), so a body carrying it beside a tag
// is refused as two addressing forms at once, and still never reaches the store.
func TestFollowBodyCannotNameTheSubject(t *testing.T) {
	for _, c := range []struct{ body, code string }{
		{`{"display_name":"Kitsune","discriminator":12,"player_id":"` + otherPlayer + `"}`, "invalid_player_tag"},
		{`{"display_name":"Kitsune","discriminator":12,"follower_id":"` + otherPlayer + `"}`, "invalid_body"},
	} {
		body := c.body
		ff := &fakeFollows{found: friendID}
		rec := partyCall(t, &Handlers{Follows: ff}, t.Context(), http.MethodPost, "/follows", "/follows", body)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != c.code {
			t.Errorf("%s = %d %s, want 400 %s", body, rec.Code, rec.Body, c.code)
		}
		if len(ff.actors) != 0 {
			t.Errorf("%s reached the store as %v", body, ff.actors)
		}
	}
}

func TestFollowInvalidTag(t *testing.T) {
	h := &Handlers{Follows: &fakeFollows{found: friendID}}
	for _, c := range []struct{ body, code string }{
		{`{"display_name":"Kitsune","discriminator":"12"}`, "invalid_body"},
		{`{"display_name":"Kitsune"}`, "invalid_player_tag"},
		{`{"display_name":"  ","discriminator":12}`, "invalid_player_tag"},
		{`{"display_name":"Kitsune","discriminator":0}`, "invalid_player_tag"},
		{`{"display_name":"Kitsune","discriminator":10000}`, "invalid_player_tag"},
	} {
		rec := partyCall(t, h, t.Context(), http.MethodPost, "/follows", "/follows", c.body)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != c.code {
			t.Errorf("%s = %d %s, want 400 %s", c.body, rec.Code, rec.Body, c.code)
		}
	}
}

// TestFollowErrors maps every follow outcome onto the answer the contract names. The codes
// are the friend routes' codes for the same situations, so a client has one vocabulary.
func TestFollowErrors(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{store.ErrBlocked, http.StatusForbidden, "blocked"},
		{store.ErrPlayerNotFound, http.StatusNotFound, "player_not_found"},
		{store.ErrProfileNotFound, http.StatusNotFound, "profile_not_found"},
		{store.ErrTargetIsYourself, http.StatusBadRequest, "invalid_target"},
		{errors.New("db down"), http.StatusInternalServerError, "internal_error"},
	} {
		h := &Handlers{Follows: &fakeFollows{found: friendID, err: c.err}}
		rec := partyCall(t, h, t.Context(), http.MethodPost, "/follows", "/follows",
			`{"display_name":"Kitsune","discriminator":12}`)
		if rec.Code != c.status || errCode(t, rec) != c.code {
			t.Errorf("%v = %d %s, want %d %s", c.err, rec.Code, rec.Body, c.status, c.code)
		}
	}
	// The lookup's own 404 goes through the same mapping.
	rec := partyCall(t, &Handlers{Follows: &fakeFollows{}}, t.Context(), http.MethodPost, "/follows", "/follows",
		`{"display_name":"Nobody","discriminator":1}`)
	if rec.Code != http.StatusNotFound || errCode(t, rec) != "player_not_found" {
		t.Errorf("unknown player = %d %s", rec.Code, rec.Body)
	}
}

// TestFollowListShapes: both lists carry the name and discriminator a client renders, an
// empty list is [] rather than missing, and the count answers both directions.
func TestFollowListShapes(t *testing.T) {
	since := time.Unix(1700000000, 0).UTC()
	ff := &fakeFollows{
		followers: []store.Follow{{PlayerID: friendID, DisplayName: "Kitsune", Discriminator: 12, Since: since}},
		following: []store.Follow{
			{PlayerID: friendID, DisplayName: "Kitsune", Discriminator: 12, Since: since},
			{PlayerID: otherPlayer, DisplayName: "Tanuki", Discriminator: 7, Since: since},
		},
		counts: [2]int{1, 2},
	}
	h := &Handlers{Follows: ff}

	rec := partyCall(t, h, t.Context(), http.MethodGet, "/follows/followers", "/follows/followers", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET followers = %d %s", rec.Code, rec.Body)
	}
	var got struct {
		Followers []map[string]any `json:"followers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Followers) != 1 || got.Followers[0]["display_name"] != "Kitsune" || got.Followers[0]["discriminator"] != float64(12) {
		t.Errorf("followers = %v", got.Followers)
	}

	rec = partyCall(t, h, t.Context(), http.MethodGet, "/follows/following", "/follows/following", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET following = %d %s", rec.Code, rec.Body)
	}
	var gotFollowing struct {
		Following []map[string]any `json:"following"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &gotFollowing); err != nil {
		t.Fatal(err)
	}
	if len(gotFollowing.Following) != 2 || gotFollowing.Following[1]["discriminator"] != float64(7) {
		t.Errorf("following = %v", gotFollowing.Following)
	}

	// Empty is an empty list, not null and not a missing key.
	rec = partyCall(t, &Handlers{Follows: &fakeFollows{}}, t.Context(), http.MethodGet, "/follows/followers", "/follows/followers", "")
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, `"followers":[]`) {
		t.Errorf("empty followers = %d %s", rec.Code, body)
	}

	rec = partyCall(t, h, t.Context(), http.MethodGet, "/follows/count", "/follows/count", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET count = %d %s", rec.Code, rec.Body)
	}
	if body := rec.Body.String(); !strings.Contains(body, `"followers":1`) || !strings.Contains(body, `"following":2`) {
		t.Errorf("count = %s, want 1 follower and 2 following", body)
	}
}

// TestFollowAnswers: unfollow is 204 and idempotent at the handler level, and a malformed
// id is a 400 before the store is called.
func TestFollowAnswers(t *testing.T) {
	ff := &fakeFollows{}
	h := &Handlers{Follows: ff}
	for range 2 {
		rec := partyCall(t, h, t.Context(), http.MethodDelete, "/follows/{player_id}", "/follows/"+friendID, "")
		if rec.Code != http.StatusNoContent {
			t.Errorf("unfollow = %d %s, want 204", rec.Code, rec.Body)
		}
	}
	if len(ff.actors) != 2 || ff.actors[0] != testPlayer.String() || ff.targets[0] != friendID {
		t.Errorf("unfollow made for %v -> %v", ff.actors, ff.targets)
	}
	before := len(ff.actors)
	rec := partyCall(t, h, t.Context(), http.MethodDelete, "/follows/{player_id}", "/follows/not-a-uuid", "")
	if rec.Code != http.StatusBadRequest || errCode(t, rec) != "invalid_player_id" {
		t.Errorf("bad id = %d %s, want 400 invalid_player_id", rec.Code, rec.Body)
	}
	if len(ff.actors) != before {
		t.Error("a malformed id reached the store")
	}
}

// TestFollowRoutesAreThePlayersOwn: the role matrix for this surface. Every follow route is
// a player route at the lowest bar — a player token, and only for the subject that token
// names — and none of them takes a follower id in its path. The one id a route does take is
// the *target* of an unfollow.
func TestFollowRoutesAreThePlayersOwn(t *testing.T) {
	want := map[string]bool{
		"/api/player/session/follows":             true, // POST
		"/api/player/session/follows/{player_id}": true, // DELETE: the target, not the subject
		"/api/player/session/follows/followers":   true,
		"/api/player/session/follows/following":   true,
		"/api/player/session/follows/count":       true,
	}
	seen := map[string]bool{}
	for _, rt := range Routes() {
		if !strings.Contains(rt.Path, "/follows") {
			continue
		}
		seen[rt.Path] = true
		if rt.Group != GroupPlayer {
			t.Errorf("%s %s is in group %s, want player", rt.Method, rt.Path, rt.Group)
		}
		if rt.MinRole != auth.RoleNone {
			t.Errorf("%s %s needs role %v, want none: there is no staff follow route", rt.Method, rt.Path, rt.MinRole)
		}
		if strings.Contains(rt.Path, "{follower_id}") || strings.Contains(rt.Path, "{player_id}/follows") {
			t.Errorf("%s takes the follower in its path", rt.Path)
		}
	}
	for path := range want {
		if !seen[path] {
			t.Errorf("route %s is missing from the table", path)
		}
	}
	if len(seen) != len(want) {
		t.Errorf("the table has %d follow routes, want %d: %v", len(seen), len(want), seen)
	}
}

// TestFollowByID: {"player_id"} skips the tag lookup and follows that id as the token's
// subject; the answer is the same shape as by tag.
func TestFollowByID(t *testing.T) {
	ff := &fakeFollows{since: time.Unix(1700000000, 0).UTC()}
	h := &Handlers{Follows: ff}
	for i := 0; i < 2; i++ { // a retried tap is the same answer
		rec := partyCall(t, h, t.Context(), http.MethodPost, "/follows", "/follows",
			`{"player_id":"`+friendID+`"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("follow by id = %d %s", rec.Code, rec.Body)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["player_id"] != friendID {
			t.Errorf("body = %v, want the player followed", body)
		}
	}
	if len(ff.lookedUp) != 0 {
		t.Errorf("tag lookups %v, want none for an id", ff.lookedUp)
	}
	if len(ff.actors) != 2 || ff.actors[0] != testPlayer.String() || ff.targets[0] != friendID {
		t.Errorf("follow made %v -> %v", ff.actors, ff.targets)
	}
}

// TestFollowAddressing: neither form, both forms, and a malformed id are refused before the
// store is touched, each with its code.
func TestFollowAddressing(t *testing.T) {
	for _, c := range []struct{ body, code string }{
		{`{}`, "invalid_player_tag"},
		{`{"display_name":"Kitsune","discriminator":12,"player_id":"` + friendID + `"}`, "invalid_player_tag"},
		{`{"discriminator":12,"player_id":"` + friendID + `"}`, "invalid_player_tag"},
		{`{"player_id":"not-a-uuid"}`, "invalid_player_id"},
	} {
		ff := &fakeFollows{found: friendID}
		rec := partyCall(t, &Handlers{Follows: ff}, t.Context(), http.MethodPost, "/follows", "/follows", c.body)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != c.code {
			t.Errorf("%s = %d %s, want 400 %s", c.body, rec.Code, rec.Body, c.code)
		}
		if c.code == "invalid_player_tag" && !strings.Contains(rec.Body.String(), "not both") {
			t.Errorf("%s: message %s lacks the addressing hint", c.body, rec.Body)
		}
		if len(ff.actors)+len(ff.lookedUp) != 0 {
			t.Errorf("%s reached the store", c.body)
		}
	}
}

// TestFollowByIDErrors: the store's refusals map as they do for a tag: unknown id 404, self
// 400, blocked 403.
func TestFollowByIDErrors(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
		code   string
	}{
		{store.ErrPlayerNotFound, http.StatusNotFound, "player_not_found"},
		{store.ErrTargetIsYourself, http.StatusBadRequest, "invalid_target"},
		{store.ErrBlocked, http.StatusForbidden, "blocked"},
	} {
		h := &Handlers{Follows: &fakeFollows{err: c.err}}
		rec := partyCall(t, h, t.Context(), http.MethodPost, "/follows", "/follows", `{"player_id":"`+friendID+`"}`)
		if rec.Code != c.status || errCode(t, rec) != c.code {
			t.Errorf("%v = %d %s, want %d %s", c.err, rec.Code, rec.Body, c.status, c.code)
		}
	}
}
