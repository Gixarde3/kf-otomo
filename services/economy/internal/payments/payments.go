// Package payments is the store-neutral half of purchases and payments (design/47): what a
// verified store transaction is, what a store's or processor's notification says, and the one
// interface a web payment driver implements.
//
// The stores live in subpackages (appstore, play) and the web payment drivers in theirs (stripe),
// each with every network call behind an interface so a test can stand in a fake server, a test
// certificate chain and a test key. Nothing here touches the ledger: internal/purchases is the
// orchestration and internal/store the transaction.
package payments

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// The two app stores. A web payment driver is named by its own Name().
const (
	StoreApple  = "apple"
	StoreGoogle = "google"
)

// The states a store reports a transaction in. Only Purchased is granted.
const (
	StatePurchased = "purchased"
	StatePending   = "pending"
	StateCancelled = "cancelled"
	StateRevoked   = "revoked"
)

// The environments a transaction is made in.
const (
	EnvProduction = "production"
	EnvSandbox    = "sandbox"
	EnvTest       = "test"
)

// Transaction is a store transaction the store itself vouched for: a signature this service
// verified, or an answer from the store's own API.
type Transaction struct {
	Store string
	// TransactionID is unique per purchase in the store: Apple's transactionId, Google's orderId
	// (or the purchase token when the store gave no order id, as for a licence tester's purchase),
	// a processor's payment id.
	TransactionID string
	// OriginalID links the purchases of one subscription or one checkout: Apple's
	// originalTransactionId, Google's purchase token, a processor's checkout session id.
	OriginalID string
	// StoreProductID is the store's own product id (sku, price id).
	StoreProductID string
	Quantity       int64
	PurchasedAt    time.Time
	Environment    string
	// AccountToken is the player id the purchase carries when the game set one at purchase time
	// (Apple's appAccountToken, Google's obfuscatedExternalAccountId, the checkout's player), or "".
	AccountToken string
	// PriceMicros and PriceCurrency are what the store reports was paid, in millionths of the
	// currency unit; zero and "" when the store did not say.
	PriceMicros   int64
	PriceCurrency string
	State         string
	Subscription  bool
	// NeedsAcknowledge says the store refunds the purchase by itself unless it is acknowledged
	// (Google Play's three-day rule). The purchase service acknowledges after the grant commits.
	NeedsAcknowledge bool
	// PurchaseToken is the token Google's acknowledge and consume calls take.
	PurchaseToken string
}

// The kinds of notification. A notification of any other kind is answered and ignored.
const (
	NotePurchase       = "purchase"        // a completed purchase; granted if it names its player
	NoteRefund         = "refund"          // the store or processor refunded it
	NoteRevoke         = "revoke"          // revoked (chargeback, family sharing removed, dispute)
	NoteRefundReversed = "refund_reversed" // a refund was reversed: grant again
	NotePartialRefund  = "partial_refund"  // part of the price was returned: flagged for staff
	NoteCheckoutClosed = "checkout_closed" // a web checkout expired unpaid
	NoteIgnore         = "ignore"          // understood and not acted on (a renewal preference, a test)
)

// Notification is what a store's or processor's message says about one transaction.
type Notification struct {
	// Source is apple, google or a driver's name; EventID is the sender's own id for this message,
	// which is what makes a redelivery a no-op.
	Source  string
	EventID string
	Kind    string
	// Type is the sender's own name for the event, kept for the record.
	Type string
	// TransactionID and OriginalID find the purchase; either may be empty.
	TransactionID string
	OriginalID    string
	// Transaction is the verified transaction when the message carries one (Apple's signed
	// transaction, a processor's completed checkout) or the store was asked for it.
	Transaction *Transaction
	// CheckoutID is this service's checkout id, for a processor's completion event.
	CheckoutID string
	// Detail is what the record of the event keeps (refund amount, reason codes).
	Detail map[string]any
}

// Errors a store or driver answers with. The purchase service maps them to the route's codes.
var (
	// ErrInvalidReceipt is a transaction or notification whose signature, chain, bundle,
	// package or environment this service refuses.
	ErrInvalidReceipt = errors.New("invalid receipt")
	// ErrStoreUnavailable is a store or processor API that could not be reached or answered 5xx.
	ErrStoreUnavailable = errors.New("store unavailable")
	// ErrNotFound is a store that does not know the transaction.
	ErrNotFound = errors.New("transaction not found at the store")
)

// CheckoutRequest is what a web payment driver needs to create a checkout.
type CheckoutRequest struct {
	// CheckoutID is this service's id; the driver hands it to the processor so the completion
	// event names it (Stripe's client_reference_id).
	CheckoutID string
	PlayerID   string
	ProductID  string
	// PriceID is the processor's own product or price id from economy.store_products.
	PriceID  string
	Quantity int64
	// IdempotencyKey makes a retried creation the same checkout at the processor.
	IdempotencyKey string
}

// Checkout is what the processor created.
type Checkout struct {
	ExternalID string
	URL        string
	ExpiresAt  time.Time
}

// Driver is a web payment processor. A driver is a module: it is constructed from its own
// configuration and registered by name, and nothing else in the service names it.
type Driver interface {
	// Name is the driver's key in economy.store_products and in the webhook path.
	Name() string
	// CreateCheckout creates a hosted checkout for one product.
	CreateCheckout(ctx context.Context, req CheckoutRequest) (Checkout, error)
	// VerifyWebhook checks the signature of a webhook delivery. It must run before ParseWebhook.
	VerifyWebhook(header http.Header, body []byte, now time.Time) error
	// ParseWebhook maps a verified delivery to a notification.
	ParseWebhook(body []byte) (Notification, error)
}
