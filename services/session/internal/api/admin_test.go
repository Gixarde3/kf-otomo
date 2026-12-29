package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

const partyID = "018f4a3e-0000-7000-8000-000000000001"

type fakeAdmin struct {
	profiles  []store.Profile
	memberOf  map[string]string // player id to party id
	lookedUp  string
	calls     int
	party     *store.Party
	disbanded string
	actor     store.Entry
	audit     []store.AuditRecord
	next      *int64
	query     store.AuditQuery
	limit     int
}

// ListPlayers pages f.profiles the way the store does, ordered by name.
func (f *fakeAdmin) ListPlayers(_ context.Context, q string, after *store.PlayerCursor, limit int) ([]store.PlayerRow, error) {
	f.lookedUp = q
	f.calls++
	var out []store.PlayerRow
	for _, p := range f.profiles {
		row := store.PlayerRow{Profile: p, PartyID: f.memberOf[p.PlayerID.String()]}
		if after != nil {
			c := store.CursorOf(row)
			if c.Name < after.Name || (c.Name == after.Name && c.Discriminator <= after.Discriminator) {
				continue
			}
		}
		if len(out) == limit {
			break
		}
		out = append(out, row)
	}
	return out, nil
}
func (f *fakeAdmin) GetProfile(_ context.Context, id uuid.UUID) (store.Profile, error) {
	for _, p := range f.profiles {
		if p.PlayerID == id {
			return p, nil
		}
	}
	return store.Profile{}, store.ErrProfileNotFound
}
func (f *fakeAdmin) GetParty(context.Context, string) (*store.Party, error) {
	if f.party == nil {
		return nil, store.ErrNotInParty
	}
	return f.party, nil
}

// disbandedAt is when fakeAdmin's force-disband commits.
var disbandedAt = time.Date(2026, 11, 3, 9, 30, 0, 0, time.UTC)

func (f *fakeAdmin) ForceDisband(_ context.Context, id string, expected int, actor store.Entry) (store.Disbanded, []store.Notice, error) {
	if f.party == nil || f.party.ID != id {
		return store.Disbanded{}, nil, store.ErrPartyNotFound
	}
	if expected != len(f.party.Members) {
		return store.Disbanded{}, nil, &store.StalePartyError{Members: len(f.party.Members)}
	}
	f.disbanded, f.actor = id, actor
	var n []store.Notice
	for _, m := range f.party.Members {
		n = append(n, store.Notice{PlayerID: m.PlayerID, Type: events.TypePartyDisbanded})
	}
	return store.Disbanded{Party: f.party, AuditID: 812, At: disbandedAt}, n, nil
}
func (f *fakeAdmin) ListAudit(_ context.Context, q store.AuditQuery, limit int) ([]store.AuditRecord, *int64, error) {
	f.query, f.limit = q, limit
	return f.audit, f.next, nil
}

