package otomo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// Exec is everything a command's Run gets: the one environment, the client, and the
// switches that came from the caller (CLI flags or MCP arguments).
type Exec struct {
	Env    Environment
	Client *Client
	DryRun bool
	// Progress reports a long wait (ops status --wait); the MCP server turns it into
	// notifications/progress, the CLI into a line on stderr.
	Progress func(done, total float64, msg string)
	Registry *Registry

	mu      sync.Mutex
	planned []PlannedRequest
}

// PlannedRequest is a write a dry run would have sent.
type PlannedRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   string            `json:"query,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    any               `json:"body,omitempty"`
}

// Planned returns the writes recorded during a dry run.
func (x *Exec) Planned() []PlannedRequest {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]PlannedRequest(nil), x.planned...)
}

// Get sends a read and decodes it into out.
func (x *Exec) Get(ctx context.Context, path string, query url.Values, out any) error {
	if e := x.Client.GetJSON(ctx, path, query, out); e != nil {
		return e
	}
	return nil
}

// GetRaw sends a read and returns the body as a generic JSON value.
func (x *Exec) GetRaw(ctx context.Context, path string, query url.Values) (any, error) {
	var v any
	if err := x.Get(ctx, path, query, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// Send sends a write. In a dry run it records the request and returns (nil, nil)
// without contacting the server; reads (GET, and POSTs that change nothing, sent with
// SendRead) still go through so a dry run can show real data.
func (x *Exec) Send(ctx context.Context, req Request, out any) (bool, error) {
	if x.DryRun && req.Method != http.MethodGet {
		p := PlannedRequest{Method: req.Method, Path: req.Path, Body: req.Body, Headers: req.Headers}
		if len(req.Query) > 0 {
			p.Query = req.Query.Encode()
		}
		x.mu.Lock()
		x.planned = append(x.planned, p)
		x.mu.Unlock()
		return false, nil
	}
	return true, x.SendRead(ctx, req, out)
}

// SendRead sends a request that changes nothing on the server (a preview, a
// validation) even in a dry run.
func (x *Exec) SendRead(ctx context.Context, req Request, out any) error {
	resp, e := x.Client.Do(ctx, req)
	if e != nil {
		return e
	}
	if out != nil {
		if d := decodeInto(resp.Body, out); d != nil {
			return d
		}
	}
	return nil
}

func (x *Exec) progress(done, total float64, msg string) {
	if x.Progress != nil {
		x.Progress(done, total, msg)
	}
}

// Envelope is the one JSON object every invocation prints with --json (and every MCP
// tool returns as structuredContent).
type Envelope struct {
	OK      bool         `json:"ok"`
	Command string       `json:"command"`
	Env     *Environment `json:"env,omitempty"`
	DryRun  bool         `json:"dry_run,omitempty"`
	Result  any          `json:"result,omitempty"`
	Error   *Error       `json:"error,omitempty"`
}

// Invocation is a resolved call: a command, its input and the safety switches.
type Invocation struct {
	Cmd    *Command
	In     Args
	DryRun bool
	// Confirmed is true when the caller explicitly agreed (--yes, an interactive
	// answer, or MCP confirm == environment name).
	Confirmed bool
	// ActingRole is the role the credential acts with, when known (MCP whoami, or the
	// token's own claim); "" skips the local role check and leaves it to the server.
	ActingRole string
}

// Guard applies the CLI's own safety rules before anything is sent. The server's role
// checks still apply after it; this only refuses earlier and explains better.
func Guard(inv Invocation, env Environment) *Error {
	c := inv.Cmd
	if c.Local {
		return nil
	}
	need := c.RequiredRole(inv.In)
	if inv.ActingRole != "" && need != "" && !RoleAtLeast(inv.ActingRole, need) {
		return Fail("forbidden", "%s needs the %s role; this token acts as %s", c.CLIPath(), need, inv.ActingRole).
			WithHint("The CLI never escalates. Ask someone with the " + need + " role, or open a proposal for an admin to approve.")
	}
	if !c.Write || inv.DryRun {
		return nil
	}
	if env.IsProduction() && !env.Explicit {
		return Fail("refused_by_policy", "%s writes to production environment %q, which was not named explicitly", c.CLIPath(), env.Name).
			WithHint("Production writes need --env " + env.Name + " on the command line (MCP: start the server with --env " + env.Name + ").")
	}
	if (c.IsDestructive(inv.In) || env.IsProduction()) && !inv.Confirmed {
		why := "is destructive"
		if env.IsProduction() {
			why = "writes to production"
		}
		return Fail("confirmation_required", "%s %s on %s and was not confirmed", c.CLIPath(), why, env.Name)
	}
	return nil
}

// Validate checks an input against the command's params and coerces JSON numbers.
func Validate(c *Command, in Args) *Error {
	known := map[string]Param{}
	for _, p := range c.Params {
		known[p.Name] = p
	}
	for k, v := range in {
		p, ok := known[k]
		if !ok {
			return Fail("usage", "%s has no input %q", c.CLIPath(), k)
		}
		nv, err := coerce(p, v)
		if err != nil {
			return Fail("usage", "%s: %v", k, err)
		}
		in[k] = nv
	}
	for _, p := range c.Params {
		if _, ok := in[p.Name]; !ok {
			if p.Required {
				return Fail("usage", "%s needs %s (%s)", c.CLIPath(), p.Name, p.Desc)
			}
			if p.Default != nil {
				in[p.Name] = p.Default
			}
		}
	}
	return nil
}

func coerce(p Param, v any) (any, error) {
	switch p.Type {
	case "string":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		if len(p.Enum) > 0 && !contains(p.Enum, s) {
			return nil, fmt.Errorf("must be one of %s", strings.Join(p.Enum, ", "))
		}
		return s, nil
	case "integer":
		switch n := v.(type) {
		case float64:
			if n != float64(int64(n)) {
				return nil, fmt.Errorf("must be a whole number")
			}
			return int64(n), nil
		case int64:
			return n, nil
		case int:
			return int64(n), nil
		case json.Number:
			i, err := n.Int64()
			if err != nil {
				return nil, fmt.Errorf("must be a whole number")
			}
			return i, nil
		case string:
			var i int64
			if _, err := fmt.Sscanf(n, "%d", &i); err != nil || fmt.Sprint(i) != strings.TrimSpace(n) {
				return nil, fmt.Errorf("must be a whole number")
			}
			return i, nil
		}
		return nil, fmt.Errorf("must be a whole number")
	case "boolean":
		switch b := v.(type) {
		case bool:
			return b, nil
		case string:
			switch strings.ToLower(b) {
			case "true", "yes", "1", "on":
				return true, nil
			case "false", "no", "0", "off":
				return false, nil
			}
		}
		return nil, fmt.Errorf("must be true or false")
	case "array":
		if s, ok := v.(string); ok {
			var arr []any
			if err := json.Unmarshal([]byte(s), &arr); err == nil {
				return arr, nil
			}
			if p.Items == "string" {
				parts := []any{}
				for _, x := range strings.Split(s, ",") {
					if x = strings.TrimSpace(x); x != "" {
						parts = append(parts, x)
					}
				}
				return parts, nil
			}
			return nil, fmt.Errorf("must be a JSON array")
		}
		if arr, ok := v.([]any); ok {
			return arr, nil
		}
		return nil, fmt.Errorf("must be an array")
	case "object":
		if s, ok := v.(string); ok {
			var obj map[string]any
			if err := json.Unmarshal([]byte(s), &obj); err != nil {
				return nil, fmt.Errorf("must be a JSON object")
			}
			return obj, nil
		}
		if obj, ok := v.(map[string]any); ok {
			return obj, nil
		}
		return nil, fmt.Errorf("must be an object")
	}
	return v, nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// Run executes an invocation against x and builds the envelope.
func Run(ctx context.Context, x *Exec, inv Invocation) (Envelope, *Error) {
	env := Envelope{Command: inv.Cmd.Name, DryRun: inv.DryRun}
	if !inv.Cmd.Local {
		e := x.Env
		env.Env = &e
	}
	if e := Validate(inv.Cmd, inv.In); e != nil {
		env.Error = e
		return env, e
	}
	if e := Guard(inv, x.Env); e != nil {
		env.Error = e
		return env, e
	}
	x.DryRun = inv.DryRun
	res, err := inv.Cmd.Run(ctx, x, inv.In)
	if err != nil {
		e := AsError(err)
		env.Error = e
		return env, e
	}
	if inv.DryRun && inv.Cmd.Write {
		res = map[string]any{"would_send": x.Planned(), "preview": res}
	}
	env.OK = true
	env.Result = res
	return env, nil
}
