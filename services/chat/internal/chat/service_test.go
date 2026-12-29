package chat_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/chat"
	"github.com/otomo-live/otomo/services/chat/internal/rules"
	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// These tests drive the domain with a fake store, a fake Session and a fake Economy, which is
// the point: who may read a channel and what a message may contain are decisions this package
// makes, and every refusal below is a decision rather than a database behaviour. *store's own
// semantics — the sequence, retention, idempotency across a restart — are covered against real
// Postgres in internal/store.

// memStore is store.Store in memory, with the same contract: a sequence per channel, one
// message per (channel, sender, key), and retention by count. Its clock is the fixture's, so a
// test that moves time moves the expiry with it.
type memStore struct {
	mu       sync.Mutex
	now      func() time.Time
	channels map[string]store.Channel
	nextSeq  map[string]int64
	messages map[string][]store.Message
	byKey    map[string]store.Message
	appends  int
}

func newMemStore(now func() time.Time) *memStore {
	return &memStore{
		now:      now,
		channels: map[string]store.Channel{},
		nextSeq:  map[string]int64{},
		messages: map[string][]store.Message{},
		byKey:    map[string]store.Message{},
	}
}

func key(channelID, senderID, sendKey string) string {
	return channelID + "\x00" + senderID + "\x00" + sendKey
}

func (m *memStore) EnsureChannel(_ context.Context, kind store.Kind, scope, title string, ttl time.Duration) (store.Channel, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := store.ChannelID(kind, scope)
	if ch, ok := m.channels[id]; ok {
		if title != "" {
			ch.Title = title
			m.channels[id] = ch
		}
		return m.channels[id], false, nil
	}
	now := m.now()
	ch := store.Channel{ID: id, Kind: kind, ScopeRef: scope, Title: title, CreatedAt: now}
	if ttl > 0 {
		ch.ExpiresAt = now.Add(ttl)
	}
	m.channels[id] = ch
	m.nextSeq[id] = 1
	return ch, true, nil
}

func (m *memStore) Channel(_ context.Context, id string) (store.Channel, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ch, ok := m.channels[id]
	if !ok {
		return store.Channel{}, store.ErrNotFound
	}
	return ch, nil
}

func (m *memStore) Append(_ context.Context, msg store.Message, sendKey string, retention int, _ time.Duration) (store.Message, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := key(msg.ChannelID, msg.SenderID, sendKey)
	if existing, ok := m.byKey[k]; ok {
		return existing, false, nil
	}
	if _, ok := m.channels[msg.ChannelID]; !ok {
		return store.Message{}, false, store.ErrNotFound
	}
	msg.Seq = m.nextSeq[msg.ChannelID]
	m.nextSeq[msg.ChannelID]++
	msg.SentAt = m.now()
	m.byKey[k] = msg
	m.messages[msg.ChannelID] = append(m.messages[msg.ChannelID], msg)
	if len(m.messages[msg.ChannelID]) > retention {
		m.messages[msg.ChannelID] = m.messages[msg.ChannelID][len(m.messages[msg.ChannelID])-retention:]
	}
	m.appends++
	return msg, true, nil
}

func (m *memStore) Messages(_ context.Context, channelID string, after int64, limit int) ([]store.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]store.Message, 0, limit)
	for _, msg := range m.messages[channelID] {
		if msg.Seq <= after {
			continue
		}
		if len(out) == limit {
			break
		}
		out = append(out, msg)
	}
	return out, nil
}

// appendsTo is how many messages were stored, the number the NG test needs to be zero.
func (m *memStore) appendsTo() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.appends
}

// stored returns the messages a channel holds, whatever the page size.
func (m *memStore) stored(channelID string) []store.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.Message(nil), m.messages[channelID]...)
}

// fakeSession answers membership from two maps, and can be told to fail.
type fakeSession struct {
	parties map[string][]string
	matches map[string][]string
	err     error
	calls   int
}

