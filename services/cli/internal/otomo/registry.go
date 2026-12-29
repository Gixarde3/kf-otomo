package otomo

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Param is one input of a command. The same definition drives the CLI flags, `otomo
// schema` and the MCP tool's inputSchema, so the three can never disagree.
type Param struct {
	Name       string   // snake_case; the flag is --name or --kebab-name
	Type       string   // string | integer | number | boolean | object | array
	Items      string   // element type for an array
	Desc       string   // plain language
	Required   bool     //
	Positional int      // 1-based position on the command line; 0 = flag only
	Enum       []string //
	Default    any      //
	Format     string   // e.g. date-time
}

// Command is one resource-oriented action.
type Command struct {
	Name     string // dotted: "config.releases.publish"
	Summary  string // one line
	Help     string // a paragraph for a non-engineer
	Examples []string
	// MinRole is the lowest staff role that may run the command at all (viewer,
	// live_ops, admin); "" for local commands. RoleFor may raise it for some inputs.
	MinRole string
	RoleFor func(in Args) string
	// Write marks a command that changes state on the server. Destructive marks one
	// whose effect is hard to undo or reaches players at once; it always asks for
	// confirmation. Idempotent: repeating it with the same input changes nothing more.
	Write       bool
	Destructive bool
	Idempotent  bool
	// Local commands need no environment and no network.
	Local bool
	// NoMCP keeps a command out of the MCP server (login, mcp itself).
	NoMCP bool
	// AuthOptional commands run without a credential (doctor reports its absence).
	AuthOptional bool
	// DestructiveIf marks only some inputs destructive (e.g. maintenance mode hard).
	DestructiveIf func(in Args) bool
	Params        []Param
	Output        map[string]any // JSON Schema of the result
	Example       map[string]any // an example input
	Run           func(ctx context.Context, x *Exec, in Args) (any, error)
}

// CLIPath is the words a person types: "config releases publish".
func (c *Command) CLIPath() string { return strings.ReplaceAll(c.Name, ".", " ") }

// ToolName is the MCP tool name: "config_releases_publish".
func (c *Command) ToolName() string {
	return strings.ReplaceAll(strings.ReplaceAll(c.Name, ".", "_"), "-", "_")
}

// RequiredRole is the role a given input needs.
func (c *Command) RequiredRole(in Args) string {
	if c.RoleFor != nil {
		if r := c.RoleFor(in); r != "" {
			return r
		}
	}
	return c.MinRole
}

// IsDestructive reports whether this input is destructive.
func (c *Command) IsDestructive(in Args) bool {
	return c.Destructive || (c.DestructiveIf != nil && c.DestructiveIf(in))
}

// Args is a command's decoded input.
type Args map[string]any

// String returns a string argument or "".
func (a Args) String(k string) string {
	switch v := a[k].(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	case float64:
		return fmt.Sprintf("%g", v)
	case int64:
		return fmt.Sprintf("%d", v)
	}
	return ""
}

// Int returns an integer argument, or def.
func (a Args) Int(k string, def int64) int64 {
	switch v := a[k].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
	}
	return def
}

// Bool returns a boolean argument, or def.
func (a Args) Bool(k string, def bool) bool {
	if v, ok := a[k].(bool); ok {
		return v
	}
	return def
}

// Has reports whether k was given.
func (a Args) Has(k string) bool { _, ok := a[k]; return ok }

// Registry holds every command.
type Registry struct {
	cmds  []*Command
	index map[string]*Command
}

// NewRegistry builds a registry, refusing duplicate names.
func NewRegistry(cmds ...*Command) *Registry {
	r := &Registry{index: map[string]*Command{}}
	for _, c := range cmds {
		if _, dup := r.index[c.Name]; dup {
			panic("duplicate command " + c.Name)
		}
		r.index[c.Name] = c
		r.cmds = append(r.cmds, c)
	}
	sort.Slice(r.cmds, func(i, j int) bool { return r.cmds[i].Name < r.cmds[j].Name })
	return r
}

// All returns commands in name order.
func (r *Registry) All() []*Command { return r.cmds }

