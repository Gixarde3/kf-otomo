package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"

	"github.com/otomo-live/otomo/services/gateway_dev/internal/authn"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/config"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/federation"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/ratelimit"
	"github.com/otomo-live/otomo/services/gateway_dev/internal/router"
)

// registerFederation adds console federation's two routes (router.FederationRoutes). With no console
// directory the list answers 404 not_available, which the console reads as "federates nothing", and
// /fed/... falls to the catch-all.
func registerFederation(mux *http.ServeMux, cfg *config.Config, auth authn.Middleware, rl *ratelimit.Limiter) error {
	routes := router.FederationRoutes()
	if cfg.Federation.ConsoleDir == "" {
		mux.Handle(routes[0].MuxPattern(), withGroup(routes[0].Group, rl.Wrap(auth(routes[0], federation.NotConfigured()))))
		return nil
	}
	console, err := federation.LoadConsole(cfg.Federation.ConsoleDir, slog.Default())
	if err != nil {
		return fmt.Errorf("GATEWAY_DEV_FEDERATION_CONSOLE_DIR: %w", err)
	}
	for _, route := range routes {
		var h http.Handler
		switch route.Pattern {
		case router.SelfFederationPattern:
			h = console.ListHandler()
		case router.FederationRelayPattern:
			h = console.Handler()
		default:
			panic("gateway_dev: federation route without a handler: " + route.Pattern)
		}
		mux.Handle(route.MuxPattern(), withGroup(route.Group, rl.Wrap(auth(route, h))))
	}
	slog.Info("console federation on", "dir", cfg.Federation.ConsoleDir)
	return nil
}

// loadFederationMember builds the member side from GATEWAY_DEV_FEDERATION_*.
func loadFederationMember(cfg *config.Config) (*federation.Member, error) {
	f := cfg.Federation
	key, err := readMintKey(f.MintKeyFile)
	if err != nil {
		return nil, fmt.Errorf("GATEWAY_DEV_FEDERATION_MINT_KEY_FILE: %w", err)
	}
	maxRole := router.RoleViewer
	if f.MaxRole == "live_ops" {
		maxRole = router.RoleLiveOps
	}
	m, err := federation.LoadMember(federation.MemberConfig{
		Dir: f.MemberDir, MaxRole: maxRole, MintURL: f.MintURL, MintKey: key, AllowFrom: f.AllowFrom, Log: slog.Default(),
	})
	if err != nil {
		return nil, fmt.Errorf("GATEWAY_DEV_FEDERATION_MEMBER_DIR: %w", err)
	}
	return m, nil
}

func readMintKey(path string) ([]byte, error) {
	if os.PathSeparator != '\\' {
		st, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if st.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("%s is readable by group or other (mode %o)", path, st.Mode().Perm())
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key := bytes.TrimSpace(raw)
	if len(key) < 32 {
		return nil, errors.New("the key is shorter than 32 bytes")
	}
	return key, nil
}
