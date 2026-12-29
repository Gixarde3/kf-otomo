// Package chat is the chat domain: which channel a player may read or write, what a message
// may contain, and what happens to it once it is accepted.
//
// It is deliberately the only place the policy lives. The HTTP handlers parse and answer;
// the store keeps rows; membership and item ownership are answers this package asks Session
// and Economy for and never rows it keeps. Everything that decides "refused" or "accepted"
// is here, which is why the tests that matter are here too: they drive a Service with a
// fake Session and a fake Economy and assert the refusals, without a database or a socket.
package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/chat/internal/rules"
	"github.com/otomo-live/otomo/services/chat/internal/store"
	"github.com/otomo-live/otomo/services/chat/internal/translate"
)

// Membership is the platform's answer about who is in a party or a match: Session's for a party,
// the Matchmaker's for a match. It is an interface rather than a client so the policy tests can
// answer it directly: a channel's authorisation is the thing under test, not the HTTP contract
// behind it.
type Membership interface {
	// InParty reports whether playerID is a member of partyID.
	InParty(ctx context.Context, playerID, partyID string) (bool, error)
	// InMatch reports whether playerID was one of matchID's players.
	InMatch(ctx context.Context, playerID, matchID string) (bool, error)
}

// Ownership is Economy's answer about whether a player owns an item. An attachment is an item
// id, so this is the only ownership question chat asks.
type Ownership interface {
	Owns(ctx context.Context, playerID, itemID string) (bool, error)
}

// Publisher is the fan-out: one call per stored message, so every adapter can push it to
// its own socket. Chat does not push to sockets itself and knows nothing about them.
type Publisher interface {
	Publish(ctx context.Context, channelID string, payload []byte) error
}

// Translator is told about a message stored pending, which is already in the translation queue
// (the queue is the pending rows, claimed by any chat copy): Enqueue only wakes this copy's
// worker so a live send is translated at once. It never blocks: the send has already been
// answered by the time the engine runs.
type Translator interface {
	Enqueue(m store.Message, rule rules.Translation)
}

// Consent is where a sender's translation choice is read (*store.Store implements it).
type Consent interface {
	TranslationConsent(ctx context.Context, playerID string) (*bool, error)
}

// Store is the message store this package needs. It is an interface so the policy tests can
// answer it without a database: what a send is allowed to store is the thing under test here,
// and *store.Store's own semantics are covered against real Postgres in that package.
type Store interface {
	EnsureChannel(ctx context.Context, kind store.Kind, scope, title string, ttl time.Duration) (store.Channel, bool, error)
	Channel(ctx context.Context, id string) (store.Channel, error)
	Append(ctx context.Context, m store.Message, key string, retention int, ttl time.Duration) (store.Message, bool, error)
	Messages(ctx context.Context, channelID string, after int64, limit int) ([]store.Message, error)
	// Before returns up to limit messages with seq < before, oldest first.
	Before(ctx context.Context, channelID string, before int64, limit int) ([]store.Message, error)
}

// Service is the chat domain over a store, two other services and a publisher.
type Service struct {
	Store      Store
	Membership Membership
	Ownership  Ownership
	Publisher  Publisher
	// Translator is nil when the deployment runs no translation engine; chat.rules'
	// translation block is then ignored and messages carry no translation state.
	Translator Translator
	// Consent is the senders' translation choices. Nil treats every sender as not having chosen,
	// so chat.rules' require_opt_in alone decides.
	Consent Consent

	// Rules returns the chat.rules document in force, or nil before the first good one.
	// A nil answer refuses every send: no length, no attachment set and no NG list is not a
	// permissive chat, it is a chat nobody configured.
	Rules func() *rules.Rules

	// CacheTTL is how long one membership answer is reused. Zero disables the cache.
	CacheTTL time.Duration

	// Now is the clock. Tests set it; production leaves it nil for time.Now.
	Now func() time.Time
	Log *slog.Logger

	// Age and MinorPolicy are the age gate (CHAT_MINOR_POLICY): set by EnableAgeGate, nil and
	// off by default, which asks Session nothing.
	Age         AgeGate
	MinorPolicy MinorPolicy

	cache    *memberCache
	ageCache *memberCache
	limiter  *limiter

	sends     *prometheus.CounterVec
	publishes *prometheus.CounterVec
}

