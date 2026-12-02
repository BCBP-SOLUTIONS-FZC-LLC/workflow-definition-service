---
name: development-guide
description: Extension cookbook, troubleshooting, and error-code reference for workflow-definition-service
metadata:
  type: reference
---

# Development Guide

## Extending the Service

- **New HTTP endpoint**: add a Gin handler in `internal/adapter/inbound/http/handler/`, map through a DTO helper (handler layer, `#7`), wire the route + middleware chain in `router.go`, add a hand-rolled fake to `testhelper_test.go` (`#8`).
- **New event type**: a payload shared with the Execution Service is a change in the separate `workflow-models` repo/release (`pkg/events`/`pkg/enums`), not a local file edit; a Definition-only payload's struct still belongs here. Either way: add the message to `api/asyncapi.yaml` and to `handler.HandledEventTypes`; `TestAsyncAPIMessagesMatchHandledEvents` fails when they differ. This service has no outbox: the first outbound event brings its own, with a designed contract and a named consumer (`.claude/CLAUDE.md`).
- **New DB migration**: add a `NNNNNN_name.up.sql` / `.down.sql` pair to `db/migrations/` (golang-migrate, no `+goose` annotations), re-run `make generate` if queries changed, verify via `make test-integration`.
- **New `core/port` interface or method**: update the interface, run `make mock` to regenerate GoMock stubs — handler-layer tests use hand-rolled fakes instead (`#8`), so this only affects service-layer tests.
- **New internal endpoint**: add it to `api/internal-openapi.yaml` first, route it on the `/api/v1/internal` group, test it in `test/contract/`, and run `make contract-breaking`; the caller then refreshes its copy in `api/contracts/`.

## Troubleshooting

- **RLS silently returns all rows / no tenant filtering** — the `RequireIdentity` middleware bridge is missing from the route chain, or a service-layer/internal path calls `pgcommon.WithGUCSet` with the wrong tenant source. See `.claude/api-and-events.md` "RLS GUC Injection: Two Paths".
- **`make migrate` hangs or never returns against PgBouncer** — `DATABASE_URL` points at PgBouncer's transaction-pool port; golang-migrate needs a direct Postgres DSN for its session advisory lock. See `.claude/database.md`'s PgBouncer note; set `MIGRATION_DATABASE_URL` separately.
- **`go-arch-lint` fails on a new import** — the change violates `domain ← port ← service ← adapter`; check `.go-arch-lint.yml` for the allowed edges before restructuring the import.
- **Coverage gate fails just under 95%** — check `make cover-check-pkg` output for per-package floors (`COVER_PKG_FLOORS` in the Makefile) before assuming the global threshold is the problem; some packages (the AsyncAPI HTML renderer) have deliberately lower floors because they need a live connection/dev server to exercise fully.

## Appendix — Error Codes

Every error is platform-gincommon's shared RFC 9457 problem (`application/problem+json`): `{type, title, status, detail, instance, traceId, errorCode, tenantId, timestamp, validationErrors}` plus a code's extension members. Library codes use `https://errors.company.com/platform/<slug>`, this service's own `https://errors.company.com/definition/<slug>`. The codes are constants in `handler/codes.go`; `errorCode` is one of:

| Code | HTTP Status | Meaning |
| --- | --- | --- |
| `VALIDATION_FAILED` | 400 | A request body that is empty, is not JSON, has data after its JSON value, has an unknown field or breaks a field rule; written by the library, each field in `validationErrors` |
| `BAD_REQUEST` | 400 | A path or query value that is not valid, or a missing draft lock token |
| `INVALID_BPMN_XML` | 400 | BPMN document could not be parsed |
| `UNAUTHORIZED` | 401 | Missing/invalid identity |
| `FORBIDDEN` | 403 | Authenticated but not permitted |
| `PLAN_QUOTA_EXCEEDED` | 403 | Tenant plan quota exceeded; the body carries `plan_code`, `limit` and `current_count` |
| `NOT_FOUND` | 404 | Resource does not exist |
| `ROUTE_NOT_FOUND` | 404 | No route serves the path, or the path holds an encoded slash; written by the library |
| `DRAFT_NOT_FOUND` | 404 | No draft exists for this workflow |
| `METHOD_NOT_ALLOWED` | 405 | Path exists but not for this method; `Allow` header lists the methods it serves; written by the library |
| `NO_ACTIVE_VERSION` | 409 | Workflow has no active/published version |
| `DRAFT_ALREADY_EXISTS` | 409 | Draft already exists for this workflow |
| `DUPLICATE_TEMPLATE_KEY` | 409 | Workflow key already in use |
| `DRAFT_CONCURRENCY` | 409 | Stale `record_version` (optimistic lock); the body carries `current_record_version` |
| `INVALID_VERSION_STATUS` | 409 | Version not in the required DRAFT/PUBLISHED state for this operation |
| `ACTIVE_INSTANCES_EXIST` | 409 | Cannot archive — Execution reports RUNNING/PAUSED instances |
| `STRUCTURAL_DIVERGENCE` | 409 | Compiled DSL diverges from the stored artifact |
| `IDEMPOTENCY_KEY_REPLAY` | 409 | `Idempotency-Key` reused with a different request body or `If-Match` |
| `IDEMPOTENCY_REQUEST_IN_PROGRESS` | 409 | A request with the same `Idempotency-Key` is still running |
| `MODULE_PROCESS_ID_CONFLICT` | 409 | A new module's process id is already used by a module the caller can call, or a new module version changes its module's process id |
| `MODULE_IN_USE` | 409 | Archiving a module while a published workflow version or a workflow draft of the caller's tenant uses it; the problem body lists them under `uses` |
| `ASSIGNEE_INELIGIBLE` | 422 | Default assignee failed the Org & Membership eligibility check |
| `BPMN_VALIDATION_FAILED` | 422 | Structural/semantic BPMN validation failed: `validationErrors` names each element, and the `bpmnErrors` extension carries `{element, code, message}` per finding |
| `INVALID_INPUT` | 422 (400 for page and limit ranges and for connector credential and alias input) | Request field(s) exceed maximum length, a page or limit is out of range, or a connector credential or alias field is invalid |
| `PAYLOAD_TOO_LARGE` | 413 | Request body exceeds the 10 MiB limit |
| `UNSUPPORTED_MEDIA_TYPE` | 415 | Non-JSON body on `/api/v1` |
| `UPSTREAM_UNAVAILABLE` | 503 | A dependency is unavailable (database, Valkey, OpenBao, Execution, Org & Membership, plan catalog, Entitlements), or a call was cut short by the 30-second request deadline |
| `EVENT_DECODE_FAILED` | 502 | An internal event could not be decoded (internal event route only) |
| `INTERNAL_ERROR` | 500 | Unhandled error; the body has no detail |

The library also writes a recovered panic (500), its own identity refusals (401) and the request deadline answer (503 `REQUEST_TIMEOUT`) in the same format.

BPMN-specific validation error codes (`REJECTED_ELEMENT`, `CYCLE_DETECTED`, `UNGUARDED_LOOP`, etc., carried in `bpmnErrors` on a `BPMN_VALIDATION_FAILED` response) are listed in `.claude/bpmn-compiler.md`, not duplicated here.
