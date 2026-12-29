// Package registry keeps this proxy registered with the Allocator (design/39 §3.2).
//
// A proxy started with PROXY_ID reports itself every PROXY_REGISTER_INTERVAL: its region,
// the public address and port players dial, its session capacity and its live sessions,
// whether it relays peer-hosted rooms. The Allocator binds new placements of the region
// to the least loaded healthy proxy and names it in the descriptor and every ticket, so
// the report is what makes this proxy receive players at all. On shutdown the last report
// says draining, so no new placement is bound to a proxy that is going away; placements
// already bound keep it until their tickets expire.
//
// A failed report is retried on the next tick. The Allocator stops offering this proxy
// once its last report is older than ALLOCATOR_HEARTBEAT_TIMEOUT; nothing on the UDP path
// waits on this loop.
package registry

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
)

// Report is the heartbeat body, the Allocator's pool.ProxyReport.
type Report struct {
	ProxyID     string `json:"proxy_id"`
	Region      string `json:"region"`
	Address     string `json:"address"`
	Port        int    `json:"port"`
	MaxSessions int    `json:"max_sessions"`
	Sessions    int    `json:"sessions"`
	Relay       bool   `json:"relay"`
	Draining    bool   `json:"draining"`
}

// Config is the loop's wiring. Report holds the fixed fields; Sessions is read on every
// tick.
type Config struct {
	// BaseURL is the Allocator, e.g. http://allocator:8080. Key is the proxy service key.
	BaseURL  string
	Key      string
	Report   Report
	Sessions func() int
	Interval time.Duration
	Client   *http.Client
	Metrics  *metrics.Metrics
	Logger   *slog.Logger
}

// drainTimeout bounds the final draining report, sent after the run context has ended.
const drainTimeout = 2 * time.Second

// Run reports at once, then every Interval until ctx ends, then sends one draining report.
func Run(ctx context.Context, cfg Config) {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	url := strings.TrimSuffix(cfg.BaseURL, "/") + "/internal/proxies/heartbeat"
	failing := false
	tick := time.NewTicker(cfg.Interval)
	defer tick.Stop()
	for {
		err := send(ctx, cfg, url, false)
		switch {
		case err != nil && !failing && ctx.Err() == nil:
			cfg.Logger.Warn("proxy registration failed; retrying every interval",
				slog.Any("error", err), slog.Duration("interval", cfg.Interval))
			failing = true
		case err == nil && failing:
			cfg.Logger.Info("proxy registration recovered")
			failing = false
		}
		select {
		case <-ctx.Done():
			dctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
			if err := send(dctx, cfg, url, true); err != nil {
				cfg.Logger.Warn("could not report draining", slog.Any("error", err))
			}
			cancel()
			return
		case <-tick.C:
		}
	}
}

// send posts one report and counts it.
func send(ctx context.Context, cfg Config, url string, draining bool) error {
	r := cfg.Report
	if cfg.Sessions != nil {
		r.Sessions = cfg.Sessions()
	}
	r.Draining = draining
	err := post(ctx, cfg, url, r)
	if err != nil {
		cfg.Metrics.RecordRegistration(metrics.RegisterError)
		return err
	}
	cfg.Metrics.RecordRegistration(metrics.RegisterOK)
	return nil
}

func post(ctx context.Context, cfg Config, url string, r Report) error {
	body, err := json.Marshal(r)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.Key)
	resp, err := cfg.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		// 404 is an Allocator older than the registry: this proxy is then never bound,
		// and serves only unbound tickets.
		return fmt.Errorf("POST %s: %s: %s", url, resp.Status, bytes.TrimSpace(detail))
	}
	return nil
}