// The refusal codes. They are the machine-readable half of the COM-5 envelope and are
// stable: an adapter switches on them, so a rename is a breaking change.
const (
	CodeInvalidRequest        = "invalid_request"
	CodeNotFound              = "not_found"
	CodeChannelExpired        = "channel_expired"
	CodeNotAMember            = "not_a_member"
	CodeMembershipUnavailable = "membership_unavailable"
	CodeOwnershipUnavailable  = "ownership_unavailable"
	CodeNotConfigured         = "not_configured"
	CodeEmptyMessage          = "empty_message"
	CodeTooLong               = "too_long"
	CodeRefusedWords          = "refused_words"
	CodeTextRequired          = "text_required"
	CodeAttachmentUnknown     = "attachment_unknown"
	CodeAttachmentNotOwned    = "attachment_not_owned"
	CodeRateLimited           = "rate_limited"
	CodeInternal              = "internal_error"
)

// Refusal is a request this service will not carry out, with the status and code the
// handler answers. It is an error so the policy can return it from anywhere and the handler
// can find it with errors.As.
type Refusal struct {
	Status  int
	Code    string
	Message string
	// RetryAfter is seconds, for the one refusal where waiting helps.
	RetryAfter int
}

func (e *Refusal) Error() string { return e.Code + ": " + e.Message }

// Refuse builds a refusal; it exists so the constructors below read as one line.
func Refuse(status int, code, format string, args ...any) *Refusal {
	return &Refusal{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

// New returns a Service with its cache, limiter and metrics built. Rules, Membership,
// Ownership, Publisher and Store are the caller's; a missing one is a programming error
// rather than a quiet default, except Now and Log, which have obvious ones.
func New(store Store, membership Membership, ownership Ownership, publisher Publisher, rulesFn func() *rules.Rules, cacheTTL time.Duration) *Service {
	s := &Service{
		Store:      store,
		Membership: membership,
		Ownership:  ownership,
		Publisher:  publisher,
		Rules:      rulesFn,
		CacheTTL:   cacheTTL,
		Log:        slog.Default(),
	}
	s.cache = newMemberCache(cacheTTL, s.clock)
	s.limiter = newLimiter(rulesFn, s.clock)
	s.sends = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "chat_sends_total",
		Help: "Sends by result: stored, replayed, or the refusal code that stopped it.",
	}, []string{"result"})
	s.publishes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "chat_publishes_total",
		Help: "Fan-out publishes by result. A failed publish loses no message: the row is already committed.",
	}, []string{"result"})
	return s
}

// Collectors are the service's metrics, for the server's registry.
func (s *Service) Collectors() []prometheus.Collector {
	return []prometheus.Collector{s.sends, s.publishes}
}

// clock is the time source, with the nil-means-time.Now default in one place.
func (s *Service) clock() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Resolve returns the channel for a kind and scope, creating it when it does not exist.
//
// For a party or match channel the caller must be a member: an adapter that could open a
// channel on someone else's party would be a way to read it. The global channel needs
// nothing but a player, which is what makes it the one channel a new player can use.
func (s *Service) Resolve(ctx context.Context, playerID string, kind store.Kind, scope, title string) (store.Channel, error) {
	return s.resolve(ctx, playerID, kind, scope, title, false)
}

// Open is Resolve for a caller that touches a channel on every request, as the player API does:
// membership is checked first, as in Resolve, but then the channel is looked up and only created
// when it does not exist, so a read of an existing channel writes nothing. It takes no title.
func (s *Service) Open(ctx context.Context, playerID string, kind store.Kind, scope string) (store.Channel, error) {
	return s.resolve(ctx, playerID, kind, scope, "", true)
}

