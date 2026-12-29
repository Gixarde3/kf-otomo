// Package play verifies Google Play purchases with the Play Developer API and reads Real-time
// Developer Notifications delivered by a Pub/Sub push subscription.
//
// A purchase is verified by asking Google: purchases.products.get for a one-time product, and
// purchases.subscriptionsv2.get for a subscription, authenticated with an OAuth access token the
// service account's key signs for. A one-time purchase must be acknowledged within three days or
// Google refunds it, so Acknowledge (and Consume, for a consumable) exist here and the purchase
// service calls them once the grant has committed.
//
// A push delivery is authenticated by the OIDC token Pub/Sub puts in its Authorization header:
// signed by Google, for the audience the operator configured, on behalf of the service account the
// subscription pushes as. Every network call is behind an interface (TokenSource, the HTTP client,
// the push key function), so a test runs against a fake server with keys it generated.
package play

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/economy/internal/payments"
)

// DefaultAPI is the Play Developer API's base URL.
const DefaultAPI = "https://androidpublisher.googleapis.com"

// scope is the OAuth scope of the Play Developer API.
const scope = "https://www.googleapis.com/auth/androidpublisher"

// maxResponse bounds what this service reads from Google.
const maxResponse = 1 << 20

// TokenSource answers an OAuth access token for the Play Developer API.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// ServiceAccount is a TokenSource that signs a JWT assertion with a service account key and
// exchanges it at the key's token endpoint, caching the token until shortly before it expires.
type ServiceAccount struct {
	email    string
	key      *rsa.PrivateKey
	keyID    string
	tokenURI string
	http     *http.Client
	now      func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// serviceAccountFile is the JSON key file Google issues for a service account.
type serviceAccountFile struct {
	Type         string `json:"type"`
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	PrivateKeyID string `json:"private_key_id"`
	TokenURI     string `json:"token_uri"`
}

// LoadServiceAccount reads a service account key file. tokenURI, when not empty, replaces the
// file's token endpoint (a test's fake server).
func LoadServiceAccount(path string, client *http.Client) (*ServiceAccount, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the Play service account key %q: %w", path, err)
	}
	return ParseServiceAccount(raw, client)
}

// ParseServiceAccount parses a service account key file's bytes.
func ParseServiceAccount(raw []byte, client *http.Client) (*ServiceAccount, error) {
	var f serviceAccountFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("the Play service account key is not JSON: %w", err)
	}
	if f.ClientEmail == "" || f.PrivateKey == "" || f.TokenURI == "" {
		return nil, errors.New("the Play service account key has no client_email, private_key or token_uri")
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(f.PrivateKey))
	if err != nil {
		return nil, fmt.Errorf("the Play service account private key: %w", err)
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &ServiceAccount{email: f.ClientEmail, key: key, keyID: f.PrivateKeyID, tokenURI: f.TokenURI, http: client, now: time.Now}, nil
}

// Token answers a cached token, or a fresh one.
func (s *ServiceAccount) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.token != "" && now.Before(s.expires) {
		return s.token, nil
	}
	claims := jwt.MapClaims{"iss": s.email, "scope": scope, "aud": s.tokenURI, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	if s.keyID != "" {
		tok.Header["kid"] = s.keyID
	}
	assertion, err := tok.SignedString(s.key)
	if err != nil {
		return "", fmt.Errorf("sign the token assertion: %w", err)
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: the token endpoint: %v", payments.ErrStoreUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: the token endpoint answered %d", payments.ErrStoreUnavailable, resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return "", fmt.Errorf("%w: the token endpoint answered no access_token", payments.ErrStoreUnavailable)
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 3600
	}
	s.token = out.AccessToken
	s.expires = now.Add(time.Duration(out.ExpiresIn)*time.Second - time.Minute)
	return s.token, nil
}

// Config is the Play client's configuration.
type Config struct {
	PackageName string
	// BaseURL is DefaultAPI unless a test points it at a fake server.
	BaseURL string
	Tokens  TokenSource
	HTTP    *http.Client
	// AllowTest admits licence testers' purchases (purchaseType 0, or a subscription's
	// testPurchase). A production deployment leaves it off.
	AllowTest bool
}

// Client calls the Play Developer API.
type Client struct {
	cfg Config
}

