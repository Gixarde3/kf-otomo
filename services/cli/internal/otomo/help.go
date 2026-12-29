package otomo

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

func topHelp(reg *Registry) string {
	var b strings.Builder
	b.WriteString(`otomo — run your otomo game backend from the command line, or let an agent do it.

Everything the admin website does for staff: change game config and release it,
put up maintenance, post announcements, look up players, check what is running.
Your role (viewer, live_ops, admin) decides what you may do, exactly as on the website.

Usage:
  otomo <area> <action> [arguments] [--env NAME] [--json] [--dry-run] [--yes]

Areas:
`)
	for _, g := range Groups {
		fmt.Fprintf(&b, "  %-14s %s\n", g.Name, g.Summary)
	}
	b.WriteString(`
Getting started:
  otomo envs add staging --url https://admin.staging.example.com --kind staging --default
  otomo login --env staging              # a person, in their own terminal
  otomo doctor --env staging
  otomo config namespaces list --env staging

For an agent: a person mints a token in the admin website (account menu,
"Connect an agent") and sets OTOMO_TOKEN; the agent never sees a password.
  otomo schema                           # every command as JSON Schema
  otomo mcp --env staging                # serve them over MCP

Global flags:
`)
	for _, f := range GlobalFlags {
		fmt.Fprintf(&b, "  --%-12s %s\n", f.Name, f.Desc)
	}
	b.WriteString(`
Exit codes: 0 ok, 2 usage, 3 auth, 4 forbidden by role, 5 not found, 6 conflict,
7 environment unavailable, 8 refused by a safety rule. ` + "`otomo explain <code>`" + ` says more.

Help on anything: otomo <area> --help, otomo <area> <action> --help
`)
	return b.String()
}

func groupHelp(prefix string, kids []*Command) string {
	var b strings.Builder
	fmt.Fprintf(&b, "otomo %s — commands:\n\n", strings.ReplaceAll(prefix, ".", " "))
	for _, c := range kids {
		role := c.MinRole
		if role == "" {
			role = "-"
		}
		fmt.Fprintf(&b, "  %-34s %-9s %s\n", c.CLIPath(), role, c.Summary)
	}
	b.WriteString("\nThe middle column is the lowest role that may run it. Add --help to any of them.\n")
	return b.String()
}

func commandHelp(c *Command) string {
	var b strings.Builder
	fmt.Fprintf(&b, "otomo %s — %s\n\n%s\n\n", c.CLIPath(), c.Summary, wrap(c.Help, 78))
	usage := "otomo " + c.CLIPath()
	var pos []Param
	for _, p := range c.Params {
		if p.Positional > 0 {
			pos = append(pos, p)
		}
	}
	sort.Slice(pos, func(i, j int) bool { return pos[i].Positional < pos[j].Positional })
	for _, p := range pos {
		usage += " <" + p.Name + ">"
	}
	if len(c.Params) > len(pos) {
		usage += " [options]"
	}
	fmt.Fprintf(&b, "Usage:\n  %s\n", usage)
	if len(c.Params) > 0 {
		b.WriteString("\nOptions:\n")
		for _, p := range c.Params {
			name := "--" + strings.ReplaceAll(p.Name, "_", "-")
			if p.Positional > 0 {
				name = "<" + p.Name + ">"
			}
			extra := []string{p.Type}
			if p.Required {
				extra = append(extra, "required")
			}
			if len(p.Enum) > 0 {
				extra = append(extra, "one of "+strings.Join(p.Enum, "|"))
			}
			if p.Default != nil {
				extra = append(extra, fmt.Sprintf("default %v", p.Default))
			}
			fmt.Fprintf(&b, "  %-22s %s (%s)\n", name, p.Desc, strings.Join(extra, ", "))
		}
	}
	b.WriteString("\n")
	if c.MinRole != "" {
		fmt.Fprintf(&b, "Needs role: %s", c.MinRole)
		if c.RoleFor != nil {
			b.WriteString(" (more for some inputs, e.g. admin for live)")
		}
		b.WriteString("\n")
	}
	switch {
	case c.Destructive:
		b.WriteString("Changes: yes — destructive, always asks for confirmation (--yes)\n")
	case c.DestructiveIf != nil:
		b.WriteString("Changes: yes — some inputs are destructive and ask for confirmation\n")
	case c.Write:
		b.WriteString("Changes: yes — try --dry-run first; production asks for confirmation\n")
	default:
		b.WriteString("Changes: nothing (read-only)\n")
	}
	if len(c.Examples) > 0 {
		b.WriteString("\nExamples:\n")
		for _, e := range c.Examples {
			fmt.Fprintf(&b, "  %s\n", e)
		}
	}
	return b.String()
}