func (s *Service) resolve(ctx context.Context, playerID string, kind store.Kind, scope, title string, lookupFirst bool) (store.Channel, error) {
	if playerID == "" {
		return store.Channel{}, Refuse(400, CodeInvalidRequest, "a player is required")
	}
	if !kind.Valid() {
		return store.Channel{}, Refuse(400, CodeInvalidRequest, "kind must be global, party or match")
	}
	if err := s.ageAllows(ctx, playerID, false); err != nil {
		return store.Channel{}, err
	}
	if err := validTitle(title); err != nil {
		return store.Channel{}, err
	}

	var ttl time.Duration
	if kind.Scoped() {
		if scope == "" {
			return store.Channel{}, Refuse(400, CodeInvalidRequest, "a %s channel needs a scope id", kind)
		}
		r := s.rules()
		if r == nil {
			return store.Channel{}, Refuse(503, CodeNotConfigured, "chat.rules has not loaded yet")
		}
		// The channel is created only for a member: creating it is the act that makes it
		// readable, so it cannot be done on someone else's behalf.
		ch := store.Channel{Kind: kind, ScopeRef: scope}
		if err := s.authorize(ctx, ch, playerID); err != nil {
			return store.Channel{}, err
		}
		ttl = s.lifetime(r, kind)
	}

	if lookupFirst {
		ch, err := s.Store.Channel(ctx, store.ChannelID(kind, scope))
		if err == nil {
			return ch, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return store.Channel{}, err
		}
	}
	ch, _, err := s.Store.EnsureChannel(ctx, kind, scope, title, ttl)
	if err != nil {
		return store.Channel{}, err
	}
	return ch, nil
}

// Read returns a channel's messages after a cursor, oldest first.
//
// limit is clamped rather than refused: a caller asking for more than the page size gets a
// page, which is what a client that guessed a large number wants.
func (s *Service) Read(ctx context.Context, playerID, channelID string, after int64, limit int) ([]store.Message, error) {
	if playerID == "" {
		return nil, Refuse(400, CodeInvalidRequest, "a player is required")
	}
	if after < 0 {
		return nil, Refuse(400, CodeInvalidRequest, "after must not be negative")
	}
	if err := s.ageAllows(ctx, playerID, false); err != nil {
		return nil, err
	}
	ch, err := s.channel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, ch, playerID); err != nil {
		return nil, err
	}
	return s.Store.Messages(ctx, ch.ID, after, clampLimit(limit))
}

// Latest returns a channel's newest messages, oldest first: what a reader joining a busy channel
// wants, rather than its oldest page. Authorisation is Read's.
func (s *Service) Latest(ctx context.Context, playerID, channelID string, limit int) ([]store.Message, error) {
	if playerID == "" {
		return nil, Refuse(400, CodeInvalidRequest, "a player is required")
	}
	if err := s.ageAllows(ctx, playerID, false); err != nil {
		return nil, err
	}
	ch, err := s.channel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, ch, playerID); err != nil {
		return nil, err
	}
	return s.Store.Before(ctx, ch.ID, math.MaxInt64, clampLimit(limit))
}

