package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// The names the suite publishes and the SDK must find. They are fixed so a transcript reads the
// same on every run; the bytes are random, so every run is a new release with new digests.
const (
	trackID      = "conformance_track"
	trackCounter = "conformance_wins"
	rewardClass  = "conformance.reward"
	rewardGold   = 100
	poolSolo     = "conformance_solo"
	poolDuo      = "conformance_duo"
)

// Asset is one asset of the published release.
type Asset struct {
	Name     string
	Platform string
	Kind     string
	SHA256   string
	Size     int64
	Bytes    []byte
}

// Release is what Prepare published.
type Release struct {
	ID     int64
	Assets []Asset
}

// View returns the assets platform p's manifest view must hold: p's own and "any"'s.
func (r *Release) View(p string) []Asset {
	var out []Asset
	for _, a := range r.Assets {
		if a.Platform == "any" || a.Platform == p {
			out = append(out, a)
		}
	}
	return out
}

// Asset returns the asset named n.
func (r *Release) Asset(n string) Asset {
	for _, a := range r.Assets {
		if a.Name == n {
			return a
		}
	}
	return Asset{}
}

// staff is a small client of Config's staff API.
type staff struct {
	base  string
	token string
	log   io.Writer
}

func (s staff) call(method, path string, body any, want ...int) (httpResult, error) {
	res, err := do(method, s.base+path, s.token, body, nil)
	if err != nil {
		return res, err
	}
	for _, w := range want {
		if res.Status == w {
			return res, nil
		}
	}
	return res, fmt.Errorf("%s %s: %s", method, path, res)
}

