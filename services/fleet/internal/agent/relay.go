package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/fleet/internal/link"
)

// The region's end of the relay (design/43 §6): the agent long-polls the control plane
// for calls to its Allocator, makes each one, and posts the answer back; and it takes the
// Allocator's callbacks on a local listener and carries each over the link. Both
// directions are checked against the same allow-lists the control plane uses.

// relayPollTimeout bounds one poll: the server holds it RelayHold, plus the round trip.
const relayPollTimeout = link.RelayHold + 15*time.Second

// allocatorCallTimeout bounds one relayed call to the Allocator.
const allocatorCallTimeout = 10 * time.Second

// relayClient is the mTLS client with a timeout long enough for a held poll.
func (a *Agent) relayClient() (*http.Client, error) {
	c, err := a.mtls()
	if err != nil {
		return nil, err
	}
	return &http.Client{Transport: c.Transport, Timeout: relayPollTimeout}, nil
}

// RunRelay polls for the control plane's calls until ctx ends. It does nothing when
// the agent has no Allocator to relay to.
func (a *Agent) RunRelay(ctx context.Context) error {
	if a.cfg.AllocatorURL == "" {
		return nil
	}
	backoff := time.Second
	for ctx.Err() == nil {
		reqs, err := a.pollOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			wait := backoff
			if errors.Is(err, ErrRefused) {
				wait = 5 * time.Minute
			}
			a.cfg.Log.Warn("relay poll failed; retrying", slog.Any("error", err), slog.Duration("in", wait))
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		for _, req := range reqs {
			go a.serveRelayed(ctx, req)
		}
	}
	return nil
}

func (a *Agent) pollOnce(ctx context.Context) ([]link.RelayRequest, error) {
	client, err := a.relayClient()
	if err != nil {
		return nil, err
	}
	var poll link.RelayPoll
	if err := post(ctx, client, a.cfg.ControlURL+"/"+link.Version+"/relay/poll", struct{}{}, &poll); err != nil {
		return nil, err
	}
	return poll.Requests, nil
}

// serveRelayed makes one call against the Allocator and posts its answer. A route that
// is not allow-listed here is refused without being made, whatever the control plane
// sent; an Allocator that cannot be reached is answered 502 allocator_unavailable.
func (a *Agent) serveRelayed(ctx context.Context, req link.RelayRequest) {
	resp := link.RelayResponse{ID: req.ID}
	if !link.Allowed(link.AllocatorRoutes, req.Method, req.Path) {
		resp.Status, resp.Body = http.StatusForbidden, errorJSON("not_relayed", "the region does not relay that route")
	} else {
		resp.Status, resp.Header, resp.Body = a.callAllocator(ctx, req)
	}
	resp.Header = withJSON(resp.Header)
	client, err := a.relayClient()
	if err != nil {
		a.cfg.Log.Warn("cannot answer a relayed call", slog.Any("error", err))
		return
	}
	var ack struct{}
	if err := post(ctx, client, a.cfg.ControlURL+"/"+link.Version+"/relay/respond", resp, &ack); err != nil && ctx.Err() == nil {
		a.cfg.Log.Warn("a relayed call's answer was not delivered", slog.String("path", req.Path), slog.Any("error", err))
	}
}

func (a *Agent) callAllocator(ctx context.Context, req link.RelayRequest) (int, map[string]string, []byte) {
	ctx, cancel := context.WithTimeout(ctx, allocatorCallTimeout)
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, req.Method, a.cfg.AllocatorURL+req.Path, bytes.NewReader(req.Body))
	if err != nil {
		return http.StatusBadRequest, nil, errorJSON("invalid_request", "the relayed call cannot be built")
	}
	for _, k := range link.RelayHeaders {
		if v := req.Header[k]; v != "" {
			hr.Header.Set(k, v)
		}
	}
	res, err := a.local().Do(hr)
	if err != nil {
		return http.StatusBadGateway, nil, errorJSON("allocator_unavailable", "the region's allocator could not be reached")
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, link.MaxRelayBody))
	h := map[string]string{}
	if ct := res.Header.Get("Content-Type"); ct != "" {
		h["Content-Type"] = ct
	}
	return res.StatusCode, h, body
}

// local is the plain client for the region's own services.
func (a *Agent) local() *http.Client {
	return &http.Client{Timeout: a.cfg.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// CallbackHandler takes the region's Allocator's callbacks at /relay/{target}/{path...}
// and carries each to the control plane, answering what the target service answered.
// ALLOCATOR_MATCHMAKER_URL and ALLOCATOR_SESSION_URL point here.
func (a *Agent) CallbackHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/relay/{target}/{path...}", func(w http.ResponseWriter, r *http.Request) {
		target, path := r.PathValue("target"), "/"+r.PathValue("path")
		routes, ok := link.CallbackRoutes[target]
		if !ok || !link.Allowed(routes, r.Method, path) {
			writeJSONError(w, http.StatusForbidden, "not_relayed", "the region does not relay that callback")
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, link.MaxRelayBody))
		if err != nil {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "body_too_large", "the callback body is too large")
			return
		}
		client, err := a.mtls()
		if err != nil {
			writeJSONError(w, http.StatusServiceUnavailable, "link_unavailable", "the link to the control plane is not ready")
			return
		}
		var resp link.RelayResponse
		err = post(r.Context(), client, a.cfg.ControlURL+"/"+link.Version+"/relay/callback", link.CallbackRequest{
			Target: target, Method: r.Method, Path: path, Header: link.CopyRelayHeaders(r.Header), Body: body,
		}, &resp)
		if err != nil {
			// The Allocator retries a callback from its outbox, so an outage here only delays it.
			a.cfg.Log.Warn("a callback could not be relayed", slog.String("target", target), slog.Any("error", err))
			writeJSONError(w, http.StatusBadGateway, "link_unavailable", "the control plane could not be reached")
			return
		}
		if ct := resp.Header["Content-Type"]; ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.WriteHeader(resp.Status)
		_, _ = w.Write(resp.Body)
	})
	return mux
}

// proxies reads the Allocator's registered proxies for the heartbeat, with the matchmaker
// key. Any failure reports none: the heartbeat itself must not fail over it.
func (a *Agent) proxies(ctx context.Context) []link.ProxyStatus {
	if a.cfg.AllocatorURL == "" || a.cfg.AllocatorKey == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, a.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.AllocatorURL+"/internal/proxies", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.AllocatorKey)
	res, err := a.local().Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil
	}
	var body struct {
		Proxies []link.ProxyStatus `json:"proxies"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err != nil {
		return nil
	}
	if len(body.Proxies) > 64 {
		body.Proxies = body.Proxies[:64]
	}
	return body.Proxies
}

func withJSON(h map[string]string) map[string]string {
	if h == nil {
		h = map[string]string{}
	}
	if h["Content-Type"] == "" {
		h["Content-Type"] = "application/json"
	}
	return h
}

func errorJSON(code, msg string) []byte {
	var e link.ErrorBody
	e.Error.Code, e.Error.Message = code, msg
	raw, _ := json.Marshal(e)
	return raw
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(errorJSON(code, msg))
}

// ReadKeyFile reads a service key file's single line ("" for no path).
func ReadKeyFile(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	s, err := readFileTrim(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	return strings.TrimSpace(s), nil
}