// Get returns one command by dotted name.
func (r *Registry) Get(name string) (*Command, bool) { c, ok := r.index[name]; return c, ok }

// ByTool returns one command by MCP tool name.
func (r *Registry) ByTool(tool string) (*Command, bool) {
	for _, c := range r.cmds {
		if c.ToolName() == tool {
			return c, true
		}
	}
	return nil, false
}

// Resolve finds the longest command whose words prefix words, and returns the rest.
func (r *Registry) Resolve(words []string) (*Command, []string) {
	for n := len(words); n > 0; n-- {
		if c, ok := r.index[strings.Join(words[:n], ".")]; ok {
			return c, words[n:]
		}
	}
	return nil, words
}

// Children lists the commands under a group prefix ("config.releases").
func (r *Registry) Children(prefix string) []*Command {
	var out []*Command
	for _, c := range r.cmds {
		if prefix == "" || strings.HasPrefix(c.Name, prefix+".") {
			out = append(out, c)
		}
	}
	return out
}

// InputSchema is the JSON Schema (2020-12) of a command's input.
func (c *Command) InputSchema() map[string]any {
	props := map[string]any{}
	required := []string{}
	for _, p := range c.Params {
		props[p.Name] = paramSchema(p)
		if p.Required {
			required = append(required, p.Name)
		}
	}
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func paramSchema(p Param) map[string]any {
	s := map[string]any{"description": p.Desc}
	if p.Type != "" && p.Type != "any" {
		s["type"] = p.Type
	}
	if p.Type == "array" {
		item := map[string]any{}
		if p.Items != "" {
			item["type"] = p.Items
		}
		s["items"] = item
	}
	if len(p.Enum) > 0 {
		s["enum"] = p.Enum
	}
	if p.Default != nil {
		s["default"] = p.Default
	}
	if p.Format != "" {
		s["format"] = p.Format
	}
	return s
}

// OutputSchema is the JSON Schema of the result envelope, with the command's result.
func (c *Command) OutputSchema() map[string]any {
	result := c.Output
	if result == nil {
		result = map[string]any{"type": "object"}
	}
	return map[string]any{
		"type":     "object",
		"required": []string{"ok", "command"},
		"properties": map[string]any{
			"ok":      map[string]any{"type": "boolean"},
			"command": map[string]any{"type": "string", "const": c.Name},
			"env":     envSchema,
			"dry_run": map[string]any{"type": "boolean"},
			"result":  result,
			"error":   errorSchema,
		},
	}
}

var envSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"name":         map[string]any{"type": "string"},
		"kind":         map[string]any{"type": "string", "enum": []string{"dev", "staging", "production"}},
		"base_url":     map[string]any{"type": "string"},
		"relay_prefix": map[string]any{"type": "string"},
		"explicit":     map[string]any{"type": "boolean"},
	},
}

var errorSchema = map[string]any{
	"type":     "object",
	"required": []string{"code", "message", "hint", "exit_code"},
	"properties": map[string]any{
		"code":      map[string]any{"type": "string"},
		"message":   map[string]any{"type": "string"},
		"hint":      map[string]any{"type": "string"},
		"exit_code": map[string]any{"type": "integer"},
		"upstream":  map[string]any{"type": "object"},
	},
}

// Describe is the machine-readable description `otomo schema` prints for one command.
func (c *Command) Describe() map[string]any {
	d := map[string]any{
		"name":          c.Name,
		"cli":           "otomo " + c.CLIPath(),
		"tool":          c.ToolName(),
		"summary":       c.Summary,
		"description":   c.Help,
		"required_role": c.MinRole,
		"write":         c.Write,
		"destructive":   c.Destructive,
		"idempotent":    c.Idempotent,
		"local":         c.Local,
		"mcp":           !c.NoMCP,
		"input":         c.InputSchema(),
		"output":        c.OutputSchema(),
		"examples":      c.Examples,
	}
	if c.DestructiveIf != nil {
		d["destructive_for_some_inputs"] = true
	}
	if c.RoleFor != nil {
		d["role_depends_on_input"] = true
	}
	if c.Example != nil {
		d["example_input"] = c.Example
	}
	return d
}
