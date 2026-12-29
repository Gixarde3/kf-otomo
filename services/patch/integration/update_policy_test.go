//go:build integration

package integration

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// convergeWithin is the update reconciler's interval: the gate service reflects a release inside it.
const convergeWithin = 30 * time.Second

// snapshotChannel is what ops's snapshot says of one channel.
type snapshotChannel struct {
	ReleaseID        int64           `json:"release_id"`
	ManifestETag     string          `json:"manifest_etag"`
	MinClientVersion string          `json:"min_client_version"`
	ClientUpdate     json.RawMessage `json:"client_update"`
}

func writeKey(t *testing.T, dir, name string) (path, text string) {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	text = base64.RawURLEncoding.EncodeToString(raw)
	path = filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, text
}

// readChannel asks ops for its snapshot with the gateway's key.
func readChannel(t *testing.T, client *http.Client, opsInternal, key, channel string) (snapshotChannel, bool) {
	t.Helper()
	status, body, _ := doRequest(t, client, http.MethodGet, "http://"+opsInternal+"/internal/ops/snapshot", key, "", nil)
	if status != http.StatusOK {
		t.Fatalf("snapshot = %d: %s", status, body)
	}
	var s struct {
		Update struct {
			Channels map[string]snapshotChannel `json:"channels"`
		} `json:"update"`
	}
	if err := json.Unmarshal(body, &s); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	c, ok := s.Update.Channels[channel]
	return c, ok
}

// waitConverged polls the snapshot until channel says release, and returns how long it took.
func waitConverged(t *testing.T, client *http.Client, opsInternal, key, channel string, release int64, ops *childProcess) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < convergeWithin {
		if c, ok := readChannel(t, client, opsInternal, key, channel); ok && c.ReleaseID == release {
			return time.Since(start)
		}
		time.Sleep(pollEvery)
	}
	t.Fatalf("%s did not reach release %d within %s\n\nops:\n%s", channel, release, convergeWithin, ops.out.String())
	return 0
}

