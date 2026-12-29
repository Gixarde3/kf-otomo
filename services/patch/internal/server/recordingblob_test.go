package server

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/servicekey"
)

// blobKeys is a recording-enabled server with the four keys the matrix needs.
type blobKeys struct {
	env  *recordingEnv
	chat string
	ops  string
}

func newBlobEnv(t *testing.T) blobKeys {
	t.Helper()

	repo := newFakeRepo()
	blobs, err := recording.NewBlobs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gs := writeServiceKey(t, "blob_gameserver")
	chat := writeServiceKey(t, "blob_chat")
	ops := writeServiceKey(t, "blob_ops")
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleGameServer: gs.path, servicekey.RoleChat: chat.path, servicekey.RoleOps: ops.path,
	})
	if err != nil {
		t.Fatal(err)
	}
	verifier, mint := newPlayerTokens(t)
	h := newHarnessWithDeps(t, Deps{
		ServiceKeys: keys, PlayerVerifier: verifier,
		Recordings: repo, RecordingBlobs: blobs, RecordingMaxBytes: 1 << 20,
	})
	// See chatkey_test.go: close pooled connections before the harness stops the server.
	t.Cleanup(h.client.CloseIdleConnections)
	return blobKeys{
		env:  &recordingEnv{h: h, repo: repo, producer: gs.key, player1: mint("player-1"), player2: mint("player-2")},
		chat: chat.key, ops: ops.key,
	}
}

func (b blobKeys) read(t *testing.T, id, key, rng string) (*http.Response, []byte) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		"http://"+b.env.h.api+"/internal/patch/recording/"+id+"/blob", nil)
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	resp, err := b.env.h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

// TestInternalRecordingBlobServesAnyRecordingToTheProducer: the key holder reads bytes of a
// recording nobody it names was in, with the player route's headers, and the player route
// stays participants-only.
func TestInternalRecordingBlobServesAnyRecordingToTheProducer(t *testing.T) {
	b := newBlobEnv(t)
	body := []byte("0123456789 a featured replay")
	if status, resp := b.env.upload(t, "feat-1", b.env.producer, fieldsFor("replay", body, "player-2"), body); status != http.StatusCreated {
		t.Fatalf("upload = %d %s", status, resp)
	}

	resp, got := b.read(t, "feat-1", b.env.producer, "")
	if resp.StatusCode != http.StatusOK || !bytes.Equal(got, body) {
		t.Fatalf("read = %d %q, want 200 with the exact bytes", resp.StatusCode, got)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type = %q", ct)
	}
	if cl := resp.Header.Get("Content-Length"); cl != strconv.Itoa(len(body)) {
		t.Errorf("Content-Length = %q, want %d", cl, len(body))
	}
	if etag := resp.Header.Get("ETag"); etag != `"`+digest(body)+`"` {
		t.Errorf("ETag = %q, want the content digest", etag)
	}
	if resp.Header.Get("X-Otomo-Recording-Kind") != "replay" {
		t.Errorf("kind header = %q", resp.Header.Get("X-Otomo-Recording-Kind"))
	}

	// A Range request is a 206 with exactly that slice; a bad one is 416.
	resp, got = b.read(t, "feat-1", b.env.producer, "bytes=2-5")
	if resp.StatusCode != http.StatusPartialContent || string(got) != "2345" {
		t.Errorf("range = %d %q, want 206 \"2345\"", resp.StatusCode, got)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "bytes 2-5/"+strconv.Itoa(len(body)) {
		t.Errorf("Content-Range = %q", cr)
	}
	if resp, _ = b.read(t, "feat-1", b.env.producer, "bytes=9999-"); resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("bad range = %d, want 416", resp.StatusCode)
	}

	// The player route is unchanged: player-1 was not in it, player-2 was.
	if r := b.env.get(t, "/patch/v1/recordings/feat-1/blob", b.env.player1); r.StatusCode != http.StatusNotFound {
		t.Errorf("player route, non-participant = %d, want 404", r.StatusCode)
	}
	if r := b.env.get(t, "/patch/v1/recordings/feat-1/blob", b.env.player2); r.StatusCode != http.StatusOK {
		t.Errorf("player route, participant = %d, want 200", r.StatusCode)
	}
}

// TestInternalRecordingBlobNotFound: an unknown, malformed or deleted id is 404
// recording_not_found.
func TestInternalRecordingBlobNotFound(t *testing.T) {
	b := newBlobEnv(t)
	body := []byte("soon gone")
	if status, resp := b.env.upload(t, "gone-1", b.env.producer, fieldsFor("replay", body, "player-1"), body); status != http.StatusCreated {
		t.Fatalf("upload = %d %s", status, resp)
	}
	if status := b.env.deleteRecording(t, "gone-1", b.env.producer); status != http.StatusNoContent {
		t.Fatalf("delete = %d", status)
	}
	for _, id := range []string{"never-uploaded", "gone-1", "Bad%20Id"} {
		resp, got := b.read(t, id, b.env.producer, "")
		if resp.StatusCode != http.StatusNotFound || errorCode(t, got) != "recording_not_found" {
			t.Errorf("read %s = %d %s, want 404 recording_not_found", id, resp.StatusCode, got)
		}
	}
}

// TestInternalRecordingBlobKeyMatrix: no key is 401, chat's and ops's are 403, the
// gameserver's is admitted, and a player token is not a service key.
func TestInternalRecordingBlobKeyMatrix(t *testing.T) {
	b := newBlobEnv(t)
	body := []byte("matrix")
	if status, resp := b.env.upload(t, "m-1", b.env.producer, fieldsFor("replay", body, "player-1"), body); status != http.StatusCreated {
		t.Fatalf("upload = %d %s", status, resp)
	}
	for _, tc := range []struct {
		name, key string
		want      int
	}{
		{"no key", "", http.StatusUnauthorized},
		{"player token", b.env.player1, http.StatusUnauthorized},
		{"chat", b.chat, http.StatusForbidden},
		{"ops", b.ops, http.StatusForbidden},
		{"gameserver", b.env.producer, http.StatusOK},
	} {
		if resp, got := b.read(t, "m-1", tc.key, ""); resp.StatusCode != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, resp.StatusCode, got, tc.want)
		}
	}
}
