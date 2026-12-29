package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/api"
	"github.com/otomo-live/otomo/services/fleet/internal/config"
	"github.com/otomo-live/otomo/services/fleet/internal/federation"
	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/store"
)

// Console federation's wiring (design/48-console-federation-and-multi-host.md). It reads its own two
// variables rather than adding them to internal/config, so a fleet service that never federates
// reads nothing new:
//
//	FLEET_FEDERATION_DIR            where the console directory is kept (members.json, the console's
//	                                client key and certificate, the CA bundle); mounted read-only into
//	                                gateway_dev. Empty: members can be added and enrolled, nothing is
//	                                written, and the console cannot reach them.
//	FLEET_FEDERATION_CERT_LIFETIME  a member listener certificate's validity, 24h to 8760h; 2160h (90 days)
func newFederation(ctx context.Context, cfg config.Config, ca *pki.CA, db *store.PG, log *slog.Logger) (*api.FederationDeps, error) {
	lifetime := pki.DefaultMemberLifetime
	if v := os.Getenv("FLEET_FEDERATION_CERT_LIFETIME"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 24*time.Hour || d > pki.MaxMemberLifetime {
			return nil, fmt.Errorf("FLEET_FEDERATION_CERT_LIFETIME %q must be a duration from 24h to %s", v, pki.MaxMemberLifetime)
		}
		lifetime = d
	}
	c := &federation.Console{
		Store: db, CA: ca, Jurisdiction: cfg.Jurisdiction, Dir: strings.TrimSpace(os.Getenv("FLEET_FEDERATION_DIR")),
		CertLifetime: lifetime, Log: log,
	}
	if c.Dir != "" {
		if err := c.Sync(ctx); err != nil {
			return nil, fmt.Errorf("FLEET_FEDERATION_DIR %s: %w", c.Dir, err)
		}
		go c.Run(ctx)
		log.Info("console federation on", slog.String("dir", c.Dir), slog.Duration("member_cert_lifetime", lifetime))
	}
	return &api.FederationDeps{Store: db, Console: c}, nil
}

// runFederate is `fleet federate` on a member control plane: enrol with a console once and write the
// files this stack's gateway_dev serves its federation listener with.
func runFederate(args []string) int {
	flags := flag.NewFlagSet("federate", flag.ContinueOnError)
	tokenFile := flags.String("token-file", "", "file holding the one-time federation token (or set FLEET_FEDERATION_TOKEN)")
	dir := flags.String("dir", "/run/secrets/federation", "directory to write server.key (0600), server.crt, console-ca.crt and console.json into")
	controlURL := flags.String("control-url", "", "the console's link address, https://host:port (default: the token's)")
	member := flags.String("member", os.Getenv("FLEET_JURISDICTION"), "this control plane's jurisdiction id; the token must be for it")
	if code := parse(flags, args); code >= 0 {
		return code
	}
	tok := os.Getenv("FLEET_FEDERATION_TOKEN")
	if *tokenFile != "" {
		raw, err := os.ReadFile(*tokenFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "federate:", err)
			return 1
		}
		tok = string(raw)
	}
	if strings.TrimSpace(tok) == "" {
		fmt.Fprintln(os.Stderr, "federate: no token: pass -token-file or set FLEET_FEDERATION_TOKEN")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	doc, err := federation.Federate(ctx, federation.FederateConfig{Token: tok, ControlURL: *controlURL, Member: *member, Dir: *dir})
	if err != nil {
		fmt.Fprintln(os.Stderr, "federate:", err)
		return 1
	}
	fmt.Printf("enrolled as member %s of console %s; listener certificate valid until %s\nwrote %s\n",
		doc.Member, doc.Console, doc.NotAfter.Format(time.RFC3339), *dir)
	return 0
}
