// Package stripe is the global card processor's web payment driver: Checkout Sessions created
// through the processor's HTTP API, and webhook deliveries verified by their Stripe-Signature
// header.
//
// It is written against the documented wire format with no SDK: a checkout is one form-encoded
// POST, and a delivery is a JSON event whose header carries a timestamp and one or more v1
// signatures, each the hex HMAC-SHA256 of "<timestamp>.<raw body>" under the endpoint's signing
// secret. A delivery older or newer than the tolerance is refused, so a captured one cannot be
// replayed later; a delivery repeated inside the window is a duplicate the purchase service
// answers once (payment_notification).
package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/payments"
)

// Name is the driver's key in economy.store_products and in the webhook path.
const Name = "stripe"

// DefaultAPI is the processor's API base URL.
const DefaultAPI = "https://api.stripe.com"

// DefaultTolerance is how far a delivery's timestamp may be from now.
const DefaultTolerance = 5 * time.Minute

const maxResponse = 1 << 20

// Config is the driver's configuration.
type Config struct {
	// SecretKey authenticates API calls; WebhookSecret is the endpoint's signing secret.
	SecretKey     string
	WebhookSecret string
	// BaseURL is DefaultAPI unless a test points it at a fake server.
	BaseURL string
	// SuccessURL and CancelURL are where the hosted page sends the player afterwards. The
	// processor substitutes {CHECKOUT_SESSION_ID} in them.
	SuccessURL string
	CancelURL  string
	Tolerance  time.Duration
	HTTP       *http.Client
}

// Driver is the processor's payments.Driver.
type Driver struct {
	cfg Config
}

var _ payments.Driver = (*Driver)(nil)

