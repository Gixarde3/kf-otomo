// Package rules holds the economy's own value rules: which currencies and items it will
// hold, which reward classes a caller may name, how much a faucet may pay one player inside
// a window, what a shop may sell and a pool may drop, which tracks a player can make
// progress on, and which kinds of entitlement the instance declares.
//
// These are the documents design/24 §2.1 puts in the economy's config namespaces, and
// **the economy owns them** (decision T4). No game, client or game server supplies an
// amount or a ceiling, and no game can raise its own ceiling: the only way a number reaches
// the ledger is a class name defined here. The enforcement point is therefore this service's
// transaction, not the caller's good behaviour — see the package documentation in
// services/economy/README.md.
//
// # Four documents, one atomically-swapped set
//
// A deployment publishes the rules as four server-audience namespaces, each with its own
// schema and its own editor page:
//
//	economy.rules   currencies, items, reward classes, faucet ceilings
//	economy.shop    offers: what costs what, what it grants, per-player limits, windows
//	economy.gacha   pools: cost, weighted entries, pity, how a duplicate is handled
//	economy.tasks   tracks: what counts progress, the term it resets on, the steps that pay
//
// A fifth, optional document, economy.trust (trust.go), says which classes a game server may pay
// through /grants, what one reported match may contain and how much one player may earn per window.
//
// They are loaded as one Set and swapped as one value, because a release is one fact: a shop
// whose offers name a class the rules document no longer has is not a half-working shop, it is
// a broken release, and refusing the whole thing is the only answer that keeps the running
// service consistent. Load is therefore all-or-nothing, and the caller keeps the previous Set
// when it fails (see internal/configsource).
//
// The names are fixed and carry no game's vocabulary. What game a deployment serves is
// expressed by the documents' contents, never by this package: an item id, a currency code and
// a class name are opaque strings here.
//
// # Where the values come from
//
// In a deployment: config's channel bundle (internal/configsource). For local development and
// unit tests: environment variables in the same JSON shape (LoadEnv). There is no precedence
// rule between them because there is never both — a deployment sets the config address, a
// developer does not, and start-up says which source it used.
package rules

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/attrs"
	"github.com/otomo-live/otomo/services/economy/internal/experiment"
	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/instances"
)

// slotPattern is the shape of a display slot's name: a lower-case word, 1 to 32 characters of
// [a-z0-9_], starting with a letter.
//
// It is deliberately narrower than an item id. A slot name is not a container for the
// instance's vocabulary in the way an item id is — it is one of a handful of places on a
// player's card, and the set of them is published as data by the service that owns the card
// (session.rules). Narrow here means a typo in a published document is refused at load
// rather than becoming a value the other service has to match.
var slotPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// The namespaces the rules are read from. They are part of a deployment's contract: a
// namespace created with one of these names and the server audience is what this service
// reads, and a release that omits one leaves that surface empty rather than broken.
const (
	NamespaceRules = "economy.rules"
	NamespaceShop  = "economy.shop"
	NamespaceGacha = "economy.gacha"
	NamespaceTasks = "economy.tasks"
)

// Namespaces lists the documents Load expects, in the order it reports them.
func Namespaces() []string {
	return []string{NamespaceRules, NamespaceShop, NamespaceGacha, NamespaceTasks, NamespaceTrust, NamespaceHooks, NamespaceStoreProducts}
}

// maxNameLength bounds an item, offer, pool, track or counter name so nothing unbounded
// reaches a log line or a column that reconciliation scans.
const maxNameLength = 128

// maxLabelLength bounds a currency code and a reward class name. Those two reach metric
// labels, and metric labels are not free.
const maxLabelLength = 64

// Item is one thing a player can own. Stackable is what makes an item either a count (a
// token, a fragment) or a possession (a weapon, a costume): a possession is one row and a
// second grant of it is a duplicate the caller must decide about; a count is one row whose
// quantity moves.
type Item struct {
	ID        string `json:"id"`
	Stackable bool   `json:"stackable"`
	// MaxStack caps a stackable item's quantity; 0 means no cap. Ignored for a possession,
	// whose quantity is always 1.
	MaxStack int64 `json:"max_stack"`
	// DisplaySlot names the slot this item may be shown in — a title beside a player's name,
	// a frame around it, an avatar. Empty means the item is not displayable anywhere, which
	// is what most items are.
	//
	// The word is the instance's, not this service's: economy records *that* an item is
	// displayable and *where*, and the service that owns a player's card publishes which
	// slots exist (session.rules). Two halves of one fact, each in the service that owns it:
	// economy knows the catalogue, session knows the card.
	DisplaySlot string `json:"display_slot,omitempty"`
}

