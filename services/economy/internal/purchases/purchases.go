// Package purchases is the orchestration of store purchases and web payments (design/47): it takes
// what a client or a store sent, has the store's package verify it, maps the store's product to an
// economy.store_products product, and hands the ledger one verified transaction to record and
// grant, or one purchase to reverse.
//
// It holds no state. The ledger (internal/store) is the transaction and the lock; this package is
// the order of the checks and the mapping from a store's vocabulary to the economy's.
package purchases

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/payments"
	"github.com/otomo-live/otomo/services/economy/internal/payments/play"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

var (
	// ErrStoreNotConfigured is a store this deployment has not configured.
	ErrStoreNotConfigured = errors.New("store not configured")
	// ErrDriverNotConfigured is a web payment driver this deployment has not configured.
	ErrDriverNotConfigured = errors.New("payment driver not configured")
	// ErrPurchaseNotCompleted is a transaction the store reports pending or cancelled.
	ErrPurchaseNotCompleted = errors.New("purchase not completed")
	// ErrPurchaseRevoked is a transaction the store reports refunded or revoked already.
	ErrPurchaseRevoked = errors.New("purchase revoked")
	// ErrDriverRequired is a checkout that names no driver when several are configured.
	ErrDriverRequired = errors.New("payment driver required")
)

// Store is the ledger half this package drives. *store.Ledger implements it.
type Store interface {
	RecordStorePurchase(ctx context.Context, req store.StorePurchaseRequest) (store.StorePurchaseResult, error)
	ReverseStorePurchase(ctx context.Context, req store.ReverseRequest) (store.StorePurchase, bool, error)
	RegrantStorePurchase(ctx context.Context, id uuid.UUID, kind, actor, reason string) (store.StorePurchase, bool, error)
	FlagStorePurchase(ctx context.Context, id uuid.UUID, kind, actor string, detail map[string]any) error
	FindStorePurchase(ctx context.Context, storeName, transactionID, originalID string) (store.StorePurchase, error)
	StorePurchase(ctx context.Context, id uuid.UUID) (store.StorePurchase, error)
	StorePurchases(ctx context.Context, playerID uuid.UUID, limit int) ([]store.StorePurchase, error)
	StorePurchaseEvents(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]store.PurchaseEvent, error)
	StoreDebts(ctx context.Context, playerID uuid.UUID) ([]store.CurrencyAmount, error)
	PurchaseCapRemaining(ctx context.Context, playerID uuid.UUID, value int64) (bool, *int64, error)
	CreateCheckout(ctx context.Context, playerID uuid.UUID, driver, productID string) (uuid.UUID, error)
	SetCheckoutSession(ctx context.Context, id uuid.UUID, externalID, url string) error
	CloseCheckout(ctx context.Context, id uuid.UUID) error
	Checkout(ctx context.Context, id uuid.UUID) (store.Checkout, error)
	NotificationSeen(ctx context.Context, source, eventID string) (bool, error)
	RecordNotification(ctx context.Context, source, eventID, kind, outcome string) error
}

// Apple verifies App Store signed values (appstore.Verifier).
type Apple interface {
	VerifyTransaction(signed string) (payments.Transaction, error)
	ParseNotification(body []byte) (payments.Notification, error)
}

// Google verifies Play purchases and acknowledges them (play.Client).
type Google interface {
	Verify(ctx context.Context, productID, token string, subscription bool) (payments.Transaction, error)
	Acknowledge(ctx context.Context, productID, token string, subscription, consume bool) error
}

// GooglePush authenticates and parses Real-time Developer Notifications (play.PushVerifier).
type GooglePush interface {
	Authenticate(authorization string) error
	Parse(body []byte) (payments.Notification, *play.Pending, error)
}

// Stage says where a before-purchase hook is called from.
const (
	// StageCheck is the client asking whether it may start a store purchase.
	StageCheck = "check"
	// StageCheckout is a web checkout about to be created: the last point before money moves.
	StageCheckout = "checkout"
)

// BeforePurchase is what the before-purchase hook is told.
type BeforePurchase struct {
	PlayerID  uuid.UUID
	ProductID string
	Store     string
	Stage     string
}

// Hook is the before-purchase hook point. The economy's before_purchase hooks (design/44) are
// installed here with WithHook, and the hook's own refusal (hook_denied, hook_unavailable) is
// returned unchanged before the player pays. It is called where a purchase starts, the client's
// check and a web checkout's creation, and not for a store transaction the client submits after
// paying: refusing a purchase the store has already charged for would take the money and give
// nothing. A before_purchase hook may allow or deny; it never changes what a product grants.
type Hook interface {
	BeforePurchase(ctx context.Context, in BeforePurchase) error
}

