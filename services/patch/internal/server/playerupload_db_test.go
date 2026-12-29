package server

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/api"
	"github.com/otomo-live/otomo/services/patch/internal/hostcheck"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/servicekey"
	"github.com/otomo-live/otomo/services/patch/internal/testdb"
)

// The whole player path against a real Postgres: host upload, the private-until-approved rule in
// the lists and on the bytes, the report, the queue, approval, hiding and erasure. The in-memory
// tests pin the HTTP contract; this one proves the SQL and the handlers agree.

func newPlayerDBEnv(t *testing.T) *playerEnv {
	t.Helper()
	repo := recording.NewRepo(testdb.Open(t))
	blobs, err := recording.NewBlobs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	authKey := writeServiceKey(t, "patch_auth")
	sessionKey := writeServiceKey(t, "patch_session")
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleAuth: authKey.path, servicekey.RoleSession: sessionKey.path})
	if err != nil {
		t.Fatal(err)
	}
	playerVerifier, mint := newPlayerTokens(t)
	staffVerifier, staff := newStaffTokens(t)
	now := time.Now()
	ended := now.Add(-time.Minute)
	host := &fakeHost{
		info:   hostcheck.Info{MatchID: matchA, Transport: "p2p_host", HostPlayerID: hostP, Status: "ended", EndedAt: &ended},
		roster: []string{hostP, peerP},
	}
	cfg := api.PlayerUploadConfig{MaxBytes: 4096, DailyUploads: 5, DailyBytes: 1 << 20, Concurrency: 4,
		Timeout: 30 * time.Second, Window: time.Hour, ReportsPerDay: 5}
	h := newHarnessWithDeps(t, Deps{
		ServiceKeys: keys, Verifier: staffVerifier, PlayerVerifier: playerVerifier,
		Recordings: repo, RecordingBlobs: blobs, Players: repo, HostCheck: host, PlayerUpload: cfg, Moderation: repo,
		Subjects: repo,
	})
	return &playerEnv{h: h, host: host, authKey: authKey.key, sessionKey: sessionKey.key, db: repo, hostTok: mint(hostP), peerTok: mint(peerP),
		randoTok: mint(randoP), staff: staff, cfg: cfg}
}

// TestSubjectRoutesAreSessionsAndAnswerTheContract: the export and erasure of one player, with
// Session's key alone; the erasure is idempotent and the export afterwards is empty.
func TestSubjectRoutesAreSessionsAndAnswerTheContract(t *testing.T) {
	e := newPlayerDBEnv(t)
	ctx := context.Background()
	rec := recording.Recording{ID: matchA, Kind: "replay", Size: 4, SHA256: strings.Repeat("ab", 32), Meta: []byte(`{}`),
		Players: []string{hostP, peerP}, Origin: recording.OriginPlayer, Uploader: hostP, Visibility: recording.VisibilityParticipants}
	if _, _, err := e.db.Put(ctx, rec); err != nil {
		t.Fatal(err)
	}
	path := "/internal/patch/subjects/" + strings.ToUpper(hostP)
	for name, c := range map[string]struct {
		tok  string
		want int
	}{"none": {"", 401}, "auth": {e.authKey, 403}, "player": {e.hostTok, 401}} {
		if s, _, b := e.call(t, e.h.api, "GET", path, c.tok, ""); s != c.want {
			t.Errorf("%s = %d %s, want %d", name, s, b, c.want)
		}
	}
	s, _, b := e.call(t, e.h.api, "GET", path, e.sessionKey, "")
	if s != 200 || !strings.Contains(string(b), `"service":"patch"`) || !strings.Contains(string(b), `"role":"uploader"`) ||
		!strings.Contains(string(b), `"player_id":"`+hostP+`"`) {
		t.Fatalf("export = %d %s", s, b)
	}
	s, _, b = e.call(t, e.h.api, "DELETE", path, e.sessionKey, "")
	if s != 200 || !strings.Contains(string(b), `{"table":"recording","rule":"deleted","rows":1`) {
		t.Fatalf("erase = %d %s", s, b)
	}
	s, _, b = e.call(t, e.h.api, "DELETE", path, e.sessionKey, "")
	if s != 200 || !strings.Contains(string(b), `{"table":"recording","rule":"deleted","rows":0`) {
		t.Fatalf("second erase = %d %s", s, b)
	}
	if s, _, b := e.call(t, e.h.api, "GET", path, e.sessionKey, ""); s != 200 || !strings.Contains(string(b), `"recordings":[]`) {
		t.Fatalf("export after erase = %d %s", s, b)
	}
	if s, _, _ := e.call(t, e.h.api, "GET", "/internal/patch/subjects/not-a-uuid", e.sessionKey, ""); s != 400 {
		t.Fatalf("malformed id = %d", s)
	}
}

