package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/patch/internal/auth"
	"github.com/otomo-live/otomo/services/patch/internal/curated"
	"github.com/otomo-live/otomo/services/patch/internal/curation"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/testdb"
)

// The staff routes and the rule-driven ?list= path, through the real listeners and a real
// Postgres (PATCH_TEST_RECORDINGS_DATABASE_URL; the tests skip without one).

const (
	staffKid      = "test-staff-key"
	staffIssuer   = "https://admin-auth.otomo.internal"
	staffAudience = "otomo:staff"
)

type curationEnv struct {
	h       *harness
	svc     *curation.Service
	manual  *curated.Holder
	staff   func(role string) string
	player  string
	insert  func(id string, age time.Duration, tags []string, meta string)
	created time.Time
}

func newCurationEnv(t *testing.T) *curationEnv {
	t.Helper()
	pool := testdb.Open(t)

	// A staff-domain verifier over a JWKS served by httptest, as in production but local.
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "kid": staffKid,
		"x": base64.RawURLEncoding.EncodeToString(pub), "alg": "EdDSA", "use": "sig",
	}}})
	jwks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(doc) }))
	t.Cleanup(jwks.Close)
	verifier := auth.NewVerifier(jwks.URL, staffIssuer, staffAudience, time.Minute, 0)
	verifier.Start(t.Context())
	deadline := time.Now().Add(5 * time.Second)
	for !verifier.Ready(t.Context()) {
		if time.Now().After(deadline) {
			t.Fatal("the staff verifier never fetched the jwks")
		}
		time.Sleep(5 * time.Millisecond)
	}
	staff := func(role string) string {
		now := time.Now()
		claims := jwt.MapClaims{"iss": staffIssuer, "aud": staffAudience, "sub": "staff-1",
			"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
		if role != "" {
			claims["roles"] = []string{role}
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
		tok.Header["kid"] = staffKid
		signed, err := tok.SignedString(priv)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}

	manual := curated.NewHolder()
	created := time.Now()
	svc := &curation.Service{
		Rules:  curation.NewHolder(),
		Store:  curation.NewStore(pool),
		Manual: manual,
	}
	blobs, err := recording.NewBlobs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	playerVerifier, mint := newPlayerTokens(t)

	h := newHarnessWithDeps(t, Deps{
		Verifier:       verifier,
		PlayerVerifier: playerVerifier,
		Recordings:     recording.NewRepo(pool),
		RecordingBlobs: blobs,
		Curated:        svc,
		Curation:       svc,
	})

	env := &curationEnv{h: h, svc: svc, manual: manual, staff: staff, player: mint("player-1"), created: created}
	env.insert = func(id string, age time.Duration, tags []string, meta string) {
		if tags == nil {
			tags = []string{}
		}
		if meta == "" {
			meta = "{}"
		}
		if _, err := pool.Exec(t.Context(), `
			INSERT INTO recording (recording_id, kind, byte_size, sha256, meta, tags, created_at)
			VALUES ($1, 'replay', 10, $2, $3::jsonb, $4, $5)`,
			id, strings.Repeat("b", 64), meta, tags, created.Add(-age)); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		if _, err := pool.Exec(t.Context(),
			`INSERT INTO recording_player (recording_id, player_id) VALUES ($1, 'player-1')`, id); err != nil {
			t.Fatal(err)
		}
	}
	return env
}

func (e *curationEnv) call(t *testing.T, method, path, token, body string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = bytes.NewBufferString(body)
	}
	req, err := http.NewRequest(method, "http://"+e.h.public+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.h.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (e *curationEnv) publish(t *testing.T, body string) {
	t.Helper()
	doc, err := curation.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Rules.Publish(curation.State{Document: doc, Version: 7, LoadedAt: time.Now()})
}

const staffRule = `{"name":"hl","enabled":true,"window":"6h","refresh":"1h","limit":10,
 "filters":[{"tag":{"equals":"featured"}}],"order":{"meta":"score","direction":"desc"}}`

// TestStaffRoutesRequireAStaffTokenAtViewer: every route, every role. Viewer is enough for
// all four (preview evaluates and stores nothing); no token and a player token are 401; a
// valid staff token with no recognised role is 403.
func TestStaffRoutesRequireAStaffTokenAtViewer(t *testing.T) {
	e := newCurationEnv(t)
	routes := []struct{ method, path, body string }{
		{"GET", "/api/admin/patch/curation", ""},
		{"POST", "/api/admin/patch/curation/preview", staffRule},
		{"GET", "/api/admin/patch/recordings", ""},
		{"GET", "/api/admin/patch/recordings/keys", ""},
	}
	for _, r := range routes {
		for _, tc := range []struct {
			who   string
			token string
			want  int
			code  string
		}{
			{"no token", "", 401, "missing_token"},
			{"garbage", "not.a.token", 401, ""},
			{"a player token", e.player, 401, ""},
			{"a staff token with no roles", e.staff(""), 403, "insufficient_role"},
			{"a staff token with an unknown role", e.staff("auditor"), 403, "insufficient_role"},
			{"viewer", e.staff("viewer"), 200, ""},
			{"live_ops", e.staff("live_ops"), 200, ""},
			{"admin", e.staff("admin"), 200, ""},
		} {
			status, body := e.call(t, r.method, r.path, tc.token, r.body)
			if status != tc.want {
				t.Errorf("%s %s as %s = %d (%s), want %d", r.method, r.path, tc.who, status, body, tc.want)
			}
			if tc.code != "" && errorCode(t, body) != tc.code {
				t.Errorf("%s %s as %s code = %s, want %s", r.method, r.path, tc.who, errorCode(t, body), tc.code)
			}
		}
	}
}

func TestStaffRoutesAreAbsentWithoutCuration(t *testing.T) {
	h := newHarnessWithDeps(t, Deps{})
	if got := h.do(t, h.public, "/api/admin/patch/curation"); got.status != 404 {
		t.Errorf("status = %d", got.status)
	}
}

func TestCurationStatusRoute(t *testing.T) {
	e := newCurationEnv(t)
	tok := e.staff("viewer")

	status, body := e.call(t, "GET", "/api/admin/patch/curation", tok, "")
	var empty curation.Status
	if status != 200 || json.Unmarshal(body, &empty) != nil || empty.Loaded || empty.Rules == nil || len(empty.Rules) != 0 {
		t.Fatalf("before load: %d %s", status, body)
	}

	e.insert("r1", time.Minute, []string{"featured"}, `{"score":5}`)
	e.publish(t, `{"lists":[`+staffRule+`,
	  {"name":"bad","enabled":true,"window":"zz","refresh":"1h","limit":1,"filters":[]}]}`)
	e.svc.Pass(t.Context())

	status, body = e.call(t, "GET", "/api/admin/patch/curation", tok, "")
	var st struct {
		Loaded  bool `json:"loaded"`
		Version int  `json:"version"`
		Rules   []struct {
			Name          string  `json:"name"`
			Enabled       bool    `json:"enabled"`
			State         string  `json:"state"`
			ComputedAt    *string `json:"computed_at"`
			Size          *int    `json:"size"`
			NextRefreshAt *string `json:"next_refresh_at"`
			Errors        []struct {
				Path    string `json:"path"`
				Message string `json:"message"`
			} `json:"errors"`
			Rule map[string]any `json:"rule"`
		} `json:"rules"`
	}
	if status != 200 || json.Unmarshal(body, &st) != nil {
		t.Fatalf("%d %s", status, body)
	}
	if !st.Loaded || st.Version != 7 || len(st.Rules) != 2 {
		t.Fatalf("status = %s", body)
	}
	hl, bad := st.Rules[0], st.Rules[1]
	if hl.Name != "hl" || !hl.Enabled || hl.State != "serving" || hl.ComputedAt == nil || hl.Size == nil || *hl.Size != 1 || hl.NextRefreshAt == nil || len(hl.Errors) != 0 {
		t.Errorf("hl = %+v", hl)
	}
	if hl.Rule["window"] != "6h" {
		t.Errorf("hl.rule = %v", hl.Rule)
	}
	if bad.State != "error" || len(bad.Errors) != 1 || bad.Errors[0].Path != "lists[1].window" || bad.ComputedAt != nil {
		t.Errorf("bad = %+v", bad)
	}
}

func TestCurationPreviewRoute(t *testing.T) {
	e := newCurationEnv(t)
	tok := e.staff("viewer")
	e.insert("r1", time.Minute, []string{"featured"}, `{"score":5,"mode":"a"}`)
	e.insert("r2", 2*time.Minute, []string{"featured"}, `{"score":50,"mode":"b"}`)
	e.insert("r3", 3*time.Minute, []string{"other"}, `{"score":99}`)

	status, body := e.call(t, "POST", "/api/admin/patch/curation/preview", tok, staffRule)
	var got struct {
		Count      int `json:"count"`
		Recordings []struct {
			ID        string         `json:"recording_id"`
			CreatedAt string         `json:"created_at"`
			Tags      []string       `json:"tags"`
			Meta      map[string]any `json:"meta"`
		} `json:"recordings"`
	}
	if status != 200 || json.Unmarshal(body, &got) != nil {
		t.Fatalf("%d %s", status, body)
	}
	if got.Count != 2 || got.Recordings[0].ID != "r2" || got.Recordings[1].ID != "r1" ||
		!reflect.DeepEqual(got.Recordings[0].Tags, []string{"featured"}) ||
		got.Recordings[0].Meta["score"] != float64(50) || got.Recordings[0].CreatedAt == "" {
		t.Errorf("preview = %s", body)
	}

	// Nothing was stored, and a disabled rule previews just the same.
	if snaps, _ := e.svc.Store.Snapshots(t.Context()); len(snaps) != 0 {
		t.Errorf("snapshots = %v", snaps)
	}
	disabled := strings.Replace(staffRule, `"enabled":true`, `"enabled":false`, 1)
	if status, _ := e.call(t, "POST", "/api/admin/patch/curation/preview", tok, disabled); status != 200 {
		t.Errorf("disabled preview = %d", status)
	}

	// An invalid rule is a 400 naming every faulty field.
	status, body = e.call(t, "POST", "/api/admin/patch/curation/preview", tok, `{"name":"X","window":"1h","refresh":"1m","limit":0,"filters":[]}`)
	var bad struct {
		Error struct {
			Code    string `json:"code"`
			Details struct {
				Fields []struct{ Path, Message string } `json:"fields"`
			} `json:"details"`
		} `json:"error"`
	}
	if status != 400 || json.Unmarshal(body, &bad) != nil || bad.Error.Code != "validation_failed" || len(bad.Error.Details.Fields) != 2 {
		t.Errorf("invalid preview = %d %s", status, body)
	}
	if status, _ = e.call(t, "POST", "/api/admin/patch/curation/preview", tok, `not json`); status != 400 {
		t.Errorf("garbage preview = %d", status)
	}
	if status, _ = e.call(t, "POST", "/api/admin/patch/curation/preview", tok, strings.Repeat(" ", 70<<10)+staffRule); status != 413 {
		t.Errorf("oversized preview = %d", status)
	}
}

func TestRecordingsBrowseAndKeysRoutes(t *testing.T) {
	e := newCurationEnv(t)
	tok := e.staff("viewer")
	e.insert("r1", time.Minute, []string{"mode:a", "featured"}, `{"score":5,"label":"x"}`)
	e.insert("r2", 2*time.Minute, []string{"mode:b"}, `{"players":4}`)

	status, body := e.call(t, "GET", "/api/admin/patch/recordings?limit=1", tok, "")
	var list struct {
		Count      int `json:"count"`
		Recordings []struct {
			ID   string         `json:"recording_id"`
			Meta map[string]any `json:"meta"`
		} `json:"recordings"`
	}
	if status != 200 || json.Unmarshal(body, &list) != nil || list.Count != 1 || list.Recordings[0].ID != "r1" || list.Recordings[0].Meta["label"] != "x" {
		t.Errorf("browse = %d %s", status, body)
	}
	status, body = e.call(t, "GET", "/api/admin/patch/recordings?tag=mode:b", tok, "")
	if status != 200 || json.Unmarshal(body, &list) != nil || list.Count != 1 || list.Recordings[0].ID != "r2" {
		t.Errorf("browse by tag = %d %s", status, body)
	}
	for _, bad := range []string{"?limit=0", "?limit=201", "?limit=x", "?tag=has%20space"} {
		if status, _ := e.call(t, "GET", "/api/admin/patch/recordings"+bad, tok, ""); status != 400 {
			t.Errorf("browse%s = %d, want 400", bad, status)
		}
	}

	status, body = e.call(t, "GET", "/api/admin/patch/recordings/keys", tok, "")
	var keys curation.Keys
	if status != 200 || json.Unmarshal(body, &keys) != nil || keys.Sampled != 2 ||
		len(keys.TagPrefixes) != 1 || keys.TagPrefixes[0].Value != "mode:" || keys.TagPrefixes[0].Count != 2 || len(keys.MetaKeys) != 3 {
		t.Errorf("keys = %d %s", status, body)
	}
	for _, bad := range []string{"?last=0", "?last=2001", "?last=x"} {
		if status, _ := e.call(t, "GET", "/api/admin/patch/recordings/keys"+bad, tok, ""); status != 400 {
			t.Errorf("keys%s = %d, want 400", bad, status)
		}
	}
}

func listIDs(t *testing.T, body []byte) []string {
	t.Helper()
	var got struct {
		Recordings []struct {
			ID string `json:"id"`
		} `json:"recordings"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	ids := []string{}
	for _, r := range got.Recordings {
		ids = append(ids, r.ID)
	}
	return ids
}

// TestRuleDrivenListIsServedFromItsSnapshot: GET /patch/v1/recordings?list=<rule> serves
// the snapshot in its order, drops a deleted recording, honours ?limit=, and leaves manual
// lists alone.
func TestRuleDrivenListIsServedFromItsSnapshot(t *testing.T) {
	e := newCurationEnv(t)
	e.insert("low", time.Minute, []string{"featured"}, `{"score":5}`)
	e.insert("high", 2*time.Minute, []string{"featured"}, `{"score":50}`)
	e.insert("mid", 3*time.Minute, []string{"featured"}, `{"score":20}`)
	e.insert("untagged", 4*time.Minute, nil, `{"score":999}`)
	e.manual.Publish(curated.Document{"picks": {"untagged", "low"}})
	e.publish(t, `{"lists":[`+staffRule+`]}`)

	// Not computed yet: not found, like a list that was never published.
	status, body := e.call(t, "GET", "/patch/v1/recordings?list=hl", e.player, "")
	if status != 404 || errorCode(t, body) != "not_found" {
		t.Fatalf("before the first pass = %d %s", status, body)
	}

	e.svc.Pass(t.Context())
	status, body = e.call(t, "GET", "/patch/v1/recordings?list=hl", e.player, "")
	if want := []string{"high", "mid", "low"}; status != 200 || !reflect.DeepEqual(listIDs(t, body), want) {
		t.Fatalf("list = %d %v, want %v", status, listIDs(t, body), want)
	}
	if _, body = e.call(t, "GET", "/patch/v1/recordings?list=hl&limit=2", e.player, ""); !reflect.DeepEqual(listIDs(t, body), []string{"high", "mid"}) {
		t.Errorf("limit=2 = %v", listIDs(t, body))
	}

	// A deleted recording is dropped from the served list; the snapshot is not rewritten.
	deleteDirect(t, e, "mid")
	if _, body = e.call(t, "GET", "/patch/v1/recordings?list=hl", e.player, ""); !reflect.DeepEqual(listIDs(t, body), []string{"high", "low"}) {
		t.Errorf("after delete = %v", listIDs(t, body))
	}

	// Manual lists are unchanged.
	if _, body = e.call(t, "GET", "/patch/v1/recordings?list=picks", e.player, ""); !reflect.DeepEqual(listIDs(t, body), []string{"untagged", "low"}) {
		t.Errorf("manual list = %v", listIDs(t, body))
	}

	// Disabled: not served any more.
	e.publish(t, `{"lists":[`+strings.Replace(staffRule, `"enabled":true`, `"enabled":false`, 1)+`]}`)
	if status, _ = e.call(t, "GET", "/patch/v1/recordings?list=hl", e.player, ""); status != 404 {
		t.Errorf("disabled list = %d", status)
	}
}

func deleteDirect(t *testing.T, e *curationEnv, id string) {
	t.Helper()
	// The repo is shared with the server; delete through it as the producer's route would.
	if _, _, err := recording.NewRepo(e.svc.Store.Pool()).Delete(t.Context(), id); err != nil {
		t.Fatal(err)
	}
}
