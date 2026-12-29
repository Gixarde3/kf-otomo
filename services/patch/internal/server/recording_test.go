package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/patch/internal/auth"
	"github.com/otomo-live/otomo/services/patch/internal/curated"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/servicekey"
)

// The recording surface, end to end through the real listeners: a producer uploads with its
// service key, a player lists and downloads with a player token, and the role matrix is
// checked in both directions.
//
// The index is an in-memory fake, so these tests need no database and run everywhere. The
// SQL itself is covered by internal/recording's repository tests, which do need one; the
// split is deliberate, because the HTTP contract is the part that must never regress
// silently and a database should not be a prerequisite for checking it.

// testPlayerIssuer and testPlayerAudience mirror what Auth issues for players
// (06-auth-identity-contract.md §3, compose's PATCH_PLAYER_* values).
const (
	testPlayerIssuer   = "https://auth.otomo.internal"
	testPlayerAudience = "otomo:player"
	testPlayerKid      = "test-player-key"
)

// digest is the lowercase hex SHA-256 a recording is addressed by.
func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// fakeRepo is an in-memory recording index with the same contract as recording.Repo: create
// once, refuse a second upload of the same id with different content, union players and tags.
//
// Its timestamps are synthetic and monotonic — one second per insert — so a test can assert
// an order without sleeping. freeze pins them instead, which is how the tie-break path is
// exercised.
type fakeRepo struct {
	mu    sync.Mutex
	rows  map[string]recording.Recording
	last  time.Time
	fixed time.Time
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{
		rows: make(map[string]recording.Recording),
		last: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

// freeze makes every recording stored from now on carry the same created_at, so two rows
// differ only by id.
func (f *fakeRepo) freeze(at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fixed = at
}

func (f *fakeRepo) Put(_ context.Context, rec recording.Recording) (recording.Recording, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if existing, ok := f.rows[rec.ID]; ok {
		if existing.SHA256 != rec.SHA256 || existing.Kind != rec.Kind || string(existing.Meta) != string(rec.Meta) {
			return recording.Recording{}, false, fmt.Errorf("%w: %s", recording.ErrConflict, rec.ID)
		}
		existing.Players = unionPlayers(existing.Players, rec.Players)
		existing.Tags = unionPlayers(existing.Tags, rec.Tags)
		f.rows[rec.ID] = existing
		return existing, false, nil
	}

	if !f.fixed.IsZero() {
		rec.CreatedAt = f.fixed
	} else {
		f.last = f.last.Add(time.Second)
		rec.CreatedAt = f.last
	}
	rec.Players = unionPlayers(nil, rec.Players)
	rec.Tags = unionPlayers(nil, rec.Tags)
	f.rows[rec.ID] = rec
	return rec, true, nil
}

func (f *fakeRepo) Get(_ context.Context, id string) (recording.Recording, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, ok := f.rows[id]
	if !ok {
		return recording.Recording{}, recording.ErrNotFound
	}
	return rec, nil
}

func (f *fakeRepo) GetForPlayer(_ context.Context, id, player string) (recording.Recording, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, ok := f.rows[id]
	if !ok || !contains(rec.Players, player) {
		return recording.Recording{}, recording.ErrNotFound
	}
	return rec, nil
}

func (f *fakeRepo) ListForPlayer(_ context.Context, player string, limit int) ([]recording.Recording, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]recording.Recording, 0, len(f.rows))
	for _, rec := range f.rows {
		if contains(rec.Players, player) {
			out = append(out, rec)
		}
	}
	sortRecordings(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ListByTag returns the newest limit rows carrying tag, in the same order as the player
// list: created_at descending, id ascending.
func (f *fakeRepo) ListByTag(_ context.Context, tag string, limit int) ([]recording.Recording, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]recording.Recording, 0, len(f.rows))
	for _, rec := range f.rows {
		if contains(rec.Tags, tag) {
			out = append(out, rec)
		}
	}
	sortRecordings(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ByIDs returns the rows with those ids, unordered, omitting the ones that are gone.
func (f *fakeRepo) ByIDs(_ context.Context, ids []string) ([]recording.Recording, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]recording.Recording, 0, len(ids))
	for _, id := range ids {
		if rec, ok := f.rows[id]; ok {
			out = append(out, rec)
		}
	}
	return out, nil
}

// sortRecordings applies the order both list queries promise: newest first, then id.
func sortRecordings(out []recording.Recording) {
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
}

func (f *fakeRepo) Delete(_ context.Context, id string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, ok := f.rows[id]
	if !ok {
		return "", false, nil
	}
	delete(f.rows, id)
	return rec.SHA256, true, nil
}

