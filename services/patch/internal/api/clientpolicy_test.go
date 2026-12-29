package api_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/api"
	"github.com/otomo-live/otomo/services/patch/internal/manifest"
)

func policyEntry(t *testing.T, channel string, release int64, minVer string) *manifest.Entry {
	t.Helper()
	body := []byte(`{"created_at":"2026-11-03T09:00:00Z","client_update":{"latest_version":"1.4.2"}}`)
	client, err := manifest.ClientDocument(channel, release, body, minVer)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := manifest.PolicyDocument(channel, release, `"manifest-etag"`, client.Body)
	if err != nil {
		t.Fatal(err)
	}
	return &manifest.Entry{Channel: channel, ReleaseID: release, ETag: `"manifest-etag"`, MinClientVersion: minVer, Client: client, Policy: policy}
}

// policyServer serves ClientPolicy on the real pattern.
func policyServer(t *testing.T, holder *manifest.Holder) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("GET /internal/patch/client/{channel}", api.ClientPolicy(holder))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func policyGet(t *testing.T, url, etag string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// R42's body, derived from the loaded entry.
func TestClientPolicyServesTheLoadedRelease(t *testing.T) {
	e := policyEntry(t, "live", 42, "1.4.0")
	srv := policyServer(t, manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": e})))

	resp := policyGet(t, srv.URL+"/internal/patch/client/live", "")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") != e.Policy.ETag {
		t.Fatalf("status %d, ETag %q", resp.StatusCode, resp.Header.Get("ETag"))
	}
	var got map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"channel": `"live"`, "release_id": `42`, "manifest_etag": `"\"manifest-etag\""`,
		"min_client_version": `"1.4.0"`, "client_update": `{"latest_version":"1.4.2"}`,
	}
	if len(got) != len(want) {
		t.Errorf("body has %d members, want %d: %v", len(got), len(want), got)
	}
	for k, v := range want {
		if string(got[k]) != v {
			t.Errorf("%s = %s, want %s", k, got[k], v)
		}
	}
}

func TestClientPolicyAnswersWhatItHasNot(t *testing.T) {
	set := manifest.NewSet(map[string]*manifest.Entry{"live": policyEntry(t, "live", 42, "1.4.0")})
	srv := policyServer(t, manifest.NewHolder(set))

	if resp := policyGet(t, srv.URL+"/internal/patch/client/staging", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a channel with no release = %d, want 404", resp.StatusCode)
	}
	if resp := policyGet(t, srv.URL+"/internal/patch/client/nope", ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("an unknown channel = %d, want 404", resp.StatusCode)
	}
	for _, wait := range []string{"x", "-1", "26"} {
		if resp := policyGet(t, srv.URL+"/internal/patch/client/live?wait="+wait, ""); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("wait=%s = %d, want 400", wait, resp.StatusCode)
		}
	}

	empty := policyServer(t, &manifest.Holder{})
	if resp := policyGet(t, empty.URL+"/internal/patch/client/live", ""); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("before the first load = %d, want 503", resp.StatusCode)
	}
	none := policyServer(t, nil)
	if resp := policyGet(t, none.URL+"/internal/patch/client/live", ""); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a nil holder = %d, want 503", resp.StatusCode)
	}
}

func TestClientPolicyIsConditional(t *testing.T) {
	e := policyEntry(t, "live", 42, "1.4.0")
	srv := policyServer(t, manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": e})))
	if resp := policyGet(t, srv.URL+"/internal/patch/client/live", e.Policy.ETag); resp.StatusCode != http.StatusNotModified {
		t.Errorf("a matching If-None-Match = %d, want 304", resp.StatusCode)
	}
}

// The long poll: a held request answers the moment Patch loads a new release, well before
// its wait runs out.
func TestClientPolicyWakesOnANewRelease(t *testing.T) {
	old := policyEntry(t, "live", 42, "1.4.0")
	holder := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": old}))
	srv := policyServer(t, holder)

	next := policyEntry(t, "live", 43, "1.5.0")
	go func() {
		time.Sleep(100 * time.Millisecond)
		holder.Publish(manifest.NewSet(map[string]*manifest.Entry{"live": next}))
	}()

	start := time.Now()
	resp := policyGet(t, srv.URL+"/internal/patch/client/live?wait=20", old.Policy.ETag)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") != next.Policy.ETag {
		t.Fatalf("status %d, ETag %q", resp.StatusCode, resp.Header.Get("ETag"))
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the held request took %s", took)
	}
}

// A reload of another channel, or one that changes nothing for this channel, keeps the
// request held until its wait runs out.
func TestClientPolicyStaysHeldThroughAnUnrelatedReload(t *testing.T) {
	e := policyEntry(t, "live", 42, "1.4.0")
	holder := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": e}))
	srv := policyServer(t, holder)

	go func() {
		time.Sleep(100 * time.Millisecond)
		holder.Publish(manifest.NewSet(map[string]*manifest.Entry{
			"live": e, "staging": policyEntry(t, "staging", 7, "1.0.0"),
		}))
	}()

	start := time.Now()
	resp := policyGet(t, srv.URL+"/internal/patch/client/live?wait=1", e.Policy.ETag)
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("status %d, want 304", resp.StatusCode)
	}
	if took := time.Since(start); took < 900*time.Millisecond {
		t.Errorf("released after %s, want the full wait", took)
	}
}

// The listener's ReadTimeout is for a request that answers at once. Left in place it
// cancels a held request, which then answers nothing at all.
func TestClientPolicyOutlivesTheListenersTimeouts(t *testing.T) {
	e := policyEntry(t, "live", 42, "1.4.0")
	holder := manifest.NewHolder(manifest.NewSet(map[string]*manifest.Entry{"live": e}))
	mux := http.NewServeMux()
	mux.Handle("GET /internal/patch/client/{channel}", api.ClientPolicy(holder))
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ReadTimeout = 100 * time.Millisecond
	srv.Config.WriteTimeout = 200 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)

	start := time.Now()
	resp := policyGet(t, srv.URL+"/internal/patch/client/live?wait=1", e.Policy.ETag)
	if resp.StatusCode != http.StatusNotModified {
		t.Errorf("status %d, want 304", resp.StatusCode)
	}
	if took := time.Since(start); took < 900*time.Millisecond {
		t.Errorf("answered after %s, want the full wait", took)
	}
}