// New builds a client.
func New(cfg Config) (*Client, error) {
	if cfg.PackageName == "" || cfg.Tokens == nil {
		return nil, errors.New("play: a package name and a token source are required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultAPI
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{cfg: cfg}, nil
}

// productPurchase is purchases.products.get's answer.
type productPurchase struct {
	PurchaseState               *int   `json:"purchaseState"`
	ConsumptionState            int    `json:"consumptionState"`
	AcknowledgementState        int    `json:"acknowledgementState"`
	OrderID                     string `json:"orderId"`
	PurchaseTimeMillis          string `json:"purchaseTimeMillis"`
	ObfuscatedExternalAccountID string `json:"obfuscatedExternalAccountId"`
	Quantity                    int64  `json:"quantity"`
	PurchaseType                *int   `json:"purchaseType"`
}

// subscriptionPurchase is purchases.subscriptionsv2.get's answer.
type subscriptionPurchase struct {
	SubscriptionState          string    `json:"subscriptionState"`
	LatestOrderID              string    `json:"latestOrderId"`
	StartTime                  string    `json:"startTime"`
	AcknowledgementState       string    `json:"acknowledgementState"`
	TestPurchase               *struct{} `json:"testPurchase"`
	ExternalAccountIdentifiers *struct {
		ObfuscatedExternalAccountID string `json:"obfuscatedExternalAccountId"`
	} `json:"externalAccountIdentifiers"`
	LineItems []struct {
		ProductID string `json:"productId"`
	} `json:"lineItems"`
}

// Verify asks Google for a purchase and returns it as a transaction.
func (c *Client) Verify(ctx context.Context, productID, token string, subscription bool) (payments.Transaction, error) {
	if productID == "" || token == "" {
		return payments.Transaction{}, fmt.Errorf("%w: a product id and a purchase token are required", payments.ErrInvalidReceipt)
	}
	if subscription {
		return c.verifySubscription(ctx, productID, token)
	}
	var p productPurchase
	path := "/androidpublisher/v3/applications/" + url.PathEscape(c.cfg.PackageName) +
		"/purchases/products/" + url.PathEscape(productID) + "/tokens/" + url.PathEscape(token)
	if err := c.call(ctx, http.MethodGet, path, &p); err != nil {
		return payments.Transaction{}, err
	}
	t := payments.Transaction{
		Store:            payments.StoreGoogle,
		TransactionID:    p.OrderID,
		OriginalID:       token,
		StoreProductID:   productID,
		Quantity:         max(p.Quantity, 1),
		Environment:      payments.EnvProduction,
		AccountToken:     strings.ToLower(p.ObfuscatedExternalAccountID),
		State:            payments.StatePurchased,
		NeedsAcknowledge: p.AcknowledgementState == 0,
		PurchaseToken:    token,
	}
	if t.TransactionID == "" {
		t.TransactionID = token
	}
	if ms, err := strconv.ParseInt(p.PurchaseTimeMillis, 10, 64); err == nil {
		t.PurchasedAt = time.UnixMilli(ms).UTC()
	}
	if p.PurchaseType != nil && *p.PurchaseType == 0 {
		if !c.cfg.AllowTest {
			return payments.Transaction{}, fmt.Errorf("%w: a licence tester's purchase, and this deployment admits real purchases only", payments.ErrInvalidReceipt)
		}
		t.Environment = payments.EnvTest
	}
	switch {
	case p.PurchaseState == nil || *p.PurchaseState == 0:
	case *p.PurchaseState == 2:
		t.State = payments.StatePending
	default:
		t.State = payments.StateCancelled
	}
	return t, nil
}

func (c *Client) verifySubscription(ctx context.Context, productID, token string) (payments.Transaction, error) {
	var s subscriptionPurchase
	path := "/androidpublisher/v3/applications/" + url.PathEscape(c.cfg.PackageName) + "/purchases/subscriptionsv2/tokens/" + url.PathEscape(token)
	if err := c.call(ctx, http.MethodGet, path, &s); err != nil {
		return payments.Transaction{}, err
	}
	found := false
	for _, li := range s.LineItems {
		if li.ProductID == productID {
			found = true
		}
	}
	if !found {
		return payments.Transaction{}, fmt.Errorf("%w: the subscription is not for product %q", payments.ErrInvalidReceipt, productID)
	}
	t := payments.Transaction{
		Store:            payments.StoreGoogle,
		TransactionID:    s.LatestOrderID,
		OriginalID:       token,
		StoreProductID:   productID,
		Quantity:         1,
		Environment:      payments.EnvProduction,
		State:            payments.StatePurchased,
		Subscription:     true,
		NeedsAcknowledge: s.AcknowledgementState == "ACKNOWLEDGEMENT_STATE_PENDING",
		PurchaseToken:    token,
	}
	if t.TransactionID == "" {
		t.TransactionID = token
	}
	if s.ExternalAccountIdentifiers != nil {
		t.AccountToken = strings.ToLower(s.ExternalAccountIdentifiers.ObfuscatedExternalAccountID)
	}
	if at, err := time.Parse(time.RFC3339Nano, s.StartTime); err == nil {
		t.PurchasedAt = at.UTC()
	}
	if s.TestPurchase != nil {
		if !c.cfg.AllowTest {
			return payments.Transaction{}, fmt.Errorf("%w: a licence tester's subscription, and this deployment admits real purchases only", payments.ErrInvalidReceipt)
		}
		t.Environment = payments.EnvTest
	}
	switch s.SubscriptionState {
	case "SUBSCRIPTION_STATE_ACTIVE", "SUBSCRIPTION_STATE_IN_GRACE_PERIOD":
	case "SUBSCRIPTION_STATE_PENDING":
		t.State = payments.StatePending
	default:
		t.State = payments.StateCancelled
	}
	return t, nil
}

// Acknowledge acknowledges a purchase, so Google does not refund it. Consume, for a consumable,
// both acknowledges it and lets the player buy it again.
func (c *Client) Acknowledge(ctx context.Context, productID, token string, subscription, consume bool) error {
	base := "/androidpublisher/v3/applications/" + url.PathEscape(c.cfg.PackageName) + "/purchases/"
	var path string
	switch {
	case subscription:
		path = base + "subscriptions/" + url.PathEscape(productID) + "/tokens/" + url.PathEscape(token) + ":acknowledge"
	case consume:
		path = base + "products/" + url.PathEscape(productID) + "/tokens/" + url.PathEscape(token) + ":consume"
	default:
		path = base + "products/" + url.PathEscape(productID) + "/tokens/" + url.PathEscape(token) + ":acknowledge"
	}
	return c.call(ctx, http.MethodPost, path, nil)
}

// call makes one authenticated request and decodes a JSON answer into out (nil discards it).
func (c *Client) call(ctx context.Context, method, path string, out any) error {
	tok, err := c.cfg.Tokens.Token(ctx)
	if err != nil {
		return err
	}
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("{}")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.cfg.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", payments.ErrStoreUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent:
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return fmt.Errorf("%w: Google answered %d", payments.ErrNotFound, resp.StatusCode)
	case resp.StatusCode == http.StatusBadRequest:
		// An invalid token or a product of another app.
		return fmt.Errorf("%w: Google answered 400", payments.ErrInvalidReceipt)
	default:
		return fmt.Errorf("%w: Google answered %d", payments.ErrStoreUnavailable, resp.StatusCode)
	}
	if out == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%w: Google's answer is not JSON: %v", payments.ErrStoreUnavailable, err)
	}
	return nil
}

