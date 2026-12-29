package otomo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"uuid"
)

// Version is stamped at build time with -X.
var Version = "dev"

const (
	refreshCookieName = "__Host-otomo_refresh"
	maxResponse       = 32 << 20
)

// Client talks to one environment's gateway_dev with one credential.
type Client struct {
	Env   Environment
	Token TokenSource
	HTTP  *http.Client
	Now   func() time.Time

	// tokMu guards Token.Token and Token.Stored: tool calls run concurrently, and an
	// exchange or a refresh replaces the token under them.
	// ForwardIP and ForwardKey, when set, name the real caller on the service-account
	// exchange (the MCP service sets them): admin-auth rate-limits by that address when
	// the key matches its configured trusted key, instead of by the service's own.
	ForwardIP  string
	ForwardKey string

	tokMu  sync.Mutex
	exchMu sync.Mutex
}

// bearer returns the access token to send now.
func (c *Client) bearer() string {
	c.tokMu.Lock()
	defer c.tokMu.Unlock()
	return c.Token.Token
}

// stored returns the stored login, if any.
func (c *Client) stored() *Credential {
	c.tokMu.Lock()
	defer c.tokMu.Unlock()
	return c.Token.Stored
}

// NewClient builds a client with a default timeout.
func NewClient(env Environment, tok TokenSource) *Client {
	return &Client{Env: env, Token: tok, HTTP: &http.Client{Timeout: 60 * time.Second}, Now: time.Now}
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Request is one API call.
type Request struct {
	Method string
	Path   string
	Query  url.Values
	Body   any
	// RawBody, when set, is sent as is (application/octet-stream) instead of Body.
	RawBody []byte
	Headers map[string]string
	// NoAuth sends no Authorization header (login, refresh).
	NoAuth bool
}

// Response is a decoded answer.
type Response struct {
	Status int
	Header http.Header
	Body   json.RawMessage
}

// Do sends one request and maps every failure onto a catalogue error. A stored
// browser-style login whose access token expired is refreshed once, transparently; an
// agent token is never refreshed.
func (c *Client) Do(ctx context.Context, req Request) (*Response, *Error) {
	if !req.NoAuth {
		if e := c.ensureFresh(ctx); e != nil {
			return nil, e
		}
	}
	resp, e := c.send(ctx, req)
	if e != nil && !req.NoAuth && c.Token.ServiceSecret != "" && (e.Code == "token_expired" || e.Code == "auth_failed" || e.Code == "token_revoked" || e.Code == "role_changed") {
		// The access token ran out (or was rejected) between the freshness check and the
		// call: exchange the secret once more and retry. A revoked account fails the
		// exchange itself, with the reason.
		if xe := c.exchange(ctx, true); xe != nil {
			return nil, xe
		}
		return c.send(ctx, req)
	}
	if e != nil && e.Code == "token_expired" && c.stored() != nil && c.stored().RefreshCookie != "" && !req.NoAuth {
		if re := c.refresh(ctx); re != nil {
			return nil, re
		}
		return c.send(ctx, req)
	}
	return resp, e
}

// GetJSON is Do for a GET that decodes into out.
func (c *Client) GetJSON(ctx context.Context, path string, query url.Values, out any) *Error {
	resp, e := c.Do(ctx, Request{Method: http.MethodGet, Path: path, Query: query})
	if e != nil {
		return e
	}
	return decodeInto(resp.Body, out)
}

func decodeInto(raw json.RawMessage, out any) *Error {
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return Fail("internal", "the server's answer was not the expected JSON: %v", err)
	}
	return nil
}

func (c *Client) ensureFresh(ctx context.Context) *Error {
	if c.Token.ServiceSecret != "" {
		return c.exchange(ctx, false)
	}
	tok := c.bearer()
	if tok == "" {
		return Fail("auth_required", "no credentials for environment %s", c.Env.Name)
	}
	claims, ok := PeekClaims(tok)
	if !ok || claims.ExpiresAt == 0 || c.now().Before(claims.Expiry()) {
		return nil
	}
	if st := c.stored(); st != nil && st.RefreshCookie != "" {
		return c.refresh(ctx)
	}
	return expiredError(claims)
}

// refreshMargin is how long before its expiry a service-account access token is replaced.
const refreshMargin = 60 * time.Second

