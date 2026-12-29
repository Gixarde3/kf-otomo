package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/patch/internal/api"
	"github.com/otomo-live/otomo/services/patch/internal/auth"
	"github.com/otomo-live/otomo/services/patch/internal/hostcheck"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/servicekey"
)

// The player upload, the report and visibility routes, the moderation queue and the erase
// hook, through the real listeners. The index is an in-memory fake (the SQL has its own tests
// in internal/recording), so these tests pin the HTTP contract and the security properties:
// who may call what, what is refused before a byte is read, and what is never stored.

const (
	matchA = "11111111-1111-4111-8111-111111111111"
	hostP  = "00000000-0000-4000-8000-00000000000a"
	peerP  = "00000000-0000-4000-8000-00000000000b"
	randoP = "00000000-0000-4000-8000-00000000000c"
)

// fakeHost is the Allocator and Matchmaker answers for one match.
type fakeHost struct {
	mu      sync.Mutex
	info    hostcheck.Info
	hostErr error
	roster  []string
	rostErr error
	calls   int
}

func (f *fakeHost) Host(_ context.Context, matchID string) (hostcheck.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.hostErr != nil {
		return hostcheck.Info{}, f.hostErr
	}
	if matchID != matchA {
		return hostcheck.Info{}, hostcheck.ErrNoMatch
	}
	return f.info, nil
}

func (f *fakeHost) Players(_ context.Context, matchID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rostErr != nil {
		return nil, f.rostErr
	}
	return append([]string(nil), f.roster...), nil
}

// fakePlayerRepo adds the player-route behaviour to the in-memory index.
type fakePlayerRepo struct {
	*fakeRepo
	mu            sync.Mutex
	reservedFor   map[string]int
	reserved      int
	released      int
	releasedBytes int64
	putErr        error
	tombstones    map[string]bool
	maxUploads    int
	storedBytes   int64
	reports       map[string]string // recording+reporter -> reason
	actions       []string          // "<action> <id> by <actor>"
	deleted       []string
	erased        []string
}

func newFakePlayerRepo() *fakePlayerRepo {
	return &fakePlayerRepo{fakeRepo: newFakeRepo(), reservedFor: map[string]int{}, reports: map[string]string{}, tombstones: map[string]bool{}}
}

func (f *fakePlayerRepo) Tombstoned(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tombstones[id], nil
}

func (f *fakePlayerRepo) Put(ctx context.Context, rec recording.Recording) (recording.Recording, bool, error) {
	if f.putErr != nil {
		return recording.Recording{}, false, f.putErr
	}
	if existing, err := f.fakeRepo.Get(ctx, rec.ID); err == nil && existing.Uploader != rec.Uploader {
		return recording.Recording{}, false, recording.ErrConflict
	}
	return f.fakeRepo.Put(ctx, rec)
}

func (f *fakePlayerRepo) GetVisible(_ context.Context, id, player string) (recording.Recording, error) {
	rec, err := f.fakeRepo.Get(context.Background(), id)
	if err != nil || rec.Hidden {
		return recording.Recording{}, recording.ErrNotFound
	}
	// A public player recording is reportable by anyone who can see it; anything else only by its
	// participants (a stranger must not be able to exempt a recording from retention).
	if (rec.Visibility == "public" && rec.Origin == "player") || contains(rec.Players, player) {
		return rec, nil
	}
	return recording.Recording{}, recording.ErrNotFound
}

func (f *fakePlayerRepo) ReserveQuota(_ context.Context, player string, size int64, maxUploads int, maxBytes int64) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reservedFor[player] >= maxUploads {
		return false, "", nil
	}
	f.reservedFor[player]++
	f.reserved++
	return true, "2026-11-20", nil
}

func (f *fakePlayerRepo) ReleaseQuota(_ context.Context, player, _ string, bytes int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reservedFor[player]--
	f.released++
	f.releasedBytes += bytes
	return nil
}

func (f *fakePlayerRepo) StoredBytes(context.Context) (int64, error) { return f.storedBytes, nil }

func (f *fakePlayerRepo) SetVisibility(_ context.Context, id, uploader, visibility string) (recording.Recording, error) {
	if err := recording.ValidateVisibilityRequest(visibility); err != nil {
		return recording.Recording{}, err
	}
	f.fakeRepo.mu.Lock()
	defer f.fakeRepo.mu.Unlock()
	rec, ok := f.fakeRepo.rows[id]
	if !ok || rec.Uploader != uploader || rec.Hidden {
		return recording.Recording{}, recording.ErrNotFound
	}
	rec.Visibility = visibility
	f.fakeRepo.rows[id] = rec
	return rec, nil
}

