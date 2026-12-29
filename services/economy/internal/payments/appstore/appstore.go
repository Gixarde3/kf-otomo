// Package appstore verifies the App Store's signed data offline: a StoreKit 2 signed transaction
// (App Store Server API v2's JWSTransaction) and an App Store Server Notification v2.
//
// Both are JWS in compact form, signed ES256 by a leaf certificate whose chain is in the header's
// x5c. Verification is entirely local: the chain must end in one of the root certificates the
// operator configured (Apple's root CA, downloaded from Apple and mounted as a file; a test
// passes a root it generated), each certificate must carry the marker extension Apple puts on
// that position of the chain, the chain must be valid at the payload's signedDate, and the
// signature must verify with the leaf's key. Nothing is fetched, so there is nothing to fake but
// the certificates.
package appstore

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/payments"
)

// The marker extensions of the App Store's signing chain: the leaf (the App Store receipt signing
// certificate) and the intermediate (Apple's worldwide developer relations authority).
var (
	oidLeafMarker         = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 11, 1}
	oidIntermediateMarker = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 2, 1}
)

// maxJWS bounds a signed value. A transaction is a few kilobytes; a notification carries two
// signed values inside a third.
const maxJWS = 64 << 10

// clockSkew is how far in the future a signedDate may be.
const clockSkew = 5 * time.Minute