func (f *fakeSession) InParty(_ context.Context, playerID, partyID string) (bool, error) {
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	for _, p := range f.parties[partyID] {
		if p == playerID {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeSession) InMatch(_ context.Context, playerID, matchID string) (bool, error) {
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	for _, p := range f.matches[matchID] {
		if p == playerID {
			return true, nil
		}
	}
	return false, nil
}

// fakeEconomy answers ownership from a set of item ids, and can be told to fail.
type fakeEconomy struct {
	owned []string
	err   error
	calls int
}

func (f *fakeEconomy) Owns(_ context.Context, _, itemID string) (bool, error) {
	f.calls++
	if f.err != nil {
		return false, f.err
	}
	for _, item := range f.owned {
		if item == itemID {
			return true, nil
		}
	}
	return false, nil
}

// fakePublisher records what was fanned out.
type fakePublisher struct {
	topics   []string
	payloads []string
	err      error
}

func (f *fakePublisher) Publish(_ context.Context, channelID string, payload []byte) error {
	if f.err != nil {
		return f.err
	}
	f.topics = append(f.topics, chat.Topic(channelID))
	f.payloads = append(f.payloads, string(payload))
	return nil
}

const (
	alice   = "11111111-1111-4111-8111-111111111111"
	bob     = "22222222-2222-4222-8222-222222222222"
	partyID = "33333333-3333-4333-8333-333333333333"
	matchID = "44444444-4444-4444-8444-444444444444"
)

// fixture is one service with its fakes, and a clock the test moves.
type fixture struct {
	svc     *chat.Service
	store   *memStore
	session *fakeSession
	economy *fakeEconomy
	outbox  *fakePublisher
	now     time.Time
	doc     *rules.Rules
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		now:     time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC),
		session: &fakeSession{parties: map[string][]string{partyID: {alice}}, matches: map[string][]string{matchID: {alice}}},
		economy: &fakeEconomy{owned: []string{"item.attachment.owned"}},
		outbox:  &fakePublisher{},
		doc: &rules.Rules{
			MaxLength:         140,
			Attachments:       rules.Attachments{Items: []string{"item.attachment.owned", "item.attachment.unowned"}, WithoutText: true},
			RetentionMessages: 500,
			Rate:              rules.Rate{Messages: 5, WindowSeconds: 10, Burst: 5},
			NGWords:           []string{"forbidden"},
			Expiry:            rules.Expiry{PartySeconds: 3600, MatchSeconds: 600},
		},
	}
	f.store = newMemStore(func() time.Time { return f.now })
	f.svc = chat.New(f.store, f.session, f.economy, f.outbox, func() *rules.Rules { return f.doc }, 5*time.Second)
	f.svc.Now = func() time.Time { return f.now }
	return f
}

// global creates the instance's global channel, which any player may use.
func (f *fixture) global(t *testing.T) store.Channel {
	t.Helper()
	ch, err := f.svc.Resolve(context.Background(), alice, store.KindGlobal, "", "Global")
	if err != nil {
		t.Fatalf("resolve global: %v", err)
	}
	return ch
}

// party creates a party channel as alice, who is one of its members.
func (f *fixture) party(t *testing.T) store.Channel {
	t.Helper()
	ch, err := f.svc.Resolve(context.Background(), alice, store.KindParty, partyID, "Party")
	if err != nil {
		t.Fatalf("resolve party: %v", err)
	}
	return ch
}

// refusal asserts that err is a *chat.Refusal with the given status and code.
func refusal(t *testing.T, err error, status int, code string) *chat.Refusal {
	t.Helper()
	if err == nil {
		t.Fatalf("expected a refusal with code %q, got no error", code)
	}
	var r *chat.Refusal
	if !errors.As(err, &r) {
		t.Fatalf("expected a *chat.Refusal, got %T: %v", err, err)
	}
	if r.Status != status || r.Code != code {
		t.Fatalf("refusal = %d %s (%s), want %d %s", r.Status, r.Code, r.Message, status, code)
	}
	return r
}

// TestPartyReadIsRefusedForANonMember is the refusal that makes a party channel a party channel:
// a player who is not in the party is not a reader of it.
func TestPartyReadIsRefusedForANonMember(t *testing.T) {
	f := newFixture(t)
	ch := f.party(t)

	if _, _, err := f.svc.Send(context.Background(), alice, ch.ID, "hello team", "", "k1"); err != nil {
		t.Fatalf("a member's send: %v", err)
	}

	if _, err := f.svc.Read(context.Background(), bob, ch.ID, 0, 100); err != nil {
		refusal(t, err, 403, chat.CodeNotAMember)
	} else {
		t.Fatal("a non-member read the party channel")
	}
	// A member reads it.
	if msgs, err := f.svc.Read(context.Background(), alice, ch.ID, 0, 100); err != nil || len(msgs) != 1 {
		t.Fatalf("a member's read: %d messages, err %v", len(msgs), err)
	}
}