// Send validates, rate-limits, stores and publishes one message.
//
// The order is the cost order, and it is deliberate:
//
//	policy that is local and cheap (length, the NG list, whether the attachment is one this
//	instance has at all) before anything leaves the process;
//	then the rate limit, so an abusive client cannot turn its own flood into one call per
//	message on Economy;
//	then ownership, which is the only remote question a send asks;
//	then the row, then the fan-out.
//
// `replayed` is true when the caller's key had already been used: the same message comes
// back and nothing new is stored or published.
func (s *Service) Send(ctx context.Context, playerID, channelID, body, attachment, key string) (store.Message, bool, error) {
	if playerID == "" {
		return store.Message{}, false, Refuse(400, CodeInvalidRequest, "a player is required")
	}
	if key == "" {
		return store.Message{}, false, Refuse(400, CodeInvalidRequest, "key is required: a retried send must not post twice")
	}
	if err := s.ageAllows(ctx, playerID, true); err != nil {
		var refusal *Refusal
		if errors.As(err, &refusal) {
			s.sends.WithLabelValues(refusal.Code).Inc()
		}
		return store.Message{}, false, err
	}

	r := s.rules()
	if r == nil {
		return store.Message{}, false, Refuse(503, CodeNotConfigured, "chat.rules has not loaded yet")
	}

	ch, err := s.channel(ctx, channelID)
	if err != nil {
		return store.Message{}, false, err
	}
	if err := s.authorize(ctx, ch, playerID); err != nil {
		return store.Message{}, false, err
	}

	body = trimSpace(body)
	attachment = trimSpace(attachment)
	if err := s.inspect(r, body, attachment); err != nil {
		var refusal *Refusal
		if errors.As(err, &refusal) {
			s.sends.WithLabelValues(refusal.Code).Inc()
		}
		return store.Message{}, false, err
	}

	allowed, retryAfter := s.limiter.allow(playerID + "\x00" + ch.ID)
	if !allowed {
		s.sends.WithLabelValues(CodeRateLimited).Inc()
		refusal := Refuse(429, CodeRateLimited, "at most %d messages per %ds in a channel", r.Rate.Messages, r.Rate.WindowSeconds)
		refusal.RetryAfter = retryAfter
		return store.Message{}, false, refusal
	}

	if attachment != "" {
		if s.Ownership == nil {
			return store.Message{}, false, Refuse(503, CodeOwnershipUnavailable, "cannot check attachment ownership right now")
		}
		owns, err := s.Ownership.Owns(ctx, playerID, attachment)
		if err != nil {
			// Fail closed, and say which way: an unavailable Economy is not "you do not own
			// it", which would be a refusal the player cannot understand or fix.
			s.sends.WithLabelValues(CodeOwnershipUnavailable).Inc()
			s.log().Error("ownership unavailable; refusing an attachment", slog.String("player_id", playerID), slog.Any("error", err))
			return store.Message{}, false, Refuse(503, CodeOwnershipUnavailable, "cannot check attachment ownership right now")
		}
		if !owns {
			s.sends.WithLabelValues(CodeAttachmentNotOwned).Inc()
			return store.Message{}, false, Refuse(422, CodeAttachmentNotOwned, "you do not own that attachment")
		}
	}

	// The translation state goes into the same INSERT as the message: a reader must never see a
	// message that will be translated without seeing that it is pending.
	translation := ""
	if s.Translator != nil && r.Translation.Translates(string(ch.Kind)) && s.consents(ctx, r.Translation, playerID) {
		translation = store.TranslationPending
		if !translate.Translatable(body) {
			translation = store.TranslationSkipped
		}
	}
	m, created, err := s.Store.Append(ctx, store.Message{
		ChannelID:   ch.ID,
		SenderID:    playerID,
		Body:        body,
		Attachment:  attachment,
		Translation: translation,
	}, key, r.RetentionMessages, s.lifetime(r, ch.Kind))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Message{}, false, Refuse(404, CodeNotFound, "no such channel")
		}
		return store.Message{}, false, err
	}
	if !created {
		s.sends.WithLabelValues("replayed").Inc()
		return m, true, nil
	}

	s.sends.WithLabelValues("stored").Inc()
	s.publish(ctx, m)
	if m.Translation == store.TranslationPending {
		s.Translator.Enqueue(m, *r.Translation)
	}
	return m, false, nil
}

