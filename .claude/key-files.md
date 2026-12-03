# Key Files to Know

Critical implementation files for `workflow-definition-service`. See [ARCHITECTURE.md](../ARCHITECTURE.md) for the layer model, flows and package map.

- **`cmd/server/wire.go`**, **`infra.go`**, **`app.go`**: the composition root. Every dependency is built in `wire.go`, the pools and Valkey clients in `infra.go`, the lifecycle, the background loops (RLS-violation exporter, tenant purger) and graceful shutdown in `app.go`. `migrate.go` applies the schema; `role_posture.go` checks the app role does not bypass row-level security; `clients.go` builds the outbound HTTP clients.
- **`internal/core/domain/`**: entities, version statuses, sentinel errors, BPMN validation codes, the plan limit and module errors.
- **`internal/core/port/`**: the interfaces the services need: `Transactor`, the repositories, `CacheStore`, the outbound clients, `Logger`. `mocks/` is mockgen output (gitignored).
- **`internal/core/service/`**: `workflow_service.go`, `draft_service.go`, `version_service.go` with `version_publish.go` (publish, compile for publish, the active-instances guard), `module_service.go` and `module_resolution.go` (library modules and call expansion), `starter_service.go`, `connector_service.go` (credentials and aliases), `plan_limit_service.go` and `entitlements_limit_service.go` (the template quota), `membership_event.go` and `tenant_offboarding.go` (the four inbound events), `tenant_purger.go`, `rls_violation_exporter.go`.
- **`internal/bpmn_compiler/`**: the stateless parser (`parser.go`), compiler (`compiler.go`), module bundling and hashing; `validator/` holds the structural and semantic rules, `element/` and `bpmncore/` the element model.
- **`internal/adapter/inbound/http/router.go`**: route groups, middleware order, the encoded-slash guard, the readiness probe. **`handler/codes.go`**: the error codes and titles. **`handler/errors.go`**: the one place a business error becomes a shared `problem.Error` (`mapErr`, `mappedProblem`, `problemType`, `bindProblem`); **`handler/strict_body.go`**: strict JSON binding; **`handler/idempotency.go`**: the `Idempotency-Key` wrapper; **`handler/internal_events.go`**: the inbound event handlers.
- **`internal/adapter/inbound/http/middleware/`**: `identity.go` (UUID identity and the tenant GUC set), `internalauth.go` (`RequireSystemCaller`), `contenttype.go`, `maxbody.go`.
- **`internal/adapter/outbound/postgres/`**: repositories over sqlc; **`transactor.go`** (`RunInTx`, `RunInTxWithRetry`), **`base.go`** (per-call tenant GUC), **`errors.go`** (constraint to domain error). `db/` is sqlc output (gitignored).
- **`internal/adapter/outbound/http/`**: the Org & Membership, Catalog Admin, Entitlements, Execution and secrets-store clients over one `transport.go`.
- **`internal/adapter/outbound/valkey/`**: cache and idempotency store.
- **`internal/observability/`**: collectors (`metrics.go`) and `InitTelemetry` (`telemetry.go`).
- **`internal/config/config.go`**: every environment variable, its default and its validation.
- **`db/migrations/`**, **`db/queries/`**: forward-only migrations and sqlc queries.
- **`docs/swagger/openapi.yaml`**, **`api/internal-openapi.yaml`**, **`api/asyncapi.yaml`**, **`api/contracts/`**: the contracts; the contract tests, `make contract-breaking` and `make contract-check` guard them.
- **`.github/scripts/check-*.sh`**: the `make platform-guards` source scans behind the platform-library rules. **`.claude/hooks/guard-invariants.sh`** blocks the same violations at edit time.
- **`test/unit/`**, **`test/integration/postgres/`**, **`test/contract/`**: black-box unit tests, repositories and row-level security against real Postgres, and the spec contract tests.
