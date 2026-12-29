package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Payments is the configuration of store purchase verification and web payments (design/47). Each
// store and driver is off until its variables are set, and a half-configured one is a start-up
// failure rather than a route that refuses everything.
type Payments struct {
	// Apple: the app's bundle id and the root certificates (PEM or DER file) the App Store's
	// signing chain must end in. Sandbox admits Sandbox and Xcode transactions too.
	AppleBundleID  string // ECONOMY_APPLE_BUNDLE_ID
	AppleRootCerts string // ECONOMY_APPLE_ROOT_CERTS
	AppleSandbox   bool   // ECONOMY_APPLE_ALLOW_SANDBOX, default false

	// Google Play: the package, the service account key file the Play Developer API is called
	// with, the API base (a fake server's in a test), whether licence testers' purchases are
	// admitted, and the Pub/Sub push subscription's audience and service account.
	GooglePackage        string // ECONOMY_GOOGLE_PACKAGE_NAME
	GoogleServiceAccount string // ECONOMY_GOOGLE_SERVICE_ACCOUNT_FILE
	GoogleAPIURL         string // ECONOMY_GOOGLE_API_URL, default the Play Developer API
	GoogleAllowTest      bool   // ECONOMY_GOOGLE_ALLOW_TEST, default false
	GooglePushAudience   string // ECONOMY_GOOGLE_PUSH_AUDIENCE
	GooglePushAccount    string // ECONOMY_GOOGLE_PUSH_SERVICE_ACCOUNT
	GooglePushJWKSURL    string // ECONOMY_GOOGLE_PUSH_JWKS_URL, default Google's

	// The card processor: key files (never the keys themselves in the environment), the API base,
	// and where the hosted page returns the player to.
	StripeSecretKeyFile     string // ECONOMY_STRIPE_SECRET_KEY_FILE
	StripeWebhookSecretFile string // ECONOMY_STRIPE_WEBHOOK_SECRET_FILE
	StripeAPIURL            string // ECONOMY_STRIPE_API_URL, default the processor's
	CheckoutSuccessURL      string // ECONOMY_CHECKOUT_SUCCESS_URL
	CheckoutCancelURL       string // ECONOMY_CHECKOUT_CANCEL_URL

	// MinorPurchaseCap is ECONOMY_MINOR_PURCHASE_CAP: the most value (economy.store_products'
	// `value`) of store and web purchases a capped player may make in ECONOMY_MINOR_SPEND_WINDOW.
	// 0, the default, caps none.
	MinorPurchaseCap int64

	// Retention of the applied-notification records and of web checkouts that never completed.
	NotificationRetention time.Duration // ECONOMY_RETENTION_PAYMENT_NOTIFICATIONS, default 720h
	CheckoutRetention     time.Duration // ECONOMY_RETENTION_OPEN_CHECKOUTS, default 720h
}

// AppleOn, GoogleOn, GooglePushOn and StripeOn report which surfaces are configured.
func (p Payments) AppleOn() bool      { return p.AppleBundleID != "" }
func (p Payments) GoogleOn() bool     { return p.GooglePackage != "" }
func (p Payments) GooglePushOn() bool { return p.GooglePushAudience != "" }
func (p Payments) StripeOn() bool     { return p.StripeSecretKeyFile != "" }