// Granted is one amount a class, an offer or a pool moves: `amount` minor units of
// `currency`, or `amount` of `item`. Exactly one of the two names is set, which validation
// enforces: a grant naming both would be ambiguous about which journal it moved.
type Granted struct {
	Currency string `json:"currency,omitempty"`
	Item     string `json:"item,omitempty"`
	Amount   int64  `json:"amount"`
}

// IsCurrency reports whether this grant moves money rather than an item.
func (g Granted) IsCurrency() bool { return g.Currency != "" }

// RewardClass is a named payout: what a caller may ask for by name, and the only place an
// amount comes from (T2). A caller names the class; it never names the number.
type RewardClass struct {
	Name   string
	Grants []Granted
}

// Ceiling is the most one faucet may pay one player in one currency inside Window (T3).
// Faucet is a reward class name, or "*" for every class.
//
// A ceiling is money-only, and that is deliberate: what bounds an item faucet is the shape of
// the class that pays it (a rank-up class is reachable once per tier because its idempotency
// key says so), the price of whatever consumes it, or the match claim behind it. A per-window
// item ceiling would be a fourth mechanism doing the same job badly.
type Ceiling struct {
	Faucet   string
	Currency string
	Amount   int64
	Window   time.Duration
}

// EntitlementKind is one kind of entitlement this instance declares: what a caller may create,
// and how many unclaimed ones of that kind one player may hold at once.
//
// It is a declaration rather than a label. A kind that is not in this set is refused at
// creation (`kind_unknown`), which is the closed-by-default rule this platform applies to every
// extension: the alternative is that a game server's typo silently mints a reward, and the typo
// is discovered by the economy team looking at a balance they cannot explain.
//
// MaxOpen of 0 means no cap. A declared 0 is refused rather than read as "no cap" or as "none
// allowed", because both readings are plausible and one of them is a bug.
type EntitlementKind struct {
	Kind        string
	MaxOpen     int
	Description string

	// Classes are the reward classes this kind may pay. Nil means any declared class, which is what
	// a kind with no `classes` member has always meant; a non-nil list is never empty.
	Classes []string
	// MintLimit caps how many rows of this kind one player may be given inside a rolling window,
	// claimed ones included. Nil means no cap.
	MintLimit *MintLimit
	// Delay bounds available_at - now at mint. Nil means any time, as before.
	Delay *Delay
	// EarlyClaim, when set, lets a claim before available_at proceed for a price. Nil means a
	// claim before available_at is refused, as before.
	EarlyClaim *EarlyClaim
	// PlayerClaim lets the player open rows of this kind themselves, on the player plane (the
	// gift box: GET /api/player/economy/gifts, POST .../gifts/{id}/open), and lets staff send
	// gift campaigns of it. False keeps the claim with a game server, as before: a crate a server
	// opens at the end of a match is not something a client may open on its own.
	PlayerClaim bool
}

// EarlyClaim is the price of claiming a row before it is due: Cost once, or Cost times
// ceil(remaining / Per) when Per is set.
type EarlyClaim struct {
	Cost []EarlyCost
	Per  time.Duration // 0 means the cost is charged once
}

// EarlyCost is one currency of an early-claim price.
type EarlyCost struct {
	Currency string
	Amount   int64
}

// MintLimit is a kind's per-player allowance of new rows inside a rolling window. Unlike MaxOpen it
// counts every row created, so claiming a row does not make room for another.
type MintLimit struct {
	Count  int
	Window time.Duration
}

// Delay bounds how far from now a row's available_at may be at mint. A nil bound is open: a kind
// that declares only Max accepts a time in the past, one that declares only Min has no ceiling.
type Delay struct {
	Min *time.Duration
	Max *time.Duration
}

// Allows reports whether wait (available_at - now) is inside the bounds.
func (d Delay) Allows(wait time.Duration) bool {
	return (d.Min == nil || wait >= *d.Min) && (d.Max == nil || wait <= *d.Max)
}

// AllowsClass reports whether this kind may pay class. A kind that declares no classes allows any.
func (k EntitlementKind) AllowsClass(class string) bool {
	if k.Classes == nil {
		return true
	}
	for _, c := range k.Classes {
		if c == class {
			return true
		}
	}
	return false
}

// maxDescriptionLength bounds a kind's description. It is documentation for whoever reads the
// rules document; it reaches no log line and no metric label, so the cap is generous.
const maxDescriptionLength = 280

