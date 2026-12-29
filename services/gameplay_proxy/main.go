// Command gameplay_proxy is the Otomo Gameplay Proxy.
//
// Players reach game servers only through this service. It listens on public UDP 27000,
// verifies the join ticket carried by a client's handshake datagram, and forwards that
// client's traffic to the private game server named by the ticket's srv claim. It is
// the only component besides the game server itself that sees a ticket, and it is the
// one that enforces single use. The protocol is fixed by
// design/14-launch-handoff.md §8; the ticket format is §5.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/config"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/directory"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/proxy"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/registry"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/report"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/server"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/servicekey"
)

// version is the build identifier reported in the startup log line and as
// gameplay_proxy_build_info. The Docker build stamps it with -X main.version=${GIT_SHA};
// a plain `go build` leaves the "dev" default.
var version = "dev"

const (
	// httpTimeout bounds every Allocator HTTP call. The directory poller retries on
	// its own timer, and a handshake that needs an immediate refresh would rather fail
	// fast than hold the client's retry window open.
	httpTimeout = 5 * time.Second

	// jwksRefreshInterval is the shortest gap between two JWKS fetches triggered by an
	// unknown kid, fixed by doc 14 §5. A ticket lives 60 s, so a key rotation is
	// picked up well inside one ticket lifetime even with this floor.
	jwksRefreshInterval = 10 * time.Second
)

func main() {
	os.Exit(run())
}

