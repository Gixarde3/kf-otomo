package stripe_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/payments"
	"github.com/otomo-live/otomo/services/economy/internal/payments/stripe"
)

const secret = "whsec_test_only"

func driver(t *testing.T, base string) *stripe.Driver {
	t.Helper()
	d, err := stripe.New(stripe.Config{SecretKey: "sk_test_only", WebhookSecret: secret, BaseURL: base,
		SuccessURL: "https://game.example/paid?s={CHECKOUT_SESSION_ID}", CancelURL: "https://game.example/cancel"})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestCreateCheckout(t *testing.T) {
	var form map[string][]string
	var auth, idem string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/checkout/sessions" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		form, auth, idem = r.PostForm, r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_test_1", "url": "https://checkout.example/c/cs_test_1", "expires_at": 1900000000})
	}))
	defer srv.Close()
	c, err := driver(t, srv.URL).CreateCheckout(context.Background(), payments.CheckoutRequest{
		CheckoutID: "chk-1", ProductID: "gems.100", PriceID: "price_1", Quantity: 1, IdempotencyKey: "chk-1"})
	if err != nil {
		t.Fatal(err)
	}
	if c.ExternalID != "cs_test_1" || c.URL != "https://checkout.example/c/cs_test_1" || c.ExpiresAt.Unix() != 1900000000 {
		t.Errorf("got %+v", c)
	}
	if auth != "Bearer sk_test_only" || idem != "chk-1" {
		t.Errorf("auth %q idempotency %q", auth, idem)
	}
	for k, v := range map[string]string{"mode": "payment", "line_items[0][price]": "price_1", "client_reference_id": "chk-1",
		"payment_intent_data[metadata][checkout_id]": "chk-1"} {
		if got := form[k]; len(got) != 1 || got[0] != v {
			t.Errorf("%s = %v, want %q", k, got, v)
		}
	}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	if _, err := driver(t, srv.URL).CreateCheckout(context.Background(), payments.CheckoutRequest{CheckoutID: "x", PriceID: "p"}); !errors.Is(err, payments.ErrStoreUnavailable) {
		t.Errorf("a 500: %v", err)
	}
}

func TestVerifySignature(t *testing.T) {
	body := []byte(`{"id":"evt_1","type":"charge.refunded"}`)
	now := time.Now()
	d := driver(t, "")
	h := http.Header{}
	h.Set("Stripe-Signature", stripe.Sign(body, secret, now))
	if err := d.VerifyWebhook(h, body, now); err != nil {
		t.Fatalf("good signature: %v", err)
	}
	// A second v1 (a rolled secret) is accepted when either matches.
	h.Set("Stripe-Signature", stripe.Sign(body, secret, now)+",v1=00ff")
	if err := d.VerifyWebhook(h, body, now); err != nil {
		t.Errorf("two signatures: %v", err)
	}
	bad := map[string]string{
		"none":          "",
		"wrong secret":  stripe.Sign(body, "whsec_other", now),
		"too old":       stripe.Sign(body, secret, now.Add(-10*time.Minute)),
		"no timestamp":  "v1=abcdef",
		"other body":    stripe.Sign([]byte(`{"id":"evt_2"}`), secret, now),
		"only v0 given": "t=1,v0=abc",
	}
	for name, header := range bad {
		h.Set("Stripe-Signature", header)
		if err := d.VerifyWebhook(h, body, now); !errors.Is(err, payments.ErrInvalidReceipt) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestParseWebhook(t *testing.T) {
	d := driver(t, "")
	ev := func(typ string, obj map[string]any) []byte {
		b, _ := json.Marshal(map[string]any{"id": "evt_" + typ, "type": typ, "livemode": true, "data": map[string]any{"object": obj}})
		return b
	}
	n, err := d.ParseWebhook(ev("checkout.session.completed", map[string]any{"id": "cs_1", "client_reference_id": "chk-1",
		"payment_status": "paid", "payment_intent": "pi_1", "amount_total": 199, "currency": "eur"}))
	if err != nil || n.Kind != payments.NotePurchase || n.CheckoutID != "chk-1" || n.TransactionID != "pi_1" || n.Transaction == nil ||
		n.Transaction.PriceMicros != 1990000 || n.Transaction.PriceCurrency != "EUR" || n.Transaction.Environment != payments.EnvProduction {
		t.Errorf("completed: %+v %v", n, err)
	}
	n, _ = d.ParseWebhook(ev("checkout.session.completed", map[string]any{"id": "cs_2", "payment_status": "unpaid"}))
	if n.Kind != payments.NoteIgnore {
		t.Errorf("unpaid: %+v", n)
	}
	n, _ = d.ParseWebhook(ev("charge.refunded", map[string]any{"payment_intent": "pi_1", "amount": 199, "amount_refunded": 199, "refunded": true}))
	if n.Kind != payments.NoteRefund || n.TransactionID != "pi_1" {
		t.Errorf("refund: %+v", n)
	}
	n, _ = d.ParseWebhook(ev("charge.refunded", map[string]any{"payment_intent": "pi_1", "amount": 199, "amount_refunded": 50}))
	if n.Kind != payments.NotePartialRefund {
		t.Errorf("partial: %+v", n)
	}
	n, _ = d.ParseWebhook(ev("charge.dispute.created", map[string]any{"payment_intent": "pi_1", "reason": "fraudulent"}))
	if n.Kind != payments.NoteRevoke {
		t.Errorf("dispute: %+v", n)
	}
	n, _ = d.ParseWebhook(ev("charge.dispute.closed", map[string]any{"payment_intent": "pi_1", "status": "won"}))
	if n.Kind != payments.NoteRefundReversed {
		t.Errorf("dispute won: %+v", n)
	}
	n, _ = d.ParseWebhook(ev("checkout.session.expired", map[string]any{"id": "cs_3", "client_reference_id": "chk-3"}))
	if n.Kind != payments.NoteCheckoutClosed || n.CheckoutID != "chk-3" {
		t.Errorf("expired: %+v", n)
	}
	if stripe.Micros(500, "JPY") != 500_000_000 || stripe.Micros(1000, "kwd") != 1_000_000 {
		t.Error("minor unit exponents")
	}
}
