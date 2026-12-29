package api

// names.unique and GET /names/check through the real handlers, the real store on Postgres,
// and Valkey for the rate limiter. They reuse the invitation tests' schema and environment.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var nameTestSeq atomic.Int64

// freeName returns a name no other test in the schema uses.
func freeName() string {
	return fmt.Sprintf("N%d_%d", time.Now().UnixNano()%1e9, nameTestSeq.Add(1))
}

// newNamesEnv is the invitation tests' environment with the profile store wired in. It is set
// once, before any request, so parallel requests never write the handler.
func newNamesEnv(t *testing.T) *inviteEnv {
	t.Helper()
	e := newInviteEnv(t)
	e.h.Profiles = e.db
	// No cooldown unless a test asks for one, so a test can rename the same player twice.
	e.policy.Names.RenameCooldownHours = 0
	return e
}

func (e *inviteEnv) rename(player, name string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.call(player, http.MethodPatch, "/me", fmt.Sprintf(`{"display_name":%q}`, name))
}

type nameCheckBody struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason"`
}

func (e *inviteEnv) checkName(player, name string) nameCheckBody {
	e.t.Helper()
	rec := e.checkNameRaw(player, name)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET /names/check?name=%s = %d %s", name, rec.Code, rec.Body)
	}
	var b nameCheckBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *inviteEnv) checkNameRaw(player, name string) *httptest.ResponseRecorder {
	return e.callPattern(player, http.MethodGet, "/names/check", "/names/check?name="+urlEscape(name), "")
}

func urlEscape(s string) string {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	q := r.URL.Query()
	q.Set("n", s)
	return strings.TrimPrefix(q.Encode(), "n=")
}

func TestNamesUniqueOffKeepsDuplicates(t *testing.T) {
	e := newNamesEnv(t)
	a, b := e.player(), e.player()
	name := freeName()
	e.expect(e.rename(a, name), http.StatusOK, "")
	e.expect(e.rename(b, name), http.StatusOK, "")
	e.policy.Names.Unique = false
	if got := e.checkName(a, strings.ToLower(name)); !got.Available {
		t.Errorf("check with unique off = %+v, want available", got)
	}
}

func TestNamesUniqueRefusesWith409(t *testing.T) {
	e := newNamesEnv(t)
	e.policy.Names.Unique = true
	holder, other := e.player(), e.player()
	name := freeName()
	e.expect(e.rename(holder, name), http.StatusOK, "")

	e.expect(e.rename(other, name), http.StatusConflict, "name_taken")
	e.expect(e.rename(other, strings.ToLower(name)), http.StatusConflict, "name_taken")
	e.expect(e.rename(other, strings.ToUpper(name)), http.StatusConflict, "name_taken")
	// The same cases, and a case change of your own name, are fine for the holder.
	e.expect(e.rename(holder, name), http.StatusOK, "")
	e.expect(e.rename(holder, strings.ToLower(name)), http.StatusOK, "")
	// Turning the policy off again lets the other player in.
	e.policy.Names.Unique = false
	e.expect(e.rename(other, name), http.StatusOK, "")
}

func TestNamesUniqueTwentyParallelRenamesOneWinner(t *testing.T) {
	e := newNamesEnv(t)
	e.policy.Names.Unique = true
	name := freeName()
	const n = 20
	players := make([]string, n)
	for i := range players {
		players[i] = e.player()
	}
	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		ok, bad atomic.Int32
	)
	for i, p := range players {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			spelling := name
			if i%2 == 1 {
				spelling = strings.ToLower(name)
			}
			switch rec := e.rename(p, spelling); rec.Code {
			case http.StatusOK:
				ok.Add(1)
			case http.StatusConflict:
				bad.Add(1)
			default:
				t.Errorf("rename = %d %s", rec.Code, rec.Body)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok.Load() != 1 || bad.Load() != n-1 {
		t.Fatalf("%d succeeded and %d were refused, want 1 and %d", ok.Load(), bad.Load(), n-1)
	}
}

func TestNamesCheckAnswersEachReason(t *testing.T) {
	e := newNamesEnv(t)
	e.policy.Names.Unique = true
	e.policy.Names.RenameCooldownHours = 24
	holder, me := e.player(), e.player()
	name := freeName()
	e.expect(e.rename(holder, name), http.StatusOK, "")

	cases := []struct {
		label, name string
		want        nameCheckBody
	}{
		{"free", freeName(), nameCheckBody{Available: true}},
		{"taken", name, nameCheckBody{Reason: "taken"}},
		{"taken, other case", strings.ToLower(name), nameCheckBody{Reason: "taken"}},
		{"too short", "ab", nameCheckBody{Reason: "invalid"}},
		{"bad characters", "no spaces here", nameCheckBody{Reason: "invalid"}},
		{"empty", "", nameCheckBody{Reason: "invalid"}},
		{"reserved", "Admin", nameCheckBody{Reason: "reserved"}},
	}
	for _, tc := range cases {
		if got := e.checkName(me, tc.name); got != tc.want {
			t.Errorf("%s: check(%q) = %+v, want %+v", tc.label, tc.name, got, tc.want)
		}
	}
	// The holder's own name is available to them, and checking changes nothing.
	if got := e.checkName(holder, name); !got.Available {
		t.Errorf("own name = %+v, want available", got)
	}

	// Inside the cooldown every other name answers cooldown, taken or not.
	e.expect(e.rename(me, freeName()), http.StatusOK, "")
	for _, n := range []string{freeName(), name} {
		if got := e.checkName(me, n); got != (nameCheckBody{Reason: "cooldown"}) {
			t.Errorf("inside the cooldown check(%q) = %+v, want cooldown", n, got)
		}
	}

	// No profile: 404, as for GET /me.
	e.expect(e.checkNameRaw("018f4a3e-1c2d-7abc-8def-0123456789ab", freeName()), http.StatusNotFound, "profile_not_found")
}

func TestNamesCheckIsRateLimited(t *testing.T) {
	e := newNamesEnv(t)
	me := e.player()
	for i := range NameCheckLimit {
		if rec := e.checkNameRaw(me, freeName()); rec.Code != http.StatusOK {
			t.Fatalf("check %d = %d %s", i+1, rec.Code, rec.Body)
		}
	}
	rec := e.checkNameRaw(me, freeName())
	e.expect(rec, http.StatusTooManyRequests, "rate_limit_exceeded")
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}
	// The limit is per player.
	other := e.player()
	if rec := e.checkNameRaw(other, freeName()); rec.Code != http.StatusOK {
		t.Errorf("another player's check = %d %s", rec.Code, rec.Body)
	}
}
