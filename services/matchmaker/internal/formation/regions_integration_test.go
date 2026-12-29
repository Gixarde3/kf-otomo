package formation

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/otomo-live/otomo/services/matchmaker/internal/allocation"
	"github.com/otomo-live/otomo/services/matchmaker/internal/regions"
	"github.com/otomo-live/otomo/services/matchmaker/internal/store"
)

// Region-aware formation against real Allocators (design/43): the Matchmaker's worker, queue
// and router on the test Postgres and Valkey, a local Allocator for eu-west and a second one
// for us-east reached as the fleet relay reaches it (a stand-in for the fleet's internal
// listener that forwards /internal/regions/us-east/allocator/... to it; the relay itself is
// tested end to end in services/fleet). Each Allocator runs on its own schema of
// ALLOCATOR_TEST_DATABASE_URL, built from services/allocator.

var (
	allocBuild sync.Once
	allocBin   string
	allocErr   error
)

func allocatorBinary(t *testing.T) string {
	t.Helper()
	allocBuild.Do(func() {
		// One directory, reused by every run, so repeated runs do not pile up binaries.
		dir := filepath.Join(os.TempDir(), "otomo-mm-regions-allocator")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			allocErr = err
			return
		}
		allocBin = filepath.Join(dir, "allocator")
		if runtime.GOOS == "windows" {
			allocBin += ".exe"
		}
		cmd := exec.Command("go", "build", "-o", allocBin, ".")
		cmd.Dir = filepath.Join("..", "..", "..", "allocator")
		if out, err := cmd.CombinedOutput(); err != nil {
			allocErr = fmt.Errorf("go build allocator: %v\n%s", err, out)
		}
	})
	if allocErr != nil {
		t.Fatal(allocErr)
	}
	return allocBin
}

type realAllocator struct {
	url  string
	keys map[string]string
}

func (a *realAllocator) post(t *testing.T, role, path, body string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, a.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+a.keys[role])
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("POST %s: %d %s", path, res.StatusCode, raw)
	}
}