// HookFunc adapts a function to Hook.
type HookFunc func(ctx context.Context, in BeforePurchase) error

// BeforePurchase calls f.
func (f HookFunc) BeforePurchase(ctx context.Context, in BeforePurchase) error { return f(ctx, in) }

// Service is the purchase surface.
type Service struct {
	store   Store
	rules   func() *rules.Set
	apple   Apple
	google  Google
	push    GooglePush
	drivers map[string]payments.Driver
	hook    Hook
	log     *slog.Logger
	now     func() time.Time
}

// New builds the service. Stores and drivers are added with the With methods; one not added is
// not configured.
func New(s Store, r func() *rules.Set, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{store: s, rules: r, drivers: map[string]payments.Driver{}, log: log, now: time.Now}
}

// WithApple configures App Store verification.
func (s *Service) WithApple(a Apple) *Service { s.apple = a; return s }

// WithGoogle configures Play verification, and push notifications when p is not nil.
func (s *Service) WithGoogle(g Google, p GooglePush) *Service { s.google, s.push = g, p; return s }

// WithDriver registers a web payment driver under its name.
func (s *Service) WithDriver(d payments.Driver) *Service { s.drivers[d.Name()] = d; return s }

// WithHook installs the before-purchase hook.
func (s *Service) WithHook(h Hook) *Service { s.hook = h; return s }

// WithClock replaces the clock. Tests only.
func (s *Service) WithClock(f func() time.Time) *Service { s.now = f; return s }

func (s *Service) products() *rules.StoreProducts {
	if s.rules == nil {
		return nil
	}
	return s.rules().StoreProducts()
}

// Stores lists the app stores configured, sorted.
func (s *Service) Stores() []string {
	out := []string{}
	if s.apple != nil {
		out = append(out, payments.StoreApple)
	}
	if s.google != nil {
		out = append(out, payments.StoreGoogle)
	}
	return out
}

