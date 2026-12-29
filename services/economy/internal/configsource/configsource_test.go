package configsource

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/otomo-live/otomo/services/economy/internal/metrics"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// bundle builds the artefact Config serves: a gzipped tar with a manifest and one member per
// namespace. It is written by the test rather than read from a fixture so the shape it asserts is
// the shape this package parses, and a change to either shows up here.
func bundle(t *testing.T, docs map[string]string, release string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	write := func(name, body string) {
		if err := tw.WriteHeader(&tar.Header{
			Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	write("manifest.json", `{"format":1,"release_id":`+release+`,"channel":"staging","entries":[]}`)
	for ns, body := range docs {
		write("config/"+ns+".json", body)
	}
	// A namespace this service does not read, to prove it is skipped rather than required.
	write("config/other.thing.json", `{"anything":true}`)

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

const goodRulesDoc = `{
  "currencies": ["coin"],
  "items": [{"id": "item:1", "stackable": false}],
  "classes": {"milestone.b": [{"item": "item:1", "amount": 1}]},
  "ceilings": []
}`

const goodShopDoc = `{"offers":[{"id":"a","cost":[{"currency":"coin","amount":1}],
  "grants":[{"item":"item:1","amount":1}],"limit":{"count":0},"window":{}}]}`

// newClient builds a client against srv, with a key file written and a holder to fill.
func newClient(t *testing.T, srv *httptest.Server) (*Client, *Holder) {
	t.Helper()
	keyPath := filepath.Join(t.TempDir(), "config_service.key")
	if err := os.WriteFile(keyPath, []byte("  c2VydmljZS1rZXktZm9yLXRlc3RzLW9ubHktMzJieXRlcw==\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	holder := &Holder{}
	client, err := New(srv.URL, "staging", keyPath, holder, slog.New(slog.NewTextHandler(io.Discard, nil)), metrics.New())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return client, holder
}

// TestRefreshLoadsTheBundle: one fetch gives the service a validated rule set and the release it
// came from, and the key is presented.
func TestRefreshLoadsTheBundle(t *testing.T) {
	var gotAuth, gotPath atomic.Value
	body := bundle(t, map[string]string{
		rules.NamespaceRules: goodRulesDoc,
		rules.NamespaceShop:  goodShopDoc,
	}, "42")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		gotPath.Store(r.URL.Path)
		w.Header().Set("ETag", `"42-abc"`)
		w.Header().Set("X-Otomo-Release", "42")
		w.Header().Set("Content-Type", "application/gzip")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	client, holder := newClient(t, srv)
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	if got := gotPath.Load(); got != "/internal/config/channels/staging/bundle" {
		t.Errorf("requested %v, want the channel bundle route", got)
	}
	if got, _ := gotAuth.Load().(string); !strings.HasPrefix(got, "Bearer ") {
		t.Errorf("Authorization = %q, want a bearer key", got)
	}

	set := holder.Set()
	if set == nil {
		t.Fatal("the holder is empty")
	}
	if set.Release() != "42" || set.Source() != "config" {
		t.Errorf("release = %q source = %q, want 42/config", set.Release(), set.Source())
	}
	if len(set.Currencies()) != 1 || !set.Known("coin") {
		t.Errorf("currencies = %v, want coin", set.Currencies())
	}
	if _, ok := set.Item("item:1"); !ok {
		t.Error("the item catalogue did not load")
	}
	if _, ok := set.Offer("a"); !ok {
		t.Error("the shop document did not load")
	}
}

// TestRefreshSendsTheETagAndTreats304AsUnchanged: the steady state is a 304, and it must not count
// as a failure or replace the live set.
func TestRefreshSendsTheETagAndTreats304AsUnchanged(t *testing.T) {
	body := bundle(t, map[string]string{rules.NamespaceRules: goodRulesDoc}, "7")
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.Header.Get("If-None-Match") == `"7-xyz"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"7-xyz"`)
		w.Header().Set("X-Otomo-Release", "7")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	client, holder := newClient(t, srv)
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	first := holder.Set()
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("second refresh: %v", err)
	}
	if holder.Set() != first {
		t.Error("a 304 replaced the rule set")
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Errorf("%d requests, want 2", calls)
	}
}

// TestRefreshKeepsTheLastGoodSet: a malformed release must not take a working economy down. The
// previous set stays in force and the error is returned so the caller can log it and count it.
func TestRefreshKeepsTheLastGoodSet(t *testing.T) {
	good := bundle(t, map[string]string{rules.NamespaceRules: goodRulesDoc}, "1")
	bad := bundle(t, map[string]string{rules.NamespaceRules: `{"currencies":[],"classes":{}}`}, "2")
	var which atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Otomo-Release", "1")
		if which.Add(1) == 1 {
			_, _ = w.Write(good)
			return
		}
		w.Header().Set("X-Otomo-Release", "2")
		// A fresh ETag, so the second request is a real fetch rather than a 304.
		w.Header().Set("ETag", `"2"`)
		_, _ = w.Write(bad)
	}))
	defer srv.Close()

	client, holder := newClient(t, srv)
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	first := holder.Set()
	err := client.Refresh(context.Background())
	if err == nil {
		t.Fatal("a release with no currencies was accepted")
	}
	if !strings.Contains(err.Error(), "no currencies") {
		t.Errorf("error = %v, want it to name the problem", err)
	}
	if holder.Set() != first {
		t.Error("the last good rule set was replaced by a broken one")
	}
}

// TestRefreshRefusesAKeyMismatch: a 401 or 403 is a deployment fault and has to be reported as one,
// not as an empty bundle.
func TestRefreshRefusesAKeyMismatch(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))
		client, holder := newClient(t, srv)
		err := client.Refresh(context.Background())
		srv.Close()
		if err == nil {
			t.Fatalf("%d: Refresh accepted the answer", status)
		}
		if !strings.Contains(err.Error(), "service key") {
			t.Errorf("%d: error = %v, want it to name the key", status, err)
		}
		if holder.Set() != nil {
			t.Errorf("%d: a rule set was stored from a refused response", status)
		}
	}
}

// TestNewRefusesAMissingKey: the key is read at start-up, so a container with an unmounted secret
// dies immediately instead of answering 401 to every refresh for a day.
func TestNewRefusesAMissingKey(t *testing.T) {
	holder := &Holder{}
	if _, err := New("http://config:8081", "staging", filepath.Join(t.TempDir(), "absent.key"), holder,
		slog.New(slog.NewTextHandler(io.Discard, nil)), nil); err == nil {
		t.Fatal("New accepted a missing key file")
	}
}

// TestRefreshRefusesABundleWithNoneOfOurNamespaces: an empty or unrelated bundle is a release that
// forgot to include the economy, and answering it with an empty rule set would be a silent outage.
func TestRefreshRefusesABundleWithNoneOfOurNamespaces(t *testing.T) {
	body := bundle(t, map[string]string{"game.other": `{}`}, "9")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Otomo-Release", "9")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	client, holder := newClient(t, srv)
	err := client.Refresh(context.Background())
	if err == nil {
		t.Fatal("a bundle with none of the economy's namespaces was accepted")
	}
	if holder.Set() != nil {
		t.Error("a rule set was stored from a bundle that carried none of its documents")
	}
}
