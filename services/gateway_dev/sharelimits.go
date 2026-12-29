package main

import (
	"context"
	"log/slog"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/config"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/ratelimit"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/sharedlimit"
)

// shareLimits moves every per-IP bucket to Valkey when the config names one, so the
// limits hold across every copy of this gateway (design/38-replica-audit.md §4). Each
// limiter keeps its own key prefix, the route class, so a client's login bucket and its
// general bucket stay separate as they are in process. With no Valkey configured it
// does nothing and the limiters stay in-process, as on a single host.
//
// Valkey failure: each limiter falls back to its in-process bucket (never admits by
// default), logs the switch once each way, and retries Valkey after a short cooldown.
func shareLimits(ctx context.Context, cfg *config.Config, classes map[string]*ratelimit.Limiter) error {
	if cfg.ValkeyURL == "" {
		return nil
	}
	vk, err := sharedlimit.Connect(ctx, cfg.ValkeyURL, func(msg string, err error) {
		if err != nil {
			slog.Warn(msg, "err", err)
			return
		}
		slog.Info(msg)
	})
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		vk.Close()
	}()
	for class, rl := range classes {
		rl.Share(sharedlimit.New(vk, "rl:gateway_dev:"+class+":", sharedlimit.Options{
			OnChange: func(degraded bool, err error) {
				if degraded {
					slog.Warn("rate limit falling back to the in-process bucket", "class", class, "err", err)
					return
				}
				slog.Info("rate limit back on valkey", "class", class)
			},
		}), cfg.MaxIdleAge)
	}
	return nil
}