// consents reports whether the sender's choice allows their message to be sent to the translation
// engine. A choice that cannot be read is treated as a refusal: the message is stored untranslated,
// which loses a translation, rather than sent without consent.
func (s *Service) consents(ctx context.Context, t *rules.Translation, playerID string) bool {
	if s.Consent == nil {
		return t.Consents(nil)
	}
	c, err := s.Consent.TranslationConsent(ctx, playerID)
	if err != nil {
		s.log().Warn("cannot read a sender's translation choice; storing the message untranslated", slog.Any("error", err))
		return false
	}
	return t.Consents(c)
}

// inspect is the policy a message has to satisfy before anything else happens to it. None
// of these refusals stores anything, which is what the NG rule means: a refused message is
// not a message that was hidden afterwards.
func (s *Service) inspect(r *rules.Rules, body, attachment string) error {
	if body == "" && attachment == "" {
		return Refuse(400, CodeEmptyMessage, "a message needs a body or an attachment")
	}
	if body == "" && !r.Attachments.WithoutText {
		return Refuse(422, CodeTextRequired, "this instance does not allow an attachment without a message")
	}
	if n := len([]rune(body)); n > r.MaxLength {
		return Refuse(422, CodeTooLong, "a message is at most %d characters, this one is %d", r.MaxLength, n)
	}
	if word := r.Refusal(body); word != "" {
		// The word itself goes to the log, never to the caller: telling a client which word
		// tripped the list is how a list gets mapped one probe at a time.
		s.log().Info("message refused by the NG list", slog.String("word", word))
		return Refuse(422, CodeRefusedWords, "the message contains a word this instance refuses")
	}
	if attachment == "" {
		return nil
	}
	if !r.PermitsAttachment(attachment) {
		return Refuse(422, CodeAttachmentUnknown, "%q is not an attachment this instance knows", attachment)
	}
	return nil
}

// channel loads a channel and refuses one whose lifetime has passed. The sweep deletes
// those, but it runs on an interval: between the deadline and the sweep a channel is still
// a row, and answering from it would be answering a scope that no longer exists.
func (s *Service) channel(ctx context.Context, channelID string) (store.Channel, error) {
	if channelID == "" {
		return store.Channel{}, Refuse(400, CodeInvalidRequest, "a channel id is required")
	}
	ch, err := s.Store.Channel(ctx, channelID)
	if errors.Is(err, store.ErrNotFound) {
		return store.Channel{}, Refuse(404, CodeNotFound, "no such channel")
	}
	if err != nil {
		return store.Channel{}, err
	}
	if ch.Expired(s.clock()) {
		return store.Channel{}, Refuse(410, CodeChannelExpired, "this channel has expired")
	}
	return ch, nil
}

// authorize decides whether a player may read or write a channel. The global channel admits
// any player; a scoped one asks Session, through the cache.
func (s *Service) authorize(ctx context.Context, ch store.Channel, playerID string) error {
	if !ch.Kind.Scoped() {
		return nil
	}
	if s.Membership == nil {
		return Refuse(503, CodeMembershipUnavailable, "cannot check channel membership right now")
	}
	cacheKey := string(ch.Kind) + "\x00" + ch.ScopeRef + "\x00" + playerID
	if member, ok := s.cache.get(cacheKey); ok {
		if member {
			return nil
		}
		return Refuse(403, CodeNotAMember, "you are not a member of this channel")
	}

	var (
		member bool
		err    error
	)
	switch ch.Kind {
	case store.KindParty:
		member, err = s.Membership.InParty(ctx, playerID, ch.ScopeRef)
	case store.KindMatch:
		member, err = s.Membership.InMatch(ctx, playerID, ch.ScopeRef)
	default:
		return Refuse(500, CodeInternal, "a channel of kind %q has no membership rule", ch.Kind)
	}
	if err != nil {
		// Fail closed. "Session could not answer" must never read as "yes": that is the one
		// mistake that turns a party's channel into a public one.
		s.log().Error("membership unavailable; refusing the channel",
			slog.String("channel_id", ch.ID), slog.String("player_id", playerID), slog.Any("error", err))
		return Refuse(503, CodeMembershipUnavailable, "cannot check channel membership right now")
	}
	s.cache.put(cacheKey, member)
	if !member {
		return Refuse(403, CodeNotAMember, "you are not a member of this channel")
	}
	return nil
}