// Set is the validated rule set. Read-only after Load and safe for concurrent use.
type Set struct {
	// release and source describe where this set came from: the config release id and the
	// channel for a deployment, "" and "env" for a developer's environment. The release is
	// recorded on every roll, so support can answer "what were the odds when this happened".
	release string
	source  string

	currencies []string
	known      map[string]bool

	items    map[string]Item
	itemIDs  []string
	classes  map[string]RewardClass
	ceilings []Ceiling

	pendingCeilings []ceilingDocument
	pendingTriggers []triggerDocument
	pendingTrust    *trustDocument
	trust           *Trust
	pendingHooks    *hooksDocument
	hookBindings    []hooks.Binding

	// docs are the documents the set was loaded from, kept so a replay can load a draft over
	// them (design/44 §5). Read-only.
	docs     map[string][]byte
	triggers []EntitlementTrigger

	offers   map[string]Offer
	offerIDs []string

	pools   map[string]Pool
	poolIDs []string

	tracks   map[string]Track
	trackIDs []string

	kinds   map[string]EntitlementKind
	kindIDs []string

	// facts are the declared fact schemas, and counterFacts are the counters that name an implicit
	// fact (counter.<name>.advanced with the integer field value). A counter is what /progress
	// reports, so its implicit fact is what makes a legacy counter track a fact track.
	facts        map[string]Fact
	factIDs      []string
	counterFacts map[string]bool

	// itemAttrs is the declared attribute schema for items; attrs.Default() when the document
	// declares none.
	itemAttrs *attrs.Schema

	// instances is the `instances` block: which items are held one row per copy, and how a copy
	// is rolled and upgraded (design/33). Nil when the document declares none.
	instances *instances.Rules

	// experiments are the release's experiment definitions, and the variants of the offers and
	// tracks that are variant points (variants.go). experimentsErr is why the definitions could
	// not be read, reported only if something names an experiment.
	experiments    experiment.Document
	experimentsErr error
	offerVariants  map[string]map[string]Offer
	trackVariants  map[string]map[string]TrackVariant
	// storeProducts is economy.store_products (design/47): store product ids to grants. Nil when
	// the document is not published.
	storeProducts *StoreProducts
}

// Instances returns the instanced-item rules. Nil — which every method of the type accepts — when
// the document declares no `instances` block, so a caller never has to handle absence.
func (s *Set) Instances() *instances.Rules {
	if s == nil {
		return nil
	}
	return s.instances
}

// ItemAttrs returns the attributes an instance's items may carry. A set that declares none (or a
// nil set) answers attrs.Default(), so a caller never has to handle absence.
func (s *Set) ItemAttrs() *attrs.Schema {
	if s == nil || s.itemAttrs == nil {
		return attrs.Default()
	}
	return s.itemAttrs
}

// Release returns the config release id the set was loaded from, or "" when it came from the
// environment.
func (s *Set) Release() string {
	if s == nil {
		return ""
	}
	return s.release
}

// Source returns "config" or "env", for a log line and a metric label.
func (s *Set) Source() string {
	if s == nil {
		return ""
	}
	return s.source
}

// Currencies lists the configured currency codes, sorted.
func (s *Set) Currencies() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.currencies...)
}

// Known reports whether currency is one this service holds.
func (s *Set) Known(currency string) bool { return s != nil && s.known[currency] }

// Class returns the reward class called name. The second result is false for a name this
// service does not know, which is what makes an unknown class a refused call rather than a
// free one (T2).
func (s *Set) Class(name string) (RewardClass, bool) {
	if s == nil {
		return RewardClass{}, false
	}
	c, ok := s.classes[name]
	if !ok {
		return RewardClass{}, false
	}
	return RewardClass{Name: c.Name, Grants: append([]Granted(nil), c.Grants...)}, true
}

// CeilingsFor returns every ceiling that applies to one faucet paying one currency: the class's own,
// the wildcard, or both. The caller enforces each of them, because they are two promises rather than
// one — the class's own bounds that class, and the wildcard bounds what one player may receive in
// that currency from anything. Returning only the first would let a class with a generous ceiling of
// its own pay straight past the platform's backstop.
func (s *Set) CeilingsFor(faucet, currency string) []Ceiling {
	if s == nil {
		return nil
	}
	var out []Ceiling
	for _, c := range s.ceilings {
		if c.Currency != currency {
			continue
		}
		if c.Faucet == faucet || c.Faucet == "*" {
			out = append(out, c)
		}
	}
	return out
}

// CeilingFor returns the single most specific ceiling for a faucet and currency, for a caller that
// only wants to describe one. Enforcement uses CeilingsFor.
func (s *Set) CeilingFor(faucet, currency string) (Ceiling, bool) {
	all := s.CeilingsFor(faucet, currency)
	for _, c := range all {
		if c.Faucet == faucet {
			return c, true
		}
	}
	if len(all) > 0 {
		return all[0], true
	}
	return Ceiling{}, false
}

// Item returns the catalogue entry called id.
func (s *Set) Item(id string) (Item, bool) {
	if s == nil {
		return Item{}, false
	}
	it, ok := s.items[id]
	return it, ok
}