// loadPayments reads the payment variables and records every problem.
func loadPayments(problems *[]string) Payments {
	p := Payments{
		AppleBundleID:           stringVar("ECONOMY_APPLE_BUNDLE_ID", ""),
		AppleRootCerts:          stringVar("ECONOMY_APPLE_ROOT_CERTS", ""),
		AppleSandbox:            boolVar("ECONOMY_APPLE_ALLOW_SANDBOX", false, problems),
		GooglePackage:           stringVar("ECONOMY_GOOGLE_PACKAGE_NAME", ""),
		GoogleServiceAccount:    stringVar("ECONOMY_GOOGLE_SERVICE_ACCOUNT_FILE", ""),
		GoogleAPIURL:            stringVar("ECONOMY_GOOGLE_API_URL", ""),
		GoogleAllowTest:         boolVar("ECONOMY_GOOGLE_ALLOW_TEST", false, problems),
		GooglePushAudience:      stringVar("ECONOMY_GOOGLE_PUSH_AUDIENCE", ""),
		GooglePushAccount:       stringVar("ECONOMY_GOOGLE_PUSH_SERVICE_ACCOUNT", ""),
		GooglePushJWKSURL:       stringVar("ECONOMY_GOOGLE_PUSH_JWKS_URL", "https://www.googleapis.com/oauth2/v3/certs"),
		StripeSecretKeyFile:     stringVar("ECONOMY_STRIPE_SECRET_KEY_FILE", ""),
		StripeWebhookSecretFile: stringVar("ECONOMY_STRIPE_WEBHOOK_SECRET_FILE", ""),
		StripeAPIURL:            stringVar("ECONOMY_STRIPE_API_URL", ""),
		CheckoutSuccessURL:      stringVar("ECONOMY_CHECKOUT_SUCCESS_URL", ""),
		CheckoutCancelURL:       stringVar("ECONOMY_CHECKOUT_CANCEL_URL", ""),
		NotificationRetention:   retentionVar("ECONOMY_RETENTION_PAYMENT_NOTIFICATIONS", 720*time.Hour, problems),
		CheckoutRetention:       retentionVar("ECONOMY_RETENTION_OPEN_CHECKOUTS", 720*time.Hour, problems),
	}
	if raw := strings.TrimSpace(os.Getenv("ECONOMY_MINOR_PURCHASE_CAP")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			*problems = append(*problems, fmt.Sprintf("ECONOMY_MINOR_PURCHASE_CAP %q is not a non-negative integer", raw))
		} else {
			p.MinorPurchaseCap = n
		}
	}
	if (p.AppleBundleID == "") != (p.AppleRootCerts == "") {
		*problems = append(*problems, "ECONOMY_APPLE_BUNDLE_ID and ECONOMY_APPLE_ROOT_CERTS are required together: a signed transaction is checked against both")
	}
	if (p.GooglePackage == "") != (p.GoogleServiceAccount == "") {
		*problems = append(*problems, "ECONOMY_GOOGLE_PACKAGE_NAME and ECONOMY_GOOGLE_SERVICE_ACCOUNT_FILE are required together: a purchase is verified by asking Google as that service account")
	}
	if p.GooglePushAudience != "" || p.GooglePushAccount != "" {
		if p.GooglePushAudience == "" || p.GooglePushAccount == "" || p.GooglePackage == "" {
			*problems = append(*problems, "ECONOMY_GOOGLE_PUSH_AUDIENCE and ECONOMY_GOOGLE_PUSH_SERVICE_ACCOUNT are required together, and with ECONOMY_GOOGLE_PACKAGE_NAME: a push delivery is authenticated by both")
		}
	}
	if p.StripeSecretKeyFile != "" || p.StripeWebhookSecretFile != "" {
		if p.StripeSecretKeyFile == "" || p.StripeWebhookSecretFile == "" || p.CheckoutSuccessURL == "" || p.CheckoutCancelURL == "" {
			*problems = append(*problems, "ECONOMY_STRIPE_SECRET_KEY_FILE, ECONOMY_STRIPE_WEBHOOK_SECRET_FILE, ECONOMY_CHECKOUT_SUCCESS_URL and ECONOMY_CHECKOUT_CANCEL_URL are required together")
		}
	}
	for _, v := range []struct{ key, value string }{
		{"ECONOMY_GOOGLE_API_URL", p.GoogleAPIURL}, {"ECONOMY_GOOGLE_PUSH_JWKS_URL", p.GooglePushJWKSURL},
		{"ECONOMY_STRIPE_API_URL", p.StripeAPIURL}, {"ECONOMY_CHECKOUT_SUCCESS_URL", p.CheckoutSuccessURL},
		{"ECONOMY_CHECKOUT_CANCEL_URL", p.CheckoutCancelURL},
	} {
		if v.value == "" {
			continue
		}
		if u, err := url.Parse(v.value); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			*problems = append(*problems, fmt.Sprintf("%s %q is not an absolute http(s) URL", v.key, v.value))
		}
	}
	return p
}