// exchange trades the service-account secret for a short-lived access token when there
// is none, when it is within refreshMargin of expiring, or when force is set. Concurrent
// callers share one exchange. The secret travels only in the Authorization header of
// this one request, to the environment's own admin-auth.
func (c *Client) exchange(ctx context.Context, force bool) *Error {
	c.exchMu.Lock()
	defer c.exchMu.Unlock()
	if !force {
		if tok := c.bearer(); tok != "" {
			if claims, ok := PeekClaims(tok); ok && c.now().Add(refreshMargin).Before(claims.Expiry()) {
				return nil
			}
		}
	}
	resp, e := c.send(ctx, Request{Method: http.MethodPost, Path: "/admin-auth/service-token", NoAuth: true,
		Headers: c.exchangeHeaders()})
	if e != nil {
		if e.ExitCode == ExitAuth {
			e = Fail("auth_failed", "the service account secret was refused by %s", c.Env.Name).
				WithHint(upstreamHints["invalid_service_secret"])
			e.Upstream = nil
		}
		return e
	}
	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if d := decodeInto(resp.Body, &body); d != nil {
		return d
	}
	if body.AccessToken == "" {
		return Fail("internal", "the exchange answer carried no token")
	}
	// No RegisterSecret: an access token is a JWT, which Redact removes by its shape, and
	// registering one per exchange would grow the list for as long as the process runs.
	c.tokMu.Lock()
	c.Token.Token = body.AccessToken
	c.tokMu.Unlock()
	return nil
}

func expiredError(claims TokenClaims) *Error {
	e := Fail("token_expired", "the token expired at %s", claims.Expiry().UTC().Format(time.RFC3339))
	if claims.CLI {
		e.Hint = "Agent tokens cannot be refreshed. Ask the person to mint a new one in the admin UI (account menu, Connect an agent) and update OTOMO_TOKEN. Never ask for a password or a code."
	}
	return e
}

func (c *Client) send(ctx context.Context, req Request) (*Response, *Error) {
	u := c.Env.URL(req.Path)
	if len(req.Query) > 0 {
		u += "?" + req.Query.Encode()
	}
	var body io.Reader
	if req.RawBody != nil {
		body = bytes.NewReader(req.RawBody)
	} else if req.Body != nil {
		raw, err := json.Marshal(req.Body)
		if err != nil {
			return nil, Fail("internal", "cannot encode the request: %v", err)
		}
		body = bytes.NewReader(raw)
	}
	hr, err := http.NewRequestWithContext(ctx, req.Method, u, body)
	if err != nil {
		return nil, Fail("usage", "bad request URL: %v", err)
	}
	hr.Header.Set("Accept", "application/json")
	hr.Header.Set("User-Agent", "otomo-cli/"+Version)
	hr.Header.Set("X-Request-Id", uuid.New().String())
	if req.RawBody != nil {
		hr.Header.Set("Content-Type", "application/octet-stream")
	} else if req.Body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	if !req.NoAuth {
		hr.Header.Set("Authorization", "Bearer "+c.bearer())
	}
	if m, ok := callMetaFrom(ctx); ok {
		// The audit annotations of an MCP tool call. They describe the call; they never
		// authorise it, and the server records them only for an agent token.
		hr.Header.Set(HeaderTool, m.Tool)
		hr.Header.Set(HeaderMCPRequestID, m.RequestID)
		if m.DryRun {
			hr.Header.Set(HeaderDryRun, "true")
		}
	}
	for k, v := range req.Headers {
		hr.Header.Set(k, v)
	}
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(hr)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, Fail("upstream_unavailable", "the request was cancelled")
		}
		return nil, Fail("upstream_unavailable", "cannot reach %s: %v", c.Env.Name, scrubURLError(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return nil, Fail("upstream_unavailable", "the answer from %s was cut off: %v", c.Env.Name, err)
	}
	out := &Response{Status: resp.StatusCode, Header: resp.Header, Body: raw}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if len(bytes.TrimSpace(raw)) == 0 {
			out.Body = json.RawMessage("null")
		} else if !json.Valid(raw) {
			return nil, Fail("upstream_unavailable", "%s answered %d with a body that is not JSON (is base_url the admin UI address?)", c.Env.Name, resp.StatusCode)
		}
		return out, nil
	}
	return nil, statusError(parseUpstream(resp.StatusCode, resp.Header, raw))
}