// Items lists the catalogue, sorted by id.
func (s *Set) Items() []Item {
	if s == nil {
		return nil
	}
	out := make([]Item, 0, len(s.itemIDs))
	for _, id := range s.itemIDs {
		out = append(out, s.items[id])
	}
	return out
}

// Offer returns the shop offer called id.
func (s *Set) Offer(id string) (Offer, bool) {
	if s == nil {
		return Offer{}, false
	}
	o, ok := s.offers[id]
	return o, ok
}

// Offers lists the shop, sorted by id — so two calls answer the same order.
func (s *Set) Offers() []Offer {
	if s == nil {
		return nil
	}
	out := make([]Offer, 0, len(s.offerIDs))
	for _, id := range s.offerIDs {
		out = append(out, s.offers[id])
	}
	return out
}

// Pool returns the gacha pool called id.
func (s *Set) Pool(id string) (Pool, bool) {
	if s == nil {
		return Pool{}, false
	}
	p, ok := s.pools[id]
	return p, ok
}

// Pools lists the pools, sorted by id.
func (s *Set) Pools() []Pool {
	if s == nil {
		return nil
	}
	out := make([]Pool, 0, len(s.poolIDs))
	for _, id := range s.poolIDs {
		out = append(out, s.pools[id])
	}
	return out
}

// Track returns the progress track called id.
func (s *Set) Track(id string) (Track, bool) {
	if s == nil {
		return Track{}, false
	}
	t, ok := s.tracks[id]
	return t, ok
}

// Tracks lists the tracks, sorted by id.
func (s *Set) Tracks() []Track {
	if s == nil {
		return nil
	}
	out := make([]Track, 0, len(s.trackIDs))
	for _, id := range s.trackIDs {
		out = append(out, s.tracks[id])
	}
	return out
}

// EntitlementKind returns the declaration for kind. The second result is false for a kind this
// instance does not declare, which is what makes a typo a refused create rather than a reward.
func (s *Set) EntitlementKind(kind string) (EntitlementKind, bool) {
	if s == nil {
		return EntitlementKind{}, false
	}
	k, ok := s.kinds[kind]
	if !ok {
		return EntitlementKind{}, false
	}
	return k, true
}

// ClassNames returns every configured reward class, sorted.
func (s *Set) ClassNames() []string {
	if s == nil {
		return nil
	}
	out := make([]string, 0, len(s.classes))
	for name := range s.classes {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// EntitlementKinds lists the declared kinds, sorted. It is for the start-up line and for an
// operator asking what this instance accepts; it deliberately returns names only, so nothing
// here can be mistaken for permission to reuse a declaration.
func (s *Set) EntitlementKinds() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.kindIDs...)
}

// rulesDocument is the economy.rules namespace.
type rulesDocument struct {
	Currencies   []string                           `json:"currencies"`
	Items        []Item                             `json:"items"`
	Classes      map[string][]Granted               `json:"classes"`
	Ceilings     []ceilingDocument                  `json:"ceilings"`
	Entitlements map[string]entitlementKindDocument `json:"entitlements"`
	// EntitlementTriggers mint an entitlement when a declared fact is reported. They name facts,
	// which the tasks document declares, so they are validated after it is loaded.
	EntitlementTriggers []triggerDocument `json:"entitlement_triggers"`
	// ItemAttrs declares the attributes a possession may carry. Absent keeps the default set;
	// present, it is the whole set (an empty object declares none).
	ItemAttrs map[string]attrs.Spec `json:"item_attrs"`
	// Instances declares the instanced items (design/33). It is kept raw here and validated by
	// internal/instances once the catalogue and the attribute schema it names are loaded.
	Instances json.RawMessage `json:"instances"`
}

// entitlementKindDocument is one declared kind. MaxOpen is a pointer because "absent" and
// "declared 0" must stay distinguishable: the first means no cap, the second is refused.
type entitlementKindDocument struct {
	MaxOpen     *int   `json:"max_open"`
	Description string `json:"description"`
	// Classes is a pointer-free slice on purpose: absent decodes to nil (any class) and a written
	// `[]` to an empty non-nil slice, which load refuses rather than reads as "none allowed".
	Classes   []string           `json:"classes"`
	MintLimit *mintLimitDocument `json:"mint_limit"`
	Delay     *delayDocument     `json:"delay"`
	// EarlyClaim is optional; absent keeps "not before available_at" as the only rule.
	EarlyClaim *earlyClaimDocument `json:"early_claim"`
	// PlayerClaim is optional; absent keeps the claim with a game server.
	PlayerClaim bool `json:"player_claim"`
}

type earlyClaimDocument struct {
	Cost []earlyCostDocument `json:"cost"`
	Per  *Duration           `json:"per"`
}

type earlyCostDocument struct {
	Currency string `json:"currency"`
	Amount   int64  `json:"amount"`
}

