package otomo

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"
)

// tokenInfo describes the credential in use without revealing it.
func tokenInfo(tok TokenSource, now time.Time) map[string]any {
	info := map[string]any{"source": tok.From}
	if c, ok := PeekClaims(tok.Token); ok {
		info["kind"] = "session"
		if c.CLI {
			info["kind"] = "agent"
			info["agent"] = c.Agent
			info["token_id"] = c.ID
		}
		info["role"] = HighestRole(c.Roles)
		info["expires_at"] = c.Expiry().UTC().Format(time.RFC3339)
		info["expires_in_seconds"] = int64(c.Expiry().Sub(now).Seconds())
		info["expired"] = !now.Before(c.Expiry())
	}
	if tok.Stored != nil {
		info["refreshable"] = tok.Stored.RefreshCookie != ""
	}
	return info
}

func authCommands() []*Command {
	return []*Command{
		{
			Name: "auth.status", Summary: "Show which environment, account, role and expiry are in use",
			Help:       "Shows where requests go, which credential is used (never the token itself), whose it is, the role it acts with and when it expires, then asks the server to confirm it.",
			Examples:   []string{"otomo auth status --env staging", "otomo auth status --json"},
			Idempotent: true,
			Run: func(ctx context.Context, x *Exec, _ Args) (any, error) {
				out := map[string]any{"token": tokenInfo(x.Client.Token, time.Now())}
				w, e := x.Client.Whoami(ctx)
				if e != nil {
					return nil, e
				}
				out["user"] = map[string]any{"id": w.ID, "name": w.Name, "roles": w.Roles}
				out["role"] = w.Role()
				out["authenticated"] = true
				if w.Token != nil {
					out["agent"] = w.Token.Agent
					out["expires_at"] = w.Token.ExpiresAt
				}
				return out, nil
			},
		},
		{
			Name: "auth.logout", Summary: "Forget the stored login for an environment",
			Help:     "Ends the stored session on the server and removes it from credentials.json. It does not affect OTOMO_TOKEN or agent tokens; revoke those with `otomo auth tokens revoke`.",
			Examples: []string{"otomo auth logout --env staging"},
			NoMCP:    true, Idempotent: true,
			Run: func(ctx context.Context, x *Exec, _ Args) (any, error) {
				f, err := LoadCreds()
				if err != nil {
					return nil, Fail("internal", "%v", err)
				}
				c, ok := f.Environments[x.Env.Name]
				if !ok {
					return map[string]any{"removed": false}, nil
				}
				if c.RefreshCookie != "" {
					_, _ = x.Client.Do(ctx, Request{Method: http.MethodPost, Path: "/admin-auth/logout", NoAuth: true,
						Headers: map[string]string{"Cookie": x.Env.RefreshCookieName() + "=" + c.RefreshCookie}})
				}
				delete(f.Environments, x.Env.Name)
				if err := SaveCreds(f); err != nil {
					return nil, Fail("internal", "%v", err)
				}
				return map[string]any{"removed": true}, nil
			},
		},
		{
			Name: "auth.tokens.list", Summary: "List agent tokens (yours, or everyone's for an admin)",
			Help:     "Lists agent tokens minted in the admin UI: label, role, status and expiry. Never shows the token itself.",
			Examples: []string{"otomo auth tokens list --env production", "otomo auth tokens list --all --json"},
			MinRole:  "viewer", Idempotent: true,
			RoleFor: func(in Args) string {
				if in.Bool("all", false) {
					return "admin"
				}
				return ""
			},
			Params: []Param{{Name: "all", Type: "boolean", Desc: "Every account's tokens (admin)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				return x.GetRaw(ctx, "/api/admin/auth/cli-tokens", boolQuery("all", in.Bool("all", false)))
			},
		},
		{
			Name: "auth.tokens.revoke", Summary: "Revoke an agent token",
			Help:     "Stops an agent token from working (within about 30 seconds at the gateway). Your own, or anyone's for an admin. An agent may revoke its own token when its work is done.",
			Examples: []string{"otomo auth tokens revoke 0b4f6a9e-... --env production --yes"},
			MinRole:  "viewer", Write: true, Idempotent: true,
			Params: []Param{{Name: "id", Type: "string", Required: true, Positional: 1, Desc: "Token id (from auth tokens list, or token_id in auth status)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				_, err := x.Send(ctx, Request{Method: http.MethodDelete, Path: "/api/admin/auth/cli-tokens/" + url.PathEscape(in.String("id"))}, nil)
				return map[string]any{"revoked": in.String("id")}, err
			},
		},
		{
			Name: "doctor", Summary: "Check connectivity, token, role and clock",
			AuthOptional: true,
			Help:         "Runs the checks you want before blaming anything else: the environment answers, the token is present and unexpired, the server accepts it, which role it acts with, and whether this computer's clock agrees with the server's.",
			Examples:     []string{"otomo doctor --env staging"},
			Idempotent:   true,
			Run: func(ctx context.Context, x *Exec, _ Args) (any, error) {
				checks := []map[string]any{}
				add := func(name string, ok bool, detail string, hint string) {
					c := map[string]any{"check": name, "ok": ok, "detail": Redact(detail)}
					if !ok && hint != "" {
						c["hint"] = hint
					}
					checks = append(checks, c)
				}
				add("environment", true, x.Env.Describe(), "")
				start := time.Now()
				if status, h, err := probe(ctx, x); err != nil {
					add("reachable", false, err.Error(), Catalogue["upstream_unavailable"].Hint)
				} else {
					add("reachable", status < 500, fmt.Sprintf("HTTP %d in %s", status, time.Since(start).Round(time.Millisecond)), Catalogue["upstream_unavailable"].Hint)
					if skew, ok := ClockSkew(h, time.Now()); ok {
						okSkew := skew < 30*time.Second && skew > -30*time.Second
						add("clock", okSkew, "local clock differs from the server by "+skew.Round(time.Second).String(),
							"Tokens are judged by time; fix this computer's clock (enable automatic time).")
					}
				}
				tok := x.Client.Token
				if tok.Token == "" {
					add("token", false, "no token", Catalogue["auth_required"].Hint)
					return map[string]any{"ok": false, "checks": checks}, nil
				}
				info := tokenInfo(tok, time.Now())
				exp, _ := info["expired"].(bool)
				add("token", !exp, "from "+tok.From+", expires "+asString(info["expires_at"]), Catalogue["token_expired"].Hint)
				w, we := x.Client.Whoami(ctx)
				if we != nil {
					add("accepted", false, we.Message, we.Hint)
				} else {
					add("accepted", true, "signed in as "+w.Name, "")
					add("role", true, w.Role(), "")
				}
				ok := true
				for _, c := range checks {
					if c["ok"] != true {
						ok = false
					}
				}
				return map[string]any{"ok": ok, "checks": checks}, nil
			},
		},
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func envCommands() []*Command {
	return []*Command{
		{
			Name: "envs.list", Summary: "List the environments this computer knows",
			Help:     "Shows each environment's name, kind (dev, staging, production) and admin URL from environments.json, plus OTOMO_URL when set, and whether credentials are stored for it. Production is never a default.",
			Examples: []string{"otomo envs", "otomo envs list --json"},
			Local:    true, Idempotent: true,
			Run: func(_ context.Context, _ *Exec, _ Args) (any, error) {
				f, path, err := LoadEnvFile()
				if err != nil {
					return nil, Fail("usage", "%v", err)
				}
				creds, _ := LoadCreds()
				list := []map[string]any{}
				for _, e := range f.Environments {
					_, has := creds.Environments[e.Name]
					list = append(list, map[string]any{"name": e.Name, "kind": e.Kind, "base_url": e.BaseURL,
						"relay_prefix": e.RelayPrefix, "default": e.Name == f.Default, "logged_in": has})
				}
				if u := os.Getenv("OTOMO_URL"); u != "" {
					list = append(list, map[string]any{"name": firstNonEmpty(os.Getenv("OTOMO_ENV"), "env"), "kind": firstNonEmpty(os.Getenv("OTOMO_ENV_KIND"), "production"),
						"base_url": u, "source": "OTOMO_URL"})
				}
				return map[string]any{"file": path, "environments": list}, nil
			},
		},
		{
			Name: "envs.add", Summary: "Add or update an environment",
			Help:     "Saves an environment to environments.json. kind production turns on the production safeguards (explicit --env, confirmation for every write).",
			Examples: []string{"otomo envs add staging --url https://admin.staging.example.com --kind staging --default", "otomo envs add production --url https://admin.example.com --kind production"},
			Local:    true, NoMCP: true, Write: true, Idempotent: true,
			Params: []Param{{Name: "name", Type: "string", Required: true, Positional: 1, Desc: "Short name, for example staging"},
				{Name: "url", Type: "string", Required: true, Desc: "The admin UI address (where /admin/ is served)"},
				{Name: "kind", Type: "string", Required: true, Enum: []string{"dev", "staging", "production"}, Desc: "dev, staging or production"},
				{Name: "relay_prefix", Type: "string", Desc: "Path prefix when one admin UI relays several environments, for example /env/staging"},
				{Name: "default", Type: "boolean", Desc: "Use it when no --env is given (not allowed for production)"}},
			Run: func(_ context.Context, _ *Exec, in Args) (any, error) {
				f, _, err := LoadEnvFile()
				if err != nil {
					return nil, Fail("usage", "%v", err)
				}
				e := Environment{Name: in.String("name"), BaseURL: in.String("url"), Kind: in.String("kind"), RelayPrefix: in.String("relay_prefix")}
				if err := ValidateEnvironment(e); err != nil {
					return nil, Fail("usage", "%v", err)
				}
				if in.Bool("default", false) {
					if e.IsProduction() {
						return nil, Fail("refused_by_policy", "a production environment cannot be the default").WithHint("Pass --env " + e.Name + " each time instead.")
					}
					f.Default = e.Name
				}
				replaced := false
				for i := range f.Environments {
					if f.Environments[i].Name == e.Name {
						f.Environments[i], replaced = e, true
					}
				}
				if !replaced {
					f.Environments = append(f.Environments, e)
				}
				path, err := SaveEnvFile(f)
				if err != nil {
					return nil, Fail("internal", "%v", err)
				}
				return map[string]any{"saved": e.Name, "file": path, "replaced": replaced}, nil
			},
		},
		{
			Name: "envs.remove", Summary: "Remove an environment",
			Help:     "Removes an environment from environments.json and forgets its stored login.",
			Examples: []string{"otomo envs remove old-staging"},
			Local:    true, NoMCP: true, Write: true, Idempotent: true,
			Params: []Param{{Name: "name", Type: "string", Required: true, Positional: 1, Desc: "Environment name"}},
			Run: func(_ context.Context, _ *Exec, in Args) (any, error) {
				f, _, err := LoadEnvFile()
				if err != nil {
					return nil, Fail("usage", "%v", err)
				}
				var keep []Environment
				for _, e := range f.Environments {
					if e.Name != in.String("name") {
						keep = append(keep, e)
					}
				}
				removed := len(keep) != len(f.Environments)
				f.Environments = keep
				if f.Default == in.String("name") {
					f.Default = ""
				}
				if _, err := SaveEnvFile(f); err != nil {
					return nil, Fail("internal", "%v", err)
				}
				if c, err := LoadCreds(); err == nil {
					if _, ok := c.Environments[in.String("name")]; ok {
						delete(c.Environments, in.String("name"))
						_ = SaveCreds(c)
					}
				}
				return map[string]any{"removed": removed}, nil
			},
		},
	}
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}

// probe asks admin-auth's /admin-auth/me with no credential: any answer below 500
// (a 401 is the expected one) proves the gateway and admin-auth are reachable, and its
// Date header measures clock skew.
func probe(ctx context.Context, x *Exec) (int, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, x.Env.URL("/admin-auth/me"), nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("User-Agent", "otomo-cli/"+Version)
	client := x.Client.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s", scrubURLError(err))
	}
	resp.Body.Close()
	return resp.StatusCode, resp.Header, nil
}
