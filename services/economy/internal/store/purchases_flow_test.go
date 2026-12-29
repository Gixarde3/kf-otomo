// The purchase flow end to end: the store packages with test certificates, keys and fake servers,
// the purchase service, and this package's ledger on the test database. It lives in this package's
// tests because every test that truncates the database must run in one package.

package store_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/payments"
	"github.com/otomo-live/otomo/services/economy/internal/payments/appstore"
	"github.com/otomo-live/otomo/services/economy/internal/payments/appstore/appstoretest"
	"github.com/otomo-live/otomo/services/economy/internal/payments/play"
	"github.com/otomo-live/otomo/services/economy/internal/payments/stripe"
	"github.com/otomo-live/otomo/services/economy/internal/purchases"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

const (
	flowBundle   = "com.example.game"
	flowPkg      = "com.example.game"
	flowSecret   = "whsec_test_only"
	flowAudience = "https://example.test/webhooks/economy/google"
	flowPusher   = "flowPusher@example.iam.gserviceaccount.com"
)

const flowRulesDoc = `{"currencies": ["gems"], "items": [], "classes": {"seed": [{"currency": "gems", "amount": 1}]}}`

const flowProductsDoc = `{"products": [
  {"id": "gems.100", "stores": {"apple": "com.example.gems100", "google": "gems_100", "stripe": "price_gems_100"},
   "grants": [{"currency": "gems", "amount": 100}], "value": 199}
]}`

type flowWorld struct {
	ctx    context.Context
	ledger *store.Ledger
	svc    *purchases.Service
	chain  *appstoretest.Chain
	google *flowGoogle
	stripe *flowStripe
	push   *rsa.PrivateKey
}

// flowGoogle is the OAuth token endpoint and the Play Developer API.
type flowGoogle struct {
	srv      *httptest.Server
	mu       sync.Mutex
	products map[string]map[string]any
	acks     []string
}

func (f *flowGoogle) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/token" {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "expires_in": 3600})
		return
	}
	if r.Method == http.MethodPost {
		f.acks = append(f.acks, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		w.WriteHeader(http.StatusNoContent)
		return
	}
	tok := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	if p, ok := f.products[tok]; ok {
		_ = json.NewEncoder(w).Encode(p)
		return
	}
	http.NotFound(w, r)
}

type flowStripe struct {
	srv  *httptest.Server
	refs []string
}

func newFlowWorld(t *testing.T) *flowWorld {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	set, err := rules.Load(map[string][]byte{rules.NamespaceRules: []byte(flowRulesDoc), rules.NamespaceStoreProducts: []byte(flowProductsDoc)}, "r1", "config")
	if err != nil {
		t.Fatal(err)
	}
	w := &flowWorld{ctx: ctx, chain: appstoretest.NewChain(t, appstoretest.Options{})}
	w.ledger = store.NewLedger(db, func() *rules.Set { return set }, nil)
	w.svc = purchases.New(w.ledger, func() *rules.Set { return set }, nil)

	apple, err := appstore.New(appstore.Config{BundleID: flowBundle, Roots: []*x509.Certificate{w.chain.Root}})
	if err != nil {
		t.Fatal(err)
	}
	w.svc.WithApple(apple)

	w.google = &flowGoogle{products: map[string]map[string]any{}}
	w.google.srv = httptest.NewServer(http.HandlerFunc(w.google.handler))
	t.Cleanup(w.google.srv.Close)
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	sa, _ := json.Marshal(map[string]string{"client_email": "v@example.iam.gserviceaccount.com",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "token_uri": w.google.srv.URL + "/token"})
	tokens, err := play.ParseServiceAccount(sa, w.google.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	client, _ := play.New(play.Config{PackageName: flowPkg, BaseURL: w.google.srv.URL, Tokens: tokens, HTTP: w.google.srv.Client()})
	w.push, _ = rsa.GenerateKey(rand.Reader, 2048)
	push, _ := play.NewPush(play.PushConfig{Audience: flowAudience, ServiceAccount: flowPusher, PackageName: flowPkg,
		Keys: func(*jwt.Token) (any, error) { return &w.push.PublicKey, nil }})
	w.svc.WithGoogle(client, push)

	w.stripe = &flowStripe{}
	w.stripe.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		ref := r.PostForm.Get("client_reference_id")
		w.stripe.refs = append(w.stripe.refs, ref)
		_ = json.NewEncoder(rw).Encode(map[string]any{"id": "cs_" + ref, "url": "https://checkout.example/" + ref})
	}))
	t.Cleanup(w.stripe.srv.Close)
	d, _ := stripe.New(stripe.Config{SecretKey: "sk_test_only", WebhookSecret: flowSecret, BaseURL: w.stripe.srv.URL,
		SuccessURL: "https://game.example/ok", CancelURL: "https://game.example/cancel", HTTP: w.stripe.srv.Client()})
	w.svc.WithDriver(d)
	return w
}