type mintLimitDocument struct {
	Count  int       `json:"count"`
	Window *Duration `json:"window"`
}

type delayDocument struct {
	Min *Duration `json:"min"`
	Max *Duration `json:"max"`
}

type ceilingDocument struct {
	Faucet   string `json:"faucet"`
	Currency string `json:"currency"`
	Amount   int64  `json:"amount"`
	Window   string `json:"window"`
}

// Load builds the set from the namespace documents, keyed by namespace name. It is
// all-or-nothing: every problem found in every document is reported at once, and a set with any
// problem is not returned at all.
//
// A missing optional document is not an error: a deployment that has published only
// economy.rules runs without a shop, a gacha or any tracks, and its routes answer an empty list
// rather than 500 — the honest description of "this game has not configured that surface yet".
// A missing economy.rules *is* an error: a service that can hold no currency would answer every
// call with "unknown currency".
func Load(docs map[string][]byte, release, source string) (*Set, error) {
	s := &Set{
		release: release,
		source:  source,
		known:   map[string]bool{},
		items:   map[string]Item{},
		classes: map[string]RewardClass{},
		offers:  map[string]Offer{},
		pools:   map[string]Pool{},
		tracks:  map[string]Track{},
		kinds:   map[string]EntitlementKind{},

		facts:        map[string]Fact{},
		counterFacts: map[string]bool{},

		offerVariants: map[string]map[string]Offer{},
		trackVariants: map[string]map[string]TrackVariant{},
	}
	var problems []string
	s.loadExperiments(docs)
	problems = append(problems, forbiddenVariantPoints(docs)...)

	raw, ok := docs[NamespaceRules]
	if !ok || len(strings.TrimSpace(string(raw))) == 0 {
		return nil, fmt.Errorf("the %s document is missing: an economy with no currencies cannot hold money", NamespaceRules)
	}
	var doc rulesDocument
	if err := strictUnmarshal(raw, &doc); err != nil {
		problems = append(problems, fmt.Sprintf("%s: %v", NamespaceRules, err))
	} else {
		problems = append(problems, s.loadRuleDocument(doc)...)
	}

	if body, present := docs[NamespaceShop]; present {
		var shop shopDocument
		if err := strictUnmarshal(body, &shop); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", NamespaceShop, err))
		} else {
			problems = append(problems, s.loadShopDocument(shop)...)
		}
	}

	if body, present := docs[NamespaceGacha]; present {
		var gacha gachaDocument
		if err := strictUnmarshal(body, &gacha); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", NamespaceGacha, err))
		} else {
			problems = append(problems, s.loadGachaDocument(gacha)...)
		}
	}

	if body, present := docs[NamespaceTasks]; present {
		var tasks tasksDocument
		if err := strictUnmarshal(body, &tasks); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", NamespaceTasks, err))
		} else {
			problems = append(problems, s.loadTasksDocument(tasks)...)
		}
	}

	if body, present := docs[NamespaceTrust]; present && len(strings.TrimSpace(string(body))) > 0 {
		var trust trustDocument
		if err := strictUnmarshal(body, &trust); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", NamespaceTrust, err))
		} else {
			s.pendingTrust = &trust
		}
	}

	if body, present := docs[NamespaceStoreProducts]; present && len(strings.TrimSpace(string(body))) > 0 {
		var products storeProductsDocument
		if err := strictUnmarshal(body, &products); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", NamespaceStoreProducts, err))
		} else {
			problems = append(problems, s.loadStoreProductsDocument(products)...)
		}
	}

	if body, present := docs[NamespaceHooks]; present && len(strings.TrimSpace(string(body))) > 0 {
		var hd hooksDocument
		if err := strictUnmarshal(body, &hd); err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", NamespaceHooks, err))
		} else {
			s.pendingHooks = &hd
		}
	}

	problems = append(problems, s.finishCeilings()...)
	problems = append(problems, s.finishHooks()...)
	problems = append(problems, s.finishTrust()...)
	problems = append(problems, s.finishTriggers()...)
	problems = append(problems, s.checkCurrencyCycles()...)

	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("invalid economy rules: %s", strings.Join(problems, "; "))
	}

	sort.Strings(s.currencies)
	sort.Strings(s.itemIDs)
	sort.Strings(s.offerIDs)
	sort.Strings(s.poolIDs)
	sort.Strings(s.trackIDs)
	sort.Strings(s.kindIDs)
	s.docs = make(map[string][]byte, len(docs))
	for name, body := range docs {
		s.docs[name] = append([]byte(nil), body...)
	}
	return s, nil
}