func wrap(s string, width int) string {
	var out, line strings.Builder
	for _, w := range strings.Fields(s) {
		if line.Len() > 0 && line.Len()+1+len(w) > width {
			out.WriteString(line.String() + "\n")
			line.Reset()
		}
		if line.Len() > 0 {
			line.WriteString(" ")
		}
		line.WriteString(w)
	}
	out.WriteString(line.String())
	return out.String()
}

// SchemaDocument is what `otomo schema` prints.
func SchemaDocument(reg *Registry) map[string]any {
	cmds := []any{}
	for _, c := range reg.All() {
		cmds = append(cmds, c.Describe())
	}
	errs := []any{}
	for _, code := range CatalogueCodes() {
		errs = append(errs, Catalogue[code])
	}
	globals := map[string]any{}
	for _, f := range GlobalFlags {
		globals[f.Name] = paramSchema(f)
	}
	return map[string]any{
		"$schema":      "https://json-schema.org/draft/2020-12/schema",
		"format":       "otomo-cli-schema/1",
		"version":      Version,
		"global_flags": globals,
		"envelope":     "Every --json invocation prints exactly one object: {ok, command, env, dry_run, result} or {ok:false, command, env, error:{code, message, hint, exit_code, upstream}}.",
		"exit_codes": map[string]int{"ok": ExitOK, "internal": ExitInternal, "usage": ExitUsage, "auth": ExitAuth,
			"forbidden": ExitForbidden, "not_found": ExitNotFound, "conflict": ExitConflict,
			"upstream_unavailable": ExitUnavailable, "refused_by_policy": ExitPolicy},
		"roles":    []string{"viewer", "live_ops", "admin"},
		"errors":   errs,
		"commands": cmds,
	}
}

func metaCommands() []*Command {
	return []*Command{
		{
			Name: "schema", Summary: "Print every command as JSON Schema (inputs, outputs, role, safety)",
			Help:     "Prints a machine-readable description of every command: input and output JSON Schemas, the role it needs, whether it writes, is destructive or idempotent, and an example. Give a command's words to print just that one.",
			Examples: []string{"otomo schema > otomo-schema.json", "otomo schema config releases publish"},
			Local:    true, Idempotent: true,
			Params: []Param{{Name: "command", Type: "array", Items: "string", Desc: "Words of one command, for example config releases publish"}},
			Run: func(_ context.Context, x *Exec, in Args) (any, error) {
				reg := x.Registry
				words := stringList(in["command"])
				if len(words) == 0 {
					return SchemaDocument(reg), nil
				}
				c, rest := reg.Resolve(words)
				if c == nil || len(rest) > 0 {
					return nil, Fail("usage", "no command %q", strings.Join(words, " "))
				}
				return c.Describe(), nil
			},
		},
		{
			Name: "explain", Summary: "Explain an error code and what to do about it",
			Help:     "Every error the CLI prints has a code. This says what it means and the next step. With no code it lists them all.",
			Examples: []string{"otomo explain token_expired", "otomo explain"},
			Local:    true, Idempotent: true,
			Params: []Param{{Name: "code", Type: "string", Positional: 1, Desc: "Error code, for example forbidden"}},
			Run: func(_ context.Context, _ *Exec, in Args) (any, error) {
				code := in.String("code")
				if code == "" {
					all := []any{}
					for _, k := range CatalogueCodes() {
						all = append(all, Catalogue[k])
					}
					return map[string]any{"errors": all}, nil
				}
				c, ok := Catalogue[code]
				if !ok {
					return nil, Fail("usage", "unknown error code %q", code).WithHint("Run `otomo explain` to list every code.")
				}
				return c, nil
			},
		},
		{
			Name: "agents-md", Summary: "Print an AGENTS.md section to paste into your game's repository",
			Help:     "Prints the snippet that tells a coding agent how to use otomo safely: where its token comes from, read before write, dry run, confirm production with a person.",
			Examples: []string{"otomo agents-md >> AGENTS.md"},
			Local:    true, Idempotent: true,
			Run: func(_ context.Context, _ *Exec, _ Args) (any, error) {
				return map[string]any{"markdown": AgentsSnippet}, nil
			},
		},
	}
}