func (w *flowWorld) balance(t *testing.T, p uuid.UUID) int64 {
	t.Helper()
	bal, err := w.ledger.Wallet(w.ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bal {
		if b.Currency == "gems" {
			return b.Balance
		}
	}
	return 0
}

func (w *flowWorld) appleTxn(t *testing.T, id string, token string) string {
	t.Helper()
	p := appstoretest.Transaction(flowBundle, id, "com.example.gems100")
	if token != "" {
		p["appAccountToken"] = token
	}
	return w.chain.Sign(t, p)
}

func (w *flowWorld) appleNote(t *testing.T, typ, uuid, signedTxn string) []byte {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"signedPayload": w.chain.Sign(t, appstoretest.Notification(flowBundle, typ, uuid, signedTxn))})
	return b
}

func TestAppleFlow(t *testing.T) {
	w := newFlowWorld(t)
	p := uuid.New()
	txn := w.appleTxn(t, "100", p.String())
	res, err := w.svc.Verify(w.ctx, p, purchases.VerifyInput{Store: payments.StoreApple, SignedTransaction: txn})
	if err != nil || res.Purchase.State != store.PurchaseGranted || w.balance(t, p) != 100 {
		t.Fatalf("verify: %+v %v", res.Purchase, err)
	}
	if _, err := w.svc.Verify(w.ctx, uuid.New(), purchases.VerifyInput{Store: payments.StoreApple, SignedTransaction: txn}); !errors.Is(err, store.ErrPurchaseOwnedByOther) {
		t.Errorf("another player's token: %v", err)
	}
	if _, err := w.svc.Verify(w.ctx, p, purchases.VerifyInput{Store: payments.StoreApple, SignedTransaction: appstoretest.Tamper(txn)}); !errors.Is(err, payments.ErrInvalidReceipt) {
		t.Errorf("tampered: %v", err)
	}

	out, err := w.svc.HandleApple(w.ctx, w.appleNote(t, "REFUND", "n-1", txn))
	if err != nil || out != purchases.OutcomeReversed || w.balance(t, p) != 0 {
		t.Fatalf("refund: %q %v balance %d", out, err, w.balance(t, p))
	}
	if out, _ := w.svc.HandleApple(w.ctx, w.appleNote(t, "REFUND", "n-1", txn)); out != purchases.OutcomeDuplicate {
		t.Errorf("redelivery: %q", out)
	}
	if out, err := w.svc.HandleApple(w.ctx, w.appleNote(t, "REFUND_REVERSED", "n-2", txn)); err != nil || out != purchases.OutcomeGranted || w.balance(t, p) != 100 {
		t.Errorf("refund reversed: %q %v", out, err)
	}

	// A purchase the client never submitted is granted from the notification when it names its player.
	other := uuid.New()
	if out, err := w.svc.HandleApple(w.ctx, w.appleNote(t, "ONE_TIME_CHARGE", "n-3", w.appleTxn(t, "200", other.String()))); err != nil || out != purchases.OutcomeGranted || w.balance(t, other) != 100 {
		t.Errorf("notification purchase: %q %v", out, err)
	}
	if out, _ := w.svc.HandleApple(w.ctx, w.appleNote(t, "ONE_TIME_CHARGE", "n-4", w.appleTxn(t, "300", ""))); out != purchases.OutcomeNoPlayer {
		t.Errorf("no account token: %q", out)
	}
	if out, _ := w.svc.HandleApple(w.ctx, w.appleNote(t, "REFUND", "n-5", w.appleTxn(t, "999", ""))); out != purchases.OutcomeUnknown {
		t.Errorf("refund of an unknown purchase: %q", out)
	}
}