// Documents returns a copy of the documents the set was loaded from, keyed by namespace.
func (s *Set) Documents() map[string][]byte {
	if s == nil {
		return nil
	}
	out := make(map[string][]byte, len(s.docs))
	for name, body := range s.docs {
		out[name] = append([]byte(nil), body...)
	}
	return out
}

// LoadEnv builds the set from environment-variable values, for local development and tests.
// It assembles the rules document from the values and hands it to Load, so a rule Load refuses
// is refused here too.
func LoadEnv(currencies, itemsJSON, classesJSON, ceilingsJSON string) (*Set, error) {
	return LoadEnvWithEntitlements(currencies, itemsJSON, classesJSON, ceilingsJSON, "")
}

// LoadEnvWithEntitlements is LoadEnv plus the entitlement declarations (EC-B9). It is a
// separate entry point rather than a fifth parameter on LoadEnv so that the callers that carry
// no entitlements — most of them tests — read exactly as they did before the section existed.
func LoadEnvWithEntitlements(currencies, itemsJSON, classesJSON, ceilingsJSON, entitlementsJSON string) (*Set, error) {
	doc := map[string]any{}
	var curr []string
	for _, name := range strings.Split(currencies, ",") {
		if name = strings.TrimSpace(name); name != "" {
			curr = append(curr, name)
		}
	}
	doc["currencies"] = curr
	if strings.TrimSpace(itemsJSON) != "" {
		var items []Item
		if err := json.Unmarshal([]byte(itemsJSON), &items); err != nil {
			return nil, fmt.Errorf("items: %w", err)
		}
		doc["items"] = items
	}
	if strings.TrimSpace(classesJSON) != "" {
		var classes map[string][]Granted
		if err := json.Unmarshal([]byte(classesJSON), &classes); err != nil {
			return nil, fmt.Errorf("classes: %w", err)
		}
		doc["classes"] = classes
	}
	if strings.TrimSpace(ceilingsJSON) != "" {
		var ceilings []ceilingDocument
		if err := json.Unmarshal([]byte(ceilingsJSON), &ceilings); err != nil {
			return nil, fmt.Errorf("ceilings: %w", err)
		}
		doc["ceilings"] = ceilings
	}
	if strings.TrimSpace(entitlementsJSON) != "" {
		var kinds map[string]entitlementKindDocument
		// Strict here as well as in Load: a mistyped member in a declaration is a kind that
		// quietly keeps a default cap, which is the same class of bug as an unknown field in the
		// document — refused at start-up rather than discovered at claim time.
		if err := strictUnmarshal([]byte(entitlementsJSON), &kinds); err != nil {
			return nil, fmt.Errorf("entitlements: %w", err)
		}
		doc["entitlements"] = kinds
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("assemble %s: %w", NamespaceRules, err)
	}
	return Load(map[string][]byte{NamespaceRules: body}, "", "env")
}