// Config is what the verifier checks against.
type Config struct {
	// BundleID is the app's bundle id; a transaction for another app is refused.
	BundleID string
	// Roots are the trusted root certificates.
	Roots []*x509.Certificate
	// AllowSandbox admits Sandbox (and Xcode and local testing) transactions as well as
	// Production ones. A production deployment leaves it off.
	AllowSandbox bool
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Verifier verifies signed transactions and notifications.
type Verifier struct {
	cfg   Config
	roots *x509.CertPool
}

// New builds a verifier. A config without a bundle id or a root is refused: a verifier that
// trusts nothing, or anything, is a mistake.
func New(cfg Config) (*Verifier, error) {
	if cfg.BundleID == "" {
		return nil, errors.New("appstore: a bundle id is required")
	}
	if len(cfg.Roots) == 0 {
		return nil, errors.New("appstore: at least one root certificate is required")
	}
	pool := x509.NewCertPool()
	for _, r := range cfg.Roots {
		pool.AddCert(r)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Verifier{cfg: cfg, roots: pool}, nil
}

// LoadRoots reads PEM or DER certificates from a file. A PEM file may hold several.
func LoadRoots(path string) ([]*x509.Certificate, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the App Store root certificates %q: %w", path, err)
	}
	var out []*x509.Certificate
	rest := raw
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse a certificate in %q: %w", path, err)
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		c, err := x509.ParseCertificate(bytes.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%q holds no PEM certificate and is not one DER certificate: %w", path, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// transactionPayload is the JWSTransactionDecodedPayload fields this service reads.
type transactionPayload struct {
	TransactionID         string `json:"transactionId"`
	OriginalTransactionID string `json:"originalTransactionId"`
	BundleID              string `json:"bundleId"`
	ProductID             string `json:"productId"`
	PurchaseDate          int64  `json:"purchaseDate"`
	Quantity              int64  `json:"quantity"`
	Type                  string `json:"type"`
	AppAccountToken       string `json:"appAccountToken"`
	Environment           string `json:"environment"`
	RevocationDate        int64  `json:"revocationDate"`
	RevocationReason      *int   `json:"revocationReason"`
	Price                 int64  `json:"price"`
	Currency              string `json:"currency"`
	SignedDate            int64  `json:"signedDate"`
	ExpiresDate           int64  `json:"expiresDate"`
}

// notificationPayload is the responseBodyV2DecodedPayload fields this service reads.
type notificationPayload struct {
	NotificationType string `json:"notificationType"`
	Subtype          string `json:"subtype"`
	NotificationUUID string `json:"notificationUUID"`
	Version          string `json:"version"`
	SignedDate       int64  `json:"signedDate"`
	Data             *struct {
		BundleID              string `json:"bundleId"`
		Environment           string `json:"environment"`
		SignedTransactionInfo string `json:"signedTransactionInfo"`
	} `json:"data"`
}

// VerifyTransaction verifies a signed transaction and returns what it says.
func (v *Verifier) VerifyTransaction(signed string) (payments.Transaction, error) {
	raw, err := v.verify(signed)
	if err != nil {
		return payments.Transaction{}, err
	}
	var p transactionPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return payments.Transaction{}, fmt.Errorf("%w: the transaction payload is not JSON: %v", payments.ErrInvalidReceipt, err)
	}
	return v.transaction(p)
}

func (v *Verifier) transaction(p transactionPayload) (payments.Transaction, error) {
	if p.TransactionID == "" || p.ProductID == "" {
		return payments.Transaction{}, fmt.Errorf("%w: the transaction has no transactionId or productId", payments.ErrInvalidReceipt)
	}
	if p.BundleID != v.cfg.BundleID {
		return payments.Transaction{}, fmt.Errorf("%w: the transaction is for bundle %q, not this app", payments.ErrInvalidReceipt, p.BundleID)
	}
	env, err := v.environment(p.Environment)
	if err != nil {
		return payments.Transaction{}, err
	}
	qty := p.Quantity
	if qty <= 0 {
		qty = 1
	}
	t := payments.Transaction{
		Store:          payments.StoreApple,
		TransactionID:  p.TransactionID,
		OriginalID:     p.OriginalTransactionID,
		StoreProductID: p.ProductID,
		Quantity:       qty,
		PurchasedAt:    time.UnixMilli(p.PurchaseDate).UTC(),
		Environment:    env,
		AccountToken:   strings.ToLower(p.AppAccountToken),
		PriceCurrency:  p.Currency,
		State:          payments.StatePurchased,
		Subscription:   p.Type == "Auto-Renewable Subscription",
	}
	// The App Store reports price in milliunits of the currency.
	if p.Price > 0 {
		t.PriceMicros = p.Price * 1000
	}
	if p.RevocationDate != 0 {
		t.State = payments.StateRevoked
	}
	return t, nil
}

func (v *Verifier) environment(e string) (string, error) {
	switch e {
	case "Production":
		return payments.EnvProduction, nil
	case "Sandbox", "Xcode", "LocalTesting":
		if !v.cfg.AllowSandbox {
			return "", fmt.Errorf("%w: a %s transaction, and this deployment admits production only", payments.ErrInvalidReceipt, e)
		}
		if e == "Sandbox" {
			return payments.EnvSandbox, nil
		}
		return payments.EnvTest, nil
	default:
		return "", fmt.Errorf("%w: unknown environment %q", payments.ErrInvalidReceipt, e)
	}
}

// ParseNotification verifies an App Store Server Notification v2 body ({"signedPayload": ...})
// and the signed transaction inside it, and maps it to a notification.
func (v *Verifier) ParseNotification(body []byte) (payments.Notification, error) {
	var outer struct {
		SignedPayload string `json:"signedPayload"`
	}
	if err := json.Unmarshal(body, &outer); err != nil || outer.SignedPayload == "" {
		return payments.Notification{}, fmt.Errorf("%w: the body is not {\"signedPayload\": ...}", payments.ErrInvalidReceipt)
	}
	raw, err := v.verify(outer.SignedPayload)
	if err != nil {
		return payments.Notification{}, err
	}
	var p notificationPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return payments.Notification{}, fmt.Errorf("%w: the notification payload is not JSON: %v", payments.ErrInvalidReceipt, err)
	}
	if p.NotificationUUID == "" {
		return payments.Notification{}, fmt.Errorf("%w: the notification has no notificationUUID", payments.ErrInvalidReceipt)
	}
	n := payments.Notification{
		Source:  payments.StoreApple,
		EventID: p.NotificationUUID,
		Type:    strings.Trim(p.NotificationType+"/"+p.Subtype, "/"),
		Kind:    kindOf(p.NotificationType),
		Detail:  map[string]any{"notification_type": p.NotificationType, "subtype": p.Subtype},
	}
	if p.Data == nil || p.Data.SignedTransactionInfo == "" {
		// A summary, a test, or a notification about the app rather than a transaction.
		n.Kind = payments.NoteIgnore
		return n, nil
	}
	if p.Data.BundleID != "" && p.Data.BundleID != v.cfg.BundleID {
		return payments.Notification{}, fmt.Errorf("%w: the notification is for bundle %q, not this app", payments.ErrInvalidReceipt, p.Data.BundleID)
	}
	t, err := v.VerifyTransaction(p.Data.SignedTransactionInfo)
	if err != nil {
		return payments.Notification{}, err
	}
	n.Transaction = &t
	n.TransactionID = t.TransactionID
	n.OriginalID = t.OriginalID
	return n, nil
}

// kindOf maps a notificationType to what this service does about it.
func kindOf(t string) string {
	switch t {
	case "REFUND":
		return payments.NoteRefund
	case "REVOKE":
		return payments.NoteRevoke
	case "REFUND_REVERSED":
		return payments.NoteRefundReversed
	case "ONE_TIME_CHARGE", "SUBSCRIBED", "DID_RENEW":
		return payments.NotePurchase
	default:
		return payments.NoteIgnore
	}
}

// verify checks a compact JWS and returns its payload.
func (v *Verifier) verify(signed string) ([]byte, error) {
	if len(signed) > maxJWS {
		return nil, fmt.Errorf("%w: the signed value is longer than %d bytes", payments.ErrInvalidReceipt, maxJWS)
	}
	parts := strings.Split(signed, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: not a compact JWS", payments.ErrInvalidReceipt)
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("%w: the JWS header is not base64url", payments.ErrInvalidReceipt)
	}
	var header struct {
		Alg string   `json:"alg"`
		X5C []string `json:"x5c"`
	}
	if err := json.Unmarshal(headerRaw, &header); err != nil {
		return nil, fmt.Errorf("%w: the JWS header is not JSON", payments.ErrInvalidReceipt)
	}
	if header.Alg != "ES256" {
		return nil, fmt.Errorf("%w: alg %q, the App Store signs ES256", payments.ErrInvalidReceipt, header.Alg)
	}
	if len(header.X5C) < 2 {
		return nil, fmt.Errorf("%w: the x5c chain has %d certificates", payments.ErrInvalidReceipt, len(header.X5C))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("%w: the JWS payload is not base64url", payments.ErrInvalidReceipt)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, fmt.Errorf("%w: the JWS signature is not a 64-byte ES256 signature", payments.ErrInvalidReceipt)
	}

	// The chain is checked at the time the App Store signed the value, so a transaction signed while
	// a certificate was valid stays verifiable after it expires.
	var dated struct {
		SignedDate int64 `json:"signedDate"`
	}
	if err := json.Unmarshal(payload, &dated); err != nil || dated.SignedDate <= 0 {
		return nil, fmt.Errorf("%w: the payload has no signedDate", payments.ErrInvalidReceipt)
	}
	signedAt := time.UnixMilli(dated.SignedDate)
	if signedAt.After(v.cfg.Now().Add(clockSkew)) {
		return nil, fmt.Errorf("%w: signedDate is in the future", payments.ErrInvalidReceipt)
	}

	certs := make([]*x509.Certificate, 0, len(header.X5C))
	for i, c := range header.X5C {
		der, err := base64.StdEncoding.DecodeString(c)
		if err != nil {
			return nil, fmt.Errorf("%w: x5c[%d] is not base64", payments.ErrInvalidReceipt, i)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("%w: x5c[%d] is not a certificate", payments.ErrInvalidReceipt, i)
		}
		certs = append(certs, cert)
	}
	leaf := certs[0]
	if !hasExtension(leaf, oidLeafMarker) {
		return nil, fmt.Errorf("%w: the leaf certificate is not an App Store signing certificate", payments.ErrInvalidReceipt)
	}
	if !hasExtension(certs[1], oidIntermediateMarker) {
		return nil, fmt.Errorf("%w: the intermediate certificate is not Apple's signing authority", payments.ErrInvalidReceipt)
	}
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:         v.roots,
		Intermediates: intermediates,
		CurrentTime:   signedAt,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	}); err != nil {
		return nil, fmt.Errorf("%w: the certificate chain does not verify against the configured roots: %v", payments.ErrInvalidReceipt, err)
	}
	pub, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("%w: the leaf key is not an ECDSA key", payments.ErrInvalidReceipt)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, digest[:], r, s) {
		return nil, fmt.Errorf("%w: the signature does not verify", payments.ErrInvalidReceipt)
	}
	return payload, nil
}

func hasExtension(c *x509.Certificate, oid asn1.ObjectIdentifier) bool {
	for _, e := range c.Extensions {
		if e.Id.Equal(oid) {
			return true
		}
	}
	return false
}
