package playerapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/chat"
	"github.com/otomo-live/otomo/services/chat/internal/fanout"
	"github.com/otomo-live/otomo/services/chat/internal/playerauth"
	"github.com/otomo-live/otomo/services/chat/internal/rules"
	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// These tests drive the player handlers with the real chat domain over an in-memory store and
// fake neighbours (membership, a token verifier, a translator that only records), so they cover
// the wire contract, the hold-back and the long poll without a database, a socket or Valkey.

const (
	alice = "11111111-1111-4111-8111-111111111111"
	bob   = "22222222-2222-4222-8222-222222222222"
	carol = "33333333-3333-4333-8333-333333333333"
	party = "party-1"
	base  = Prefix + "/channels/party/" + party
)

// memStore is store.Store in memory.
type memStore struct {
	mu       sync.Mutex
	now      func() time.Time
	channels map[string]store.Channel
	nextSeq  map[string]int64
	messages map[string][]store.Message
	byKey    map[string]store.Message
	ensures  atomic.Int64 // EnsureChannel calls: each is a write
	reads    atomic.Int64 // message reads (Messages and Before)
}

func newMemStore(now func() time.Time) *memStore {
	return &memStore{now: now, channels: map[string]store.Channel{}, nextSeq: map[string]int64{},
		messages: map[string][]store.Message{}, byKey: map[string]store.Message{}}
}

