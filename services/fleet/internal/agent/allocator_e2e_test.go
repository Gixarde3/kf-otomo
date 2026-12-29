package agent_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// The relay against real Allocators (design/43 §6): two regions, each with its own
// Allocator process on its own schema of the test database, reached only through their
// agents' outbound links. The control plane places a match in each, mints a ticket that
// names the bound proxy and its region, is refused a region the Allocator does not serve,
// and hears each match's end through the region's relayed callback.
//
// It builds services/allocator, so it needs the Go toolchain and ALLOCATOR_TEST_DATABASE_URL
// (the allocator's own test database; each region gets a schema of it). It skips without.

var (
	buildOnce sync.Once
	builtBin  string
	buildErr  error
)

func allocatorBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		// One directory, reused by every run, so repeated runs do not pile up binaries.
		dir := filepath.Join(os.TempDir(), "otomo-fleet-e2e-allocator")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			buildErr = err
			return
		}
		name := "allocator"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		builtBin = filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-o", builtBin, ".")
		cmd.Dir = filepath.Join("..", "..", "..", "allocator")
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("go build allocator: %v\n%s", err, out)
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return builtBin
}

// regionAllocator is one region's real Allocator process.
type regionAllocator struct {
	url  string
	keys map[string]string // role -> key text
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func newKey(t *testing.T) string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// startRegionAllocator runs an Allocator for region on its own schema, calling back
// through callbackBase (the region's agent).
func startRegionAllocator(t *testing.T, ctx context.Context, baseURL, region, callbackBase string) *regionAllocator {
	t.Helper()
	bin := allocatorBinary(t)
	schema := "fleet_e2e_" + strings.ReplaceAll(region, "-", "_")
	db, err := sql.Open("pgx", baseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE; CREATE SCHEMA ` + schema); err != nil {
		t.Fatalf("create schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		if db, err := sql.Open("pgx", baseURL); err == nil {
			_, _ = db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`)
			_ = db.Close()
		}
	})
	sep := "?"
	if strings.Contains(baseURL, "?") {
		sep = "&"
	}
	dbURL := baseURL + sep + "search_path=" + schema

	dir := t.TempDir()
	keys := map[string]string{}
	env := append(os.Environ(),
		"ALLOCATOR_DATABASE_URL="+dbURL,
		"ALLOCATOR_REGION="+region,
		"ALLOCATOR_PUBLIC_ADDRESS=play-"+region+".example.com",
		"ALLOCATOR_SIGNING_KEY_PATH="+filepath.Join(dir, "signing_key.pem"),
		"ALLOCATOR_SESSION_URL="+callbackBase+"/relay/session",
		"ALLOCATOR_MATCHMAKER_URL="+callbackBase+"/relay/matchmaker",
		"ALLOCATOR_REAP_INTERVAL=200ms",
	)
	for _, role := range []string{"SESSION", "GAMESERVER", "CALLBACK", "PROXY", "MATCHMAKER", "DASHBOARD", "PATCH", "MATCHMAKER_CALLBACK"} {
		k := newKey(t)
		keys[role] = k
		path := filepath.Join(dir, strings.ToLower(role)+".key")
		if err := os.WriteFile(path, []byte(k+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		env = append(env, "ALLOCATOR_"+role+"_KEY_PATH="+path)
	}
	run := func(args ...string) {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("allocator %v: %v\n%s", args, err, out)
		}
	}
	run("migrate")
	run("genkey", "-out", filepath.Join(dir, "signing_key.pem"))

	listen, metrics := freePort(t), freePort(t)
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = append(env, "ALLOCATOR_LISTEN_ADDR="+listen, "ALLOCATOR_METRICS_ADDR="+metrics)
	logFile, _ := os.Create(filepath.Join(dir, "allocator.log"))
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = logFile.Close()
		if t.Failed() {
			raw, _ := os.ReadFile(logFile.Name())
			t.Logf("allocator %s log:\n%s", region, raw)
		}
	})
	deadline := time.Now().Add(15 * time.Second)
	for {
		res, err := http.Get("http://" + metrics + "/readyz")
		if err == nil {
			res.Body.Close()
			if res.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("allocator %s never became ready", region)
		}
		time.Sleep(100 * time.Millisecond)
	}
	return &regionAllocator{url: "http://" + listen, keys: keys}
}

// do calls the Allocator directly, as the region's own services (game servers, proxies) do.
func (a *regionAllocator) do(t *testing.T, role, method, path, body string) (int, string) {
	t.Helper()
	return call(t, method, a.url+path, "Bearer "+a.keys[role], body)
}

