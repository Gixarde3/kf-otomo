// Package playerapi is chat's player-facing API: the built-in player adapter.
//
// A game client speaks to it through the gateway with its own access token, and the handlers call
// the chat domain in-process — the same Resolve, Read and Send the internal routes call — so
// membership, the rules, the rate limit and idempotent send are not re-implemented here and every
// refusal keeps its code and its COM-5 envelope. What this package adds is what a client needs
// that the domain does not know about: the language a reader sees, holding a message back for a
// moment so its translation arrives with it, a long poll, and who is typing.
//
//	GET  /api/player/chat/v1/channels/{kind}/{scope}/messages   read, optionally long-polling
//	POST /api/player/chat/v1/channels/{kind}/{scope}/messages   send
//	POST /api/player/chat/v1/channels/{kind}/{scope}/typing     "I am typing" / "I stopped"
//	GET  /api/player/chat/v1/settings                            the player's translation choice
//	PUT  /api/player/chat/v1/settings                            set it (settings.go)
//
// kind is party, match or global; for global the scope segment is "-".
package playerapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/api"
	"github.com/otomo-live/otomo/services/chat/internal/chat"
	"github.com/otomo-live/otomo/services/chat/internal/fanout"
	"github.com/otomo-live/otomo/services/chat/internal/playerauth"
	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// The route patterns, in one place so the server's table and the tests agree.
const (
	Prefix         = "/api/player/chat/v1"
	ReadPattern    = "GET " + Prefix + "/channels/{kind}/{scope}/messages"
	SendPattern    = "POST " + Prefix + "/channels/{kind}/{scope}/messages"
	TypingPattern  = "POST " + Prefix + "/channels/{kind}/{scope}/typing"
	defaultLimit   = 50
	maxLimit       = 100
	maxWaitSeconds = 25
	maxTagLength   = 128
	// safetyPoll is how often a parked long poll re-reads on its own. A notification is what
	// normally wakes it; this is only what bounds the damage of one that never came.
	safetyPoll = 5 * time.Second
)

// Codes the player API adds to the domain's own.
const (
	CodeTooManyWaiters = "too_many_waiters"
	CodeRateLimited    = chat.CodeRateLimited
)

// Verifier checks a player's access token: the player's id, or the reason it was rejected.
type Verifier interface {
	Verify(ctx context.Context, token string) (playerID, reason string)
}

// Waker is the subscribe side of the fan-out: a wake whenever something about a channel changes.
// *fanout.Hub is the production one (fed by Valkey), and a test uses the same type directly.
type Waker interface {
	Watch(channelID string) (wake <-chan fanout.Wake, cancel func())
}

// API is the player listener's handlers.
type API struct {
	Chat     *chat.Service
	Verifier Verifier
	Waker    Waker
	Typing   fanout.Typing
	// Settings holds each player's translation choice (settings.go).
	Settings Settings

	// Hold is how long a pending translation may delay another player's message (counted from
	// its sent_at). TypingTTL is how long one typing=true lasts. MaxWaiters bounds the long polls
	// one player holds open.
	Hold       time.Duration
	TypingTTL  time.Duration
	MaxWaiters int
	// Kinds are the channel kinds this listener serves (CHAT_PLAYER_KINDS); empty means party and
	// match. A kind outside it is a 404 on every route.
	Kinds []string

	Now func() time.Time
	Log *slog.Logger

	mu        sync.Mutex
	waiting   map[string]int
	typers    map[string]*bucket
	lastSweep time.Time
}

func (a *API) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *API) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

// Route is one route of the listener: its pattern and its handler, behind the token check.
type Route struct {
	Pattern string
	Handler http.Handler
}

// Routes returns the table, every handler behind the player token.
func (a *API) Routes() []Route {
	return []Route{
		{ReadPattern, a.authenticated(a.read)},
		{SendPattern, a.authenticated(a.send)},
		{TypingPattern, a.authenticated(a.typing)},
		{SettingsGetPattern, a.authenticated(a.getSettings)},
		{SettingsPutPattern, a.authenticated(a.putSettings)},
	}
}

// Patterns are the table's patterns, for the route-class test.
func Patterns() []string {
	return []string{ReadPattern, SendPattern, TypingPattern, SettingsGetPattern, SettingsPutPattern}
}