func (f *fakeRepo) SHAReferenced(_ context.Context, sha string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for _, rec := range f.rows {
		if rec.SHA256 == sha {
			return true, nil
		}
	}
	return false, nil
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func unionPlayers(a, b []string) []string {
	out := append([]string(nil), a...)
	for _, v := range b {
		if !contains(out, v) {
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// recordingEnv is a running server wired for recordings, plus the credentials every test
// needs: the producer and Session service keys, and two players' tokens.
type recordingEnv struct {
	h        *harness
	repo     *fakeRepo
	curated  *curated.Holder
	producer string
	session  string
	player1  string
	player2  string
}

func newRecordingEnv(t *testing.T, maxBytes int64) *recordingEnv {
	t.Helper()

	repo := newFakeRepo()
	blobs, err := recording.NewBlobs(t.TempDir())
	if err != nil {
		t.Fatalf("recording.NewBlobs: %v", err)
	}
	lists := curated.NewHolder()

	producer := writeServiceKey(t, "patch_gameserver")
	session := writeServiceKey(t, "patch_session")
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleGameServer: producer.path,
		servicekey.RoleSession:    session.path,
	})
	if err != nil {
		t.Fatalf("servicekey.LoadKeys: %v", err)
	}

	verifier, mint := newPlayerTokens(t)

	h := newHarnessWithDeps(t, Deps{
		ServiceKeys:       keys,
		PlayerVerifier:    verifier,
		Recordings:        repo,
		RecordingBlobs:    blobs,
		RecordingMaxBytes: maxBytes,
		Curated:           lists,
	})

	return &recordingEnv{
		h:        h,
		repo:     repo,
		curated:  lists,
		producer: producer.key,
		session:  session.key,
		player1:  mint("player-1"),
		player2:  mint("player-2"),
	}
}

// serviceKey is one generated key: the value a caller presents and the file it lives in.
type serviceKey struct {
	key  string
	path string
}

// writeServiceKey generates a 32-byte base64url key file, the same shape
// deploy/scripts/generate-secrets.sh writes, so LoadKeys sees what it sees in a deployment.
func writeServiceKey(t *testing.T, name string) serviceKey {
	t.Helper()

	// Derived from the name so two keys in one test are distinct without a random source,
	// which would make a failure unreproducible.
	sum := sha256.Sum256([]byte(name))
	key := base64.RawURLEncoding.EncodeToString(sum[:])
	path := filepath.Join(t.TempDir(), name+".key")
	if err := os.WriteFile(path, []byte(key), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return serviceKey{key: key, path: path}
}

// newPlayerTokens builds a player-domain verifier over a JWKS file, exactly as serve does,
// and returns it plus a minter for tokens with the given subject.
func newPlayerTokens(t *testing.T) (*auth.Verifier, func(sub string) string) {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	doc, err := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "kid": testPlayerKid,
		"x": base64.RawURLEncoding.EncodeToString(pub), "alg": "EdDSA", "use": "sig",
	}}})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}
	path := filepath.Join(t.TempDir(), "player_jwks.json")
	if err := os.WriteFile(path, doc, 0o600); err != nil {
		t.Fatalf("write jwks: %v", err)
	}

	v := auth.NewFileVerifier(path, testPlayerIssuer, testPlayerAudience, time.Minute, 0,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	v.Start(t.Context())
	if !v.Ready(t.Context()) {
		t.Fatal("the player verifier did not load its key set")
	}

	mint := func(sub string) string {
		now := time.Now()
		tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
			"iss": testPlayerIssuer,
			"aud": testPlayerAudience,
			"sub": sub,
			"iat": now.Unix(),
			"exp": now.Add(time.Hour).Unix(),
		})
		tok.Header["kid"] = testPlayerKid
		signed, err := tok.SignedString(priv)
		if err != nil {
			t.Fatalf("sign token for %s: %v", sub, err)
		}
		return signed
	}
	return v, mint
}

// uploadRequest puts one recording through the internal listener. fields are the metadata
// parts; the bytes go last, in the "file" part, which is the order the handler requires.
func (e *recordingEnv) upload(t *testing.T, id, key string, fields [][2]string, body []byte) (int, []byte) {
	t.Helper()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			t.Fatalf("write field %s: %v", f[0], err)
		}
	}
	fw, err := mw.CreateFormFile("file", "recording.bin")
	if err != nil {
		t.Fatalf("create file part: %v", err)
	}
	if _, err := fw.Write(body); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	req, err := http.NewRequest(http.MethodPut, "http://"+e.h.api+"/internal/patch/recording/"+id, &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	return e.do(t, req)
}

// fieldsFor builds the metadata parts a well-formed upload carries.
func fieldsFor(kind string, body []byte, players ...string) [][2]string {
	out := [][2]string{
		{"kind", kind},
		{"sha256", digest(body)},
		{"size", strconv.Itoa(len(body))},
		{"meta", `{"map":"arena","score":[3,1]}`},
	}
	for _, p := range players {
		out = append(out, [2]string{"players", p})
	}
	return out
}

