package relaybot

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/directory"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/proxy"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/report"
)

// Env is an in-process relay wired to a FakeAllocator on 127.0.0.1.
type Env struct {
	Allocator *FakeAllocator
	Proxy     *proxy.Proxy
	Dir       *directory.Directory
	Reporter  *report.Client
	Metrics   *metrics.RelayMetrics
	Registry  *prometheus.Registry
	Addr      string
	cancel    context.CancelFunc
	done      chan struct{}
}

// EnvConfig overrides relay tunables for a test; zero fields take the contract defaults.
type EnvConfig struct {
	Relay            proxy.RelayConfig
	DirectoryRefresh time.Duration
	// DirectoryNow and DirectoryWait replace the directory's clock and its rate-limit wait
	// (directory.Config Now and Wait), so a test can drive the refresh rate limit without
	// sleeping. Nil: the real clock and a real timer.
	DirectoryNow  func() time.Time
	DirectoryWait func(ctx context.Context, d time.Duration) error
	Heartbeat     time.Duration
	Logger        *slog.Logger
	// ProxyID runs the proxy as a registered one (PROXY_ID): it accepts only claims naming
	// it, and the fake Allocator binds every claim it mints to it.
	ProxyID string
}

func (c *EnvConfig) defaults() {
	r := &c.Relay
	if r.MaxRooms == 0 {
		r.MaxRooms = 25
	}
	if r.ClientPPS == 0 {
		r.ClientPPS = 120
	}
	if r.ClientBPS == 0 {
		r.ClientBPS = 48 << 10
	}
	if r.HostPPSPerSlot == 0 {
		r.HostPPSPerSlot = 120
	}
	if r.HostBPSPerSlot == 0 {
		r.HostBPSPerSlot = 64 << 10
	}
	if r.RoomPPS == 0 {
		r.RoomPPS = 1000
	}
	if r.RoomBPS == 0 {
		r.RoomBPS = 512 << 10
	}
	if r.MaxDatagram == 0 {
		r.MaxDatagram = 1410
	}
	if r.HostIdle == 0 {
		r.HostIdle = 10 * time.Second
	}
	if r.Grace == 0 {
		r.Grace = 30 * time.Second
	}
	if r.AttachTimeout == 0 {
		r.AttachTimeout = 90 * time.Second
	}
	if r.ClientIdle == 0 {
		r.ClientIdle = 30 * time.Second
	}
	if r.ProbePerIP == 0 {
		r.ProbePerIP = 20
	}
	if r.ProbeTotal == 0 {
		r.ProbeTotal = 2000
	}
	if c.DirectoryRefresh == 0 {
		c.DirectoryRefresh = time.Second
	}
	if c.Heartbeat == 0 {
		c.Heartbeat = time.Second
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
}

// StartEnv starts a fake Allocator and a relay-mode proxy on 127.0.0.1.
func StartEnv(cfg EnvConfig) (*Env, error) {
	cfg.defaults()
	const key = "relaybot-proxy-key-0123456789abcdef"
	fa, err := NewFakeAllocator("127.0.0.1:0", key)
	if err != nil {
		return nil, err
	}
	fa.Region = cfg.Relay.Region
	fa.ProxyID = cfg.ProxyID
	reg := prometheus.NewRegistry()
	m := metrics.New(reg)
	rm := metrics.NewRelay(reg)
	client := &http.Client{Timeout: 5 * time.Second}
	dir := directory.New(directory.Config{
		URL: fa.URL() + "/internal/servers", Key: key, Refresh: cfg.DirectoryRefresh,
		Client: client, Metrics: m, Logger: cfg.Logger, Relay: true,
		Now: cfg.DirectoryNow, Wait: cfg.DirectoryWait,
	})
	auth := proxy.NewAuthenticator(proxy.AuthenticatorConfig{
		JWKSURL: fa.URL() + "/.well-known/jwks.json", Issuer: Issuer, Audience: Audience,
		Leeway: proxy.TicketLeeway, RefreshInterval: 10 * time.Second, Client: client, Logger: cfg.Logger,
		ProxyID: cfg.ProxyID, Metrics: m,
	})
	ctx, cancel := context.WithCancel(context.Background())
	if err := auth.Load(ctx); err != nil {
		cancel()
		fa.Close()
		return nil, err
	}
	if err := dir.Refresh(ctx); err != nil {
		cancel()
		fa.Close()
		return nil, err
	}
	rep := report.New(report.Config{BaseURL: fa.URL(), Key: key, RelayID: "relaybot", Client: client, Metrics: rm, Logger: cfg.Logger})
	relayCfg := cfg.Relay
	relayCfg.Metrics = rm
	relayCfg.Reporter = rep
	p := proxy.New(proxy.Config{ListenAddr: "127.0.0.1:0", IdleTimeout: relayCfg.ClientIdle, MaxSessions: 2000, Relay: &relayCfg},
		dir, auth, m, cfg.Logger)
	done := make(chan struct{})
	go func() { _ = p.Run(ctx); close(done) }()
	<-p.Started()
	go dir.Run(ctx)
	go rep.Run(ctx, cfg.Heartbeat, p.Relay().Snapshot, p.Relay().EndedByAllocator)
	return &Env{Allocator: fa, Proxy: p, Dir: dir, Reporter: rep, Metrics: rm, Registry: reg,
		Addr: p.Addr().String(), cancel: cancel, done: done}, nil
}

// Close stops the proxy and the fake Allocator.
func (e *Env) Close() {
	e.cancel()
	<-e.done
	e.Allocator.Close()
}

// RefreshDirectory forces a directory refresh, so a room added after start is known.
func (e *Env) RefreshDirectory() { _ = e.Dir.Refresh(context.Background()) }