func TestPlayerRecordingLifecycleAgainstPostgres(t *testing.T) {
	e := newPlayerDBEnv(t)
	status, _, body := e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if status != 201 {
		t.Fatalf("upload = %d %s", status, body)
	}
	if status, _, _ := e.put(t, matchA, e.hostTok, goodFields(replay), replay); status != 200 {
		t.Errorf("identical retry = %d, want 200", status)
	}

	list := func(tok, query string) []recording.Recording {
		t.Helper()
		resp := e.get2(t, "/patch/v1/recordings"+query, tok)
		var out struct {
			Recordings []recording.Recording `json:"recordings"`
		}
		b, _ := io.ReadAll(resp.Body)
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatalf("list %q: %v (%s)", query, err, b)
		}
		return out.Recordings
	}
	download := func(tok string) int { return e.get2(t, "/patch/v1/recordings/"+matchA+"/blob", tok).StatusCode }

	// Private: the host and the peer have it; a stranger does not, in any list or by id.
	if len(list(e.hostTok, "")) != 1 || len(list(e.peerTok, "")) != 1 || len(list(e.randoTok, "")) != 0 {
		t.Error("my-recordings lists are wrong")
	}
	if len(list(e.randoTok, "?tag=u:fun")) != 0 {
		t.Error("a private recording is listed by tag")
	}
	if download(e.peerTok) != 200 || download(e.randoTok) != 404 {
		t.Error("download access wrong before approval")
	}

	// The stranger cannot report it; the peer can; the host asks for review.
	path := "/patch/v1/recordings/" + matchA
	if s, _, _ := e.pub(t, "POST", path+"/report", e.randoTok, `{"reason":"spam"}`); s != 404 {
		t.Errorf("stranger report = %d", s)
	}
	if s, _, b := e.pub(t, "POST", path+"/report", e.peerTok, `{"reason":"cheating","note":"odd"}`); s != 201 {
		t.Fatalf("peer report = %d %s", s, b)
	}
	if s, _, _ := e.pub(t, "PUT", path+"/visibility", e.hostTok, `{"visibility":"public_pending"}`); s != 200 {
		t.Fatalf("visibility = %d", s)
	}

	// Staff see it, with the report, and approve it.
	viewer, liveOps := e.staff("viewer"), e.staff("live_ops")
	s, _, b := e.pub(t, "GET", "/api/admin/patch/moderation", viewer, "")
	if s != 200 || !strings.Contains(string(b), matchA) || !strings.Contains(string(b), `"cheating":1`) {
		t.Fatalf("queue = %d %s", s, b)
	}
	if s, _, b := e.pub(t, "GET", "/api/admin/patch/moderation/"+matchA, viewer, ""); s != 200 || !strings.Contains(string(b), `"note":"odd"`) {
		t.Fatalf("detail = %d %s", s, b)
	}
	if s, _, b := e.pub(t, "POST", "/api/admin/patch/moderation/"+matchA+"/approve", liveOps, `{"tags":["featured"]}`); s != 200 {
		t.Fatalf("approve = %d %s", s, b)
	}
	if s, _, b := e.pub(t, "GET", "/api/admin/patch/moderation-summary", viewer, ""); s != 200 || !strings.Contains(string(b), `"reported":0`) {
		t.Errorf("summary = %d %s", s, b)
	}

	// Public now: everyone lists it under the staff tag and reads it; the player tag is still u:.
	if got := list(e.randoTok, "?tag=featured"); len(got) != 1 || got[0].Visibility != "public" {
		t.Errorf("approved recording not listed: %+v", got)
	}
	if download(e.randoTok) != 200 {
		t.Error("an approved recording is not readable by a stranger")
	}

	// Hidden: gone for everybody, including its own host, still there for staff.
	if s, _, _ := e.pub(t, "POST", "/api/admin/patch/moderation/"+matchA+"/hide", liveOps, `{"note":"x"}`); s != 200 {
		t.Fatal("hide")
	}
	if download(e.hostTok) != 404 || len(list(e.hostTok, "")) != 0 || len(list(e.randoTok, "?tag=featured")) != 0 {
		t.Error("a hidden recording is still reachable by players")
	}
	if s, _, b := e.pub(t, "GET", "/api/admin/patch/moderation?state=hidden", viewer, ""); s != 200 || !strings.Contains(string(b), matchA) {
		t.Errorf("hidden queue = %d %s", s, b)
	}

	// Erasure of the host removes the recording and its bytes.
	s, _, b = e.call(t, e.h.api, "DELETE", "/internal/patch/player/"+hostP+"/recordings", e.authKey, "")
	if s != 200 || !strings.Contains(string(b), `"recordings_deleted":1`) {
		t.Fatalf("erase = %d %s", s, b)
	}
	if s, _, _ := e.pub(t, "GET", "/api/admin/patch/moderation/"+matchA, viewer, ""); s != 404 {
		t.Errorf("detail after erase = %d", s)
	}
	if s, _, _ := e.pub(t, "POST", "/api/admin/patch/moderation/"+matchA+"/approve", liveOps, ""); s != 404 {
		t.Errorf("approve after erase = %d", s)
	}
}

func TestStaffDeleteRemovesRowAndBytesAgainstPostgres(t *testing.T) {
	e := newPlayerDBEnv(t)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if s, _, _ := e.pub(t, "DELETE", "/api/admin/patch/moderation/"+matchA+"?note=abuse", e.staff("admin"), ""); s != 204 {
		t.Fatalf("delete = %d", s)
	}
	if e.get2(t, "/patch/v1/recordings/"+matchA+"/blob", e.hostTok).StatusCode != 404 {
		t.Error("a deleted recording is still served")
	}
	// The host cannot simply upload it again: staff's decision stands (tombstone).
	if s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 403 || !strings.Contains(string(b), "recording_removed") {
		t.Errorf("re-upload after a staff delete = %d %s", s, b)
	}
}
