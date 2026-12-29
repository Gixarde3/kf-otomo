# ai_egress

The AI egress service (design/45-ai-features.md): the only container that holds model-provider keys
and the only path by which text leaves the deployment for a model. Optional (compose profile `ai`)
and off by default.

Every call passes, in order: the master switch (`AI_EGRESS_ENABLED`), the kill switch (a database
row an admin pulls), the feature's policy (`AI_EGRESS_POLICY_FILE`), the owner of the feature's key,
the allowed models, the daily budgets (per feature, and per staff member by role for team-key
features), the personal-data scrubber (telemetry's, copied), the provider call, and the usage
record.

| Listener | Address | Who |
|---|---|---|
| public | `AI_EGRESS_LISTEN_ADDR` (:8080) | staff, through gateway_dev at `/api/admin/ai/*` |
| internal | `AI_EGRESS_INTERNAL_ADDR` (:8081) | chat, with `ai_chat.key`, at `/internal/ai/v1/translate` |
| metrics | `AI_EGRESS_METRICS_ADDR` (:9090) | `/healthz`, `/readyz`, `/metrics` |

Providers: `anthropic`, `gemini`, `http` (a webhook the deployment runs) and `openai` (any
OpenAI-compatible chat-completions endpoint, hosted or self-hosted), configured separately for the
deployment key (`AI_EGRESS_DEPLOYMENT_*`, player-facing features) and the team key
(`AI_EGRESS_TEAM_*`, staff features).

Tests run against fake HTTP providers only. The store tests need `AI_EGRESS_TEST_DATABASE_URL`.

## Retention

The usage record (`ai_usage`) and the daily budget rows name staff members for team-key calls, so a
sweep removes them after `AI_EGRESS_RETENTION_USAGE` (`2160h`, 90 days; `0` keeps them), every
`AI_EGRESS_RETENTION_SWEEP_INTERVAL` (`1h`). One copy sweeps at a time, under a Postgres advisory
lock (design/41 §6).