// loadRuleDocument validates economy.rules into the set.
func (s *Set) loadRuleDocument(doc rulesDocument) []string {
	var problems []string

	schema, attrProblems := attrs.Declare(doc.ItemAttrs)
	problems = append(problems, attrProblems...)
	s.itemAttrs = schema

	if len(doc.Currencies) == 0 {
		problems = append(problems, "no currencies are configured")
	}
	for _, name := range doc.Currencies {
		if !validName(name, maxLabelLength) {
			problems = append(problems, fmt.Sprintf("currency %q is not 1-%d characters of [a-z0-9._-]", name, maxLabelLength))
			continue
		}
		if s.known[name] {
			continue
		}
		s.known[name] = true
		s.currencies = append(s.currencies, name)
	}

	for _, it := range doc.Items {
		if !validName(it.ID, maxNameLength) {
			problems = append(problems, fmt.Sprintf("item %q is not 1-%d characters of [a-z0-9._:-]", it.ID, maxNameLength))
			continue
		}
		if _, dup := s.items[it.ID]; dup {
			problems = append(problems, fmt.Sprintf("item %q is declared twice", it.ID))
			continue
		}
		if it.MaxStack < 0 {
			problems = append(problems, fmt.Sprintf("item %q has max_stack %d; it must not be negative", it.ID, it.MaxStack))
			continue
		}
		if !it.Stackable && it.MaxStack != 0 {
			problems = append(problems, fmt.Sprintf("item %q is not stackable but has max_stack %d", it.ID, it.MaxStack))
			continue
		}
		if it.DisplaySlot != "" && !slotPattern.MatchString(it.DisplaySlot) {
			problems = append(problems, fmt.Sprintf(
				"item %q has display_slot %q, which is not 1-32 characters of [a-z][a-z0-9_]", it.ID, it.DisplaySlot))
			continue
		}
		s.items[it.ID] = it
		s.itemIDs = append(s.itemIDs, it.ID)
	}

	if len(doc.Classes) == 0 {
		problems = append(problems, "no reward classes are configured")
	}
	for name, grants := range doc.Classes {
		if !validName(name, maxLabelLength) {
			problems = append(problems, fmt.Sprintf("class %q is not 1-%d characters of [a-z0-9._-]", name, maxLabelLength))
			continue
		}
		if len(grants) == 0 {
			problems = append(problems, fmt.Sprintf("class %q grants nothing", name))
			continue
		}
		checked, grantProblems := s.validateGrants("class "+name, grants)
		if len(grantProblems) > 0 {
			problems = append(problems, grantProblems...)
			continue
		}
		sortGrants(checked)
		s.classes[name] = RewardClass{Name: name, Grants: checked}
	}

	// An empty entitlements section is not a problem: an instance that declares no kind accepts
	// no entitlement, which is the correct state for a deployment whose games have not asked for
	// one. The permissive alternative — a default kind — would make every typo a payout.
	for kind, spec := range doc.Entitlements {
		if !validName(kind, maxLabelLength) {
			problems = append(problems, fmt.Sprintf("entitlement kind %q is not 1-%d characters of [a-z0-9._-]", kind, maxLabelLength))
			continue
		}
		if spec.MaxOpen != nil && *spec.MaxOpen <= 0 {
			problems = append(problems, fmt.Sprintf("entitlement kind %q has max_open %d; it must be positive (omit it for no cap)", kind, *spec.MaxOpen))
			continue
		}
		if len(spec.Description) > maxDescriptionLength {
			problems = append(problems, fmt.Sprintf("entitlement kind %q has a description longer than %d characters", kind, maxDescriptionLength))
			continue
		}
		maxOpen := 0
		if spec.MaxOpen != nil {
			maxOpen = *spec.MaxOpen
		}
		declared := EntitlementKind{Kind: kind, MaxOpen: maxOpen, Description: spec.Description, PlayerClaim: spec.PlayerClaim}
		if kindProblems := s.loadKindGuards(kind, spec, &declared); len(kindProblems) > 0 {
			problems = append(problems, kindProblems...)
			continue
		}
		s.kinds[kind] = declared
		s.kindIDs = append(s.kindIDs, kind)
	}

	// The instances block names item attributes and catalogue items, so it is read once both are
	// in. A document whose item_attrs is itself refused is not checked against a schema it does
	// not have: the problems would all be echoes of that one.
	if len(attrProblems) == 0 {
		parsed, instanceProblems := instances.Parse(doc.Instances, schema, func(id string) (bool, bool) {
			it, ok := s.items[id]
			return it.Stackable, ok
		})
		problems = append(problems, instanceProblems...)
		s.instances = parsed
	}

	// Ceilings are validated after every document is in, because a ceiling may legitimately name a
	// class a shop sells (offer.<id>) and the shop document has not been read yet.
	s.pendingCeilings = append(s.pendingCeilings, doc.Ceilings...)
	s.pendingTriggers = append(s.pendingTriggers, doc.EntitlementTriggers...)
	return problems
}

// finishCeilings validates the ceilings once the shop, gacha and task documents are loaded, and
// fills s.ceilings. It reports the same problems the rules pass would, with the extra knowledge of
// which classes exist beyond the reward classes.
func (s *Set) finishCeilings() []string {
	var problems []string
	seenCeiling := map[string]bool{}
	for _, c := range s.pendingCeilings {
		switch {
		case c.Faucet == "":
			problems = append(problems, "a ceiling names no faucet")
			continue
		case c.Faucet != "*" && s.classes[c.Faucet].Name == "" && !s.syntheticClass(c.Faucet):
			problems = append(problems, fmt.Sprintf("ceiling faucet %q is not a configured reward class (or \"*\")", c.Faucet))
			continue
		case !s.known[c.Currency]:
			problems = append(problems, fmt.Sprintf("ceiling for %q names unknown currency %q", c.Faucet, c.Currency))
			continue
		case c.Amount <= 0:
			problems = append(problems, fmt.Sprintf("ceiling %s/%s is %d; a ceiling must be positive", c.Faucet, c.Currency, c.Amount))
			continue
		}
		window, err := time.ParseDuration(c.Window)
		if err != nil || window <= 0 {
			problems = append(problems, fmt.Sprintf("ceiling %s/%s has window %q, want a positive Go duration", c.Faucet, c.Currency, c.Window))
			continue
		}
		key := c.Faucet + "/" + c.Currency
		if seenCeiling[key] {
			problems = append(problems, fmt.Sprintf("ceiling %s is configured twice", key))
			continue
		}
		seenCeiling[key] = true
		s.ceilings = append(s.ceilings, Ceiling{Faucet: c.Faucet, Currency: c.Currency, Amount: c.Amount, Window: window})
	}
	return problems
}