func (m *memStore) EnsureChannel(_ context.Context, kind store.Kind, scope, title string, ttl time.Duration) (store.Channel, bool, error) {
	m.ensures.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	id := store.ChannelID(kind, scope)
	if ch, ok := m.channels[id]; ok {
		return ch, false, nil
	}
	ch := store.Channel{ID: id, Kind: kind, ScopeRef: scope, Title: title, CreatedAt: m.now()}
	if ttl > 0 {
		ch.ExpiresAt = m.now().Add(ttl)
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
	k := msg.ChannelID + "\x00" + msg.SenderID + "\x00" + sendKey
	if existing, ok := m.byKey[k]; ok {
		return existing, false, nil
	}
	msg.Seq = m.nextSeq[msg.ChannelID]
	m.nextSeq[msg.ChannelID]++
	msg.SentAt = m.now()
	m.byKey[k] = msg
	m.messages[msg.ChannelID] = append(m.messages[msg.ChannelID], msg)
	return msg, true, nil
}

func (m *memStore) Before(_ context.Context, channelID string, before int64, limit int) ([]store.Message, error) {
	m.reads.Add(1)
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

func (m *memStore) Messages(_ context.Context, channelID string, after int64, limit int) ([]store.Message, error) {
	m.reads.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []store.Message
	for _, msg := range m.messages[channelID] {
		if msg.Seq > after && len(out) < limit {
			out = append(out, msg)
		}
	}
	return out, nil
}

// settle writes a translation result onto a stored message, as the worker does.
func (m *memStore) settle(channelID string, seq int64, state string, texts map[string]string) store.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	list := m.messages[channelID]
	for i := range list {
		if list[i].Seq == seq {
			list[i].Translation, list[i].Translations = state, texts
			return list[i]
		}
	}
	panic("no such message")
}

// members is the fake membership: alice and bob are in the party, carol is not.
type members struct{}

func (members) InParty(_ context.Context, player, _ string) (bool, error) {
	return player == alice || player == bob, nil
}
func (members) InMatch(context.Context, string, string) (bool, error) { return true, nil }

// tokens is the fake verifier: the token is the player's name.
type tokens struct{}

func (tokens) Verify(_ context.Context, token string) (string, string) {
	switch token {
	case "alice":
		return alice, ""
	case "bob":
		return bob, ""
	case "carol":
		return carol, ""
	case "":
		return "", playerauth.ReasonMissingToken
	default:
		return "", playerauth.ReasonInvalidSignature
	}
}

// hubPublisher stands in for Valkey: a publish wakes the hub's waiters directly.
type hubPublisher struct{ hub *fanout.Hub }

func (p hubPublisher) Publish(_ context.Context, channelID string, _ []byte) error {
	p.hub.Notify(channelID)
	return nil
}

type fakeTranslator struct{}

func (fakeTranslator) Enqueue(store.Message, rules.Translation) {}

type harness struct {
	t       *testing.T
	api     *API
	svc     *chat.Service
	store   *memStore
	hub     *fanout.Hub
	typing  *fanout.Memory
	offset  atomic.Int64 // nanoseconds added to the real clock
	handler http.Handler
}

func (h *harness) now() time.Time { return time.Now().Add(time.Duration(h.offset.Load())) }

func (h *harness) advance(d time.Duration) { h.offset.Add(int64(d)) }

func newHarness(t *testing.T, translating bool) *harness {
	t.Helper()
	h := &harness{t: t, hub: fanout.NewHub()}
	h.store = newMemStore(h.now)
	h.typing = &fanout.Memory{Hub: h.hub, Now: h.now}
	doc := &rules.Rules{
		MaxLength:         140,
		Attachments:       rules.Attachments{WithoutText: true},
		RetentionMessages: 500,
		Rate:              rules.Rate{Messages: 100, WindowSeconds: 1, Burst: 100},
		Expiry:            rules.Expiry{PartySeconds: 3600, MatchSeconds: 600},
	}
	if translating {
		doc.Translation = &rules.Translation{Languages: []string{"en", "zh", "pt-BR"}}
	}
	h.svc = chat.New(h.store, members{}, nil, hubPublisher{h.hub}, func() *rules.Rules { return doc }, 0)
	h.svc.Now = h.now
	if translating {
		h.svc.Translator = fakeTranslator{}
	}
	h.api = &API{
		Chat: h.svc, Verifier: tokens{}, Waker: h.hub, Typing: h.typing,
		Hold: 2500 * time.Millisecond, TypingTTL: 5 * time.Second, MaxWaiters: 4, Now: h.now,
	}
	mux := http.NewServeMux()
	for _, rt := range h.api.Routes() {
		mux.Handle(rt.Pattern, rt.Handler)
	}
	h.handler = mux
	return h
}

func (h *harness) do(method, path, token, body string) *httptest.ResponseRecorder {
	return h.doCtx(context.Background(), method, path, token, body)
}

func (h *harness) doCtx(ctx context.Context, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *harness) send(token, text, key string) *httptest.ResponseRecorder {
	return h.do(http.MethodPost, base+"/messages", token, `{"body":"`+text+`","key":"`+key+`"}`)
}

func (h *harness) read(token, query string) ReadResponse {
	h.t.Helper()
	rec := h.do(http.MethodGet, base+"/messages?"+query, token, "")
	if rec.Code != http.StatusOK {
		h.t.Fatalf("read %q: status %d body %s", query, rec.Code, rec.Body)
	}
	return decodeRead(h.t, rec)
}

func decodeRead(t *testing.T, rec *httptest.ResponseRecorder) ReadResponse {
	t.Helper()
	var r ReadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	return r
}

func code(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q is not the error envelope: %v", rec.Body, err)
	}
	return body.Error.Code
}

func TestATokenIsRequiredOnEveryRoute(t *testing.T) {
	h := newHarness(t, false)
	for _, rt := range []struct{ method, path string }{
		{http.MethodGet, base + "/messages"}, {http.MethodPost, base + "/messages"}, {http.MethodPost, base + "/typing"},
	} {
		if rec := h.do(rt.method, rt.path, "", "{}"); rec.Code != http.StatusUnauthorized || code(t, rec) != "missing_token" {
			t.Errorf("%s %s without a token: %d %s", rt.method, rt.path, rec.Code, rec.Body)
		}
		if rec := h.do(rt.method, rt.path, "forged", "{}"); rec.Code != http.StatusUnauthorized || code(t, rec) != "invalid_signature" {
			t.Errorf("%s %s with a bad token: %d %s", rt.method, rt.path, rec.Code, rec.Body)
		}
	}
}