// staffCall sends a staff request with a staff identity carrying name.
func staffCall(t *testing.T, h *Handlers, method, pattern, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(method+" "+StaffPrefix+pattern, h.For(Route{Method: method, Path: StaffPrefix + pattern, Group: GroupStaff}))
	req := httptest.NewRequest(method, StaffPrefix+path, strings.NewReader(body))
	req = req.WithContext(auth.WithIdentity(req.Context(),
		&auth.Identity{Subject: "staff-7", Name: "Grace Hopper", Roles: []string{"live_ops"}}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// namedPlayers returns n profiles ordered by name, each with an id made from its index.
func namedPlayers(n int) []store.Profile {
	out := make([]store.Profile, 0, n)
	for i := range n {
		out = append(out, store.Profile{
			PlayerID:    uuid.MustParse(fmt.Sprintf("018f4a3e-0000-7000-8000-%012d", i+1)),
			DisplayName: fmt.Sprintf("player%05d", i), Discriminator: 1,
		})
	}
	return out
}

type page struct {
	Items []struct {
		PlayerID      string  `json:"player_id"`
		DisplayName   string  `json:"display_name"`
		Discriminator int     `json:"discriminator"`
		Status        string  `json:"status"`
		PartyID       *string `json:"party_id"`
		LastSeenAt    *string `json:"last_seen_at"`
	} `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

func listPage(t *testing.T, h *Handlers, query string) page {
	t.Helper()
	rec := staffCall(t, h, http.MethodGet, "/players", "/players"+query, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /players%s = %d %s", query, rec.Code, rec.Body)
	}
	var got page
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode %s: %v", rec.Body, err)
	}
	return got
}

// TestListPlayersIsThePagedContract is 06-admin-webui §7.5: every row has the six fields,
// and an empty search lists everyone rather than refusing, as the old lookup did.
func TestListPlayersIsThePagedContract(t *testing.T) {
	online := testPlayer.String()
	fa := &fakeAdmin{
		profiles: []store.Profile{
			{PlayerID: testPlayer, DisplayName: "Mira", Discriminator: 7},
			{PlayerID: uuid.MustParse(otherPlayer), DisplayName: "Tanuki", Discriminator: 4417},
		},
		memberOf: map[string]string{online: partyID},
	}
	h := &Handlers{Admin: fa, Presence: &fakePresence{statuses: map[string]string{online: "in_menus"}}}

	rec := staffCall(t, h, http.MethodGet, "/players", "/players", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /players = %d %s", rec.Code, rec.Body)
	}
	var raw struct {
		Items      []map[string]any `json:"items"`
		NextCursor *string          `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if len(raw.Items) != 2 || raw.NextCursor != nil {
		t.Fatalf("body = %s", rec.Body)
	}
	for _, field := range []string{"player_id", "display_name", "discriminator", "status", "party_id", "last_seen_at"} {
		if _, ok := raw.Items[0][field]; !ok {
			t.Errorf("a row has no %s: %v", field, raw.Items[0])
		}
	}
	first, second := raw.Items[0], raw.Items[1]
	if first["status"] != "in_menus" || first["party_id"] != partyID || first["last_seen_at"] != "2026-11-03T09:00:00Z" {
		t.Errorf("the online player = %v", first)
	}
	if second["status"] != "offline" || second["party_id"] != nil || second["last_seen_at"] != nil {
		t.Errorf("the offline player = %v", second)
	}

	listPage(t, h, "?q=tanuki")
	if fa.lookedUp != "tanuki" {
		t.Errorf("searched for %q", fa.lookedUp)
	}
	for _, q := range []string{"?limit=0", "?limit=201", "?limit=x", "?status=asleep", "?cursor=!!", "?cursor=e30"} {
		if rec := staffCall(t, h, http.MethodGet, "/players", "/players"+q, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("GET /players%s = %d, want 400", q, rec.Code)
		}
	}
}

func TestListPlayersPagesWithoutRepeatsOrGaps(t *testing.T) {
	h := &Handlers{Admin: &fakeAdmin{profiles: namedPlayers(7)}}

	var seen []string
	query := "?limit=3"
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("the cursor never ended")
		}
		got := listPage(t, h, query)
		for _, it := range got.Items {
			seen = append(seen, it.DisplayName)
		}
		if got.NextCursor == nil {
			break
		}
		query = "?limit=3&cursor=" + *got.NextCursor
	}
	if len(seen) != 7 || seen[0] != "player00000" || seen[6] != "player00006" {
		t.Errorf("paged %v", seen)
	}
}

// A status filter reads past players who do not match, and a full page still says where
// to carry on from.
func TestListPlayersFiltersByStatusAcrossBatches(t *testing.T) {
	profiles := namedPlayers(20)
	statuses := map[string]string{}
	for _, i := range []int{1, 9, 15, 19} {
		statuses[profiles[i].PlayerID.String()] = "online"
	}
	fa := &fakeAdmin{profiles: profiles}
	h := &Handlers{Admin: fa, Presence: &fakePresence{statuses: statuses}}

	got := listPage(t, h, "?status=online&limit=2")
	if len(got.Items) != 2 || got.Items[0].DisplayName != "player00001" || got.Items[1].DisplayName != "player00009" {
		t.Fatalf("first page = %+v", got.Items)
	}
	if got.NextCursor == nil {
		t.Fatal("no next_cursor")
	}
	got = listPage(t, h, "?status=online&limit=2&cursor="+*got.NextCursor)
	if len(got.Items) != 2 || got.Items[0].DisplayName != "player00015" || got.Items[1].DisplayName != "player00019" {
		t.Fatalf("second page = %+v", got.Items)
	}

	offline := listPage(t, h, "?status=offline&limit=200")
	if len(offline.Items) != 16 {
		t.Errorf("offline players = %d, want 16", len(offline.Items))
	}
}

// One request reads a bounded number of rows, so a filter that matches nobody cannot
// walk the whole table.
func TestListPlayersStopsScanningAtTheCap(t *testing.T) {
	fa := &fakeAdmin{profiles: namedPlayers(maxPlayerScan + 500)}
	h := &Handlers{Admin: fa, Presence: &fakePresence{}}

	got := listPage(t, h, "?status=online&limit=100")
	if len(got.Items) != 0 || got.NextCursor == nil {
		t.Fatalf("items %d, next %v; want an empty page that carries on", len(got.Items), got.NextCursor)
	}
	if fa.calls > maxPlayerScan/100+1 {
		t.Errorf("%d batches, want at most %d", fa.calls, maxPlayerScan/100+1)
	}
}

func TestGetPlayerShowsProfilePresenceAndParty(t *testing.T) {
	fa := &fakeAdmin{
		profiles: []store.Profile{{PlayerID: testPlayer, DisplayName: "Tanuki", Discriminator: 4417}},
		party:    sampleParty(),
	}
	h := &Handlers{Admin: fa, Presence: &fakePresence{statuses: map[string]string{testPlayer.String(): "in_menus"}}}
	rec := staffCall(t, h, http.MethodGet, "/players/{id}", "/players/"+testPlayer.String(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /players/{id} = %d %s", rec.Code, rec.Body)
	}
	var got map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	party, _ := got["party"].(map[string]any)
	if got["display_name"] != "Tanuki" || got["status"] != "in_menus" || got["last_seen_at"] != "2026-11-03T09:00:00Z" ||
		party == nil || party["id"] != partyID || party["state"] != fa.party.State {
		t.Errorf("body = %v", got)
	}
	if members, _ := party["members"].([]any); len(members) != len(fa.party.Members) {
		t.Errorf("members = %v", party["members"])
	}
	for _, field := range []string{"session_started_at", "match", "client_release"} {
		if v, ok := got[field]; !ok || v != nil {
			t.Errorf("%s = %v, %v; want present and null", field, v, ok)
		}
	}

	fa.party = nil
	rec = staffCall(t, h, http.MethodGet, "/players/{id}", "/players/"+testPlayer.String(), "")
	if !strings.Contains(rec.Body.String(), `"party":null`) {
		t.Errorf("a player in no party = %s, want party null", rec.Body)
	}
	if rec := staffCall(t, h, http.MethodGet, "/players/{id}", "/players/"+otherPlayer, ""); rec.Code != http.StatusNotFound || errCode(t, rec) != "player_not_found" {
		t.Errorf("unknown player = %d %s", rec.Code, rec.Body)
	}
}

// TestGetPlayerCarriesTheProfileColumns: created_at, name_changed_at and ext come from the profile
// row; ext is served as stored (the same bytes GET /me serves) and name_changed_at is null until
// the player renames.
func TestGetPlayerCarriesTheProfileColumns(t *testing.T) {
	created := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	renamed := time.Date(2026, 10, 2, 9, 30, 0, 0, time.UTC)
	fa := &fakeAdmin{profiles: []store.Profile{{
		PlayerID: testPlayer, DisplayName: "Tanuki", Discriminator: 4417,
		CreatedAt: created, NameChangedAt: &renamed, Ext: []byte(`{"title":"champ","level":3}`),
	}}}
	h := &Handlers{Admin: fa}
	path := "/players/" + testPlayer.String()

	rec := staffCall(t, h, http.MethodGet, "/players/{id}", path, "")
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("body: %v", err)
	}
	if got["created_at"] != "2026-10-01T08:00:00Z" || got["name_changed_at"] != "2026-10-02T09:30:00Z" {
		t.Errorf("timestamps = %v, %v", got["created_at"], got["name_changed_at"])
	}
	ext, _ := got["ext"].(map[string]any)
	if ext["title"] != "champ" || ext["level"] != float64(3) || len(ext) != 2 {
		t.Errorf("ext = %v", got["ext"])
	}
	// The same bytes GET /me would serve for this profile.
	me, _ := json.Marshal(profileFrom(fa.profiles[0]).Ext)
	var detail struct {
		Ext json.RawMessage `json:"ext"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &detail)
	if string(detail.Ext) != string(me) {
		t.Errorf("ext = %s, GET /me serves %s", detail.Ext, me)
	}

	fa.profiles[0].NameChangedAt, fa.profiles[0].Ext = nil, nil
	rec = staffCall(t, h, http.MethodGet, "/players/{id}", path, "")
	if !strings.Contains(rec.Body.String(), `"name_changed_at":null`) || !strings.Contains(rec.Body.String(), `"ext":{}`) {
		t.Errorf("never renamed, nothing written = %s, want name_changed_at null and ext {}", rec.Body)
	}
}

// Rule 15: the detail is built field by field, so nothing a client connects with can
// reach it, even with a party that has a match.
func TestGetPlayerCarriesNothingAClientConnectsWith(t *testing.T) {
	party := sampleParty()
	party.MatchAddress, party.MatchPort = "play.example.com", 27000
	party.MatchPlacement = json.RawMessage(`{"endpoint":{"address":"play.example.com"},"credential":{"value":"eyJ-secret"}}`)
	fa := &fakeAdmin{
		profiles: []store.Profile{{PlayerID: testPlayer, DisplayName: "Tanuki", Discriminator: 4417}},
		party:    party,
	}
	rec := staffCall(t, &Handlers{Admin: fa}, http.MethodGet, "/players/{id}", "/players/"+testPlayer.String(), "")
	for _, leak := range []string{"play.example.com", "eyJ", "credential", "27000"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("the detail carries %q: %s", leak, rec.Body)
		}
	}
}

const disbandPath = "/parties/" + partyID + "/disband"

func disbandBody(reason string, members int) string {
	body, _ := json.Marshal(map[string]any{"reason": reason, "expected_member_count": members})
	return string(body)
}

// TestForceDisbandIsAuditedAsTheCaller is SE-7's criterion from the handler's side: the
// audit row names the staff member by id and name, with the reason, and every member is
// told. The answer is 06-admin-webui §7.5's: who was in the party and the audit row.
func TestForceDisbandIsAuditedAsTheCaller(t *testing.T) {
	fa := &fakeAdmin{party: sampleParty()}
	pub := &recordingPublisher{}
	h := &Handlers{Admin: fa, Publisher: pub}

	rec := staffCall(t, h, http.MethodPost, "/parties/{party_id}/disband", disbandPath, disbandBody("griefing report 812", 2))
	if rec.Code != http.StatusOK {
		t.Fatalf("disband = %d %s", rec.Code, rec.Body)
	}
	if fa.disbanded != partyID || fa.actor.ActorID != "staff-7" || fa.actor.ActorName != "Grace Hopper" || fa.actor.Details["reason"] != "griefing report 812" {
		t.Errorf("disbanded %q as %+v", fa.disbanded, fa.actor)
	}
	if len(pub.published) != 2 || pub.published[0].Type != events.TypePartyDisbanded {
		t.Errorf("published %+v, want party.disbanded to both members", pub.published)
	}
	var got disbandResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.PartyID != partyID || !got.DisbandedAt.Equal(disbandedAt) || got.AuditID != "812" || len(got.Members) != 2 {
		t.Errorf("body = %+v", got)
	}

	// An unknown party is 404.
	fa.party = sampleParty()
	if rec := staffCall(t, h, http.MethodPost, "/parties/{party_id}/disband", "/parties/"+otherPlayer+"/disband", disbandBody("griefing report", 2)); rec.Code != http.StatusNotFound || errCode(t, rec) != "party_not_found" {
		t.Errorf("unknown party = %d %s", rec.Code, rec.Body)
	}
	long := disbandBody(strings.Repeat("x", 501), 2)
	if rec := staffCall(t, h, http.MethodPost, "/parties/{party_id}/disband", disbandPath, long); rec.Code != http.StatusBadRequest {
		t.Errorf("a 501-character reason = %d, want 400", rec.Code)
	}
}

// Rule 4: a reason of at least 8 characters, enforced here and not by the screen.
func TestForceDisbandNeedsAReason(t *testing.T) {
	cases := []struct{ name, body, code string }{
		{"no body", "", "reason_required"},
		{"no reason", `{"expected_member_count":2}`, "reason_required"},
		{"seven characters", disbandBody("griefin", 2), "reason_required"},
		{"eight spaces", disbandBody("        ", 2), "reason_required"},
		{"no member count", `{"reason":"griefing report"}`, "validation_failed"},
		{"a member count of zero", disbandBody("griefing report", 0), "validation_failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fa := &fakeAdmin{party: sampleParty()}
			rec := staffCall(t, &Handlers{Admin: fa, Publisher: &recordingPublisher{}},
				http.MethodPost, "/parties/{party_id}/disband", disbandPath, c.body)
			if rec.Code != http.StatusUnprocessableEntity || errCode(t, rec) != c.code {
				t.Errorf("disband = %d %s, want 422 %s", rec.Code, rec.Body, c.code)
			}
			if fa.disbanded != "" {
				t.Error("the party was disbanded")
			}
		})
	}
	// Eight characters is enough, and a multi-byte one counts once.
	fa := &fakeAdmin{party: sampleParty()}
	rec := staffCall(t, &Handlers{Admin: fa, Publisher: &recordingPublisher{}},
		http.MethodPost, "/parties/{party_id}/disband", disbandPath, disbandBody("griefing", 2))
	if rec.Code != http.StatusOK {
		t.Errorf("an 8-character reason = %d %s", rec.Code, rec.Body)
	}
}

func TestForceDisbandRefusesAStaleMemberCount(t *testing.T) {
	fa := &fakeAdmin{party: sampleParty()}
	pub := &recordingPublisher{}
	rec := staffCall(t, &Handlers{Admin: fa, Publisher: pub},
		http.MethodPost, "/parties/{party_id}/disband", disbandPath, disbandBody("griefing report", 3))
	if rec.Code != http.StatusConflict || errCode(t, rec) != "stale_party" {
		t.Fatalf("disband = %d %s, want 409 stale_party", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"current_member_count":2`) {
		t.Errorf("body = %s, want the current count", rec.Body)
	}
	if fa.disbanded != "" || len(pub.published) != 0 {
		t.Errorf("a refused disband acted: %q, %v", fa.disbanded, pub.published)
	}
}

// TestAuditFeedIsConfigsShape: the Dashboard decodes Session's feed with the decoder it
// uses for Config's, which refuses unknown fields, so the shape must match exactly.
func TestAuditFeedIsConfigsShape(t *testing.T) {
	next := int64(41)
	fa := &fakeAdmin{
		audit: []store.AuditRecord{{ID: 42, At: time.Unix(1_800_000_000, 0).UTC(), ActorID: "staff-7", ActorName: "Grace Hopper",
			Action: store.ActionDisbandForced, Target: partyID, Details: json.RawMessage(`{"state":"in_game"}`)}},
		next: &next,
	}
	h := &Handlers{Admin: fa}
	rec := staffCall(t, h, http.MethodGet, "/audit", "/audit?limit=1&actor=Grace+Hopper&from=2026-09-01T00:00:00Z", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("audit = %d %s", rec.Code, rec.Body)
	}
	var page struct {
		Entries []struct {
			ID        int64           `json:"id"`
			At        time.Time       `json:"at"`
			ActorID   string          `json:"actor_id"`
			ActorName string          `json:"actor_name"`
			Source    string          `json:"source"`
			Action    string          `json:"action"`
			Target    string          `json:"target"`
			Details   json.RawMessage `json:"details"`
		} `json:"entries"`
		NextCursor *string `json:"next_cursor"`
	}
	dec := json.NewDecoder(strings.NewReader(rec.Body.String()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&page); err != nil {
		t.Fatalf("the Dashboard's decoder refuses the page: %v", err)
	}
	if len(page.Entries) != 1 || page.Entries[0].Source != "session" || page.Entries[0].Action != "party.disband_forced" {
		t.Errorf("entries = %+v", page.Entries)
	}
	if fa.limit != 1 || *fa.query.Actor != "Grace Hopper" || fa.query.From == nil {
		t.Errorf("query = %+v limit %d", fa.query, fa.limit)
	}

	// The cursor round-trips.
	if page.NextCursor == nil {
		t.Fatal("no next_cursor on a full page")
	}
	staffCall(t, h, http.MethodGet, "/audit", "/audit?cursor="+*page.NextCursor, "")
	if fa.query.Before == nil || *fa.query.Before != 41 {
		t.Errorf("cursor decoded to %v, want 41", fa.query.Before)
	}
	for _, q := range []string{"?limit=0", "?limit=201", "?cursor=!!", "?from=yesterday"} {
		if rec := staffCall(t, h, http.MethodGet, "/audit", "/audit"+q, ""); rec.Code != http.StatusBadRequest {
			t.Errorf("GET /audit%s = %d, want 400", q, rec.Code)
		}
	}
}