// syntheticClass reports whether a ceiling may name this class even though the rules document does
// not declare it: a shop offer's payout class is "offer.<id>", and a gacha's duplicate conversion
// pays as "gacha.duplicate". Both exist only because those documents exist, which is why this check
// runs after they are loaded.
func (s *Set) syntheticClass(name string) bool {
	if name == "gacha.duplicate" {
		return len(s.pools) > 0
	}
	if id, ok := strings.CutPrefix(name, "offer."); ok {
		_, declared := s.offers[id]
		return declared
	}
	return false
}

// validateGrants checks a payout list: exactly one of currency and item, a positive amount, no
// repeats of the same currency or the same item, and every name declared. It reports each problem
// with `where` naming the thing it belongs to, and returns the cleaned list.
func (s *Set) validateGrants(where string, grants []Granted) ([]Granted, []string) {
	var problems []string
	out := make([]Granted, 0, len(grants))
	seen := map[string]bool{}
	for _, g := range grants {
		switch {
		case g.Currency != "" && g.Item != "":
			problems = append(problems, fmt.Sprintf("%s names both currency %q and item %q; a grant moves one or the other", where, g.Currency, g.Item))
			continue
		case g.Currency == "" && g.Item == "":
			problems = append(problems, fmt.Sprintf("%s has a grant with neither a currency nor an item", where))
			continue
		case g.Amount <= 0:
			problems = append(problems, fmt.Sprintf("%s grants %d; an amount must be positive", where, g.Amount))
			continue
		}
		name := g.Currency
		if g.Item != "" {
			name = "item:" + g.Item
			if _, known := s.items[g.Item]; !known {
				problems = append(problems, fmt.Sprintf("%s grants unknown item %q", where, g.Item))
				continue
			}
		} else if !s.known[g.Currency] {
			problems = append(problems, fmt.Sprintf("%s grants unknown currency %q", where, g.Currency))
			continue
		}
		if seen[name] {
			problems = append(problems, fmt.Sprintf("%s names %q twice", where, strings.TrimPrefix(name, "item:")))
			continue
		}
		seen[name] = true
		out = append(out, g)
	}
	if len(problems) > 0 {
		return nil, problems
	}
	sortGrants(out)
	return out, nil
}

// sortGrants gives every payout list one order, so two calls produce the same bytes and a
// stored result is stable.
func sortGrants(g []Granted) {
	sort.Slice(g, func(i, j int) bool {
		a, b := g[i].Currency+"\x00"+g[i].Item, g[j].Currency+"\x00"+g[j].Item
		return a < b
	})
}

// validatePoolCost checks a pool's cost: each entry is a currency or an item (not both), amounts
// are positive, nothing repeats, every currency is declared, and every item is declared and
// stackable (a possession cannot be spent as a cost). It reports whether the cost is bad.
func (s *Set) validatePoolCost(costs []Granted) bool {
	if len(costs) == 0 {
		return true
	}
	seenCurrency, seenItem := map[string]bool{}, map[string]bool{}
	for _, c := range costs {
		switch {
		case c.Amount <= 0:
			return true
		case (c.Currency == "") == (c.Item == ""):
			return true
		case c.Currency != "":
			if !s.known[c.Currency] || seenCurrency[c.Currency] {
				return true
			}
			seenCurrency[c.Currency] = true
		default:
			it, declared := s.items[c.Item]
			if !declared || !it.Stackable || seenItem[c.Item] {
				return true
			}
			seenItem[c.Item] = true
		}
	}
	return false
}

// validateCost checks a cost list: money only, positive, no repeats, declared currencies. An
// item cost is refused because spending an item is a consume, not a purchase.
func (s *Set) validateCost(where string, costs []Granted) bool {
	if len(costs) == 0 {
		return true
	}
	seen := map[string]bool{}
	bad := false
	for _, c := range costs {
		switch {
		case c.Item != "":
			bad = true
		case !s.known[c.Currency]:
			bad = true
		case c.Amount <= 0:
			bad = true
		case seen[c.Currency]:
			bad = true
		}
		seen[c.Currency] = true
	}
	return bad
}

// strictUnmarshal decodes a document and refuses an unknown field, so a typo in a published
// document is a load failure rather than a silently ignored value.
func strictUnmarshal(body []byte, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	// Trailing data after the document is a malformed document, not one to ignore.
	if dec.More() {
		return fmt.Errorf("trailing data after the JSON document")
	}
	return nil
}

// validName bounds a currency, class, item, offer, pool, track or counter name. Lower-case and
// punctuation from [._:-] only: these strings reach metric labels and metric labels are not
// free.
func validName(name string, max int) bool {
	if name == "" || len(name) > max {
		return false
	}
	for _, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '_', c == '-', c == ':':
		default:
			return false
		}
	}
	return true
}