func parseUpstream(status int, h http.Header, raw []byte) *Upstream {
	up := &Upstream{Status: status, RequestID: h.Get("X-Request-Id")}
	var env struct {
		Error struct {
			Code      string         `json:"code"`
			Message   string         `json:"message"`
			RequestID string         `json:"request_id"`
			Details   map[string]any `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &env) == nil && env.Error.Code != "" {
		up.Code, up.Message, up.Details = env.Error.Code, Redact(env.Error.Message), env.Error.Details
		if env.Error.RequestID != "" {
			up.RequestID = env.Error.RequestID
		}
	}
	return up
}

// scrubURLError drops the URL from a transport error (it may carry a query) and keeps
// the cause.
func scrubURLError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

// loginBody is admin-auth's login / verify / refresh answer.
type loginBody struct {
	AccessToken           string `json:"access_token"`
	ExpiresIn             int64  `json:"expires_in"`
	MFARequired           bool   `json:"mfa_required"`
	MFAEnrollmentRequired bool   `json:"mfa_enrollment_required"`
	MFATicket             string `json:"mfa_ticket"`
	User                  struct {
		ID    string   `json:"id"`
		Name  string   `json:"name"`
		Roles []string `json:"roles"`
	} `json:"user"`
}

func refreshCookieFrom(h http.Header, name string) string {
	for _, line := range h.Values("Set-Cookie") {
		if ck, err := http.ParseSetCookie(line); err == nil && ck.Name == name && ck.Value != "" {
			return ck.Value
		}
	}
	return ""
}

// refresh exchanges the stored refresh cookie for a new access token and saves both.
func (c *Client) refresh(ctx context.Context) *Error {
	st := c.stored()
	resp, e := c.send(ctx, Request{Method: http.MethodPost, Path: "/admin-auth/refresh", NoAuth: true,
		Headers: map[string]string{"Cookie": c.Env.RefreshCookieName() + "=" + st.RefreshCookie}})
	if e != nil {
		if e.ExitCode == ExitAuth {
			e = Fail("token_expired", "the stored login for %s has ended", c.Env.Name).
				WithHint("Run `otomo login --env " + c.Env.Name + "` in your own terminal.")
		}
		return e
	}
	var lb loginBody
	if d := decodeInto(resp.Body, &lb); d != nil {
		return d
	}
	cred := *st
	cred.AccessToken = lb.AccessToken
	cred.ExpiresAt = c.now().Add(time.Duration(lb.ExpiresIn) * time.Second)
	if ck := refreshCookieFrom(resp.Header, c.Env.RefreshCookieName()); ck != "" {
		cred.RefreshCookie = ck
	}
	if lb.User.ID != "" {
		cred.UserID, cred.UserName, cred.Roles = lb.User.ID, lb.User.Name, lb.User.Roles
	}
	RegisterSecret(cred.AccessToken)
	RegisterSecret(cred.RefreshCookie)
	f, err := LoadCreds()
	if err == nil {
		f.Environments[c.Env.Name] = cred
		err = SaveCreds(f)
	}
	if err != nil {
		return Fail("internal", "refreshed, but could not save credentials: %v", err)
	}
	c.tokMu.Lock()
	c.Token.Token, c.Token.Stored = cred.AccessToken, &cred
	c.tokMu.Unlock()
	return nil
}

// Login performs the human password (+TOTP) sign-in and returns the credential. code
// is asked for only when the account has a second factor. It is used only by `otomo
// login`, which refuses to run without a terminal.
func Login(ctx context.Context, env Environment, email, password string, code func() (string, error)) (Credential, *Error) {
	c := NewClient(env, TokenSource{})
	resp, e := c.send(ctx, Request{Method: http.MethodPost, Path: "/admin-auth/login", NoAuth: true,
		Body: map[string]string{"email": email, "password": password}})
	if e != nil {
		return Credential{}, e
	}
	var lb loginBody
	if d := decodeInto(resp.Body, &lb); d != nil {
		return Credential{}, d
	}
	if lb.MFAEnrollmentRequired {
		return Credential{}, Fail("refused_by_policy", "this account must set up two-step sign-in first").
			WithHint("Sign in to the admin UI in a browser once to enroll, then run `otomo login` again.")
	}
	if lb.MFARequired {
		RegisterSecret(lb.MFATicket)
		otp, err := code()
		if err != nil {
			return Credential{}, Fail("usage", "%v", err)
		}
		resp, e = c.send(ctx, Request{Method: http.MethodPost, Path: "/admin-auth/mfa/verify", NoAuth: true,
			Body: map[string]string{"mfa_ticket": lb.MFATicket, "code": strings.TrimSpace(otp)}})
		if e != nil {
			return Credential{}, e
		}
		lb = loginBody{}
		if d := decodeInto(resp.Body, &lb); d != nil {
			return Credential{}, d
		}
	}
	if lb.AccessToken == "" {
		return Credential{}, Fail("internal", "the login answer carried no token")
	}
	cred := Credential{
		BaseURL: env.BaseURL, AccessToken: lb.AccessToken, RefreshCookie: refreshCookieFrom(resp.Header, env.RefreshCookieName()),
		ExpiresAt: time.Now().Add(time.Duration(lb.ExpiresIn) * time.Second),
		UserID:    lb.User.ID, UserName: lb.User.Name, Roles: lb.User.Roles, SavedAt: time.Now().UTC(),
	}
	RegisterSecret(cred.AccessToken)
	RegisterSecret(cred.RefreshCookie)
	return cred, nil
}

// Whoami is admin-auth's /admin-auth/me answer.
type Whoami struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Roles      []string `json:"roles"`
	IsRoot     bool     `json:"is_root"`
	MFAEnabled bool     `json:"mfa_enabled"`
	Token      *struct {
		ID        string    `json:"id"`
		CLI       bool      `json:"cli"`
		Agent     string    `json:"agent"`
		Role      string    `json:"role"`
		ExpiresAt time.Time `json:"expires_at"`
		// ServiceAccount is set when the token came from a service-account exchange.
		ServiceAccount *ServiceAccountInfo `json:"service_account,omitempty"`
	} `json:"token,omitempty"`
}

// ServiceAccountInfo is the service account behind a token, as /admin-auth/me reports it.
type ServiceAccountInfo struct {
	ID        string        `json:"id"`
	Label     string        `json:"label"`
	OwnerID   string        `json:"owner_id"`
	MaxRole   string        `json:"max_role"`
	Scopes    AccountScopes `json:"scopes"`
	ExpiresAt time.Time     `json:"expires_at"`
}

// AccountScopes is a service account's scope: what the MCP server enforces in one place
// (internal/mcp/scope.go) and the admin edge enforces again from the token.
type AccountScopes struct {
	Tools       []string `json:"tools,omitempty"`
	Namespaces  []string `json:"namespaces,omitempty"`
	Channels    []string `json:"channels"`
	ProposeOnly bool     `json:"propose_only"`
}

// Role is the highest role the identity acts with.
func (w Whoami) Role() string { return HighestRole(w.Roles) }

// Whoami asks admin-auth who the token is.
func (c *Client) Whoami(ctx context.Context) (Whoami, *Error) {
	var w Whoami
	e := c.GetJSON(ctx, "/admin-auth/me", nil, &w)
	return w, e
}

var roleRank = map[string]int{"viewer": 1, "live_ops": 2, "admin": 3}

// HighestRole returns the strongest known role, or "".
func HighestRole(roles []string) string {
	best := ""
	for _, r := range roles {
		if roleRank[r] > roleRank[best] {
			best = r
		}
	}
	return best
}

// RoleAtLeast reports whether have meets need.
func RoleAtLeast(have, need string) bool {
	return roleRank[have] >= roleRank[need] && roleRank[need] > 0
}

// ClockSkew estimates the difference between the server's Date header and local time.
func ClockSkew(h http.Header, local time.Time) (time.Duration, bool) {
	d, err := http.ParseTime(h.Get("Date"))
	if err != nil {
		return 0, false
	}
	return local.Sub(d), true
}

// Describe is the human description of where requests go.
func (e Environment) Describe() string {
	return fmt.Sprintf("%s (%s, %s)", e.Name, e.Kind, e.URL(""))
}

func (c *Client) exchangeHeaders() map[string]string {
	h := map[string]string{"Authorization": "Bearer " + c.Token.ServiceSecret}
	if c.ForwardIP != "" && c.ForwardKey != "" {
		h["X-Otomo-Client-Ip"] = c.ForwardIP
		h["X-Otomo-Trusted-Key"] = c.ForwardKey
	}
	return h
}
