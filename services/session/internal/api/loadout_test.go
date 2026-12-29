package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/loadout"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// memLoadouts is the store's compare-and-set in memory: the same answers as
// store.DB.PutLoadout, so the handler is tested against the real contract.
type memLoadouts struct {
	rows  map[string]store.Loadout
	puts  int
	gotID uuid.UUID
	// now is the store's clock, which a test moves to age a loadout; lifetimes records
	// every lifetime the handler passed.
	now       time.Time
	lifetimes []time.Duration
}

func newMemLoadouts() *memLoadouts {
	return &memLoadouts{rows: map[string]store.Loadout{}, now: time.Unix(1_000_000, 0).UTC()}
}

func (m *memLoadouts) expired(l store.Loadout, lifetime time.Duration) bool {
	return lifetime > 0 && !l.UpdatedAt.Add(lifetime).After(m.now)
}

func (m *memLoadouts) key(p uuid.UUID, v int) string { return fmt.Sprintf("%s/%d", p, v) }

func (m *memLoadouts) GetLive(_ context.Context, p uuid.UUID, v int, lifetime time.Duration) (store.Loadout, error) {
	m.gotID = p
	m.lifetimes = append(m.lifetimes, lifetime)
	l, ok := m.rows[m.key(p, v)]
	if !ok || m.expired(l, lifetime) {
		return store.Loadout{}, store.ErrLoadoutNotFound
	}
	return l, nil
}

func (m *memLoadouts) PutLive(_ context.Context, p uuid.UUID, v, expected int, doc json.RawMessage, lifetime time.Duration) (store.Loadout, error) {
	m.puts++
	m.gotID = p
	m.lifetimes = append(m.lifetimes, lifetime)
	if old, ok := m.rows[m.key(p, v)]; ok && m.expired(old, lifetime) {
		delete(m.rows, m.key(p, v))
	}
	cur, exists := m.rows[m.key(p, v)]
	switch {
	case expected == 0 && exists:
		return store.Loadout{}, &store.LoadoutConflictError{Current: cur}
	case expected != 0 && !exists:
		return store.Loadout{}, store.ErrLoadoutNotFound
	case expected != 0 && cur.Revision != expected:
		return store.Loadout{}, &store.LoadoutConflictError{Current: cur}
	}
	var fields map[string]any
	if err := json.Unmarshal(doc, &fields); err != nil {
		return store.Loadout{}, err
	}
	next := expected + 1
	fields["revision"] = next
	stored, _ := json.Marshal(fields)
	l := store.Loadout{PlayerID: p, SchemaVersion: v, Document: stored, Revision: next, UpdatedAt: m.now}
	m.rows[m.key(p, v)] = l
	return l, nil
}

// fakeLoadoutRules answers what the test says.
type fakeLoadoutRules struct {
	active      int
	lifetime    time.Duration
	readyPolicy string
	activeErr   error
	validateErr error
	validated   int
}

func (f *fakeLoadoutRules) Validate(context.Context, []byte) error {
	f.validated++
	return f.validateErr
}

func (f *fakeLoadoutRules) Policy(context.Context) (loadout.Policy, error) {
	if f.activeErr != nil {
		return loadout.Policy{}, f.activeErr
	}
	return loadout.Policy{ActiveVersion: f.active, Lifetime: f.lifetime, ReadyPolicy: f.readyPolicy}, nil
}

func loadoutHandlers() (*Handlers, *memLoadouts, *fakeLoadoutRules) {
	mem, rules := newMemLoadouts(), &fakeLoadoutRules{active: 1}
	return &Handlers{Loadouts: mem, LoadoutRules: rules}, mem, rules
}

const sampleLoadout = `{"schema_version":1,"revision":0,"identity":{},"slots":{"primary":"short_bow"},"stats":{}}`

