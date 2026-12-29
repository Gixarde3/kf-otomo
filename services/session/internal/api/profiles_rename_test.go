package api

// What a rename from the game answers, and who it tells.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/rules"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// renamingProfiles is fakeProfiles with a rename that behaves like the store's: it stamps
// name_changed_at and says whether the row changed.
type renamingProfiles struct {
	*fakeProfiles
	at time.Time
}

func (f *renamingProfiles) RenameProfile(ctx context.Context, id uuid.UUID, name string, cooldown time.Duration) (store.Profile, error) {
	before, _ := f.fakeProfiles.GetProfile(ctx, id)
	p, err := f.fakeProfiles.RenameProfile(ctx, id, name, cooldown)
	if err != nil {
		return p, err
	}
	p.Renamed = false
	if name != before.DisplayName {
		at := f.at
		p.NameChangedAt, p.Renamed = &at, true
		f.mu.Lock()
		f.profiles[id] = p
		f.mu.Unlock()
	}
	return p, nil
}

func (f *renamingProfiles) RenameProfileUnique(ctx context.Context, id uuid.UUID, name string, cooldown time.Duration) (store.Profile, error) {
	return f.RenameProfile(ctx, id, name, cooldown)
}

func newRenaming() *renamingProfiles {
	return &renamingProfiles{fakeProfiles: newFakeProfiles(), at: time.Now().UTC()}
}

type fakeFriendIDs struct {
	ids []string
	err error
}

func (f fakeFriendIDs) AcceptedFriends(context.Context, string) ([]string, error) {
	return f.ids, f.err
}

// errorDetails decodes a COM-5 error's details object into out.
func errorDetails(t *testing.T, body []byte, out any) {
	t.Helper()
	var env struct {
		Error struct {
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("not an error envelope: %s", body)
	}
	if len(env.Error.Details) == 0 {
		t.Fatalf("no details in %s", body)
	}
	if err := json.Unmarshal(env.Error.Details, out); err != nil {
		t.Fatalf("details %s: %v", env.Error.Details, err)
	}
}

type profileWire struct {
	DisplayName   string            `json:"display_name"`
	Discriminator int               `json:"discriminator"`
	Display       map[string]string `json:"display"`
	NextRenameAt  *time.Time        `json:"next_rename_at"`
}

func decodeProfile(t *testing.T, body []byte) (profileWire, map[string]json.RawMessage) {
	t.Helper()
	var p profileWire
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("profile %s: %v", body, err)
	}
	_ = json.Unmarshal(body, &raw)
	return p, raw
}

// TestRenameRefusalNamesTheRule: every refused name keeps the stable code
// invalid_display_name and says which rule failed, with the length limits in force.
func TestRenameRefusalNamesTheRule(t *testing.T) {
	h := &Handlers{Profiles: newFakeProfiles()}
	call(t, h, http.MethodPost, "/me/init", "")

	for _, tt := range []struct{ body, rule string }{
		{`{}`, rules.RuleRequired},
		{`{"display_name":"ab"}`, rules.RuleLength},
		{`{"display_name":"abcdefghijklmnopq"}`, rules.RuleLength},
		{`{"display_name":"no spaces"}`, rules.RuleCharacters},
		{`{"display_name":"Admin"}`, rules.RuleReserved},
	} {
		rec := call(t, h, http.MethodPatch, "/me", tt.body)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != "invalid_display_name" {
			t.Errorf("PATCH /me %s = %d %s, want 400 invalid_display_name", tt.body, rec.Code, rec.Body)
			continue
		}
		var d struct {
			Rule      string `json:"rule"`
			MinLength int    `json:"min_length"`
			MaxLength int    `json:"max_length"`
		}
		errorDetails(t, rec.Body.Bytes(), &d)
		if d.Rule != tt.rule || d.MinLength != 3 || d.MaxLength != 16 {
			t.Errorf("PATCH /me %s details = %+v, want rule %q and lengths 3 to 16", tt.body, d, tt.rule)
		}
	}
}

// TestRenameRuleDetailsFollowTheRules: the limits in the details are the ones in force for
// this request, not the defaults.
func TestRenameRuleDetailsFollowTheRules(t *testing.T) {
	strict := rules.Defaults()
	strict.Names.MinLength, strict.Names.MaxLength = 5, 8
	h := &Handlers{Profiles: newFakeProfiles(), Rules: rules.Static{R: strict}}
	call(t, h, http.MethodPost, "/me/init", "")

	rec := call(t, h, http.MethodPatch, "/me", `{"display_name":"abcd"}`)
	var d struct {
		Rule      string `json:"rule"`
		MinLength int    `json:"min_length"`
		MaxLength int    `json:"max_length"`
	}
	errorDetails(t, rec.Body.Bytes(), &d)
	if d.Rule != rules.RuleLength || d.MinLength != 5 || d.MaxLength != 8 {
		t.Errorf("details = %+v, want length 5 to 8", d)
	}
}

