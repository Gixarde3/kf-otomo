# otomo CLI and MCP server

`otomo` operates the otomo admin plane — everything `services/adminui` does through
gateway_dev — from a terminal, a script or an agent, with the caller's own staff role.
`otomo mcp` serves the same commands as Model Context Protocol tools.

- User guides: [`docs/guide/cli.md`](../../docs/guide/cli.md) (recipes, JSON output, exit
  codes) and [`docs/guide/agents.md`](../../docs/guide/agents.md) (agent tokens, MCP, threat
  model, the AGENTS.md snippet).
- Build: `./build.sh` → `dist/otomo-{windows-amd64.exe,linux-amd64,darwin-arm64}`; static,
  `CGO_ENABLED=0`, no third-party modules.
- Test: `go vet ./... && go test -count=1 ./...`. `internal/fake` is an httptest stand-in
  for gateway_dev + admin-auth; `internal/mcp/mcp_test.go` speaks JSON-RPC over pipes.
  After changing a command, review and refresh the schema golden file:
  `go test ./internal/otomo -run TestSchemaGolden -update`.

## Layout

| Path | What |
|---|---|
| `internal/otomo/registry.go` | `Command`/`Param`: one definition drives flags, `--help`, `otomo schema` and MCP tool schemas |
| `internal/otomo/exec.go` | input validation, the safety guard (role, production explicit, confirmation), dry run, the JSON envelope |
| `internal/otomo/cmd_*.go` | the commands, grouped by area |
| `internal/otomo/client.go`, `env.go`, `creds.go` | HTTP client and error mapping, environments, stored credentials |
| `internal/otomo/errors.go` | exit codes and the error catalogue behind `otomo explain` |
| `internal/mcp` | the MCP server (stdio, loopback Streamable HTTP and the `--http-service` network mode), scopes, subscriptions, prompts and resources |

## Auth model

The CLI never escalates and never handles another person's secret. A person either runs
`otomo login` in their own terminal (password and TOTP read with echo off; refused without
a terminal) or mints an agent token in the admin UI (`POST /api/admin/auth/cli-tokens`,
see `services/admin_auth/README.md`), which the agent reads from `OTOMO_TOKEN`. A long-running
agent uses a service-account secret instead (`OTOMO_SERVICE_SECRET`, `otsa_…`): the client
exchanges it for 15-minute access tokens in memory and renews them before they expire
(`internal/otomo/client.go`, `exchange`). The MCP server has no login tool.

Service-account scopes are enforced in one place, `internal/mcp/scope.go`: every command is
classified (read, prepare, propose, publish, never), an unclassified command is denied, and
`TestEveryToolIsClassified` plus `TestScopeMatrixEveryTool` cover every tool. `subscribe.go`
holds resource subscriptions and list-changed (and the crash-groups extension point);
`service.go` is `--http-service`, the multi-caller mode behind gateway_dev.