type playerKey struct{}

// authenticated verifies the bearer token before the handler runs and hands it the player id the
// token names. The player is never read from anywhere else: no header, no path, no body.
func (a *API) authenticated(next func(w http.ResponseWriter, r *http.Request, player string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.Verifier == nil {
			api.WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "player tokens cannot be verified right now")
			return
		}
		player, reason := a.Verifier.Verify(r.Context(), playerauth.BearerToken(r))
		if reason != "" {
			api.WriteError(w, r, http.StatusUnauthorized, reason, playerauth.MessageFor(reason))
			return
		}
		next(w, r, player)
	})
}

// channel resolves the channel a path names, for a player: idempotent create, and membership
// enforced exactly as the internal resolve does. A refusal has been written when ok is false.
func (a *API) channel(w http.ResponseWriter, r *http.Request, player string) (store.Channel, bool) {
	kind := store.Kind(r.PathValue("kind"))
	scope := r.PathValue("scope")
	if !kind.Valid() {
		api.WriteError(w, r, http.StatusBadRequest, chat.CodeInvalidRequest, "kind must be party, match or global")
		return store.Channel{}, false
	}
	if !a.serves(kind) {
		api.WriteError(w, r, http.StatusNotFound, chat.CodeNotFound, "no such channel")
		return store.Channel{}, false
	}
	if kind == store.KindGlobal {
		if scope != "-" {
			api.WriteError(w, r, http.StatusBadRequest, chat.CodeInvalidRequest, "the global channel's scope segment is -")
			return store.Channel{}, false
		}
		scope = ""
	} else if !validScope(scope) {
		api.WriteError(w, r, http.StatusBadRequest, chat.CodeInvalidRequest, "the scope is the party or match id")
		return store.Channel{}, false
	}
	ch, err := a.Chat.Open(r.Context(), player, kind, scope)
	if err != nil {
		a.fail(w, r, err)
		return store.Channel{}, false
	}
	return ch, true
}

// serves reports whether this listener serves channels of a kind.
func (a *API) serves(kind store.Kind) bool {
	kinds := a.Kinds
	if len(kinds) == 0 {
		kinds = []string{string(store.KindParty), string(store.KindMatch)}
	}
	for _, k := range kinds {
		if k == string(kind) {
			return true
		}
	}
	return false
}

// validScope accepts what a party or match id can be: a short token of letters, digits, dashes
// and underscores. It keeps the id fit to be part of a channel id, a topic and a key.
func validScope(s string) bool {
	if s == "" || s == "-" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// fail answers an error from the domain: a refusal in its own code, anything else a 500 whose
// detail goes to the log.
func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	if api.WriteRefusal(w, r, err) {
		return
	}
	a.log().Error("chat player request failed", slog.String("path", r.URL.Path), slog.Any("error", err))
	api.WriteInternal(w, r)
}

// MessageView is a message on the player wire.
type MessageView struct {
	Seq    int64  `json:"seq"`
	Sender string `json:"sender"`
	// Body is what the sender wrote. Text is what to display: the translation into the reader's
	// language when there is one, else the body.
	Body       string `json:"body"`
	Text       string `json:"text"`
	Lang       string `json:"lang"`
	Translated bool   `json:"translated"`
	Attachment string `json:"attachment"`
	SentAt     string `json:"sent_at"`
}

func view(m store.Message, lang string) MessageView {
	v := MessageView{
		Seq: m.Seq, Sender: m.SenderID, Body: m.Body, Text: m.Body,
		Attachment: m.Attachment, SentAt: m.SentAt.UTC().Format(time.RFC3339Nano),
	}
	if text, ok := translation(m, lang); ok {
		v.Text, v.Lang, v.Translated = text, lang, true
	}
	return v
}

