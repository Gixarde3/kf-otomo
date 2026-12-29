package reaper

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/session/internal/events"
	"github.com/otomo-live/otomo/services/session/internal/presence"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

type fakeParties struct {
	members  []string
	left     []string
	leaveErr error
	listErr  error
}

func (f *fakeParties) PartyMembers(context.Context) ([]string, error) {
	return slices.Clone(f.members), f.listErr
}

func (f *fakeParties) LeaveParty(_ context.Context, player string) (*store.Party, []store.Notice, error) {
	if f.leaveErr != nil {
		return nil, nil, f.leaveErr
	}
	f.left = append(f.left, player)
	f.members = slices.DeleteFunc(f.members, func(m string) bool { return m == player })
	return nil, []store.Notice{{PlayerID: "friend", Type: events.TypePartyUpdated}}, nil
}

type fakePresence struct {
	online map[string]bool
	err    error
}

func (f *fakePresence) Statuses(_ context.Context, players []string) (map[string]string, error) {
	out := map[string]string{}
	for _, p := range players {
		if f.online[p] {
			out[p] = presence.StatusInMenus
		} else {
			out[p] = presence.StatusOffline
		}
	}
	return out, f.err
}

type recordingPublisher struct{ types []string }

func (p *recordingPublisher) Publish(_ context.Context, _, typ string, _ any) (events.Event, error) {
	p.types = append(p.types, typ)
	return events.Event{}, nil
}

// rig returns a reaper on fakes and a clock the test moves.
func rig(members []string, online map[string]bool) (*Reaper, *fakeParties, *fakePresence, *recordingPublisher, *time.Time) {
	parties := &fakeParties{members: members}
	pres := &fakePresence{online: online}
	pub := &recordingPublisher{}
	now := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	r := New(parties, pres, pub, nil)
	r.now = func() time.Time { return now }
	return r, parties, pres, pub, &now
}

func TestOnlineMembersStay(t *testing.T) {
	r, parties, _, _, now := rig([]string{"a", "b"}, map[string]bool{"a": true, "b": true})

	r.Sweep(t.Context())
	*now = now.Add(time.Hour)
	r.Sweep(t.Context())

	if len(parties.left) != 0 {
		t.Errorf("removed %v, want nobody", parties.left)
	}
}

func TestOfflineMemberIsRemovedAfterTheGrace(t *testing.T) {
	r, parties, _, pub, now := rig([]string{"a", "b"}, map[string]bool{"a": true})

	r.Sweep(t.Context()) // b first seen offline
	*now = now.Add(OfflineGrace - time.Second)
	if got := r.Sweep(t.Context()); len(got) != 0 {
		t.Fatalf("removed %v before the grace was up", got)
	}
	*now = now.Add(time.Second)
	got := r.Sweep(t.Context())

	if !slices.Equal(got, []string{"b"}) || !slices.Equal(parties.left, []string{"b"}) {
		t.Errorf("removed %v (store %v), want [b]", got, parties.left)
	}
	if !slices.Equal(pub.types, []string{events.TypePartyUpdated}) {
		t.Errorf("published %v, want the leave's party.updated", pub.types)
	}
}

func TestComingBackOnlineResetsTheGrace(t *testing.T) {
	r, parties, pres, _, now := rig([]string{"a"}, map[string]bool{})

	r.Sweep(t.Context()) // offline from now
	*now = now.Add(OfflineGrace - time.Minute)
	pres.online["a"] = true
	r.Sweep(t.Context()) // back
	pres.online["a"] = false
	*now = now.Add(time.Minute)
	r.Sweep(t.Context()) // offline again, from here
	*now = now.Add(OfflineGrace - time.Second)
	r.Sweep(t.Context())

	if len(parties.left) != 0 {
		t.Errorf("removed %v, but a was never offline for a whole grace", parties.left)
	}
}

func TestAlreadyGoneIsNotAnError(t *testing.T) {
	r, parties, _, pub, now := rig([]string{"a"}, map[string]bool{})
	r.Sweep(t.Context())
	*now = now.Add(OfflineGrace)
	parties.leaveErr = store.ErrNotInParty // another instance got there first

	if got := r.Sweep(t.Context()); len(got) != 0 {
		t.Errorf("reported %v removed", got)
	}
	if len(pub.types) != 0 {
		t.Errorf("published %v for a leave that did not happen here", pub.types)
	}
	if _, tracked := r.offlineSince["a"]; tracked {
		t.Error("still tracking a player who is no longer in a party")
	}
}

func TestPresenceUnreadableRemovesNobody(t *testing.T) {
	r, parties, pres, _, now := rig([]string{"a"}, map[string]bool{})
	r.Sweep(t.Context())
	*now = now.Add(OfflineGrace)
	pres.err = errors.New("valkey down")

	r.Sweep(t.Context())

	if len(parties.left) != 0 {
		t.Errorf("removed %v without knowing who is online", parties.left)
	}
}

func TestPlayersWhoLeftAreForgotten(t *testing.T) {
	r, parties, _, _, _ := rig([]string{"a"}, map[string]bool{})
	r.Sweep(t.Context())
	parties.members = nil

	r.Sweep(t.Context())

	if len(r.offlineSince) != 0 {
		t.Errorf("still tracking %v", r.offlineSince)
	}
}
