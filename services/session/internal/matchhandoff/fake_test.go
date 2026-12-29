package matchhandoff

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// clock is a settable clock shared by a test and the Fake it drives.
type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestFake(c *clock, opt FakeOptions) (*Fake, *Recorder) {
	rec := &Recorder{}
	opt.Now = c.now
	opt.Reporter = rec
	return NewFake(opt), rec
}

// requestFor builds a request the way Session does: it asks the issuer side (here the
// Fake's Mint, standing in for the Allocator) for one credential per member.
func requestFor(f *Fake, matchID string, players ...string) PlaceRequest {
	r := PlaceRequest{MatchID: matchID}
	for _, p := range players {
		r.Members = append(r.Members, Member{
			PlayerID:   p,
			Credential: f.Mint(matchID, p, 30*time.Second),
			Loadout:    &LoadoutSnapshot{SchemaVersion: 1, Revision: 3, Document: json.RawMessage(`{"for":"` + p + `"}`)},
		})
	}
	return r
}

func wantCode(t *testing.T, what string, err error, code Code) {
	t.Helper()
	if got := CodeOf(err); got != code {
		t.Fatalf("%s: code %q (%v), want %q", what, got, err, code)
	}
}

// playMatch runs one match start to finish through the contract's interfaces and nothing
// else. It names no game, no loadout field and no transport: whatever implements Module,
// Gate and Issuer passes it. That is the point of the contract, and the proof that a
// consumer written to it needs no game knowledge.
func playMatch(t *testing.T, mod Module, gate Gate, issuer Issuer, req PlaceRequest) {
	t.Helper()
	ctx := context.Background()

	placement, err := mod.Place(ctx, req)
	if err != nil {
		t.Fatalf("Place: %v", err)
	}
	if err := placement.Validate(); err != nil {
		t.Fatalf("the placement breaks the contract: %v", err)
	}
	if placement.MatchID != req.MatchID {
		t.Errorf("placement is for match %q, want %q", placement.MatchID, req.MatchID)
	}

	for _, m := range req.Members {
		d := placement.DescriptorFor(m.Credential)
		adm, err := gate.Admit(ctx, d.Credential)
		if err != nil {
			t.Fatalf("Admit %s: %v", m.PlayerID, err)
		}
		if adm.MatchID != req.MatchID || adm.PlayerID != m.PlayerID {
			t.Errorf("admitted %+v, want %s in %s", adm, m.PlayerID, req.MatchID)
		}
		// The match holds exactly the snapshot Session launched with.
		switch {
		case m.Loadout == nil && adm.Loadout != nil:
			t.Errorf("%s: a loadout appeared from nowhere", m.PlayerID)
		case m.Loadout != nil && (adm.Loadout == nil ||
			adm.Loadout.Revision != m.Loadout.Revision ||
			string(adm.Loadout.Document) != string(m.Loadout.Document)):
			t.Errorf("%s: admission carries %+v, want %+v", m.PlayerID, adm.Loadout, m.Loadout)
		}
	}

	// A player who lost the connection gets a fresh credential and walks back in.
	again, err := issuer.Issue(ctx, req.MatchID, req.Members[0].PlayerID)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if _, err := gate.Admit(ctx, again); err != nil {
		t.Fatalf("a reissued credential was refused: %v", err)
	}
}

func TestAnyModulePassesTheSameMatch(t *testing.T) {
	for _, opt := range []FakeOptions{
		{},
		{Name: "udp-relay", Region: "us-east", Slots: 1, HoldFor: 5 * time.Second},
	} {
		c := &clock{t: t0}
		f, rec := newTestFake(c, opt)
		name := opt.Name
		if name == "" {
			name = "default"
		}
		t.Run(name, func(t *testing.T) {
			req := requestFor(f, "m-1", "a", "b", "c")
			playMatch(t, f, f, f, req)

			if st, _ := f.State("m-1"); st != StateLive {
				t.Errorf("state = %s, want live", st)
			}
			// Three players joined, and a reissued credential let the first back in: four joins reported.
			if len(rec.Joins) != 4 {
				t.Errorf("joins reported = %v", rec.Joins)
			}
			if err := f.End(context.Background(), "m-1", "finished"); err != nil {
				t.Fatal(err)
			}
			if st, _ := f.State("m-1"); st != StateEnded || f.EndReason("m-1") != "finished" {
				t.Errorf("after End: %s / %q", st, f.EndReason("m-1"))
			}
			if len(rec.Endings) != 1 || rec.Endings[0] != "m-1/finished" {
				t.Errorf("endings reported = %v", rec.Endings)
			}
		})
	}
}