// TestNonMemberCannotCreateAPartyChannel closes the other door: creating a channel is what makes
// it exist, so it cannot be done on a party the caller is not in.
func TestNonMemberCannotCreateAPartyChannel(t *testing.T) {
	f := newFixture(t)
	_, err := f.svc.Resolve(context.Background(), bob, store.KindParty, partyID, "Not mine")
	refusal(t, err, 403, chat.CodeNotAMember)
}

// TestMatchReadIsRefusedForANonMember is the same rule for a match channel: a player the match's
// roster does not name is not a reader of it. The wire behind the roster — the Matchmaker's route
// and key, and a 5xx not becoming a refusal — is covered in wire_test.go.
func TestMatchReadIsRefusedForANonMember(t *testing.T) {
	f := newFixture(t)
	ch, err := f.svc.Resolve(context.Background(), alice, store.KindMatch, matchID, "Match")
	if err != nil {
		t.Fatalf("resolve match: %v", err)
	}
	if _, _, err := f.svc.Send(context.Background(), alice, ch.ID, "gg", "", "k1"); err != nil {
		t.Fatalf("a member's send: %v", err)
	}
	_, err = f.svc.Read(context.Background(), bob, ch.ID, 0, 100)
	refusal(t, err, 403, chat.CodeNotAMember)
}

// TestMembershipUnavailableFailsClosed is the failure that would matter most if it went the other
// way: Session cannot answer, and the channel must not answer "yes".
func TestMembershipUnavailableFailsClosed(t *testing.T) {
	f := newFixture(t)
	ch := f.party(t)
	f.session.err = errors.New("session is down")
	// A different player, so the cached answer for alice is not the one consulted.
	_, err := f.svc.Read(context.Background(), bob, ch.ID, 0, 100)
	refusal(t, err, 503, chat.CodeMembershipUnavailable)
}

// TestMembershipIsCachedForTheWindow checks the cache is doing its job and only for its window:
// opening the channel costs Session one call, three reads inside the window cost none, and a read
// after the window costs one more.
func TestMembershipIsCachedForTheWindow(t *testing.T) {
	f := newFixture(t)
	ch := f.party(t)
	if f.session.calls != 1 {
		t.Fatalf("creating the channel cost %d membership calls, want 1", f.session.calls)
	}
	for range 3 {
		if _, err := f.svc.Read(context.Background(), alice, ch.ID, 0, 100); err != nil {
			t.Fatalf("read: %v", err)
		}
	}
	if f.session.calls != 1 {
		t.Errorf("three reads inside the window cost %d calls in total, want 1", f.session.calls)
	}
	f.now = f.now.Add(6 * time.Second)
	if _, err := f.svc.Read(context.Background(), alice, ch.ID, 0, 100); err != nil {
		t.Fatalf("read after the window: %v", err)
	}
	if f.session.calls != 2 {
		t.Errorf("a read after the window made %d calls in total, want 2", f.session.calls)
	}
}

// TestAttachmentWithoutOwnershipIsRefused is the whole attachment rule: the id is one this instance
// knows, and the player does not own it.
func TestAttachmentWithoutOwnershipIsRefused(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)

	_, _, err := f.svc.Send(context.Background(), alice, ch.ID, "", "item.attachment.unowned", "k1")
	refusal(t, err, 422, chat.CodeAttachmentNotOwned)
	if n := f.store.appendsTo(); n != 0 {
		t.Errorf("%d messages stored for a refused attachment, want 0", n)
	}
	if len(f.outbox.payloads) != 0 {
		t.Errorf("%d publishes for a refused attachment, want 0", len(f.outbox.payloads))
	}

	// The one it does own goes through.
	if _, _, err := f.svc.Send(context.Background(), alice, ch.ID, "", "item.attachment.owned", "k2"); err != nil {
		t.Fatalf("an owned attachment: %v", err)
	}
}

