package appstore_test

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/payments"
	"github.com/otomo-live/otomo/services/economy/internal/payments/appstore"
	"github.com/otomo-live/otomo/services/economy/internal/payments/appstore/appstoretest"
)

const bundle = "com.example.game"

func verifier(t *testing.T, roots []*x509.Certificate, sandbox bool) *appstore.Verifier {
	t.Helper()
	v, err := appstore.New(appstore.Config{BundleID: bundle, Roots: roots, AllowSandbox: sandbox})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVerifyTransaction(t *testing.T) {
	chain := appstoretest.NewChain(t, appstoretest.Options{})
	v := verifier(t, []*x509.Certificate{chain.Root}, false)
	p := appstoretest.Transaction(bundle, "2000000001", "gems_100")
	p["appAccountToken"] = "0190A1B2-C3D4-7E5F-8A9B-0C1D2E3F4A5B"
	got, err := v.VerifyTransaction(chain.Sign(t, p))
	if err != nil {
		t.Fatal(err)
	}
	if got.Store != payments.StoreApple || got.TransactionID != "2000000001" || got.StoreProductID != "gems_100" ||
		got.Quantity != 1 || got.Environment != payments.EnvProduction || got.State != payments.StatePurchased {
		t.Errorf("got %+v", got)
	}
	if got.PriceMicros != 1990000 || got.PriceCurrency != "EUR" {
		t.Errorf("price %d %s", got.PriceMicros, got.PriceCurrency)
	}
	if got.AccountToken != "0190a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b" {
		t.Errorf("account token %q is not lowered", got.AccountToken)
	}
}

func TestVerifyTransactionRefusals(t *testing.T) {
	chain := appstoretest.NewChain(t, appstoretest.Options{})
	other := appstoretest.NewChain(t, appstoretest.Options{})
	noMarker := appstoretest.NewChain(t, appstoretest.Options{NoLeafMarker: true})
	good := appstoretest.Transaction(bundle, "1", "gems_100")
	with := func(k string, v any) map[string]any {
		out := map[string]any{}
		for key, val := range good {
			out[key] = val
		}
		out[k] = v
		return out
	}
	trusted := []*x509.Certificate{chain.Root}
	cases := []struct {
		name   string
		roots  []*x509.Certificate
		signed string
	}{
		{"tampered payload", trusted, appstoretest.Tamper(chain.Sign(t, good))},
		{"untrusted root", trusted, other.Sign(t, good)},
		{"no leaf marker", []*x509.Certificate{noMarker.Root}, noMarker.Sign(t, good)},
		{"another app", trusted, chain.Sign(t, with("bundleId", "com.example.other"))},
		{"sandbox in production", trusted, chain.Sign(t, with("environment", "Sandbox"))},
		{"no signedDate", trusted, chain.Sign(t, with("signedDate", 0))},
		{"signed in the future", trusted, chain.Sign(t, with("signedDate", time.Now().Add(time.Hour).UnixMilli()))},
		{"not a JWS", trusted, "abc.def"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := verifier(t, c.roots, false).VerifyTransaction(c.signed)
			if !errors.Is(err, payments.ErrInvalidReceipt) {
				t.Fatalf("got %v, want an invalid receipt", err)
			}
		})
	}
}

// A transaction signed while the leaf was valid still verifies after the leaf expired, because
// the chain is checked at signedDate; one signed after the expiry does not.
func TestChainIsCheckedAtSignedDate(t *testing.T) {
	chain := appstoretest.NewChain(t, appstoretest.Options{NotAfter: time.Now().Add(-time.Hour)})
	v := verifier(t, []*x509.Certificate{chain.Root}, false)
	early := appstoretest.Transaction(bundle, "1", "gems_100")
	early["signedDate"] = time.Now().Add(-2 * time.Hour).UnixMilli()
	if _, err := v.VerifyTransaction(chain.Sign(t, early)); err != nil {
		t.Errorf("signed while valid: %v", err)
	}
	late := appstoretest.Transaction(bundle, "2", "gems_100")
	if _, err := v.VerifyTransaction(chain.Sign(t, late)); !errors.Is(err, payments.ErrInvalidReceipt) {
		t.Errorf("signed after expiry: %v", err)
	}
}

func TestSandboxWhenAllowed(t *testing.T) {
	chain := appstoretest.NewChain(t, appstoretest.Options{})
	p := appstoretest.Transaction(bundle, "1", "gems_100")
	p["environment"] = "Sandbox"
	p["revocationDate"] = time.Now().UnixMilli()
	got, err := verifier(t, []*x509.Certificate{chain.Root}, true).VerifyTransaction(chain.Sign(t, p))
	if err != nil {
		t.Fatal(err)
	}
	if got.Environment != payments.EnvSandbox || got.State != payments.StateRevoked {
		t.Errorf("got %+v", got)
	}
}

func TestParseNotification(t *testing.T) {
	chain := appstoretest.NewChain(t, appstoretest.Options{})
	v := verifier(t, []*x509.Certificate{chain.Root}, false)
	txn := chain.Sign(t, appstoretest.Transaction(bundle, "77", "gems_100"))
	for typ, kind := range map[string]string{
		"REFUND": payments.NoteRefund, "REVOKE": payments.NoteRevoke, "REFUND_REVERSED": payments.NoteRefundReversed,
		"ONE_TIME_CHARGE": payments.NotePurchase, "DID_CHANGE_RENEWAL_PREF": payments.NoteIgnore,
	} {
		body, _ := json.Marshal(map[string]string{"signedPayload": chain.Sign(t, appstoretest.Notification(bundle, typ, "uuid-"+typ, txn))})
		n, err := v.ParseNotification(body)
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if n.Kind != kind || n.EventID != "uuid-"+typ || n.TransactionID != "77" || n.Transaction == nil {
			t.Errorf("%s: got %+v", typ, n)
		}
	}
	// A notification signed by anyone else is refused, whatever it says.
	other := appstoretest.NewChain(t, appstoretest.Options{})
	body, _ := json.Marshal(map[string]string{"signedPayload": other.Sign(t, appstoretest.Notification(bundle, "REFUND", "u", txn))})
	if _, err := v.ParseNotification(body); !errors.Is(err, payments.ErrInvalidReceipt) {
		t.Errorf("forged notification: %v", err)
	}
	// A test notification has no transaction and is ignored.
	test := map[string]any{"notificationType": "TEST", "notificationUUID": "t1", "signedDate": time.Now().UnixMilli()}
	body, _ = json.Marshal(map[string]string{"signedPayload": chain.Sign(t, test)})
	n, err := v.ParseNotification(body)
	if err != nil || n.Kind != payments.NoteIgnore {
		t.Errorf("test notification: %+v %v", n, err)
	}
}