func (f *fakePlayerRepo) AddReportWithin(ctx context.Context, id, reporter, reason, _ string, limit int, since time.Time) (bool, error) {
	if limit > 0 {
		if n, _ := f.ReportsSince(ctx, reporter, since); n >= limit {
			return false, recording.ErrReportLimit
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !recording.ValidReason(reason) {
		return false, recording.ErrInvalidReason
	}
	key := id + "|" + reporter
	if _, dup := f.reports[key]; dup {
		return false, nil
	}
	f.reports[key] = reason
	return true, nil
}

func (f *fakePlayerRepo) ReportsSince(_ context.Context, reporter string, _ time.Time) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for k := range f.reports {
		if strings.HasSuffix(k, "|"+reporter) {
			n++
		}
	}
	return n, nil
}

func (f *fakePlayerRepo) Queue(_ context.Context, q recording.QueueFilter) ([]recording.ModerationRow, error) {
	f.mu.Lock()
	f.actions = append(f.actions, "queue "+q.State+" "+q.Origin+" "+q.Uploader+" "+strconv.Itoa(q.Limit)+" "+strconv.Itoa(q.Offset))
	f.mu.Unlock()
	return []recording.ModerationRow{{ID: "r1", Visibility: "public_pending", Tags: []string{}, Reasons: map[string]int{}}}, nil
}

func (f *fakePlayerRepo) Detail(_ context.Context, id string) (recording.ModerationDetail, error) {
	rec, err := f.fakeRepo.Get(context.Background(), id)
	if err != nil {
		return recording.ModerationDetail{}, err
	}
	return recording.ModerationDetail{ModerationRow: recording.ModerationRow{ID: rec.ID, Tags: []string{}, Reasons: map[string]int{}},
		Meta: rec.Meta}, nil
}

func (f *fakePlayerRepo) Apply(_ context.Context, id string, a recording.Action) (recording.ModerationRow, error) {
	if _, err := f.fakeRepo.Get(context.Background(), id); err != nil {
		return recording.ModerationRow{}, err
	}
	if err := recording.ValidateTags(a.Tags); err != nil {
		return recording.ModerationRow{}, err
	}
	f.mu.Lock()
	f.actions = append(f.actions, fmt.Sprintf("%s %s by %s pin=%v tags=%v", a.Kind, id, a.Actor, a.Pin, a.Tags))
	f.mu.Unlock()
	return recording.ModerationRow{ID: id, Tags: []string{}, Reasons: map[string]int{}}, nil
}

func (f *fakePlayerRepo) DeleteByStaff(ctx context.Context, id, actor, _ string) (string, error) {
	sha, ok, _ := f.fakeRepo.Delete(ctx, id)
	if !ok {
		return "", recording.ErrNotFound
	}
	f.mu.Lock()
	f.deleted = append(f.deleted, id+" by "+actor)
	f.tombstones[id] = true
	f.mu.Unlock()
	return sha, nil
}

func (f *fakePlayerRepo) Stats(context.Context) (recording.Stats, error) {
	return recording.Stats{Recordings: 5, Bytes: 100, OpenReports: 2, Pending: 1}, nil
}

func (f *fakePlayerRepo) ErasePlayer(_ context.Context, player string) ([]recording.Removed, int, error) {
	f.mu.Lock()
	f.erased = append(f.erased, player)
	f.mu.Unlock()
	return nil, 0, nil
}

// playerEnv is a server with the player routes on.
type playerEnv struct {
	h       *harness
	repo    *fakePlayerRepo
	host    *fakeHost
	gameSrv string
	authKey string
	// sessionKey and db are set by newPlayerDBEnv only: Session's key for the subject routes and
	// the real index behind them.
	sessionKey string
	db         *recording.Repo
	hostTok    string
	peerTok    string
	randoTok   string
	staff      func(role string) string
	cfg        api.PlayerUploadConfig
	now        *time.Time
	blobs      *recording.Blobs
}

func newPlayerEnv(t *testing.T, mutate func(*api.PlayerUploadConfig)) *playerEnv {
	t.Helper()
	repo := newFakePlayerRepo()
	blobs, err := recording.NewBlobs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gameSrv := writeServiceKey(t, "patch_gameserver")
	authKey := writeServiceKey(t, "patch_auth")
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleGameServer: gameSrv.path,
		servicekey.RoleAuth:       authKey.path,
	})
	if err != nil {
		t.Fatal(err)
	}
	playerVerifier, mint := newPlayerTokens(t)
	staffVerifier, staff := newStaffTokens(t)

	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	ended := now.Add(-time.Hour)
	host := &fakeHost{
		info:   hostcheck.Info{MatchID: matchA, Transport: "p2p_host", HostPlayerID: hostP, Status: "ended", EndedAt: &ended},
		roster: []string{hostP, peerP},
	}
	cfg := api.PlayerUploadConfig{
		MaxBytes: 4096, DailyUploads: 3, DailyBytes: 1 << 20, MinInterval: 0, Concurrency: 4,
		Timeout: 30 * time.Second, Window: 24 * time.Hour, ReportsPerDay: 2,
		Now: func() time.Time { return now },
	}
	if mutate != nil {
		mutate(&cfg)
	}
	h := newHarnessWithDeps(t, Deps{
		ServiceKeys:    keys,
		Verifier:       staffVerifier,
		PlayerVerifier: playerVerifier,
		Recordings:     repo,
		RecordingBlobs: blobs,
		Players:        repo,
		HostCheck:      host,
		PlayerUpload:   cfg,
		Moderation:     repo,
	})
	return &playerEnv{h: h, repo: repo, host: host, gameSrv: gameSrv.key, authKey: authKey.key,
		hostTok: mint(hostP), peerTok: mint(peerP), randoTok: mint(randoP), staff: staff, cfg: cfg, now: &now, blobs: blobs}
}