// loadoutCall sends one request to the loadout route as player.
func loadoutCall(t *testing.T, h *Handlers, player uuid.UUID, method, ifMatch, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(method+" "+PlayerPrefix+"/loadout", h.For(Route{Method: method, Path: PlayerPrefix + "/loadout"}))
	req := httptest.NewRequest(method, PlayerPrefix+"/loadout", strings.NewReader(body))
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	req = req.WithContext(auth.WithIdentity(t.Context(), &auth.Identity{Subject: player.String()}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func revisionOf(t *testing.T, doc []byte) int {
	t.Helper()
	var d struct {
		Revision int `json:"revision"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		t.Fatalf("not a loadout: %s", doc)
	}
	return d.Revision
}

func TestGetBeforeAnySaveIs404(t *testing.T) {
	h, _, _ := loadoutHandlers()
	rec := loadoutCall(t, h, testPlayer, http.MethodGet, "", "")
	if rec.Code != http.StatusNotFound || errCode(t, rec) != "loadout_not_found" {
		t.Fatalf("GET with nothing saved = %d %s, want 404 loadout_not_found", rec.Code, rec.Body)
	}
}

func TestFirstSaveThenReadReturnsTheSameRevision(t *testing.T) {
	h, _, _ := loadoutHandlers()

	put := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	if put.Code != http.StatusOK {
		t.Fatalf("first PUT = %d %s", put.Code, put.Body)
	}
	if got := put.Header().Get("ETag"); got != `"1"` {
		t.Errorf("ETag after the first save = %s, want \"1\"", got)
	}
	if rev := revisionOf(t, put.Body.Bytes()); rev != 1 {
		t.Errorf("revision in the response = %d, want 1: the client must be able to update its copy", rev)
	}

	get := loadoutCall(t, h, testPlayer, http.MethodGet, "", "")
	if get.Code != http.StatusOK || get.Header().Get("ETag") != `"1"` {
		t.Fatalf("GET = %d, ETag %s", get.Code, get.Header().Get("ETag"))
	}
	if get.Body.String() != put.Body.String() {
		t.Errorf("GET returned a different document than PUT stored:\n%s\n%s", get.Body, put.Body)
	}
	if cc := get.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func TestEachSaveMovesTheRevisionOn(t *testing.T) {
	h, _, _ := loadoutHandlers()
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)

	put := loadoutCall(t, h, testPlayer, http.MethodPut, `"1"`, sampleLoadout)
	if put.Code != http.StatusOK || revisionOf(t, put.Body.Bytes()) != 2 {
		t.Fatalf("PUT at revision 1 = %d %s, want 200 at revision 2", put.Code, put.Body)
	}
	put = loadoutCall(t, h, testPlayer, http.MethodPut, `W/"2"`, sampleLoadout)
	if put.Code != http.StatusOK || revisionOf(t, put.Body.Bytes()) != 3 {
		t.Fatalf("PUT with a weak tag = %d %s, want 200 at revision 3", put.Code, put.Body)
	}
}

func TestPutNeedsAnIfMatch(t *testing.T) {
	h, mem, rules := loadoutHandlers()

	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "", sampleLoadout)
	if rec.Code != http.StatusPreconditionRequired || errCode(t, rec) != "precondition_required" {
		t.Errorf("PUT without If-Match = %d %s, want 428 precondition_required", rec.Code, rec.Body)
	}
	for _, bad := range []string{"abc", "-1", "*", "1.5"} {
		rec := loadoutCall(t, h, testPlayer, http.MethodPut, bad, sampleLoadout)
		if rec.Code != http.StatusBadRequest || errCode(t, rec) != "invalid_if_match" {
			t.Errorf("PUT with If-Match %q = %d %s, want 400 invalid_if_match", bad, rec.Code, rec.Body)
		}
	}
	if mem.puts != 0 || rules.validated != 0 {
		t.Errorf("a refused precondition still reached the validator (%d) or the store (%d)", rules.validated, mem.puts)
	}
}

func TestAStaleSaveIs409WithTheCurrentDocument(t *testing.T) {
	h, _, _ := loadoutHandlers()
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	loadoutCall(t, h, testPlayer, http.MethodPut, "1", sampleLoadout) // now at revision 2

	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "1", sampleLoadout)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stale PUT = %d %s, want 409", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("ETag"); got != `"2"` {
		t.Errorf("ETag on the 409 = %s, want the current revision \"2\"", got)
	}
	var body struct {
		Error   struct{ Code string } `json:"error"`
		Current json.RawMessage       `json:"current"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "revision_conflict" || revisionOf(t, body.Current) != 2 {
		t.Errorf("409 body = %s, want revision_conflict carrying revision 2", rec.Body)
	}
}

func TestAFirstSaveOverAnExistingLoadoutIsAConflict(t *testing.T) {
	h, _, _ := loadoutHandlers()
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)

	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	if rec.Code != http.StatusConflict || errCode(t, rec) != "revision_conflict" {
		t.Fatalf("second first-save = %d %s, want 409 revision_conflict", rec.Code, rec.Body)
	}
}

func TestANamedRevisionForAMissingLoadoutIs409(t *testing.T) {
	h, _, _ := loadoutHandlers()
	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "5", sampleLoadout)
	if rec.Code != http.StatusConflict || errCode(t, rec) != "loadout_not_found" {
		t.Fatalf("PUT at revision 5 with nothing saved = %d %s, want 409 loadout_not_found", rec.Code, rec.Body)
	}
}

func TestAnInvalidDocumentLeavesThePreviousRevisionIntact(t *testing.T) {
	h, mem, rules := loadoutHandlers()
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	before := mem.rows[mem.key(testPlayer, 1)]

	rules.validateErr = &loadout.InvalidError{Issues: []loadout.Issue{{Pointer: "/slots/primary", Message: "must be a string"}}}
	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "1", sampleLoadout)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid PUT = %d %s, want 422", rec.Code, rec.Body)
	}
	var body struct {
		Error  struct{ Code string } `json:"error"`
		Issues []loadout.Issue       `json:"issues"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Error.Code != "invalid_loadout" || len(body.Issues) != 1 || body.Issues[0].Pointer != "/slots/primary" {
		t.Errorf("422 body = %s, want invalid_loadout with the field path", rec.Body)
	}
	after := mem.rows[mem.key(testPlayer, 1)]
	if after.Revision != before.Revision || string(after.Document) != string(before.Document) || mem.puts != 1 {
		t.Errorf("a refused document changed what is stored: %+v then %+v (%d writes)", before, after, mem.puts)
	}
}

func TestAnUnknownSchemaVersionListsTheKnownOnes(t *testing.T) {
	h, _, rules := loadoutHandlers()
	rules.validateErr = &loadout.UnknownVersionError{Version: 9, Known: []int{1, 2}}

	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	var body struct {
		Error         struct{ Code string } `json:"error"`
		KnownVersions []int                 `json:"known_versions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusUnprocessableEntity || body.Error.Code != "unknown_schema_version" || len(body.KnownVersions) != 2 {
		t.Errorf("unknown version = %d %s", rec.Code, rec.Body)
	}
}