// publish fans one stored message out on chat.<channel id>. A publish that fails loses no
// message — the row is committed and a reader's next read returns it — so it is logged and
// counted rather than returned to the sender.
func (s *Service) publish(ctx context.Context, m store.Message) {
	if s.Publisher == nil {
		return
	}
	payload, err := json.Marshal(Event{
		ChannelID:    m.ChannelID,
		Seq:          m.Seq,
		SenderID:     m.SenderID,
		Body:         m.Body,
		Attachment:   m.Attachment,
		SentAt:       m.SentAt.UTC(),
		Translation:  m.Translation,
		Translations: m.Translations,
	})
	if err != nil {
		s.publishes.WithLabelValues("error").Inc()
		s.log().Error("cannot encode a message for fan-out", slog.Any("error", err))
		return
	}
	if err := s.Publisher.Publish(ctx, m.ChannelID, payload); err != nil {
		s.publishes.WithLabelValues("error").Inc()
		s.log().Warn("fan-out publish failed; the message is stored",
			slog.String("channel_id", m.ChannelID), slog.Int64("seq", m.Seq), slog.Any("error", err))
		return
	}
	s.publishes.WithLabelValues("published").Inc()
}

// Event is what a fan-out subscriber receives. It is the message, not a delta: an adapter
// pushing to a socket needs the whole thing, and a subscriber that missed one publish can
// recover it by reading after its last seq.
type Event struct {
	ChannelID  string    `json:"channel_id"`
	Seq        int64     `json:"seq"`
	SenderID   string    `json:"sender_id"`
	Body       string    `json:"body,omitempty"`
	Attachment string    `json:"attachment,omitempty"`
	SentAt     time.Time `json:"sent_at"`
	// Translation is the message's translation state, absent when the instance does not
	// translate. A pending message is published twice: once when it is stored, and again with
	// its translations (or "failed") when the engine has answered. A subscriber keys on
	// (channel_id, seq) and replaces what it holds.
	Translation  string            `json:"translation,omitempty"`
	Translations map[string]string `json:"translations,omitempty"`
}

// Republish fans a message out again after its translation settled. The translation worker
// calls it; it is the same publish a send makes, with the row as it now is.
func (s *Service) Republish(ctx context.Context, m store.Message) { s.publish(ctx, m) }

// Topic is the Valkey channel a message is published on.
func Topic(channelID string) string { return "chat." + channelID }

// rules returns the document in force, or nil.
func (s *Service) rules() *rules.Rules {
	if s.Rules == nil {
		return nil
	}
	return s.Rules()
}

// lifetime is how long a scoped channel lives from now (and from its last accepted send).
// The global channel has none.
func (s *Service) lifetime(r *rules.Rules, kind store.Kind) time.Duration {
	switch kind {
	case store.KindParty:
		return time.Duration(r.Expiry.PartySeconds) * time.Second
	case store.KindMatch:
		return time.Duration(r.Expiry.MatchSeconds) * time.Second
	default:
		return 0
	}
}

// log returns the service's logger.
func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

// clampLimit bounds one page. The default is a generic page size; the maximum is a
// generic bound that keeps a caller from asking for a channel's whole retained history in
// one response. An explicit limit up to MaxLimit is honoured as asked.
func clampLimit(limit int) int {
	switch {
	case limit <= 0:
		return DefaultLimit
	case limit > MaxLimit:
		return MaxLimit
	default:
		return limit
	}
}

// The page sizes Read accepts.
const (
	DefaultLimit = 50
	MaxLimit     = 200
)