// New builds the driver.
func New(cfg Config) (*Driver, error) {
	if cfg.SecretKey == "" || cfg.WebhookSecret == "" {
		return nil, errors.New("stripe: a secret key and a webhook signing secret are required")
	}
	if cfg.SuccessURL == "" || cfg.CancelURL == "" {
		return nil, errors.New("stripe: a success URL and a cancel URL are required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultAPI
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Tolerance <= 0 {
		cfg.Tolerance = DefaultTolerance
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 15 * time.Second}
	}
	return &Driver{cfg: cfg}, nil
}

// Name implements payments.Driver.
func (d *Driver) Name() string { return Name }

// CreateCheckout creates a Checkout Session in payment mode for one price.
//
// The session carries this service's checkout id twice: as client_reference_id, which the
// completion event names, and in the payment intent's metadata, which every charge, refund and
// dispute event about the payment carries. Nothing else about the player is sent.
func (d *Driver) CreateCheckout(ctx context.Context, req payments.CheckoutRequest) (payments.Checkout, error) {
	if req.PriceID == "" || req.CheckoutID == "" {
		return payments.Checkout{}, fmt.Errorf("stripe: a price id and a checkout id are required")
	}
	qty := max(req.Quantity, 1)
	form := url.Values{
		"mode":                    {"payment"},
		"line_items[0][price]":    {req.PriceID},
		"line_items[0][quantity]": {strconv.FormatInt(qty, 10)},
		"success_url":             {d.cfg.SuccessURL},
		"cancel_url":              {d.cfg.CancelURL},
		"client_reference_id":     {req.CheckoutID},
		"metadata[checkout_id]":   {req.CheckoutID},
		"metadata[product_id]":    {req.ProductID},
		"payment_intent_data[metadata][checkout_id]": {req.CheckoutID},
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.BaseURL+"/v1/checkout/sessions", strings.NewReader(form.Encode()))
	if err != nil {
		return payments.Checkout{}, err
	}
	hreq.Header.Set("Authorization", "Bearer "+d.cfg.SecretKey)
	hreq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if req.IdempotencyKey != "" {
		hreq.Header.Set("Idempotency-Key", req.IdempotencyKey)
	}
	resp, err := d.cfg.HTTP.Do(hreq)
	if err != nil {
		return payments.Checkout{}, fmt.Errorf("%w: %v", payments.ErrStoreUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if resp.StatusCode != http.StatusOK {
		// The processor's error body is not passed on: it can name the account's configuration.
		return payments.Checkout{}, fmt.Errorf("%w: the processor answered %d", payments.ErrStoreUnavailable, resp.StatusCode)
	}
	var out struct {
		ID        string `json:"id"`
		URL       string `json:"url"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.ID == "" || out.URL == "" {
		return payments.Checkout{}, fmt.Errorf("%w: the processor's answer has no session id or url", payments.ErrStoreUnavailable)
	}
	c := payments.Checkout{ExternalID: out.ID, URL: out.URL}
	if out.ExpiresAt > 0 {
		c.ExpiresAt = time.Unix(out.ExpiresAt, 0).UTC()
	}
	return c, nil
}

// VerifyWebhook checks the Stripe-Signature header against the raw body.
func (d *Driver) VerifyWebhook(header http.Header, body []byte, now time.Time) error {
	return VerifySignature(header.Get("Stripe-Signature"), body, d.cfg.WebhookSecret, d.cfg.Tolerance, now)
}

// VerifySignature is the signature check on its own: "t=<unix>,v1=<hex>[,v1=<hex>...]", any v1
// matching the HMAC of "<t>.<body>", and t within tolerance of now.
func VerifySignature(header string, body []byte, secret string, tolerance time.Duration, now time.Time) error {
	if header == "" {
		return fmt.Errorf("%w: no Stripe-Signature header", payments.ErrInvalidReceipt)
	}
	var ts string
	var sigs [][]byte
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			if b, err := hex.DecodeString(v); err == nil {
				sigs = append(sigs, b)
			}
		}
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 {
		return fmt.Errorf("%w: the Stripe-Signature header has no timestamp or no v1 signature", payments.ErrInvalidReceipt)
	}
	at := time.Unix(unix, 0)
	if d := now.Sub(at); d > tolerance || d < -tolerance {
		return fmt.Errorf("%w: the delivery's timestamp is outside the %s tolerance", payments.ErrInvalidReceipt, tolerance)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	want := mac.Sum(nil)
	for _, s := range sigs {
		if hmac.Equal(s, want) {
			return nil
		}
	}
	return fmt.Errorf("%w: no v1 signature matches", payments.ErrInvalidReceipt)
}

// Sign returns a Stripe-Signature header for body at t, as the processor would. Tests use it, and
// so can an operator checking an endpoint by hand.
func Sign(body []byte, secret string, t time.Time) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	return "t=" + ts + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

type event struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Livemode bool   `json:"livemode"`
	Data     struct {
		Object json.RawMessage `json:"object"`
	} `json:"data"`
}

type sessionObject struct {
	ID                string            `json:"id"`
	ClientReferenceID string            `json:"client_reference_id"`
	PaymentStatus     string            `json:"payment_status"`
	PaymentIntent     string            `json:"payment_intent"`
	AmountTotal       int64             `json:"amount_total"`
	Currency          string            `json:"currency"`
	Created           int64             `json:"created"`
	Metadata          map[string]string `json:"metadata"`
}

type chargeObject struct {
	ID             string            `json:"id"`
	PaymentIntent  string            `json:"payment_intent"`
	Amount         int64             `json:"amount"`
	AmountRefunded int64             `json:"amount_refunded"`
	Refunded       bool              `json:"refunded"`
	Currency       string            `json:"currency"`
	Metadata       map[string]string `json:"metadata"`
}

type disputeObject struct {
	ID            string `json:"id"`
	PaymentIntent string `json:"payment_intent"`
	Charge        string `json:"charge"`
	Amount        int64  `json:"amount"`
	Reason        string `json:"reason"`
	Status        string `json:"status"`
}

// ParseWebhook maps an event to a notification.
func (d *Driver) ParseWebhook(body []byte) (payments.Notification, error) {
	var e event
	if err := json.Unmarshal(body, &e); err != nil || e.ID == "" || e.Type == "" {
		return payments.Notification{}, fmt.Errorf("%w: not a processor event", payments.ErrInvalidReceipt)
	}
	n := payments.Notification{Source: Name, EventID: e.ID, Type: e.Type, Kind: payments.NoteIgnore, Detail: map[string]any{}}
	env := payments.EnvTest
	if e.Livemode {
		env = payments.EnvProduction
	}
	switch e.Type {
	case "checkout.session.completed", "checkout.session.async_payment_succeeded":
		var s sessionObject
		if err := json.Unmarshal(e.Data.Object, &s); err != nil {
			return payments.Notification{}, fmt.Errorf("%w: the session object: %v", payments.ErrInvalidReceipt, err)
		}
		n.CheckoutID = s.ClientReferenceID
		n.OriginalID = s.ID
		if s.PaymentStatus != "paid" {
			// An asynchronous method (a bank debit) completes the session before it pays; the
			// async_payment_succeeded event is the one that grants.
			n.Detail["payment_status"] = s.PaymentStatus
			return n, nil
		}
		txn := s.PaymentIntent
		if txn == "" {
			txn = s.ID
		}
		n.Kind = payments.NotePurchase
		n.TransactionID = txn
		t := payments.Transaction{
			Store: Name, TransactionID: txn, OriginalID: s.ID, Quantity: 1, Environment: env,
			PriceCurrency: strings.ToUpper(s.Currency), PriceMicros: Micros(s.AmountTotal, s.Currency),
			State: payments.StatePurchased,
		}
		if s.Created > 0 {
			t.PurchasedAt = time.Unix(s.Created, 0).UTC()
		}
		n.Transaction = &t
	case "checkout.session.expired":
		var s sessionObject
		if err := json.Unmarshal(e.Data.Object, &s); err == nil {
			n.CheckoutID = s.ClientReferenceID
			n.OriginalID = s.ID
			n.Kind = payments.NoteCheckoutClosed
		}
	case "charge.refunded":
		var c chargeObject
		if err := json.Unmarshal(e.Data.Object, &c); err != nil {
			return payments.Notification{}, fmt.Errorf("%w: the charge object: %v", payments.ErrInvalidReceipt, err)
		}
		n.TransactionID = c.PaymentIntent
		n.CheckoutID = c.Metadata["checkout_id"]
		n.Detail["amount"] = c.Amount
		n.Detail["amount_refunded"] = c.AmountRefunded
		n.Detail["currency"] = c.Currency
		n.Kind = payments.NotePartialRefund
		if c.Refunded || (c.Amount > 0 && c.AmountRefunded >= c.Amount) {
			n.Kind = payments.NoteRefund
		}
	case "charge.dispute.created", "charge.dispute.closed":
		var dp disputeObject
		if err := json.Unmarshal(e.Data.Object, &dp); err != nil {
			return payments.Notification{}, fmt.Errorf("%w: the dispute object: %v", payments.ErrInvalidReceipt, err)
		}
		n.TransactionID = dp.PaymentIntent
		n.Detail["reason"] = dp.Reason
		n.Detail["status"] = dp.Status
		switch {
		case e.Type == "charge.dispute.created":
			n.Kind = payments.NoteRevoke
		case dp.Status == "won":
			// The dispute was decided for the merchant and the funds came back.
			n.Kind = payments.NoteRefundReversed
		}
	}
	return n, nil
}

// zeroDecimal and threeDecimal are the currencies whose minor unit is not a hundredth.
var (
	zeroDecimal  = map[string]bool{"bif": true, "clp": true, "djf": true, "gnf": true, "jpy": true, "kmf": true, "krw": true, "mga": true, "pyg": true, "rwf": true, "ugx": true, "vnd": true, "vuv": true, "xaf": true, "xof": true, "xpf": true}
	threeDecimal = map[string]bool{"bhd": true, "jod": true, "kwd": true, "omr": true, "tnd": true}
)

// Micros converts an amount in the processor's minor units of currency to millionths of a unit.
func Micros(amount int64, currency string) int64 {
	c := strings.ToLower(currency)
	switch {
	case zeroDecimal[c]:
		return amount * 1_000_000
	case threeDecimal[c]:
		return amount * 1_000
	default:
		return amount * 10_000
	}
}