// do sends req and returns its status and body.
func (e *recordingEnv) do(t *testing.T, req *http.Request) (int, []byte) {
	t.Helper()

	resp, err := e.h.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, body
}

// get issues a player-facing request with the given token.
func (e *recordingEnv) get(t *testing.T, path, token string) *http.Response {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, "http://"+e.h.public+path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.h.client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// deleteRecording issues a DELETE on the internal listener.
func (e *recordingEnv) deleteRecording(t *testing.T, id, key string) int {
	t.Helper()

	req, err := http.NewRequest(http.MethodDelete, "http://"+e.h.api+"/internal/patch/recording/"+id, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	status, _ := e.do(t, req)
	return status
}

// errorCode reads the COM-5 code out of an error body.
func errorCode(t *testing.T, body []byte) string {
	t.Helper()

	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode error body %q: %v", body, err)
	}
	return env.Error.Code
}

// uploadBody decodes a successful upload response.
type uploadBody struct {
	Recording recording.Recording `json:"recording"`
}

// TestRecordingUploadThenDownloadRoundTrips is the acceptance criterion: the bytes and the
// digest a producer uploaded come back to a player who was in the match, byte for byte.
func TestRecordingUploadThenDownloadRoundTrips(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	body := []byte("replay payload\x00\x01 with binary bytes")

	status, resp := env.upload(t, "match-1", env.producer, fieldsFor("replay", body, "player-1", "player-2"), body)
	if status != http.StatusCreated {
		t.Fatalf("upload status = %d (%s), want 201", status, resp)
	}
	var stored uploadBody
	if err := json.Unmarshal(resp, &stored); err != nil {
		t.Fatalf("decode upload response %q: %v", resp, err)
	}
	if stored.Recording.SHA256 != digest(body) {
		t.Errorf("stored sha256 = %q, want %q", stored.Recording.SHA256, digest(body))
	}
	if stored.Recording.Size != int64(len(body)) {
		t.Errorf("stored size = %d, want %d", stored.Recording.Size, len(body))
	}

	resp2 := env.get(t, "/patch/v1/recordings/match-1/blob", env.player1)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("download status = %d, want 200", resp2.StatusCode)
	}
	got, err := io.ReadAll(resp2.Body)
	if err != nil {
		t.Fatalf("read download: %v", err)
	}
	if !bytes.Equal(got, body) {
		t.Errorf("downloaded %q, want %q", got, body)
	}
	// The digest travels as both the strong ETag and a header of its own, so a client can
	// verify what it downloaded without a second request.
	if want := `"` + digest(body) + `"`; resp2.Header.Get("ETag") != want {
		t.Errorf("ETag = %q, want %q", resp2.Header.Get("ETag"), want)
	}
	if got := resp2.Header.Get("X-Otomo-Recording-Sha256"); got != digest(body) {
		t.Errorf("X-Otomo-Recording-Sha256 = %q, want %q", got, digest(body))
	}
	if got := resp2.Header.Get("X-Otomo-Recording-Kind"); got != "replay" {
		t.Errorf("X-Otomo-Recording-Kind = %q, want replay", got)
	}
	if cc := resp2.Header.Get("Cache-Control"); strings.Contains(cc, "public") || !strings.Contains(cc, "private") {
		t.Errorf("Cache-Control = %q, want a private cache directive", cc)
	}

	list := env.get(t, "/patch/v1/recordings", env.player1)
	if list.StatusCode != http.StatusOK {
		t.Fatalf("list status = %d, want 200", list.StatusCode)
	}
	var listed struct {
		Recordings []recording.Recording `json:"recordings"`
	}
	if err := json.NewDecoder(list.Body).Decode(&listed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listed.Recordings) != 1 || listed.Recordings[0].ID != "match-1" {
		t.Errorf("list = %+v, want match-1", listed.Recordings)
	}
	if string(listed.Recordings[0].Meta) != `{"map":"arena","score":[3,1]}` {
		t.Errorf("meta = %s, want the stored object", listed.Recordings[0].Meta)
	}
}

// TestRecordingUploadIsIdempotent: the same bytes and metadata are accepted once. The retry
// answers 200 with the recording as stored rather than 201 with a second copy.
func TestRecordingUploadIsIdempotent(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	body := []byte("one replay")

	if status, resp := env.upload(t, "match-2", env.producer, fieldsFor("replay", body, "player-1"), body); status != http.StatusCreated {
		t.Fatalf("first upload = %d (%s), want 201", status, resp)
	}
	status, resp := env.upload(t, "match-2", env.producer, fieldsFor("replay", body, "player-1"), body)
	if status != http.StatusOK {
		t.Fatalf("second upload = %d (%s), want 200", status, resp)
	}
	listed := env.get(t, "/patch/v1/recordings", env.player1)
	var out struct {
		Recordings []recording.Recording `json:"recordings"`
	}
	if err := json.NewDecoder(listed.Body).Decode(&out); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(out.Recordings) != 1 {
		t.Errorf("list has %d recordings after a retry, want 1", len(out.Recordings))
	}
}