// titleMax is the longest channel title stored. A title is a party's name, not a message.
const titleMax = 80

// validTitle refuses a title that cannot be a display name. An empty title is fine: the
// adapter resolving a channel id has nothing to say about its name.
func validTitle(title string) error {
	if n := len([]rune(trimSpace(title))); n > titleMax {
		return Refuse(400, CodeInvalidRequest, "a title is at most %d characters, this one is %d", titleMax, n)
	}
	return nil
}

// trimSpace trims surrounding whitespace. A message keeps its own interior whitespace: a
// client's line breaks are the author's.
func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && isSpace(s[start]) {
		start++
	}
	for end > start && isSpace(s[end-1]) {
		end--
	}
	return s[start:end]
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

// memberCache is how a membership answer is reused for a few seconds.
//
// Negative answers are cached too, for the same window and for the same reason: a stranger
// probing a party's channel should not cost Session a call per probe. The window is what
// keeps a change of party membership from being invisible for longer than a sentence takes
// to read.
type memberCache struct {
	ttl     time.Duration
	now     func() time.Time
	maxSize int

	mu      sync.Mutex
	entries map[string]cacheEntry
}

type cacheEntry struct {
	member  bool
	expires time.Time
}

func newMemberCache(ttl time.Duration, now func() time.Time) *memberCache {
	return &memberCache{ttl: ttl, now: now, maxSize: 4096, entries: make(map[string]cacheEntry)}
}

// get returns a cached answer, if one is still within the window.
func (c *memberCache) get(key string) (bool, bool) {
	if c == nil || c.ttl <= 0 {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || !c.now().Before(e.expires) {
		return false, false
	}
	return e.member, true
}

// put records an answer. A full cache is emptied rather than evicted one by one: the
// entries are worth at most a few seconds, so throwing them all away is cheaper than
// tracking which one is oldest and cannot be wrong.
func (c *memberCache) put(key string, member bool) {
	if c == nil || c.ttl <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.maxSize {
		clear(c.entries)
	}
	c.entries[key] = cacheEntry{member: member, expires: c.now().Add(c.ttl)}
}

// limiter is the per-player, per-channel token bucket.
//
// It is in this process, so an instance's limit is its own: two chat instances behind one
// adapter would each allow the burst. That is the same trade the platform makes elsewhere
// for a per-request budget, and it is the reason the limit is a spam guard rather than an
// accounting rule — nothing accrues, nothing is refunded, and losing the buckets on restart
// costs at most one burst.
type limiter struct {
	rateOf func() *rules.Rules
	now    func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newLimiter(rateOf func() *rules.Rules, now func() time.Time) *limiter {
	return &limiter{rateOf: rateOf, now: now, buckets: make(map[string]*bucket)}
}

// allow spends one token for key, reporting whether it had one and, when it did not, how
// many seconds until the next is available.
func (l *limiter) allow(key string) (bool, int) {
	r := &rules.Rate{Messages: 1, WindowSeconds: 60, Burst: 1}
	if l.rateOf != nil {
		if doc := l.rateOf(); doc != nil {
			r = &doc.Rate
		}
	}
	perSecond := float64(r.Messages) / r.Window()
	if perSecond <= 0 {
		perSecond = 1.0 / 60.0
	}
	capacity := float64(r.Burst)

	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	// A bucket map that only ever grows is a leak with a player count in it. The same
	// argument as the membership cache: the state is worth seconds, so dropping all of it
	// when it gets large is correct and simple.
	if len(l.buckets) > 65536 {
		clear(l.buckets)
	}

	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: capacity, last: now}
		l.buckets[key] = b
	}
	// Refill for the time that has passed, capped at the burst.
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(capacity, b.tokens+elapsed*perSecond)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	// Time until one token exists, rounded up so a client that waits exactly this long is
	// not refused again.
	wait := (1 - b.tokens) / perSecond
	return false, int(wait + 0.999)
}
