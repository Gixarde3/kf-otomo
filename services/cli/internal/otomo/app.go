package otomo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Commands returns every command the CLI and the MCP server share.
func Commands() *Registry {
	var all []*Command
	for _, group := range [][]*Command{
		configCommands(), assetCommands(), releaseCommands(), proposalCommands(), opsCommands(), announcementCommands(),
		readCommands(), privacyCommands(), economyCommands(), purchaseCommands(), authCommands(), envCommands(), metaCommands(), aiCommands(),
	} {
		all = append(all, group...)
	}
	return NewRegistry(all...)
}

// Groups are the top-level nouns, in help order.
var Groups = []struct{ Name, Summary string }{
	{"config", "Namespaces, drafts, versions, releases and proposals"},
	{"ops", "Maintenance windows, the update gate and whether changes have landed"},
	{"announcements", "Write, schedule and remove player announcements"},
	{"patch", "Channel heads and manifests clients download"},
	{"players", "Find a player and see what they did"},
	{"economy", "Balances, journals, store purchases, reconciliation, hooks and replay"},
	{"ai", "AI features: their status and spending, and localization drafts (design/45)"},
	{"gameservers", "Game servers and the release they run"},
	{"services", "Service health"},
	{"audit", "Who did what"},
	{"auth", "Your credentials and agent tokens"},
	{"envs", "Environments this computer knows"},
	{"doctor", "Check connectivity, token, role and clock"},
	{"schema", "Machine-readable description of every command"},
	{"explain", "What an error code means and what to do"},
	{"login", "Sign in as a person (password + code), in your own terminal"},
	{"mcp", "Serve the commands to an agent over the Model Context Protocol"},
}

// Globals are the flags every command takes.
type Globals struct {
	Env       string
	JSON      bool
	DryRun    bool
	Yes       bool
	NoColor   bool
	TokenFile string
	Help      bool
	Timeout   time.Duration
	InputJSON string
}

// GlobalFlags documents the global flags (for help and schema).
var GlobalFlags = []Param{
	{Name: "env", Type: "string", Desc: "Environment to talk to (see `otomo envs`). Required for production."},
	{Name: "json", Type: "boolean", Desc: "Print exactly one JSON object (the documented envelope), including on errors"},
	{Name: "dry-run", Type: "boolean", Desc: "For writes: read what is needed and show what would be sent, change nothing"},
	{Name: "yes", Type: "boolean", Desc: "Confirm destructive or production writes without a prompt (after a person agreed)"},
	{Name: "no-color", Type: "boolean", Desc: "No colour in human output (NO_COLOR is honoured too)"},
	{Name: "token-file", Type: "string", Desc: "Read the token from this file instead of OTOMO_TOKEN"},
	{Name: "timeout", Type: "integer", Desc: "Give up after this many seconds (default 300)"},
	{Name: "input-json", Type: "string", Desc: "All command inputs as one JSON object (or @file.json); flags override it"},
	{Name: "help", Type: "boolean", Desc: "Explain the command in plain words, with examples"},
}

// IO is where a run reads and writes.
type IO struct {
	In       io.Reader
	Out, Err io.Writer
	// TTY says whether a person is at the terminal (prompts allowed).
	TTY bool
}

var stdinReader io.Reader = os.Stdin

func readAllStdin() ([]byte, error) { return io.ReadAll(io.LimitReader(stdinReader, 16<<20)) }

