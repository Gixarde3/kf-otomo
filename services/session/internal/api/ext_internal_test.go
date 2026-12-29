package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/ext"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

// testExtDocument is the published document the handler tests validate against: closed, two
// fields, one declared index.
const testExtDocument = `{
  "schema": {
    "type": "object",
    "additionalProperties": false,
    "properties": {
      "elo":    { "type": "number" },
      "streak": { "type": "integer" }
    }
  },
  "indexes": [ { "path": "elo", "type": "number" } ]
}`

var extPlayer = uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789c1")

// fakeExts is the store the ext route sees: it records the write and answers what the test
// asks it to.
type fakeExts struct {
	written []store.ExtWrite
	applied bool
	err     error
}

func (f *fakeExts) WriteExt(_ context.Context, in store.ExtWrite) (store.ExtResult, error) {
	f.written = append(f.written, in)
	if f.err != nil {
		return store.ExtResult{}, f.err
	}
	return store.ExtResult{Ext: in.Ext, Applied: f.applied}, nil
}

func testExtDoc(t *testing.T) *ext.Document {
	t.Helper()
	d, err := ext.Parse([]byte(testExtDocument))
	if err != nil {
		t.Fatalf("parse the test document: %v", err)
	}
	return d
}

// doExtWrite calls the internal handler the way the key guard above it would: no identity,
// the player named in the body.
func doExtWrite(t *testing.T, h *Handlers, body string) *httptest.ResponseRecorder {
	t.Helper()
	_, path, ok := strings.Cut(ExtWritePattern, " ")
	if !ok {
		t.Fatalf("%q is not \"METHOD path\"", ExtWritePattern)
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.WritePlayerExt(rec, req)
	return rec
}

// extErrorCode reads the COM-5 code out of a refusal.
func extErrorCode(t *testing.T, rec *httptest.ResponseRecorder) (code, message string) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("the error body is not JSON: %v (%s)", err, rec.Body.String())
	}
	return body.Error.Code, body.Error.Message
}

func extBody(t *testing.T, value string) string {
	t.Helper()
	return `{"player_id":"` + extPlayer.String() + `","key":"match-1","ext":` + value + `}`
}