func TestAnOldButKnownVersionIsNotWritten(t *testing.T) {
	h, mem, rules := loadoutHandlers()
	rules.active = 2 // the document says version 1, which validates but is no longer current

	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	if rec.Code != http.StatusConflict || errCode(t, rec) != "schema_version_outdated" {
		t.Fatalf("PUT in an old version = %d %s, want 409 schema_version_outdated", rec.Code, rec.Body)
	}
	if mem.puts != 0 {
		t.Error("a document in an outdated schema version was written")
	}
}

func TestUnreadableRulesAnswer503AndStoreNothing(t *testing.T) {
	h, mem, rules := loadoutHandlers()
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)

	rules.validateErr = fmt.Errorf("patch is down: %w", loadout.ErrRulesUnavailable)
	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "1", sampleLoadout)
	if rec.Code != http.StatusServiceUnavailable || errCode(t, rec) != "rules_unavailable" {
		t.Fatalf("PUT with unreadable rules = %d %s, want 503 rules_unavailable", rec.Code, rec.Body)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("the 503 has no Retry-After")
	}
	if mem.puts != 1 {
		t.Errorf("the store was written %d times, want only the first save", mem.puts)
	}

	rules.validateErr = nil
	rules.activeErr = fmt.Errorf("patch is down: %w", loadout.ErrRulesUnavailable)
	if rec := loadoutCall(t, h, testPlayer, http.MethodGet, "", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("GET with unreadable rules = %d, want 503", rec.Code)
	}
}