// Main runs the CLI and returns the exit code.
func Main(args []string, stdio IO) int {
	if stdio.In != nil {
		stdinReader = stdio.In
	}
	reg := Commands()
	g, rest, perr := splitGlobals(args)
	out := &printer{io: stdio, json: g.JSON, color: !g.NoColor && os.Getenv("NO_COLOR") == "" && stdio.TTY}
	if perr != nil {
		return out.fail("", nil, perr)
	}
	words, tail := leadingWords(rest)
	if len(words) == 0 {
		if len(tail) == 0 || g.Help {
			out.text(topHelp(reg))
			return ExitOK
		}
		return out.fail("", nil, Fail("usage", "unknown flag %s", tail[0]))
	}
	switch words[0] {
	case "help":
		g.Help = true
		words = words[1:]
		if len(words) == 0 {
			out.text(topHelp(reg))
			return ExitOK
		}
	case "version":
		out.result("version", nil, map[string]any{"version": Version}, false)
		return ExitOK
	case "login":
		return runLogin(stdio, out, g)
	}
	if words[0] == "envs" && len(words) == 1 {
		words = []string{"envs", "list"}
	}
	cmd, extra := reg.Resolve(words)
	if cmd == nil {
		prefix := strings.Join(words, ".")
		if kids := reg.Children(prefix); len(kids) > 0 {
			out.text(groupHelp(prefix, kids))
			if g.Help {
				return ExitOK
			}
			return ExitUsage
		}
		return out.fail("", nil, Fail("usage", "unknown command %q", strings.Join(words, " ")).
			WithHint("Run `otomo --help` for the list, or `otomo schema` for every command as JSON."))
	}
	if g.Help {
		out.text(commandHelp(cmd))
		return ExitOK
	}
	in, uerr := parseParams(cmd, append(extra, tail...), g.InputJSON)
	if uerr != nil {
		return out.fail(cmd.Name, nil, uerr)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	x := &Exec{Registry: reg, Progress: func(done, total float64, msg string) {
		fmt.Fprintf(stdio.Err, "… %s\n", Redact(msg))
	}}
	inv := Invocation{Cmd: cmd, In: in, DryRun: g.DryRun, Confirmed: g.Yes}
	if !cmd.Local {
		env, e := ResolveEnv(g.Env)
		if e != nil {
			return out.fail(cmd.Name, nil, e)
		}
		x.Env = env
		tok, te := FindToken(env, g.TokenFile)
		if te != nil && cmd.AuthOptional {
			tok, te = TokenSource{}, nil
		}
		if te != nil {
			return out.fail(cmd.Name, &env, te)
		}
		x.Client = NewClient(env, tok)
		if c, ok := PeekClaims(tok.Token); ok {
			inv.ActingRole = HighestRole(c.Roles)
		}
	}

	// A person at a terminal may confirm interactively: show the dry run, then ask.
	if !cmd.Local && cmd.Write && !g.DryRun && !g.Yes {
		if ge := Guard(inv, x.Env); ge != nil && ge.Code == "confirmation_required" {
			if !stdio.TTY || g.JSON {
				return out.fail(cmd.Name, &x.Env, ge)
			}
			preview := inv
			preview.DryRun = true
			px := &Exec{Env: x.Env, Client: x.Client, Registry: reg, Progress: x.Progress}
			pres, pe := Run(ctx, px, preview)
			if pe != nil {
				return out.fail(cmd.Name, &x.Env, pe)
			}
			out.result(cmd.Name, &x.Env, pres.Result, true)
			if !confirm(stdio, x.Env, cmd) {
				return out.fail(cmd.Name, &x.Env, Fail("confirmation_required", "not confirmed; nothing was changed"))
			}
			inv.Confirmed = true
		}
	}
	envl, e := Run(ctx, x, inv)
	if e != nil {
		return out.fail(cmd.Name, envl.Env, e)
	}
	out.result(cmd.Name, envl.Env, envl.Result, envl.DryRun)
	return ExitOK
}

func confirm(stdio IO, env Environment, cmd *Command) bool {
	r := bufio.NewReader(stdio.In)
	if env.IsProduction() {
		fmt.Fprintf(stdio.Err, "\n%s will change PRODUCTION (%s). Type the environment name to continue: ", cmd.CLIPath(), env.Name)
		line, _ := r.ReadString('\n')
		return strings.TrimSpace(line) == env.Name
	}
	fmt.Fprintf(stdio.Err, "\n%s on %s cannot easily be undone. Continue? [y/N] ", cmd.CLIPath(), env.Name)
	line, _ := r.ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes"
}

// splitGlobals takes the global flags out of args, wherever they are.
func splitGlobals(args []string) (Globals, []string, *Error) {
	var g Globals
	var rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || a == "-" {
			rest = append(rest, a)
			continue
		}
		takeValue := func() (string, *Error) {
			if hasVal {
				return val, nil
			}
			if i+1 >= len(args) {
				return "", Fail("usage", "--%s needs a value", name)
			}
			i++
			return args[i], nil
		}
		flagBool := func() (bool, *Error) {
			if !hasVal {
				return true, nil
			}
			b, err := strconv.ParseBool(val)
			if err != nil {
				return false, Fail("usage", "--%s=%s is not true or false", name, val)
			}
			return b, nil
		}
		var e *Error
		switch name {
		case "env":
			g.Env, e = takeValue()
		case "token-file", "token_file":
			g.TokenFile, e = takeValue()
		case "input-json", "input_json":
			g.InputJSON, e = takeValue()
		case "timeout":
			var v string
			v, e = takeValue()
			if e == nil {
				n, err := strconv.Atoi(v)
				if err != nil || n <= 0 {
					e = Fail("usage", "--timeout must be a positive number of seconds")
				}
				g.Timeout = time.Duration(n) * time.Second
			}
		case "json":
			g.JSON, e = flagBool()
		case "dry-run", "dry_run":
			g.DryRun, e = flagBool()
		case "yes", "y":
			g.Yes, e = flagBool()
		case "no-color", "no_color":
			g.NoColor, e = flagBool()
		case "help", "h":
			g.Help = true
		default:
			rest = append(rest, a)
		}
		if e != nil {
			return g, nil, e
		}
	}
	return g, rest, nil
}

