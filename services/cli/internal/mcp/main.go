package mcp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

const usage = `otomo mcp — serve otomo's commands to an agent over the Model Context Protocol.

Usage:
  otomo mcp --env NAME [--allow-writes] [--token-file FILE] [--http 127.0.0.1:PORT]
  otomo mcp --env NAME [--allow-writes] --http-service ADDR

The server acts on exactly one environment with the token in OTOMO_TOKEN (or
OTOMO_TOKEN_<ENV>, --token-file, or a stored login). It offers only the tools that
token's role may use, read-only unless --allow-writes; destructive and production
writes also need the tool argument confirm=<environment name>. It never offers a
login tool and never accepts a password.

  --env NAME        environment (required; see otomo envs)
  --allow-writes    offer write tools the role permits (default: read-only)
  --token-file F    read the token from a file
  --http ADDR       serve Streamable HTTP on a loopback address instead of stdio;
                    clients must send "Authorization: Bearer <key>" where the key is
                    OTOMO_MCP_HTTP_KEY or the file printed at startup (0600)
  --http-service A  serve Streamable HTTP as a network service (compose profile agent):
                    no key and no token on the server; every caller sends its own
                    service account secret (otsa_...) as the bearer and acts with that
                    account's role and scopes. Put it behind gateway_dev, never on a
                    public address.
  --poll DURATION   how often subscribed resources are re-read (default 30s)

Example .mcp.json:
  {"mcpServers": {"otomo-staging": {"command": "otomo",
    "args": ["mcp", "--env", "staging"], "env": {"OTOMO_TOKEN": "<token from the admin UI>"}}}}
`

// Main runs `otomo mcp`.
func Main(args []string, stdio otomo.IO) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	envName := fs.String("env", "", "")
	allow := fs.Bool("allow-writes", false, "")
	tokenFile := fs.String("token-file", "", "")
	httpAddr := fs.String("http", "", "")
	serviceAddr := fs.String("http-service", "", "")
	poll := fs.Duration("poll", 0, "")
	help := fs.Bool("help", false, "")
	if err := fs.Parse(args); err != nil || *help || fs.NArg() > 0 {
		fmt.Fprint(stdio.Err, usage)
		if *help {
			return otomo.ExitOK
		}
		return otomo.ExitUsage
	}
	if *envName == "" {
		fmt.Fprintln(stdio.Err, "otomo mcp: --env is required: one server acts on exactly one environment")
		return otomo.ExitUsage
	}
	env, e := otomo.ResolveEnv(*envName)
	if e != nil {
		fmt.Fprintf(stdio.Err, "otomo mcp: %s\nhint: %s\n", e.Message, e.Hint)
		return e.ExitCode
	}
	if *serviceAddr != "" {
		if *httpAddr != "" || *tokenFile != "" {
			fmt.Fprintln(stdio.Err, "otomo mcp: --http-service takes no --http and no --token-file: callers bring their own credentials")
			return otomo.ExitUsage
		}
		// A container has no flags to flip at run time: OTOMO_MCP_ALLOW_WRITES=1 offers write
		// tools (still bounded by every caller's own scope). Only service mode reads it.
		if os.Getenv("OTOMO_MCP_ALLOW_WRITES") == "1" {
			*allow = true
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		so := ServiceOptions{Options: Options{Env: env, AllowWrites: *allow, Log: stdio.Err, PollInterval: *poll},
			ForwardKey: strings.TrimSpace(os.Getenv("OTOMO_MCP_FORWARD_KEY")), AllowedOrigins: splitList(os.Getenv("OTOMO_MCP_ALLOWED_ORIGINS"))}
		for _, c := range splitList(os.Getenv("OTOMO_MCP_TRUSTED_PROXY")) {
			_, n, err := net.ParseCIDR(c)
			if err != nil {
				fmt.Fprintf(stdio.Err, "otomo mcp: OTOMO_MCP_TRUSTED_PROXY %q: %v\n", c, err)
				return otomo.ExitUsage
			}
			so.TrustedProxies = append(so.TrustedProxies, n)
		}
		if len(so.TrustedProxies) == 0 {
			fmt.Fprintln(stdio.Err, "otomo mcp: OTOMO_MCP_TRUSTED_PROXY is unset: X-Forwarded-For is ignored and every caller behind the gateway shares its address for rate limiting")
		}
		g := NewGateway(ctx, so)
		if err := g.Serve(ctx, *serviceAddr, stdio.Err); err != nil {
			fmt.Fprintf(stdio.Err, "otomo mcp: %v\n", err)
			return otomo.ExitUsage
		}
		return otomo.ExitOK
	}
	var client *otomo.Client
	if tok, te := otomo.FindToken(env, *tokenFile); te == nil {
		client = otomo.NewClient(env, tok)
	} else {
		fmt.Fprintf(stdio.Err, "otomo mcp: %s (only local tools will be offered)\nhint: %s\n", te.Message, te.Hint)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	s := New(ctx, Options{Env: env, Client: client, AllowWrites: *allow, Log: stdio.Err, PollInterval: *poll})
	if s.whoErr != nil {
		fmt.Fprintf(stdio.Err, "otomo mcp: %s: %s\n", s.whoErr.Code, otomo.Redact(s.whoErr.Message))
	}
	s.logf("serving %s as role %q, writes %v, %d tools", env.Describe(), s.Role(), *allow, len(s.Tools()))

	if *httpAddr != "" {
		if err := s.ServeHTTP(ctx, *httpAddr, stdio.Err); err != nil {
			fmt.Fprintf(stdio.Err, "otomo mcp: %v\n", err)
			return otomo.ExitUsage
		}
		return otomo.ExitOK
	}
	if err := s.ServeStdio(ctx, stdio.In, stdio.Out); err != nil {
		fmt.Fprintf(stdio.Err, "otomo mcp: %v\n", err)
		return otomo.ExitInternal
	}
	return otomo.ExitOK
}

// ServeHTTP serves the Streamable HTTP transport at /mcp on a loopback address only.
// Each POST carries one JSON-RPC message and is answered with application/json (no
// SSE stream, so progress notifications are not delivered over HTTP). Requests must
// carry the bearer key and, when a browser sends Origin, a loopback origin.
func (s *Server) ServeHTTP(ctx context.Context, addr string, log io.Writer) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--http %q: %v", addr, err)
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("--http must bind a loopback address such as 127.0.0.1:8765, not %q", addr)
	}
	key, keyFile, err := httpKey()
	if err != nil {
		return err
	}
	s.SetRunContext(ctx)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "otomo mcp: listening on http://%s/mcp; send Authorization: Bearer <key>; key file: %s\n", ln.Addr(), keyFile)
	srv := &http.Server{Handler: s.HTTPHandler(key), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// httpKey returns OTOMO_MCP_HTTP_KEY, or a fresh random key written to a 0600 file.
func httpKey() (string, string, error) {
	if k := os.Getenv("OTOMO_MCP_HTTP_KEY"); len(k) >= 16 {
		otomo.RegisterSecret(k)
		return k, "(OTOMO_MCP_HTTP_KEY)", nil
	}
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	key := hex.EncodeToString(b)
	otomo.RegisterSecret(key)
	dir, err := otomo.ConfigDir()
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, "mcp-http.key")
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		return "", "", err
	}
	return key, path, nil
}