func TestAGameWithNoLoadoutRulesIs404(t *testing.T) {
	h, _, rules := loadoutHandlers()
	rules.activeErr = loadout.ErrNotEnabled
	rec := loadoutCall(t, h, testPlayer, http.MethodGet, "", "")
	if rec.Code != http.StatusNotFound || errCode(t, rec) != "loadout_not_enabled" {
		t.Errorf("GET in a game with no loadout = %d %s, want 404 loadout_not_enabled", rec.Code, rec.Body)
	}
}

func TestAnOversizedBodyIs413(t *testing.T) {
	h, mem, _ := loadoutHandlers()
	big := `{"schema_version":1,"pad":"` + strings.Repeat("x", loadout.MaxDocumentBytes) + `"}`
	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", big)
	if rec.Code != http.StatusRequestEntityTooLarge || errCode(t, rec) != "loadout_too_large" {
		t.Errorf("oversized PUT = %d, want 413 loadout_too_large", rec.Code)
	}
	if mem.puts != 0 {
		t.Error("an oversized document was written")
	}
}

// The player is the token's subject and nothing else: two players saving "the same"
// loadout never see each other's.
func TestPlayersOnlyReachTheirOwnLoadout(t *testing.T) {
	h, mem, _ := loadoutHandlers()
	other := uuid.MustParse("00000000-0000-4000-8000-0000000000aa")

	mine := `{"schema_version":1,"revision":0,"identity":{"who":"me"},"slots":{},"stats":{}}`
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", mine)

	rec := loadoutCall(t, h, other, http.MethodGet, "", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("another player read %d %s, want 404: they have saved nothing", rec.Code, rec.Body)
	}
	if mem.gotID != other {
		t.Errorf("the store was asked for %s, want the caller %s", mem.gotID, other)
	}
}

func TestLoadoutRoutesAnswer503WithoutStorage(t *testing.T) {
	for name, h := range map[string]*Handlers{
		"no store": {LoadoutRules: &fakeLoadoutRules{active: 1}},
		"no rules": {Loadouts: newMemLoadouts()},
		"neither":  {},
	} {
		for _, c := range []struct{ method, ifMatch, body string }{
			{http.MethodGet, "", ""},
			{http.MethodPut, "0", sampleLoadout},
		} {
			rec := loadoutCall(t, h, testPlayer, c.method, c.ifMatch, c.body)
			if rec.Code != http.StatusServiceUnavailable || errCode(t, rec) != "loadout_unavailable" {
				t.Errorf("%s: %s = %d %s, want 503 loadout_unavailable", name, c.method, rec.Code, rec.Body)
			}
		}
	}
}