// translation is the stored translation a reader of lang sees: only when the message's
// translation is done, has that language, and differs from what was written.
func translation(m store.Message, lang string) (string, bool) {
	if lang == "" || m.Translation != store.TranslationDone || len(m.Translations) == 0 {
		return "", false
	}
	text, ok := m.Translations[lang]
	if !ok {
		// A document may declare "pt-BR"; the reader's language is normalised to "pt". Walk the
		// keys in order so the answer does not depend on map iteration.
		keys := make([]string, 0, len(m.Translations))
		for k := range m.Translations {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if NormalizeLang(k) == lang {
				text, ok = m.Translations[k], true
				break
			}
		}
	}
	text = strings.TrimSpace(text)
	if !ok || text == "" || text == strings.TrimSpace(m.Body) {
		return "", false
	}
	return text, true
}

// NormalizeLang reduces a language tag to its lowercase primary subtag: en-US is en, zh-Hans-CN is
// zh. Anything that is not a plain two or three letter language is "", which a reader gets as
// "no preference".
func NormalizeLang(tag string) string {
	tag = strings.ToLower(strings.TrimSpace(tag))
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	if len(tag) < 2 || len(tag) > 3 {
		return ""
	}
	for _, r := range tag {
		if r < 'a' || r > 'z' {
			return ""
		}
	}
	return tag
}

// ReadResponse is the body of a read.
type ReadResponse struct {
	Channel   string        `json:"channel"`
	Messages  []MessageView `json:"messages"`
	Typing    []string      `json:"typing"`
	TypingTag string        `json:"typing_tag"`
	Cursor    int64         `json:"cursor"`
}

// snapshot is one read of a channel as one reader sees it.
type snapshot struct {
	messages []MessageView
	cursor   int64
	typing   []string
	tag      string
	// holdUntil is when the earliest held message's hold ends; zero when nothing is held.
	holdUntil time.Time
	// typingExpires is when the earliest typing entry lapses; zero when none will.
	typingExpires time.Time
}

// snapshot reads after `after` and applies the reader's view: hold-back, the text for their
// language, and the typing set with the senders of held messages in it.
func (a *API) snapshot(ctx context.Context, player string, ch store.Channel, after int64, msgs []store.Message, lang string, holding bool) snapshot {
	var err error
	now := a.now()
	s := snapshot{messages: []MessageView{}, cursor: after}
	held := map[string]struct{}{}
	blocked := false
	for _, m := range msgs {
		pending := holding && m.Translation == store.TranslationPending && m.SenderID != player
		until := m.SentAt.Add(a.Hold)
		if pending && now.Before(until) {
			// Held: this message, and everything after it so the order a reader sees is the
			// order it was written. Its sender stays "typing" until the text arrives.
			held[m.SenderID] = struct{}{}
			if !blocked || until.Before(s.holdUntil) {
				s.holdUntil = until
			}
			blocked = true
			continue
		}
		if blocked {
			continue
		}
		s.messages = append(s.messages, view(m, lang))
		s.cursor = m.Seq
	}

	var typers []fanout.Typer
	if a.Typing != nil {
		typers, err = a.Typing.Active(ctx, ch.ID)
	}
	if err != nil {
		// Typing is a nicety with nothing behind it: say nobody is typing and carry on.
		a.log().Warn("cannot read who is typing", slog.String("channel_id", ch.ID), slog.Any("error", err))
		typers = nil
	}
	set := map[string]struct{}{}
	for _, t := range typers {
		if t.Player == player {
			continue
		}
		set[t.Player] = struct{}{}
		if s.typingExpires.IsZero() || t.Expires.Before(s.typingExpires) {
			s.typingExpires = t.Expires
		}
	}
	for p := range held {
		set[p] = struct{}{}
	}
	s.typing = make([]string, 0, len(set))
	for p := range set {
		s.typing = append(s.typing, p)
	}
	sort.Strings(s.typing)
	s.tag = typingTag(s.typing)
	return s
}

// fetch reads the messages a snapshot is made of: after a cursor when the client gave one, else
// the latest page, so a client joining a busy channel gets the recent lines and not the oldest.
func (a *API) fetch(ctx context.Context, player string, ch store.Channel, after int64, hasAfter bool, limit int) ([]store.Message, error) {
	if hasAfter {
		return a.Chat.Read(ctx, player, ch.ID, after, limit)
	}
	return a.Chat.Latest(ctx, player, ch.ID, limit)
}

// typingTag identifies a typing set: it changes when, and only when, the set does. The empty set
// is the empty string, so a client that has never been told anything and sees nobody typing is
// already in step.
func typingTag(players []string) string {
	if len(players) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(players, ",")))
	return hex.EncodeToString(sum[:8])
}

