package otomo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Economy hooks and replay (design/44): the bindings in force, the audit of their runs, the kill
// switch, and the replay of a draft of the rules and hooks against what the economy recorded.

const economyAdmin = "/api/admin/economy"

// economyNamespaces are the documents the economy reads, which a replay may take from drafts.
var economyNamespaces = []string{"economy.rules", "economy.shop", "economy.gacha", "economy.tasks", "economy.trust", "economy.hooks"}

func economyCommands() []*Command {
	return []*Command{
		readCmd("economy.hooks.list", "Show the economy's hook bindings and their kill switches",
			"Every hook the running release binds: its point, URL, timeout, fail-open or fail-closed choice and match list, and whether it is switched off (and by whom, and why). Read-only.",
			[]string{"otomo economy hooks list --env production"}, nil, fixed(economyAdmin+"/hooks")),
		readCmd("economy.hooks.runs", "Show the audit of hook runs",
			"The newest hook runs, newest first: the hook, point, player, idempotency key, a hash of the request, the decision, what was applied, the latency and any error. Read-only.",
			[]string{"otomo economy hooks runs --hook grant_guard --limit 50"},
			[]Param{{Name: "hook", Type: "string", Desc: "Only this hook"}, {Name: "limit", Type: "integer", Default: int64(100), Desc: "How many (at most 500)"}},
			fixed(economyAdmin+"/hooks/runs"), "hook", "limit"),
		{
			Name: "economy.hooks.switch", Summary: "Switch one economy hook off, or back on, without a release",
			Help: "The kill switch. A switched-off hook is not called: the operation proceeds as if the hook had allowed. It takes effect on every copy of the economy within seconds and needs a reason, which the audit keeps. Switching back on is the same command with --disabled=false.",
			Examples: []string{
				"otomo economy hooks switch grant_guard --disabled --reason 'studio service down' --env production --yes",
				"otomo economy hooks switch grant_guard --disabled=false --reason 'service back' --env production --yes"},
			MinRole: "live_ops", Write: true, Idempotent: true,
			Params: []Param{
				{Name: "hook", Type: "string", Required: true, Positional: 1, Desc: "The hook's name, as economy.hooks binds it"},
				{Name: "disabled", Type: "boolean", Required: true, Desc: "true switches it off, false back on"},
				{Name: "reason", Type: "string", Required: true, Desc: "Why (kept in the audit; at most 280 characters)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				var out any
				sent, err := x.Send(ctx, Request{Method: http.MethodPut,
					Path: economyAdmin + "/hooks/" + url.PathEscape(in.String("hook")) + "/switch",
					Body: map[string]any{"disabled": in.Bool("disabled", true), "reason": in.String("reason")}}, &out)
				if err != nil || !sent {
					return nil, err
				}
				return out, nil
			},
		},
		{
			Name: "economy.replay", Summary: "Replay draft economy rules and hooks against recorded facts",
			Help: "Takes the drafts of the economy namespaces you name (the others as running now), runs them and the running rules over the fact reports, grants and match reports the economy recorded in the window, and shows the totals per currency, item and track that each would have moved, and the difference. Nothing is written and no hook is called: a hook's recorded decision for the same record is applied, any other hook is treated as allowing. Ceilings and budgets are not applied. A draft the economy would refuse to load answers its problems. Without --detail it answers totals only.",
			Examples: []string{
				"otomo economy replay --namespaces economy.tasks,economy.hooks --env staging",
				"otomo economy replay --namespaces economy.rules --since 2026-11-20T00:00:00Z --detail --json"},
			MinRole: "viewer", Idempotent: true,
			Params: []Param{
				{Name: "namespaces", Type: "array", Items: "string", Required: true, Desc: "Economy namespaces whose drafts to replay (" + strings.Join(economyNamespaces, ", ") + ")"},
				{Name: "since", Type: "string", Format: "date-time", Desc: "Start of the window (RFC 3339; default 7 days ago, at most 30)"},
				{Name: "limit", Type: "integer", Desc: "Records read per kind, newest first (default 1000, at most 10000)"},
				{Name: "detail", Type: "boolean", Desc: "Also list the records whose outcome differs (names players; staff only)"},
				{Name: "player_id", Type: "string", Desc: "Only this player (needs --detail)"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				draft := map[string]json.RawMessage{}
				for _, ns := range argList(in, "namespaces") {
					known := false
					for _, e := range economyNamespaces {
						known = known || e == ns
					}
					if !known {
						return nil, Fail("usage", "%s is not an economy namespace (%s)", ns, strings.Join(economyNamespaces, ", "))
					}
					d, err := getDraft(ctx, x, ns)
					if err != nil {
						return nil, err
					}
					raw, err := json.Marshal(d.Document)
					if err != nil {
						return nil, err
					}
					draft[ns] = raw
				}
				if len(draft) == 0 {
					return nil, Fail("usage", "name at least one namespace with --namespaces")
				}
				body := map[string]any{"draft": draft}
				if s := in.String("since"); s != "" {
					if _, err := time.Parse(time.RFC3339, s); err != nil {
						return nil, Fail("usage", "since must be RFC 3339 like 2026-11-20T00:00:00Z")
					}
					body["since"] = s
				}
				if in.Has("limit") {
					body["limit"] = in.Int("limit", 0)
				}
				path := economyAdmin + "/replay/summary"
				if in.Bool("detail", false) {
					path = economyAdmin + "/replay"
					if p := in.String("player_id"); p != "" {
						body["player_id"] = p
					}
				} else if in.String("player_id") != "" {
					return nil, Fail("usage", "--player-id needs --detail")
				}
				var out any
				if err := x.SendRead(ctx, Request{Method: http.MethodPost, Path: path, Body: body}, &out); err != nil {
					return nil, err
				}
				return out, nil
			},
		},
	}
}

// argList reads a list argument given as a list or as one comma-separated string.
func argList(in Args, k string) []string {
	var out []string
	switch v := in[k].(type) {
	case []string:
		out = v
	case []any:
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	case string:
		out = strings.Split(v, ",")
	}
	var clean []string
	for _, s := range out {
		if s = strings.TrimSpace(s); s != "" {
			clean = append(clean, s)
		}
	}
	return clean
}