// TestRenameCooldownBodyCarriesTheTimeLeft: the 429 keeps rate_limit_exceeded and
// Retry-After, and its details carry the same seconds, the time and the cooldown.
func TestRenameCooldownBodyCarriesTheTimeLeft(t *testing.T) {
	fake := newFakeProfiles()
	h := &Handlers{Profiles: fake}
	call(t, h, http.MethodPost, "/me/init", "")

	retryAt := time.Now().Add(90 * time.Minute)
	fake.renameErr = &store.RenameTooSoonError{RetryAt: retryAt}
	rec := call(t, h, http.MethodPatch, "/me", `{"display_name":"Tanuki"}`)
	if rec.Code != http.StatusTooManyRequests || errCode(t, rec) != "rate_limit_exceeded" {
		t.Fatalf("= %d %s, want 429 rate_limit_exceeded", rec.Code, rec.Body)
	}
	var d struct {
		RetryAfterSeconds int64     `json:"retry_after_seconds"`
		RetryAt           time.Time `json:"retry_at"`
		CooldownHours     int       `json:"cooldown_hours"`
	}
	errorDetails(t, rec.Body.Bytes(), &d)
	header, _ := strconv.ParseInt(rec.Header().Get("Retry-After"), 10, 64)
	if d.RetryAfterSeconds != header || header < 5390 || header > 5400 {
		t.Errorf("retry_after_seconds %d, Retry-After %d, want the same, about 5400", d.RetryAfterSeconds, header)
	}
	if d.RetryAt.Sub(retryAt).Abs() > time.Second {
		t.Errorf("retry_at = %v, want %v", d.RetryAt, retryAt)
	}
	if d.CooldownHours != 24 {
		t.Errorf("cooldown_hours = %d, want 24", d.CooldownHours)
	}
}