func TestParseRevision(t *testing.T) {
	for in, want := range map[string]int{"0": 0, "7": 7, `"7"`: 7, `W/"7"`: 7, " 7 ": 7} {
		if got, ok := parseRevision(in); !ok || got != want {
			t.Errorf("parseRevision(%q) = %d, %v, want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "*", "x", "-1", "1.5", `""`} {
		if _, ok := parseRevision(in); ok {
			t.Errorf("parseRevision(%q) accepted", in)
		}
	}
}

func TestALoadoutOlderThanTheLifetimeReadsAsEmptyAndTheNextSaveStartsAgain(t *testing.T) {
	h, mem, rules := loadoutHandlers()
	rules.lifetime = 2 * time.Hour
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	loadoutCall(t, h, testPlayer, http.MethodPut, "1", sampleLoadout) // revision 2

	// A quick rejoin: still there.
	mem.now = mem.now.Add(30 * time.Minute)
	if rec := loadoutCall(t, h, testPlayer, http.MethodGet, "", ""); rec.Code != http.StatusOK || revisionOf(t, rec.Body.Bytes()) != 2 {
		t.Fatalf("GET after 30 minutes = %d %s, want the loadout at revision 2", rec.Code, rec.Body)
	}

	// The next day: nothing there, and a first save works.
	mem.now = mem.now.Add(24 * time.Hour)
	rec := loadoutCall(t, h, testPlayer, http.MethodGet, "", "")
	if rec.Code != http.StatusNotFound || errCode(t, rec) != "loadout_not_found" {
		t.Fatalf("GET after a day = %d %s, want 404 loadout_not_found", rec.Code, rec.Body)
	}
	put := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	if put.Code != http.StatusOK || revisionOf(t, put.Body.Bytes()) != 1 {
		t.Fatalf("first save after the expiry = %d %s, want 200 at revision 1", put.Code, put.Body)
	}
}

func TestSavingAgainRestartsTheLifetime(t *testing.T) {
	h, mem, rules := loadoutHandlers()
	rules.lifetime = time.Hour
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)

	mem.now = mem.now.Add(50 * time.Minute)
	loadoutCall(t, h, testPlayer, http.MethodPut, "1", sampleLoadout) // saved again at 50 minutes

	mem.now = mem.now.Add(50 * time.Minute) // 100 minutes in, 50 since the last save
	if rec := loadoutCall(t, h, testPlayer, http.MethodGet, "", ""); rec.Code != http.StatusOK {
		t.Errorf("GET 50 minutes after the last save = %d, want 200: each save restarts the lifetime", rec.Code)
	}
}

func TestAStaleRevisionForAnExpiredLoadoutIsToldToReadAgain(t *testing.T) {
	h, mem, rules := loadoutHandlers()
	rules.lifetime = time.Hour
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)

	mem.now = mem.now.Add(3 * time.Hour)
	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "1", sampleLoadout)
	if rec.Code != http.StatusConflict || errCode(t, rec) != "loadout_not_found" {
		t.Errorf("PUT at the dead loadout's revision = %d %s, want 409 loadout_not_found", rec.Code, rec.Body)
	}
}

func TestTheLifetimeComesFromTheRulesOnEveryCall(t *testing.T) {
	h, mem, rules := loadoutHandlers()
	rules.lifetime = 90 * time.Minute
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	loadoutCall(t, h, testPlayer, http.MethodGet, "", "")

	rules.lifetime = 0 // the game stops expiring loadouts
	loadoutCall(t, h, testPlayer, http.MethodGet, "", "")

	want := []time.Duration{90 * time.Minute, 90 * time.Minute, 0}
	if len(mem.lifetimes) != len(want) {
		t.Fatalf("lifetimes passed = %v, want %v", mem.lifetimes, want)
	}
	for i := range want {
		if mem.lifetimes[i] != want[i] {
			t.Errorf("call %d got lifetime %v, want %v", i, mem.lifetimes[i], want[i])
		}
	}
}

// partyHandlers is a loadout handler set with a party for the test player (and one
// teammate) and a publisher that records what is sent.
func partyHandlers(party *store.Party, partyErr error) (*Handlers, *memLoadouts, *fakeLoadoutRules, *recordingPublisher) {
	h, mem, rules := loadoutHandlers()
	pub := &recordingPublisher{}
	h.Parties = &fakeParties{party: party, err: partyErr}
	h.Publisher = pub
	return h, mem, rules, pub
}

func TestASaveTellsTheOtherMembersAndNotTheSaver(t *testing.T) {
	h, _, _, pub := partyHandlers(sampleParty(), nil)

	if rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}

	if len(pub.published) != 1 {
		t.Fatalf("%d events published, want 1 (to the teammate): %+v", len(pub.published), pub.published)
	}
	n := pub.published[0]
	if n.PlayerID != otherPlayer || n.Type != events.TypePartyLoadoutChanged {
		t.Errorf("event = %+v, want %s to %s", n, events.TypePartyLoadoutChanged, otherPlayer)
	}
	if n.Payload["player_id"] != testPlayer.String() || n.Payload["revision"] != 1 || n.Payload["party_id"] != sampleParty().ID {
		t.Errorf("payload = %v, want the saver, revision 1 and the party", n.Payload)
	}
	if _, leaked := n.Payload["loadout"]; leaked {
		t.Error("the event carries the loadout itself; it should carry only the revision")
	}
}