// TestUnknownAttachmentIsRefusedBeforeOwnership: an attachment this instance does not list is not an
// item anybody could own, so Economy is not asked about it at all.
func TestUnknownAttachmentIsRefused(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	before := f.economy.calls

	_, _, err := f.svc.Send(context.Background(), alice, ch.ID, "hi", "item.attachment.nowhere", "k1")
	refusal(t, err, 422, chat.CodeAttachmentUnknown)
	if f.economy.calls != before {
		t.Errorf("Economy was asked %d times about an unknown attachment, want 0", f.economy.calls-before)
	}
	if n := f.store.appendsTo(); n != 0 {
		t.Errorf("%d messages stored, want 0", n)
	}
}

// TestOwnershipUnavailableIsNotARefusalOfTheAttachment: an Economy outage is chat's problem, not the
// player's, and it must not read as "you do not own it".
func TestOwnershipUnavailableIsNotARefusalOfTheAttachment(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	f.economy.err = errors.New("economy is down")
	_, _, err := f.svc.Send(context.Background(), alice, ch.ID, "", "item.attachment.owned", "k1")
	refusal(t, err, 503, chat.CodeOwnershipUnavailable)
}

// TestNGWordIsRefusedAndNotStored is the moderation rule as a storage rule: a refused message is
// never written, so nothing has to be hidden afterwards.
func TestNGWordIsRefusedAndNotStored(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)

	_, _, err := f.svc.Send(context.Background(), alice, ch.ID, "this is Forbidden content", "", "k1")
	refusal(t, err, 422, chat.CodeRefusedWords)
	if n := f.store.appendsTo(); n != 0 {
		t.Errorf("%d messages stored for an NG hit, want 0", n)
	}
	if got := f.store.stored(ch.ID); len(got) != 0 {
		t.Errorf("the channel holds %d messages after an NG hit, want 0", len(got))
	}
	if _, err := f.svc.Read(context.Background(), alice, ch.ID, 0, 100); err != nil {
		t.Fatalf("read: %v", err)
	}
}

// TestRateLimitRefusesTheSixthMessageInTheWindow: five are the burst, the sixth is refused with
// the code and the wait, and the bucket refills with the clock.
func TestRateLimitRefusesTheSixthMessageInTheWindow(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)

	for i := range 5 {
		if _, _, err := f.svc.Send(context.Background(), alice, ch.ID, "message", "", "k"+itoa(i)); err != nil {
			t.Fatalf("message %d: %v", i+1, err)
		}
	}
	_, _, err := f.svc.Send(context.Background(), alice, ch.ID, "message", "", "k6")
	r := refusal(t, err, 429, chat.CodeRateLimited)
	if r.RetryAfter < 1 {
		t.Errorf("Retry-After = %d, want at least 1", r.RetryAfter)
	}
	if n := f.store.appendsTo(); n != 5 {
		t.Errorf("%d messages stored, want 5", n)
	}

	// Two seconds is one token at five per ten seconds.
	f.now = f.now.Add(2 * time.Second)
	if _, _, err := f.svc.Send(context.Background(), alice, ch.ID, "message", "", "k7"); err != nil {
		t.Fatalf("send after the refill: %v", err)
	}
}

// TestRateLimitIsPerPlayerAndChannel: one player's burst must not spend another's, and a busy
// global channel must not spend a party's.
func TestRateLimitIsPerPlayerAndChannel(t *testing.T) {
	f := newFixture(t)
	global := f.global(t)
	party := f.party(t)

	for i := range 5 {
		if _, _, err := f.svc.Send(context.Background(), alice, global.ID, "message", "", "g"+itoa(i)); err != nil {
			t.Fatalf("global message %d: %v", i+1, err)
		}
	}
	if _, _, err := f.svc.Send(context.Background(), alice, party.ID, "message", "", "p1"); err != nil {
		t.Fatalf("the same player in another channel: %v", err)
	}
	f.session.parties[partyID] = []string{alice, bob}
	if _, _, err := f.svc.Send(context.Background(), bob, global.ID, "message", "", "b1"); err != nil {
		t.Fatalf("another player in the same channel: %v", err)
	}
}

