// Package appstoretest signs App Store values with a certificate chain it generates, for tests.
// Nothing in it is Apple's: the root is made up on the spot and trusted only by the verifier the
// test builds with it.
package appstoretest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"
)

// Chain is a generated root, intermediate and leaf with the App Store marker extensions.
type Chain struct {
	Root         *x509.Certificate
	Intermediate *x509.Certificate
	Leaf         *x509.Certificate
	LeafKey      *ecdsa.PrivateKey
}

// Options shape the chain, so a test can make a broken one.
type Options struct {
	// NoLeafMarker leaves the leaf's App Store marker extension out.
	NoLeafMarker bool
	// NotAfter is the leaf's expiry; zero is a year from now.
	NotAfter time.Time
}

var (
	oidLeafMarker         = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 11, 1}
	oidIntermediateMarker = asn1.ObjectIdentifier{1, 2, 840, 113635, 100, 6, 2, 1}
)

// NewChain generates a chain.
func NewChain(t testing.TB, opts Options) *Chain {
	t.Helper()
	now := time.Now()
	rootKey := key(t)
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Root CA"},
		NotBefore:             now.Add(-48 * time.Hour),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	root := create(t, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)

	interKey := key(t)
	interTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "Test Signing Authority"},
		NotBefore:             now.Add(-48 * time.Hour),
		NotAfter:              now.Add(5 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
		ExtraExtensions:       []pkix.Extension{{Id: oidIntermediateMarker, Value: []byte{0x05, 0x00}}},
	}
	inter := create(t, interTmpl, root, &interKey.PublicKey, rootKey)

	leafKey := key(t)
	notAfter := opts.NotAfter
	if notAfter.IsZero() {
		notAfter = now.Add(365 * 24 * time.Hour)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(3),
		Subject:      pkix.Name{CommonName: "Test Store Signing"},
		NotBefore:    now.Add(-24 * time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	if !opts.NoLeafMarker {
		leafTmpl.ExtraExtensions = []pkix.Extension{{Id: oidLeafMarker, Value: []byte{0x05, 0x00}}}
	}
	leaf := create(t, leafTmpl, inter, &leafKey.PublicKey, interKey)
	return &Chain{Root: root, Intermediate: inter, Leaf: leaf, LeafKey: leafKey}
}

func key(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func create(t testing.TB, tmpl, parent *x509.Certificate, pub *ecdsa.PublicKey, signer *ecdsa.PrivateKey) *x509.Certificate {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Sign returns payload as a compact ES256 JWS with the chain in x5c.
func (c *Chain) Sign(t testing.TB, payload any) string {
	t.Helper()
	header, err := json.Marshal(map[string]any{
		"alg": "ES256",
		"x5c": []string{
			base64.StdEncoding.EncodeToString(c.Leaf.Raw),
			base64.StdEncoding.EncodeToString(c.Intermediate.Raw),
			base64.StdEncoding.EncodeToString(c.Root.Raw),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(body)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, c.LeafKey, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// Transaction is a signed-transaction payload with sensible defaults; the caller overrides fields.
func Transaction(bundleID, transactionID, productID string) map[string]any {
	now := time.Now()
	return map[string]any{
		"transactionId":         transactionID,
		"originalTransactionId": transactionID,
		"bundleId":              bundleID,
		"productId":             productID,
		"purchaseDate":          now.Add(-time.Minute).UnixMilli(),
		"quantity":              1,
		"type":                  "Consumable",
		"environment":           "Production",
		"price":                 1990,
		"currency":              "EUR",
		"signedDate":            now.UnixMilli(),
	}
}

// Notification is a notification payload carrying signedTransaction.
func Notification(bundleID, notificationType, uuid, signedTransaction string) map[string]any {
	return map[string]any{
		"notificationType": notificationType,
		"notificationUUID": uuid,
		"version":          "2.0",
		"signedDate":       time.Now().UnixMilli(),
		"data": map[string]any{
			"bundleId":              bundleID,
			"environment":           "Production",
			"signedTransactionInfo": signedTransaction,
		},
	}
}

// Tamper flips one character of a JWS payload, keeping it base64url.
func Tamper(jws string) string {
	parts := strings.Split(jws, ".")
	b := []byte(parts[1])
	if b[5] == 'A' {
		b[5] = 'B'
	} else {
		b[5] = 'A'
	}
	parts[1] = string(b)
	return strings.Join(parts, ".")
}