func startAllocator(t *testing.T, ctx context.Context, baseURL, region, matchmakerKey string) *realAllocator {
	t.Helper()
	bin := allocatorBinary(t)
	schema := "mm_regions_" + strings.ReplaceAll(region, "-", "_")
	db, err := sql.Open("pgx", baseURL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE; CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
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
	callbacks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(callbacks.Close)
	dir := t.TempDir()
	env := append(os.Environ(),
		"ALLOCATOR_DATABASE_URL="+baseURL+sep+"search_path="+schema,
		"ALLOCATOR_REGION="+region,
		"ALLOCATOR_PUBLIC_ADDRESS=play-"+region+".example.com",
		"ALLOCATOR_SIGNING_KEY_PATH="+filepath.Join(dir, "signing_key.pem"),
		"ALLOCATOR_SESSION_URL="+callbacks.URL,
		"ALLOCATOR_MATCHMAKER_URL="+callbacks.URL,
	)
	keys := map[string]string{}
	for _, role := range []string{"SESSION", "GAMESERVER", "CALLBACK", "PROXY", "MATCHMAKER", "DASHBOARD", "PATCH", "MATCHMAKER_CALLBACK"} {
		var b [32]byte
		_, _ = rand.Read(b[:])
		keys[role] = base64.RawURLEncoding.EncodeToString(b[:])
		if role == "MATCHMAKER" {
			// Every region's Allocator holds the control plane's allocator_matchmaker.key.
			keys[role] = matchmakerKey
		}
		path := filepath.Join(dir, strings.ToLower(role)+".key")
		if err := os.WriteFile(path, []byte(keys[role]+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		env = append(env, "ALLOCATOR_"+role+"_KEY_PATH="+path)
	}
	for _, args := range [][]string{{"migrate"}, {"genkey", "-out", filepath.Join(dir, "signing_key.pem")}} {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("allocator %v: %v\n%s", args, err, out)
		}
	}
	free := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		return ln.Addr().String()
	}
	listen, metrics := free(), free()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = append(env, "ALLOCATOR_LISTEN_ADDR="+listen, "ALLOCATOR_METRICS_ADDR="+metrics)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(15 * time.Second)
	for {
		if res, err := http.Get("http://" + metrics + "/readyz"); err == nil {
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
	a := &realAllocator{url: "http://" + listen, keys: keys}
	for i := range 4 {
		a.post(t, "GAMESERVER", "/internal/servers/register",
			fmt.Sprintf(`{"server_id":"%s-gs-%d","internal_addr":"10.0.0.%d:7777","capacity":2}`, region, i, i+1))
	}
	a.post(t, "PROXY", "/internal/proxies/heartbeat",
		fmt.Sprintf(`{"proxy_id":"proxy-%s","region":%q,"address":"203.0.113.20","port":27000,"max_sessions":100,"sessions":0,"relay":false,"draining":false}`, region, region))
	return a
}

// fakeFleet stands in for the fleet service's internal listener: the region list, and a relay
// that forwards a region's Allocator routes to that region's Allocator.
func fakeFleet(t *testing.T, remotes map[string]*realAllocator) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/regions", func(w http.ResponseWriter, r *http.Request) {
		var out struct {
			Regions []map[string]any `json:"regions"`
		}
		for region := range remotes {
			out.Regions = append(out.Regions, map[string]any{"region": region, "online": true, "relay": true, "proxies": []map[string]any{{
				"proxy_id": "proxy-" + region, "address": "203.0.113.20", "port": 27000, "max_sessions": 100, "healthy": true,
			}}})
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/internal/regions/{region}/allocator/{path...}", func(w http.ResponseWriter, r *http.Request) {
		a := remotes[r.PathValue("region")]
		if a == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"region_unreachable","message":"no agent"}}`)
			return
		}
		target, _ := url.Parse(a.url)
		r.URL.Path = "/" + r.PathValue("path")
		httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func claimsOf(t *testing.T, jwt string) map[string]any {
	t.Helper()
	parts := strings.Split(jwt, ".")
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	_ = json.Unmarshal(raw, &c)
	return c
}

func TestRegionAwareFormationAgainstRealAllocators(t *testing.T) {
	baseURL := os.Getenv("ALLOCATOR_TEST_DATABASE_URL")
	if baseURL == "" {
		t.Skip("ALLOCATOR_TEST_DATABASE_URL not set")
	}
	q, _, ctx := newFormationQueue(t)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var kb [32]byte
	_, _ = rand.Read(kb[:])
	mmKey := base64.RawURLEncoding.EncodeToString(kb[:])
	eu := startAllocator(t, runCtx, baseURL, "eu-west", mmKey)
	us := startAllocator(t, runCtx, baseURL, "us-east", mmKey)
	fleet := fakeFleet(t, map[string]*realAllocator{"us-east": us})

	local := allocation.New(eu.url, eu.keys["MATCHMAKER"], 5*time.Second)
	catalog := regions.NewCatalog(regions.CatalogConfig{
		Local: "eu-west", FleetURL: fleet.URL,
		LocalProxies: func(ctx context.Context) ([]allocation.Proxy, error) { return local.Proxies(ctx, "") },
		WidenAfter:   2 * time.Second, MaxLatency: 150, Logger: quietLogger(),
	})
	if err := catalog.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if p := catalog.Policy(); len(p.Placeable) != 2 || p.Placeable[0] != "eu-west" || p.Placeable[1] != "us-east" {
		t.Fatalf("policy %+v", p)
	}
	router := allocation.NewRouter(local, "eu-west", fleet.URL, eu.keys["MATCHMAKER"], 5*time.Second)
	router.Remote, router.Remotes, router.RegionOf = catalog.Remote, catalog.Remotes, q.DB.MatchRegion

	pool := "pool-" + uuid.New().String()
	w := &Worker{
		Queue: q.DB, Placement: Placer{Allocator: router, Region: "eu-west", Logger: quietLogger()},
		Roster: sizedRoster{perParty: 1}, Rules: poolsOf(2, pool), Regions: catalog,
		Debounce: time.Hour, ClaimTTL: 30 * time.Second, Metrics: NewMetrics(), Logger: quietLogger(),
	}
	// The test's own lane only: the shared test database may hold other tests' lanes.
	form := func() {
		for _, at := range w.formLane(ctx, store.Lane{PoolID: pool, SettingsKey: "mode=standard"}) {
			t.Logf("attempt: %s %s %s", at.Outcome, at.Region, at.Reason)
		}
	}
	enqueue := func(latency map[string]int) store.Entry {
		e, _, err := q.Enqueue(ctx, store.EnqueueRequest{PartyID: uuid.New().String(), PoolID: pool,
			Settings: map[string]string{"mode": "standard"}, PartySize: 1, RegionLatency: latency})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	matchOf := func(e store.Entry) (string, string, string) {
		var matchID, region, descriptor string
		if err := q.DB.Pool.QueryRow(ctx, `SELECT m.match_id::text, m.region, m.descriptor::text FROM queue_entry e
			JOIN match m ON m.match_id = e.match_id WHERE e.entry_id = $1::uuid`, e.EntryID).Scan(&matchID, &region, &descriptor); err != nil {
			return "", "", ""
		}
		return matchID, region, descriptor
	}

	// Two players near eu-west, two near us-east: one match in each, placed by the Allocator of
	// that region, bound to its proxy.
	euA, euB := enqueue(map[string]int{"eu-west": 20, "us-east": 90}), enqueue(map[string]int{"eu-west": 25, "us-east": 100})
	usA, usB := enqueue(map[string]int{"eu-west": 110, "us-east": 15}), enqueue(map[string]int{"eu-west": 120, "us-east": 30})
	form()
	for _, pair := range [][2]store.Entry{{euA, euB}, {usA, usB}} {
		m1, _, _ := matchOf(pair[0])
		m2, _, _ := matchOf(pair[1])
		if m1 == "" || m1 != m2 {
			t.Fatalf("not matched together: %q %q", m1, m2)
		}
	}
	euMatch, euRegion, euDesc := matchOf(euA)
	usMatch, usRegion, usDesc := matchOf(usA)
	if euRegion != "eu-west" || !strings.Contains(euDesc, "proxy-eu-west") {
		t.Fatalf("eu match in %s: %s", euRegion, euDesc)
	}
	if usRegion != "us-east" || !strings.Contains(usDesc, "proxy-us-east") {
		t.Fatalf("us match in %s: %s", usRegion, usDesc)
	}

	// A ticket for each is minted by the Allocator of the match's region, naming its proxy and region.
	for match, region := range map[string]string{euMatch: "eu-west", usMatch: "us-east"} {
		tk, err := router.Ticket(ctx, match, uuid.New().String())
		if err != nil {
			t.Fatalf("ticket for the %s match: %v", region, err)
		}
		if c := claimsOf(t, tk.Value); c["region"] != region || c["prx"] != "proxy-"+region {
			t.Fatalf("%s ticket claims %v", region, c)
		}
		if held, err := router.Match(ctx, match); err != nil || !held.Live() {
			t.Fatalf("%s repair read: %+v %v", region, held, err)
		}
	}

	// Widening: a us-east player alone, an eu-west player alone. Nothing forms until the us
	// player has waited WidenAfter; then both play in eu-west (100 ms, within the limit).
	lonelyUS := enqueue(map[string]int{"us-east": 30, "eu-west": 100})
	lonelyEU := enqueue(map[string]int{"eu-west": 10})
	form()
	if m, _, _ := matchOf(lonelyUS); m != "" {
		t.Fatal("matched before the widening wait")
	}
	time.Sleep(2100 * time.Millisecond)
	form()
	m1, region, _ := matchOf(lonelyUS)
	m2, _, _ := matchOf(lonelyEU)
	if m1 == "" || m1 != m2 || region != "eu-west" {
		t.Fatalf("after widening: %q %q in %q", m1, m2, region)
	}

	// No latency data: the default region, as before.
	plainA, plainB := enqueue(nil), enqueue(nil)
	form()
	ma, region, _ := matchOf(plainA)
	if mb, _, _ := matchOf(plainB); ma == "" || ma != mb || region != "eu-west" {
		t.Fatalf("parties without data matched %q/%q in %q", ma, mb, region)
	}
}