// Drivers lists the web payment drivers configured, sorted.
func (s *Service) Drivers() []string {
	out := make([]string, 0, len(s.drivers))
	for name := range s.drivers {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Products lists economy.store_products.
func (s *Service) Products() []rules.StoreProduct { return s.products().Products() }

// CheckResult is what a pre-purchase check answers.
type CheckResult struct {
	ProductID string
	Allowed   bool
	Value     int64
	Remaining *int64
}

// Check asks whether the player may start a purchase of productID now: the before-purchase hook
// and the minors' purchase cap. A refusal is an error (the hook's, or ledger.ErrMinorSpendLimit).
func (s *Service) Check(ctx context.Context, playerID uuid.UUID, productID string) (CheckResult, error) {
	prod, ok := s.products().Product(productID)
	if !ok {
		return CheckResult{}, fmt.Errorf("%w: %q", store.ErrUnknownStoreProduct, productID)
	}
	if err := s.before(ctx, playerID, prod.ID, "", StageCheck); err != nil {
		return CheckResult{}, err
	}
	allowed, remaining, err := s.store.PurchaseCapRemaining(ctx, playerID, prod.Value)
	if err != nil {
		return CheckResult{}, err
	}
	res := CheckResult{ProductID: prod.ID, Allowed: allowed, Value: prod.Value, Remaining: remaining}
	if !allowed {
		return res, minorLimit(prod.Value, remaining)
	}
	return res, nil
}

func (s *Service) before(ctx context.Context, playerID uuid.UUID, productID, storeName, stage string) error {
	if s.hook == nil {
		return nil
	}
	return s.hook.BeforePurchase(ctx, BeforePurchase{PlayerID: playerID, ProductID: productID, Store: storeName, Stage: stage})
}

// VerifyInput is a client's submission of a store transaction.
type VerifyInput struct {
	Store string
	// SignedTransaction is the App Store's signed transaction.
	SignedTransaction string
	// ProductID, PurchaseToken and Subscription name a Play purchase.
	ProductID     string
	PurchaseToken string
	Subscription  bool
}

// Verify verifies a client's store transaction, records it against the player and grants it. A
// transaction already recorded for this player is a replay that grants nothing.
func (s *Service) Verify(ctx context.Context, playerID uuid.UUID, in VerifyInput) (store.StorePurchaseResult, error) {
	var txn payments.Transaction
	var err error
	switch in.Store {
	case payments.StoreApple:
		if s.apple == nil {
			return store.StorePurchaseResult{}, fmt.Errorf("%w: apple", ErrStoreNotConfigured)
		}
		txn, err = s.apple.VerifyTransaction(in.SignedTransaction)
	case payments.StoreGoogle:
		if s.google == nil {
			return store.StorePurchaseResult{}, fmt.Errorf("%w: google", ErrStoreNotConfigured)
		}
		txn, err = s.google.Verify(ctx, in.ProductID, in.PurchaseToken, in.Subscription)
	default:
		return store.StorePurchaseResult{}, fmt.Errorf("%w: %q", ErrStoreNotConfigured, in.Store)
	}
	if err != nil {
		return store.StorePurchaseResult{}, err
	}
	switch txn.State {
	case payments.StatePurchased:
	case payments.StateRevoked:
		return store.StorePurchaseResult{}, fmt.Errorf("%w: the store reports %s transaction %s revoked", ErrPurchaseRevoked, txn.Store, txn.TransactionID)
	default:
		return store.StorePurchaseResult{}, fmt.Errorf("%w: the store reports it %s", ErrPurchaseNotCompleted, txn.State)
	}
	if txn.AccountToken != "" && txn.AccountToken != playerID.String() {
		return store.StorePurchaseResult{}, fmt.Errorf("%w: the transaction's account token names another player", store.ErrPurchaseOwnedByOther)
	}
	return s.record(ctx, playerID, txn, uuid.Nil(), "player")
}

// record maps a verified transaction to its product, records and grants it, and acknowledges a
// Play purchase that was granted.
func (s *Service) record(ctx context.Context, playerID uuid.UUID, txn payments.Transaction, checkoutID uuid.UUID, actor string) (store.StorePurchaseResult, error) {
	set := s.products()
	prod, ok := set.ForStore(txn.Store, txn.StoreProductID)
	if !ok {
		return store.StorePurchaseResult{}, fmt.Errorf("%w: %s product %q is not mapped in %s", store.ErrUnknownStoreProduct, txn.Store, txn.StoreProductID, rules.NamespaceStoreProducts)
	}
	res, err := s.store.RecordStorePurchase(ctx, store.StorePurchaseRequest{
		PlayerID: playerID, Txn: txn, Product: prod, Policy: set.PolicyFor(prod), CheckoutID: checkoutID, Actor: actor,
	})
	if err != nil && res.Purchase.ID == uuid.Nil() {
		return res, err
	}
	// A held purchase is deliberately not acknowledged: Play refunds an unacknowledged purchase by
	// itself after three days, which is the right end for one the economy would not grant.
	if txn.NeedsAcknowledge && s.google != nil && res.Purchase.State == store.PurchaseGranted {
		consume := prod.Kind == rules.ProductConsumable
		if ackErr := s.google.Acknowledge(ctx, txn.StoreProductID, txn.PurchaseToken, txn.Subscription, consume); ackErr != nil {
			// The grant is committed; the next submission of the same purchase asks Google again and
			// acknowledges then. Logged so an operator sees a purchase drifting toward the deadline.
			s.log.WarnContext(ctx, "play acknowledge failed; it is retried on the next submission",
				slog.String("purchase_id", res.Purchase.ID.String()), slog.Any("error", ackErr))
		}
	}
	return res, err
}

// Purchase reads one of the player's purchases. Another player's id reads as not found.
func (s *Service) Purchase(ctx context.Context, playerID, id uuid.UUID) (store.StorePurchase, error) {
	p, err := s.store.StorePurchase(ctx, id)
	if err != nil {
		return store.StorePurchase{}, err
	}
	if p.PlayerID != playerID {
		return store.StorePurchase{}, fmt.Errorf("%w: %s", store.ErrPurchaseNotFound, id)
	}
	return p, nil
}

// Purchases lists the player's purchases, newest first.
func (s *Service) Purchases(ctx context.Context, playerID uuid.UUID, limit int) ([]store.StorePurchase, error) {
	return s.store.StorePurchases(ctx, playerID, limit)
}

// CreateCheckout records a web checkout and has the driver create it at the processor.
func (s *Service) CreateCheckout(ctx context.Context, playerID uuid.UUID, productID, driver string) (store.Checkout, error) {
	prod, ok := s.products().Product(productID)
	if !ok {
		return store.Checkout{}, fmt.Errorf("%w: %q", store.ErrUnknownStoreProduct, productID)
	}
	if driver == "" {
		switch len(s.drivers) {
		case 0:
			return store.Checkout{}, fmt.Errorf("%w: no web payment driver is configured", ErrDriverNotConfigured)
		case 1:
			driver = s.Drivers()[0]
		default:
			return store.Checkout{}, fmt.Errorf("%w: several drivers are configured (%s)", ErrDriverRequired, strings.Join(s.Drivers(), ", "))
		}
	}
	d, ok := s.drivers[driver]
	if !ok {
		return store.Checkout{}, fmt.Errorf("%w: %q", ErrDriverNotConfigured, driver)
	}
	priceID, ok := prod.Stores[driver]
	if !ok {
		return store.Checkout{}, fmt.Errorf("%w: %q is not sold through %s", store.ErrUnknownStoreProduct, productID, driver)
	}
	if err := s.before(ctx, playerID, prod.ID, driver, StageCheckout); err != nil {
		return store.Checkout{}, err
	}
	allowed, remaining, err := s.store.PurchaseCapRemaining(ctx, playerID, prod.Value)
	if err != nil {
		return store.Checkout{}, err
	}
	if !allowed {
		return store.Checkout{}, minorLimit(prod.Value, remaining)
	}
	id, err := s.store.CreateCheckout(ctx, playerID, driver, prod.ID)
	if err != nil {
		return store.Checkout{}, err
	}
	c, err := d.CreateCheckout(ctx, payments.CheckoutRequest{
		CheckoutID: id.String(), PlayerID: playerID.String(), ProductID: prod.ID, PriceID: priceID, Quantity: 1, IdempotencyKey: "checkout-" + id.String(),
	})
	if err != nil {
		_ = s.store.CloseCheckout(context.WithoutCancel(ctx), id)
		return store.Checkout{}, err
	}
	if err := s.store.SetCheckoutSession(ctx, id, c.ExternalID, c.URL); err != nil {
		return store.Checkout{}, err
	}
	return s.store.Checkout(ctx, id)
}

// Checkout reads one of the player's checkouts. Another player's id reads as not found.
func (s *Service) Checkout(ctx context.Context, playerID, id uuid.UUID) (store.Checkout, error) {
	c, err := s.store.Checkout(ctx, id)
	if err != nil {
		return store.Checkout{}, err
	}
	if c.PlayerID != playerID {
		return store.Checkout{}, fmt.Errorf("%w: checkout %s", store.ErrPurchaseNotFound, id)
	}
	return c, nil
}

// StaffRefund reverses a purchase's grant by hand. It moves no money at the store.
func (s *Service) StaffRefund(ctx context.Context, id uuid.UUID, actor, reason string) (store.StorePurchase, bool, error) {
	return s.store.ReverseStorePurchase(ctx, store.ReverseRequest{PurchaseID: id, Kind: store.EventStaffRefund, Actor: "staff:" + actor, Reason: reason})
}

// StaffRegrant grants a purchase again by hand.
func (s *Service) StaffRegrant(ctx context.Context, id uuid.UUID, actor, reason string) (store.StorePurchase, bool, error) {
	return s.store.RegrantStorePurchase(ctx, id, store.EventStaffRegrant, "staff:"+actor, reason)
}

// PlayerPurchases is the staff read: purchases with their events, and the player's debts.
func (s *Service) PlayerPurchases(ctx context.Context, playerID uuid.UUID, limit int) ([]store.StorePurchase, map[uuid.UUID][]store.PurchaseEvent, []store.CurrencyAmount, error) {
	list, err := s.store.StorePurchases(ctx, playerID, limit)
	if err != nil {
		return nil, nil, nil, err
	}
	ids := make([]uuid.UUID, 0, len(list))
	for _, p := range list {
		ids = append(ids, p.ID)
	}
	events, err := s.store.StorePurchaseEvents(ctx, ids)
	if err != nil {
		return nil, nil, nil, err
	}
	debts, err := s.store.StoreDebts(ctx, playerID)
	if err != nil {
		return nil, nil, nil, err
	}
	return list, events, debts, nil
}

// PurchaseEvents reads one purchase's events.
func (s *Service) PurchaseEvents(ctx context.Context, id uuid.UUID) ([]store.PurchaseEvent, error) {
	m, err := s.store.StorePurchaseEvents(ctx, []uuid.UUID{id})
	if err != nil {
		return nil, err
	}
	return m[id], nil
}

// HandleApple applies an App Store Server Notification v2.
func (s *Service) HandleApple(ctx context.Context, body []byte) (string, error) {
	if s.apple == nil {
		return "", fmt.Errorf("%w: apple", ErrStoreNotConfigured)
	}
	n, err := s.apple.ParseNotification(body)
	if err != nil {
		return "", err
	}
	return s.apply(ctx, n, nil)
}

// HandleGoogle applies a Pub/Sub push delivery of a Real-time Developer Notification.
func (s *Service) HandleGoogle(ctx context.Context, authorization string, body []byte) (string, error) {
	if s.push == nil || s.google == nil {
		return "", fmt.Errorf("%w: google notifications", ErrStoreNotConfigured)
	}
	if err := s.push.Authenticate(authorization); err != nil {
		return "", err
	}
	n, pending, err := s.push.Parse(body)
	if err != nil {
		return "", err
	}
	return s.apply(ctx, n, pending)
}

// HandleDriver applies a web payment driver's webhook delivery.
func (s *Service) HandleDriver(ctx context.Context, name string, header http.Header, body []byte) (string, error) {
	d, ok := s.drivers[name]
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrDriverNotConfigured, name)
	}
	if err := d.VerifyWebhook(header, body, s.now()); err != nil {
		return "", err
	}
	n, err := d.ParseWebhook(body)
	if err != nil {
		return "", err
	}
	return s.apply(ctx, n, nil)
}