func leadingWords(args []string) (words, tail []string) {
	for i, a := range args {
		if strings.HasPrefix(a, "-") && a != "-" {
			return args[:i], args[i:]
		}
	}
	return args, nil
}

// parseParams maps positional words and --flags onto the command's params.
func parseParams(c *Command, args []string, inputJSON string) (Args, *Error) {
	in := Args{}
	if inputJSON != "" {
		raw := []byte(inputJSON)
		if strings.HasPrefix(inputJSON, "@") {
			var err error
			if raw, err = os.ReadFile(inputJSON[1:]); err != nil {
				return nil, Fail("usage", "cannot read %s: %v", inputJSON[1:], err)
			}
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&in); err != nil {
			return nil, Fail("usage", "--input-json is not a JSON object: %v", err)
		}
	}
	byName := map[string]Param{}
	var positional []Param
	for _, p := range c.Params {
		byName[p.Name] = p
		byName[strings.ReplaceAll(p.Name, "_", "-")] = p
		if p.Positional > 0 {
			positional = append(positional, p)
		}
	}
	sort.Slice(positional, func(i, j int) bool { return positional[i].Positional < positional[j].Positional })
	pos := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			continue
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			if pos >= len(positional) {
				return nil, Fail("usage", "unexpected argument %q for %s", a, c.CLIPath())
			}
			in[positional[pos].Name] = a
			pos++
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		p, ok := byName[name]
		if !ok {
			return nil, Fail("usage", "%s has no option --%s", c.CLIPath(), name)
		}
		if p.Type == "boolean" {
			if hasVal {
				in[p.Name] = val
			} else {
				in[p.Name] = true
			}
			continue
		}
		if !hasVal {
			if i+1 >= len(args) {
				return nil, Fail("usage", "--%s needs a value", name)
			}
			i++
			val = args[i]
		}
		if p.Type == "array" && !strings.HasPrefix(strings.TrimSpace(val), "[") {
			prev, _ := in[p.Name].([]any)
			for _, part := range splitList(val, p.Items) {
				prev = append(prev, part)
			}
			in[p.Name] = prev
			continue
		}
		if (p.Type == "object" || p.Type == "array") && strings.HasPrefix(val, "@") {
			raw, err := os.ReadFile(val[1:])
			if err != nil {
				return nil, Fail("usage", "cannot read %s: %v", val[1:], err)
			}
			val = string(raw)
		}
		in[p.Name] = val
	}
	return in, nil
}

