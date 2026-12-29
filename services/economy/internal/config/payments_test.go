package config

import (
	"strings"
	"testing"
)

// TestPaymentsAreAllOrNothing: each store and driver is off until configured, and a half-configured
// one is a start-up problem naming its variables.
func TestPaymentsAreAllOrNothing(t *testing.T) {
	var problems []string
	p := loadPayments(&problems)
	if len(problems) != 0 || p.AppleOn() || p.GoogleOn() || p.StripeOn() || p.MinorPurchaseCap != 0 {
		t.Fatalf("defaults: %+v %v", p, problems)
	}
	t.Setenv("ECONOMY_APPLE_BUNDLE_ID", "com.example.game")
	t.Setenv("ECONOMY_GOOGLE_PUSH_AUDIENCE", "https://example.test/webhooks/economy/google")
	t.Setenv("ECONOMY_STRIPE_SECRET_KEY_FILE", "/run/secrets/stripe")
	t.Setenv("ECONOMY_CHECKOUT_SUCCESS_URL", "not a url")
	t.Setenv("ECONOMY_MINOR_PURCHASE_CAP", "-5")
	problems = nil
	loadPayments(&problems)
	joined := strings.Join(problems, "\n")
	for _, want := range []string{"ECONOMY_APPLE_ROOT_CERTS", "ECONOMY_GOOGLE_PUSH_SERVICE_ACCOUNT", "ECONOMY_STRIPE_WEBHOOK_SECRET_FILE",
		"ECONOMY_CHECKOUT_SUCCESS_URL \"not a url\"", "ECONOMY_MINOR_PURCHASE_CAP"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no problem names %s:\n%s", want, joined)
		}
	}
}