func TestASaveOutsideAPartyStillSucceedsAndTellsNobody(t *testing.T) {
	h, _, _, pub := partyHandlers(nil, store.ErrNotInParty)

	if rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout); rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s, want 200: not being in a party is no reason to refuse a save", rec.Code, rec.Body)
	}
	if len(pub.published) != 0 {
		t.Errorf("events published = %+v, want none", pub.published)
	}
}

func TestARefusedSaveTellsNobody(t *testing.T) {
	h, _, rules, pub := partyHandlers(sampleParty(), nil)
	rules.validateErr = &loadout.InvalidError{Issues: []loadout.Issue{{Pointer: "/slots", Message: "bad"}}}

	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	if len(pub.published) != 0 {
		t.Errorf("a refused save published %+v", pub.published)
	}
}

func TestPartyLoadoutsShowEveryMemberInOrder(t *testing.T) {
	party := sampleParty()
	third := "018f4a3e-1c2d-7abc-8def-0123456789ad"
	party.Members = append(party.Members, store.Member{PlayerID: third, DisplayName: "Nue", Discriminator: 9})
	h, _, _, _ := partyHandlers(party, nil)
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	loadoutCall(t, h, uuid.MustParse(otherPlayer), http.MethodPut, "0", sampleLoadout)
	loadoutCall(t, h, uuid.MustParse(otherPlayer), http.MethodPut, "1", sampleLoadout) // revision 2

	rec := partyCall(t, h, t.Context(), http.MethodGet, "/party/loadouts", "/party/loadouts", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /party/loadouts = %d %s", rec.Code, rec.Body)
	}
	var got struct {
		PartyID string `json:"party_id"`
		Members []struct {
			PlayerID string          `json:"player_id"`
			Revision int             `json:"revision"`
			Loadout  json.RawMessage `json:"loadout"`
		} `json:"members"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.PartyID != party.ID || len(got.Members) != 3 {
		t.Fatalf("response = %s, want the party and 3 members", rec.Body)
	}
	wantIDs := []string{testPlayer.String(), otherPlayer, third}
	wantRevs := []int{1, 2, 0}
	for i, m := range got.Members {
		if m.PlayerID != wantIDs[i] || m.Revision != wantRevs[i] {
			t.Errorf("member %d = %s revision %d, want %s revision %d", i, m.PlayerID, m.Revision, wantIDs[i], wantRevs[i])
		}
	}
	if string(got.Members[2].Loadout) != "null" {
		t.Errorf("a member with no loadout shows %s, want null", got.Members[2].Loadout)
	}
	if revisionOf(t, got.Members[1].Loadout) != 2 {
		t.Errorf("the teammate's loadout = %s, want revision 2", got.Members[1].Loadout)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

func TestPartyLoadoutsAreForMembersOnly(t *testing.T) {
	h, _, _, _ := partyHandlers(nil, store.ErrNotInParty)
	rec := partyCall(t, h, t.Context(), http.MethodGet, "/party/loadouts", "/party/loadouts", "")
	if rec.Code != http.StatusNotFound || errCode(t, rec) != "not_in_party" {
		t.Errorf("GET /party/loadouts outside a party = %d %s, want 404 not_in_party", rec.Code, rec.Body)
	}
}

func TestAnExpiredLoadoutShowsAsNullInThePartyView(t *testing.T) {
	h, mem, rules, _ := partyHandlers(sampleParty(), nil)
	rules.lifetime = time.Hour
	loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	mem.now = mem.now.Add(2 * time.Hour)

	rec := partyCall(t, h, t.Context(), http.MethodGet, "/party/loadouts", "/party/loadouts", "")
	var got struct {
		Members []struct {
			Revision int             `json:"revision"`
			Loadout  json.RawMessage `json:"loadout"`
		} `json:"members"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got.Members) == 0 {
		t.Fatalf("response = %s (%v)", rec.Body, err)
	}
	if got.Members[0].Revision != 0 || string(got.Members[0].Loadout) != "null" {
		t.Errorf("an expired loadout shows as revision %d %s, want 0 and null", got.Members[0].Revision, got.Members[0].Loadout)
	}
}

