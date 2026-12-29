# gatepolicy

The one evaluator of the ops gates (design/25-ops-gates.md). It is a Go
module with no third-party dependency. It builds nothing of its own: Gateway, Auth, Session,
ops and Config import it.

| Package | What it holds |
|---|---|
| `gatepolicy` | The route-class registry, the snapshot types, `Evaluate`, `EffectiveMode`, and the 503 body. Pure: no clock reads, no I/O, no logging (R30). |
| `gatepolicy/clientgate` | The `client_update` contract: validation, the minimum-version decision, and the 426 body. Config validates and previews with it. |
| `gatepolicy/enforcer` | What an enforcing service shares: the snapshot client (ETag, last good snapshot, revision rule, clock offset), the `GATE_*` keys, and `Check`, which applies the modes and returns the bodies and headers §11.1 fixes. |
| `gatepolicy/modmanifest` | The module manifest: `module.schema.json`, the `Manifest` type, strict `Parse` (unknown, miscased or repeated keys are refused), `Validate` (one token issuer per route, classes from this registry, no duplicate route, paths under the module's prefix, MCP tool classes) and the expand-only migration check. The gateway loads its routes from manifests with `GATEWAY_MODULE_ROUTES`. |

## Using it from a service

Add the monorepo pair to `go.mod`, which keeps `go mod tidy` honest outside the workspace:

```
require github.com/otomo-live/otomo/services/gatepolicy v0.0.0

replace github.com/otomo-live/otomo/services/gatepolicy => ../gatepolicy
```

Each image is built from its own folder, so the module comes in as a named build context. The
dockerfile copies it to the path the `replace` names, and `deploy/compose.yaml` and
`ci/services/Jenkinsfile` provide the context:

```dockerfile
COPY --from=gatepolicy . /gatepolicy
```

```bash
docker build --build-context gatepolicy=services/gatepolicy services/session
```

## Adding a route class

The vocabulary is closed (R27). A new class goes in `class.go`, and touches every consumer.
A service refuses to start with a route whose class is not in the registry (R26).

## Tests

```bash
cd services/gatepolicy && go test -race ./...
```

`ci/scripts/go-checks.sh` runs them for every service that imports the module.