// read serves GET .../messages.
func (a *API) read(w http.ResponseWriter, r *http.Request, player string) {
	q := r.URL.Query()
	_, hasAfter := q["after"]
	after, ok := intParam(w, r, q.Get("after"), "after", 0, 0, 1<<62)
	if !ok {
		return
	}
	limitN, ok := intParam(w, r, q.Get("limit"), "limit", defaultLimit, 1, maxLimit)
	if !ok {
		return
	}
	waitN, ok := intParam(w, r, q.Get("wait"), "wait", 0, 0, maxWaitSeconds)
	if !ok {
		return
	}
	limit, waitSeconds := int(limitN), int(waitN)
	tag := q.Get("typing_tag")
	if len(tag) > maxTagLength {
		api.WriteError(w, r, http.StatusBadRequest, chat.CodeInvalidRequest, "typing_tag is too long")
		return
	}
	lang := NormalizeLang(q.Get("lang"))

	if waitSeconds > 0 {
		if !a.acquire(player) {
			w.Header().Set("Retry-After", "1")
			api.WriteError(w, r, http.StatusTooManyRequests, CodeTooManyWaiters, "too many long polls are open for this player")
			return
		}
		defer a.release(player)
	}

	ch, ok := a.channel(w, r, player)
	if !ok {
		return
	}
	holding := a.holds(ch, lang)

	// Register before the first read so a message that lands between the read and the wait wakes
	// the wait instead of being slept through.
	var wake <-chan fanout.Wake
	if waitSeconds > 0 && a.Waker != nil {
		var cancel func()
		wake, cancel = a.Waker.Watch(ch.ID)
		defer cancel()
	}
	deadline := a.now().Add(time.Duration(waitSeconds) * time.Second)

	var msgs []store.Message
	fetch := true
	for {
		if fetch {
			var err error
			msgs, err = a.fetch(r.Context(), player, ch, after, hasAfter, limit)
			if err != nil {
				a.fail(w, r, err)
				return
			}
		}
		s := a.snapshot(r.Context(), player, ch, after, msgs, lang, holding)
		now := a.now()
		if waitSeconds == 0 || len(s.messages) > 0 || s.tag != tag || !now.Before(deadline) {
			api.WriteJSON(w, http.StatusOK, ReadResponse{
				Channel: ch.ID, Messages: s.messages, Typing: s.typing, TypingTag: s.tag, Cursor: s.cursor,
			})
			return
		}

		// Park until something can have changed: a notification, a held message's hold ending, a
		// typing entry lapsing, the poll's own deadline, or the safety re-read.
		next := now.Add(safetyPoll)
		for _, t := range []time.Time{deadline, s.holdUntil, s.typingExpires} {
			if !t.IsZero() && t.Before(next) {
				next = t
			}
		}
		timer := time.NewTimer(max(next.Sub(now), time.Millisecond))
		select {
		case <-r.Context().Done():
			timer.Stop()
			return
		case kind := <-wake:
			// A typing-only wake changes nothing about the messages: reuse what was read, and
			// only look at who is typing again.
			fetch = kind&fanout.WakeMessages != 0
		case <-timer.C:
			fetch = true
		}
		timer.Stop()
	}
}

// holds reports whether another player's pending message is held back from this reader: only
// when the channel's translation is on and the reader's language is one it translates into.
func (a *API) holds(ch store.Channel, lang string) bool {
	if lang == "" || a.Hold <= 0 || a.Chat.Rules == nil {
		return false
	}
	doc := a.Chat.Rules()
	if doc == nil || !doc.Translation.Translates(string(ch.Kind)) {
		return false
	}
	for _, l := range doc.Translation.Languages {
		if NormalizeLang(l) == lang {
			return true
		}
	}
	return false
}

