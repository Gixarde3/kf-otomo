package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/MicahParks/keyfunc/v3"
	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/config"
	"github.com/otomo-live/otomo/services/economy/internal/payments/appstore"
	"github.com/otomo-live/otomo/services/economy/internal/payments/play"
	"github.com/otomo-live/otomo/services/economy/internal/payments/stripe"
	"github.com/otomo-live/otomo/services/economy/internal/purchases"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// buildPurchases wires store purchase verification and web payments (design/47) from the
// configuration. A store or driver that is not configured is left out, and its routes answer
// "not configured"; one that is configured and cannot be built stops the service.
func buildPurchases(ctx context.Context, cfg config.Payments, ledger *store.Ledger, set func() *rules.Set, log *slog.Logger) (*purchases.Service, error) {
	svc := purchases.New(ledger, set, log)
	var on []string
	if cfg.AppleOn() {
		roots, err := appstore.LoadRoots(cfg.AppleRootCerts)
		if err != nil {
			return nil, err
		}
		v, err := appstore.New(appstore.Config{BundleID: cfg.AppleBundleID, Roots: roots, AllowSandbox: cfg.AppleSandbox})
		if err != nil {
			return nil, err
		}
		svc.WithApple(v)
		on = append(on, "apple")
	}
	if cfg.GoogleOn() {
		sa, err := play.LoadServiceAccount(cfg.GoogleServiceAccount, nil)
		if err != nil {
			return nil, err
		}
		client, err := play.New(play.Config{PackageName: cfg.GooglePackage, BaseURL: cfg.GoogleAPIURL, Tokens: sa, AllowTest: cfg.GoogleAllowTest})
		if err != nil {
			return nil, err
		}
		var push purchases.GooglePush
		if cfg.GooglePushOn() {
			kf, err := keyfunc.NewDefaultCtx(ctx, []string{cfg.GooglePushJWKSURL})
			if err != nil {
				return nil, fmt.Errorf("the Google push key set: %w", err)
			}
			p, err := play.NewPush(play.PushConfig{Audience: cfg.GooglePushAudience, ServiceAccount: cfg.GooglePushAccount,
				Keys: kf.Keyfunc, PackageName: cfg.GooglePackage})
			if err != nil {
				return nil, err
			}
			push = p
			on = append(on, "google-notifications")
		}
		svc.WithGoogle(client, push)
		on = append(on, "google")
	}
	if cfg.StripeOn() {
		secret, err := readSecret(cfg.StripeSecretKeyFile)
		if err != nil {
			return nil, err
		}
		hook, err := readSecret(cfg.StripeWebhookSecretFile)
		if err != nil {
			return nil, err
		}
		d, err := stripe.New(stripe.Config{SecretKey: secret, WebhookSecret: hook, BaseURL: cfg.StripeAPIURL,
			SuccessURL: cfg.CheckoutSuccessURL, CancelURL: cfg.CheckoutCancelURL})
		if err != nil {
			return nil, err
		}
		svc.WithDriver(d)
		on = append(on, stripe.Name)
	}
	// The economy's before_purchase hooks (design/44) decide whether a player may start a store or
	// web purchase. Each call is its own decision, so it is keyed by a fresh id: a retried check is
	// asked again rather than answered from a stored run.
	svc.WithHook(purchases.HookFunc(func(ctx context.Context, in purchases.BeforePurchase) error {
		prod, ok := set().StoreProducts().Product(in.ProductID)
		if !ok {
			return nil
		}
		return ledger.StorePurchaseHook(ctx, in.PlayerID, "store-"+in.Stage+":"+uuid.New().String(), in.Store, prod)
	}))
	if len(on) > 0 {
		log.Info("purchases configured", slog.String("stores", strings.Join(on, ",")))
	}
	return svc, nil
}

// readSecret reads a key file, trimmed. An empty file is refused.
func readSecret(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %q: %w", path, err)
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "", fmt.Errorf("%q is empty", path)
	}
	return s, nil
}
