package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/hop"
	"github.com/otomo-live/otomo/services/fleet/internal/pki"
)

// The cross-host hop (design/48-console-federation-and-multi-host.md §9, deploy/multihost): its own
// CA, one certificate per host, and the proxy itself. The hop CA is not the fleet CA: a region's or
// a member's certificate must never open a hop, nor a hop certificate the regional link.

const hopCertLifetime = 365 * 24 * time.Hour

func runHopCA(args []string) int {
	flags := flag.NewFlagSet("hop-ca", flag.ContinueOnError)
	dir := flags.String("dir", "deploy/secrets/hop/ca", "directory to write ca.key (0600) and ca.crt into; keep it on the core host only")
	if code := parse(flags, args); code >= 0 {
		return code
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "hop-ca:", err)
		return 1
	}
	if err := pki.GenerateCA(*dir, "otomo hop CA", time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, "hop-ca:", err)
		return 1
	}
	fmt.Printf("wrote %s/%s and %s/%s\n", *dir, pki.KeyFile, *dir, pki.CertFile)
	return 0
}

func runHopCert(args []string) int {
	flags := flag.NewFlagSet("hop-cert", flag.ContinueOnError)
	caDir := flags.String("ca-dir", "deploy/secrets/hop/ca", "the hop CA's directory")
	host := flags.String("host", "", "the host's name, as in the hosts file (core, edge)")
	addrs := flags.String("addr", "", "comma-separated addresses the host's hop listens on (its WireGuard address)")
	out := flags.String("out", "", "directory to write <host>.key (0600), <host>.crt and ca.crt into")
	lifetime := flags.Duration("lifetime", hopCertLifetime, "validity")
	if code := parse(flags, args); code >= 0 {
		return code
	}
	if *host == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "hop-cert: -host and -out are required")
		return 2
	}
	ca, err := pki.LoadCA(filepath.Join(*caDir, pki.CertFile), filepath.Join(*caDir, pki.KeyFile), "")
	if err != nil {
		fmt.Fprintln(os.Stderr, "hop-cert:", err)
		return 1
	}
	var list []string
	for _, a := range strings.Split(*addrs, ",") {
		if a = strings.TrimSpace(a); a != "" {
			list = append(list, a)
		}
	}
	key, cert, err := ca.IssueHop(*host, list, *lifetime, time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, "hop-cert:", err)
		return 1
	}
	keyPEM, err := pki.EncodePrivateKey(key)
	if err != nil {
		fmt.Fprintln(os.Stderr, "hop-cert:", err)
		return 1
	}
	if err := os.MkdirAll(*out, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "hop-cert:", err)
		return 1
	}
	for _, f := range []struct {
		name string
		data []byte
		perm os.FileMode
	}{
		{*host + ".key", keyPEM, 0o600},
		{*host + ".crt", pki.EncodeCertificate(cert), 0o644},
		{"ca.crt", pki.EncodeCertificate(ca.Cert), 0o644},
	} {
		if err := os.WriteFile(filepath.Join(*out, f.name), f.data, f.perm); err != nil {
			fmt.Fprintln(os.Stderr, "hop-cert:", err)
			return 1
		}
		_ = os.Chmod(filepath.Join(*out, f.name), f.perm)
	}
	fmt.Printf("wrote %s/%s.key, %s.crt and ca.crt for host %s, valid until %s\n", *out, *host, *host, *host, cert.NotAfter.Format(time.RFC3339))
	return 0
}

func runHop(args []string) int {
	flags := flag.NewFlagSet("hop", flag.ContinueOnError)
	path := flags.String("config", "/etc/otomo/hop.json", "the hop's configuration file")
	check := flags.Bool("check", false, "validate the configuration and the credentials, then exit")
	if code := parse(flags, args); code >= 0 {
		return code
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := hop.LoadConfig(*path)
	if err != nil {
		log.Error("hop: the configuration is invalid", slog.String("file", *path), slog.Any("error", err))
		return 1
	}
	creds, err := hop.LoadCredentials(cfg)
	if err != nil {
		log.Error("hop: cannot load its credentials", slog.Any("error", err))
		return 1
	}
	h, err := hop.New(cfg, creds, log)
	if err != nil {
		log.Error("hop: cannot start", slog.Any("error", err))
		return 1
	}
	if *check {
		served, forwarded := cfg.Routes()
		fmt.Printf("host %s: serves %v, forwards %v\n", cfg.Host, served, forwarded)
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := h.Run(ctx); err != nil {
		log.Error("hop stopped with an error", slog.Any("error", err))
		return 1
	}
	return 0
}