// TestNextRenameAt: GET /me and the PATCH /me answer carry next_rename_at, always as a member:
// null before any rename and when the cooldown is over or off, and the end of the cooldown
// otherwise.
func TestNextRenameAt(t *testing.T) {
	fake := newRenaming()
	h := &Handlers{Profiles: fake}
	call(t, h, http.MethodPost, "/me/init", "")

	rec := call(t, h, http.MethodGet, "/me", "")
	p, raw := decodeProfile(t, rec.Body.Bytes())
	if _, ok := raw["next_rename_at"]; !ok || p.NextRenameAt != nil {
		t.Errorf("GET /me before any rename = %s, want next_rename_at null", rec.Body)
	}

	rec = call(t, h, http.MethodPatch, "/me", `{"display_name":"Tanuki"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename = %d %s", rec.Code, rec.Body)
	}
	p, _ = decodeProfile(t, rec.Body.Bytes())
	want := fake.at.Add(24 * time.Hour)
	if p.NextRenameAt == nil || p.NextRenameAt.Sub(want).Abs() > time.Second {
		t.Errorf("PATCH /me next_rename_at = %v, want %v", p.NextRenameAt, want)
	}
	p, _ = decodeProfile(t, call(t, h, http.MethodGet, "/me", "").Body.Bytes())
	if p.NextRenameAt == nil || p.NextRenameAt.Sub(want).Abs() > time.Second {
		t.Errorf("GET /me after the rename next_rename_at = %v, want %v", p.NextRenameAt, want)
	}

	// The cooldown is over: the last rename was 25 hours ago.
	fake.mu.Lock()
	old := time.Now().Add(-25 * time.Hour)
	pr := fake.profiles[testPlayer]
	pr.NameChangedAt = &old
	fake.profiles[testPlayer] = pr
	fake.mu.Unlock()
	if p, _ = decodeProfile(t, call(t, h, http.MethodGet, "/me", "").Body.Bytes()); p.NextRenameAt != nil {
		t.Errorf("next_rename_at after the cooldown = %v, want null", p.NextRenameAt)
	}

	// No cooldown at all.
	off := rules.Defaults()
	off.Names.RenameCooldownHours = 0
	h.Rules = rules.Static{R: off}
	if p, _ = decodeProfile(t, call(t, h, http.MethodPatch, "/me", `{"display_name":"Kitsune"}`).Body.Bytes()); p.NextRenameAt != nil {
		t.Errorf("next_rename_at with no cooldown = %v, want null", p.NextRenameAt)
	}
}

// TestRenameAnswersTheDisplayMap: the PATCH /me answer is the GET /me profile, display map
// included, not a profile with display null.
func TestRenameAnswersTheDisplayMap(t *testing.T) {
	disp := newFakeDisplay()
	disp.slots["badge"] = "badge_founder"
	h := &Handlers{Profiles: newRenaming(), Display: disp}
	call(t, h, http.MethodPost, "/me/init", "")

	rec := call(t, h, http.MethodPatch, "/me", `{"display_name":"Tanuki"}`)
	p, _ := decodeProfile(t, rec.Body.Bytes())
	if p.DisplayName != "Tanuki" || p.Display["badge"] != "badge_founder" {
		t.Errorf("PATCH /me = %s, want the new name and the display map", rec.Body)
	}

	// No display store: the map is {} as on GET /me, never null.
	h = &Handlers{Profiles: newRenaming()}
	call(t, h, http.MethodPost, "/me/init", "")
	_, raw := decodeProfile(t, call(t, h, http.MethodPatch, "/me", `{"display_name":"Tanuki"}`).Body.Bytes())
	if string(raw["display"]) != "{}" {
		t.Errorf("display without a store = %s, want {}", raw["display"])
	}
}

func renamedTo(pub *recordingPublisher) []string {
	pub.mu.Lock()
	defer pub.mu.Unlock()
	var out []string
	for _, n := range pub.published {
		if n.Type == events.TypeProfileRenamed {
			out = append(out, n.PlayerID)
		}
	}
	sort.Strings(out)
	return out
}

// TestRenameTellsFriendsAndPartyOnce: a saved rename sends profile.renamed to every accepted
// friend and every other party member, once each even when someone is both, and never to the
// player. The payload is the new name and number.
func TestRenameTellsFriendsAndPartyOnce(t *testing.T) {
	const friendA = "018f4a3e-1c2d-7abc-8def-0000000000a1"
	const friendB = "018f4a3e-1c2d-7abc-8def-0000000000b2"
	pub := &recordingPublisher{}
	h := &Handlers{
		Profiles:  newRenaming(),
		Publisher: pub,
		// otherPlayer is a friend and in the party.
		FriendIDs: fakeFriendIDs{ids: []string{friendA, otherPlayer, friendB}},
		Parties:   &fakeParties{party: sampleParty()},
	}
	call(t, h, http.MethodPost, "/me/init", "")

	rec := call(t, h, http.MethodPatch, "/me", `{"display_name":"Tanuki"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename = %d %s", rec.Code, rec.Body)
	}
	want := []string{friendA, friendB, otherPlayer}
	sort.Strings(want)
	if got := renamedTo(pub); !equalStrings(got, want) {
		t.Fatalf("profile.renamed went to %v, want %v", got, want)
	}
	pub.mu.Lock()
	payload := pub.published[0].Payload
	pub.mu.Unlock()
	if payload["player_id"] != testPlayer.String() || payload["display_name"] != "Tanuki" || payload["discriminator"] != 4417 {
		t.Errorf("payload = %v, want the player, Tanuki and 4417", payload)
	}

	// The same name again changes nothing and tells nobody.
	pub.mu.Lock()
	pub.published = nil
	pub.mu.Unlock()
	call(t, h, http.MethodPatch, "/me", `{"display_name":"Tanuki"}`)
	if got := renamedTo(pub); len(got) != 0 {
		t.Errorf("a rename to the same name was announced to %v", got)
	}
}

// TestRenameStillTellsThePartyWhenFriendsCannotBeRead: the rename is saved, so a friend list
// that fails to load costs only the friends' events, and a player in no party tells friends.
func TestRenameStillTellsThePartyWhenFriendsCannotBeRead(t *testing.T) {
	pub := &recordingPublisher{}
	h := &Handlers{
		Profiles:  newRenaming(),
		Publisher: pub,
		FriendIDs: fakeFriendIDs{err: errors.New("connection reset")},
		Parties:   &fakeParties{party: sampleParty()},
	}
	call(t, h, http.MethodPost, "/me/init", "")
	if rec := call(t, h, http.MethodPatch, "/me", `{"display_name":"Tanuki"}`); rec.Code != http.StatusOK {
		t.Fatalf("rename = %d %s", rec.Code, rec.Body)
	}
	if got := renamedTo(pub); !equalStrings(got, []string{otherPlayer}) {
		t.Errorf("profile.renamed went to %v, want the party member only", got)
	}

	const friend = "018f4a3e-1c2d-7abc-8def-0000000000c3"
	pub = &recordingPublisher{}
	h = &Handlers{
		Profiles:  newRenaming(),
		Publisher: pub,
		FriendIDs: fakeFriendIDs{ids: []string{friend}},
		Parties:   &fakeParties{err: store.ErrNotInParty},
	}
	call(t, h, http.MethodPost, "/me/init", "")
	call(t, h, http.MethodPatch, "/me", `{"display_name":"Tanuki"}`)
	if got := renamedTo(pub); !equalStrings(got, []string{friend}) {
		t.Errorf("profile.renamed with no party went to %v, want the friend", got)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestProfileRenamedIsAKnownEvent: the publisher refuses unknown types, so the new type must
// be on the closed list.
func TestProfileRenamedIsAKnownEvent(t *testing.T) {
	if !events.KnownType(events.TypeProfileRenamed) || events.TypeProfileRenamed != "profile.renamed" {
		t.Error("profile.renamed is not a known event type")
	}
}
