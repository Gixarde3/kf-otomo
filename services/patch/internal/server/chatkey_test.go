package server

import (
	"net/http"
	"os"
	"testing"

	"github.com/otomo-live/otomo/services/patch/internal/blob"
	"github.com/otomo-live/otomo/services/patch/internal/manifest"
	"github.com/otomo-live/otomo/services/patch/internal/recording"
	"github.com/otomo-live/otomo/services/patch/internal/servicekey"
)

// TestChatKeyAdmittedOnlyToTheServerManifestReads: chat reads chat.rules from the server
// manifest and its blob with a key of its own, and that key opens no other internal route:
// not ops's client policy, not the recording upload or delete.
func TestChatKeyAdmittedOnlyToTheServerManifestReads(t *testing.T) {
	client := []byte(`{"channel":"live","config":{},"created_at":"2026-11-03T09:00:00Z","format":1,"min_client_version":"1.0.0","packs":[],"release_id":42}`)
	server, err := manifest.EmptyServerManifest(client)
	if err != nil {
		t.Fatal(err)
	}
	holder := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{
		"live": {Channel: "live", ReleaseID: 42, Body: client, ETag: `"client"`, MinClientVersion: "1.0.0", Server: server},
	}))
	root := t.TempDir()
	blobSHA := writeBlob(t, root, []byte("chat.rules"))
	br, err := blob.NewRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	recBlobs, err := recording.NewBlobs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	chatPath, chatKey := newKey(t)
	opsPath, opsKey := newKey(t)
	gsPath, gsKey := newKey(t)
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{
		servicekey.RoleChat: chatPath, servicekey.RoleOps: opsPath, servicekey.RoleGameServer: gsPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := newPlayerTokens(t)
	h := newHarnessWithDeps(t, Deps{
		PlayerVerifier: verifier,
		ManifestHolder: holder, BlobRoot: br, ServiceKeys: keys,
		Recordings: newFakeRepo(), RecordingBlobs: recBlobs, RecordingMaxBytes: 1 << 20,
	})
	// Close the client's pooled connections before the harness shuts the server down
	// (cleanups run last-registered first). The transport can dial a spare connection
	// while an earlier one is being returned to the pool. Such a connection never carries
	// a request, and graceful shutdown waits up to 5s for it, so it is the difference
	// between a clean stop and "Run returned context deadline exceeded" under -race.
	t.Cleanup(h.client.CloseIdleConnections)
	auth := func(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }

	// Admitted: the two reads chat makes.
	for _, path := range []string{serverManifestPath, "/internal/patch/blob/" + blobSHA} {
		if got := h.get(t, h.api, path, auth(chatKey)); got.status != http.StatusOK {
			t.Errorf("GET %s with chat's key = %d %s, want 200", path, got.status, got.body)
		}
		if got := h.get(t, h.api, path, auth(opsKey)); got.status != http.StatusForbidden {
			t.Errorf("GET %s with ops's key = %d, want 403", path, got.status)
		}
	}

	// Refused: every other internal route.
	if got := h.get(t, h.api, "/internal/patch/client/live", auth(chatKey)); got.status != http.StatusForbidden {
		t.Errorf("client policy with chat's key = %d, want 403", got.status)
	}
	if got := h.get(t, h.api, "/internal/patch/client/live", auth(opsKey)); got.status != http.StatusOK {
		t.Errorf("client policy with ops's key = %d, want 200", got.status)
	}
	// The producer's read of a recording's bytes is the gameserver's alone.
	for _, k := range []string{chatKey, opsKey} {
		req, err := http.NewRequest(http.MethodGet, "http://"+h.api+"/internal/patch/recording/r1/blob", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+k)
		resp, err := h.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("recording blob read with a non-gameserver key = %d, want 403", resp.StatusCode)
		}
	}
	gsReq, err := http.NewRequest(http.MethodGet, "http://"+h.api+"/internal/patch/recording/r1/blob", nil)
	if err != nil {
		t.Fatal(err)
	}
	gsReq.Header.Set("Authorization", "Bearer "+gsKey)
	gsResp, err := h.client.Do(gsReq)
	if err != nil {
		t.Fatal(err)
	}
	gsResp.Body.Close()
	// Admitted: past the key check it is a 404 for an id nobody uploaded, not a 403.
	if gsResp.StatusCode != http.StatusNotFound {
		t.Errorf("recording blob read with gameserver's key = %d, want 404 (admitted)", gsResp.StatusCode)
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		req, err := http.NewRequest(method, "http://"+h.api+"/internal/patch/recording/r1", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+chatKey)
		resp, err := h.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s recording with chat's key = %d, want 403", method, resp.StatusCode)
		}
	}
}

// TestLoadKeysRefusesAnUnusableChatKey: a chat key file that is missing or short fails
// start-up the way every other role's does.
func TestLoadKeysRefusesAnUnusableChatKey(t *testing.T) {
	if _, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleChat: t.TempDir() + "/absent.key"}); err == nil {
		t.Error("a missing chat key file was accepted")
	}
	short := writeServiceKey(t, "short")
	if err := os.WriteFile(short.path, []byte("c2hvcnQ"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleChat: short.path}); err == nil {
		t.Error("a short chat key was accepted")
	}
}
