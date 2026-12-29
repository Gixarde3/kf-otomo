package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// Stack is the running otomo stack the suite drives: the public base URL an SDK talks to, and
// the operator-side doors the runner uses to set up a scenario and to check what it did. Every
// value comes from a stack file of KEY=VALUE lines (ci/conformance/run-local.sh writes one).
type Stack struct {
	// Gateway is the player base URL handed to the adapter, e.g. http://127.0.0.1:18650.
	Gateway string
	// ConfigAdmin is Config's staff API (the service's own listener).
	ConfigAdmin string
	// PatchURL is Patch's own listener, read while the gateway may not be up yet.
	PatchURL string
	// PatchMetrics is Patch's metrics listener, read to see which manifest answers it gave.
	PatchMetrics string
	// EconomyInternal is Economy's internal listener; EconomyGameServerKey the game-server key.
	EconomyInternal      string
	EconomyGameServerKey string
	// Allocator is the Allocator's listener; the two keys are its matchmaker and game-server roles.
	Allocator      string
	AllocatorMMKey string
	AllocatorGSKey string
	// Fixtures is the fixture process's control listener (fake game servers).
	Fixtures string
	// ProxyAddr is the Gameplay Proxy's public UDP address, host:port.
	ProxyAddr string
	// StaffKey signs the staff tokens Config and Patch accept, with StaffIssuer and StaffAudience.
	StaffKey      string
	StaffIssuer   string
	StaffAudience string
	// BlobRoot is Config's blob root, shared with Patch, for the corrupted-blob check. Empty
	// skips that check.
	BlobRoot string
	// Channel is the content channel the suite publishes to and the SDK reads (live).
	Channel string
	// WorkDir is a scratch directory for adapter data directories.
	WorkDir string
}

// LoadStack reads a stack file.
func LoadStack(path string) (*Stack, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	kv := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(strings.TrimSuffix(sc.Text(), "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s: %q is not KEY=VALUE", path, line)
		}
		kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	s := &Stack{
		Gateway:              strings.TrimRight(kv["GATEWAY_URL"], "/"),
		ConfigAdmin:          strings.TrimRight(kv["CONFIG_URL"], "/"),
		PatchURL:             strings.TrimRight(kv["PATCH_URL"], "/"),
		PatchMetrics:         strings.TrimRight(kv["PATCH_METRICS_URL"], "/"),
		EconomyInternal:      strings.TrimRight(kv["ECONOMY_INTERNAL_URL"], "/"),
		EconomyGameServerKey: kv["ECONOMY_GAMESERVER_KEY_FILE"],
		Allocator:            strings.TrimRight(kv["ALLOCATOR_URL"], "/"),
		AllocatorMMKey:       kv["ALLOCATOR_MATCHMAKER_KEY_FILE"],
		AllocatorGSKey:       kv["ALLOCATOR_GAMESERVER_KEY_FILE"],
		Fixtures:             strings.TrimRight(kv["FIXTURES_URL"], "/"),
		ProxyAddr:            kv["PROXY_ADDR"],
		StaffKey:             kv["STAFF_KEY_FILE"],
		StaffIssuer:          kv["STAFF_ISSUER"],
		StaffAudience:        kv["STAFF_AUDIENCE"],
		BlobRoot:             kv["BLOB_ROOT"],
		Channel:              kv["CHANNEL"],
		WorkDir:              kv["WORK_DIR"],
	}
	if s.Channel == "" {
		s.Channel = "live"
	}
	var missing []string
	for name, v := range map[string]string{
		"GATEWAY_URL": s.Gateway, "CONFIG_URL": s.ConfigAdmin, "PATCH_METRICS_URL": s.PatchMetrics,
		"ECONOMY_INTERNAL_URL": s.EconomyInternal, "ECONOMY_GAMESERVER_KEY_FILE": s.EconomyGameServerKey,
		"ALLOCATOR_URL": s.Allocator, "ALLOCATOR_MATCHMAKER_KEY_FILE": s.AllocatorMMKey,
		"ALLOCATOR_GAMESERVER_KEY_FILE": s.AllocatorGSKey, "FIXTURES_URL": s.Fixtures, "PROXY_ADDR": s.ProxyAddr,
		"STAFF_KEY_FILE": s.StaffKey, "STAFF_ISSUER": s.StaffIssuer, "STAFF_AUDIENCE": s.StaffAudience, "WORK_DIR": s.WorkDir,
	} {
		if v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%s: missing %s", path, strings.Join(missing, ", "))
	}
	return s, nil
}

// httpResult is one HTTP exchange the runner made itself.
type httpResult struct {
	Status int
	Header http.Header
	Body   []byte
}

// JSON decodes the body into v.
func (r httpResult) JSON(v any) error {
	if err := json.Unmarshal(r.Body, v); err != nil {
		return fmt.Errorf("HTTP %d body is not the JSON expected: %v (%s)", r.Status, err, truncate(string(r.Body), 300))
	}
	return nil
}

// ErrorCode is error.code of an error envelope, or "".
func (r httpResult) ErrorCode() string {
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(r.Body, &env)
	return env.Error.Code
}

func (r httpResult) String() string {
	return fmt.Sprintf("HTTP %d %s", r.Status, truncate(strings.TrimSpace(string(r.Body)), 300))
}

var httpClient = &http.Client{Timeout: 20 * time.Second}

// do sends one request. body may be nil, a []byte (sent as is) or any value (sent as JSON).
func do(method, url, bearer string, body any, headers map[string]string) (httpResult, error) {
	var rd io.Reader
	contentType := ""
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
		contentType = "application/octet-stream"
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return httpResult{}, err
		}
		rd = bytes.NewReader(raw)
		contentType = "application/json"
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		return httpResult{}, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("X-Otomo-Client-Version", "1.0.0")
	req.Header.Set("X-Otomo-Platform", "other")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return httpResult{}, fmt.Errorf("%s %s: %w", method, url, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		return httpResult{}, fmt.Errorf("%s %s: read body: %w", method, url, err)
	}
	return httpResult{Status: resp.StatusCode, Header: resp.Header, Body: out}, nil
}

// readKey reads a service key file (one line, trimmed).
func readKey(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	k := strings.TrimSpace(string(b))
	if k == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return k, nil
}

// metricValue reads one sample from a Prometheus text page, 0 when absent. name is the full
// series as printed, labels included, e.g. patch_manifest_requests_total{channel="live",result="304"}.
func metricValue(page []byte, series string) float64 {
	for _, line := range strings.Split(string(page), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, series+" ") {
			continue
		}
		var v float64
		if _, err := fmt.Sscanf(strings.TrimSpace(strings.TrimPrefix(line, series)), "%g", &v); err == nil {
			return v
		}
	}
	return 0
}

// longString matches a JSON string value long enough to be a token, for the transcript.
var longString = regexp.MustCompile(`"([A-Za-z0-9_\-.]{40})[A-Za-z0-9_\-.]{60,}"`)

// redact shortens token-length strings in a transcript line, so the log stays readable.
func redact(line []byte) []byte {
	return longString.ReplaceAll(line, []byte(`"$1..."`))
}