// Prepare publishes one release on the stack's channel holding everything the scenarios need:
// three assets (one for every platform, one for windows, one for linux), the matchmaking pools,
// and an economy track whose first step pays a reward class. Every other namespace's latest
// version is carried along, so the release changes nothing else. It then waits until Patch
// serves the release through the gateway.
func Prepare(stack *Stack, logw io.Writer) (*Release, error) {
	priv, err := readStaffKey(stack.StaffKey)
	if err != nil {
		return nil, err
	}
	tok, err := mintStaffToken(priv, stack.StaffIssuer, stack.StaffAudience, "admin")
	if err != nil {
		return nil, err
	}
	s := staff{base: stack.ConfigAdmin, token: tok, log: logw}
	rel := &Release{}

	// Assets. Random bytes of a few sizes, one of them over 64 KiB so a download is more than
	// one read.
	for _, spec := range []struct {
		name, platform string
		size           int
	}{{"conformance_common", "any", 200 * 1024}, {"conformance_windows", "windows", 3000}, {"conformance_linux", "linux", 5000}} {
		b := make([]byte, spec.size)
		_, _ = rand.Read(b)
		sum := sha256.Sum256(b)
		a := Asset{Name: spec.name, Platform: spec.platform, Kind: "conformance-data", SHA256: hex.EncodeToString(sum[:]), Size: int64(len(b)), Bytes: b}
		q := url.Values{"name": {a.Name}, "platform": {a.Platform}, "kind": {a.Kind}}
		res, err := s.call(http.MethodPost, "/api/admin/config/assets?"+q.Encode(), b, http.StatusCreated, http.StatusOK)
		if err != nil {
			return nil, fmt.Errorf("upload %s: %w", a.Name, err)
		}
		var up struct {
			SHA256 string `json:"sha256"`
		}
		if err := res.JSON(&up); err != nil {
			return nil, err
		}
		if up.SHA256 != a.SHA256 {
			return nil, fmt.Errorf("upload %s: Config says sha256 %s, the bytes hash to %s", a.Name, up.SHA256, a.SHA256)
		}
		rel.Assets = append(rel.Assets, a)
		fmt.Fprintf(logw, "  uploaded %s (%s, %d bytes, %s)\n", a.Name, a.Platform, a.Size, a.SHA256[:12])
	}

	// The namespaces the scenarios depend on.
	if err := ensureNamespace(s, "economy.tasks", "server", "Conformance suite: the track the economy claim scenario claims."); err != nil {
		return nil, err
	}
	if err := editDraft(s, "economy.rules", func(doc map[string]any) {
		classes, _ := doc["classes"].(map[string]any)
		if classes == nil {
			classes = map[string]any{}
		}
		classes[rewardClass] = []any{map[string]any{"currency": "gold", "amount": rewardGold}}
		doc["classes"] = classes
		cur, _ := doc["currencies"].([]any)
		has := false
		for _, c := range cur {
			has = has || c == "gold"
		}
		if !has {
			doc["currencies"] = append(cur, "gold")
		}
	}); err != nil {
		return nil, err
	}
	if err := editDraft(s, "economy.tasks", func(doc map[string]any) {
		tracks, _ := doc["tracks"].([]any)
		var keep []any
		for _, tr := range tracks {
			if m, ok := tr.(map[string]any); ok && m["id"] == trackID {
				continue
			}
			keep = append(keep, tr)
		}
		keep = append(keep, map[string]any{
			"id": trackID, "counter": trackCounter, "term": map[string]any{"kind": "lifetime"},
			"steps": []any{map[string]any{"target": 1, "class": rewardClass}},
		})
		doc["tracks"] = keep
		if _, ok := doc["facts"]; !ok {
			doc["facts"] = map[string]any{}
		}
	}); err != nil {
		return nil, err
	}
	if err := editDraft(s, "matchmaking.rules", func(doc map[string]any) {
		pools, _ := doc["pools"].(map[string]any)
		if pools == nil {
			pools = map[string]any{}
		}
		queue := map[string]any{"expand_after_seconds": 0, "max_wait_seconds": 120, "expand_to": []any{}}
		pools[poolSolo] = map[string]any{"match_size": 1, "party_max_size": 1, "lobby": map[string]any{}, "transport": "otomo-udp", "queue": queue}
		pools[poolDuo] = map[string]any{"match_size": 2, "party_max_size": 2, "lobby": map[string]any{}, "transport": "otomo-udp", "queue": queue}
		doc["pools"] = pools
		if _, ok := doc["default_pool"]; !ok {
			doc["default_pool"] = poolSolo
		}
	}); err != nil {
		return nil, err
	}

	// Every namespace's latest version, after a version of each draft that has none yet.
	res, err := s.call(http.MethodGet, "/api/admin/config/namespaces", nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	var nsList struct {
		Namespaces []struct {
			Name          string `json:"name"`
			LatestVersion int    `json:"latest_version"`
			Archived      bool   `json:"archived"`
		} `json:"namespaces"`
	}
	if err := res.JSON(&nsList); err != nil {
		return nil, err
	}
	var versions []map[string]any
	for _, ns := range nsList.Namespaces {
		if ns.Archived {
			continue
		}
		v := ns.LatestVersion
		if v == 0 {
			if v, err = snapshot(s, ns.Name); err != nil {
				return nil, err
			}
		}
		versions = append(versions, map[string]any{"namespace": ns.Name, "version": v})
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i]["namespace"].(string) < versions[j]["namespace"].(string) })

	head, err := channelHead(s, stack.Channel)
	if err != nil {
		return nil, err
	}
	var assets []map[string]string
	for _, a := range rel.Assets {
		assets = append(assets, map[string]string{"sha256": a.SHA256})
	}
	// The suite's release replaces the channel's content and publishes no update gate on
	// purpose. Config refuses that on a head with a gate until the body confirms it
	// (422 removals_unconfirmed), so the refusal is answered by sending the confirmation;
	// a Config that predates the guard never asks, and would refuse the unknown member.
	body := map[string]any{
		"base_release_id": head, "versions": versions, "assets": assets, "min_client_version": "0.0.0", "message": "conformance suite " + Nonce(),
	}
	path := "/api/admin/config/channels/" + stack.Channel + "/releases"
	res, err = s.call(http.MethodPost, path, body, http.StatusCreated, http.StatusOK, http.StatusUnprocessableEntity)
	if err == nil && res.Status == http.StatusUnprocessableEntity {
		if !strings.Contains(string(res.Body), `"removals_unconfirmed"`) {
			return nil, fmt.Errorf("publish: %s", res)
		}
		body["confirm_removals"] = true
		res, err = s.call(http.MethodPost, path, body, http.StatusCreated, http.StatusOK)
	}
	if err != nil {
		return nil, fmt.Errorf("publish: %w", err)
	}
	var pub struct {
		ReleaseID int64 `json:"release_id"`
	}
	if err := res.JSON(&pub); err != nil {
		return nil, err
	}
	rel.ID = pub.ReleaseID
	fmt.Fprintf(logw, "  published release %d on %s (base %d, %d namespaces, %d assets)\n", rel.ID, stack.Channel, head, len(versions), len(assets))

	// Patch picks a release up from Config's notification or its poll; wait until the public
	// manifest names it.
	base := stack.Gateway
	if stack.PatchURL != "" {
		base = stack.PatchURL
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		res, err := do(http.MethodGet, base+"/patch/v1/"+stack.Channel+"/manifest", "", nil, nil)
		if err == nil && res.Status == http.StatusOK {
			var m struct {
				ReleaseID int64 `json:"release_id"`
			}
			if json.Unmarshal(res.Body, &m) == nil && m.ReleaseID == rel.ID {
				break
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("Patch did not serve release %d within 60 s (last: %v %v)", rel.ID, res, err)
		}
		time.Sleep(300 * time.Millisecond)
	}
	fmt.Fprintf(logw, "  Patch serves release %d\n", rel.ID)
	return rel, nil
}