// intParam parses an optional non-negative integer query parameter within [lo, hi].
func intParam(w http.ResponseWriter, r *http.Request, raw, name string, def, lo, hi int64) (int64, bool) {
	if raw == "" {
		return def, true
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < lo || n > hi {
		api.WriteError(w, r, http.StatusBadRequest, chat.CodeInvalidRequest,
			name+" must be a whole number from "+strconv.FormatInt(lo, 10)+" to "+strconv.FormatInt(hi, 10))
		return 0, false
	}
	return n, true
}

// acquire takes one of a player's long-poll slots.
func (a *API) acquire(player string) bool {
	limit := a.MaxWaiters
	if limit <= 0 {
		limit = 4
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting == nil {
		a.waiting = map[string]int{}
	}
	if a.waiting[player] >= limit {
		return false
	}
	a.waiting[player]++
	return true
}

func (a *API) release(player string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.waiting[player] <= 1 {
		delete(a.waiting, player)
		return
	}
	a.waiting[player]--
}

type sendBody struct {
	Body       string `json:"body"`
	Key        string `json:"key"`
	Attachment string `json:"attachment"`
}

// send serves POST .../messages.
func (a *API) send(w http.ResponseWriter, r *http.Request, player string) {
	var body sendBody
	if err := api.Decode(r, &body); err != nil {
		api.WriteError(w, r, http.StatusBadRequest, chat.CodeInvalidRequest, "request body is not the documented JSON: "+err.Error())
		return
	}
	ch, ok := a.channel(w, r, player)
	if !ok {
		return
	}
	m, replayed, err := a.Chat.Send(r.Context(), player, ch.ID, body.Body, body.Attachment, body.Key)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	// Speaking ends typing. Best effort: a typing indicator that lingers its TTL is not an error.
	if a.Typing != nil {
		if err := a.Typing.Set(r.Context(), ch.ID, player, false, 0); err != nil {
			a.log().Warn("cannot clear typing after a send", slog.String("channel_id", ch.ID), slog.Any("error", err))
		}
	}
	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
	}
	api.WriteJSON(w, status, struct {
		Message MessageView `json:"message"`
	}{view(m, "")})
}

type typingBody struct {
	Typing *bool `json:"typing"`
}

// typing serves POST .../typing.
func (a *API) typing(w http.ResponseWriter, r *http.Request, player string) {
	var body typingBody
	if err := api.Decode(r, &body); err != nil || body.Typing == nil {
		api.WriteError(w, r, http.StatusBadRequest, chat.CodeInvalidRequest, `the body is {"typing": true|false}`)
		return
	}
	if wait := a.typingAllowed(player); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		api.WriteError(w, r, http.StatusTooManyRequests, CodeRateLimited, "typing updates are limited to about two a second")
		return
	}
	if err := a.Chat.CheckWrite(r.Context(), player); err != nil {
		a.fail(w, r, err)
		return
	}
	ch, ok := a.channel(w, r, player)
	if !ok {
		return
	}
	if a.Typing == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ttl := a.TypingTTL
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	if err := a.Typing.Set(r.Context(), ch.ID, player, *body.Typing, ttl); err != nil {
		// Typing is ephemeral and optional: say so rather than failing a player's chat.
		a.log().Warn("cannot record typing", slog.String("channel_id", ch.ID), slog.Any("error", err))
		if !errors.Is(err, context.Canceled) {
			api.WriteError(w, r, http.StatusServiceUnavailable, "typing_unavailable", "typing cannot be shown right now")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// bucket is a token bucket for typing updates: two a second, a burst of two.
type bucket struct {
	tokens float64
	last   time.Time
}

const (
	typingRate  = 2.0
	typingBurst = 2.0
)

// typingAllowed spends a token for player and returns 0, or the seconds to wait.
func (a *API) typingAllowed(player string) int {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.typers == nil {
		a.typers = map[string]*bucket{}
	}
	// Evict what has sat idle long enough to be full again, at most once a second, so the map
	// holds the players who typed recently and never grows without bound.
	if len(a.typers) > 1024 && now.Sub(a.lastSweep) >= time.Second {
		a.lastSweep = now
		for p, b := range a.typers {
			if now.Sub(b.last) > 10*time.Second {
				delete(a.typers, p)
			}
		}
	}
	b, ok := a.typers[player]
	if !ok {
		b = &bucket{tokens: typingBurst, last: now}
		a.typers[player] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(typingBurst, b.tokens+elapsed*typingRate)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return 0
	}
	return 1
}
