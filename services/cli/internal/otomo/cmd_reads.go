package otomo

import (
	"context"
	"encoding/json"
	"net/url"
	"strconv"
)

func remarshal(in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// queryFrom copies the named string/integer inputs into a query.
func queryFrom(in Args, keys ...string) url.Values {
	q := url.Values{}
	for _, k := range keys {
		if !in.Has(k) {
			continue
		}
		switch v := in[k].(type) {
		case int64:
			q.Set(k, strconv.FormatInt(v, 10))
		default:
			if s := in.String(k); s != "" {
				q.Set(k, s)
			}
		}
	}
	return q
}

// readCmd is a viewer read of one path.
func readCmd(name, summary, help string, examples []string, params []Param, path func(Args) string, query ...string) *Command {
	return &Command{
		Name: name, Summary: summary, Help: help, Examples: examples,
		MinRole: "viewer", Idempotent: true, Params: params,
		Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
			return x.GetRaw(ctx, path(in), queryFrom(in, query...))
		},
	}
}

func fixed(p string) func(Args) string { return func(Args) string { return p } }

func readCommands() []*Command {
	pPlayer := Param{Name: "player_id", Type: "string", Required: true, Positional: 1, Desc: "Player id"}
	pLimit := func(def int64) Param { return Param{Name: "limit", Type: "integer", Default: def, Desc: "How many"} }
	pCursor := Param{Name: "cursor", Type: "string", Desc: "Paging cursor from the previous answer's next_cursor"}
	return []*Command{
		{
			Name: "patch.channels", Summary: "Show each channel's head release",
			Help:     "For dev, staging and live: the head release id, when and by whom it was published, and its message. This is what the game's patch check sees.",
			Examples: []string{"otomo patch channels --env production"},
			MinRole:  "viewer", Idempotent: true,
			Run: func(ctx context.Context, x *Exec, _ Args) (any, error) {
				out := []map[string]any{}
				for _, ch := range channels {
					head, id, err := channelHead(ctx, x, ch)
					if err != nil {
						return nil, err
					}
					row := map[string]any{"channel": ch, "head_release_id": id}
					if head != nil {
						row["message"], row["created_at"], row["created_by"], row["min_client_version"] = head.Message, head.CreatedAt, head.CreatedBy, head.MinClientVersion
					}
					out = append(out, row)
				}
				return map[string]any{"channels": out}, nil
			},
		},
		{
			Name: "patch.manifests", Summary: "Show the client and server manifests of a channel's head",
			Help:     "The manifest lists each namespace version and content pack in the release clients download.",
			Examples: []string{"otomo patch manifests --channel live --json"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{pChannel(true)},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				p, err := releaseHistory(ctx, x, in.String("channel"), 0, 1)
				if err != nil {
					return nil, err
				}
				var raw struct {
					Releases []map[string]any `json:"releases"`
				}
				if p.HeadReleaseID == 0 {
					return map[string]any{"channel": in.String("channel"), "head_release_id": 0}, nil
				}
				if err := x.Get(ctx, releasesPath(in.String("channel")), url.Values{"before": {strconv.FormatInt(p.HeadReleaseID+1, 10)}, "limit": {"1"}, "include": {"manifests"}}, &raw); err != nil {
					return nil, err
				}
				if len(raw.Releases) == 0 {
					return nil, Fail("not_found", "head release %d not found", p.HeadReleaseID)
				}
				r := raw.Releases[0]
				return map[string]any{"channel": in.String("channel"), "head_release_id": p.HeadReleaseID, "manifest": r["manifest"], "server_manifest": r["server_manifest"]}, nil
			},
		},
		readCmd("patch.curation", "Show the curated-list rules' status", "Shows whether Patch has loaded the curation rules and when.",
			[]string{"otomo patch curation"}, nil, fixed("/api/admin/patch/curation")),
		readCmd("players.list", "Search players", "Lists players, optionally matching a name or id fragment and an online status.",
			[]string{"otomo players list --q alice --limit 20"},
			[]Param{{Name: "q", Type: "string", Desc: "Name or id fragment"}, {Name: "status", Type: "string", Desc: "online, offline or in_match"}, pCursor, pLimit(50)},
			fixed("/api/admin/session/players"), "q", "status", "cursor", "limit"),
		readCmd("players.get", "Show one player", "Profile, presence and party of one player.",
			[]string{"otomo players get 2f1c..."}, []Param{pPlayer},
			func(in Args) string { return "/api/admin/session/players/" + url.PathEscape(in.String("player_id")) }),
		readCmd("players.timeline", "Show a player's recent events", "Sign-ins, matches and party changes, newest first.",
			[]string{"otomo players timeline 2f1c... --limit 50"}, []Param{pPlayer, pCursor, pLimit(50)},
			func(in Args) string {
				return "/api/admin/session/players/" + url.PathEscape(in.String("player_id")) + "/timeline"
			}, "cursor", "limit"),
		readCmd("economy.reconciliation", "Check balances against the journal", "Lists accounts whose cached balance disagrees with their journal. Empty is healthy. Read-only.",
			[]string{"otomo economy reconciliation --env production"}, nil, fixed("/api/admin/economy/reconciliation")),
		readCmd("economy.player", "Show a player's wallets and entitlements", "Balances per currency and owned entitlements. Read-only.",
			[]string{"otomo economy player 2f1c..."}, []Param{pPlayer},
			func(in Args) string { return "/api/admin/economy/players/" + url.PathEscape(in.String("player_id")) }),
		readCmd("economy.ledger", "Show a player's money journal", "The newest journal rows of a player's accounts. Read-only; there is no grant command in the CLI.",
			[]string{"otomo economy ledger 2f1c... --limit 100"}, []Param{pPlayer, pLimit(50)},
			func(in Args) string {
				return "/api/admin/economy/players/" + url.PathEscape(in.String("player_id")) + "/ledger"
			}, "limit"),
		readCmd("experiments.list", "List the experiments in the live release",
			"Each experiment's id, description, status (scheduled, running, ended), window, variants with their weights, metrics and targets, as Session serves them. Read-only: definitions are edited in the experiments config namespace.",
			[]string{"otomo experiments list --env production"}, nil, fixed("/api/admin/session/experiments")),
		readCmd("experiments.results", "Show an experiment's computed results",
			"Every statistic here is computed by otomo's stats package from the daily aggregates; report these numbers and never compute, estimate or adjust a statistic yourself. "+
				"The answer has the decision (no_data, do_not_read, stop_early, read_results, keep_running, underpowered) and its reason; the sample-ratio check (srm: a mismatch means the split is broken and no metric may be read); enrollment per variant; and per metric each variant's n and value, every treatment's effect size (difference, relative), confidence interval, p-value, significance and always-valid sequential test, and the planned sample size against the smallest variant.",
			[]string{"otomo experiments results onboarding_tips --json"},
			[]Param{{Name: "experiment", Type: "string", Required: true, Positional: 1, Desc: "Experiment id"}},
			func(in Args) string {
				return "/api/admin/session/experiments/" + url.PathEscape(in.String("experiment")) + "/results"
			}),
		readCmd("economy.purchases", "Show a player's store purchases",
			"Each purchase with its state (granted, held, refunded, revoked), store, transaction id, price as the store reported it, what it granted, "+
				"any reversal (taken back, short, owed as debt), the review flag and its events, which are the audit trail; and what the player owes. Read-only.",
			[]string{"otomo economy purchases 2f1c... --env production"}, []Param{pPlayer},
			func(in Args) string {
				return "/api/admin/economy/players/" + url.PathEscape(in.String("player_id")) + "/purchases"
			}),
		readCmd("gameservers.list", "List game servers with their release status", "Every game server that reported in: its build, the config release it runs and whether that is the channel head.",
			[]string{"otomo gameservers list --env production"}, nil, fixed("/api/admin/dashboard/gameservers")),
		readCmd("services.status", "Show every service's health", "Up/down, readiness and recent error rates per service, as the dashboard shows them.",
			[]string{"otomo services status --env production"}, nil, fixed("/api/admin/dashboard/services")),
		readCmd("services.health", "Show the overview: players online, errors, versions", "The dashboard's overview numbers.",
			[]string{"otomo services health"}, nil, fixed("/api/admin/dashboard/overview")),
		readCmd("audit.query", "Search the audit log of every service", "Who did what, newest first, merged across Config, Ops, admin-auth and the rest. Agent actions show the agent label in the actor name.",
			[]string{"otomo audit query --source config --from 2026-11-01T00:00:00Z", "otomo audit query --actor 0b4f... --json"},
			[]Param{{Name: "source", Type: "string", Desc: "Only one service, for example config, ops, admin-auth"},
				{Name: "actor", Type: "string", Desc: "Only this staff id"},
				{Name: "from", Type: "string", Format: "date-time", Desc: "From (RFC 3339)"},
				{Name: "to", Type: "string", Format: "date-time", Desc: "To (RFC 3339)"}, pCursor},
			fixed("/api/admin/dashboard/audit"), "source", "actor", "from", "to", "cursor"),
	}
}
