package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Scenarios is the suite, in the order it runs.
func Scenarios() []Scenario {
	return []Scenario{
		{Name: "login", Description: "device login: the same device id signs in to the same account; a malformed one is refused", Needs: []string{"login", "me"}, Run: scenarioLogin},
		{Name: "refresh", Description: "refresh rotation: a new refresh token each time, the spent one refused by the server", Needs: []string{"login", "refresh", "me"}, Run: scenarioRefresh},
		{Name: "patch", Description: "manifest per platform view, 304 revalidation, asset download verified by SHA-256", Needs: []string{"manifest", "download"}, Run: scenarioPatch},
		{Name: "resume", Description: "an interrupted download resumes with Range from what it has and verifies the whole file; a wrong partial file never yields a file that does not verify", Needs: []string{"download.resume"}, Run: scenarioResume},
		{Name: "party", Description: "Session party: create, invite, the invite event, accept, leave", Needs: []string{"login", "me", "party.create", "party.invite", "party.accept", "party.get", "party.leave"}, Run: scenarioParty},
		{Name: "matchmaking", Description: "queue a solo player and a two-player party; each player receives the match descriptor and a credential", Needs: []string{"login", "me", "party.create", "party.invite", "party.accept", "match.queue", "match.status", "match.ticket"}, Run: scenarioMatchmaking},
		{Name: "join", Description: "UDP join through the Gameplay Proxy with a ticket; game traffic reaches the server; a reused or forged ticket is refused", Needs: []string{"login", "me", "party.create", "match.queue", "match.status", "match.ticket", "join"}, Run: scenarioJoin},
		{Name: "claim", Description: "economy claim: a reached track step pays once; the same key replays, a new key is refused", Needs: []string{"login", "me", "claim"}, Run: scenarioClaim},
	}
}

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// loginResult is the login and refresh result.
type loginResult struct {
	PlayerID     string `json:"player_id"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// player is one signed-in adapter.
type player struct {
	a     *Adapter
	id    string
	token string
}

// signIn starts an adapter, signs it in with a fresh device id and initialises its profile.
func (t *T) signIn(platform string) player {
	a := t.Client(platform)
	var lr loginResult
	t.OKInto(a, "login", map[string]any{"device_id": DeviceID()}, &lr)
	if lr.PlayerID == "" || lr.AccessToken == "" {
		t.Fatalf("login: player_id and access_token are required in the result")
	}
	var me struct {
		PlayerID string `json:"player_id"`
	}
	t.OKInto(a, "me", nil, &me)
	if me.PlayerID != lr.PlayerID {
		t.Fatalf("me answered player %s, login %s", me.PlayerID, lr.PlayerID)
	}
	return player{a: a, id: lr.PlayerID, token: lr.AccessToken}
}

// gw calls the gateway as a player, outside the SDK, to check server state.
func (t *T) gw(method, path, token string, body any) httpResult {
	res, err := do(method, t.stack.Gateway+path, token, body, nil)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return res
}

func scenarioLogin(t *T) {
	device := DeviceID()
	a := t.Client("windows")
	var first loginResult
	t.OKInto(a, "login", map[string]any{"device_id": device}, &first)
	t.Check(uuidRE.MatchString(first.PlayerID), "login returns the player id as a lower-case UUID (%s)", first.PlayerID)
	claims, err := jwtClaims(first.AccessToken)
	t.Check(err == nil, "the access token is a JWT (%v)", err)
	t.Check(claims["sub"] == first.PlayerID, "the access token's sub is the player id")
	t.Check(len(first.RefreshToken) == 43, "the refresh token is 43 base64url characters (got %d)", len(first.RefreshToken))
	t.Check(first.ExpiresIn > 0, "expires_in is positive (%d)", first.ExpiresIn)

	res := t.gw(http.MethodGet, "/auth/sessions", first.AccessToken, nil)
	t.Check(res.Status == http.StatusOK, "the server accepts the access token on GET /auth/sessions (%s)", res)
	var sessions struct {
		Sessions []struct {
			FamilyID string `json:"family_id"`
			Current  bool   `json:"current"`
		} `json:"sessions"`
	}
	t.Check(res.JSON(&sessions) == nil && len(sessions.Sessions) == 1 && sessions.Sessions[0].Current,
		"the server holds exactly one session for the new account, and it is the current one")

	var me struct {
		PlayerID string `json:"player_id"`
	}
	t.OKInto(a, "me", nil, &me)
	t.Check(me.PlayerID == first.PlayerID, "an authenticated call through the SDK (me) answers the same player")

	b := t.Client("linux")
	var second loginResult
	t.OKInto(b, "login", map[string]any{"device_id": device}, &second)
	t.Check(second.PlayerID == first.PlayerID, "a second install with the same device id signs in to the same account")
	t.Check(second.RefreshToken != first.RefreshToken, "the second sign-in gets its own refresh token")
	res = t.gw(http.MethodGet, "/auth/sessions", second.AccessToken, nil)
	t.Check(res.Status == http.StatusOK && res.JSON(&sessions) == nil && len(sessions.Sessions) == 2,
		"the server now holds two sessions (one per sign-in) for the account (%s)", res)

	c := t.Client("windows")
	other := DeviceID()
	var third loginResult
	t.OKInto(c, "login", map[string]any{"device_id": other}, &third)
	t.Check(third.PlayerID != first.PlayerID, "another device id signs in to another account")

	d := t.Client("windows")
	e := t.Refused(d, "login", map[string]any{"device_id": "too-short"})
	t.Check(e.Code == "invalid_device_id" && e.Status == http.StatusBadRequest,
		"a malformed device id is refused with 400 invalid_device_id (got %s %d)", e.Code, e.Status)
}

func scenarioRefresh(t *T) {
	a := t.Client("windows")
	var l loginResult
	t.OKInto(a, "login", map[string]any{"device_id": DeviceID()}, &l)
	r1 := l.RefreshToken

	var r loginResult
	t.OKInto(a, "refresh", nil, &r)
	r2 := r.RefreshToken
	t.Check(r2 != "" && r2 != r1, "refresh returns a new refresh token")
	first, err := jwtClaims(l.AccessToken)
	if err != nil {
		t.Fatalf("login: the access token is not a JWT: %v", err)
	}
	claims, err := jwtClaims(r.AccessToken)
	t.Check(err == nil && claims["sub"] == l.PlayerID, "the refreshed access token is for the same player")
	t.Check(claims["sid"] != nil && claims["sid"] == first["sid"], "the refresh stays in the sign-in's session (same sid): it rotated, it did not sign in again")

	res := t.gw(http.MethodPost, "/auth/refresh", "", map[string]string{"refresh_token": r1})
	t.Check(res.Status == http.StatusUnauthorized && res.ErrorCode() == "invalid_token",
		"the server refuses the spent refresh token with 401 invalid_token (%s)", res)

	var me struct {
		PlayerID string `json:"player_id"`
	}
	t.OKInto(a, "me", nil, &me)
	t.Check(me.PlayerID == l.PlayerID, "the SDK's authenticated calls work after the rotation")

	var r3 loginResult
	t.OKInto(a, "refresh", nil, &r3)
	t.Check(r3.RefreshToken != "" && r3.RefreshToken != r2 && r3.RefreshToken != r1,
		"a second refresh rotates again: the SDK kept the successor")
	third, err := jwtClaims(r3.AccessToken)
	t.Check(err == nil && third["sid"] == first["sid"], "the session survived the replay of the spent token inside the grace window (same sid)")
	res = t.gw(http.MethodPost, "/auth/refresh", "", map[string]string{"refresh_token": r2})
	t.Check(res.Status == http.StatusUnauthorized && res.ErrorCode() == "invalid_token",
		"the second spent refresh token is refused too (%s)", res)
}

// manifestResult is the manifest result.
type manifestResult struct {
	Status   int    `json:"status"`
	ETag     string `json:"etag"`
	Manifest struct {
		Format    int    `json:"format"`
		Channel   string `json:"channel"`
		ReleaseID int64  `json:"release_id"`
		Platform  string `json:"platform"`
		Assets    []struct {
			Name     string `json:"name"`
			SHA256   string `json:"sha256"`
			Size     int64  `json:"size"`
			Kind     string `json:"kind"`
			Platform string `json:"platform"`
		} `json:"assets"`
	} `json:"manifest"`
}

func (t *T) patchCount(result string) float64 {
	res, err := do(http.MethodGet, t.stack.PatchMetrics+"/metrics", "", nil, nil)
	if err != nil || res.Status != http.StatusOK {
		t.Fatalf("read Patch's metrics: %v %v", res, err)
	}
	return metricValue(res.Body, fmt.Sprintf(`patch_manifest_requests_total{channel="%s",result="%s"}`, t.stack.Channel, result))
}

func scenarioPatch(t *T) {
	rel := t.env.Release
	for _, platform := range []string{"windows", "linux"} {
		a := t.Client(platform)
		ok200 := t.patchCount("200")
		var m manifestResult
		t.OKInto(a, "manifest", nil, &m)
		t.Check(m.Status == http.StatusOK, "[%s] the first manifest check is a 200 (got %d)", platform, m.Status)
		t.Check(t.patchCount("200") >= ok200+1, "[%s] Patch served a 200 manifest", platform)
		t.Check(m.ETag != "", "[%s] the manifest's ETag is reported", platform)
		t.Check(m.Manifest.ReleaseID == rel.ID, "[%s] the manifest is the published release %d (got %d)", platform, rel.ID, m.Manifest.ReleaseID)

		want := map[string]Asset{}
		for _, x := range rel.View(platform) {
			want[x.Name] = x
		}
		got := map[string]bool{}
		for _, x := range m.Manifest.Assets {
			if !strings.HasPrefix(x.Name, "conformance_") {
				continue
			}
			w, ok := want[x.Name]
			t.Check(ok, "[%s] %s is in this platform's view (platform %s)", platform, x.Name, x.Platform)
			t.Check(x.SHA256 == w.SHA256 && x.Size == w.Size, "[%s] %s has the published sha256 and size", platform, x.Name)
			got[x.Name] = true
		}
		var names []string
		for n := range want {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			t.Check(got[n], "[%s] the view holds %s", platform, n)
		}

		ok304 := t.patchCount("304")
		var again manifestResult
		t.OKInto(a, "manifest", nil, &again)
		t.Check(again.Status == http.StatusNotModified, "[%s] the second check revalidates and gets 304 (got %d)", platform, again.Status)
		t.Check(t.patchCount("304") >= ok304+1, "[%s] Patch answered that check with a 304", platform)
		t.Check(again.Manifest.ReleaseID == rel.ID, "[%s] after the 304 the SDK still holds release %d", platform, rel.ID)

		for _, n := range names {
			x := want[n]
			if platform == "linux" && x.Platform == "linux" && t.stack.BlobRoot != "" {
				continue // downloaded below, corrupted first
			}
			var d struct {
				SHA256 string `json:"sha256"`
				Size   int64  `json:"size"`
				Path   string `json:"path"`
			}
			t.OKInto(a, "download", map[string]any{"sha256": x.SHA256, "size": x.Size, "name": x.Name}, &d)
			sum, size := hashFile(t, d.Path)
			t.Check(sum == x.SHA256 && size == x.Size, "[%s] %s downloaded to %s holds the published bytes", platform, x.Name, filepath.Base(d.Path))
		}

		if platform == "linux" && t.stack.BlobRoot != "" {
			x := rel.Asset("conformance_linux")
			path := filepath.Join(t.stack.BlobRoot, "blobs", x.SHA256[0:2], x.SHA256[2:4], x.SHA256)
			orig, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read the blob to corrupt: %v", err)
			}
			bad := append([]byte{}, orig...)
			bad[len(bad)/2] ^= 0xff
			if err := os.WriteFile(path, bad, 0o644); err != nil {
				t.Fatalf("corrupt the blob: %v", err)
			}
			t.Cleanup(func() { _ = os.WriteFile(path, orig, 0o644) })
			e := t.Refused(a, "download", map[string]any{"sha256": x.SHA256, "size": x.Size, "name": x.Name})
			t.Check(e.Code == "hash_mismatch", "[%s] a blob whose bytes do not hash to its name is refused with hash_mismatch (got %s)", platform, e.Code)
			if err := os.WriteFile(path, orig, 0o644); err != nil {
				t.Fatalf("restore the blob: %v", err)
			}
			var d struct {
				Path string `json:"path"`
			}
			t.OKInto(a, "download", map[string]any{"sha256": x.SHA256, "size": x.Size, "name": x.Name}, &d)
			sum, _ := hashFile(t, d.Path)
			t.Check(sum == x.SHA256, "[%s] after the blob is repaired the download succeeds and verifies", platform)
		}
	}
}

// blobCount reads Patch's blob counter for one result ("200", "206").
func (t *T) blobCount(result string) float64 {
	res, err := do(http.MethodGet, t.stack.PatchMetrics+"/metrics", "", nil, nil)
	if err != nil || res.Status != http.StatusOK {
		t.Fatalf("read Patch's metrics: %v %v", res, err)
	}
	return metricValue(res.Body, fmt.Sprintf(`patch_blob_requests_total{result="%s"}`, result))
}

func scenarioResume(t *T) {
	x := t.env.Release.Asset("conformance_common")
	if len(x.Bytes) < 2 {
		t.Fatalf("the release has no conformance_common bytes")
	}
	dir := filepath.Join(t.stack.WorkDir, fmt.Sprintf("resume-%d", time.Now().UnixNano()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("%v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	half := len(x.Bytes) / 2
	args := func(partial string) map[string]any {
		return map[string]any{"sha256": x.SHA256, "size": x.Size, "name": x.Name, "partial": partial}
	}

	// The first half, as an interrupted download leaves it.
	good := filepath.Join(dir, "good.part")
	if err := os.WriteFile(good, x.Bytes[:half], 0o644); err != nil {
		t.Fatalf("%v", err)
	}
	a := t.Client("windows")
	ok206, ok200 := t.blobCount("206"), t.blobCount("200")
	var d struct {
		Path string `json:"path"`
	}
	t.OKInto(a, "download.resume", args(good), &d)
	sum, size := hashFile(t, d.Path)
	t.Check(sum == x.SHA256 && size == x.Size, "the resumed download holds the published bytes (%d bytes)", size)
	t.Check(t.blobCount("206") >= ok206+1, "the SDK asked Patch for the rest with a Range request (a 206)")
	t.Check(t.blobCount("200") == ok200, "the SDK did not download the whole blob again")

	// A partial file whose bytes are not the blob's: the end result must still verify, or be
	// refused with hash_mismatch and leave no file; never a wrong file.
	bad := filepath.Join(dir, "bad.part")
	wrong := append([]byte{}, x.Bytes[:half]...)
	wrong[half/2] ^= 0xff
	if err := os.WriteFile(bad, wrong, 0o644); err != nil {
		t.Fatalf("%v", err)
	}
	b := t.Client("windows")
	raw, e := t.Try(b, "download.resume", args(bad))
	if e != nil {
		t.Check(e.Code == "hash_mismatch", "a corrupt partial file is refused with hash_mismatch (got %s)", e.Code)
	} else {
		var r struct {
			Path string `json:"path"`
		}
		_ = json.Unmarshal(raw, &r)
		sum, _ := hashFile(t, r.Path)
		t.Check(sum == x.SHA256, "after a corrupt partial file the SDK started over and the file verifies")
	}
}

func hashFile(t *T, path string) (string, int64) {
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open the downloaded file %q: %v", path, err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), n
}

// partyView is the party result.
type partyView struct {
	PartyID  string `json:"party_id"`
	LeaderID string `json:"leader_id"`
	Members  []struct {
		PlayerID string `json:"player_id"`
	} `json:"members"`
}

func (p partyView) memberIDs() []string {
	var ids []string
	for _, m := range p.Members {
		ids = append(ids, m.PlayerID)
	}
	sort.Strings(ids)
	return ids
}

func sorted(ids ...string) []string {
	out := append([]string{}, ids...)
	sort.Strings(out)
	return out
}

func sameIDs(a, b []string) bool {
	return strings.Join(a, ",") == strings.Join(b, ",")
}

// formParty makes leader's party and brings each member in by invite. When the adapter has
// events.wait, every member waits for its party.invite event and must find the invite id there.
func (t *T) formParty(leader player, members ...player) partyView {
	var p partyView
	t.OKInto(leader.a, "party.create", nil, &p)
	for _, m := range members {
		var inv struct {
			InviteID string `json:"invite_id"`
		}
		t.OKInto(leader.a, "party.invite", map[string]any{"player_id": m.id}, &inv)
		if inv.InviteID == "" {
			t.Fatalf("party.invite: no invite_id")
		}
		if m.a.Supports("events.wait") {
			var ev struct {
				Type    string `json:"type"`
				Payload struct {
					InviteID string `json:"invite_id"`
					PartyID  string `json:"party_id"`
				} `json:"payload"`
			}
			t.OKInto(m.a, "events.wait", map[string]any{"type": "party.invite", "timeout_ms": 20000}, &ev)
			t.Check(ev.Type == "party.invite" && ev.Payload.InviteID == inv.InviteID && ev.Payload.PartyID == p.PartyID,
				"the invitee's event stream delivers party.invite with the invite and party ids")
		}
		var joined partyView
		t.OKInto(m.a, "party.accept", map[string]any{"invite_id": inv.InviteID}, &joined)
		if joined.PartyID != p.PartyID {
			t.Fatalf("party.accept joined party %s, want %s", joined.PartyID, p.PartyID)
		}
		p = joined
	}
	return p
}

func (t *T) serverParty(token string) (partyView, httpResult) {
	res := t.gw(http.MethodGet, "/api/player/session/party", token, nil)
	var p partyView
	if res.Status == http.StatusOK {
		_ = res.JSON(&p)
	}
	return p, res
}

func scenarioParty(t *T) {
	a := t.signIn("windows")
	b := t.signIn("windows")

	var p partyView
	t.OKInto(a.a, "party.create", nil, &p)
	t.Check(uuidRE.MatchString(p.PartyID), "party.create returns the party id (%s)", p.PartyID)
	t.Check(p.LeaderID == a.id && sameIDs(p.memberIDs(), []string{a.id}), "the creator leads a party of one")
	t.Cleanup(func() { _, _, _ = a.a.Call("party.leave", nil, 10*time.Second) })

	var inv struct {
		InviteID string `json:"invite_id"`
		PartyID  string `json:"party_id"`
	}
	t.OKInto(a.a, "party.invite", map[string]any{"player_id": b.id}, &inv)
	t.Check(inv.InviteID != "" && inv.PartyID == p.PartyID, "party.invite returns an invite for the party")
	if b.a.Supports("events.wait") {
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				InviteID string `json:"invite_id"`
				PartyID  string `json:"party_id"`
				From     string `json:"from_player"`
			} `json:"payload"`
		}
		t.OKInto(b.a, "events.wait", map[string]any{"type": "party.invite", "timeout_ms": 20000}, &ev)
		t.Check(ev.Payload.InviteID == inv.InviteID && ev.Payload.PartyID == p.PartyID,
			"the invitee receives party.invite on its event stream, with the invite and party ids")
	} else {
		t.Logf("the adapter has no events.wait: the invite id is handed over by the runner")
	}

	var joined partyView
	t.OKInto(b.a, "party.accept", map[string]any{"invite_id": inv.InviteID}, &joined)
	t.Check(joined.PartyID == p.PartyID && sameIDs(joined.memberIDs(), sorted(a.id, b.id)), "accepting joins the party: both players are members")
	t.Cleanup(func() { _, _, _ = b.a.Call("party.leave", nil, 10*time.Second) })

	sp, res := t.serverParty(a.token)
	t.Check(res.Status == http.StatusOK && sameIDs(sp.memberIDs(), sorted(a.id, b.id)), "the server's party holds both players (%s)", res)
	var got partyView
	t.OKInto(a.a, "party.get", nil, &got)
	t.Check(sameIDs(got.memberIDs(), sorted(a.id, b.id)), "the leader's SDK reads both members")

	t.OK(b.a, "party.leave", nil)
	sp, res = t.serverParty(a.token)
	t.Check(res.Status == http.StatusOK && sameIDs(sp.memberIDs(), []string{a.id}), "after leave the server's party holds the leader only (%s)", res)
	_, res = t.serverParty(b.token)
	t.Check(res.Status == http.StatusNotFound, "the player who left is in no party (%s)", res)
	t.OK(a.a, "party.leave", nil)
	_, res = t.serverParty(a.token)
	t.Check(res.Status == http.StatusNotFound, "the last member's leave ends the party (%s)", res)
}

// placement is the match.ticket result: the matchmaker's match view with a credential.
type placement struct {
	MatchID    string `json:"match_id"`
	Transport  string `json:"transport"`
	Descriptor struct {
		Transport string `json:"transport"`
		Endpoint  struct {
			Address string `json:"address"`
			Port    int    `json:"port"`
		} `json:"endpoint"`
	} `json:"descriptor"`
	Credential struct {
		Kind      string `json:"kind"`
		Value     string `json:"value"`
		ExpiresAt string `json:"expires_at"`
	} `json:"credential"`
}

// queueAndWait queues the party and waits until every given player's SDK reads in_match with
// one match id. It retries a queue_unavailable answer while the matchmaker loads its rules.
func (t *T) queueAndWait(pool, partyID string, leader player, all ...player) string {
	deadline := time.Now().Add(45 * time.Second)
	for {
		raw, aerr := t.Try(leader.a, "match.queue", map[string]any{"party_id": partyID, "pool_id": pool, "settings": map[string]string{}})
		if aerr == nil {
			var q struct {
				State string `json:"state"`
			}
			_ = json.Unmarshal(raw, &q)
			t.Check(q.State == "queued" || q.State == "in_match", "match.queue queues the party in %s (state %s)", pool, q.State)
			break
		}
		if (aerr.Code == "queue_unavailable" || aerr.Code == "unknown_pool") && time.Now().Before(deadline) {
			time.Sleep(time.Second)
			continue
		}
		t.Fatalf("match.queue: %v", aerr)
	}
	matchID := ""
	for _, p := range all {
		for {
			var st struct {
				State string `json:"state"`
				Match *struct {
					MatchID string `json:"match_id"`
				} `json:"match"`
			}
			t.OKInto(p.a, "match.status", map[string]any{"party_id": partyID}, &st)
			if st.State == "in_match" && st.Match != nil && st.Match.MatchID != "" {
				if matchID == "" {
					matchID = st.Match.MatchID
				}
				t.Check(st.Match.MatchID == matchID, "player %s reads in_match for match %s", p.id[:8], matchID)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the party was not matched within 45 s (state %s)", st.State)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	return matchID
}

// ticket asks for a fresh credential and checks the descriptor against the stack.
func (t *T) ticket(p player, matchID string) (placement, map[string]any) {
	var pl placement
	deadline := time.Now().Add(30 * time.Second)
	for {
		raw, aerr := t.Try(p.a, "match.ticket", nil)
		if aerr == nil {
			if err := json.Unmarshal(raw, &pl); err != nil {
				t.Fatalf("match.ticket: %v", err)
			}
			break
		}
		// A match still being placed reads as 404 no_match until the server is active.
		if aerr.Code == "no_match" && time.Now().Before(deadline) {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		t.Fatalf("match.ticket: %v", aerr)
	}
	t.Check(pl.MatchID == matchID, "the ticket is for match %s", matchID)
	t.Check(pl.Transport == "otomo-udp", "the match runs on otomo-udp (got %q)", pl.Transport)
	ep := net.JoinHostPort(pl.Descriptor.Endpoint.Address, strconv.Itoa(pl.Descriptor.Endpoint.Port))
	t.Check(ep == t.stack.ProxyAddr, "the descriptor's endpoint is the Gameplay Proxy %s (got %s)", t.stack.ProxyAddr, ep)
	t.Check(pl.Credential.Value != "", "the placement carries a credential")
	claims, err := jwtClaims(pl.Credential.Value)
	t.Check(err == nil && claims["sub"] == p.id, "the credential is a ticket for this player (sub)")
	t.Check(claims["alloc"] != nil && strings.HasPrefix(fmt.Sprint(claims["srv"]), "gs-conformance-"), "the ticket names the allocation and a fixture game server (%v)", claims["srv"])
	_, err = time.Parse(time.RFC3339, pl.Credential.ExpiresAt)
	t.Check(err == nil, "credential.expires_at is RFC 3339 (%q)", pl.Credential.ExpiresAt)
	return pl, claims
}

// allocation reads a match's allocation at the Allocator, as the matchmaker does.
func (t *T) allocation(matchID string) (status, serverID, allocationID string) {
	key, err := readKey(t.stack.AllocatorMMKey)
	if err != nil {
		t.Fatalf("%v", err)
	}
	res, err := do(http.MethodGet, t.stack.Allocator+"/internal/matches/"+matchID, key, nil, nil)
	if err != nil || res.Status != http.StatusOK {
		t.Fatalf("read the allocation of match %s: %v %v", matchID, res, err)
	}
	var a struct {
		Status       string `json:"status"`
		ServerID     string `json:"server_id"`
		AllocationID string `json:"allocation_id"`
	}
	if err := res.JSON(&a); err != nil {
		t.Fatalf("%v", err)
	}
	return a.Status, a.ServerID, a.AllocationID
}

// endMatch ends the allocation as its game server would, so the fixture fleet is free again.
func (t *T) endMatch(matchID string) {
	_, srv, alloc := t.allocation(matchID)
	key, err := readKey(t.stack.AllocatorGSKey)
	if err != nil {
		return
	}
	_, _ = do(http.MethodPost, t.stack.Allocator+"/internal/servers/"+srv+"/ended", key, map[string]string{"allocation_id": alloc}, nil)
}

func scenarioMatchmaking(t *T) {
	solo := t.signIn("windows")
	var p partyView
	t.OKInto(solo.a, "party.create", nil, &p)
	t.Cleanup(func() { _, _, _ = solo.a.Call("party.leave", nil, 10*time.Second) })
	m1 := t.queueAndWait(poolSolo, p.PartyID, solo, solo)
	t.Cleanup(func() { t.endMatch(m1) })
	_, c1 := t.ticket(solo, m1)
	status, srv, alloc := t.allocation(m1)
	t.Check(status == "reserved" || status == "active", "the Allocator holds the match on a server (%s)", status)
	t.Check(srv == c1["srv"] && alloc == c1["alloc"], "the ticket's srv and alloc are the Allocator's server and allocation")

	lead := t.signIn("windows")
	mate := t.signIn("linux")
	party := t.formParty(lead, mate)
	t.Cleanup(func() {
		_, _, _ = mate.a.Call("party.leave", nil, 10*time.Second)
		_, _, _ = lead.a.Call("party.leave", nil, 10*time.Second)
	})
	t.Check(sameIDs(party.memberIDs(), sorted(lead.id, mate.id)), "a two-player party is formed")
	m2 := t.queueAndWait(poolDuo, party.PartyID, lead, lead, mate)
	t.Cleanup(func() { t.endMatch(m2) })
	t.Check(m2 != m1, "the party is placed in a match of its own")
	_, cl := t.ticket(lead, m2)
	_, cm := t.ticket(mate, m2)
	t.Check(cl["alloc"] == cm["alloc"] && cl["srv"] == cm["srv"], "both members' tickets name the same allocation and server")
	t.Check(cl["jti"] != cm["jti"], "each member gets a ticket of its own (jti)")
}

func (t *T) datagrams() []datagram {
	res, err := do(http.MethodGet, t.stack.Fixtures+"/datagrams", "", nil, nil)
	if err != nil || res.Status != http.StatusOK {
		t.Fatalf("read the fixture game servers: %v %v", res, err)
	}
	var out []datagram
	if err := res.JSON(&out); err != nil {
		t.Fatalf("%v", err)
	}
	return out
}

func scenarioJoin(t *T) {
	pl := t.signIn("windows")
	var p partyView
	t.OKInto(pl.a, "party.create", nil, &p)
	t.Cleanup(func() { _, _, _ = pl.a.Call("party.leave", nil, 10*time.Second) })
	m := t.queueAndWait(poolSolo, p.PartyID, pl, pl)
	t.Cleanup(func() { t.endMatch(m) })
	tk, claims := t.ticket(pl, m)

	probe := "conformance-probe-" + Nonce()
	var j struct {
		Accepted  bool   `json:"accepted"`
		LocalPort int    `json:"local_port"`
		Echo      string `json:"echo"`
	}
	t.OKInto(pl.a, "join", map[string]any{
		"address": tk.Descriptor.Endpoint.Address, "port": tk.Descriptor.Endpoint.Port,
		"ticket": tk.Credential.Value, "probe": probe,
	}, &j)
	t.Check(j.Accepted, "the proxy accepts the ticket (OTOK)")
	t.Check(j.LocalPort > 0, "the join reports its local port (%d)", j.LocalPort)
	t.Check(j.Echo == "echo:"+probe, "a game datagram sent after OTOK reaches the game server and its answer comes back (%q)", j.Echo)
	found := false
	for _, d := range t.datagrams() {
		if d.Payload == probe {
			found = d.Server == claims["srv"]
		}
	}
	t.Check(found, "the game server the ticket names (%v) received the datagram, unchanged", claims["srv"])

	e := t.Refused(pl.a, "join", map[string]any{
		"address": tk.Descriptor.Endpoint.Address, "port": tk.Descriptor.Endpoint.Port, "ticket": tk.Credential.Value,
	})
	t.Check(e.Code == "join_refused" && reason(e) == 3, "the same ticket from another local port is refused: OTNO 3 reused (got %s %v)", e.Code, e.Details)

	e = t.Refused(pl.a, "join", map[string]any{
		"address": tk.Descriptor.Endpoint.Address, "port": tk.Descriptor.Endpoint.Port, "ticket": "eyJhbGciOiJFZERTQSJ9.e30.c2ln",
	})
	t.Check(e.Code == "join_refused" && reason(e) == 1, "a forged ticket is refused: OTNO 1 invalid (got %s %v)", e.Code, e.Details)
}

func reason(e *AdapterError) int {
	if e.Details == nil {
		return 0
	}
	switch v := e.Details["reason"].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return 0
}

// gold reads the player's gold balance through the gateway.
func (t *T) gold(token string) int64 {
	res := t.gw(http.MethodGet, "/api/player/economy/wallet", token, nil)
	if res.Status != http.StatusOK {
		t.Fatalf("read the wallet: %s", res)
	}
	var w struct {
		Balances []struct {
			Currency string `json:"currency"`
			Balance  int64  `json:"balance"`
		} `json:"balances"`
	}
	if err := res.JSON(&w); err != nil {
		t.Fatalf("%v", err)
	}
	for _, b := range w.Balances {
		if b.Currency == "gold" {
			return b.Balance
		}
	}
	return 0
}

func scenarioClaim(t *T) {
	pl := t.signIn("windows")

	// The economy loads the published track on its next refresh of Config's bundle.
	deadline := time.Now().Add(60 * time.Second)
	for {
		res := t.gw(http.MethodGet, "/api/player/economy/tasks", pl.token, nil)
		if res.Status == http.StatusOK && strings.Contains(string(res.Body), `"`+trackID+`"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the economy did not load the conformance track within 60 s (%s)", res)
		}
		time.Sleep(time.Second)
	}
	before := t.gold(pl.token)

	e := t.Refused(pl.a, "claim", map[string]any{"track_id": trackID, "idempotency_key": "early-" + Nonce()})
	t.Check(e.Code == "not_claimable" && (e.Status == 0 || e.Status == http.StatusConflict),
		"a step not reached yet is refused with 409 not_claimable (got %s %d)", e.Code, e.Status)

	key, err := readKey(t.stack.EconomyGameServerKey)
	if err != nil {
		t.Fatalf("%v", err)
	}
	res, err := do(http.MethodPost, t.stack.EconomyInternal+"/internal/economy/progress", key, map[string]any{
		"player_id": pl.id, "counter": trackCounter, "delta": 1, "key": "conformance-" + Nonce(),
	}, nil)
	if err != nil || res.Status != http.StatusOK {
		t.Fatalf("advance the counter as a game server: %v %v", res, err)
	}
	t.Logf("the game server reported progress: %s", truncate(string(res.Body), 200))

	k := "conformance-" + Nonce()
	var c struct {
		Replayed bool  `json:"replayed"`
		Step     int   `json:"step"`
		Gold     int64 `json:"gold"`
		Balances []struct {
			Currency string `json:"currency"`
			Balance  int64  `json:"balance"`
		} `json:"balances"`
	}
	t.OKInto(pl.a, "claim", map[string]any{"track_id": trackID, "idempotency_key": k}, &c)
	t.Check(!c.Replayed, "the first claim is not a replay")
	t.Check(t.gold(pl.token) == before+rewardGold, "the server paid the step's reward once (%d gold)", rewardGold)
	reported := int64(-1)
	for _, b := range c.Balances {
		if b.Currency == "gold" {
			reported = b.Balance
		}
	}
	t.Check(reported == before+rewardGold, "the claim result reports the new gold balance (%d)", reported)

	var again struct {
		Replayed bool `json:"replayed"`
	}
	t.OKInto(pl.a, "claim", map[string]any{"track_id": trackID, "idempotency_key": k}, &again)
	t.Check(again.Replayed, "the same claim with the same key is answered as a replay")
	t.Check(t.gold(pl.token) == before+rewardGold, "the replay paid nothing more")

	e = t.Refused(pl.a, "claim", map[string]any{"track_id": trackID, "idempotency_key": "conformance-" + Nonce()})
	t.Check(e.Code == "not_claimable", "claiming the same step with a new key is refused with not_claimable (got %s)", e.Code)
	t.Check(t.gold(pl.token) == before+rewardGold, "the refused claim paid nothing")
}
