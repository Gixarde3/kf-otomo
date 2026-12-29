package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/otomo-live/otomo/services/patch/internal/manifest"
)

const gatedManifest = `{"channel":"live","client_update":{"action":{"type":"none"},"latest_version":"1.4.2",` +
	`"launcher":"steam","message":{"default":"Update in Steam."},"min_version":{"default":"1.4.0"},` +
	`"steam_appid":null,"store_links":{},"support_url":null},"config":{},"created_at":"2026-10-21T08:00:00Z",` +
	`"format":1,"min_client_version":"1.4.0","packs":[],"release_id":42}`

// clientDocObserver records launcher-document requests.
type clientDocObserver struct {
	observer
	docs []string
}

func (o *clientDocObserver) ClientDocRequest(channel, result string) {
	o.docs = append(o.docs, channel+"/"+result)
}

func entryFor(t *testing.T, channel, manifestBody string) *manifest.Entry {
	t.Helper()
	body, err := manifest.Canonical([]byte(manifestBody))
	if err != nil {
		t.Fatal(err)
	}
	client, err := manifest.ClientDocument(channel, 42, body, "1.4.0")
	if err != nil {
		t.Fatal(err)
	}
	return &manifest.Entry{Channel: channel, ReleaseID: 42, Body: body, ETag: `"m"`, MinClientVersion: "1.4.0", Client: client}
}

// TestClientDocServesTheManifestsBlock covers design/23 UG-2: the launcher document
// carries the same block as the manifest, with an ETag and no-cache, and a matching
// If-None-Match is a 304.
func TestClientDocServesTheManifestsBlock(t *testing.T) {
	obs := &clientDocObserver{}
	h := ClientDoc(holderWith(map[string]*manifest.Entry{"live": entryFor(t, "live", gatedManifest)}), nil, obs)

	rec := serve(t, h, http.MethodGet, "live", "", "")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-cache" || rec.Header().Get("ETag") == "" {
		t.Fatalf("status %d headers %v", rec.Code, rec.Header())
	}
	var doc struct {
		Channel          string          `json:"channel"`
		ReleaseID        int64           `json:"release_id"`
		PublishedAt      string          `json:"published_at"`
		MinClientVersion string          `json:"min_client_version"`
		ClientUpdate     json.RawMessage `json:"client_update"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	var m struct {
		ClientUpdate json.RawMessage `json:"client_update"`
	}
	_ = json.Unmarshal([]byte(gatedManifest), &m)
	if doc.Channel != "live" || doc.ReleaseID != 42 || doc.PublishedAt != "2026-10-21T08:00:00Z" ||
		doc.MinClientVersion != "1.4.0" || !bytes.Equal(doc.ClientUpdate, m.ClientUpdate) {
		t.Fatalf("document = %s", rec.Body)
	}

	again := serve(t, h, http.MethodGet, "live", rec.Header().Get("ETag"), "")
	if again.Code != http.StatusNotModified || again.Body.Len() != 0 {
		t.Fatalf("revalidation = %d", again.Code)
	}
	if len(obs.docs) != 2 || obs.docs[0] != "live/200" || obs.docs[1] != "live/304" {
		t.Fatalf("recorded %v", obs.docs)
	}
}

// A release with no block serves client_update null: no gate.
func TestClientDocWithoutAGateIsNull(t *testing.T) {
	plain := `{"channel":"live","config":{},"created_at":"2026-10-21T08:00:00Z","format":1,"min_client_version":"1.4.0","packs":[],"release_id":42}`
	rec := serve(t, ClientDoc(holderWith(map[string]*manifest.Entry{"live": entryFor(t, "live", plain)}), nil, nil),
		http.MethodGet, "live", "", "")
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"client_update":null`)) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
}

// dev and staging need a staff token, as the manifest does; an unknown channel is 404
// whoever asks.
func TestClientDocStaffOnlyOnDevAndStaging(t *testing.T) {
	verifier, priv := newTestVerifier(t)
	obs := &clientDocObserver{}
	h := ClientDoc(holderWith(map[string]*manifest.Entry{"dev": entryFor(t, "dev", gatedManifest)}), verifier, obs)

	if rec := serve(t, h, http.MethodGet, "dev", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token = %d, want 401", rec.Code)
	}
	if rec := serve(t, h, http.MethodGet, "dev", "", "Bearer "+signTestToken(t, priv, nil)); rec.Code != http.StatusOK {
		t.Fatalf("viewer token = %d, want 200", rec.Code)
	}
	if rec := serve(t, h, http.MethodGet, "qa", "", ""); rec.Code != http.StatusNotFound || errorCode(t, rec) != "not_found" {
		t.Fatalf("unknown channel = %d", rec.Code)
	}
	if rec := serve(t, h, http.MethodGet, "staging", "", "Bearer "+signTestToken(t, priv, nil)); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("a channel with no release loaded = %d, want 503", rec.Code)
	}
	if len(obs.rejected) != 1 {
		t.Fatalf("token rejections recorded = %v", obs.rejected)
	}
}
