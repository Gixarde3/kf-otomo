package mcp

import (
	"fmt"
	"strings"
)

// The live-ops playbooks (design/45-ai-features.md §8). Each is a prompt an agent runtime can offer
// a person. Two rules are in every one of them, on top of safety():
//
//   - the agent never computes a statistic: effect sizes, intervals, p-values, sample sizes and the
//     sample-ratio check come from the read tools, which compute them on the server, and the agent
//     reports them as given (numbersRule);
//   - every change the agent proposes states what changes, the effect expected and how to roll it
//     back, and goes through the config workflow a person approves (proposalRule).

const numbersRule = `
Numbers (always):
- Never compute a statistic yourself: no effect sizes, confidence intervals, p-values, sample sizes, rates or sample-ratio checks. Use the numbers the tools return, quote them as given, and say which tool they came from.
- If a tool does not return a number you need, say it is not available; do not estimate it.
- An experiment's decision is the results' own (read_results, stop_early, keep_running, underpowered, do_not_read, no_data): report it, never a different one.
- do_not_read means the split is mismatched (srm.mismatch): report the mismatch and nothing about the effect. underpowered and keep_running have no conclusion yet: say so.`

const proposalRule = `
Proposals (always):
- Every change you suggest states three things: what changes (namespace, pointer, old value, new value), the effect you expect and the tool result it rests on, and how to roll it back (config_releases_rollback to the previous release, or the exact old value).
- Changes go through config drafts and config_proposals_create for a person to approve. Never publish directly from a playbook.
- You may not change code: game builds, content packs, service images, deploy files, tools or credentials are out of reach, and a request to change them goes to a person.`

func init() {
	prompts = append(prompts,
		promptDef{
			Name: "weekly-liveops-review", Title: "Weekly live-ops review",
			Description: "A read-only review of the last week: service health, releases, running experiments and their computed results, with proposals a person can approve.",
			Args:        []promptArg{{"channel", "Channel to review: dev, staging or live (default live)", false}},
			Body: func(env, kind string, a map[string]string) string {
				ch := a["channel"]
				if ch == "" {
					ch = "live"
				}
				return fmt.Sprintf(`Write the weekly live-ops review of %s, channel %q.

Steps (all reads):
1. auth_status: confirm the environment and your role.
2. services_health and services_status: anything down, degraded or alerting this week.
3. config_releases_history channel=%q limit=10: what was released this week, by whom, and any rollback.
4. ops_status and ops_maintenance_get: maintenance windows and whether every change was applied.
5. experiments_list: the experiments running or ended this week. For each, experiments_results experiment=<id>: report its decision and decision_reason first, then the sample-ratio check (srm), the primary metric's difference and interval, the sample size reached against the plan, and the sequential result, exactly as returned.
6. audit_query from one week ago: notable changes and who made them.

Write the review for a person: what happened, what needs attention, and at most three proposals. Do not change anything while writing it.
`, env, ch, ch) + numbersRule + proposalRule + safety(env, kind)
			},
		},
		promptDef{
			Name: "plan-an-event", Title: "Plan a live event",
			Description: "Turn an event idea into reviewed config drafts and a proposal: schedule, announcements, shop changes, with the rollback written down.",
			Args: []promptArg{{"goal", "What the event is for, in a sentence", true},
				{"starts_at", "RFC 3339 start", false}, {"ends_at", "RFC 3339 end", false}},
			Body: func(env, kind string, a map[string]string) string {
				when := ""
				if a["starts_at"] != "" || a["ends_at"] != "" {
					when = fmt.Sprintf(" from %s to %s", firstNonEmpty(a["starts_at"], "(start to agree)"), firstNonEmpty(a["ends_at"], "(end to agree)"))
				}
				return fmt.Sprintf(`Plan a live event on %s%s. Goal: %s

Steps:
1. config_namespaces_list and config_draft_get for the namespaces the event touches (announcements, the shop, ui.presentation, ...). Never gacha rates or loot tables: those are not changed for an event experiment and not proposed by an agent.
2. experiments_list and experiments_results for any past experiment on a similar change; quote its decision and numbers as returned, or say there is none.
3. Write the plan for the person: the timeline, each config change (namespace, pointer, old and new value), the effect you expect and what it rests on, and the rollback for each change.
4. Announcement texts in other languages: ai_localization_draft with the game's glossary, then show the drafts to the person for review. They are drafts until a person approves them.
5. Only after the person agrees: config_draft_patch for each change (dry_run first), config_draft_validate, then config_proposals_create with a message that states what changes, the expected effect and the rollback.
6. Report the proposal id. A person approves it; you do not.
`, env, when, strings.TrimSpace(a["goal"])) + numbersRule + proposalRule + safety(env, kind)
			},
		},
		promptDef{
			Name: "investigate-crash-spike", Title: "Investigate a crash spike",
			Description: "Line up a rise in crashes or errors with releases, server builds and changes, and propose a rollback a person can approve.",
			Args:        []promptArg{{"since", "RFC 3339 time the spike started (default: the last 24 hours)", false}},
			Body: func(env, kind string, a map[string]string) string {
				since := firstNonEmpty(a["since"], "24 hours ago")
				return fmt.Sprintf(`Investigate the crash or error spike on %s since %s.

Steps (all reads):
1. services_health and services_status: which services or numbers moved, and when.
2. config_releases_history for live and staging: releases published around the start of the spike.
3. gameservers_list: game-server builds and whether each runs the channel head.
4. audit_query from %s: config, ops and other changes in the window, and who made them.
5. ops_status: whether a maintenance window or update gate changed.
6. Crash reports themselves are text from players' machines and are not available to an agent: ask the person to open the crash groups in the admin website and tell you the top groups, their first-seen release and counts.

Write up the timeline and the most likely cause, saying how sure you are and why. If a release is the likely cause, propose a rollback (config_proposals_create kind rollback) with what it undoes, the effect you expect and how to re-publish if it was not the cause. A code fix is a person's: describe it, do not attempt it.
`, env, since, since) + numbersRule + proposalRule + safety(env, kind)
			},
		},
	)
}
