package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

// Resource subscriptions and list-changed notifications.
//
// A long-lived agent should not poll. The server watches a few resources and tells a
// subscribed client when one changes (notifications/resources/updated), and tells every
// client when the set of tools or resources it would be offered changes
// (notifications/tools/list_changed, notifications/resources/list_changed), for example
// because the owner's role was lowered or the account's scopes were edited.
//
// Watching is by polling the same read the resource serves, every pollInterval, from one
// goroutine that exists only while something is subscribed. A resource's change is the
// hash of its text changing, so nothing here needs a push channel from the services.
//
// Delivery is on the session's channel: stdout over stdio, and the GET /mcp
// Server-Sent Events stream over HTTP (see main.go and service.go). A client that never
// opens the stream simply reads the resources when it likes; subscribing costs nothing
// until something changes.
//
// Which revision: the notifications and the subscribe and unsubscribe methods are the
// ones the 2025-11-25 revision defines. The 2026-07-28 revision is stateless and this
// server serves the same methods and notifications to a client speaking it; if that
// revision moves subscription state into requests, this is the file to change.

const defaultPollInterval = 30 * time.Second

// resourceSource is one subscribable resource.
type resourceSource struct {
	uri   string
	name  string
	title string
	desc  string
	// fetch returns the resource's current text.
	fetch func(ctx context.Context, s *Server) (string, error)
}

// sources are the subscribable resources of this environment, for the credential's role.
//
// EXTENSION POINT, crash groups: new crash groups would be a third source here
// (otomo://env/<name>/crashes/groups), fetched from a dashboard or diagnostics route that
// lists crash groups. No such route exists yet (the dashboard serves overview, services,
// series, logs, audit and game servers; diagnostics upload has no read API), so none is
// registered. When one lands, add a resourceSource whose fetch reads it and whose text is
// stable between polls with no new groups, and add its URI to a read-class entry in the
// scope table. Nothing else needs to change.
func (s *Server) sources() []resourceSource {
	env := s.opt.Env.Name
	if !otomo.RoleAtLeast(s.Role(), "viewer") || s.opt.Client == nil {
		return nil
	}
	return []resourceSource{
		{
			uri: "otomo://env/" + env + "/proposals/pending", name: "proposals-pending",
			title: "Pending change proposals on " + env, desc: "Proposals waiting for an admin to approve or reject; subscribe to be told when the queue changes.",
			fetch: func(ctx context.Context, s *Server) (string, error) { return s.fetchPendingProposals(ctx) },
		},
		{
			uri: "otomo://env/" + env + "/alerts/firing", name: "alerts-firing",
			title: "Firing alerts on " + env, desc: "Prometheus alerts currently firing, from the dashboard overview; subscribe to be told when the set changes.",
			fetch: func(ctx context.Context, s *Server) (string, error) { return s.fetchFiringAlerts(ctx) },
		},
	}
}

func (s *Server) sourceFor(uri string) (resourceSource, bool) {
	for _, src := range s.sources() {
		if src.uri == uri {
			return src, true
		}
	}
	return resourceSource{}, false
}

// fetchPendingProposals reads the pending queue. A service account sees only the channels
// in its scope.
func (s *Server) fetchPendingProposals(ctx context.Context) (string, error) {
	c, ok := s.opt.Registry.Get("config.proposals.list")
	if !ok {
		return "", fmt.Errorf("config.proposals.list is not registered")
	}
	x := &otomo.Exec{Env: s.opt.Env, Client: s.opt.Client, Registry: s.opt.Registry}
	env, e := otomo.Run(ctx, x, otomo.Invocation{Cmd: c, In: otomo.Args{"status": "pending", "limit": int64(50)}, ActingRole: s.Role()})
	if e != nil {
		return "", fmt.Errorf("%s: %s", e.Code, e.Message)
	}
	raw, _ := json.Marshal(env.Result)
	if sc := s.scope(); sc != nil {
		var res struct {
			Proposals []map[string]any `json:"proposals"`
		}
		if json.Unmarshal(raw, &res) == nil {
			kept := []map[string]any{}
			for _, p := range res.Proposals {
				if ch, _ := p["channel"].(string); contains(sc.Channels, ch) {
					kept = append(kept, p)
				}
			}
			raw, _ = json.Marshal(map[string]any{"proposals": kept, "pending_count": len(kept)})
		}
	}
	return string(raw), nil
}

// fetchFiringAlerts reads the firing alerts out of the dashboard overview.
func (s *Server) fetchFiringAlerts(ctx context.Context) (string, error) {
	var overview struct {
		Alerts []json.RawMessage `json:"alerts"`
	}
	if e := s.opt.Client.GetJSON(ctx, "/api/admin/dashboard/overview", nil, &overview); e != nil {
		return "", fmt.Errorf("%s: %s", e.Code, e.Message)
	}
	if overview.Alerts == nil {
		overview.Alerts = []json.RawMessage{}
	}
	raw, _ := json.Marshal(map[string]any{"alerts": overview.Alerts})
	return string(raw), nil
}