// TestIdempotentReplayReturnsTheSameMessage: a retried send is one message, and the replay is
// neither stored again nor published again.
func TestIdempotentReplayReturnsTheSameMessage(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)

	first, replayed, err := f.svc.Send(context.Background(), alice, ch.ID, "hello", "", "the-key")
	if err != nil || replayed {
		t.Fatalf("first send: replayed=%v err=%v", replayed, err)
	}
	second, replayed, err := f.svc.Send(context.Background(), alice, ch.ID, "hello", "", "the-key")
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !replayed {
		t.Error("the replay did not report itself as one")
	}
	if second.Seq != first.Seq {
		t.Errorf("replay seq = %d, first seq = %d", second.Seq, first.Seq)
	}
	if n := f.store.appendsTo(); n != 1 {
		t.Errorf("%d messages stored, want 1", n)
	}
	if len(f.outbox.payloads) != 1 {
		t.Errorf("%d publishes, want 1", len(f.outbox.payloads))
	}
}

// TestEachChannelHasItsOwnSequence is the sequence rule at the domain level: a busy global channel
// does not advance a party channel's numbering.
func TestEachChannelHasItsOwnSequence(t *testing.T) {
	f := newFixture(t)
	global := f.global(t)
	party := f.party(t)

	for i := range 3 {
		if _, _, err := f.svc.Send(context.Background(), alice, global.ID, "g", "", "g"+itoa(i)); err != nil {
			t.Fatalf("global send: %v", err)
		}
	}
	for i := range 2 {
		m, _, err := f.svc.Send(context.Background(), alice, party.ID, "p", "", "p"+itoa(i))
		if err != nil {
			t.Fatalf("party send: %v", err)
		}
		if want := int64(i + 1); m.Seq != want {
			t.Errorf("party message %d has seq %d, want %d", i+1, m.Seq, want)
		}
	}
}

// TestMessagePolicy checks the local rules a send has to satisfy, one refusal each.
func TestMessagePolicy(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	ctx := context.Background()

	if _, _, err := f.svc.Send(ctx, alice, ch.ID, "", "", "k1"); err == nil {
		t.Error("an empty message was accepted")
	} else {
		refusal(t, err, 400, chat.CodeEmptyMessage)
	}

	long := make([]rune, 141)
	for i := range long {
		long[i] = 'a'
	}
	if _, _, err := f.svc.Send(ctx, alice, ch.ID, string(long), "", "k2"); err == nil {
		t.Error("a 141-character message was accepted")
	} else {
		refusal(t, err, 422, chat.CodeTooLong)
	}

	// A body of exactly the limit is fine, and it is characters, not bytes.
	exact := make([]rune, 140)
	for i := range exact {
		exact[i] = 'é'
	}
	if _, _, err := f.svc.Send(ctx, alice, ch.ID, string(exact), "", "k3"); err != nil {
		t.Errorf("a 140-character message: %v", err)
	}

	// An attachment-only send needs the instance to allow it.
	f.doc.Attachments.WithoutText = false
	if _, _, err := f.svc.Send(ctx, alice, ch.ID, "", "item.attachment.owned", "k4"); err == nil {
		t.Error("an attachment-only message was accepted where it is disabled")
	} else {
		refusal(t, err, 422, chat.CodeTextRequired)
	}
}

// TestNoRulesRefusesEverySend: a chat with no policy document is not a permissive chat.
func TestNoRulesRefusesEverySend(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	f.doc = nil
	_, _, err := f.svc.Send(context.Background(), alice, ch.ID, "hello", "", "k1")
	refusal(t, err, 503, chat.CodeNotConfigured)
	// Reads still work: a policy document has nothing to do with reading what is already there.
	if _, err := f.svc.Read(context.Background(), alice, ch.ID, 0, 100); err != nil {
		t.Errorf("read with no rules: %v", err)
	}
}

// TestExpiredChannelIsRefused: between the deadline and the sweep the row is still there, and it
// must not answer.
func TestExpiredChannelIsRefused(t *testing.T) {
	f := newFixture(t)
	ch := f.party(t)
	f.now = f.now.Add(time.Duration(f.doc.Expiry.PartySeconds)*time.Second + time.Second)
	if _, err := f.svc.Read(context.Background(), alice, ch.ID, 0, 100); err == nil {
		t.Fatal("an expired channel was read")
	} else {
		refusal(t, err, 410, chat.CodeChannelExpired)
	}
}