func splitList(v, items string) []any {
	if items != "string" {
		return []any{v}
	}
	var out []any
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// printer writes results and errors in the chosen format, redacting everything.
type printer struct {
	io    IO
	json  bool
	color bool
}

func (p *printer) write(w io.Writer, s string) {
	_, _ = w.Write(RedactBytes([]byte(s)))
}

func (p *printer) text(s string) { p.write(p.io.Out, s) }

func (p *printer) result(cmd string, env *Environment, res any, dry bool) {
	if p.json {
		raw, _ := json.Marshal(Envelope{OK: true, Command: cmd, Env: env, DryRun: dry, Result: res})
		p.write(p.io.Out, string(raw)+"\n")
		return
	}
	if m, ok := res.(map[string]any); ok && len(m) == 1 {
		if md, ok := m["markdown"].(string); ok {
			p.write(p.io.Out, md)
			return
		}
	}
	var b strings.Builder
	if env != nil {
		b.WriteString(p.paint("1", "env: "+env.Describe()))
		if dry {
			b.WriteString(p.paint("33", "  [dry run: nothing was changed]"))
		}
		b.WriteString("\n")
	}
	renderHuman(&b, res, 0)
	p.write(p.io.Out, b.String())
}

func (p *printer) fail(cmd string, env *Environment, e *Error) int {
	if p.json {
		raw, _ := json.Marshal(Envelope{OK: false, Command: cmd, Env: env, Error: e})
		p.write(p.io.Out, string(raw)+"\n")
		return e.ExitCode
	}
	var b strings.Builder
	if env != nil {
		b.WriteString("env: " + env.Describe() + "\n")
	}
	b.WriteString(p.paint("31", "error ["+e.Code+"]: ") + e.Message + "\n")
	if e.Upstream != nil {
		fmt.Fprintf(&b, "server: HTTP %d %s", e.Upstream.Status, e.Upstream.Code)
		if e.Upstream.RequestID != "" {
			fmt.Fprintf(&b, " (request %s)", e.Upstream.RequestID)
		}
		b.WriteString("\n")
	}
	if e.Hint != "" {
		b.WriteString("hint: " + e.Hint + "\n")
	}
	p.write(p.io.Err, b.String())
	return e.ExitCode
}

func (p *printer) paint(code, s string) string {
	if !p.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// renderHuman prints a JSON-shaped value as indented key: value lines.
func renderHuman(b *strings.Builder, v any, depth int) {
	raw, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(b, "%v\n", v)
		return
	}
	var generic any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&generic)
	renderValue(b, generic, depth)
}

func renderValue(b *strings.Builder, v any, depth int) {
	pad := strings.Repeat("  ", depth)
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) == 0 {
			b.WriteString(pad + "{}\n")
		}
		for _, k := range keys {
			if scalar(t[k]) {
				fmt.Fprintf(b, "%s%s: %s\n", pad, k, scalarString(t[k]))
				continue
			}
			fmt.Fprintf(b, "%s%s:\n", pad, k)
			renderValue(b, t[k], depth+1)
		}
	case []any:
		if len(t) == 0 {
			b.WriteString(pad + "(none)\n")
		}
		for i, item := range t {
			if scalar(item) {
				fmt.Fprintf(b, "%s- %s\n", pad, scalarString(item))
				continue
			}
			fmt.Fprintf(b, "%s- [%d]\n", pad, i)
			renderValue(b, item, depth+1)
		}
	default:
		fmt.Fprintf(b, "%s%s\n", pad, scalarString(v))
	}
}

func scalar(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return false
	}
	return true
}

func scalarString(v any) string {
	switch t := v.(type) {
	case nil:
		return "-"
	case string:
		return t
	default:
		return fmt.Sprint(t)
	}
}