// newStaffTokens builds a staff-domain verifier over an httptest JWKS and a minter for tokens
// carrying one role (or none).
func newStaffTokens(t *testing.T) (*auth.Verifier, func(role string) string) {
	t.Helper()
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
	v := auth.NewVerifier(jwks.URL, staffIssuer, staffAudience, time.Minute, 0)
	v.Start(t.Context())
	deadline := time.Now().Add(5 * time.Second)
	for !v.Ready(t.Context()) {
		if time.Now().After(deadline) {
			t.Fatal("the staff verifier never fetched the jwks")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return v, func(role string) string {
		now := time.Now()
		claims := jwt.MapClaims{"iss": staffIssuer, "aud": staffAudience, "sub": "staff-7",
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
}

// goodFields is a valid host upload's metadata for body.
func goodFields(body []byte) [][2]string {
	return [][2]string{
		{"kind", "replay.v1"},
		{"sha256", digest(body)},
		{"size", strconv.Itoa(len(body))},
		{"release_id", "42"},
		{"meta", `{"map":"arena","score":[3,1]}`},
		{"players", hostP},
		{"players", peerP},
		{"tags", "fun"},
	}
}

// without drops every field called name; with replaces it.
func without(fields [][2]string, name string) [][2]string {
	var out [][2]string
	for _, f := range fields {
		if f[0] != name {
			out = append(out, f)
		}
	}
	return out
}

func with(fields [][2]string, name, value string) [][2]string {
	return append(without(fields, name), [2]string{name, value})
}

// put uploads as the given player token. The bytes go last in the "file" part.
func (e *playerEnv) put(t *testing.T, id, token string, fields [][2]string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range fields {
		_ = mw.WriteField(f[0], f[1])
	}
	fw, _ := mw.CreateFormFile("file", "r.bin")
	_, _ = fw.Write(body)
	_ = mw.Close()
	req, err := http.NewRequest(http.MethodPut, "http://"+e.h.public+"/patch/v1/recordings/"+id, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return e.send(t, req)
}

func (e *playerEnv) send(t *testing.T, req *http.Request) (int, http.Header, []byte) {
	t.Helper()
	resp, err := e.h.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b
}

func (e *playerEnv) call(t *testing.T, listener, method, path, token, body string) (int, http.Header, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, "http://"+listener+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return e.send(t, req)
}

func (e *playerEnv) pub(t *testing.T, method, path, token, body string) (int, http.Header, []byte) {
	return e.call(t, e.h.public, method, path, token, body)
}

var replay = []byte("OTRP\x01 length-prefixed replay bytes \x00\xff")

func TestHostUploadStoresAndServesAnOpaqueAttachment(t *testing.T) {
	e := newPlayerEnv(t, nil)
	status, _, body := e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if status != http.StatusCreated {
		t.Fatalf("status = %d (%s)", status, body)
	}
	var got uploadBody
	_ = json.Unmarshal(body, &got)
	r := got.Recording
	if r.Origin != "player" || r.Uploader != hostP || r.ReleaseID != 42 || r.Visibility != "participants" || r.Kind != "replay.v1" {
		t.Errorf("stored = %+v", r)
	}
	if !contains(r.Tags, "u:fun") || contains(r.Tags, "fun") {
		t.Errorf("tags = %v, want the player's tag namespaced", r.Tags)
	}
	if !contains(r.Players, hostP) || !contains(r.Players, peerP) {
		t.Errorf("players = %v", r.Players)
	}

	// A participant downloads the same bytes, as an opaque attachment.
	resp := e.get2(t, "/patch/v1/recordings/"+matchA+"/blob", e.peerTok)
	if resp.StatusCode != 200 {
		t.Fatalf("download = %d", resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(b, replay) {
		t.Error("the bytes changed")
	}
	h := resp.Header
	if h.Get("Content-Type") != "application/octet-stream" || h.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.HasPrefix(h.Get("Content-Disposition"), "attachment;") || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("headers = %v", h)
	}
	if strings.Contains(h.Get("Content-Disposition"), matchA) || strings.Contains(h.Get("Content-Disposition"), "/") {
		t.Errorf("the download name leaks the id or a path: %q", h.Get("Content-Disposition"))
	}
}

func (e *playerEnv) get2(t *testing.T, path, token string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "http://"+e.h.public+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestUploadRetryIsIdempotentAndFree(t *testing.T) {
	e := newPlayerEnv(t, nil)
	if s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 201 {
		t.Fatalf("first = %d %s", s, b)
	}
	if e.repo.reserved != 1 {
		t.Fatalf("reserved = %d", e.repo.reserved)
	}
	for i := 0; i < 3; i++ {
		if s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 200 {
			t.Fatalf("retry %d = %d %s, want 200", i, s, b)
		}
	}
	if e.repo.reserved != 1 {
		t.Errorf("a retry charged the quota: reserved = %d", e.repo.reserved)
	}
}

func TestOnlyTheHostMayUpload(t *testing.T) {
	e := newPlayerEnv(t, nil)
	for name, tok := range map[string]string{"a peer": e.peerTok, "a stranger": e.randoTok} {
		s, _, b := e.put(t, matchA, tok, goodFields(replay), replay)
		if s != 403 || errorCode(t, b) != "not_host" {
			t.Errorf("%s: %d %s", name, s, b)
		}
	}
	if len(e.repo.rows) != 0 {
		t.Error("a refused upload stored a row")
	}
	if e.repo.reserved != 0 {
		t.Error("a refused upload took quota before authorisation")
	}
}

func TestUploadRefusesWithoutTheRightToken(t *testing.T) {
	e := newPlayerEnv(t, nil)
	cases := map[string]string{
		"no token":     "",
		"staff token":  e.staff("admin"),
		"service key":  e.gameSrv,
		"garbage":      "not.a.jwt",
		"auth key too": e.authKey,
	}
	for name, tok := range cases {
		s, _, b := e.put(t, matchA, tok, goodFields(replay), replay)
		if s != 401 {
			t.Errorf("%s: status %d %s, want 401", name, s, b)
		}
	}
	if e.host.calls != 0 {
		t.Error("the host check ran for an unauthenticated caller")
	}
}

// A player token must never reach an internal route, and a service key must not open the
// player route's behaviour.
func TestPlayerTokenNeverReachesInternalRoutes(t *testing.T) {
	e := newPlayerEnv(t, nil)
	for _, r := range []struct{ method, path string }{
		{"PUT", "/internal/patch/recording/" + matchA},
		{"DELETE", "/internal/patch/recording/" + matchA},
		{"GET", "/internal/patch/recording/" + matchA + "/blob"},
		{"DELETE", "/internal/patch/player/" + hostP + "/recordings"},
	} {
		s, _, _ := e.call(t, e.h.api, r.method, r.path, e.hostTok, "")
		if s != 401 {
			t.Errorf("%s %s with a player token = %d, want 401", r.method, r.path, s)
		}
	}
	// The producer's route and the player's do not overlap: the producer key on the player
	// route is not a player token.
	if s, _, _ := e.put(t, matchA, e.gameSrv, goodFields(replay), replay); s != 401 {
		t.Errorf("service key on the player route = %d", s)
	}
}

func TestPlayersMustBeInTheRoster(t *testing.T) {
	e := newPlayerEnv(t, nil)
	f := append(goodFields(replay), [2]string{"players", randoP})
	s, _, b := e.put(t, matchA, e.hostTok, f, replay)
	if s != 403 || errorCode(t, b) != "players_not_in_match" {
		t.Errorf("a player outside the roster: %d %s", s, b)
	}
	if len(e.repo.rows) != 0 || e.repo.reserved != 0 {
		t.Error("something was stored or charged")
	}

	// The host is added even when the client omits itself, and the roster must hold the host.
	f = append(without(goodFields(replay), "players"), [2]string{"players", peerP})
	s, _, b = e.put(t, matchA, e.hostTok, f, replay)
	if s != 201 {
		t.Fatalf("omitting the host: %d %s", s, b)
	}
	var got uploadBody
	_ = json.Unmarshal(b, &got)
	if !contains(got.Recording.Players, hostP) {
		t.Errorf("players = %v, want the host added", got.Recording.Players)
	}
}

func TestRosterWithoutTheHostIsRefused(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.host.roster = []string{peerP}
	if s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 403 {
		t.Errorf("status %d %s", s, b)
	}
}

func TestDigestAndSizeMismatchStoreNothingAndRefundTheQuota(t *testing.T) {
	e := newPlayerEnv(t, nil)
	bad := with(goodFields(replay), "sha256", digest([]byte("something else")))
	s, _, b := e.put(t, matchA, e.hostTok, bad, replay)
	if s != 400 || errorCode(t, b) != "digest_mismatch" {
		t.Errorf("digest: %d %s", s, b)
	}
	short := with(goodFields(replay), "size", strconv.Itoa(len(replay)+5))
	s, _, b = e.put(t, matchA, e.hostTok, short, replay)
	if s != 400 || errorCode(t, b) != "size_mismatch" {
		t.Errorf("size: %d %s", s, b)
	}
	if len(e.repo.rows) != 0 {
		t.Error("a row was stored")
	}
	if e.repo.reserved != 2 || e.repo.released != 2 || e.repo.reservedFor[hostP] != 0 {
		t.Errorf("quota: reserved=%d released=%d net=%d, want the charges given back",
			e.repo.reserved, e.repo.released, e.repo.reservedFor[hostP])
	}
}

func TestSizeCapIsEnforcedBeforeAndWhileStreaming(t *testing.T) {
	e := newPlayerEnv(t, nil)
	big := bytes.Repeat([]byte{7}, int(e.cfg.MaxBytes)+1)
	// Declared over the cap: refused before any byte is read or quota is taken.
	s, _, b := e.put(t, matchA, e.hostTok, goodFields(big), big)
	if s != 413 || errorCode(t, b) != "recording_too_large" {
		t.Errorf("declared: %d %s", s, b)
	}
	if e.repo.reserved != 0 {
		t.Error("quota taken for an over-cap declaration")
	}
	// Declared small, sent large: the stream is cut at the cap.
	f := goodFields(replay)
	s, _, b = e.put(t, matchA, e.hostTok, f, big)
	if s != 413 && !(s == 400 && errorCode(t, b) == "size_mismatch") {
		t.Errorf("lying size: %d %s", s, b)
	}
	if len(e.repo.rows) != 0 {
		t.Error("a row was stored")
	}
}

func TestDailyQuotaAndRateLimit(t *testing.T) {
	e := newPlayerEnv(t, nil)
	ids := []string{matchA}
	_ = ids
	// Three different bodies against a three-per-day allowance; every id is the match's, so
	// use the same match with distinct content only via a fresh env per step.
	for i := 0; i < 3; i++ {
		e.repo.reservedFor[hostP] = i // simulate prior uploads today
		body := []byte(fmt.Sprintf("replay number %d", i))
		e.repo.rows = map[string]recording.Recording{}
		if s, _, b := e.put(t, matchA, e.hostTok, goodFields(body), body); s != 201 {
			t.Fatalf("upload %d = %d %s", i, s, b)
		}
	}
	e.repo.rows = map[string]recording.Recording{}
	e.repo.reservedFor[hostP] = 3
	body := []byte("one too many")
	s, h, b := e.put(t, matchA, e.hostTok, goodFields(body), body)
	if s != 429 || errorCode(t, b) != "quota_exceeded" {
		t.Fatalf("over the quota: %d %s", s, b)
	}
	if n, _ := strconv.Atoi(h.Get("Retry-After")); n < 1 || n > 86401 {
		t.Errorf("Retry-After = %q", h.Get("Retry-After"))
	}

	// The per-player interval is separate.
	e2 := newPlayerEnv(t, func(c *api.PlayerUploadConfig) { c.MinInterval = time.Hour })
	if s, _, b := e2.put(t, matchA, e2.hostTok, goodFields(replay), replay); s != 201 {
		t.Fatalf("first = %d %s", s, b)
	}
	s, h, b = e2.put(t, matchA, e2.hostTok, goodFields(replay), replay)
	if s != 429 || errorCode(t, b) != "rate_limited" || h.Get("Retry-After") == "" {
		t.Errorf("second within the interval: %d %s retry=%q", s, b, h.Get("Retry-After"))
	}
}

func TestHostCheckFailuresAreRetryableAndNeverAccept(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.host.hostErr = hostcheck.ErrUnavailable
	s, h, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if s != 503 || errorCode(t, b) != "host_check_unavailable" || h.Get("Retry-After") == "" {
		t.Errorf("allocator down: %d %s", s, b)
	}
	e.host.hostErr = nil
	e.host.rostErr = hostcheck.ErrUnavailable
	s, _, b = e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if s != 503 {
		t.Errorf("matchmaker down: %d %s", s, b)
	}
	e.host.rostErr = nil
	e.host.hostErr = hostcheck.ErrNotP2P
	if s, _, b = e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 409 || errorCode(t, b) != "not_p2p" {
		t.Errorf("dedicated match: %d %s", s, b)
	}
	if len(e.repo.rows) != 0 {
		t.Error("a row was stored while the match could not be verified")
	}
	// An unknown match.
	e.host.hostErr = nil
	if s, _, _ := e.put(t, "22222222-2222-4222-8222-222222222222", e.hostTok, goodFields(replay), replay); s != 404 {
		t.Errorf("unknown match = %d", s)
	}
}

func TestUploadWindowAndStorageCap(t *testing.T) {
	e := newPlayerEnv(t, nil)
	old := e.now.Add(-48 * time.Hour)
	e.host.info.EndedAt = &old
	if s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 403 || errorCode(t, b) != "upload_window_closed" {
		t.Errorf("late upload: %d %s", s, b)
	}

	e = newPlayerEnv(t, func(c *api.PlayerUploadConfig) { c.DiskCap = 100 })
	e.repo.storedBytes = 90
	s, h, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if s != 503 || errorCode(t, b) != "storage_full" || h.Get("Retry-After") == "" {
		t.Errorf("full disk: %d %s", s, b)
	}
	if e.repo.reserved != 0 {
		t.Error("quota taken although the disk is full")
	}
}

func TestMalformedUploadsAreRefused(t *testing.T) {
	e := newPlayerEnv(t, nil)
	base := goodFields(replay)
	cases := map[string]struct {
		id     string
		fields [][2]string
		code   string
	}{
		"id is not a match id": {"match-1", base, "validation_failed"},
		"upper-case id":        {"ABCDEF01-1111-4111-8111-111111111111", base, "validation_failed"},
		"no release id":        {matchA, without(base, "release_id"), "validation_failed"},
		"release id zero":      {matchA, with(base, "release_id", "0"), "validation_failed"},
		"no kind":              {matchA, without(base, "kind"), "validation_failed"},
		"bad kind":             {matchA, with(base, "kind", "../x"), "validation_failed"},
		"public asked for":     {matchA, with(base, "visibility", "public"), "validation_failed"},
		"unknown field":        {matchA, append(base, [2]string{"uploader", hostP}), "validation_failed"},
		"origin smuggled":      {matchA, append(base, [2]string{"origin", "server"}), "validation_failed"},
		"meta array":           {matchA, with(base, "meta", `[1]`), "validation_failed"},
		"meta null":            {matchA, with(base, "meta", `{"a":null}`), "validation_failed"},
		"meta too deep":        {matchA, with(base, "meta", `{"a":{"b":{"c":{"d":1}}}}`), "validation_failed"},
		"bad tag":              {matchA, append(base, [2]string{"tags", "a b"}), "validation_failed"},
		"too many tags":        {matchA, tagsN(base, 7), "validation_failed"},
		"duplicated kind":      {matchA, append(base, [2]string{"kind", "replay.v1"}), "validation_failed"},
		"player id is a path":  {matchA, append(without(base, "players"), [2]string{"players", "../etc"}), "validation_failed"},
		"sha256 not hex":       {matchA, with(base, "sha256", strings.Repeat("z", 64)), "validation_failed"},
		"size not a number":    {matchA, with(base, "size", "ten"), "validation_failed"},
		"size zero":            {matchA, with(base, "size", "0"), "validation_failed"},
	}
	for name, c := range cases {
		s, _, b := e.put(t, c.id, e.hostTok, c.fields, replay)
		if s != 400 || errorCode(t, b) != c.code {
			t.Errorf("%s: %d %s", name, s, b)
		}
	}
	if len(e.repo.rows) != 0 || e.repo.reserved != 0 {
		t.Errorf("malformed uploads stored=%d charged=%d", len(e.repo.rows), e.repo.reserved)
	}
}

func tagsN(base [][2]string, n int) [][2]string {
	out := append([][2]string(nil), base...)
	for i := 0; i < n; i++ {
		out = append(out, [2]string{"tags", "t" + strconv.Itoa(i)})
	}
	return out
}

func TestKindAllowListAndNotConfigured(t *testing.T) {
	e := newPlayerEnv(t, func(c *api.PlayerUploadConfig) { c.Kinds = []string{"replay.v2"} })
	s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if s != 400 || errorCode(t, b) != "unsupported_kind" {
		t.Errorf("kind outside the list: %d %s", s, b)
	}

	// With no host check the route does not exist at all.
	repo := newFakePlayerRepo()
	blobs, _ := recording.NewBlobs(t.TempDir())
	pv, mint := newPlayerTokens(t)
	h := newHarnessWithDeps(t, Deps{PlayerVerifier: pv, Recordings: repo, RecordingBlobs: blobs, Players: repo})
	e2 := &playerEnv{h: h, repo: repo}
	if s, _, _ := e2.put(t, matchA, mint(hostP), goodFields(replay), replay); s != 404 && s != 405 {
		t.Errorf("upload without a host check = %d, want the route absent", s)
	}
}

func TestStrangersCannotReadAPrivateReplayButParticipantsCan(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	path := "/patch/v1/recordings/" + matchA + "/blob"
	for name, c := range map[string]struct {
		tok  string
		want int
	}{"host": {e.hostTok, 200}, "peer on the roster": {e.peerTok, 200}, "stranger": {e.randoTok, 404}, "anonymous": {"", 401}} {
		if got := e.get2(t, path, c.tok).StatusCode; got != c.want {
			t.Errorf("%s: status %d, want %d", name, got, c.want)
		}
	}
}

func TestReportRoute(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	path := "/patch/v1/recordings/" + matchA + "/report"

	s, _, b := e.pub(t, "POST", path, e.peerTok, `{"reason":"cheating","note":"aimbot"}`)
	if s != 201 {
		t.Fatalf("report = %d %s", s, b)
	}
	if s, _, _ := e.pub(t, "POST", path, e.peerTok, `{"reason":"spam"}`); s != 200 {
		t.Errorf("a repeat report = %d, want 200", s)
	}
	// A player who cannot see the recording cannot report it, and learns nothing about it.
	if s, _, b := e.pub(t, "POST", path, e.randoTok, `{"reason":"spam"}`); s != 404 {
		t.Errorf("a stranger's report = %d %s", s, b)
	}
	for name, body := range map[string]string{
		"bad reason":    `{"reason":"because"}`,
		"no reason":     `{}`,
		"unknown field": `{"reason":"spam","extra":1}`,
		"long note":     `{"reason":"spam","note":"` + strings.Repeat("x", 300) + `"}`,
		"control note":  "{\"reason\":\"spam\",\"note\":\"a\\u0001b\"}",
		"not json":      `reason=spam`,
	} {
		if s, _, b := e.pub(t, "POST", path, e.peerTok, body); s != 400 {
			t.Errorf("%s: %d %s", name, s, b)
		}
	}
	if s, _, _ := e.pub(t, "POST", path, "", `{"reason":"spam"}`); s != 401 {
		t.Errorf("anonymous report = %d", s)
	}
	if s, _, _ := e.pub(t, "POST", path, e.staff("admin"), `{"reason":"spam"}`); s != 401 {
		t.Errorf("staff token report = %d", s)
	}

	// The per-day budget is two.
	other := "33333333-3333-4333-8333-333333333333"
	e.repo.rows[other] = recording.Recording{ID: other, Origin: "server", Players: []string{peerP}}
	if s, _, _ := e.pub(t, "POST", "/patch/v1/recordings/"+other+"/report", e.peerTok, `{"reason":"spam"}`); s != 201 {
		t.Fatalf("second distinct report = %d", s)
	}
	third := "44444444-4444-4444-8444-444444444444"
	e.repo.rows[third] = recording.Recording{ID: third, Origin: "server", Players: []string{peerP}}
	s, h, _ := e.pub(t, "POST", "/patch/v1/recordings/"+third+"/report", e.peerTok, `{"reason":"spam"}`)
	if s != 429 || h.Get("Retry-After") == "" {
		t.Errorf("over the daily report budget = %d", s)
	}
}

func TestVisibilityRoute(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	path := "/patch/v1/recordings/" + matchA + "/visibility"

	if s, _, b := e.pub(t, "PUT", path, e.hostTok, `{"visibility":"public_pending"}`); s != 200 || !strings.Contains(string(b), `"public_pending"`) {
		t.Errorf("host asks for review: %d %s", s, b)
	}
	if s, _, _ := e.pub(t, "PUT", path, e.hostTok, `{"visibility":"public"}`); s != 400 {
		t.Errorf("host sets public: %d", s)
	}
	if s, _, _ := e.pub(t, "PUT", path, e.peerTok, `{"visibility":"public_pending"}`); s != 404 {
		t.Errorf("a participant who did not upload: %d", s)
	}
	if s, _, _ := e.pub(t, "PUT", path, "", `{"visibility":"public_pending"}`); s != 401 {
		t.Errorf("anonymous: %d", s)
	}
}

// The role matrix of the staff routes: nobody without a staff token, viewer reads, live_ops
// decides and downloads, admin deletes. A player token never gets in.
func TestModerationRoleMatrix(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	id := matchA

	type route struct {
		method, path, body string
		min                string // lowest role that gets 2xx
	}
	routes := []route{
		{"GET", "/api/admin/patch/moderation", "", "viewer"},
		{"GET", "/api/admin/patch/moderation-summary", "", "viewer"},
		{"GET", "/api/admin/patch/moderation/" + id, "", "viewer"},
		{"GET", "/api/admin/patch/moderation/" + id + "/blob", "", "live_ops"},
		{"POST", "/api/admin/patch/moderation/" + id + "/hide", `{"note":"n"}`, "live_ops"},
		{"POST", "/api/admin/patch/moderation/" + id + "/unhide", "", "live_ops"},
		{"POST", "/api/admin/patch/moderation/" + id + "/unpublish", "", "live_ops"},
		{"POST", "/api/admin/patch/moderation/" + id + "/dismiss", "", "live_ops"},
		{"POST", "/api/admin/patch/moderation/" + id + "/approve", `{"tags":["featured"]}`, "live_ops"},
		{"DELETE", "/api/admin/patch/moderation/" + id + "?note=bye", "", "admin"},
	}
	rank := map[string]int{"viewer": 1, "live_ops": 2, "admin": 3}
	for _, r := range routes {
		// Order matters only for the delete, which goes last; re-add the row for it.
		for _, c := range []struct{ name, tok, role string }{
			{"anonymous", "", ""},
			{"player", e.hostTok, ""},
			{"no role", e.staff(""), ""},
			{"viewer", e.staff("viewer"), "viewer"},
			{"live_ops", e.staff("live_ops"), "live_ops"},
			{"admin", e.staff("admin"), "admin"},
		} {
			if _, err := e.repo.Get(context.Background(), id); err != nil {
				e.put(t, matchA, e.hostTok, goodFields(replay), replay)
			}
			s, _, b := e.pub(t, r.method, r.path, c.tok, r.body)
			switch {
			case c.tok == "" || c.name == "player":
				if s != 401 {
					t.Errorf("%s %s as %s = %d, want 401", r.method, r.path, c.name, s)
				}
			case c.role == "":
				if s != 403 {
					t.Errorf("%s %s as %s = %d, want 403", r.method, r.path, c.name, s)
				}
			case rank[c.role] >= rank[r.min]:
				if s/100 != 2 {
					t.Errorf("%s %s as %s = %d %s, want 2xx", r.method, r.path, c.name, s, b)
				}
			default:
				if s != 403 {
					t.Errorf("%s %s as %s = %d, want 403", r.method, r.path, c.name, s)
				}
			}
		}
	}
}

func TestModerationActionsRecordTheStaffAccountAndValidateInput(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	tok := e.staff("live_ops")
	base := "/api/admin/patch/moderation/" + matchA

	if s, _, b := e.pub(t, "POST", base+"/approve", tok, `{"tags":["featured"],"pin":false}`); s != 200 {
		t.Fatalf("approve = %d %s", s, b)
	}
	if s, _, _ := e.pub(t, "POST", base+"/approve", tok, ``); s != 200 {
		t.Fatal("approve with no body")
	}
	last := e.repo.actions[len(e.repo.actions)-1]
	if last != "approve "+matchA+" by staff-7 pin=true tags=[]" {
		t.Errorf("last action = %q, want pin to default to true", last)
	}
	if first := e.repo.actions[0]; first != "approve "+matchA+" by staff-7 pin=false tags=[featured]" {
		t.Errorf("first action = %q", first)
	}
	for name, c := range map[string]struct{ path, body string }{
		"bad tag":        {base + "/approve", `{"tags":["a b"]}`},
		"pin on hide":    {base + "/hide", `{"pin":true}`},
		"tags on hide":   {base + "/hide", `{"tags":["x"]}`},
		"unknown field":  {base + "/hide", `{"reason":"x"}`},
		"long note":      {base + "/hide", `{"note":"` + strings.Repeat("n", 300) + `"}`},
		"oversized body": {base + "/hide", `{"note":"` + strings.Repeat("n", 6000) + `"}`},
	} {
		if s, _, b := e.pub(t, "POST", c.path, tok, c.body); s != 400 {
			t.Errorf("%s: %d %s", name, s, b)
		}
	}
	if s, _, _ := e.pub(t, "POST", "/api/admin/patch/moderation/missing/hide", tok, ``); s != 404 {
		t.Errorf("unknown recording = %d", s)
	}
	if s, _, _ := e.pub(t, "POST", "/api/admin/patch/moderation/..%2Fx/hide", tok, ``); s != 404 && s != 400 {
		t.Errorf("a traversal id = %d", s)
	}
}

func TestModerationQueueParameters(t *testing.T) {
	e := newPlayerEnv(t, nil)
	tok := e.staff("viewer")
	if s, _, b := e.pub(t, "GET", "/api/admin/patch/moderation?state=reported&origin=player&uploader="+hostP+"&limit=5&offset=10", tok, ""); s != 200 {
		t.Fatalf("queue = %d %s", s, b)
	}
	if got := e.repo.actions[len(e.repo.actions)-1]; got != "queue reported player "+hostP+" 5 10" {
		t.Errorf("filter = %q", got)
	}
	for _, q := range []string{"state=bogus", "origin=martian", "limit=0", "limit=201", "offset=-1", "offset=10001", "uploader=a%20b", "limit=x"} {
		if s, _, _ := e.pub(t, "GET", "/api/admin/patch/moderation?"+q, tok, ""); s != 400 {
			t.Errorf("%s = %d, want 400", q, s)
		}
	}
	s, _, b := e.pub(t, "GET", "/api/admin/patch/moderation-summary", tok, "")
	if s != 200 || !strings.Contains(string(b), `"pending":1`) {
		t.Errorf("summary = %d %s", s, b)
	}
}

func TestStaffDownloadIsAnOpaqueAttachmentToo(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	req, _ := http.NewRequest("GET", "http://"+e.h.public+"/api/admin/patch/moderation/"+matchA+"/blob", nil)
	req.Header.Set("Authorization", "Bearer "+e.staff("live_ops"))
	s, h, b := e.send(t, req)
	if s != 200 || !bytes.Equal(b, replay) {
		t.Fatalf("staff blob = %d", s)
	}
	if h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Type") != "application/octet-stream" ||
		!strings.HasPrefix(h.Get("Content-Disposition"), "attachment") {
		t.Errorf("headers = %v", h)
	}
}

func TestStaffDeleteDropsTheBytes(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if s, _, _ := e.pub(t, "DELETE", "/api/admin/patch/moderation/"+matchA+"?note=abuse", e.staff("admin"), ""); s != 204 {
		t.Fatalf("delete = %d", s)
	}
	if len(e.repo.deleted) != 1 || e.repo.deleted[0] != matchA+" by staff-7" {
		t.Errorf("deleted = %v", e.repo.deleted)
	}
	if s, _, _ := e.pub(t, "DELETE", "/api/admin/patch/moderation/"+matchA, e.staff("admin"), ""); s != 404 {
		t.Errorf("second delete = %d", s)
	}
	if s := e.get2(t, "/patch/v1/recordings/"+matchA+"/blob", e.hostTok).StatusCode; s != 404 {
		t.Errorf("download after delete = %d", s)
	}
}

func TestEraseHookIsAuthsAlone(t *testing.T) {
	e := newPlayerEnv(t, nil)
	path := "/internal/patch/player/" + hostP + "/recordings"
	for name, c := range map[string]struct {
		tok  string
		want int
	}{
		"none":        {"", 401},
		"game server": {e.gameSrv, 403},
		"player":      {e.hostTok, 401},
		"staff admin": {e.staff("admin"), 401},
		"auth":        {e.authKey, 200},
	} {
		s, _, b := e.call(t, e.h.api, "DELETE", path, c.tok, "")
		if s != c.want {
			t.Errorf("%s = %d %s, want %d", name, s, b, c.want)
		}
	}
	if len(e.repo.erased) != 1 || e.repo.erased[0] != hostP {
		t.Errorf("erased = %v", e.repo.erased)
	}
	if s, _, _ := e.call(t, e.h.api, "DELETE", "/internal/patch/player/..%2Fx/recordings", e.authKey, ""); s == 200 {
		t.Error("a path-like player id was accepted")
	}
}

func TestInternalUploadRouteAppliesTheSameDownloadHeaders(t *testing.T) {
	e := newRecordingEnv(t, 1<<20)
	body := []byte("server replay")
	if s, resp := e.upload(t, "match-1", e.producer, fieldsFor("replay", body, "player-1"), body); s != 201 {
		t.Fatalf("upload = %d %s", s, resp)
	}
	resp := e.get(t, "/patch/v1/recordings/match-1/blob", e.player1)
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Errorf("headers = %v", resp.Header)
	}
}

// ---- review fixes -------------------------------------------------------------------------

// H1: a host re-uploading the same match with DIFFERENT bytes is refused before a byte of the body
// is read: nothing is staged or stored, and no quota is touched, so it cannot be used to fill the
// disk for free.
func TestReuploadWithDifferentBytesIsRefusedBeforeTheBody(t *testing.T) {
	e := newPlayerEnv(t, nil)
	if s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 201 {
		t.Fatalf("first = %d %s", s, b)
	}
	reservedBefore := e.repo.reserved
	files, _ := e.blobs.Walk()
	if len(files) != 1 {
		t.Fatalf("blobs after the first upload = %d", len(files))
	}

	other := bytes.Repeat([]byte("different"), 400)
	s, _, b := e.put(t, matchA, e.hostTok, goodFields(other), other)
	if s != 409 || errorCode(t, b) != "recording_conflict" {
		t.Fatalf("re-upload with other bytes = %d %s", s, b)
	}
	if e.repo.reserved != reservedBefore {
		t.Error("the refused re-upload reserved quota, so it read the body")
	}
	files, _ = e.blobs.Walk()
	if len(files) != 1 || files[0].SHA != digest(replay) {
		t.Errorf("blobs after the refused re-upload = %v, want only the original", files)
	}
}

// H1: when the index refuses an upload after the bytes were read (a race the pre-check cannot
// see), the staged bytes are discarded rather than orphaned, and only the upload count is given
// back: the bytes were spent.
func TestIndexRefusalAfterTheBodyLeavesNoBlobAndKeepsTheByteCharge(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.repo.putErr = recording.ErrConflict
	s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if s != 409 {
		t.Fatalf("status %d %s", s, b)
	}
	if files, _ := e.blobs.Walk(); len(files) != 0 {
		t.Errorf("orphan blobs: %v", files)
	}
	if entries, _ := os.ReadDir(filepath.Join(e.blobs.Root(), "tmp")); len(entries) != 0 {
		t.Errorf("temp files left: %d", len(entries))
	}
	if e.repo.released != 1 || e.repo.releasedBytes != 0 {
		t.Errorf("refund: count=%d bytes=%d, want one upload back and no bytes", e.repo.released, e.repo.releasedBytes)
	}
}

// H1: the disk cap sees files no row names.
func TestDiskCapCountsOrphanFiles(t *testing.T) {
	e := newPlayerEnv(t, func(c *api.PlayerUploadConfig) { c.DiskCap = 1000 })
	orphan := bytes.Repeat([]byte("o"), 980)
	if _, err := e.blobs.Put(t.Context(), bytes.NewReader(orphan), digest(orphan), int64(len(orphan)), 4096); err != nil {
		t.Fatal(err)
	}
	if _, err := e.blobs.Walk(); err != nil { // what the periodic orphan pass records
		t.Fatal(err)
	}
	s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if s != 503 || errorCode(t, b) != "storage_full" {
		t.Errorf("with 980 orphan bytes on disk and a 1000 cap: %d %s", s, b)
	}
}

// M1: a retry is a success only when it is identical in everything the uploader controls.
func TestRetryThatDiffersIsRefusedAndAnIdenticalOneIsFree(t *testing.T) {
	e := newPlayerEnv(t, nil)
	if s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 201 {
		t.Fatalf("first = %d %s", s, b)
	}
	reserved := e.repo.reserved
	for name, f := range map[string][][2]string{
		"more tags":     append(goodFields(replay), [2]string{"tags", "extra"}),
		"other tags":    append(without(goodFields(replay), "tags"), [2]string{"tags", "other"}),
		"fewer players": without(goodFields(replay), "players"),
		"other meta":    with(goodFields(replay), "meta", `{"map":"changed"}`),
		"other kind":    with(goodFields(replay), "kind", "replay.v2"),
	} {
		if name == "fewer players" {
			f = append(f, [2]string{"players", hostP}) // host only
		}
		s, _, b := e.put(t, matchA, e.hostTok, f, replay)
		if s != 409 || errorCode(t, b) != "recording_conflict" {
			t.Errorf("%s: %d %s, want 409 recording_conflict", name, s, b)
		}
	}
	if s, _, _ := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 200 {
		t.Errorf("identical retry = %d", s)
	}
	if e.repo.reserved != reserved {
		t.Error("a refused or identical retry took quota")
	}
	// Meta key order is not a difference.
	if s, _, _ := e.put(t, matchA, e.hostTok, with(goodFields(replay), "meta", `{"score":[3,1],"map":"arena"}`), replay); s != 200 {
		t.Errorf("meta in another order = %d, want 200", s)
	}
}

// M1: a retry on an approved row stays identical, and staff tags added by approval do not make
// the host's own retry a conflict.
func TestStaffTagsDoNotBreakTheHostsRetry(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	row := e.repo.rows[matchA]
	row.Tags = append(row.Tags, "featured")
	row.Visibility = "public"
	e.repo.rows[matchA] = row
	if s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 200 {
		t.Errorf("retry after approval = %d %s", s, b)
	}
}

// M2: staff delete leaves a tombstone, so the host cannot re-create the recording in the window.
func TestStaffDeletedRecordingCannotBeUploadedAgain(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if s, _, _ := e.pub(t, "DELETE", "/api/admin/patch/moderation/"+matchA, e.staff("admin"), ""); s != 204 {
		t.Fatal("delete")
	}
	s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	if s != 403 || errorCode(t, b) != "recording_removed" {
		t.Errorf("re-upload after staff delete = %d %s", s, b)
	}
	if len(e.repo.rows) != 0 {
		t.Error("the recording came back")
	}
}

// M4(b): a public listing does not hand out the participants' ids to strangers; the participants
// themselves still see them.
func TestPublicListingHidesParticipantIdsFromStrangers(t *testing.T) {
	e := newPlayerEnv(t, nil)
	e.put(t, matchA, e.hostTok, goodFields(replay), replay)
	row := e.repo.rows[matchA]
	row.Visibility = "public"
	row.Tags = append(row.Tags, "featured")
	e.repo.rows[matchA] = row

	read := func(tok string) recording.Recording {
		resp := e.get2(t, "/patch/v1/recordings?tag=featured", tok)
		var out struct {
			Recordings []recording.Recording `json:"recordings"`
		}
		b, _ := io.ReadAll(resp.Body)
		_ = json.Unmarshal(b, &out)
		if len(out.Recordings) != 1 {
			t.Fatalf("list = %s", b)
		}
		return out.Recordings[0]
	}
	stranger := read(e.randoTok)
	if len(stranger.Players) != 0 || stranger.Uploader != "" {
		t.Errorf("a stranger sees players=%v uploader=%q", stranger.Players, stranger.Uploader)
	}
	if mine := read(e.peerTok); len(mine.Players) != 2 || mine.Uploader != hostP {
		t.Errorf("a participant sees players=%v uploader=%q", mine.Players, mine.Uploader)
	}
}

// M5: only participants can report a game server's recording.
func TestOnlyParticipantsReportAServerRecording(t *testing.T) {
	e := newPlayerEnv(t, nil)
	id := "55555555-5555-4555-8555-555555555555"
	e.repo.rows[id] = recording.Recording{ID: id, Origin: "server", Players: []string{peerP}, Visibility: "participants"}
	path := "/patch/v1/recordings/" + id + "/report"
	if s, _, _ := e.pub(t, "POST", path, e.randoTok, `{"reason":"spam"}`); s != 404 {
		t.Errorf("a stranger's report of a server recording = %d, want 404", s)
	}
	if s, _, _ := e.pub(t, "POST", path, e.peerTok, `{"reason":"spam"}`); s != 201 {
		t.Errorf("a participant's report = %d", s)
	}
}

// M5: a client that trickles the form fields is cut off by the field timeout instead of holding
// an upload slot for the whole upload timeout.
func TestTricklingFieldsAreCutOff(t *testing.T) {
	e := newPlayerEnv(t, func(c *api.PlayerUploadConfig) { c.FieldTimeout = 300 * time.Millisecond })
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		_ = mw.WriteField("kind", "replay.v1")
		time.Sleep(1500 * time.Millisecond) // slower than the field timeout
		_ = mw.WriteField("sha256", digest(replay))
		_ = mw.Close()
		_ = pw.Close()
	}()
	req, _ := http.NewRequest(http.MethodPut, "http://"+e.h.public+"/patch/v1/recordings/"+matchA, pr)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+e.hostTok)
	start := time.Now()
	resp, err := e.h.client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusCreated {
			t.Fatal("a trickled upload was accepted")
		}
	}
	if time.Since(start) > 1400*time.Millisecond {
		t.Errorf("the slow client was served for %v; the field timeout did not cut it off", time.Since(start))
	}
}

// Low: with no end time the window runs from the allocation start plus the assumed match
// length, so it is not unbounded.
func TestUploadWindowWithoutAnEndTimeIsBounded(t *testing.T) {
	e := newPlayerEnv(t, func(c *api.PlayerUploadConfig) { c.MaxMatchDuration = time.Hour })
	e.host.info.EndedAt = nil
	e.host.info.Status = "active"

	e.host.info.CreatedAt = e.now.Add(-30 * time.Minute) // still plausibly running
	if s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 201 {
		t.Fatalf("a recent live match = %d %s", s, b)
	}

	e = newPlayerEnv(t, func(c *api.PlayerUploadConfig) { c.MaxMatchDuration = time.Hour })
	e.host.info.EndedAt = nil
	e.host.info.CreatedAt = e.now.Add(-48 * time.Hour) // "live" for two days: not a match
	if s, _, b := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 403 || errorCode(t, b) != "upload_window_closed" {
		t.Errorf("a match with no end 48h after it began = %d %s", s, b)
	}

	e = newPlayerEnv(t, nil)
	e.host.info.EndedAt = nil
	e.host.info.CreatedAt = time.Time{}
	if s, _, _ := e.put(t, matchA, e.hostTok, goodFields(replay), replay); s != 503 {
		t.Errorf("no times at all = %d, want 503", s)
	}
}