func TestANonMemberIsRefused(t *testing.T) {
	h := newHarness(t, false)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"read":   h.do(http.MethodGet, base+"/messages", "carol", ""),
		"send":   h.send("carol", "hi", "k1"),
		"typing": h.do(http.MethodPost, base+"/typing", "carol", `{"typing":true}`),
	} {
		if rec.Code != http.StatusForbidden || code(t, rec) != chat.CodeNotAMember {
			t.Errorf("%s: %d %s, want 403 not_a_member", name, rec.Code, rec.Body)
		}
	}
}

func TestSendAndReadRoundTrip(t *testing.T) {
	h := newHarness(t, false)

	rec := h.send("alice", "boa partida", "k1")
	if rec.Code != http.StatusCreated {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}
	var sent struct{ Message MessageView }
	if err := json.Unmarshal(rec.Body.Bytes(), &sent); err != nil {
		t.Fatal(err)
	}
	if m := sent.Message; m.Seq != 1 || m.Sender != alice || m.Body != "boa partida" || m.Text != "boa partida" || m.Translated || m.Lang != "" {
		t.Errorf("sent %+v", m)
	}
	if rec := h.send("alice", "boa partida", "k1"); rec.Code != http.StatusOK {
		t.Errorf("a replayed key: %d, want 200", rec.Code)
	}
	if rec := h.send("alice", "", "k2"); rec.Code != http.StatusBadRequest || code(t, rec) != chat.CodeEmptyMessage {
		t.Errorf("an empty message: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do(http.MethodPost, base+"/messages", "alice", `{"body":"x"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("no key: %d", rec.Code)
	}
	h.send("bob", "hello", "k1")

	r := h.read("bob", "")
	if r.Channel != "party:"+party || len(r.Messages) != 2 || r.Cursor != 2 || r.Messages[0].Text != "boa partida" {
		t.Errorf("read %+v", r)
	}
	if r.Typing == nil || r.Messages[0].Attachment != "" {
		t.Errorf("shape %+v", r)
	}
	r = h.read("bob", "after=1")
	if len(r.Messages) != 1 || r.Messages[0].Seq != 2 || r.Cursor != 2 {
		t.Errorf("after=1: %+v", r)
	}
	r = h.read("bob", "after=2")
	if len(r.Messages) != 0 || r.Cursor != 2 {
		t.Errorf("after=2: %+v", r)
	}
}

func TestTextIsTheTranslationForTheReadersLanguage(t *testing.T) {
	h := newHarness(t, true)
	h.send("alice", "boa partida", "k1")
	h.send("alice", "ok", "k2")
	h.send("alice", "olá", "k3")
	ch := "party:" + party
	h.store.settle(ch, 1, store.TranslationDone, map[string]string{"en": "good game", "zh": "好局", "pt-BR": "boa partida!"})
	h.store.settle(ch, 2, store.TranslationDone, map[string]string{"en": "ok"}) // same as the body
	h.store.settle(ch, 3, store.TranslationFailed, nil)

	r := h.read("bob", "lang=en-US")
	if len(r.Messages) != 3 {
		t.Fatalf("%+v", r)
	}
	if m := r.Messages[0]; m.Text != "good game" || !m.Translated || m.Lang != "en" || m.Body != "boa partida" {
		t.Errorf("en: %+v", m)
	}
	if m := r.Messages[1]; m.Text != "ok" || m.Translated || m.Lang != "" {
		t.Errorf("a translation equal to the body is not a translation: %+v", m)
	}
	if m := r.Messages[2]; m.Text != "olá" || m.Translated {
		t.Errorf("failed: %+v", m)
	}
	if m := h.read("bob", "lang=zh-Hans-CN").Messages[0]; m.Text != "好局" || m.Lang != "zh" {
		t.Errorf("zh-Hans-CN: %+v", m)
	}
	if m := h.read("bob", "lang=pt").Messages[0]; m.Text != "boa partida!" || !m.Translated {
		t.Errorf("a declared pt-BR is read as pt: %+v", m)
	}
	for _, q := range []string{"", "lang=fr", "lang=klingon-tlh", "lang=%20%20", "lang=1234"} {
		if m := h.read("bob", q).Messages[0]; m.Text != "boa partida" || m.Translated || m.Lang != "" {
			t.Errorf("%q: %+v", q, m)
		}
	}
}

func TestNormalizeLang(t *testing.T) {
	for in, want := range map[string]string{
		"en": "en", "EN": "en", "en-US": "en", "en_US": "en", "zh-Hans-CN": "zh", "fil": "fil",
		"": "", "x": "", "english": "", "e1": "", "-": "",
	} {
		if got := NormalizeLang(in); got != want {
			t.Errorf("NormalizeLang(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAPendingMessageIsHeldBackUntilItSettles(t *testing.T) {
	h := newHarness(t, true)
	ch := "party:" + party
	h.send("alice", "boa partida", "k1")  // seq 1: stays pending
	h.send("alice", "tudo bem", "k2")     // seq 2: will settle first
	h.send("bob", "my own message", "k3") // seq 3: bob's own, never held

	r := h.read("bob", "lang=en")
	if len(r.Messages) != 0 || r.Cursor != 0 {
		t.Fatalf("pending messages were delivered: %+v", r)
	}
	if len(r.Typing) != 1 || r.Typing[0] != alice || r.TypingTag == "" {
		t.Errorf("the held sender is not shown typing: %+v", r)
	}

	// Seq 2 settles but seq 1 has not: order is kept, so nothing is delivered.
	h.store.settle(ch, 2, store.TranslationDone, map[string]string{"en": "all good"})
	if r := h.read("bob", "lang=en"); len(r.Messages) != 0 || r.Cursor != 0 {
		t.Fatalf("a later message jumped the queue: %+v", r)
	}

	h.store.settle(ch, 1, store.TranslationDone, map[string]string{"en": "good game"})
	r = h.read("bob", "lang=en")
	if len(r.Messages) != 3 || r.Cursor != 3 || r.Messages[0].Text != "good game" || r.Messages[1].Text != "all good" {
		t.Fatalf("after settling: %+v", r)
	}
	if len(r.Typing) != 0 || r.TypingTag != "" {
		t.Errorf("typing after release: %+v", r)
	}
}

func TestAHeldMessageIsDeliveredAsWrittenAfterTheHold(t *testing.T) {
	h := newHarness(t, true)
	h.send("alice", "boa partida", "k1")
	if r := h.read("bob", "lang=en"); len(r.Messages) != 0 {
		t.Fatalf("not held: %+v", r)
	}
	h.advance(2*time.Second + 400*time.Millisecond)
	if r := h.read("bob", "lang=en"); len(r.Messages) != 0 {
		t.Fatalf("released early: %+v", r)
	}
	h.advance(200 * time.Millisecond)
	r := h.read("bob", "lang=en")
	if len(r.Messages) != 1 || r.Messages[0].Text != "boa partida" || r.Messages[0].Translated || r.Cursor != 1 {
		t.Fatalf("after the hold: %+v", r)
	}
	if len(r.Typing) != 0 {
		t.Errorf("typing %v after the hold", r.Typing)
	}
}

func TestOwnMessagesAndOtherLanguagesAreNeverHeld(t *testing.T) {
	h := newHarness(t, true)
	h.send("alice", "boa partida", "k1")
	if r := h.read("alice", "lang=en"); len(r.Messages) != 1 {
		t.Errorf("the sender's own message was held: %+v", r)
	}
	// French is not one of the target languages: nothing will be translated for this reader, so
	// there is nothing to wait for.
	if r := h.read("bob", "lang=fr"); len(r.Messages) != 1 {
		t.Errorf("held for a language that is not translated: %+v", r)
	}
	if r := h.read("bob", ""); len(r.Messages) != 1 {
		t.Errorf("held with no language: %+v", r)
	}
}

func TestTypingSetTagAndExclusion(t *testing.T) {
	h := newHarness(t, false)
	if rec := h.do(http.MethodPost, base+"/typing", "alice", `{"typing":true}`); rec.Code != http.StatusNoContent {
		t.Fatalf("typing: %d %s", rec.Code, rec.Body)
	}
	r := h.read("bob", "")
	if len(r.Typing) != 1 || r.Typing[0] != alice || r.TypingTag == "" {
		t.Fatalf("bob sees %+v", r)
	}
	if own := h.read("alice", ""); len(own.Typing) != 0 || own.TypingTag != "" {
		t.Errorf("the reader sees themselves typing: %+v", own)
	}
	h.do(http.MethodPost, base+"/typing", "bob", `{"typing":true}`)
	if r2 := h.read("alice", ""); len(r2.Typing) != 1 || r2.Typing[0] != bob {
		t.Errorf("alice sees %+v", r2)
	}
	if r2 := h.read("bob", ""); len(r2.Typing) != 1 || r2.Typing[0] != alice || r2.TypingTag != r.TypingTag {
		t.Errorf("bob still sees %+v", r2)
	}
}

func TestTypingTagChangesWithTheSet(t *testing.T) {
	h := newHarness(t, false)
	h.do(http.MethodPost, base+"/typing", "alice", `{"typing":true}`)
	tagA := h.read("bob", "").TypingTag
	h.do(http.MethodPost, base+"/typing", "alice", `{"typing":false}`)
	tagNone := h.read("bob", "").TypingTag
	if tagA == "" || tagNone != "" || tagA == tagNone {
		t.Errorf("tags %q then %q", tagA, tagNone)
	}
	// A typing entry that is not refreshed lapses by itself.
	h.do(http.MethodPost, base+"/typing", "alice", `{"typing":true}`)
	h.advance(6 * time.Second)
	if r := h.read("bob", ""); len(r.Typing) != 0 {
		t.Errorf("typing outlived its TTL: %+v", r)
	}
	// Sending clears the sender's typing.
	h.do(http.MethodPost, base+"/typing", "alice", `{"typing":true}`)
	h.send("alice", "hi", "k1")
	if r := h.read("bob", ""); len(r.Typing) != 0 {
		t.Errorf("typing after a send: %+v", r)
	}
}

func TestTypingIsRateLimitedAndValidated(t *testing.T) {
	h := newHarness(t, false)
	var limited bool
	for i := 0; i < 6; i++ {
		rec := h.do(http.MethodPost, base+"/typing", "alice", `{"typing":true}`)
		if rec.Code == http.StatusTooManyRequests {
			limited = true
			if code(t, rec) != "rate_limited" || rec.Header().Get("Retry-After") == "" {
				t.Errorf("429: %s", rec.Body)
			}
		}
	}
	if !limited {
		t.Error("six typing updates in a row were all accepted")
	}
	h.advance(time.Second)
	if rec := h.do(http.MethodPost, base+"/typing", "alice", `{"typing":false}`); rec.Code != http.StatusNoContent {
		t.Errorf("after a second: %d", rec.Code)
	}
	for _, body := range []string{``, `{}`, `{"typing":"yes"}`, `{"typing":true,"x":1}`} {
		h.advance(time.Second)
		if rec := h.do(http.MethodPost, base+"/typing", "bob", body); rec.Code != http.StatusBadRequest {
			t.Errorf("body %q: %d", body, rec.Code)
		}
	}
}

func TestParametersAreValidated(t *testing.T) {
	h := newHarness(t, false)
	h.api.Kinds = []string{"party", "match", "global"}
	for _, q := range []string{"after=-1", "after=x", "limit=0", "limit=101", "limit=x", "wait=-1", "wait=26", "wait=x", "typing_tag=" + strings.Repeat("a", 129)} {
		rec := h.do(http.MethodGet, base+"/messages?"+q, "alice", "")
		if rec.Code != http.StatusBadRequest || code(t, rec) != chat.CodeInvalidRequest {
			t.Errorf("%s: %d %s", q, rec.Code, rec.Body)
		}
	}
	for _, path := range []string{
		Prefix + "/channels/lobby/x/messages",
		Prefix + "/channels/global/x/messages",
		Prefix + "/channels/party/-/messages",
		Prefix + "/channels/party/a.b/messages",
	} {
		if rec := h.do(http.MethodGet, path, "alice", ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	if rec := h.do(http.MethodGet, Prefix+"/channels/global/-/messages", "carol", ""); rec.Code != http.StatusOK {
		t.Errorf("global: %d %s", rec.Code, rec.Body)
	}
	for i := 0; i < 5; i++ {
		h.send("alice", "m", string(rune('a'+i)))
	}
	if r := h.read("bob", "after=0&limit=2"); len(r.Messages) != 2 || r.Cursor != 2 {
		t.Errorf("limit=2: %+v", r)
	}
	if r := h.read("bob", "limit=100&after=3"); len(r.Messages) != 2 || r.Cursor != 5 {
		t.Errorf("after=3: %+v", r)
	}
}

// parked starts a long poll in the background and waits until it is actually waiting.
func (h *harness) parked(token, query string) <-chan *httptest.ResponseRecorder {
	h.t.Helper()
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() { out <- h.do(http.MethodGet, base+"/messages?"+query, token, "") }()
	h.waitFor(func() bool { return h.hub.Waiters("party:"+party) > 0 })
	return out
}

func (h *harness) waitFor(cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			h.t.Fatal("condition never became true")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func result(t *testing.T, ch <-chan *httptest.ResponseRecorder, within time.Duration) ReadResponse {
	t.Helper()
	select {
	case rec := <-ch:
		if rec.Code != http.StatusOK {
			t.Fatalf("long poll: %d %s", rec.Code, rec.Body)
		}
		return decodeRead(t, rec)
	case <-time.After(within):
		t.Fatal("the long poll did not answer")
		return ReadResponse{}
	}
}

func TestLongPollWakesOnAMessage(t *testing.T) {
	h := newHarness(t, false)
	h.send("alice", "first", "k0")
	p := h.parked("bob", "after=1&wait=10")
	start := time.Now()
	h.send("alice", "second", "k1")
	r := result(t, p, 3*time.Second)
	if len(r.Messages) != 1 || r.Messages[0].Text != "second" || r.Cursor != 2 {
		t.Errorf("%+v", r)
	}
	if time.Since(start) > 2*time.Second {
		t.Errorf("woke after %v", time.Since(start))
	}
}

func TestLongPollWakesOnTypingAndOnlyWhenTheTagDiffers(t *testing.T) {
	h := newHarness(t, false)
	p := h.parked("bob", "wait=10")
	h.do(http.MethodPost, base+"/typing", "alice", `{"typing":true}`)
	r := result(t, p, 3*time.Second)
	if len(r.Messages) != 0 || len(r.Typing) != 1 || r.Typing[0] != alice || r.TypingTag == "" {
		t.Fatalf("%+v", r)
	}

	// A client that already holds the current tag keeps waiting through a refresh of the same set.
	p = h.parked("bob", "wait=1&typing_tag="+r.TypingTag)
	h.advance(time.Second)
	h.do(http.MethodPost, base+"/typing", "alice", `{"typing":true}`)
	start := time.Now()
	r2 := result(t, p, 3*time.Second)
	if time.Since(start) < 500*time.Millisecond {
		t.Errorf("answered at once for an unchanged typing set: %+v", r2)
	}
	if r2.TypingTag != r.TypingTag {
		t.Errorf("tag changed without the set changing: %q != %q", r2.TypingTag, r.TypingTag)
	}
}

func TestLongPollTimesOutEmpty(t *testing.T) {
	h := newHarness(t, false)
	start := time.Now()
	r := result(t, h.parked("bob", "wait=1"), 3*time.Second)
	if took := time.Since(start); took < 900*time.Millisecond || took > 2500*time.Millisecond {
		t.Errorf("answered after %v", took)
	}
	if len(r.Messages) != 0 || r.Cursor != 0 || r.Typing == nil {
		t.Errorf("%+v", r)
	}
	if h.hub.Waiters("party:"+party) != 0 {
		t.Error("the long poll's registration was left behind")
	}
}

func TestLongPollWakesWhenAHeldMessageSettlesAndWhenItsHoldEnds(t *testing.T) {
	h := newHarness(t, true)
	ch := "party:" + party
	h.send("alice", "boa partida", "k1")

	p := h.parked("bob", "lang=en&wait=10&typing_tag="+h.read("bob", "lang=en").TypingTag)
	h.store.settle(ch, 1, store.TranslationDone, map[string]string{"en": "good game"})
	h.svc.Republish(context.Background(), store.Message{ChannelID: ch, Seq: 1})
	r := result(t, p, 3*time.Second)
	if len(r.Messages) != 1 || r.Messages[0].Text != "good game" || !r.Messages[0].Translated {
		t.Fatalf("settled: %+v", r)
	}

	// The hold ending is a wake of its own: nobody publishes when time passes.
	h2 := newHarness(t, true)
	h2.api.Hold = 300 * time.Millisecond
	h2.send("alice", "tudo bem", "k1")
	tag := h2.read("bob", "lang=en").TypingTag
	start := time.Now()
	r = result(t, h2.parked("bob", "lang=en&wait=10&typing_tag="+tag), 3*time.Second)
	if len(r.Messages) != 1 || r.Messages[0].Translated || r.Messages[0].Text != "tudo bem" {
		t.Fatalf("hold ended: %+v", r)
	}
	if took := time.Since(start); took < 200*time.Millisecond || took > 2*time.Second {
		t.Errorf("released after %v, hold is 300ms", took)
	}
}

func TestLongPollStopsWhenTheRequestIsCancelled(t *testing.T) {
	h := newHarness(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		h.doCtx(ctx, http.MethodGet, base+"/messages?wait=20", "bob", "")
		close(done)
	}()
	h.waitFor(func() bool { return h.hub.Waiters("party:"+party) > 0 })
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the handler kept waiting after the client went")
	}
	h.waitFor(func() bool { return h.hub.Waiters("party:"+party) == 0 })
	// ...and its slot is free again.
	for i := 0; i < 4; i++ {
		if !h.api.acquire(bob) {
			t.Fatalf("slot %d is still taken", i)
		}
	}
}

func TestLongPollsPerPlayerAreBounded(t *testing.T) {
	h := newHarness(t, false)
	h.api.MaxWaiters = 2
	a := h.parked("bob", "wait=3")
	b := h.parked("bob", "wait=3")
	h.waitFor(func() bool { return h.hub.Waiters("party:"+party) == 2 })
	rec := h.do(http.MethodGet, base+"/messages?wait=3", "bob", "")
	if rec.Code != http.StatusTooManyRequests || code(t, rec) != CodeTooManyWaiters || rec.Header().Get("Retry-After") == "" {
		t.Errorf("third long poll: %d %s", rec.Code, rec.Body)
	}
	// Another player, and a plain read, are not affected.
	if rec := h.do(http.MethodGet, base+"/messages", "bob", ""); rec.Code != http.StatusOK {
		t.Errorf("plain read: %d", rec.Code)
	}
	h.send("alice", "go", "k1")
	result(t, a, 3*time.Second)
	result(t, b, 3*time.Second)
}

func TestARefusalDuringALongPollIsTheDomainsRefusal(t *testing.T) {
	h := newHarness(t, false)
	rec := h.do(http.MethodGet, base+"/messages?wait=5", "carol", "")
	if rec.Code != http.StatusForbidden || code(t, rec) != chat.CodeNotAMember {
		t.Errorf("%d %s", rec.Code, rec.Body)
	}
}

func TestNoAfterReadsTheLatestPage_AfterZeroTheBeginning(t *testing.T) {
	h := newHarness(t, false)
	for i := 1; i <= 6; i++ {
		h.send("alice", "m"+string(rune('0'+i)), "k"+string(rune('0'+i)))
	}
	r := h.read("bob", "limit=3")
	if len(r.Messages) != 3 || r.Messages[0].Seq != 4 || r.Messages[2].Seq != 6 || r.Cursor != 6 {
		t.Errorf("no after: %+v", r)
	}
	r = h.read("bob", "after=0&limit=3")
	if len(r.Messages) != 3 || r.Messages[0].Seq != 1 || r.Cursor != 3 {
		t.Errorf("after=0: %+v", r)
	}
	if r := h.read("bob", ""); len(r.Messages) != 6 || r.Cursor != 6 {
		t.Errorf("default limit: %+v", r)
	}
}

func TestLatestKeepsTheHoldBackRules(t *testing.T) {
	h := newHarness(t, true)
	h.send("alice", "um", "k1")
	h.send("alice", "dois", "k2")
	h.store.settle("party:"+party, 1, store.TranslationDone, map[string]string{"en": "one"})
	// seq 2 is pending: the older line is delivered, the pending one and its sender are held.
	r := h.read("bob", "lang=en")
	if len(r.Messages) != 1 || r.Messages[0].Text != "one" || r.Cursor != 1 || len(r.Typing) != 1 {
		t.Errorf("%+v", r)
	}
}

func TestOnlyTheConfiguredKindsAreServed(t *testing.T) {
	h := newHarness(t, false)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, Prefix + "/channels/global/-/messages", ""},
		{http.MethodPost, Prefix + "/channels/global/-/messages", `{"body":"x","key":"k"}`},
		{http.MethodPost, Prefix + "/channels/global/-/typing", `{"typing":true}`},
	} {
		rec := h.do(tc.method, tc.path, "alice", tc.body)
		if rec.Code != http.StatusNotFound || code(t, rec) != chat.CodeNotFound {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body)
		}
	}
	if rec := h.do(http.MethodGet, base+"/messages", "alice", ""); rec.Code != http.StatusOK {
		t.Errorf("party: %d", rec.Code)
	}
	h.api.Kinds = []string{"global"}
	if rec := h.do(http.MethodGet, Prefix+"/channels/global/-/messages", "carol", ""); rec.Code != http.StatusOK {
		t.Errorf("opted-in global: %d", rec.Code)
	}
	if rec := h.do(http.MethodGet, base+"/messages", "alice", ""); rec.Code != http.StatusNotFound {
		t.Errorf("party when only global is served: %d", rec.Code)
	}
}

func TestAnExistingChannelIsNotWrittenOnEveryRequest(t *testing.T) {
	h := newHarness(t, false)
	h.read("alice", "")
	if h.store.ensures.Load() != 1 {
		t.Fatalf("first read: %d ensures, want 1 (the channel is created)", h.store.ensures.Load())
	}
	h.read("bob", "")
	h.send("alice", "hi", "k1")
	h.do(http.MethodPost, base+"/typing", "alice", `{"typing":true}`)
	if n := h.store.ensures.Load(); n != 1 {
		t.Errorf("%d channel writes after four requests, want 1", n)
	}
	// Membership is still checked before anything is created.
	rec := h.do(http.MethodGet, Prefix+"/channels/party/other/messages", "carol", "")
	if rec.Code != http.StatusForbidden || h.store.ensures.Load() != 1 {
		t.Errorf("non-member: %d, ensures %d", rec.Code, h.store.ensures.Load())
	}
}

func TestATypingWakeDoesNotRereadMessages(t *testing.T) {
	h := newHarness(t, false)
	h.send("alice", "first", "k0")
	p := h.parked("bob", "after=1&wait=10")
	reads := h.store.reads.Load()
	h.do(http.MethodPost, base+"/typing", "alice", `{"typing":true}`)
	r := result(t, p, 3*time.Second)
	if len(r.Typing) != 1 || h.store.reads.Load() != reads {
		t.Errorf("typing %v, message reads %d -> %d", r.Typing, reads, h.store.reads.Load())
	}
}

func TestTheTypingLimiterEvictsStaleEntriesOnly(t *testing.T) {
	h := newHarness(t, false)
	for i := 0; i < 2000; i++ {
		h.api.typingAllowed("stale-" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + time.Duration(i).String())
	}
	h.advance(30 * time.Second)
	h.api.typingAllowed("fresh")
	h.api.typingAllowed("fresh")
	h.api.typingAllowed("fresh")
	h.api.typingAllowed("another")
	h.api.mu.Lock()
	n := len(h.api.typers)
	_, kept := h.api.typers["fresh"]
	h.api.mu.Unlock()
	if !kept || n > 3 {
		t.Errorf("%d entries after the sweep, fresh kept %v", n, kept)
	}
}
