package play_test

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/economy/internal/payments"
	"github.com/otomo-live/otomo/services/economy/internal/payments/play"
)

const pkg = "com.example.game"

// fakeGoogle is the token endpoint and the Play Developer API in one test server.
type fakeGoogle struct {
	srv       *httptest.Server
	tokens    atomic.Int32
	acks      []string
	products  map[string]map[string]any // token -> productPurchase
	subs      map[string]map[string]any
	failWith  int
	assertion jwt.MapClaims
	pub       *rsa.PublicKey
}

func newFake(t *testing.T, pub *rsa.PublicKey) *fakeGoogle {
	f := &fakeGoogle{products: map[string]map[string]any{}, subs: map[string]map[string]any{}, pub: pub}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			claims := jwt.MapClaims{}
			if _, err := jwt.ParseWithClaims(r.PostForm.Get("assertion"), claims, func(*jwt.Token) (any, error) { return f.pub, nil },
				jwt.WithValidMethods([]string{"RS256"})); err != nil {
				http.Error(w, "bad assertion", http.StatusUnauthorized)
				return
			}
			f.assertion = claims
			f.tokens.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-1", "expires_in": 3600})
			return
		}
		if r.Header.Get("Authorization") != "Bearer at-1" {
			http.Error(w, "no token", http.StatusUnauthorized)
			return
		}
		if f.failWith != 0 {
			w.WriteHeader(f.failWith)
			return
		}
		prefix := "/androidpublisher/v3/applications/" + pkg + "/purchases/"
		rest, ok := strings.CutPrefix(r.URL.Path, prefix)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPost {
			f.acks = append(f.acks, rest)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		switch {
		case strings.HasPrefix(rest, "products/"):
			tok := rest[strings.LastIndex(rest, "/")+1:]
			if p, ok := f.products[tok]; ok {
				_ = json.NewEncoder(w).Encode(p)
				return
			}
		case strings.HasPrefix(rest, "subscriptionsv2/tokens/"):
			tok := strings.TrimPrefix(rest, "subscriptionsv2/tokens/")
			if p, ok := f.subs[tok]; ok {
				_ = json.NewEncoder(w).Encode(p)
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func serviceAccount(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func client(t *testing.T) (*play.Client, *fakeGoogle) {
	t.Helper()
	key, keyPEM := serviceAccount(t)
	f := newFake(t, &key.PublicKey)
	raw, _ := json.Marshal(map[string]string{
		"type": "service_account", "client_email": "verifier@example.iam.gserviceaccount.com",
		"private_key": string(keyPEM), "private_key_id": "k1", "token_uri": f.srv.URL + "/token",
	})
	sa, err := play.ParseServiceAccount(raw, f.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	c, err := play.New(play.Config{PackageName: pkg, BaseURL: f.srv.URL, Tokens: sa, HTTP: f.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return c, f
}

func TestVerifyProduct(t *testing.T) {
	c, f := client(t)
	f.products["tok-1"] = map[string]any{"purchaseState": 0, "acknowledgementState": 0, "orderId": "GPA.1234",
		"purchaseTimeMillis": "1700000000000", "obfuscatedExternalAccountId": "ABC", "quantity": 2}
	got, err := c.Verify(context.Background(), "gems_100", "tok-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if got.TransactionID != "GPA.1234" || got.OriginalID != "tok-1" || got.Quantity != 2 || got.State != payments.StatePurchased ||
		!got.NeedsAcknowledge || got.AccountToken != "abc" || got.PurchasedAt.UnixMilli() != 1700000000000 {
		t.Errorf("got %+v", got)
	}
	if f.assertion["scope"] != "https://www.googleapis.com/auth/androidpublisher" || f.assertion["iss"] != "verifier@example.iam.gserviceaccount.com" {
		t.Errorf("assertion %v", f.assertion)
	}
	// The token is cached.
	if _, err := c.Verify(context.Background(), "gems_100", "tok-1", false); err != nil {
		t.Fatal(err)
	}
	if n := f.tokens.Load(); n != 1 {
		t.Errorf("%d token exchanges, want 1", n)
	}
	if err := c.Acknowledge(context.Background(), "gems_100", "tok-1", false, true); err != nil {
		t.Fatal(err)
	}
	if len(f.acks) != 1 || f.acks[0] != "products/gems_100/tokens/tok-1:consume" {
		t.Errorf("acks %v", f.acks)
	}
}

func TestVerifyProductStates(t *testing.T) {
	c, f := client(t)
	f.products["pending"] = map[string]any{"purchaseState": 2, "orderId": "GPA.2"}
	f.products["cancelled"] = map[string]any{"purchaseState": 1, "orderId": "GPA.3"}
	f.products["tester"] = map[string]any{"purchaseState": 0, "purchaseType": 0}
	for tok, want := range map[string]string{"pending": payments.StatePending, "cancelled": payments.StateCancelled} {
		got, err := c.Verify(context.Background(), "gems_100", tok, false)
		if err != nil || got.State != want {
			t.Errorf("%s: %+v %v", tok, got, err)
		}
	}
	if _, err := c.Verify(context.Background(), "gems_100", "tester", false); !errors.Is(err, payments.ErrInvalidReceipt) {
		t.Errorf("a licence tester's purchase without AllowTest: %v", err)
	}
	if _, err := c.Verify(context.Background(), "gems_100", "unknown", false); !errors.Is(err, payments.ErrNotFound) {
		t.Errorf("unknown token: %v", err)
	}
	f.failWith = http.StatusServiceUnavailable
	if _, err := c.Verify(context.Background(), "gems_100", "pending", false); !errors.Is(err, payments.ErrStoreUnavailable) {
		t.Errorf("a 503: %v", err)
	}
}

func TestVerifySubscription(t *testing.T) {
	c, f := client(t)
	f.subs["sub-1"] = map[string]any{"subscriptionState": "SUBSCRIPTION_STATE_ACTIVE", "latestOrderId": "GPA.9..0",
		"startTime": "2026-01-01T00:00:00Z", "acknowledgementState": "ACKNOWLEDGEMENT_STATE_PENDING",
		"lineItems": []any{map[string]any{"productId": "vip"}}}
	got, err := c.Verify(context.Background(), "vip", "sub-1", true)
	if err != nil {
		t.Fatal(err)
	}
	if got.TransactionID != "GPA.9..0" || !got.Subscription || !got.NeedsAcknowledge || got.State != payments.StatePurchased {
		t.Errorf("got %+v", got)
	}
	if _, err := c.Verify(context.Background(), "other", "sub-1", true); !errors.Is(err, payments.ErrInvalidReceipt) {
		t.Errorf("another product's subscription: %v", err)
	}
}

// pushToken mints a Pub/Sub push OIDC token signed by key.
func pushToken(t *testing.T, key *rsa.PrivateKey, claims jwt.MapClaims) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func delivery(t *testing.T, id string, notification map[string]any) []byte {
	t.Helper()
	data, _ := json.Marshal(notification)
	body, _ := json.Marshal(map[string]any{"message": map[string]any{"data": base64.StdEncoding.EncodeToString(data), "messageId": id},
		"subscription": "projects/p/subscriptions/s"})
	return body
}

func TestPush(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	p, err := play.NewPush(play.PushConfig{Audience: "https://example.test/webhooks/economy/google",
		ServiceAccount: "pusher@example.iam.gserviceaccount.com", PackageName: pkg,
		Keys: func(*jwt.Token) (any, error) { return &key.PublicKey, nil }})
	if err != nil {
		t.Fatal(err)
	}
	good := jwt.MapClaims{"iss": "https://accounts.google.com", "aud": "https://example.test/webhooks/economy/google",
		"email": "pusher@example.iam.gserviceaccount.com", "email_verified": true, "exp": time.Now().Add(time.Hour).Unix()}
	if err := p.Authenticate("Bearer " + pushToken(t, key, good)); err != nil {
		t.Errorf("good token: %v", err)
	}
	bad := map[string]string{
		"no header":     "",
		"another key":   "Bearer " + pushToken(t, other, good),
		"wrong account": "Bearer " + pushToken(t, key, jwt.MapClaims{"iss": "https://accounts.google.com", "aud": good["aud"], "email": "x@example.com", "email_verified": true, "exp": good["exp"]}),
		"wrong aud":     "Bearer " + pushToken(t, key, jwt.MapClaims{"iss": "https://accounts.google.com", "aud": "elsewhere", "email": good["email"], "email_verified": true, "exp": good["exp"]}),
	}
	for name, h := range bad {
		if err := p.Authenticate(h); !errors.Is(err, payments.ErrInvalidReceipt) {
			t.Errorf("%s: %v", name, err)
		}
	}

	n, pending, err := p.Parse(delivery(t, "m1", map[string]any{"packageName": pkg,
		"voidedPurchaseNotification": map[string]any{"purchaseToken": "tok-1", "orderId": "GPA.1234", "productType": 2, "refundType": 1}}))
	if err != nil || n.Kind != payments.NoteRefund || n.TransactionID != "GPA.1234" || n.OriginalID != "tok-1" || n.EventID != "m1" || pending != nil {
		t.Errorf("voided: %+v %v %v", n, pending, err)
	}
	n, pending, err = p.Parse(delivery(t, "m2", map[string]any{"packageName": pkg,
		"oneTimeProductNotification": map[string]any{"notificationType": 1, "purchaseToken": "tok-2", "sku": "gems_100"}}))
	if err != nil || n.Kind != payments.NotePurchase || pending == nil || pending.Token != "tok-2" || pending.ProductID != "gems_100" {
		t.Errorf("purchased: %+v %v %v", n, pending, err)
	}
	n, _, err = p.Parse(delivery(t, "m3", map[string]any{"packageName": pkg,
		"subscriptionNotification": map[string]any{"notificationType": 12, "purchaseToken": "sub-1", "subscriptionId": "vip"}}))
	if err != nil || n.Kind != payments.NoteRevoke || n.OriginalID != "sub-1" {
		t.Errorf("revoked: %+v %v", n, err)
	}
	if _, _, err := p.Parse(delivery(t, "m4", map[string]any{"packageName": "com.example.other",
		"voidedPurchaseNotification": map[string]any{"purchaseToken": "x"}})); !errors.Is(err, payments.ErrInvalidReceipt) {
		t.Errorf("another package: %v", err)
	}
	n, _, err = p.Parse(delivery(t, "m5", map[string]any{"version": "1.0", "testNotification": map[string]any{"version": "1.0"}}))
	if err != nil || n.Kind != payments.NoteIgnore {
		t.Errorf("test: %+v %v", n, err)
	}
}
