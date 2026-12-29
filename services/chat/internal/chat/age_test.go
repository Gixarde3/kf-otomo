package chat_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/chat"
)

// fakeAge answers the age gate from a set of restricted players, and can be told to fail.
type fakeAge struct {
	restricted map[string]bool
	err        error
	calls      int
}

func (f *fakeAge) Restricted(_ context.Context, playerID string) (bool, error) {
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	return f.restricted[playerID], nil
}

func refusalCode(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		return ""
	}
	var r *chat.Refusal
	if !errors.As(err, &r) {
		t.Fatalf("not a refusal: %v", err)
	}
	return r.Code
}

// TestMinorPolicyOffAsksNothing is the default: no gate configured, no question asked, and a
// restricted player chats exactly as before.
func TestMinorPolicyOffAsksNothing(t *testing.T) {
	f := newFixture(t)
	age := &fakeAge{restricted: map[string]bool{alice: true}}
	f.svc.EnableAgeGate(age, chat.MinorPolicyOff, 0)
	ch := f.global(t)
	if _, _, err := f.svc.Send(context.Background(), alice, ch.ID, "hello", "", "k1"); err != nil {
		t.Fatalf("send: %v", err)
	}
	if age.calls != 0 {
		t.Fatalf("the gate was asked %d times with the policy off", age.calls)
	}
}

// TestMinorPolicyReadOnly lets a restricted player read and refuses their send; an unrestricted
// player is unaffected.
func TestMinorPolicyReadOnly(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	age := &fakeAge{restricted: map[string]bool{alice: true}}
	f.svc.EnableAgeGate(age, chat.MinorPolicyReadOnly, time.Minute)
	ctx := context.Background()

	if _, err := f.svc.Read(ctx, alice, ch.ID, 0, 10); err != nil {
		t.Fatalf("read: %v", err)
	}
	_, _, err := f.svc.Send(ctx, alice, ch.ID, "hello", "", "k1")
	if code := refusalCode(t, err); code != chat.CodeChatRestricted {
		t.Fatalf("send code = %q, want chat_restricted", code)
	}
	if code := refusalCode(t, f.svc.CheckWrite(ctx, alice)); code != chat.CodeChatRestricted {
		t.Fatalf("typing code = %q", code)
	}
	if _, _, err := f.svc.Send(ctx, bob, ch.ID, "hi", "", "k2"); err != nil {
		t.Fatalf("bob's send: %v", err)
	}
	if f.store.appendsTo() != 1 {
		t.Fatalf("stored %d messages, want bob's one", f.store.appendsTo())
	}
	// Answers are cached: alice was asked about once, bob once.
	if age.calls != 2 {
		t.Fatalf("gate calls = %d, want 2 (cached)", age.calls)
	}
}

// TestMinorPolicyRefuse refuses a restricted player the channel itself.
func TestMinorPolicyRefuse(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	f.svc.EnableAgeGate(&fakeAge{restricted: map[string]bool{alice: true}}, chat.MinorPolicyRefuse, 0)
	ctx := context.Background()
	if _, err := f.svc.Read(ctx, alice, ch.ID, 0, 10); refusalCode(t, err) != chat.CodeChatRestricted {
		t.Fatalf("read: %v", err)
	}
	if _, err := f.svc.Latest(ctx, alice, ch.ID, 10); refusalCode(t, err) != chat.CodeChatRestricted {
		t.Fatalf("latest: %v", err)
	}
	if _, err := f.svc.Open(ctx, alice, ch.Kind, ""); refusalCode(t, err) != chat.CodeChatRestricted {
		t.Fatalf("open: %v", err)
	}
	if _, _, err := f.svc.Send(ctx, alice, ch.ID, "x", "", "k"); refusalCode(t, err) != chat.CodeChatRestricted {
		t.Fatalf("send: %v", err)
	}
}

// TestMinorPolicyFailsClosed: with the policy on and Session unable to answer, nobody is let
// through, and the refusal says why.
func TestMinorPolicyFailsClosed(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	f.svc.EnableAgeGate(&fakeAge{err: errors.New("down")}, chat.MinorPolicyReadOnly, 0)
	_, _, err := f.svc.Send(context.Background(), bob, ch.ID, "x", "", "k")
	var r *chat.Refusal
	if !errors.As(err, &r) || r.Code != chat.CodeAgeStateUnavailable || r.Status != 503 {
		t.Fatalf("err = %v, want 503 age_state_unavailable", err)
	}
	// A read under read_only asks nothing, so it still works.
	if _, err := f.svc.Read(context.Background(), bob, ch.ID, 0, 10); err != nil {
		t.Fatalf("read: %v", err)
	}
}

func TestParseMinorPolicy(t *testing.T) {
	for in, want := range map[string]chat.MinorPolicy{"": chat.MinorPolicyOff, "off": chat.MinorPolicyOff, "read_only": chat.MinorPolicyReadOnly, "refuse": chat.MinorPolicyRefuse} {
		if got, err := chat.ParseMinorPolicy(in); err != nil || got != want {
			t.Errorf("ParseMinorPolicy(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := chat.ParseMinorPolicy("strict"); err == nil {
		t.Error("strict was accepted")
	}
}