func TestPlaceIsIdempotent(t *testing.T) {
	c := &clock{t: t0}
	f, _ := newTestFake(c, FakeOptions{})
	ctx := context.Background()
	req := requestFor(f, "m-1", "a", "b")

	first, err := f.Place(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.Place(ctx, req)
	if err != nil {
		t.Fatalf("the same request again: %v", err)
	}
	if string(first.Endpoint) != string(second.Endpoint) || !first.ExpiresAt.Equal(second.ExpiresAt) {
		t.Errorf("a repeat placed again: %+v vs %+v", first, second)
	}

	other := requestFor(f, "m-1", "a", "z")
	_, err = f.Place(ctx, other)
	wantCode(t, "same match, different members", err, CodeConflict)
	if !errors.Is(err, ErrConflict) {
		t.Error("errors.Is(ErrConflict) is false")
	}
}

func TestPlaceRefusesABadRequest(t *testing.T) {
	f, _ := newTestFake(&clock{t: t0}, FakeOptions{})
	_, err := f.Place(context.Background(), PlaceRequest{MatchID: "m-1"})
	wantCode(t, "no members", err, CodeInvalidRequest)
}

func TestNoCapacity(t *testing.T) {
	c := &clock{t: t0}
	f, _ := newTestFake(c, FakeOptions{Slots: 1})
	ctx := context.Background()

	if _, err := f.Place(ctx, requestFor(f, "m-1", "a")); err != nil {
		t.Fatal(err)
	}
	_, err := f.Place(ctx, requestFor(f, "m-2", "b"))
	wantCode(t, "second match, one slot", err, CodeNoCapacity)

	if st, ok := CodeOf(err).MatchState(); !ok || st != StateFailed {
		t.Errorf("no_capacity leaves the match %q (%v), want failed", st, ok)
	}
	if reason, ok := CodeOf(err).LaunchFailReason(); !ok || reason != "no_capacity" {
		t.Errorf("launch fail reason = %q", reason)
	}
	if st, _ := f.State("m-2"); st != StateFailed {
		t.Errorf("the refused match is %s, want failed", st)
	}

	h, err := f.Health(ctx)
	if err != nil || !h.OK || h.Capacity != 0 {
		t.Errorf("health = %+v, %v", h, err)
	}

	// Room frees when the first match ends, and the refused match can be placed again.
	if err := f.End(ctx, "m-1", "finished"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Place(ctx, requestFor(f, "m-2", "b")); err != nil {
		t.Errorf("placing again after room freed: %v", err)
	}
}

func TestAdmitRefusals(t *testing.T) {
	c := &clock{t: t0}
	f, rec := newTestFake(c, FakeOptions{})
	ctx := context.Background()
	req := requestFor(f, "m-1", "a", "b")
	if _, err := f.Place(ctx, req); err != nil {
		t.Fatal(err)
	}

	t.Run("garbage", func(t *testing.T) {
		_, err := f.Admit(ctx, Credential{Kind: CredentialPlacementClaim, Value: "nonsense"})
		wantCode(t, "garbage", err, CodeClaimInvalid)
	})
	t.Run("tampered", func(t *testing.T) {
		v := req.Members[0].Credential.Value
		body, sig, _ := strings.Cut(v, ".")
		forged := Credential{Value: body + "." + strings.Repeat("0", len(sig))}
		_, err := f.Admit(ctx, forged)
		wantCode(t, "tampered signature", err, CodeClaimInvalid)
	})
	t.Run("signed by someone else", func(t *testing.T) {
		stranger := NewFake(FakeOptions{Now: c.now})
		_, err := f.Admit(ctx, stranger.Mint("m-1", "a", time.Minute))
		wantCode(t, "another transport's credential", err, CodeClaimInvalid)
	})
	t.Run("not a member", func(t *testing.T) {
		_, err := f.Admit(ctx, f.Mint("m-1", "mallory", time.Minute))
		wantCode(t, "a player not in the match", err, CodeClaimRefused)
	})
	t.Run("unknown match", func(t *testing.T) {
		_, err := f.Admit(ctx, f.Mint("m-404", "a", time.Minute))
		wantCode(t, "a match this transport never placed", err, CodeClaimRefused)
	})
	t.Run("refused attempts change nothing", func(t *testing.T) {
		if st, _ := f.State("m-1"); st != StateReady {
			t.Errorf("state = %s, want ready: a refusal moved the match", st)
		}
		if len(rec.Joins) != 0 {
			t.Errorf("a refusal was reported as a join: %v", rec.Joins)
		}
	})
	t.Run("reused", func(t *testing.T) {
		if _, err := f.Admit(ctx, req.Members[0].Credential); err != nil {
			t.Fatal(err)
		}
		_, err := f.Admit(ctx, req.Members[0].Credential)
		wantCode(t, "the same credential twice", err, CodeClaimReused)
		if len(rec.Joins) != 1 {
			t.Errorf("joins = %v, want just the first", rec.Joins)
		}
	})
	t.Run("expired", func(t *testing.T) {
		c.advance(31 * time.Second) // the credentials were minted for 30 s
		_, err := f.Admit(ctx, req.Members[1].Credential)
		wantCode(t, "a credential past its expiry", err, CodeClaimExpired)
	})
}

func TestRevoke(t *testing.T) {
	c := &clock{t: t0}
	f, _ := newTestFake(c, FakeOptions{})
	ctx := context.Background()
	req := requestFor(f, "m-1", "a", "b")
	if _, err := f.Place(ctx, req); err != nil {
		t.Fatal(err)
	}
	if !containsCap(f.Capabilities(), CapRevoke) {
		t.Fatal("the fake should declare revoke")
	}
	if err := f.Revoke(ctx, "m-1", "a"); err != nil {
		t.Fatal(err)
	}
	_, err := f.Admit(ctx, req.Members[0].Credential)
	wantCode(t, "a revoked player", err, CodeClaimRefused)
	if _, err := f.Issue(ctx, "m-1", "a"); CodeOf(err) != CodeClaimRefused {
		t.Errorf("reissuing to a revoked player: %v", err)
	}
	if _, err := f.Admit(ctx, req.Members[1].Credential); err != nil {
		t.Errorf("the other player was affected: %v", err)
	}
	wantCode(t, "revoking a stranger", f.Revoke(ctx, "m-1", "zed"), CodeInvalidRequest)
	wantCode(t, "revoking in an unknown match", f.Revoke(ctx, "m-9", "a"), CodeUnknownMatch)
}

func containsCap(caps []Capability, c Capability) bool {
	for _, x := range caps {
		if x == c {
			return true
		}
	}
	return false
}

func TestCancel(t *testing.T) {
	c := &clock{t: t0}
	f, _ := newTestFake(c, FakeOptions{})
	ctx := context.Background()
	req := requestFor(f, "m-1", "a", "b")
	if _, err := f.Place(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := f.Cancel(ctx, "m-1", "party disbanded"); err != nil {
		t.Fatal(err)
	}
	if err := f.Cancel(ctx, "m-1", "party disbanded"); err != nil {
		t.Errorf("cancelling twice must be harmless: %v", err)
	}
	_, err := f.Admit(ctx, req.Members[0].Credential)
	wantCode(t, "joining a cancelled match", err, CodeMatchCancelled)
	_, err = f.Issue(ctx, "m-1", "a")
	wantCode(t, "reissuing for a cancelled match", err, CodeMatchCancelled)
	if CodeOf(err).HTTPStatus() != 410 {
		t.Errorf("a cancelled match answers %d, want 410", CodeOf(err).HTTPStatus())
	}
	wantCode(t, "cancelling an unknown match", f.Cancel(ctx, "m-9", ""), CodeUnknownMatch)
}

func TestEndedMatchRefusesEverything(t *testing.T) {
	c := &clock{t: t0}
	f, _ := newTestFake(c, FakeOptions{})
	ctx := context.Background()
	req := requestFor(f, "m-1", "a", "b")
	if _, err := f.Place(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Admit(ctx, req.Members[0].Credential); err != nil {
		t.Fatal(err)
	}
	if err := f.End(ctx, "m-1", "finished"); err != nil {
		t.Fatal(err)
	}
	if err := f.End(ctx, "m-1", "finished"); err != nil {
		t.Errorf("ending twice must be harmless: %v", err)
	}
	_, err := f.Admit(ctx, req.Members[1].Credential)
	wantCode(t, "joining an ended match", err, CodeMatchEnded)
	_, err = f.Issue(ctx, "m-1", "a")
	wantCode(t, "reissuing for an ended match", err, CodeMatchEnded)
	wantCode(t, "cancelling an ended match", f.Cancel(ctx, "m-1", ""), CodeMatchEnded)
	_, err = f.Issue(ctx, "m-9", "a")
	wantCode(t, "reissuing for an unknown match", err, CodeUnknownMatch)
}

// A placement nobody joins ends with reason "expired" (doc 14 §9).
func TestAnUnjoinedPlacementExpires(t *testing.T) {
	c := &clock{t: t0}
	f, _ := newTestFake(c, FakeOptions{HoldFor: 10 * time.Second})
	ctx := context.Background()
	req := requestFor(f, "m-1", "a")
	if _, err := f.Place(ctx, req); err != nil {
		t.Fatal(err)
	}
	c.advance(11 * time.Second)
	if st, _ := f.State("m-1"); st != StateEnded || f.EndReason("m-1") != "expired" {
		t.Errorf("after the hold: %s / %q, want ended / expired", st, f.EndReason("m-1"))
	}
	// A fresh credential that is not itself expired is still refused: the match is over.
	_, err := f.Admit(ctx, f.Mint("m-1", "a", time.Minute))
	wantCode(t, "joining after the hold", err, CodeMatchEnded)
}

// A match somebody joined is not ended by the hold running out.
func TestAJoinedMatchDoesNotExpire(t *testing.T) {
	c := &clock{t: t0}
	f, _ := newTestFake(c, FakeOptions{HoldFor: 10 * time.Second})
	ctx := context.Background()
	req := requestFor(f, "m-1", "a", "b")
	if _, err := f.Place(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Admit(ctx, req.Members[0].Credential); err != nil {
		t.Fatal(err)
	}
	c.advance(time.Minute)
	if st, _ := f.State("m-1"); st != StateLive {
		t.Errorf("state = %s, want live", st)
	}
}

// What the match holds is a copy: changing what Admit returned does not change the next
// admission, so one server cannot corrupt another's loadout.
func TestAdmissionLoadoutIsACopy(t *testing.T) {
	c := &clock{t: t0}
	f, _ := newTestFake(c, FakeOptions{})
	ctx := context.Background()
	req := requestFor(f, "m-1", "a")
	if _, err := f.Place(ctx, req); err != nil {
		t.Fatal(err)
	}
	first, err := f.Admit(ctx, req.Members[0].Credential)
	if err != nil {
		t.Fatal(err)
	}
	first.Loadout.Document[0] = '!'
	first.Loadout.Revision = 99

	again, err := f.Issue(ctx, "m-1", "a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.Admit(ctx, again)
	if err != nil {
		t.Fatal(err)
	}
	if second.Loadout.Revision != 3 || second.Loadout.Document[0] != '{' {
		t.Errorf("the match's snapshot was changed through an admission: %+v", second.Loadout)
	}
}

func TestAMemberWithNoLoadoutAdmitsWithNone(t *testing.T) {
	c := &clock{t: t0}
	f, _ := newTestFake(c, FakeOptions{})
	ctx := context.Background()
	req := requestFor(f, "m-1", "a")
	req.Members[0].Loadout = nil
	if _, err := f.Place(ctx, req); err != nil {
		t.Fatal(err)
	}
	adm, err := f.Admit(ctx, req.Members[0].Credential)
	if err != nil {
		t.Fatal(err)
	}
	if adm.Loadout != nil {
		t.Errorf("loadout = %+v, want none", adm.Loadout)
	}
}
