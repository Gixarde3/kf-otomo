package api

// Profile.renamed through the real handlers, the real store on Postgres and the
// real event streams on Valkey. It reuses the invitation tests' schema and environment.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/events"
)

// TestRenameReachesAFriendAndAPartyMember: after a rename, an accepted friend and a party
// member each find one profile.renamed in their stream carrying the new name and number, a
// player with a pending request and a stranger find none, and the player's own stream has
// none.
func TestRenameReachesAFriendAndAPartyMember(t *testing.T) {
	e := newNamesEnv(t)
	e.h.FriendIDs = e.db
	e.h.Parties = e.db

	me, friend, member, pending, stranger := e.player(), e.player(), e.player(), e.player(), e.player()
	befriendSQL(e, me, friend, "accepted")
	befriendSQL(e, me, pending, "pending")

	party, _, err := e.db.CreateParty(t.Context(), me, 4, nil)
	if err != nil {
		t.Fatalf("create party: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = e.db.Pool.Exec(ctx, `DELETE FROM party_invite WHERE party_id = $1`, party.ID)
		_, _ = e.db.Pool.Exec(ctx, `DELETE FROM party WHERE party_id = $1`, party.ID)
	})
	inv, _, err := e.db.InviteToParty(t.Context(), me, member, 4)
	if err != nil {
		t.Fatalf("invite: %v", err)
	}
	if _, _, err := e.db.AcceptInvite(t.Context(), member, inv.ID, 4); err != nil {
		t.Fatalf("accept: %v", err)
	}

	name := freeName()
	rec := e.rename(me, name)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename = %d %s", rec.Code, rec.Body)
	}
	var answered struct {
		Discriminator int `json:"discriminator"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answered); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		who  string
		id   string
		want int
	}{
		{"friend", friend, 1},
		{"party member", member, 1},
		{"pending request", pending, 0},
		{"stranger", stranger, 0},
		{"the player", me, 0},
	} {
		got := renamedEvents(e, tt.id, me)
		if len(got) != tt.want {
			t.Errorf("%s has %d profile.renamed for the player, want %d", tt.who, len(got), tt.want)
			continue
		}
		for _, p := range got {
			if p.DisplayName != name || p.Discriminator != answered.Discriminator {
				t.Errorf("%s got %s#%d, want %s#%d", tt.who, p.DisplayName, p.Discriminator, name, answered.Discriminator)
			}
		}
	}

	// A rename to the same name sends nothing more.
	if rec := e.rename(me, name); rec.Code != http.StatusOK {
		t.Fatalf("same-name rename = %d %s", rec.Code, rec.Body)
	}
	if got := renamedEvents(e, friend, me); len(got) != 1 {
		t.Errorf("friend has %d profile.renamed after a same-name rename, want still 1", len(got))
	}
}

func befriendSQL(e *inviteEnv, a, b, state string) {
	e.t.Helper()
	lo, hi := a, b
	if hi < lo {
		lo, hi = hi, lo
	}
	if _, err := e.db.Pool.Exec(e.t.Context(),
		`INSERT INTO friendship (player_lo, player_hi, state, requested_by) VALUES ($1, $2, $3, $4)`,
		lo, hi, state, a); err != nil {
		e.t.Fatalf("insert friendship: %v", err)
	}
}

type renamedPayload struct {
	PlayerID      string `json:"player_id"`
	DisplayName   string `json:"display_name"`
	Discriminator int    `json:"discriminator"`
}

// renamedEvents returns the profile.renamed events about subject in player's stream.
func renamedEvents(e *inviteEnv, player, subject string) []renamedPayload {
	e.t.Helper()
	evs, _, _, err := e.evts.Read(e.t.Context(), player, 0)
	if err != nil {
		e.t.Fatal(fmt.Errorf("read %s: %w", player, err))
	}
	var out []renamedPayload
	for _, ev := range evs {
		if ev.Type != events.TypeProfileRenamed {
			continue
		}
		var p renamedPayload
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			e.t.Fatal(err)
		}
		if p.PlayerID == subject {
			out = append(out, p)
		}
	}
	return out
}