// The outcomes a notification is recorded with.
const (
	OutcomeDuplicate = "duplicate"
	OutcomeIgnored   = "ignored"
	OutcomeGranted   = "granted"
	OutcomeHeld      = "held"
	OutcomeReplayed  = "replayed"
	OutcomeReversed  = "reversed"
	OutcomeUnchanged = "unchanged"
	OutcomeFlagged   = "flagged"
	OutcomeUnknown   = "unknown_purchase"
	OutcomeNoPlayer  = "no_player"
	OutcomeClosed    = "checkout_closed"
)

// apply acts on a verified notification once, by its sender's event id. An error is a failure the
// sender should retry (the route answers 5xx); everything this service decides not to act on is an
// outcome and answers 200, because a sender retrying a message nothing will change is noise.
func (s *Service) apply(ctx context.Context, n payments.Notification, pending *play.Pending) (string, error) {
	seen, err := s.store.NotificationSeen(ctx, n.Source, n.EventID)
	if err != nil {
		return "", err
	}
	if seen {
		return OutcomeDuplicate, nil
	}
	outcome, err := s.act(ctx, n, pending)
	if err != nil {
		return "", err
	}
	if err := s.store.RecordNotification(ctx, n.Source, n.EventID, n.Type, outcome); err != nil {
		return "", err
	}
	s.log.InfoContext(ctx, "payment notification applied", slog.String("source", n.Source), slog.String("type", n.Type),
		slog.String("kind", n.Kind), slog.String("outcome", outcome))
	return outcome, nil
}