func claimsOf(t *testing.T, jwt string) map[string]any {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", jwt)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRelayToRealRegionAllocators(t *testing.T) {
	baseURL := os.Getenv("ALLOCATOR_TEST_DATABASE_URL")
	if baseURL == "" {
		t.Skip("ALLOCATOR_TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := newRelayEnv(t, "eu-west", "us-east")

	regions := map[string]*regionAllocator{}
	for i, region := range []string{"eu-west", "us-east"} {
		// The agent's callback listener comes first: the Allocator is configured with it.
		cbLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		cbBase := "http://" + cbLn.Addr().String()
		alloc := startRegionAllocator(t, ctx, baseURL, region, cbBase)
		regions[region] = alloc
		a, _ := e.startAgent(ctx, region, alloc.url, alloc.keys["MATCHMAKER"])
		srv := &http.Server{Handler: a.CallbackHandler()}
		go func() { _ = srv.Serve(cbLn) }()
		t.Cleanup(func() { _ = srv.Close() })

		// The region's own data plane: one game server and one registered proxy.
		if status, raw := alloc.do(t, "GAMESERVER", http.MethodPost, "/internal/servers/register",
			fmt.Sprintf(`{"server_id":"gs-%d","internal_addr":"10.0.0.%d:7777","capacity":4}`, i, i+1)); status/100 != 2 {
			t.Fatalf("register: %d %s", status, raw)
		}
		if status, raw := alloc.do(t, "PROXY", http.MethodPost, "/internal/proxies/heartbeat",
			fmt.Sprintf(`{"proxy_id":"proxy-%s","region":%q,"address":"203.0.113.%d","port":27000,"max_sessions":100,"sessions":0,"relay":false,"draining":false}`, region, region, i+10)); status != http.StatusOK {
			t.Fatalf("proxy heartbeat: %d %s", status, raw)
		}
		if err := a.Heartbeat(ctx); err != nil {
			t.Fatalf("agent heartbeat: %v", err)
		}
	}

	// The proxies reach the control plane through the heartbeat.
	var view struct {
		Regions []struct {
			Region  string `json:"region"`
			Online  bool   `json:"online"`
			Proxies []struct {
				ProxyID string `json:"proxy_id"`
				Address string `json:"address"`
			} `json:"proxies"`
		} `json:"regions"`
	}
	getJSON(t, e.internal+"/internal/regions", &view)
	for _, r := range view.Regions {
		if !r.Online || len(r.Proxies) != 1 || r.Proxies[0].ProxyID != "proxy-"+r.Region {
			t.Fatalf("region view %+v", r)
		}
	}

	matches := map[string]string{"eu-west": "a1000000-0000-4000-8000-00000000e001", "us-east": "a1000000-0000-4000-8000-00000000e002"}
	for region, alloc := range regions {
		mmKey := "Bearer " + alloc.keys["MATCHMAKER"]
		base := e.internal + "/internal/regions/" + region + "/allocator"
		status, raw := call(t, http.MethodPost, base+"/internal/matches", mmKey,
			fmt.Sprintf(`{"match_id":%q,"player_count":2,"region":%q}`, matches[region], region))
		if status != http.StatusCreated {
			t.Fatalf("%s reserve: %d %s", region, status, raw)
		}
		var placed struct {
			AllocationID string `json:"allocation_id"`
			ServerID     string `json:"server_id"`
			Descriptor   struct {
				Region   string `json:"region"`
				Endpoint struct {
					Address string `json:"address"`
					ProxyID string `json:"proxy_id"`
				} `json:"endpoint"`
			} `json:"descriptor"`
		}
		if err := json.Unmarshal([]byte(raw), &placed); err != nil {
			t.Fatal(err)
		}
		if placed.Descriptor.Region != region || placed.Descriptor.Endpoint.ProxyID != "proxy-"+region {
			t.Fatalf("%s descriptor %+v", region, placed.Descriptor)
		}

		status, raw = call(t, http.MethodPost, base+"/internal/matches/"+matches[region]+"/tickets", mmKey,
			`{"player_id":"8a7d6c5b-4e3f-4a2b-9c1d-0e1f2a3b4c5d"}`)
		if status != http.StatusOK {
			t.Fatalf("%s ticket: %d %s", region, status, raw)
		}
		var ticket struct {
			Ticket string `json:"ticket"`
		}
		_ = json.Unmarshal([]byte(raw), &ticket)
		if c := claimsOf(t, ticket.Ticket); c["region"] != region || c["prx"] != "proxy-"+region {
			t.Fatalf("%s ticket claims %v", region, c)
		}

		// Without the region's key the region's Allocator refuses, relay or not.
		if status, _ := call(t, http.MethodPost, base+"/internal/matches", "Bearer "+newKey(t), `{}`); status != http.StatusUnauthorized {
			t.Fatalf("%s: a foreign key answered %d", region, status)
		}

		// The game server ends the match; the Allocator's outbox calls the Matchmaker back
		// through the agent and the link.
		if status, raw := alloc.do(t, "GAMESERVER", http.MethodPost, "/internal/servers/"+placed.ServerID+"/ended",
			fmt.Sprintf(`{"allocation_id":%q}`, placed.AllocationID)); status/100 != 2 {
			t.Fatalf("%s ended: %d %s", region, status, raw)
		}
	}

	// A region's Allocator refuses a match for another region.
	status, raw := call(t, http.MethodPost, e.internal+"/internal/regions/eu-west/allocator/internal/matches",
		"Bearer "+regions["eu-west"].keys["MATCHMAKER"],
		`{"match_id":"a1000000-0000-4000-8000-00000000e003","player_count":2,"region":"us-east"}`)
	if status != http.StatusBadRequest || !strings.Contains(raw, "region_not_served") {
		t.Fatalf("cross-region reserve: %d %s", status, raw)
	}

	waitFor(t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return len(e.callbacks) >= 2
	})
	e.mu.Lock()
	defer e.mu.Unlock()
	seen := map[string]bool{}
	for _, cb := range e.callbacks {
		alloc := regions[cb.region]
		if alloc == nil || cb.path != "/internal/matchmaker/matches/"+matches[cb.region]+"/ended" ||
			cb.auth != "Bearer "+alloc.keys["MATCHMAKER_CALLBACK"] {
			t.Fatalf("callback %+v", cb)
		}
		seen[cb.region] = true
	}
	if !seen["eu-west"] || !seen["us-east"] {
		t.Fatalf("callbacks from %v, want both regions", seen)
	}
}