func TestPartyLoadoutsAnswer503WithoutLoadoutStorage(t *testing.T) {
	h := &Handlers{Parties: &fakeParties{party: sampleParty()}}
	rec := partyCall(t, h, t.Context(), http.MethodGet, "/party/loadouts", "/party/loadouts", "")
	if rec.Code != http.StatusServiceUnavailable || errCode(t, rec) != "loadout_unavailable" {
		t.Errorf("GET /party/loadouts without storage = %d %s, want 503 loadout_unavailable", rec.Code, rec.Body)
	}
}

// readyParty is the sample party with the test player's Ready set as given.
func readyParty(ready bool) *store.Party {
	p := sampleParty()
	p.Members[0].Ready = ready
	return p
}

func TestALockedGameRefusesASaveFromAPlayerWhoIsReady(t *testing.T) {
	h, mem, rules, pub := partyHandlers(readyParty(true), nil)
	rules.readyPolicy = loadout.ReadyLock

	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	if rec.Code != http.StatusConflict || errCode(t, rec) != "loadout_locked" {
		t.Fatalf("PUT while ready under lock = %d %s, want 409 loadout_locked", rec.Code, rec.Body)
	}
	if mem.puts != 0 || len(pub.published) != 0 {
		t.Errorf("a locked save reached the store (%d) or told the party (%d)", mem.puts, len(pub.published))
	}
}

func TestALockedGameAllowsASaveOnceThePlayerHasUnreadied(t *testing.T) {
	h, _, rules, _ := partyHandlers(readyParty(false), nil)
	rules.readyPolicy = loadout.ReadyLock

	if rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout); rec.Code != http.StatusOK {
		t.Fatalf("PUT while not ready under lock = %d %s, want 200", rec.Code, rec.Body)
	}
}

func TestOnlyTheCallersOwnReadyLocksTheCaller(t *testing.T) {
	party := readyParty(false)
	party.Members[1].Ready = true // the teammate is ready; the caller is not
	h, _, rules, _ := partyHandlers(party, nil)
	rules.readyPolicy = loadout.ReadyLock

	if rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout); rec.Code != http.StatusOK {
		t.Fatalf("PUT with only the teammate ready = %d %s, want 200", rec.Code, rec.Body)
	}
}

func TestAFreeGameLetsAReadyPlayerKeepSaving(t *testing.T) {
	for _, policy := range []string{"", loadout.ReadyFree} {
		h, _, rules, _ := partyHandlers(readyParty(true), nil)
		rules.readyPolicy = policy

		if rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout); rec.Code != http.StatusOK {
			t.Errorf("policy %q: PUT while ready = %d %s, want 200", policy, rec.Code, rec.Body)
		}
	}
}

func TestTheLockDoesNotApplyOutsideAParty(t *testing.T) {
	h, _, rules, _ := partyHandlers(nil, store.ErrNotInParty)
	rules.readyPolicy = loadout.ReadyLock

	if rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout); rec.Code != http.StatusOK {
		t.Fatalf("PUT outside a party under lock = %d %s, want 200", rec.Code, rec.Body)
	}
}

func TestTheLockFailsClosedWhenThePartyCannotBeRead(t *testing.T) {
	h, mem, rules, _ := partyHandlers(nil, errors.New("database is down"))
	rules.readyPolicy = loadout.ReadyLock

	rec := loadoutCall(t, h, testPlayer, http.MethodPut, "0", sampleLoadout)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("PUT under lock with the party unreadable = %d %s, want 500", rec.Code, rec.Body)
	}
	if mem.puts != 0 {
		t.Error("the save went through although the lock could not be checked")
	}
}