func flowPushBody(t *testing.T, id string, note map[string]any) []byte {
	t.Helper()
	data, _ := json.Marshal(note)
	b, _ := json.Marshal(map[string]any{"message": map[string]any{"data": base64.StdEncoding.EncodeToString(data), "messageId": id}})
	return b
}

func TestGoogleFlow(t *testing.T) {
	w := newFlowWorld(t)
	p := uuid.New()
	w.google.products["tok-1"] = map[string]any{"purchaseState": 0, "acknowledgementState": 0, "orderId": "GPA.1",
		"purchaseTimeMillis": "1700000000000", "obfuscatedExternalAccountId": p.String()}
	res, err := w.svc.Verify(w.ctx, p, purchases.VerifyInput{Store: payments.StoreGoogle, ProductID: "gems_100", PurchaseToken: "tok-1"})
	if err != nil || res.Purchase.TransactionID != "GPA.1" || w.balance(t, p) != 100 {
		t.Fatalf("verify: %+v %v", res.Purchase, err)
	}
	if len(w.google.acks) != 1 || w.google.acks[0] != "tok-1:consume" {
		t.Errorf("a consumable is consumed after the grant: %v", w.google.acks)
	}
	w.google.products["tok-2"] = map[string]any{"purchaseState": 2, "orderId": "GPA.2"}
	if _, err := w.svc.Verify(w.ctx, p, purchases.VerifyInput{Store: payments.StoreGoogle, ProductID: "gems_100", PurchaseToken: "tok-2"}); !errors.Is(err, purchases.ErrPurchaseNotCompleted) {
		t.Errorf("pending: %v", err)
	}

	tok, _ := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "https://accounts.google.com", "aud": flowAudience,
		"email": flowPusher, "email_verified": true, "exp": time.Now().Add(time.Hour).Unix()}).SignedString(w.push)
	body := flowPushBody(t, "m-1", map[string]any{"packageName": flowPkg,
		"voidedPurchaseNotification": map[string]any{"purchaseToken": "tok-1", "orderId": "GPA.1", "productType": 2, "refundType": 1}})
	if _, err := w.svc.HandleGoogle(w.ctx, "Bearer forged", body); !errors.Is(err, payments.ErrInvalidReceipt) {
		t.Errorf("unauthenticated push: %v", err)
	}
	out, err := w.svc.HandleGoogle(w.ctx, "Bearer "+tok, body)
	if err != nil || out != purchases.OutcomeReversed || w.balance(t, p) != 0 {
		t.Errorf("voided: %q %v", out, err)
	}
}

func TestWebCheckoutFlow(t *testing.T) {
	w := newFlowWorld(t)
	p := uuid.New()
	c, err := w.svc.CreateCheckout(w.ctx, p, "gems.100", "")
	if err != nil || c.State != "open" || c.URL == "" || len(w.stripe.refs) != 1 || w.stripe.refs[0] != c.ID.String() {
		t.Fatalf("checkout: %+v %v", c, err)
	}
	send := func(typ string, obj map[string]any, id string) (string, error) {
		body, _ := json.Marshal(map[string]any{"id": id, "type": typ, "livemode": true, "data": map[string]any{"object": obj}})
		h := http.Header{}
		h.Set("Stripe-Signature", stripe.Sign(body, flowSecret, time.Now()))
		return w.svc.HandleDriver(w.ctx, stripe.Name, h, body)
	}
	out, err := send("checkout.session.completed", map[string]any{"id": "cs_x", "client_reference_id": c.ID.String(),
		"payment_status": "paid", "payment_intent": "pi_1", "amount_total": 199, "currency": "eur"}, "evt_1")
	if err != nil || out != purchases.OutcomeGranted || w.balance(t, p) != 100 {
		t.Fatalf("completed: %q %v", out, err)
	}
	got, err := w.svc.Checkout(w.ctx, p, c.ID)
	if err != nil || got.State != "completed" || got.PurchaseID == nil {
		t.Errorf("checkout after payment: %+v %v", got, err)
	}
	if _, err := w.svc.Checkout(w.ctx, uuid.New(), c.ID); !errors.Is(err, store.ErrPurchaseNotFound) {
		t.Errorf("another player's checkout: %v", err)
	}
	if out, err := send("charge.refunded", map[string]any{"payment_intent": "pi_1", "amount": 199, "amount_refunded": 199, "refunded": true}, "evt_2"); err != nil || out != purchases.OutcomeReversed || w.balance(t, p) != 0 {
		t.Errorf("refund: %q %v", out, err)
	}
	body := []byte(`{"id":"evt_3","type":"charge.refunded","data":{"object":{}}}`)
	h := http.Header{}
	h.Set("Stripe-Signature", stripe.Sign(body, "whsec_other", time.Now()))
	if _, err := w.svc.HandleDriver(w.ctx, stripe.Name, h, body); !errors.Is(err, payments.ErrInvalidReceipt) {
		t.Errorf("forged delivery: %v", err)
	}
	if _, err := w.svc.HandleDriver(w.ctx, "nosuch", h, body); !errors.Is(err, purchases.ErrDriverNotConfigured) {
		t.Errorf("unknown driver: %v", err)
	}
}

