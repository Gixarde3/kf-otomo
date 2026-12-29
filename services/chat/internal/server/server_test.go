package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/api"
	"github.com/otomo-live/otomo/services/chat/internal/chat"
	"github.com/otomo-live/otomo/services/chat/internal/config"
	"github.com/otomo-live/otomo/services/chat/internal/playerapi"
	"github.com/otomo-live/otomo/services/chat/internal/rules"
	"github.com/otomo-live/otomo/services/chat/internal/servicekey"
	"github.com/otomo-live/otomo/services/chat/internal/store"
	"github.com/otomo-live/otomo/services/gatepolicy/classtest"
)

// These tests drive the assembled handler — the real mux, the real guards, the real handlers — with
// an in-memory store and fake neighbours, so they cover the wire contract without a database or a
// socket. What a send is allowed to store is internal/chat's subject; here it is the status, the
// code and the JSON.

const (
	playerID = "11111111-1111-4111-8111-111111111111"
	partyID  = "33333333-3333-4333-8333-333333333333"
	// adapterKey is 32 random bytes, base64url: what generate-secrets.sh writes.
	adapterKey = "dGVzdC1rZXktdGhhdC1pcy1sb25nLWVub3VnaC1mb3ItMzItYnl0ZXM"
	otherKey   = "YW5vdGhlci1rZXktdGhhdC1pcy1sb25nLWVub3VnaC1mb3ItMzItYnk"
)