// TestRecordingUploadRefusesDifferentBytesForAnId is the second acceptance criterion: a
// different digest for an existing id is refused, not overwritten.
func TestRecordingUploadRefusesDifferentBytesForAnId(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	original := []byte("the original replay")
	replacement := []byte("a different replay")

	if status, resp := env.upload(t, "match-3", env.producer, fieldsFor("replay", original, "player-1"), original); status != http.StatusCreated {
		t.Fatalf("first upload = %d (%s), want 201", status, resp)
	}
	status, resp := env.upload(t, "match-3", env.producer, fieldsFor("replay", replacement, "player-1"), replacement)
	if status != http.StatusConflict {
		t.Fatalf("second upload = %d (%s), want 409", status, resp)
	}
	if code := errorCode(t, resp); code != "recording_conflict" {
		t.Errorf("code = %q, want recording_conflict", code)
	}

	// The stored bytes are still the first upload's: nothing was overwritten.
	download := env.get(t, "/patch/v1/recordings/match-3/blob", env.player1)
	got, err := io.ReadAll(download.Body)
	if err != nil {
		t.Fatalf("read download: %v", err)
	}
	if !bytes.Equal(got, original) {
		t.Errorf("stored bytes = %q, want the original %q", got, original)
	}
}

// TestRecordingUploadRefusesADigestMismatch: the digest is verified as the body streams, so a
// producer that declares the wrong one is refused and nothing is stored.
func TestRecordingUploadRefusesADigestMismatch(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	body := []byte("the real bytes")
	fields := fieldsFor("replay", body, "player-1")
	fields[1][1] = digest([]byte("some other bytes")) // sha256

	status, resp := env.upload(t, "match-4", env.producer, fields, body)
	if status != http.StatusBadRequest {
		t.Fatalf("upload = %d (%s), want 400", status, resp)
	}
	if code := errorCode(t, resp); code != "digest_mismatch" {
		t.Errorf("code = %q, want digest_mismatch", code)
	}
	if _, err := env.repo.GetForPlayer(t.Context(), "match-4", "player-1"); err == nil {
		t.Error("a recording was indexed despite the digest mismatch")
	}
}

// TestRecordingUploadRefusesOverTheCap: an oversized recording is refused with a stable code
// rather than stored, truncated or split.
func TestRecordingUploadRefusesOverTheCap(t *testing.T) {
	env := newRecordingEnv(t, 64)
	body := bytes.Repeat([]byte("x"), 128)

	status, resp := env.upload(t, "match-5", env.producer, fieldsFor("replay", body, "player-1"), body)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("upload = %d (%s), want 413", status, resp)
	}
	if code := errorCode(t, resp); code != "recording_too_large" {
		t.Errorf("code = %q, want recording_too_large", code)
	}
}

// TestRecordingUnknownIDIs404: an id nobody uploaded answers the COM-5 404, not an empty body
// and not a 500.
func TestRecordingUnknownIDIs404(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)

	for _, path := range []string{
		"/patch/v1/recordings/never-uploaded/blob",
		// An id that is not even in the accepted alphabet is 404 too: it cannot name a
		// recording, and a client learns nothing about the grammar by probing.
		"/patch/v1/recordings/Bad%20Id/blob",
	} {
		resp := env.get(t, path, env.player1)
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, resp.StatusCode)
			continue
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if code := errorCode(t, body); code != "not_found" {
			t.Errorf("GET %s code = %q, want not_found", path, code)
		}
	}
}