// ensureNamespace creates a namespace unless it exists.
func ensureNamespace(s staff, name, audience, description string) error {
	res, err := do(http.MethodGet, s.base+"/api/admin/config/namespaces/"+name+"/draft", s.token, nil, nil)
	if err != nil {
		return err
	}
	if res.Status == http.StatusOK {
		return nil
	}
	_, err = s.call(http.MethodPost, "/api/admin/config/namespaces", map[string]string{
		"name": name, "audience": audience, "description": description,
	}, http.StatusCreated, http.StatusOK)
	return err
}

// editDraft reads a namespace's draft, applies edit, saves it and snapshots a version.
func editDraft(s staff, ns string, edit func(map[string]any)) error {
	res, err := s.call(http.MethodGet, "/api/admin/config/namespaces/"+ns+"/draft", nil, http.StatusOK)
	if err != nil {
		return err
	}
	var draft struct {
		Document json.RawMessage `json:"document"`
		Revision int             `json:"revision"`
	}
	if err := res.JSON(&draft); err != nil {
		return err
	}
	doc := map[string]any{}
	if len(draft.Document) > 0 && string(draft.Document) != "null" {
		if err := json.Unmarshal(draft.Document, &doc); err != nil {
			return fmt.Errorf("%s draft: %w", ns, err)
		}
	}
	edit(doc)
	res, err = s.call(http.MethodPut, "/api/admin/config/namespaces/"+ns+"/draft",
		map[string]any{"document": doc, "revision": draft.Revision}, http.StatusOK)
	if err != nil {
		return err
	}
	var saved struct {
		Revision int `json:"revision"`
	}
	if err := res.JSON(&saved); err != nil {
		return err
	}
	res, err = s.call(http.MethodPost, "/api/admin/config/namespaces/"+ns+"/versions",
		map[string]any{"message": "conformance suite", "revision": saved.Revision}, http.StatusCreated, http.StatusOK)
	if err != nil && res.Status == http.StatusConflict && res.ErrorCode() == "no_changes" {
		return nil // an earlier run left exactly this document as the latest version
	}
	return err
}

// snapshot makes a version of a namespace's current draft and returns its number.
func snapshot(s staff, ns string) (int, error) {
	res, err := s.call(http.MethodGet, "/api/admin/config/namespaces/"+ns+"/draft", nil, http.StatusOK)
	if err != nil {
		return 0, err
	}
	var draft struct {
		Revision int `json:"revision"`
	}
	if err := res.JSON(&draft); err != nil {
		return 0, err
	}
	res, err = s.call(http.MethodPost, "/api/admin/config/namespaces/"+ns+"/versions",
		map[string]any{"message": "conformance suite", "revision": draft.Revision}, http.StatusCreated, http.StatusOK)
	if err != nil {
		return 0, err
	}
	var v struct {
		Version int `json:"version"`
	}
	if err := res.JSON(&v); err != nil {
		return 0, err
	}
	return v.Version, nil
}

// channelHead returns the channel's current release id.
func channelHead(s staff, channel string) (int64, error) {
	res, err := s.call(http.MethodGet, "/api/admin/config/channels/"+channel+"/releases", nil, http.StatusOK)
	if err != nil {
		return 0, err
	}
	var list struct {
		Releases []struct {
			ReleaseID int64 `json:"release_id"`
		} `json:"releases"`
	}
	if err := res.JSON(&list); err != nil {
		return 0, err
	}
	var head int64
	for _, r := range list.Releases {
		if r.ReleaseID > head {
			head = r.ReleaseID
		}
	}
	if head == 0 {
		return 0, fmt.Errorf("channel %s has no release", channel)
	}
	return head, nil
}