// memStore is store.Store in memory: a sequence per channel and one message per sender key. Its
// clock is the harness's, so a test that moves time moves the expiry with it.
type memStore struct {
	mu       sync.Mutex
	now      func() time.Time
	channels map[string]store.Channel
	nextSeq  map[string]int64
	messages map[string][]store.Message
	byKey    map[string]store.Message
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

func (m *memStore) EnsureChannel(_ context.Context, kind store.Kind, scope, title string, ttl time.Duration) (store.Channel, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := store.ChannelID(kind, scope)
	if ch, ok := m.channels[id]; ok {
		return ch, false, nil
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
	k := msg.ChannelID + "\x00" + msg.SenderID + "\x00" + sendKey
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

// fakeMembers answers every party read with yes: this harness serves one player, and the
// non-member case belongs to internal/chat, which owns the decision.
type fakeMembers struct{}

func (fakeMembers) InParty(context.Context, string, string) (bool, error) { return true, nil }

func (fakeMembers) InMatch(context.Context, string, string) (bool, error) { return true, nil }

// fakeOwnership knows about one attachment.
type fakeOwnership struct{}

func (fakeOwnership) Owns(_ context.Context, _, itemID string) (bool, error) {
	return itemID == "item.attachment.owned", nil
}

// noopPublisher discards what it is given: fan-out is internal/chat's subject, not the wire's.
type noopPublisher struct{}

func (noopPublisher) Publish(context.Context, string, []byte) error { return nil }

// harness is one assembled handler.
type harness struct {
	handler http.Handler
	store   *memStore
	svc     *chat.Service
	now     time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	keyPath := t.TempDir() + "/chat_adapter.key"
	if err := writeFile(keyPath, adapterKey); err != nil {
		t.Fatalf("write the key file: %v", err)
	}
	keys, err := servicekey.LoadKeys(map[servicekey.Role]string{servicekey.RoleAdapter: keyPath})
	if err != nil {
		t.Fatalf("LoadKeys: %v", err)
	}

	h := &harness{now: time.Now()}
	st := newMemStore(func() time.Time { return h.now })
	h.store = st
	doc := &rules.Rules{
		MaxLength:         140,
		Attachments:       rules.Attachments{Items: []string{"item.attachment.owned", "item.attachment.unowned"}, WithoutText: true},
		RetentionMessages: 500,
		Rate:              rules.Rate{Messages: 100, WindowSeconds: 1, Burst: 100},
		NGWords:           []string{"forbidden"},
		Expiry:            rules.Expiry{PartySeconds: 3600, MatchSeconds: 600},
	}
	svc := chat.New(st, fakeMembers{}, fakeOwnership{}, noopPublisher{}, func() *rules.Rules { return doc }, 0)
	svc.Now = func() time.Time { return h.now }
	h.svc = svc

	srv := New(config.Config{ReadTimeout: time.Second, WriteTimeout: time.Second}, Deps{
		Chat:    svc,
		Keys:    keys,
		Ready:   func(context.Context) error { return nil },
		Version: "test",
	})
	srv.SetReady(true)
	h.handler = srv.apiHandler()
	return h
}

// do sends one request as the harness's player with the adapter key.
func (h *harness) do(method, path, body string) *httptest.ResponseRecorder {
	return h.doAs(method, path, body, playerID, "Bearer "+adapterKey)
}

func (h *harness) doAs(method, path, body, player, auth string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if player != "" {
		req.Header.Set(api.HeaderPlayer, player)
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// code reads the COM-5 code out of a refusal.
func code(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q is not the error envelope: %v", rec.Body.String(), err)
	}
	return body.Error.Code
}

// TestTheAdapterKeyIsRequired: every route is behind the key, an unknown key is a 401, and an
// unknown path tells an unauthenticated caller nothing.
func TestTheAdapterKeyIsRequired(t *testing.T) {
	h := newHarness(t)
	path := "/internal/chat/channels/global/messages"

	if rec := h.doAs(http.MethodGet, path, "", playerID, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no key: status %d, want 401", rec.Code)
	}
	if rec := h.doAs(http.MethodGet, path, "", playerID, "Bearer "+otherKey); rec.Code != http.StatusUnauthorized {
		t.Errorf("unknown key: status %d, want 401", rec.Code)
	}
	if rec := h.doAs(http.MethodGet, "/internal/chat/nothing", "", playerID, ""); rec.Code != http.StatusNotFound {
		// The catch-all is unauthenticated on purpose, as it is on Session's and Patch's
		// internal listeners: a 401 for an unknown path would tell a caller which paths exist.
		t.Errorf("unknown path without a key: status %d, want 404", rec.Code)
	}
	if rec := h.doAs(http.MethodGet, "/internal/chat/nothing", "", playerID, "Bearer "+adapterKey); rec.Code != http.StatusNotFound {
		t.Errorf("unknown path with a key: status %d, want 404", rec.Code)
	}
}

// TestThePlayerHeaderIsRequired: the adapter names the player; a call without one has no
// authorisation decision to make.
func TestThePlayerHeaderIsRequired(t *testing.T) {
	h := newHarness(t)
	rec := h.doAs(http.MethodPost, "/internal/chat/channels", `{"kind":"global"}`, "", "Bearer "+adapterKey)
	if rec.Code != http.StatusBadRequest || code(t, rec) != chat.CodeInvalidRequest {
		t.Fatalf("status %d code %q, want 400 invalid_request", rec.Code, code(t, rec))
	}
	rec = h.doAs(http.MethodPost, "/internal/chat/channels", `{"kind":"global"}`, "not-a-uuid", "Bearer "+adapterKey)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed player: status %d, want 400", rec.Code)
	}
}

// TestResolveSendRead is the round trip an adapter makes.
func TestResolveSendRead(t *testing.T) {
	h := newHarness(t)

	rec := h.do(http.MethodPost, "/internal/chat/channels", `{"kind":"global"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("resolve: status %d body %s", rec.Code, rec.Body)
	}
	var resolved struct {
		Channel struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"channel"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resolved); err != nil {
		t.Fatalf("resolve body: %v", err)
	}
	if resolved.Channel.ID != "global" || resolved.Channel.Kind != "global" {
		t.Fatalf("channel = %+v", resolved.Channel)
	}
	path := "/internal/chat/channels/global/messages"

	rec = h.do(http.MethodPost, path, `{"body":"hello","key":"k1"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("send: status %d body %s", rec.Code, rec.Body)
	}
	var sent struct {
		Message struct {
			Seq      int64  `json:"seq"`
			SenderID string `json:"sender_id"`
			Body     string `json:"body"`
		} `json:"message"`
		Replayed bool `json:"replayed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sent); err != nil {
		t.Fatalf("send body: %v", err)
	}
	if sent.Message.Seq != 1 || sent.Message.Body != "hello" || sent.Message.SenderID != playerID || sent.Replayed {
		t.Fatalf("message = %+v replayed=%v", sent.Message, sent.Replayed)
	}

	// The replay is a 200 carrying the same message.
	rec = h.do(http.MethodPost, path, `{"body":"hello","key":"k1"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("replay: status %d body %s", rec.Code, rec.Body)
	}
	var replay struct {
		Message  struct{ Seq int64 } `json:"message"`
		Replayed bool                `json:"replayed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &replay); err != nil {
		t.Fatalf("replay body: %v", err)
	}
	if !replay.Replayed || replay.Message.Seq != 1 {
		t.Fatalf("replay = %+v", replay)
	}

	rec = h.do(http.MethodGet, path+"?after=0&limit=10", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("read: status %d body %s", rec.Code, rec.Body)
	}
	var read struct {
		ChannelID string `json:"channel_id"`
		Messages  []struct {
			Seq  int64  `json:"seq"`
			Body string `json:"body"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &read); err != nil {
		t.Fatalf("read body: %v", err)
	}
	if read.ChannelID != "global" || len(read.Messages) != 1 || read.Messages[0].Seq != 1 {
		t.Fatalf("read = %+v", read)
	}
}

// TestRefusalsOnTheWire keeps each refusal's status and code, because an adapter switches on them.
func TestRefusalsOnTheWire(t *testing.T) {
	h := newHarness(t)

	if rec := h.do(http.MethodPost, "/internal/chat/channels", `{"kind":"global"}`); rec.Code != http.StatusOK {
		t.Fatalf("resolve: status %d", rec.Code)
	}
	const path = "/internal/chat/channels/global/messages"

	for _, tc := range []struct {
		name   string
		body   string
		status int
		code   string
	}{
		{"an NG word", `{"body":"a forbidden word","key":"k1"}`, http.StatusUnprocessableEntity, chat.CodeRefusedWords},
		{"a message over the limit", `{"body":"` + strings.Repeat("a", 141) + `","key":"k2"}`, http.StatusUnprocessableEntity, chat.CodeTooLong},
		{"an empty message", `{"key":"k3"}`, http.StatusBadRequest, chat.CodeEmptyMessage},
		{"an attachment this instance does not list", `{"attachment":"item.nowhere","key":"k4"}`, http.StatusUnprocessableEntity, chat.CodeAttachmentUnknown},
		{"an attachment the player does not own", `{"attachment":"item.attachment.unowned","key":"k5"}`, http.StatusUnprocessableEntity, chat.CodeAttachmentNotOwned},
		{"no key at all", `{"body":"hello"}`, http.StatusBadRequest, chat.CodeInvalidRequest},
	} {
		rec := h.do(http.MethodPost, path, tc.body)
		if rec.Code != tc.status || code(t, rec) != tc.code {
			t.Errorf("%s: status %d code %q, want %d %s", tc.name, rec.Code, code(t, rec), tc.status, tc.code)
		}
	}

	// A channel that does not exist.
	rec := h.do(http.MethodGet, "/internal/chat/channels/party:none/messages", "")
	if rec.Code != http.StatusNotFound || code(t, rec) != chat.CodeNotFound {
		t.Errorf("unknown channel: status %d code %q", rec.Code, code(t, rec))
	}
}

// TestAnExpiredChannelIsGoneOnTheWire: 410, so an adapter can tell "too late" from "never existed".
func TestAnExpiredChannelIsGoneOnTheWire(t *testing.T) {
	h := newHarness(t)
	ch, _, err := h.store.EnsureChannel(context.Background(), store.KindParty, partyID, "", time.Hour)
	if err != nil {
		t.Fatalf("EnsureChannel: %v", err)
	}
	h.now = h.now.Add(2 * time.Hour)
	rec := h.do(http.MethodGet, "/internal/chat/channels/"+ch.ID+"/messages", "")
	if rec.Code != http.StatusGone || code(t, rec) != chat.CodeChannelExpired {
		t.Fatalf("status %d code %q, want 410 channel_expired", rec.Code, code(t, rec))
	}
}

// TestTheRouteTableIsWellFormed catches at test time a row no request could reach, and holds every
// row to the internal class (R26).
func TestTheRouteTableIsWellFormed(t *testing.T) {
	if err := CheckClasses(); err != nil {
		t.Fatalf("CheckClasses: %v", err)
	}
	seen := map[string]bool{}
	for _, rt := range specs() {
		if seen[rt.Pattern] {
			t.Errorf("%s is in the table twice", rt.Pattern)
		}
		seen[rt.Pattern] = true
		method, path, ok := strings.Cut(rt.Pattern, " ")
		if !ok || method == "" || !strings.HasPrefix(path, "/internal/chat/") {
			t.Errorf("%q is not \"METHOD /internal/chat/...\"", rt.Pattern)
		}
		if len(rt.Roles) == 0 {
			t.Errorf("%s names no caller role", rt.Pattern)
		}
	}
	for _, rt := range (&Server{}).routes() {
		if rt.Handler == nil {
			t.Errorf("%s has no handler", rt.Pattern)
		}
	}
}

// TestInternalRoutesAreInternal writes the API listener's table for
// ci/scripts/route-classes.sh, which holds R40's bound column to it, and fails on a row the registry
// refuses.
func TestInternalRoutesAreInternal(t *testing.T) {
	var rows []classtest.Row
	for _, rt := range specs() {
		method, path, _ := strings.Cut(rt.Pattern, " ")
		rows = append(rows, classtest.Row{Method: method, Path: path, Class: rt.Class})
	}
	// The player listener's rows ride in the same table: they are what the gateway binds players to.
	for _, rt := range playerSpecs() {
		method, path, _ := strings.Cut(rt.Pattern, " ")
		rows = append(rows, classtest.Row{Method: method, Path: path, Class: rt.Class})
	}
	classtest.Check(t, "chat", rows)
}

// TestCheckClassesRefusesToStart is R26 at start-up: a route with no class, or a class that is not
// internal, is an error that names the route.
func TestCheckClassesRefusesToStart(t *testing.T) {
	if err := checkClasses([]internalRoute{{Pattern: "POST /internal/chat/x"}}); err == nil {
		t.Error("a route with no class was accepted")
	} else if !strings.Contains(err.Error(), "/internal/chat/x") {
		t.Errorf("error does not name the route: %v", err)
	}
	if err := checkClasses([]internalRoute{{Pattern: "POST /internal/chat/x", Class: "chat.write"}}); err == nil {
		t.Error("a class outside the registry was accepted")
	}
	if err := checkClasses(nil); err == nil {
		t.Error("an empty table was accepted")
	}
}

// TestReadinessNamesWhatIsMissing: /readyz is what tells an operator why no traffic is served.
func TestReadinessNamesWhatIsMissing(t *testing.T) {
	srv := New(config.Config{}, Deps{
		Ready: func(context.Context) error { return nil },
	})
	rec := httptest.NewRecorder()
	srv.metricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d before SetReady, want 503", rec.Code)
	}
	srv.SetReady(true)
	rec = httptest.NewRecorder()
	srv.metricsHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d after SetReady, want 200", rec.Code)
	}
}

// writeFile writes the key file a harness loads.
func writeFile(path, text string) error {
	return os.WriteFile(path, []byte(text), 0o600)
}

// TestPlayerListenerServesOnlyItsRoutes: the player mux answers the three player routes behind a
// token and 404s everything else, and in particular does not serve the internal routes.
func TestPlayerListenerServesOnlyItsRoutes(t *testing.T) {
	h := newHarness(t)
	srv := New(config.Config{Player: config.Player{Addr: "127.0.0.1:0"}}, Deps{
		Chat:   h.svc,
		Player: &playerapi.API{Chat: h.svc, Verifier: noTokens{}},
	})
	handler := srv.playerHandler()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/api/player/chat/v1/channels/global/-/messages", http.StatusUnauthorized},
		{http.MethodPost, "/api/player/chat/v1/channels/global/-/messages", http.StatusUnauthorized},
		{http.MethodPost, "/api/player/chat/v1/channels/global/-/typing", http.StatusUnauthorized},
		{http.MethodPost, "/internal/chat/channels", http.StatusNotFound},
		{http.MethodGet, "/api/player/chat/v1/nothing", http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("%s %s: status %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
	// ...and the internal mux does not serve the player routes.
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/player/chat/v1/channels/global/-/messages", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("the internal listener served a player route: %d", rec.Code)
	}
	if err := CheckClasses(); err != nil {
		t.Errorf("CheckClasses: %v", err)
	}
}

type noTokens struct{}

func (noTokens) Verify(context.Context, string) (string, string) { return "", "missing_token" }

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