// TestRecordingListIsScopedToThePlayer is the "without leaking other players' recordings"
// criterion: two players, two matches, and each list contains only their own.
func TestRecordingListIsScopedToThePlayer(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	onlyOne := []byte("only player-1 was here")
	both := []byte("both players were here")
	onlyTwo := []byte("only player-2 was here")

	for _, up := range []struct {
		id      string
		body    []byte
		players []string
	}{
		{"match-a", onlyOne, []string{"player-1"}},
		{"match-b", both, []string{"player-1", "player-2"}},
		{"match-c", onlyTwo, []string{"player-2"}},
	} {
		if status, resp := env.upload(t, up.id, env.producer, fieldsFor("replay", up.body, up.players...), up.body); status != http.StatusCreated {
			t.Fatalf("upload %s = %d (%s), want 201", up.id, status, resp)
		}
	}

	ids := func(token string) []string {
		resp := env.get(t, "/patch/v1/recordings", token)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list status = %d, want 200", resp.StatusCode)
		}
		var out struct {
			Recordings []recording.Recording `json:"recordings"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode list: %v", err)
		}
		got := make([]string, 0, len(out.Recordings))
		for _, rec := range out.Recordings {
			got = append(got, rec.ID)
		}
		sort.Strings(got)
		return got
	}

	if got := ids(env.player1); strings.Join(got, ",") != "match-a,match-b" {
		t.Errorf("player-1 list = %v, want match-a and match-b", got)
	}
	if got := ids(env.player2); strings.Join(got, ",") != "match-b,match-c" {
		t.Errorf("player-2 list = %v, want match-b and match-c", got)
	}

	// The same rule on the download route: a player who was not in a recording cannot tell
	// it from one that does not exist.
	resp := env.get(t, "/patch/v1/recordings/match-a/blob", env.player2)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("player-2 downloading match-a = %d, want 404", resp.StatusCode)
	}
}

// TestRecordingRoleMatrix is the role decision, checked in both directions: the producer role
// cannot read a player's list, and a player token cannot upload or delete.
func TestRecordingRoleMatrix(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	body := []byte("a replay")

	cases := []struct {
		name   string
		token  string
		status int
		code   string
	}{
		{"producer_key", env.producer, http.StatusCreated, ""},
		{"no_key", "", http.StatusUnauthorized, "unauthorized"},
		{"session_key", env.session, http.StatusForbidden, "forbidden"},
		{"player_token", env.player1, http.StatusUnauthorized, "unauthorized"},
	}
	for i, tc := range cases {
		id := "matrix-" + strconv.Itoa(i)
		status, resp := env.upload(t, id, tc.token, fieldsFor("replay", body, "player-1"), body)
		if status != tc.status {
			t.Errorf("%s: upload = %d (%s), want %d", tc.name, status, resp, tc.status)
			continue
		}
		if tc.code != "" && errorCode(t, resp) != tc.code {
			t.Errorf("%s: code = %q, want %q", tc.name, errorCode(t, resp), tc.code)
		}
	}

	// The producer's service key is not a player token, so it cannot read a player's list.
	if resp := env.get(t, "/patch/v1/recordings", env.producer); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("list with the producer key = %d, want 401", resp.StatusCode)
	}
	if resp := env.get(t, "/patch/v1/recordings/matrix-0/blob", env.producer); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("download with the producer key = %d, want 401", resp.StatusCode)
	}
	// And a player token cannot delete: the delete route is behind the producer's key.
	if status := env.deleteRecording(t, "matrix-0", env.player1); status != http.StatusUnauthorized {
		t.Errorf("delete with a player token = %d, want 401", status)
	}
	if status := env.deleteRecording(t, "matrix-0", env.session); status != http.StatusForbidden {
		t.Errorf("delete with Session's key = %d, want 403", status)
	}
	// The recording is still there after the refused deletes.
	if resp := env.get(t, "/patch/v1/recordings/matrix-0/blob", env.player1); resp.StatusCode != http.StatusOK {
		t.Errorf("download after refused deletes = %d, want 200", resp.StatusCode)
	}
}

// TestRecordingDeleteIsIdempotent: deleting is the producer's retry path, so the second delete
// of the same id succeeds too, and the recording is gone from the list and the download route.
func TestRecordingDeleteIsIdempotent(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	body := []byte("delete me")

	if status, resp := env.upload(t, "match-d", env.producer, fieldsFor("replay", body, "player-1"), body); status != http.StatusCreated {
		t.Fatalf("upload = %d (%s), want 201", status, resp)
	}

	for i := 0; i < 2; i++ {
		if status := env.deleteRecording(t, "match-d", env.producer); status != http.StatusNoContent {
			t.Fatalf("delete #%d = %d, want 204", i+1, status)
		}
	}

	if resp := env.get(t, "/patch/v1/recordings/match-d/blob", env.player1); resp.StatusCode != http.StatusNotFound {
		t.Errorf("download after delete = %d, want 404", resp.StatusCode)
	}

	list := env.get(t, "/patch/v1/recordings", env.player1)
	var out struct {
		Recordings []recording.Recording `json:"recordings"`
	}
	if err := json.NewDecoder(list.Body).Decode(&out); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(out.Recordings) != 0 {
		t.Errorf("list after delete = %+v, want empty", out.Recordings)
	}
}

// TestRecordingUploadRefusesADuplicateField: a field that may appear once is refused the
// second time rather than silently taking the last value, so what the producer sent is what
// the index stores.
func TestRecordingUploadRefusesADuplicateField(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	body := []byte("duplicated metadata")
	fields := append(fieldsFor("replay", body, "player-1"), [2]string{"kind", "demo"})

	status, resp := env.upload(t, "match-dup", env.producer, fields, body)
	if status != http.StatusBadRequest {
		t.Fatalf("upload = %d (%s), want 400", status, resp)
	}
	if code := errorCode(t, resp); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

// TestRecordingUploadRejectsAFilePartBeforeItsMetadata: the digest and the size are checked
// while the bytes stream, so the metadata has to be known first. A client that sends the file
// first gets a validation error rather than a recording stored under an unverified name.
func TestRecordingUploadRejectsAFilePartBeforeItsMetadata(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	body := []byte("out of order")

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "recording.bin")
	if err != nil {
		t.Fatalf("create file part: %v", err)
	}
	if _, err := fw.Write(body); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if err := mw.WriteField("kind", "replay"); err != nil {
		t.Fatalf("write kind: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	req, err := http.NewRequest(http.MethodPut, "http://"+env.h.api+"/internal/patch/recording/match-o", &buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+env.producer)

	status, resp := env.do(t, req)
	if status != http.StatusBadRequest {
		t.Fatalf("upload = %d (%s), want 400", status, resp)
	}
	if code := errorCode(t, resp); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

// tagged is fieldsFor plus one "tags" part per tag. The tags go before the file part, as
// every metadata field must.
func tagged(kind string, body []byte, players []string, tags ...string) [][2]string {
	out := fieldsFor(kind, body, players...)
	for _, tag := range tags {
		out = append(out, [2]string{"tags", tag})
	}
	return out
}

// listed issues a list request (a query string, including its "?") and decodes the answer.
// The raw body comes back too, because "an empty list" is a claim about [] versus null and
// about the status code.
func (e *recordingEnv) listed(t *testing.T, query, token string) (int, []recording.Recording, []byte) {
	t.Helper()

	resp := e.get(t, "/patch/v1/recordings"+query, token)
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read list body: %v", err)
	}
	var out struct {
		Recordings []recording.Recording `json:"recordings"`
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode list %q: %v", body, err)
		}
	}
	return resp.StatusCode, out.Recordings, body
}

// recordingIDs is the id of each row, in order, for an exact-order assertion.
func recordingIDs(list []recording.Recording) []string {
	out := make([]string, 0, len(list))
	for _, rec := range list {
		out = append(out, rec.ID)
	}
	return out
}

// uploadTagged uploads one recording with the given tags and fails the test if it was not
// created.
func (e *recordingEnv) uploadTagged(t *testing.T, id string, tags ...string) {
	t.Helper()

	body := []byte("replay for " + id)
	if status, resp := e.upload(t, id, e.producer, tagged("replay", body, []string{"player-1"}, tags...), body); status != http.StatusCreated {
		t.Fatalf("upload %s = %d (%s), want 201", id, status, resp)
	}
}

// TestRecordingUploadStoresTags: a recording stored with two tags is returned by each of
// them, with the tags on the row, and by neither of two tags it does not carry.
func TestRecordingUploadStoresTags(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	body := []byte("a tagged replay")

	status, resp := env.upload(t, "match-tag-1", env.producer,
		tagged("replay", body, []string{"player-1"}, "season:3", "mode-b"), body)
	if status != http.StatusCreated {
		t.Fatalf("upload = %d (%s), want 201", status, resp)
	}
	var stored uploadBody
	if err := json.Unmarshal(resp, &stored); err != nil {
		t.Fatalf("decode upload response %q: %v", resp, err)
	}
	if want := []string{"mode-b", "season:3"}; !reflect.DeepEqual(stored.Recording.Tags, want) {
		t.Errorf("stored tags = %v, want %v", stored.Recording.Tags, want)
	}

	for _, tag := range []string{"season:3", "mode-b"} {
		status, list, raw := env.listed(t, "?tag="+url.QueryEscape(tag), env.player1)
		if status != http.StatusOK {
			t.Fatalf("?tag=%s = %d (%s), want 200", tag, status, raw)
		}
		if got := recordingIDs(list); !reflect.DeepEqual(got, []string{"match-tag-1"}) {
			t.Errorf("?tag=%s returned %v, want [match-tag-1]", tag, got)
		}
		if want := []string{"mode-b", "season:3"}; !reflect.DeepEqual(list[0].Tags, want) {
			t.Errorf("?tag=%s tags = %v, want %v", tag, list[0].Tags, want)
		}
	}

	for _, tag := range []string{"unrelated", "season:4"} {
		status, list, raw := env.listed(t, "?tag="+url.QueryEscape(tag), env.player1)
		if status != http.StatusOK {
			t.Errorf("?tag=%s = %d, want 200", tag, status)
		}
		if len(list) != 0 {
			t.Errorf("?tag=%s returned %v, want nothing", tag, recordingIDs(list))
		}
		if want := `"recordings":[]`; !strings.Contains(string(raw), want) {
			t.Errorf("?tag=%s body = %s, want %s", tag, raw, want)
		}
	}
}

// TestRecordingListByTagIsNewestFirstAndHonoursLimit: a tag's tab is the newest N of that
// tag, in the same order the player list promises.
func TestRecordingListByTagIsNewestFirstAndHonoursLimit(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	for _, id := range []string{"match-tag-2a", "match-tag-2b", "match-tag-2c"} {
		env.uploadTagged(t, id, "beta")
	}
	// A row under another tag must not leak into beta's page.
	env.uploadTagged(t, "match-tag-2d", "gamma")

	status, all, raw := env.listed(t, "?tag=beta", env.player1)
	if status != http.StatusOK {
		t.Fatalf("list = %d (%s), want 200", status, raw)
	}
	want := []string{"match-tag-2c", "match-tag-2b", "match-tag-2a"}
	if got := recordingIDs(all); !reflect.DeepEqual(got, want) {
		t.Errorf("?tag=beta = %v, want %v", got, want)
	}

	status, page, raw := env.listed(t, "?tag=beta&limit=2", env.player1)
	if status != http.StatusOK {
		t.Fatalf("list with limit = %d (%s), want 200", status, raw)
	}
	if got := recordingIDs(page); !reflect.DeepEqual(got, want[:2]) {
		t.Errorf("?tag=beta&limit=2 = %v, want %v", got, want[:2])
	}

	if status, _, raw := env.listed(t, "?tag=beta&limit=0", env.player1); status != http.StatusBadRequest {
		t.Errorf("?limit=0 = %d (%s), want 400", status, raw)
	}
}

// TestRecordingListByTagTieBreaksOnID: two recordings made in the same second are ordered by
// id, so paging a tag's tab is stable rather than dependent on insertion order.
func TestRecordingListByTagTieBreaksOnID(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	env.repo.freeze(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	for _, id := range []string{"match-tag-3b", "match-tag-3a", "match-tag-3c"} {
		env.uploadTagged(t, id, "same-second")
	}

	status, list, raw := env.listed(t, "?tag=same-second", env.player1)
	if status != http.StatusOK {
		t.Fatalf("list = %d (%s), want 200", status, raw)
	}
	want := []string{"match-tag-3a", "match-tag-3b", "match-tag-3c"}
	if got := recordingIDs(list); !reflect.DeepEqual(got, want) {
		t.Errorf("tie-broken order = %v, want %v", got, want)
	}
}

// TestRecordingListByTagNobodyUsedIsEmpty: a well-formed tag nobody used is an empty page,
// not a 404 — tags are an open vocabulary and absence is an ordinary answer.
func TestRecordingListByTagNobodyUsedIsEmpty(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	env.uploadTagged(t, "match-tag-4", "delta")

	status, list, raw := env.listed(t, "?tag=nobody-used-this", env.player1)
	if status != http.StatusOK {
		t.Fatalf("list = %d (%s), want 200", status, raw)
	}
	if len(list) != 0 {
		t.Errorf("returned %v, want nothing", recordingIDs(list))
	}
	if !strings.Contains(string(raw), `"recordings":[]`) {
		t.Errorf("body = %s, want an empty array", raw)
	}

	// A malformed tag is a different answer: the request itself is wrong.
	if status, _, raw := env.listed(t, "?tag=not%20a%20tag", env.player1); status != http.StatusBadRequest {
		t.Errorf("?tag=not a tag = %d (%s), want 400", status, raw)
	}
}

// TestRecordingListCuratedFollowsPublishedOrder: a list is served in the order it was
// published, which is not the newest-first order the other reads use.
func TestRecordingListCuratedFollowsPublishedOrder(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	for _, id := range []string{"match-cur-1", "match-cur-2", "match-cur-3"} {
		env.uploadTagged(t, id, "featured-candidate")
	}
	env.curated.Publish(curated.Document{"featured": {"match-cur-2", "match-cur-3", "match-cur-1"}})

	status, list, raw := env.listed(t, "?list=featured", env.player1)
	if status != http.StatusOK {
		t.Fatalf("?list=featured = %d (%s), want 200", status, raw)
	}
	want := []string{"match-cur-2", "match-cur-3", "match-cur-1"}
	if got := recordingIDs(list); !reflect.DeepEqual(got, want) {
		t.Errorf("curated order = %v, want the published %v", got, want)
	}

	// An explicit limit truncates the published order; the rows stay in it.
	status, page, raw := env.listed(t, "?list=featured&limit=2", env.player1)
	if status != http.StatusOK {
		t.Fatalf("?list=featured&limit=2 = %d (%s), want 200", status, raw)
	}
	if got := recordingIDs(page); !reflect.DeepEqual(got, want[:2]) {
		t.Errorf("?list=featured&limit=2 = %v, want %v", got, want[:2])
	}
}

// TestRecordingListCuratedOmitsDeletedRecordings: an entry whose recording is gone is
// omitted, not returned as an empty row and not an error for the whole list.
func TestRecordingListCuratedOmitsDeletedRecordings(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	for _, id := range []string{"match-cur-4", "match-cur-5", "match-cur-6"} {
		env.uploadTagged(t, id, "curated")
	}
	env.curated.Publish(curated.Document{"retired": {"match-cur-4", "match-cur-5", "match-cur-6"}})

	if status := env.deleteRecording(t, "match-cur-5", env.producer); status != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204", status)
	}

	status, list, raw := env.listed(t, "?list=retired", env.player1)
	if status != http.StatusOK {
		t.Fatalf("?list=retired = %d (%s), want 200", status, raw)
	}
	want := []string{"match-cur-4", "match-cur-6"}
	if got := recordingIDs(list); !reflect.DeepEqual(got, want) {
		t.Errorf("after a delete the list = %v, want %v", got, want)
	}
	for _, rec := range list {
		if rec.ID == "" {
			t.Error("the list carries an empty row where the deleted recording was")
		}
	}

	// Deleting every entry leaves an empty list rather than an error.
	for _, id := range []string{"match-cur-4", "match-cur-6"} {
		if status := env.deleteRecording(t, id, env.producer); status != http.StatusNoContent {
			t.Fatalf("delete %s = %d, want 204", id, status)
		}
	}
	status, list, raw = env.listed(t, "?list=retired", env.player1)
	if status != http.StatusOK || len(list) != 0 {
		t.Errorf("an emptied list = %d %v (%s), want 200 and nothing", status, recordingIDs(list), raw)
	}
}

// TestRecordingListCuratedUnknownListIs404: a list the operator never published is a 404,
// unlike a tag nobody used, because a published order is a closed set of names.
func TestRecordingListCuratedUnknownListIs404(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	env.curated.Publish(curated.Document{"featured": {"match-cur-7"}})

	for _, name := range []string{"staff-picks", "Featured", "not a name"} {
		status, _, raw := env.listed(t, "?list="+url.QueryEscape(name), env.player1)
		if status != http.StatusNotFound {
			t.Errorf("?list=%s = %d (%s), want 404", name, status, raw)
		}
	}
}

// TestRecordingListRefusesTagAndListTogether: the two selectors are mutually exclusive, and
// a request naming both is refused rather than silently resolved.
func TestRecordingListRefusesTagAndListTogether(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	status, _, raw := env.listed(t, "?tag=featured&list=featured", env.player1)
	if status != http.StatusBadRequest {
		t.Fatalf("?tag=&list= = %d (%s), want 400", status, raw)
	}
	if code := errorCode(t, raw); code != "validation_failed" {
		t.Errorf("code = %q, want validation_failed", code)
	}
}

// TestRecordingUploadRefusesAMalformedTag: a tag outside the budget — too long, not in the
// alphabet, or one of too many — is refused with the validation code, and nothing is stored.
func TestRecordingUploadRefusesAMalformedTag(t *testing.T) {
	env := newRecordingEnv(t, 1<<20)
	body := []byte("a replay with a bad tag")

	if !recording.ValidateTag("season:3") || recording.ValidateTag("bad tag") {
		t.Fatal("the tag validator disagrees with the alphabet the tests assume")
	}

	tooMany := make([]string, 0, recording.MaxTags+1)
	for i := 0; i <= recording.MaxTags; i++ {
		tooMany = append(tooMany, fmt.Sprintf("tag-%d", i))
	}

	cases := map[string][]string{
		"too long":    {strings.Repeat("a", 65)},
		"a space":     {"bad tag"},
		"punctuation": {"drop;table"},
		"leading -":   {"-leading"},
		"too many":    tooMany,
	}
	for name, tags := range cases {
		fields := fieldsFor("replay", body, "player-1")
		for _, tag := range tags {
			fields = append(fields, [2]string{"tags", tag})
		}
		status, resp := env.upload(t, "match-badtag", env.producer, fields, body)
		if status != http.StatusBadRequest {
			t.Errorf("%s: upload = %d (%s), want 400", name, status, resp)
			continue
		}
		if code := errorCode(t, resp); code != "validation_failed" {
			t.Errorf("%s: code = %q, want validation_failed", name, code)
		}
	}
	if _, err := env.repo.GetForPlayer(t.Context(), "match-badtag", "player-1"); err == nil {
		t.Error("a recording was indexed despite a malformed tag")
	}
}