// TestUpdatePolicyConverges is the update reconciler's acceptance criterion, over real binaries: Config publishes,
// promotes and rolls back; Patch loads each; ops's snapshot says so inside the interval.
// Then Patch goes away and the gate stays exactly as it was.
func TestUpdatePolicyConverges(t *testing.T) {
	dbURL := os.Getenv("PATCH_TEST_DATABASE_URL")
	opsURL := os.Getenv("OPS_TEST_DATABASE_URL")
	if dbURL == "" || opsURL == "" {
		t.Skip("PATCH_TEST_DATABASE_URL and OPS_TEST_DATABASE_URL are needed for the Config -> Patch -> ops test")
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	moduleRoot := filepath.Dir(wd)
	configDir := filepath.Join(moduleRoot, "..", "config")
	opsDir := filepath.Join(moduleRoot, "..", "ops")

	binDir := t.TempDir()
	patchBin := buildBinary(t, moduleRoot, binDir, "patch")
	configBin := buildBinary(t, configDir, binDir, "config")
	opsBin := buildBinary(t, opsDir, binDir, "ops")

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	jwksBody, err := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "kid": testKid, "alg": "EdDSA", "use": "sig",
		"x": base64.RawURLEncoding.EncodeToString(pub),
	}}})
	if err != nil {
		t.Fatalf("marshal jwks: %v", err)
	}
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(jwksBody)
	}))
	t.Cleanup(jwksSrv.Close)
	adminToken := signToken(t, priv, []string{"admin"})
	liveOpsToken := signToken(t, priv, []string{"live_ops"})

	runMigrate(t, configBin, dbURL)
	opsMigrate := startProcess(t, "ops migrate", opsDir, opsBin, []string{"migrate"},
		mergeEnv(os.Environ(), "OPS_DATABASE_URL="+opsURL))
	<-opsMigrate.done
	if err := opsMigrate.err(); err != nil {
		t.Fatalf("ops migrate: %v\n%s", err, opsMigrate.out.String())
	}

	keyDir := t.TempDir()
	patchOpsPath, _ := writeKey(t, keyDir, "patch_ops.key")
	gatewayPath, gatewayKey := writeKey(t, keyDir, "ops_gateway.key")
	authPath, _ := writeKey(t, keyDir, "ops_auth.key")
	sessionPath, _ := writeKey(t, keyDir, "ops_session.key")

	ports := pickPorts(t, 9)
	blobRoot := t.TempDir()
	configProc := startProcess(t, "config", configDir, configBin, []string{"serve"}, mergeEnv(os.Environ(),
		"CONFIG_DATABASE_URL="+dbURL, "CONFIG_BLOB_ROOT="+blobRoot,
		"CONFIG_STAFF_JWKS_URL="+jwksSrv.URL+"/.well-known/jwks.json",
		"CONFIG_STAFF_ISSUER="+testIssuer, "CONFIG_STAFF_AUDIENCE="+testAudience,
		"CONFIG_LISTEN_ADDR="+ports[0], "CONFIG_METRICS_ADDR="+ports[1], "CONFIG_INTERNAL_ADDR="+ports[2],
	))
	patchEnv := mergeEnv(os.Environ(),
		"PATCH_DATABASE_URL="+dbURL, "PATCH_BLOB_ROOT="+blobRoot,
		"PATCH_STAFF_JWKS_URL="+jwksSrv.URL+"/.well-known/jwks.json",
		"PATCH_STAFF_ISSUER="+testIssuer, "PATCH_STAFF_AUDIENCE="+testAudience,
		"PATCH_LISTEN_ADDR="+ports[3], "PATCH_METRICS_ADDR="+ports[4], "PATCH_INTERNAL_ADDR="+ports[5],
		"PATCH_OPS_KEY_PATH="+patchOpsPath, "PATCH_POLL_INTERVAL=60s",
	)
	patchProc := startProcess(t, "patch", moduleRoot, patchBin, []string{"serve"}, patchEnv)
	opsInternal := ports[6]
	opsProc := startProcess(t, "ops", opsDir, opsBin, []string{"serve"}, mergeEnv(os.Environ(),
		"OPS_DATABASE_URL="+opsURL,
		"OPS_LISTEN_ADDR="+ports[7], "OPS_INTERNAL_ADDR="+opsInternal, "OPS_METRICS_ADDR="+ports[8],
		"OPS_SERVICE_KEY_PATHS=gateway="+gatewayPath+",auth="+authPath+",session="+sessionPath,
		"OPS_PATCH_URL=http://"+ports[5], "OPS_PATCH_KEY_PATH="+patchOpsPath,
		// Long, so that what converges below is the watch and not a lucky poll tick.
		"OPS_RECONCILE_INTERVAL=1h",
	))
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("config output:\n%s", configProc.out.String())
			t.Logf("patch output:\n%s", patchProc.out.String())
			t.Logf("ops output:\n%s", opsProc.out.String())
		}
	})

	client := &http.Client{Timeout: 10 * time.Second}
	waitReady(t, "http://"+ports[1]+"/readyz", configProc, readyTimeout)
	waitReady(t, "http://"+ports[4]+"/readyz", patchProc, readyTimeout)
	waitReady(t, "http://"+ports[8]+"/readyz", opsProc, readyTimeout)
	configBase := "http://" + ports[0]

	ctx := context.Background()
	lockConn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		t.Fatalf("connect for advisory lock: %v", err)
	}
	if _, err := lockConn.Exec(ctx, `SELECT pg_advisory_lock(hashtext($1)::bigint)`, devHeadLockKey); err != nil {
		_ = lockConn.Close(ctx)
		t.Fatalf("advisory lock %s: %v", devHeadLockKey, err)
	}
	var originalDevHead int64
	t.Cleanup(func() {
		_ = restoreDevHead(lockConn, originalDevHead)
		_ = lockConn.Close(context.Background())
	})
	originalDevHead = readDevHead(t, client, configBase, adminToken)
	waitConverged(t, client, opsInternal, gatewayKey, "dev", originalDevHead, opsProc)

	ns := fmt.Sprintf("it.policy_%d", time.Now().UnixNano())
	postJSON(t, client, configBase+"/api/admin/config/namespaces", adminToken,
		fmt.Sprintf(`{"name":%q,"audience":"client","description":"policy integration"}`, ns), http.StatusCreated)
	put(t, client, configBase+"/api/admin/config/namespaces/"+ns+"/schema", adminToken, `{"type":"object"}`, http.StatusOK)
	revision := saveDraft(t, client, configBase, liveOpsToken, ns, `{"n":1}`, 1)
	v1 := createVersion(t, client, configBase, liveOpsToken, ns, revision, "v1")
	revision = saveDraft(t, client, configBase, liveOpsToken, ns, `{"n":2}`, revision)
	v2 := createVersion(t, client, configBase, liveOpsToken, ns, revision, "v2")

	// Publish.
	rel1 := publish(t, client, configBase, liveOpsToken, "dev", originalDevHead, ns, v1, "publish v1")
	took := waitConverged(t, client, opsInternal, gatewayKey, "dev", rel1, opsProc)
	t.Logf("publish converged in %s", took)

	rel2 := publish(t, client, configBase, liveOpsToken, "dev", rel1, ns, v2, "publish v2")
	took = waitConverged(t, client, opsInternal, gatewayKey, "dev", rel2, opsProc)
	t.Logf("second publish converged in %s", took)

	// Rollback: an earlier release id, which must count as a change.
	postJSON(t, client, configBase+"/api/admin/config/channels/dev/rollback", adminToken,
		fmt.Sprintf(`{"release_id":%d,"base_release_id":%d}`, rel1, rel2), http.StatusOK)
	took = waitConverged(t, client, opsInternal, gatewayKey, "dev", rel1, opsProc)
	t.Logf("rollback converged in %s", took)

	// Promote: dev's selection to staging, a new release on another channel.
	stagingHead := channelHead(t, client, configBase, adminToken, "staging")
	t.Cleanup(func() {
		_, _ = lockConn.Exec(context.Background(),
			`UPDATE channel_head SET release_id = $1 WHERE channel = 'staging'`, stagingHead)
	})
	_, body, _ := doRequest(t, client, http.MethodPost, configBase+"/api/admin/config/channels/staging/promote?from=dev", adminToken,
		fmt.Sprintf(`{"base_release_id":%d,"message":"promote for the integration test"}`, stagingHead), nil)
	var promoted struct {
		ReleaseID int64 `json:"release_id"`
	}
	if err := json.Unmarshal(body, &promoted); err != nil || promoted.ReleaseID == 0 {
		t.Fatalf("promote: %s", body)
	}
	took = waitConverged(t, client, opsInternal, gatewayKey, "staging", promoted.ReleaseID, opsProc)
	t.Logf("promote converged in %s", took)

	// The Done when's other half: Patch goes away and the gate does not move.
	before, ok := readChannel(t, client, opsInternal, gatewayKey, "dev")
	if !ok {
		t.Fatal("dev is not in the snapshot")
	}
	patchProc.stop()
	time.Sleep(3 * time.Second)
	after, ok := readChannel(t, client, opsInternal, gatewayKey, "dev")
	if !ok || after.ReleaseID != before.ReleaseID || after.ManifestETag != before.ManifestETag ||
		after.MinClientVersion != before.MinClientVersion || string(after.ClientUpdate) != string(before.ClientUpdate) {
		t.Fatalf("Patch stopped and the policy moved: %+v, was %+v", after, before)
	}
	_, metrics, _ := doRequest(t, client, http.MethodGet, "http://"+ports[8]+"/metrics", "", "", nil)
	if !strings.Contains(string(metrics), "ops_update_fetch_errors_total") {
		t.Errorf("no fetch error was counted while Patch was down:\n%s", metrics)
	}
}

// channelHead reads a channel's head release id.
func channelHead(t *testing.T, client *http.Client, base, token, channel string) int64 {
	t.Helper()
	status, body, _ := doRequest(t, client, http.MethodGet,
		base+"/api/admin/config/channels/"+channel+"/releases", token, "", nil)
	if status != http.StatusOK {
		t.Fatalf("%s releases = %d: %s", channel, status, body)
	}
	var list struct {
		HeadReleaseID int64 `json:"head_release_id"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decode %s releases: %v (%s)", channel, err, body)
	}
	return list.HeadReleaseID
}
