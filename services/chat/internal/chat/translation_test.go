package chat_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/otomo-live/otomo/services/chat/internal/rules"
	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// recordingTranslator is chat.Translator: it records what a send queued.
type recordingTranslator struct {
	mu     sync.Mutex
	queued []store.Message
	rule   []rules.Translation
}

func (r *recordingTranslator) Enqueue(m store.Message, rule rules.Translation) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queued = append(r.queued, m)
	r.rule = append(r.rule, rule)
}

// TestTranslationStateIsStoredWithTheMessage: with an engine and a translation block, a text
// message is stored pending (in the same append, so no reader can see it without the state),
// queued once, and published with the state; a message with no letters is skipped and never
// queued; a replayed key queues nothing.
func TestTranslationStateIsStoredWithTheMessage(t *testing.T) {
	f := newFixture(t)
	tr := &recordingTranslator{}
	f.svc.Translator = tr
	f.doc.Translation = &rules.Translation{Languages: []string{"en", "ja"}, ContextMessages: 5, Instructions: "a game"}
	ch := f.global(t)
	ctx := context.Background()

	m, _, err := f.svc.Send(ctx, alice, ch.ID, "hello there", "", "k1")
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if m.Translation != store.TranslationPending {
		t.Errorf("state = %q, want pending", m.Translation)
	}
	if got := f.store.stored(ch.ID)[0].Translation; got != store.TranslationPending {
		t.Errorf("stored state = %q, want pending", got)
	}
	if len(tr.queued) != 1 || tr.queued[0].Seq != m.Seq || tr.rule[0].Languages[1] != "ja" {
		t.Fatalf("queued = %+v", tr.queued)
	}
	if last := f.outbox.payloads[len(f.outbox.payloads)-1]; !strings.Contains(last, `"translation":"pending"`) {
		t.Errorf("published %s, want the pending state", last)
	}

	if _, replayed, _ := f.svc.Send(ctx, alice, ch.ID, "hello there", "", "k1"); !replayed || len(tr.queued) != 1 {
		t.Errorf("a replay queued again (replayed=%v, queued=%d)", replayed, len(tr.queued))
	}

	m2, _, err := f.svc.Send(ctx, alice, ch.ID, "123 :) !!", "", "k2")
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if m2.Translation != store.TranslationSkipped || len(tr.queued) != 1 {
		t.Errorf("no-letter message: state %q, queued %d", m2.Translation, len(tr.queued))
	}
}

// TestTranslationNeedsBothTheEngineAndTheDocument: either half missing stores messages as
// written, with no state at all - an adapter must not wait on a translation nobody will make.
func TestTranslationNeedsBothTheEngineAndTheDocument(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	f.doc.Translation = &rules.Translation{Languages: []string{"en"}}
	m, _, _ := f.svc.Send(context.Background(), alice, ch.ID, "no engine", "", "k1")
	if m.Translation != "" {
		t.Errorf("no engine: state %q", m.Translation)
	}

	f2 := newFixture(t)
	tr := &recordingTranslator{}
	f2.svc.Translator = tr
	ch2 := f2.global(t)
	m2, _, _ := f2.svc.Send(context.Background(), alice, ch2.ID, "no document block", "", "k1")
	if m2.Translation != "" || len(tr.queued) != 0 {
		t.Errorf("no block: state %q, queued %d", m2.Translation, len(tr.queued))
	}
}

// TestTranslationKindsLimitWhichChannelsAreTranslated.
func TestTranslationKindsLimitWhichChannelsAreTranslated(t *testing.T) {
	f := newFixture(t)
	tr := &recordingTranslator{}
	f.svc.Translator = tr
	f.doc.Translation = &rules.Translation{Languages: []string{"en"}, Kinds: []string{"global"}}
	party := f.party(t)
	m, _, err := f.svc.Send(context.Background(), alice, party.ID, "party talk", "", "k1")
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	if m.Translation != "" || len(tr.queued) != 0 {
		t.Errorf("party channel translated although kinds is [global]: %q", m.Translation)
	}
}

// consents is chat.Consent from a map; a player absent from it has not chosen.
type consents struct {
	m   map[string]bool
	err error
}

func (c consents) TranslationConsent(_ context.Context, player string) (*bool, error) {
	if c.err != nil {
		return nil, c.err
	}
	if v, ok := c.m[player]; ok {
		return &v, nil
	}
	return nil, nil
}

// TestTranslationFollowsTheSendersChoice: an opt-out is honoured whatever the rules say; with
// require_opt_in only an opt-in is translated; a choice that cannot be read is a refusal.
func TestTranslationFollowsTheSendersChoice(t *testing.T) {
	for _, tc := range []struct {
		name    string
		require bool
		choice  *bool
		readErr bool
		pending bool
	}{
		{"not chosen, opt-in not required", false, nil, false, true},
		{"not chosen, opt-in required", true, nil, false, false},
		{"opted in, required", true, ptr(true), false, true},
		{"opted out, not required", false, ptr(false), false, false},
		{"choice unreadable", false, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			tr := &recordingTranslator{}
			f.svc.Translator = tr
			c := consents{m: map[string]bool{}}
			if tc.choice != nil {
				c.m[alice] = *tc.choice
			}
			if tc.readErr {
				c.err = context.DeadlineExceeded
			}
			f.svc.Consent = c
			f.doc.Translation = &rules.Translation{Languages: []string{"en"}, RequireOptIn: tc.require}
			ch := f.global(t)
			m, _, err := f.svc.Send(context.Background(), alice, ch.ID, "hello there", "", "k1")
			if err != nil {
				t.Fatalf("send: %v", err)
			}
			if got := m.Translation == store.TranslationPending; got != tc.pending || len(tr.queued) != map[bool]int{true: 1, false: 0}[tc.pending] {
				t.Fatalf("state %q, queued %d; want pending=%v", m.Translation, len(tr.queued), tc.pending)
			}
		})
	}
}

func ptr(b bool) *bool { return &b }