// TestWriteExtAcceptsADeclaredValue: the write reaches the store, and the answer carries the
// value back so a caller can see what is in force.
func TestWriteExtAcceptsADeclaredValue(t *testing.T) {
	exts := &fakeExts{applied: true}
	h := &Handlers{Exts: exts, ExtRules: ext.Static{D: testExtDoc(t)}}

	rec := doExtWrite(t, h, extBody(t, `{"elo":1200.5,"streak":4}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if len(exts.written) != 1 {
		t.Fatalf("the store saw %d writes, want 1", len(exts.written))
	}
	if got := exts.written[0]; got.PlayerID != extPlayer || got.Key != "match-1" || got.Merge {
		t.Errorf("stored write = %+v, want the player, the key and a replace", got)
	}
	var out struct {
		PlayerID string          `json:"player_id"`
		Ext      json.RawMessage `json:"ext"`
		Applied  bool            `json:"applied"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the response is not JSON: %v", err)
	}
	if string(out.Ext) != `{"elo":1200.5,"streak":4}` || !out.Applied {
		t.Errorf("response = %s, want the value back and applied true", rec.Body.String())
	}
}

// TestWriteExtNamesAnUnknownField is the acceptance criterion in the route: a misspelt key is a
// 400 whose message names the field, and nothing reaches the store.
func TestWriteExtNamesAnUnknownField(t *testing.T) {
	exts := &fakeExts{applied: true}
	h := &Handlers{Exts: exts, ExtRules: ext.Static{D: testExtDoc(t)}}

	rec := doExtWrite(t, h, extBody(t, `{"elo":1200,"eloo":1300}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	code, message := extErrorCode(t, rec)
	if code != "invalid_ext" {
		t.Errorf("code = %q, want invalid_ext", code)
	}
	if !strings.Contains(message, "eloo") {
		t.Errorf("message %q does not name the field", message)
	}
	if len(exts.written) != 0 {
		t.Errorf("the store saw %d writes for a refused value, want none", len(exts.written))
	}
}

// TestWriteExtRefusesWithNoSchemaPublished is the "defaults when absent" rule at the route: a
// Session with no Patch key declares nothing, so a non-empty write is refused rather than
// stored unvalidated.
func TestWriteExtRefusesWithNoSchemaPublished(t *testing.T) {
	exts := &fakeExts{applied: true}
	h := &Handlers{Exts: exts} // ExtRules nil: the compiled-in default

	rec := doExtWrite(t, h, extBody(t, `{"elo":1200}`))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if _, message := extErrorCode(t, rec); !strings.Contains(message, "elo") {
		t.Errorf("message = %q, want it to name the field", message)
	}
	if len(exts.written) != 0 {
		t.Errorf("the store saw %d writes, want none: nothing is declared", len(exts.written))
	}

	// Clearing it is still allowed: `{}` is what the default declares, and a player may need
	// their fields removed after a document is withdrawn.
	if rec := doExtWrite(t, h, extBody(t, `{}`)); rec.Code != http.StatusOK {
		t.Errorf("clearing ext with no schema published = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
}

// TestWriteExtRefusesAValueOverTheCap: the size cap is otomo's, so it holds whatever the
// published schema allows.
func TestWriteExtRefusesAValueOverTheCap(t *testing.T) {
	open, err := ext.Parse([]byte(`{"schema":{"type":"object","additionalProperties":true}}`))
	if err != nil {
		t.Fatalf("parse the open document: %v", err)
	}
	h := &Handlers{Exts: &fakeExts{applied: true}, ExtRules: ext.Static{D: open}}

	big := `{"blob":"` + strings.Repeat("a", ext.MaxBytes) + `"}`
	rec := doExtWrite(t, h, extBody(t, big))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
	}
	if code, _ := extErrorCode(t, rec); code != "ext_too_large" {
		t.Errorf("code = %q, want ext_too_large", code)
	}
}

// TestWriteExtContractChecks covers the body's other requirements, each of which is a 400 that
// names what is wrong rather than a 500 from Postgres.
func TestWriteExtContractChecks(t *testing.T) {
	h := &Handlers{Exts: &fakeExts{applied: true}, ExtRules: ext.Static{D: testExtDoc(t)}}
	for name, tc := range map[string]struct {
		body string
		code string
	}{
		"no player id":  {`{"key":"k","ext":{}}`, "invalid_player_id"},
		"bad player id": {`{"player_id":"nope","key":"k","ext":{}}`, "invalid_player_id"},
		"no key":        {`{"player_id":"` + extPlayer.String() + `","ext":{}}`, "missing_key"},
		"no ext":        {`{"player_id":"` + extPlayer.String() + `","key":"k"}`, "missing_ext"},
		"ext is not an object": {`{"player_id":"` + extPlayer.String() + `","key":"k","ext":[1]}`,
			"invalid_ext"},
		"ext is null": {`{"player_id":"` + extPlayer.String() + `","key":"k","ext":null}`,
			"invalid_ext"},
	} {
		rec := doExtWrite(t, h, tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (%s)", name, rec.Code, rec.Body.String())
			continue
		}
		if code, _ := extErrorCode(t, rec); code != tc.code {
			t.Errorf("%s: code = %q, want %q", name, code, tc.code)
		}
	}
}

// TestWriteExtAnswersAPlayerWithNoProfile: a caller naming a player who has never called
// POST /me/init is told so, because a retry will not fix it.
func TestWriteExtAnswersAPlayerWithNoProfile(t *testing.T) {
	h := &Handlers{
		Exts:     &fakeExts{err: store.ErrExtPlayerNotFound},
		ExtRules: ext.Static{D: testExtDoc(t)},
	}
	rec := doExtWrite(t, h, extBody(t, `{}`))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (%s)", rec.Code, rec.Body.String())
	}
	if code, _ := extErrorCode(t, rec); code != "player_not_found" {
		t.Errorf("code = %q, want player_not_found", code)
	}
}

// TestWriteExtPassesMergeAndReportReplay: the two pieces of the store's answer the route is
// responsible for — the merge flag reaching it, and applied false coming back as a success.
func TestWriteExtPassesMergeAndReportReplay(t *testing.T) {
	exts := &fakeExts{applied: false}
	h := &Handlers{Exts: exts, ExtRules: ext.Static{D: testExtDoc(t)}}

	body := `{"player_id":"` + extPlayer.String() + `","key":"match-1","merge":true,"ext":{"streak":9}}`
	rec := doExtWrite(t, h, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
	}
	if len(exts.written) != 1 || !exts.written[0].Merge {
		t.Fatalf("stored write = %+v, want merge true", exts.written)
	}
	var out struct {
		Applied bool `json:"applied"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the response is not JSON: %v", err)
	}
	if out.Applied {
		t.Error("applied = true for a replay, want false")
	}
}

// extOverProfiles is a store that writes into the same in-memory profiles the read path
// reads, so one test can go in through the internal write and out through the player's own
// profile route — the round trip the acceptance criterion asks for, without Postgres.
type extOverProfiles struct{ profiles *fakeProfiles }

func (s *extOverProfiles) WriteExt(_ context.Context, in store.ExtWrite) (store.ExtResult, error) {
	s.profiles.mu.Lock()
	defer s.profiles.mu.Unlock()
	p, ok := s.profiles.profiles[in.PlayerID]
	if !ok {
		return store.ExtResult{}, store.ErrExtPlayerNotFound
	}
	p.Ext = in.Ext
	s.profiles.profiles[in.PlayerID] = p
	return store.ExtResult{Ext: in.Ext, Applied: true}, nil
}

// TestExtRoundTripsThroughTheInternalWriteAndThePlayerRead is the first acceptance criterion
// end to end over HTTP handlers: what the Matchmaker's key writes is what the player's own
// GET /me returns, and the response carries ext rather than leaving it out.
func TestExtRoundTripsThroughTheInternalWriteAndThePlayerRead(t *testing.T) {
	profiles := newFakeProfiles()
	profiles.profiles[testPlayer] = store.Profile{PlayerID: testPlayer, DisplayName: "Tanuki", Discriminator: 1}
	h := &Handlers{
		Profiles: profiles,
		Exts:     &extOverProfiles{profiles: profiles},
		ExtRules: ext.Static{D: testExtDoc(t)},
	}

	body := `{"player_id":"` + testPlayer.String() + `","key":"match-1","ext":{"elo":1200.5,"streak":4}}`
	if rec := doExtWrite(t, h, body); rec.Code != http.StatusOK {
		t.Fatalf("the internal write = %d (%s)", rec.Code, rec.Body.String())
	}

	rec := call(t, h, http.MethodGet, "/me", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /me = %d (%s)", rec.Code, rec.Body.String())
	}
	var profile struct {
		Ext json.RawMessage `json:"ext"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &profile); err != nil {
		t.Fatalf("the profile is not JSON: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(profile.Ext, &got); err != nil {
		t.Fatalf("ext is not a JSON object: %v (%s)", err, profile.Ext)
	}
	if got["elo"] != 1200.5 || got["streak"] != float64(4) {
		t.Errorf("the player reads ext %s, want the value the writer stored", profile.Ext)
	}
}

// TestProfileCarriesAnEmptyExt is the additive part of the read path: a player with no
// extensions reads `{}`, never null and never a missing member, so a client can parse it
// without a special case.
func TestProfileCarriesAnEmptyExt(t *testing.T) {
	profiles := newFakeProfiles()
	profiles.profiles[testPlayer] = store.Profile{PlayerID: testPlayer, DisplayName: "Tanuki", Discriminator: 1}
	h := &Handlers{Profiles: profiles}

	rec := call(t, h, http.MethodGet, "/me", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /me = %d (%s)", rec.Code, rec.Body.String())
	}
	var profile map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &profile); err != nil {
		t.Fatalf("the profile is not JSON: %v", err)
	}
	ext, ok := profile["ext"]
	if !ok {
		t.Fatal("the profile has no ext member")
	}
	if m, ok := ext.(map[string]any); !ok || len(m) != 0 {
		t.Errorf("ext = %v, want an empty object", ext)
	}
}

// TestWriteExtFailsClosedWithoutAStore: a Session wired without the store answers 500 rather
// than panicking, as every handler here does with a missing dependency.
func TestWriteExtFailsClosedWithoutAStore(t *testing.T) {
	h := &Handlers{ExtRules: ext.Static{D: testExtDoc(t)}}
	rec := doExtWrite(t, h, extBody(t, `{}`))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}