// PushConfig authenticates Pub/Sub push deliveries.
type PushConfig struct {
	// Audience is the audience the push subscription's OIDC token is minted for.
	Audience string
	// ServiceAccount is the email the subscription pushes as.
	ServiceAccount string
	// Keys resolves Google's signing keys (keyfunc over Google's JWKS in a deployment, a test's
	// own key in a test).
	Keys jwt.Keyfunc
	// PackageName is the app; a notification for another is refused.
	PackageName string
}

// PushVerifier authenticates and parses Real-time Developer Notifications.
type PushVerifier struct {
	cfg PushConfig
}

// NewPush builds a push verifier.
func NewPush(cfg PushConfig) (*PushVerifier, error) {
	if cfg.Audience == "" || cfg.ServiceAccount == "" || cfg.Keys == nil || cfg.PackageName == "" {
		return nil, errors.New("play: push needs an audience, a service account, a key source and a package name")
	}
	return &PushVerifier{cfg: cfg}, nil
}

// Authenticate checks the delivery's OIDC token.
func (p *PushVerifier) Authenticate(authorization string) error {
	raw, ok := strings.CutPrefix(authorization, "Bearer ")
	if !ok || raw == "" {
		return fmt.Errorf("%w: no bearer token on the push delivery", payments.ErrInvalidReceipt)
	}
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(raw, claims, p.cfg.Keys,
		jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithAudience(p.cfg.Audience),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(time.Minute))
	if err != nil {
		return fmt.Errorf("%w: the push token: %v", payments.ErrInvalidReceipt, err)
	}
	iss, _ := claims["iss"].(string)
	if iss != "https://accounts.google.com" && iss != "accounts.google.com" {
		return fmt.Errorf("%w: the push token's issuer is %q", payments.ErrInvalidReceipt, iss)
	}
	email, _ := claims["email"].(string)
	verified, _ := claims["email_verified"].(bool)
	if email != p.cfg.ServiceAccount || !verified {
		return fmt.Errorf("%w: the push token is not for the configured service account", payments.ErrInvalidReceipt)
	}
	return nil
}

