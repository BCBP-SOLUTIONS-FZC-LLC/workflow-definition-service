# CLAUDE.md

## What This Repo Is

`workflow-definition-service` is the design-time control plane of the BPMN Workflow Engine: it parses, validates, versions and compiles workflow templates (DRAFT → PUBLISHED → ARCHIVED) and serves compiled plans to the Execution Service over its internal HTTP API. It is the design-time counterpart to `execution_service`.

**This service publishes no events and keeps no outbox.** `api/asyncapi.yaml` documents the four inbound messages and no outbound channel. A future outbound event designs its contract and names a consumer first, and brings its outbox through platform-events in the same change.

## Getting Started

Run `make help` for all targets, or see [README.md](../README.md) for the setup walkthrough. Use `make test`, `make lint`, `make arch-lint`, `make platform-guards`, `make design-sync-check` (`DESIGN_DIR=<checkout>` or `GH_TOKEN`), `make check` rather than calling `go test`/`golangci-lint`/`go-arch-lint` directly: the Makefile pins the Go toolchain to `go.mod` and carries the flags CI enforces. `make setup` installs the pre-commit (tidy, fmt, lint, arch-lint, platform guards) and pre-push (Trivy) hooks.

## Critical Rules — Never Break These

- **Logs, metrics and traces go through `platform-gincommon` only; every database connection, setting and operation through `platform-pgcommon` only; every event type, envelope and dedup through `platform-events` only.** Collectors are built in `internal/observability` with gincommon constructors; `make metrics-lint`, `make platform-guards` and depguard enforce it.
- **Every HTTP error is platform-gincommon's shared RFC 9457 problem**, written by `gincommon.AbortWithProblem` from `handler/errors.go`. No hand-written error body, struct or middleware. Codes and titles live in `handler/codes.go`; per-element BPMN codes travel in the `bpmnErrors` extension.
- **Never add a `replace` directive** pointing at a local path in `go.mod`, and never import from `./platform-libs/` (a gitignored read-only reference copy, like `.design/`).
- **A request field interpolated into an external resource path** (a secrets-store path, a connector alias path, any hierarchy) is checked against an allowlist or a closed set before it touches the path.
- Treat every route and event change as a contract change: specs, code and the Execution Service's copy change together (`make contract-breaking`, `make contract-check`).
- Do not bloat this file with code specifics; it carries guidance only.

## Coding Conventions

- Self-documenting code over comments. When a rationale must be cited, name the design doc and section (for example "definition LLD §3.4") rather than restating it.
- Handlers map through DTO helpers with snake_case JSON tags and never serialise domain structs; handler tests use hand-rolled fakes and `gincommon.ProtectedMiddlewares` with `x-tenant-id` / `x-user-id` headers (see `test/unit/handler/`).
- Re-run `make generate` after editing `db/queries/*.sql` and `make mock` after changing `core/port/`; their output is gitignored.
- At the end of a task, update README, ARCHITECTURE, the LLD and this file when the change affects what they document.

## Topic Files

Load the one that fits the task:

- [database.md](database.md): transactor, row-level security, sqlc, schema decisions
- [api-and-events.md](api-and-events.md): HTTP patterns, the internal API and its contracts, idempotency, inbound events
- [bpmn-compiler.md](bpmn-compiler.md): parsing, validation, compilation
- [operations.md](operations.md): platform-library versions, CI/CD, metrics, tracing
- [development-guide.md](development-guide.md): extension cookbook, troubleshooting, the error-code appendix
- [key-files.md](key-files.md): the map of the files that carry the critical logic

## Claude Code Tooling

- `.claude/settings.json` registers two hooks: `hooks/guard-invariants.sh` blocks an edit that CI would reject later (a generated file, an edit to a migration already on main, a session-level tenant GUC, another database driver or a direct pool, an AWS SNS/SQS import, a hand-built events envelope, any outbox or inbox, a core import of an adapter), and `hooks/gofmt.sh` formats the Go file just edited. Keep the hook in step with `make platform-guards`, `make lint` and `make arch-lint`.
- `.claude/agents/` holds three read-only reviewers that take the path of a diff file: `invariant-reviewer`, `contract-checker` and `docs-consistency-reviewer`. Run them before opening a pull request that touches what they cover.

## Local Development Context

See `CLAUDE.local.md` (gitignored, not committed) for local reference paths, such as sibling repos and design docs on this machine.