// HTTPHandler is the /mcp endpoint.
func (s *Server) HTTPHandler(key string) http.Handler {
	s.outMu.Lock()
	if s.out == nil {
		s.out = io.Discard
	}
	s.outMu.Unlock()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			u, err := url.Parse(o)
			if err != nil || !(u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1") {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "missing or wrong bearer key", http.StatusUnauthorized)
			return
		}
		s.serveMCP(w, r)
	})
}

// serveMCP answers one authenticated request on /mcp: a POST carries one JSON-RPC
// message and is answered with application/json; a GET opens a Server-Sent Events stream
// for the server's own notifications (resource updates, list changes). Callers have
// already authenticated the request.
func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request) {
	{
		if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			s.serveStream(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "GET, POST")
			http.Error(w, "POST (or GET with Accept: text/event-stream)", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, MaxMessage+1))
		if err != nil || len(body) > MaxMessage {
			writeHTTPError(w, http.StatusRequestEntityTooLarge, codeInvalidReq, "message too large")
			return
		}
		// HTTP has no session: a request without per-request _meta is served under
		// the legacy revision. Notifications have no stream here and are dropped.
		s.mu.Lock()
		s.httpLegacy = true
		s.mu.Unlock()
		var m message
		if json.Unmarshal(body, &m) != nil {
			writeHTTPError(w, http.StatusBadRequest, codeParse, "parse error")
			return
		}
		if m.ID == nil {
			s.handleNotification(m)
			w.WriteHeader(http.StatusAccepted)
			return
		}
		res, rerr := s.dispatch(r.Context(), m)
		var msg any
		if rerr != nil {
			msg = map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": rpcError{Code: rerr.Code, Message: otomo.Redact(rerr.Message), Data: rerr.Data}}
		} else {
			msg = map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": res}
		}
		raw, _ := json.Marshal(msg)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(otomo.RedactBytes(raw))
	}
}

// serveStream is the GET half of Streamable HTTP: server-initiated notifications as
// Server-Sent Events until the client goes away. Progress notifications for a tool call
// still travel only on stdio; this stream carries the subscription and list-changed ones.
func (s *Server) serveStream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch, closeStream := s.openStream()
	if ch == nil {
		http.Error(w, "too many open event streams for this credential", http.StatusTooManyRequests)
		return
	}
	defer closeStream()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": otomo mcp event stream\n\n")
	fl.Flush()
	keep := time.NewTicker(25 * time.Second)
	defer keep.Stop()
	// The stream lives only as long as the session behind it: it is re-checked on the
	// poll interval, and when the credential is refused (revoked, expired) or the session
	// is evicted, the client is told and the stream ends rather than going silent.
	recheck := s.opt.PollInterval
	if recheck <= 0 {
		recheck = 30 * time.Second
	}
	rc := time.NewTicker(recheck)
	defer rc.Stop()
	s.mu.Lock()
	done := s.runCtx
	s.mu.Unlock()
	var sessionDone <-chan struct{}
	if done != nil {
		sessionDone = done.Done()
	}
	ended := func(why string) {
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "notifications/message",
			"params": map[string]any{"level": "warning", "logger": "otomo", "data": "session ended: " + why + "; reconnect with a valid credential"}})
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", raw)
		fl.Flush()
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-sessionDone:
			ended("the session was closed")
			return
		case <-rc.C:
			s.refreshWhoami(r.Context(), false)
			if s.authRefused() {
				ended("the credential was revoked or expired")
				if s.onRefused != nil {
					s.onRefused()
				}
				return
			}
		case <-keep.C:
			_, _ = io.WriteString(w, ": keepalive\n\n")
			fl.Flush()
		case raw := <-ch:
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", raw)
			fl.Flush()
		}
	}
}

func writeHTTPError(w http.ResponseWriter, status, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": nil, "error": rpcError{Code: code, Message: msg}})
	_, _ = w.Write(raw)
}

// splitList splits a comma separated environment value, dropping blanks.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