// TestReadClampsThePage: a caller asking for more than a page gets a page, and `after` is
// exclusive so a cursor loop makes progress.
func TestReadClampsThePage(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	f.doc.Rate = rules.Rate{Messages: 1000, WindowSeconds: 1, Burst: 1000}
	for i := range 5 {
		if _, _, err := f.svc.Send(context.Background(), alice, ch.ID, "m", "", "k"+itoa(i)); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	msgs, err := f.svc.Read(context.Background(), alice, ch.ID, 0, 100000)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(msgs) != 5 {
		t.Fatalf("read %d messages, want 5", len(msgs))
	}
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Seq <= msgs[i-1].Seq {
			t.Errorf("messages are not ascending: %d then %d", msgs[i-1].Seq, msgs[i].Seq)
		}
	}
	after, err := f.svc.Read(context.Background(), alice, ch.ID, msgs[2].Seq, 100)
	if err != nil {
		t.Fatalf("read after a cursor: %v", err)
	}
	if len(after) != 2 || after[0].Seq != msgs[3].Seq {
		t.Errorf("read after seq %d = %v, want the two newest", msgs[2].Seq, after)
	}
}

// TestGlobalChannelIsOnePerInstance: the id is derived, so asking twice is one channel.
func TestGlobalChannelIsOnePerInstance(t *testing.T) {
	f := newFixture(t)
	first := f.global(t)
	second, err := f.svc.Resolve(context.Background(), bob, store.KindGlobal, "", "Another name")
	if err != nil {
		t.Fatalf("resolve twice: %v", err)
	}
	if first.ID != second.ID {
		t.Errorf("two global channels: %q and %q", first.ID, second.ID)
	}
	if len(f.store.channels) != 1 {
		t.Errorf("%d channels exist, want 1", len(f.store.channels))
	}
}

// TestFanOutIsOnePublishPerMessage: the adapter's push is driven by exactly one publish, on
// chat.<channel>.
func TestFanOutIsOnePublishPerMessage(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	if _, _, err := f.svc.Send(context.Background(), alice, ch.ID, "hello", "", "k1"); err != nil {
		t.Fatalf("send: %v", err)
	}
	if len(f.outbox.payloads) != 1 {
		t.Fatalf("%d publishes, want 1", len(f.outbox.payloads))
	}
	if want := "chat.global"; f.outbox.topics[0] != want {
		t.Errorf("topic = %q, want %q", f.outbox.topics[0], want)
	}
	if want := `"seq":1`; !strings.Contains(f.outbox.payloads[0], want) {
		t.Errorf("payload %q does not carry %s", f.outbox.payloads[0], want)
	}
}

// TestAFailedPublishDoesNotFailTheSend: the message is stored, and a reader still sees it. Losing
// a push costs latency, not the message.
func TestAFailedPublishDoesNotFailTheSend(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	f.outbox.err = errors.New("valkey is down")
	if _, _, err := f.svc.Send(context.Background(), alice, ch.ID, "hello", "", "k1"); err != nil {
		t.Fatalf("send with a broken publisher: %v", err)
	}
	if n := f.store.appendsTo(); n != 1 {
		t.Errorf("%d messages stored, want 1", n)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// TestReadPageSizes: no limit gets the generic default page, an explicit limit is honoured up to
// the maximum, and a larger one is clamped to it.
func TestReadPageSizes(t *testing.T) {
	f := newFixture(t)
	ch := f.global(t)
	f.doc.Rate = rules.Rate{Messages: 1000, WindowSeconds: 1, Burst: 1000}
	total := chat.MaxLimit + 20
	for i := range total {
		if _, _, err := f.svc.Send(context.Background(), alice, ch.ID, "m", "", "p"+itoa(i)); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	for limit, want := range map[int]int{
		0:                  chat.DefaultLimit,
		-1:                 chat.DefaultLimit,
		7:                  7,
		chat.MaxLimit:      chat.MaxLimit,
		chat.MaxLimit + 10: chat.MaxLimit,
	} {
		msgs, err := f.svc.Read(context.Background(), alice, ch.ID, 0, limit)
		if err != nil {
			t.Fatalf("read limit %d: %v", limit, err)
		}
		if len(msgs) != want {
			t.Errorf("limit %d returned %d messages, want %d", limit, len(msgs), want)
		}
	}
}

func (m *memStore) Before(_ context.Context, channelID string, before int64, limit int) ([]store.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []store.Message
	for _, msg := range m.messages[channelID] {
		if msg.Seq < before {
			all = append(all, msg)
		}
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	return all, nil
}