// run wires the service and blocks until a signal or a fatal listener error.
//
// Start-up is fail-fast on the one secret the proxy owns: the Allocator key file must
// be readable and well formed before the UDP socket opens. The JWKS and the server
// directory are loaded in the background and reported through /readyz instead, because
// the Allocator may still be starting and a proxy that refuses to boot cannot become
// ready later.
func run() int {
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	log := newLogger(cfg.LogLevel)
	log.Info("gameplay proxy starting",
		slog.String("version", version),
		slog.String("listen_addr", cfg.ListenAddr),
		slog.String("metrics_addr", cfg.MetricsAddr),
		slog.String("allocator_url", cfg.AllocatorURL),
	)

	// The key is the one thing the proxy presents rather than verifies. Loading it here
	// turns a missing or malformed secret into a start-up failure instead of a
	// directory that silently never refreshes.
	key, err := servicekey.ReadKeyFile(cfg.AllocatorKeyPath)
	if err != nil {
		log.Error("cannot load the Allocator proxy key; run deploy/scripts/generate-secrets.sh to create it",
			slog.Any("error", err))
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// auth and dir are filled in after the server is constructed, because the server
	// owns the metrics registry they report on. The readiness closure reads them only
	// when a /readyz request arrives, by which time the assignment below has happened.
	var (
		auth *proxy.Authenticator
		dir  *directory.Directory
	)

	srv := server.New(cfg, server.Deps{
		Version: version,
		Logger:  log,
		Ready: func(context.Context) error {
			if auth == nil || !auth.Loaded() {
				return errors.New("ticket JWKS not loaded yet")
			}
			if dir == nil || !dir.Loaded() {
				return errors.New("server directory not loaded yet")
			}
			return nil
		},
	})
	m := metrics.New(srv.Registry())

	client := &http.Client{Timeout: httpTimeout}
	base := strings.TrimSuffix(cfg.AllocatorURL, "/")

	dir = directory.New(directory.Config{
		URL:     base + "/internal/servers",
		Key:     key,
		Refresh: cfg.DirectoryRefresh,
		Client:  client,
		Metrics: m,
		Logger:  log,
		Relay:   cfg.Relay.Enabled,
	})
	auth = proxy.NewAuthenticator(proxy.AuthenticatorConfig{
		JWKSURL:         base + "/.well-known/jwks.json",
		Issuer:          cfg.Issuer,
		Audience:        cfg.Audience,
		Leeway:          proxy.TicketLeeway,
		RefreshInterval: jwksRefreshInterval,
		Client:          client,
		Logger:          log,
		ProxyID:         cfg.Fleet.ProxyID,
		AcceptUnbound:   cfg.Fleet.AcceptUnbound,
		Metrics:         m,
	})
	// Relay mode (design 31): rooms, the host handshake, the probe, and the reporter that
	// tells the Allocator what the relay holds. Off, the proxy is byte-for-byte what it was.
	var relayCfg *proxy.RelayConfig
	var reporter *report.Client
	if cfg.Relay.Enabled {
		rm := metrics.NewRelay(srv.Registry())
		reporter = report.New(report.Config{
			BaseURL: base, Key: key, RelayID: cfg.Relay.RelayID,
			Client: client, Metrics: rm, Logger: log,
		})
		relayCfg = &proxy.RelayConfig{
			MaxRooms: cfg.Relay.MaxRooms, Region: cfg.Relay.Region,
			ClientPPS: cfg.Relay.ClientPPS, ClientBPS: cfg.Relay.ClientBPS,
			HostPPSPerSlot: cfg.Relay.HostPPSPerSlot, HostBPSPerSlot: cfg.Relay.HostBPSPerSlot,
			RoomPPS: cfg.Relay.RoomPPS, RoomBPS: cfg.Relay.RoomBPS, MaxDatagram: cfg.Relay.MaxDatagram,
			HostIdle: cfg.Relay.HostIdle, Grace: cfg.Relay.Grace, AttachTimeout: cfg.Relay.AttachTimeout,
			ClientIdle: cfg.IdleTimeout, ProbePerIP: cfg.Relay.ProbePerIP, ProbeTotal: cfg.Relay.ProbeTotal,
			Metrics: rm, Reporter: reporter,
		}
		log.Info("relay mode on", slog.Int("max_rooms", cfg.Relay.MaxRooms), slog.String("relay_id", cfg.Relay.RelayID))
	}
	p := proxy.New(proxy.Config{
		ListenAddr:  cfg.ListenAddr,
		IdleTimeout: cfg.IdleTimeout,
		MaxSessions: cfg.MaxSessions,
		Region:      cfg.Relay.Region,
		Relay:       relayCfg,
		// Every proxy answers latency probes, registered or not, so a client can measure
		// its round trip to each region before it queues (design/43 §2).
		LatencyProbe: &proxy.LatencyProbeConfig{
			Region: cfg.Fleet.Region, ProxyID: cfg.Fleet.ProxyID,
			PerIP: cfg.LatencyProbePerIP, Total: cfg.LatencyProbeTotal,
		},
	}, dir, auth, m, log)
	if reporter != nil {
		go reporter.Run(runCtx, cfg.Relay.Heartbeat, p.Relay().Snapshot, p.Relay().EndedByAllocator)
	}

	// The proxy registry (design/39 §3): with PROXY_ID this proxy reports itself so the
	// Allocator binds placements to it, and accepts only tickets naming it (and, while
	// PROXY_ACCEPT_UNBOUND_TICKETS is on, tickets naming no proxy). Without it nothing is
	// reported and the proxy behaves exactly as before.
	registered := make(chan struct{})
	if cfg.Fleet.ProxyID != "" {
		log.Info("registering with the proxy registry",
			slog.String("proxy_id", cfg.Fleet.ProxyID), slog.String("region", cfg.Fleet.Region),
			slog.String("public_address", cfg.Fleet.PublicAddress), slog.Int("public_port", cfg.Fleet.PublicPort),
			slog.Bool("accept_unbound_tickets", cfg.Fleet.AcceptUnbound))
		if cfg.Fleet.AcceptUnbound {
			log.Warn("PROXY_ACCEPT_UNBOUND_TICKETS is on: tickets naming no proxy are accepted here and at every other proxy that accepts them; set it to false once every placement is bound (deprecated)")
		}
		go func() {
			defer close(registered)
			registry.Run(runCtx, registry.Config{
				BaseURL: base, Key: key,
				Report: registry.Report{
					ProxyID: cfg.Fleet.ProxyID, Region: cfg.Fleet.Region,
					Address: cfg.Fleet.PublicAddress, Port: cfg.Fleet.PublicPort,
					MaxSessions: cfg.MaxSessions, Relay: cfg.Relay.Enabled,
				},
				Sessions: p.SessionCount,
				Interval: cfg.Fleet.RegisterInterval,
				Client:   client, Metrics: m, Logger: log,
			})
		}()
	} else {
		close(registered)
	}

	// Both loaders run in the background so the listener is up immediately; /readyz
	// stays 503 until each has succeeded at least once.
	go dir.Run(runCtx)
	go auth.Run(runCtx, cfg.DirectoryRefresh)

	// The gate flag only guards the instant before the closures above are usable; the
	// real readiness answer comes from the loaded state inside the closure.
	srv.SetReady(true)

	errCh := make(chan error, 2)
	go func() { errCh <- srv.Run(runCtx) }()
	go func() { errCh <- p.Run(runCtx) }()

	// If either listener dies, cancel the other so the process exits as one. On a
	// signal both return nil and the join is nil.
	first := <-errCh
	cancel()
	second := <-errCh
	// The registry's last report says draining; it is bounded by its own short timeout.
	<-registered
	if err := errors.Join(first, second); err != nil {
		log.Error("service stopped with an error", slog.Any("error", err))
		return 1
	}
	log.Info("shutdown complete")
	return 0
}

// newLogger returns the process-wide JSON logger: one JSON object per line on stdout at
// the configured level. Logs go to stdout rather than stderr so the container log
// stream is a single ordered sequence. Ticket and key material are never passed to it.
func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}
