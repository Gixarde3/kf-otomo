package gamesrc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadKeyTrimsAndNeverEchoesContents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "k.key")
	if err := os.WriteFile(path, []byte("  s3cret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadKey(path)
	if err != nil || got != "s3cret-key" {
		t.Fatalf("ReadKey = %q, %v", got, err)
	}

	if _, err := ReadKey(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("ReadKey accepted a missing file")
	}
	empty := filepath.Join(t.TempDir(), "empty.key")
	if err := os.WriteFile(empty, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadKey(empty); err == nil {
		t.Error("ReadKey accepted an empty file")
	}
}

func TestAllocatorServersSendsKeyAndDecodes(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		_, _ = w.Write([]byte(`{"servers":[
		  {"server_id":"gs-1","internal_addr":"10.0.0.1:27015","state":"free","transport":"otomo-udp","capacity":8,
		   "players_connected":0,"registered_at":"2026-11-06T10:00:00Z","last_heartbeat":"2026-11-06T10:05:00Z",
		   "build":"1.4.2","config_release":"17","docs_release_id":"42","docs_staged_release_id":null,
		   "reported_at":"2026-11-06T10:05:00Z","future_field":true},
		  {"server_id":"gs-2","internal_addr":"10.0.0.2:27015","state":"busy","transport":"otomo-udp","capacity":8,
		   "players_connected":3,"registered_at":"2026-11-06T10:00:00Z","last_heartbeat":"2026-11-06T10:05:00Z",
		   "build":null,"config_release":null,"docs_release_id":null,"docs_staged_release_id":null,"reported_at":null}]}`))
	}))
	defer srv.Close()

	servers, err := NewAllocator(srv.URL+"/", "KEY", nil, time.Second).Servers(context.Background())
	if err != nil {
		t.Fatalf("Servers: %v", err)
	}
	if gotAuth != "Bearer KEY" || gotPath != "/internal/servers/status" {
		t.Errorf("request = %q %q, want Bearer KEY on /internal/servers/status", gotAuth, gotPath)
	}
	if len(servers) != 2 || *servers[0].DocsReleaseID != "42" || servers[0].DocsStagedReleaseID != nil || servers[1].ReportedAt != nil {
		t.Errorf("servers = %+v", servers)
	}
}

func TestAllocatorErrorsDoNotLeakKeyOrURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	url := srv.URL
	_, err := NewAllocator(url, "TOPSECRET", nil, time.Second).Servers(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("Servers error = %v, want HTTP 403", err)
	}
	srv.Close()
	_, err = NewAllocator(url, "TOPSECRET", nil, time.Second).Servers(context.Background())
	if err == nil {
		t.Fatal("Servers succeeded against a closed server")
	}
	if strings.Contains(err.Error(), "TOPSECRET") || strings.Contains(err.Error(), url) {
		t.Errorf("error %q leaks the key or the URL", err)
	}
}

// patchServer serves Patch's manifest route and records what it was asked.
type patchServer struct {
	*httptest.Server
	gotAuth, gotPath string
	hits             int
}

