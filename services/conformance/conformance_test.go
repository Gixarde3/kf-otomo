package main

import (
	"bufio"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain doubles as a fake adapter: with CONFORMANCE_FAKE_ADAPTER set, the test binary speaks
// the line protocol instead of running tests, so the runner's side is tested against a real
// child process and real pipes.
func TestMain(m *testing.M) {
	if mode := os.Getenv("CONFORMANCE_FAKE_ADAPTER"); mode != "" {
		fakeAdapter(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeAdapter(mode string) {
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var req request
		if err := json.Unmarshal(in.Bytes(), &req); err != nil {
			fmt.Println(`{"id":0,"ok":false,"error":{"code":"bad_request","status":0,"message":"not JSON"}}`)
			continue
		}
		switch {
		case req.Cmd == "hello":
			fmt.Printf(`{"id":%d,"ok":true,"result":{"sdk":"fake","version":"1.2.3","protocol":1,"commands":["hello","echo","refuse"]}}`+"\n", req.ID)
		case req.Cmd == "echo" && mode == "garbage":
			fmt.Println("this is not JSON")
		case req.Cmd == "echo" && mode == "wrong-id":
			fmt.Printf(`{"id":%d,"ok":true,"result":{}}`+"\n", req.ID+7)
		case req.Cmd == "echo" && mode == "silent":
			time.Sleep(3 * time.Second)
		case req.Cmd == "echo":
			out, _ := json.Marshal(map[string]any{"id": req.ID, "ok": true, "result": req.Args})
			fmt.Println(string(out))
		case req.Cmd == "refuse":
			fmt.Printf(`{"id":%d,"ok":false,"error":{"code":"join_refused","status":0,"message":"OTNO 3","details":{"reason":3}}}`+"\n", req.ID)
		case req.Cmd == "shutdown":
			fmt.Printf(`{"id":%d,"ok":true,"result":{}}`+"\n", req.ID)
			return
		default:
			fmt.Printf(`{"id":%d,"ok":false,"error":{"code":"unsupported","status":0,"message":"no"}}`+"\n", req.ID)
		}
	}
}

func startFake(t *testing.T, mode string) *Adapter {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFORMANCE_FAKE_ADAPTER", mode)
	a, err := StartAdapter("fake", []string{exe}, io.Discard)
	if err != nil {
		t.Fatalf("start the fake adapter: %v", err)
	}
	t.Cleanup(a.Close)
	return a
}

func TestAdapterProtocol(t *testing.T) {
	a := startFake(t, "ok")
	if a.Hello.SDK != "fake" || a.Hello.Version != "1.2.3" || !a.Supports("echo") || a.Supports("join") {
		t.Fatalf("hello = %+v", a.Hello)
	}
	raw, aerr, err := a.Call("echo", map[string]any{"x": 1, "s": "two"}, 5*time.Second)
	if err != nil || aerr != nil {
		t.Fatalf("echo: %v %v", err, aerr)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil || got["s"] != "two" || got["x"] != float64(1) {
		t.Fatalf("echo result = %s", raw)
	}
	_, aerr, err = a.Call("refuse", nil, 5*time.Second)
	if err != nil || aerr == nil || aerr.Code != "join_refused" || reason(aerr) != 3 {
		t.Fatalf("refuse = %v %+v", err, aerr)
	}
}

func TestAdapterProtocolViolations(t *testing.T) {
	for _, mode := range []string{"garbage", "wrong-id"} {
		a := startFake(t, mode)
		_, _, err := a.Call("echo", nil, 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), errProtocol.Error()) {
			t.Errorf("%s: err = %v, want a protocol violation", mode, err)
		}
	}
	a := startFake(t, "silent")
	_, _, err := a.Call("echo", nil, 500*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Errorf("silent: err = %v, want a timeout", err)
	}
}

func TestStaffToken(t *testing.T) {
	dir := t.TempDir()
	pemPath, jwksPath := filepath.Join(dir, "staff.pem"), filepath.Join(dir, "staff.jwks.json")
	if err := writeStaffKey(pemPath, jwksPath); err != nil {
		t.Fatal(err)
	}
	priv, err := readStaffKey(pemPath)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := mintStaffToken(priv, "iss", "aud", "admin")
	if err != nil {
		t.Fatal(err)
	}
	var jwks struct {
		Keys []struct {
			Kid string `json:"kid"`
			X   string `json:"x"`
		} `json:"keys"`
	}
	raw, _ := os.ReadFile(jwksPath)
	if err := json.Unmarshal(raw, &jwks); err != nil || len(jwks.Keys) != 1 {
		t.Fatalf("jwks = %s", raw)
	}
	pub, _ := base64.RawURLEncoding.DecodeString(jwks.Keys[0].X)
	parts := strings.Split(tok, ".")
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		t.Fatal("the token does not verify against the published key")
	}
	claims, err := jwtClaims(tok)
	if err != nil || claims["iss"] != "iss" || claims["roles"].([]any)[0] != "admin" {
		t.Fatalf("claims = %v %v", claims, err)
	}
	header, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if !strings.Contains(string(header), jwks.Keys[0].Kid) {
		t.Fatalf("header %s does not name kid %s", header, jwks.Keys[0].Kid)
	}
}

func TestLoadStack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stack.env")
	body := "# comment\r\nGATEWAY_URL=http://127.0.0.1:1/\r\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadStack(path); err == nil || !strings.Contains(err.Error(), "CONFIG_URL") {
		t.Fatalf("a stack file without CONFIG_URL loaded: %v", err)
	}
	full := body
	for _, k := range []string{"CONFIG_URL", "PATCH_METRICS_URL", "ECONOMY_INTERNAL_URL", "ECONOMY_GAMESERVER_KEY_FILE",
		"ALLOCATOR_URL", "ALLOCATOR_MATCHMAKER_KEY_FILE", "ALLOCATOR_GAMESERVER_KEY_FILE", "FIXTURES_URL", "PROXY_ADDR",
		"STAFF_KEY_FILE", "STAFF_ISSUER", "STAFF_AUDIENCE", "WORK_DIR"} {
		full += k + "=x\n"
	}
	if err := os.WriteFile(path, []byte(full), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := LoadStack(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Gateway != "http://127.0.0.1:1" || s.Channel != "live" {
		t.Fatalf("stack = %+v", s)
	}
}

func TestMetricValue(t *testing.T) {
	page := []byte("# HELP x\npatch_manifest_requests_total{channel=\"live\",result=\"200\"} 3\n" +
		"patch_manifest_requests_total{channel=\"live\",result=\"304\"} 12\n")
	if v := metricValue(page, `patch_manifest_requests_total{channel="live",result="304"}`); v != 12 {
		t.Fatalf("304 = %v", v)
	}
	if v := metricValue(page, `patch_manifest_requests_total{channel="dev",result="304"}`); v != 0 {
		t.Fatalf("absent series = %v", v)
	}
}

func TestScenarioNamesAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range Scenarios() {
		if seen[s.Name] || s.Run == nil || len(s.Needs) == 0 {
			t.Errorf("scenario %q is duplicated or incomplete", s.Name)
		}
		seen[s.Name] = true
	}
}

func TestRedact(t *testing.T) {
	long := strings.Repeat("a", 120)
	out := string(redact([]byte(`{"t":"` + long + `","s":"short"}`)))
	if strings.Contains(out, long) || !strings.Contains(out, `"short"`) {
		t.Fatalf("redact = %s", out)
	}
}