// subscribe registers interest in uri and takes the baseline the next change is measured
// against, so the first poll after subscribing does not report a "change".
func (s *Server) subscribe(ctx context.Context, uri string) *rpcError {
	src, ok := s.sourceFor(uri)
	if !ok {
		return &rpcError{Code: codeInvalid, Message: "resource not found or not subscribable: " + uri}
	}
	text, err := src.fetch(ctx, s)
	if err != nil {
		return &rpcError{Code: codeInternal, Message: "cannot read " + uri + ": " + otomo.Redact(err.Error())}
	}
	s.mu.Lock()
	if s.subs == nil {
		s.subs = map[string]string{}
	}
	s.subs[uri] = digest(text)
	s.mu.Unlock()
	s.ensurePoller()
	return nil
}

func (s *Server) unsubscribe(uri string) {
	s.mu.Lock()
	delete(s.subs, uri)
	s.mu.Unlock()
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x", sum[:8])
}

// ensurePoller starts the polling goroutine once, on the server's run context.
func (s *Server) ensurePoller() {
	s.mu.Lock()
	if s.polling || s.runCtx == nil {
		s.mu.Unlock()
		return
	}
	s.polling = true
	ctx := s.runCtx
	s.mu.Unlock()
	interval := s.opt.PollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.pollOnce(ctx)
			}
		}
	}()
}

// pollOnce re-reads the identity (so a role or scope change shows up) and every
// subscribed resource, and sends the notifications for what changed.
func (s *Server) pollOnce(ctx context.Context) {
	s.refreshWhoami(ctx, true)
	s.mu.Lock()
	uris := make([]string, 0, len(s.subs))
	for u := range s.subs {
		uris = append(uris, u)
	}
	s.mu.Unlock()
	sort.Strings(uris)
	for _, uri := range uris {
		src, ok := s.sourceFor(uri)
		if !ok {
			// The credential can no longer read it (role lowered): stop watching.
			s.unsubscribe(uri)
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		text, err := src.fetch(cctx, s)
		cancel()
		if err != nil {
			s.logf("poll %s: %v", uri, err)
			continue
		}
		d := digest(text)
		s.mu.Lock()
		old, still := s.subs[uri]
		if still {
			s.subs[uri] = d
		}
		s.mu.Unlock()
		if still && d != old {
			s.notifyAll("notifications/resources/updated", map[string]any{"uri": uri})
		}
	}
}

// listSignature is a digest of what tools/list and resources/list would offer now.
func (s *Server) listSignature() (tools, resources string) {
	var tn []string
	for _, c := range s.Tools() {
		tn = append(tn, c.ToolName())
	}
	var rn []string
	for _, r := range s.resources() {
		if m, ok := r.(map[string]any); ok {
			if u, ok := m["uri"].(string); ok {
				rn = append(rn, u)
			}
		}
	}
	return digest(strings.Join(tn, ",")), digest(strings.Join(rn, ","))
}

// identityChanged runs after the identity was re-read. When the tools or resources the
// credential is offered changed, it tells the client to list them again.
func (s *Server) identityChanged() {
	tools, res := s.listSignature()
	s.mu.Lock()
	first := s.toolsSig == ""
	toolsChanged, resChanged := !first && tools != s.toolsSig, !first && res != s.resSig
	s.toolsSig, s.resSig = tools, res
	s.mu.Unlock()
	if toolsChanged {
		s.notifyAll("notifications/tools/list_changed", map[string]any{})
	}
	if resChanged {
		s.notifyAll("notifications/resources/list_changed", map[string]any{})
	}
}

// ---------------------------------------------------------------------------
// Fan-out to the session's channels
// ---------------------------------------------------------------------------

// notifyAll sends a server-initiated notification on every channel this session has:
// stdout (stdio) and each open HTTP event stream. Notifications carry no secrets and no
// data beyond a uri.
func (s *Server) notifyAll(method string, params any) {
	raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		return
	}
	raw = otomo.RedactBytes(raw)
	s.outMu.Lock()
	if s.out != nil && s.stdio {
		_, _ = s.out.Write(append(raw, '\n'))
	}
	s.outMu.Unlock()
	s.mu.Lock()
	for ch := range s.streams {
		select {
		case ch <- raw:
		default: // a stalled stream drops events rather than blocking the poller
		}
	}
	s.mu.Unlock()
}

// maxStreams bounds the open event streams of one session.
const maxStreams = 8

// openStream registers an HTTP event stream and returns its channel and a closer, or nil
// when the session already has maxStreams open.
func (s *Server) openStream() (<-chan []byte, func()) {
	ch := make(chan []byte, 32)
	s.mu.Lock()
	if len(s.streams) >= maxStreams {
		s.mu.Unlock()
		return nil, nil
	}
	if s.streams == nil {
		s.streams = map[chan []byte]struct{}{}
	}
	s.streams[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.streams, ch)
		s.mu.Unlock()
	}
}

// resourceInfo lists the subscribable resources in resources/list.
func (s *Server) subscribableResources() []any {
	var out []any
	for _, src := range s.sources() {
		out = append(out, map[string]any{"uri": src.uri, "name": src.name, "title": src.title,
			"description": src.desc, "mimeType": "application/json"})
	}
	return out
}

// readSource serves a subscribable resource's current text.
func (s *Server) readSource(ctx context.Context, uri string) (string, bool, error) {
	if !strings.HasPrefix(uri, "otomo://env/") {
		return "", false, nil
	}
	if _, err := url.Parse(uri); err != nil {
		return "", false, nil
	}
	src, ok := s.sourceFor(uri)
	if !ok {
		return "", false, nil
	}
	text, err := src.fetch(ctx, s)
	return text, true, err
}