type flowRefuseAll struct{}

var errNotNow = errors.New("not now")

func (flowRefuseAll) BeforePurchase(context.Context, purchases.BeforePurchase) error {
	return errNotNow
}

func TestBeforePurchaseHook(t *testing.T) {
	w := newFlowWorld(t)
	w.svc.WithHook(flowRefuseAll{})
	if _, err := w.svc.Check(w.ctx, uuid.New(), "gems.100"); !errors.Is(err, errNotNow) {
		t.Errorf("check: %v", err)
	}
	if _, err := w.svc.CreateCheckout(w.ctx, uuid.New(), "gems.100", stripe.Name); !errors.Is(err, errNotNow) {
		t.Errorf("checkout: %v", err)
	}
	if len(w.stripe.refs) != 0 {
		t.Error("the processor was asked for a refused checkout")
	}
}

// TestStoreProductBeforePurchaseHook: the economy's before_purchase hook runs for a store product
// under "store:<product id>" with its store, before the player pays: a deny refuses the check and
// the checkout with hook_denied, and the processor is never asked.
func TestStoreProductBeforePurchaseHook(t *testing.T) {
	w := newFlowWorld(t)
	studio := newHookStudio(t)
	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules:         []byte(flowRulesDoc),
		rules.NamespaceStoreProducts: []byte(flowProductsDoc),
		rules.NamespaceHooks: []byte(`{"hooks": [{"name": "spend", "point": "before_purchase", "url": "` + studio.srv.URL +
			`/p", "secret": "s", "on_error": "block", "match": ["store:gems.100"]}]}`),
	}, "r2", "config")
	if err != nil {
		t.Fatal(err)
	}
	db, _ := testdb.Open(t)
	ledger := store.NewLedger(db, func() *rules.Set { return set }, nil).
		WithHooks(&hooks.Runner{Client: studio.srv.Client(), Store: store.NewHookStore(db), Secrets: func(string) ([]byte, error) { return hookKey, nil }})
	svc := purchases.New(ledger, func() *rules.Set { return set }, nil).WithHook(purchases.HookFunc(
		func(ctx context.Context, in purchases.BeforePurchase) error {
			prod, _ := set.StoreProducts().Product(in.ProductID)
			return ledger.StorePurchaseHook(ctx, in.PlayerID, "store-"+in.Stage+":"+uuid.New().String(), in.Store, prod)
		}))
	d, _ := stripe.New(stripe.Config{SecretKey: "sk_test_only", WebhookSecret: flowSecret, BaseURL: w.stripe.srv.URL,
		SuccessURL: "https://game.example/ok", CancelURL: "https://game.example/cancel", HTTP: w.stripe.srv.Client()})
	svc.WithDriver(d)

	p := uuid.New()
	if _, err := svc.Check(w.ctx, p, "gems.100"); err != nil {
		t.Fatalf("allowed check: %v", err)
	}
	studio.set(`{"decision":"deny","reason":"weekly limit"}`)
	if _, err := svc.Check(w.ctx, p, "gems.100"); !errors.Is(err, hooks.ErrDenied) {
		t.Errorf("denied check: %v", err)
	}
	if _, err := svc.CreateCheckout(w.ctx, p, "gems.100", stripe.Name); !errors.Is(err, hooks.ErrDenied) {
		t.Errorf("denied checkout: %v", err)
	}
	if len(w.stripe.refs) != 0 {
		t.Error("the processor was asked for a denied checkout")
	}
}