func actorOf(source string) string {
	if source == payments.StoreApple || source == payments.StoreGoogle {
		return "store"
	}
	return "processor"
}

func (s *Service) act(ctx context.Context, n payments.Notification, pending *play.Pending) (string, error) {
	actor := actorOf(n.Source)
	switch n.Kind {
	case payments.NotePurchase:
		return s.notePurchase(ctx, n, pending, actor)
	case payments.NoteRefund, payments.NoteRevoke:
		p, err := s.store.FindStorePurchase(ctx, n.Source, n.TransactionID, n.OriginalID)
		if errors.Is(err, store.ErrPurchaseNotFound) {
			return OutcomeUnknown, nil
		}
		if err != nil {
			return "", err
		}
		kind := store.EventRefund
		if n.Kind == payments.NoteRevoke {
			kind = store.EventRevoke
		}
		_, changed, err := s.store.ReverseStorePurchase(ctx, store.ReverseRequest{PurchaseID: p.ID, Kind: kind, Actor: actor, Reason: n.Type, Detail: n.Detail})
		if err != nil {
			return "", err
		}
		if !changed {
			return OutcomeUnchanged, nil
		}
		return OutcomeReversed, nil
	case payments.NoteRefundReversed:
		p, err := s.store.FindStorePurchase(ctx, n.Source, n.TransactionID, n.OriginalID)
		if errors.Is(err, store.ErrPurchaseNotFound) {
			return OutcomeUnknown, nil
		}
		if err != nil {
			return "", err
		}
		_, changed, err := s.store.RegrantStorePurchase(ctx, p.ID, store.EventRefundReversed, actor, n.Type)
		if err != nil {
			if code := heldCode(err); code != "" {
				// The configuration refuses the grant now; staff decide, as for a held purchase.
				if ferr := s.store.FlagStorePurchase(ctx, p.ID, store.EventRefundReversed, actor, map[string]any{"refused": code}); ferr != nil {
					return "", ferr
				}
				return OutcomeFlagged, nil
			}
			return "", err
		}
		if !changed {
			return OutcomeUnchanged, nil
		}
		return OutcomeGranted, nil
	case payments.NotePartialRefund:
		p, err := s.store.FindStorePurchase(ctx, n.Source, n.TransactionID, n.OriginalID)
		if errors.Is(err, store.ErrPurchaseNotFound) {
			return OutcomeUnknown, nil
		}
		if err != nil {
			return "", err
		}
		if err := s.store.FlagStorePurchase(ctx, p.ID, store.EventPartialRefund, actor, n.Detail); err != nil {
			return "", err
		}
		return OutcomeFlagged, nil
	case payments.NoteCheckoutClosed:
		if id, err := uuid.Parse(n.CheckoutID); err == nil {
			if err := s.store.CloseCheckout(ctx, id); err != nil {
				return "", err
			}
		}
		return OutcomeClosed, nil
	}
	return OutcomeIgnored, nil
}