func newPatchServer(t *testing.T, status int, body string) *patchServer {
	t.Helper()
	p := &patchServer{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.hits++
		p.gotAuth, p.gotPath = r.Header.Get("Authorization"), r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(p.Close)
	return p
}

// The field name is the contract with Patch's client manifest: format, channel,
// release_id, created_at, min_client_version, ...
const manifestBody = `{"format":1,"channel":"staging","release_id":42,"created_at":"2026-11-06T10:00:00Z","min_client_version":"1.0.0","packs":[]}`

func TestPatchHeadReadsReleaseIDFromTheManifestBody(t *testing.T) {
	p := newPatchServer(t, http.StatusOK, manifestBody)
	id, found, err := NewPatch(p.URL, nil, time.Second).Head(context.Background(), "staging", "STAFFTOKEN")
	if err != nil || !found || id != "42" {
		t.Fatalf("Head = %q, %v, %v; want 42", id, found, err)
	}
	if p.gotPath != "/patch/v1/staging/manifest" {
		t.Errorf("path = %q, want /patch/v1/staging/manifest", p.gotPath)
	}
}

func TestPatchHeadForwardsTheCallersTokenForStagingAndDev(t *testing.T) {
	for _, channel := range []string{"dev", "staging"} {
		p := newPatchServer(t, http.StatusOK, manifestBody)
		if _, _, err := NewPatch(p.URL, nil, time.Second).Head(context.Background(), channel, "STAFFTOKEN"); err != nil {
			t.Fatalf("%s: %v", channel, err)
		}
		if p.gotAuth != "Bearer STAFFTOKEN" {
			t.Errorf("%s: Authorization = %q, want the forwarded bearer token", channel, p.gotAuth)
		}
	}
}

func TestPatchHeadReadsLiveWithoutATokenAndDoesNotSendOne(t *testing.T) {
	p := newPatchServer(t, http.StatusOK, manifestBody)
	if _, found, err := NewPatch(p.URL, nil, time.Second).Head(context.Background(), "live", ""); err != nil || !found {
		t.Fatalf("Head(live) = %v, %v", found, err)
	}
	if p.gotAuth != "" {
		t.Errorf("live request carried Authorization %q; live is public", p.gotAuth)
	}

	// Even when the caller has a token, live does not need it, so it is not sent.
	p2 := newPatchServer(t, http.StatusOK, manifestBody)
	if _, _, err := NewPatch(p2.URL, nil, time.Second).Head(context.Background(), "live", "STAFFTOKEN"); err != nil {
		t.Fatal(err)
	}
	if p2.gotAuth != "" {
		t.Errorf("live request carried Authorization %q, want none", p2.gotAuth)
	}
}

func TestPatchHeadWithoutATokenForStagingMakesNoRequest(t *testing.T) {
	p := newPatchServer(t, http.StatusOK, manifestBody)
	_, _, err := NewPatch(p.URL, nil, time.Second).Head(context.Background(), "staging", "")
	if !errors.Is(err, ErrNoToken) {
		t.Fatalf("err = %v, want ErrNoToken", err)
	}
	if p.hits != 0 {
		t.Errorf("Patch was called %d times without a token", p.hits)
	}
}

func TestPatchHeadRefusalIsAStatusError(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusServiceUnavailable} {
		p := newPatchServer(t, status, `{"error":{"code":"x"}}`)
		_, _, err := NewPatch(p.URL, nil, time.Second).Head(context.Background(), "staging", "T")
		var se *StatusError
		if !errors.As(err, &se) || se.Status != status {
			t.Errorf("status %d: err = %v, want a StatusError with that status", status, err)
		}
	}
}

func TestPatchHeadDownIsAnError(t *testing.T) {
	p := newPatchServer(t, http.StatusOK, manifestBody)
	url := p.URL
	p.Close()
	if _, _, err := NewPatch(url, nil, time.Second).Head(context.Background(), "live", ""); err == nil {
		t.Fatal("Head succeeded against a closed server")
	}
}

func TestPatchHeadManifestWithoutAReleaseIDIsNotAHead(t *testing.T) {
	for _, body := range []string{`{"channel":"live"}`, `{"release_id":null}`} {
		p := newPatchServer(t, http.StatusOK, body)
		id, found, err := NewPatch(p.URL, nil, time.Second).Head(context.Background(), "live", "")
		if err != nil || found || id != "" {
			t.Errorf("%s: Head = %q, %v, %v; want not found without error", body, id, found, err)
		}
	}
}

func TestPatchHeadRejectsAnUnknownChannel(t *testing.T) {
	p := newPatchServer(t, http.StatusOK, manifestBody)
	if _, _, err := NewPatch(p.URL, nil, time.Second).Head(context.Background(), "../../etc", "T"); err == nil || p.hits != 0 {
		t.Fatalf("err = %v, hits = %d; want an error and no request", err, p.hits)
	}
}

func TestPatchErrorsAndLogsNeverCarryTheToken(t *testing.T) {
	const token = "SUPERSECRETSTAFFTOKEN"
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	p := newPatchServer(t, http.StatusUnauthorized, `{}`)
	url := p.URL
	_, _, err := NewPatch(url, nil, time.Second).Head(context.Background(), "staging", token)
	p.Close()
	_, _, err2 := NewPatch(url, nil, time.Second).Head(context.Background(), "staging", token)
	for _, e := range []error{err, err2} {
		if e == nil {
			t.Fatal("expected an error")
		}
		if strings.Contains(e.Error(), token) || strings.Contains(e.Error(), url) {
			t.Errorf("error %q leaks the token or the URL", e)
		}
	}
	if strings.Contains(logs.String(), token) {
		t.Errorf("log output leaks the token: %s", logs.String())
	}
}

func TestPatchHeadNonNumericReleaseIDIsAnError(t *testing.T) {
	p := newPatchServer(t, http.StatusOK, `{"release_id":"abc"}`)
	if _, _, err := NewPatch(p.URL, nil, time.Second).Head(context.Background(), "live", ""); err == nil {
		t.Fatal("Head accepted a non-numeric release_id")
	}
}