// pushBody is a Pub/Sub push delivery.
type pushBody struct {
	Message struct {
		Data      string `json:"data"`
		MessageID string `json:"messageId"`
	} `json:"message"`
	Subscription string `json:"subscription"`
}

// developerNotification is the RTDN payload.
type developerNotification struct {
	PackageName                string `json:"packageName"`
	OneTimeProductNotification *struct {
		NotificationType int    `json:"notificationType"`
		PurchaseToken    string `json:"purchaseToken"`
		SKU              string `json:"sku"`
	} `json:"oneTimeProductNotification"`
	SubscriptionNotification *struct {
		NotificationType int    `json:"notificationType"`
		PurchaseToken    string `json:"purchaseToken"`
		SubscriptionID   string `json:"subscriptionId"`
	} `json:"subscriptionNotification"`
	VoidedPurchaseNotification *struct {
		PurchaseToken string `json:"purchaseToken"`
		OrderID       string `json:"orderId"`
		ProductType   int    `json:"productType"`
		RefundType    int    `json:"refundType"`
	} `json:"voidedPurchaseNotification"`
	TestNotification *struct{} `json:"testNotification"`
}

// Pending is a purchase a notification names that the caller must verify with Verify before
// acting: RTDN carries a token, not a signed purchase.
type Pending struct {
	ProductID    string
	Token        string
	Subscription bool
}

// Parse maps an authenticated delivery to a notification. A purchase notification also answers
// what to verify, since the delivery carries only the token.
func (p *PushVerifier) Parse(body []byte) (payments.Notification, *Pending, error) {
	var b pushBody
	if err := json.Unmarshal(body, &b); err != nil || b.Message.MessageID == "" {
		return payments.Notification{}, nil, fmt.Errorf("%w: not a Pub/Sub push delivery", payments.ErrInvalidReceipt)
	}
	data, err := base64.StdEncoding.DecodeString(b.Message.Data)
	if err != nil {
		return payments.Notification{}, nil, fmt.Errorf("%w: the message data is not base64", payments.ErrInvalidReceipt)
	}
	var dn developerNotification
	if err := json.Unmarshal(data, &dn); err != nil {
		return payments.Notification{}, nil, fmt.Errorf("%w: the message data is not a developer notification", payments.ErrInvalidReceipt)
	}
	n := payments.Notification{Source: payments.StoreGoogle, EventID: b.Message.MessageID, Kind: payments.NoteIgnore, Detail: map[string]any{}}
	if dn.TestNotification != nil {
		n.Type = "test"
		return n, nil, nil
	}
	if dn.PackageName != p.cfg.PackageName {
		return payments.Notification{}, nil, fmt.Errorf("%w: the notification is for package %q", payments.ErrInvalidReceipt, dn.PackageName)
	}
	switch {
	case dn.VoidedPurchaseNotification != nil:
		v := dn.VoidedPurchaseNotification
		n.Type = "voided"
		n.Kind = payments.NoteRefund
		// refundType 2 is a partial refund (quantity-based); 1 is a full refund.
		if v.RefundType == 2 {
			n.Kind = payments.NotePartialRefund
		}
		n.TransactionID = v.OrderID
		n.OriginalID = v.PurchaseToken
		n.Detail["refund_type"] = v.RefundType
		n.Detail["product_type"] = v.ProductType
		return n, nil, nil
	case dn.OneTimeProductNotification != nil:
		o := dn.OneTimeProductNotification
		n.Type = "one_time:" + strconv.Itoa(o.NotificationType)
		n.OriginalID = o.PurchaseToken
		if o.NotificationType == 1 { // ONE_TIME_PRODUCT_PURCHASED
			n.Kind = payments.NotePurchase
			return n, &Pending{ProductID: o.SKU, Token: o.PurchaseToken}, nil
		}
		return n, nil, nil
	case dn.SubscriptionNotification != nil:
		s := dn.SubscriptionNotification
		n.Type = "subscription:" + strconv.Itoa(s.NotificationType)
		n.OriginalID = s.PurchaseToken
		switch s.NotificationType {
		case 2, 4: // SUBSCRIPTION_RENEWED, SUBSCRIPTION_PURCHASED
			n.Kind = payments.NotePurchase
			return n, &Pending{ProductID: s.SubscriptionID, Token: s.PurchaseToken, Subscription: true}, nil
		case 12: // SUBSCRIPTION_REVOKED
			n.Kind = payments.NoteRevoke
		}
		return n, nil, nil
	}
	return n, nil, nil
}