// notePurchase grants a purchase a store or processor reported, when it names its player: the
// account token a game set at purchase time, or the checkout this service created. A purchase that
// names nobody is left to the client's own submission.
func (s *Service) notePurchase(ctx context.Context, n payments.Notification, pending *play.Pending, actor string) (string, error) {
	txn := n.Transaction
	checkoutID := uuid.Nil()
	var playerID uuid.UUID
	if n.CheckoutID != "" {
		id, err := uuid.Parse(n.CheckoutID)
		if err != nil {
			return OutcomeNoPlayer, nil
		}
		c, err := s.store.Checkout(ctx, id)
		if errors.Is(err, store.ErrPurchaseNotFound) {
			return OutcomeNoPlayer, nil
		}
		if err != nil {
			return "", err
		}
		checkoutID, playerID = c.ID, c.PlayerID
		prod, ok := s.products().Product(c.ProductID)
		if !ok || txn == nil {
			return OutcomeIgnored, nil
		}
		t := *txn
		t.StoreProductID = prod.Stores[n.Source]
		txn = &t
	}
	if txn == nil && pending != nil {
		t, err := s.google.Verify(ctx, pending.ProductID, pending.Token, pending.Subscription)
		if errors.Is(err, payments.ErrStoreUnavailable) {
			return "", err
		}
		if err != nil {
			return OutcomeIgnored, nil
		}
		txn = &t
	}
	if txn == nil || txn.State != payments.StatePurchased {
		return OutcomeIgnored, nil
	}
	if playerID == uuid.Nil() {
		id, err := uuid.Parse(txn.AccountToken)
		if err != nil || id == uuid.Nil() {
			return OutcomeNoPlayer, nil
		}
		playerID = id
	}
	res, err := s.record(ctx, playerID, *txn, checkoutID, actor)
	switch {
	case errors.Is(err, store.ErrUnknownStoreProduct):
		return OutcomeIgnored, nil
	case errors.Is(err, store.ErrPurchaseOwnedByOther):
		return OutcomeUnchanged, nil
	case res.Purchase.ID != uuid.Nil() && res.Purchase.State == store.PurchaseHeld:
		return OutcomeHeld, nil
	case err != nil:
		return "", err
	case res.Replayed:
		return OutcomeReplayed, nil
	}
	return OutcomeGranted, nil
}

// minorLimit is the refusal of a purchase over the minors' purchase cap.
func minorLimit(value int64, remaining *int64) error {
	left := "none"
	if remaining != nil {
		left = fmt.Sprint(*remaining)
	}
	return fmt.Errorf("%w: this purchase is worth %d and %s of the purchase cap is left", ledger.ErrMinorSpendLimit, value, left)
}

// heldCode names a payout refusal the configuration causes.
func heldCode(err error) string {
	switch {
	case errors.Is(err, ledger.ErrBudgetExceeded):
		return "budget_exceeded"
	case errors.Is(err, ledger.ErrInstanceLimit):
		return "instance_limit"
	case errors.Is(err, ledger.ErrStackOverflow):
		return "stack_overflow"
	case errors.Is(err, ledger.ErrUnknownItem), errors.Is(err, ledger.ErrUnknownCurrency), errors.Is(err, store.ErrUnknownStoreProduct):
		return "unknown_item"
	}
	return ""
}
