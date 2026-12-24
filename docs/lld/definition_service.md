# Definition Service Low-Level Design

> This is the in-repo copy of the LLD (`docs/lld/`), kept content-identical to the design repo's published copy. The two are intentionally allowed to differ only on embed-vs-link mechanics (e.g. this copy may link to this repo's own `api/asyncapi.yaml` instead of embedding it) — never on content.

## Table of Contents

1. Service Overview & Responsibilities
2. Database Schema
3. API Contracts
4. Core Modules: Parser, Compiler & Validation
5. Publish Transaction Flow
6. Observability
7. Eventing & Integration
8. Security
9. Non-Functional Requirements
10. Design Decisions
11. Deployment, Scaling & DR
12. Testing Strategy

- Appendix A: Database Migration Scripts
- Appendix B: Coding Style & Formatting Rules
- Appendix C: Glossary
- Appendix D: Docs Infrastructure
- Appendix E: Open Items
- Changelog (revision history)

## 1. Service Overview & Responsibilities

The **Workflow Definition Service** acts as the design-time control plane for the BPMN-driven Workflow Engine. It is responsible for parsing, validating, and versioning business processes defined by tenant administrators. Unlike the Execution Service, which handles real-time runtime state, the Definition Service is heavily focused on ensuring the structural integrity, and immutable versioning of workflow templates before they are allowed to execute.

### 1.1 Technical Stack

- **Language**: Go 1.27
- **HTTP Framework**: Gin (REST APIs)
- **Shared Middleware Library**: `platform-gincommon/v2` v2.13.1 — the only path for logs, metrics and traces: correlation IDs, OTel HTTP/gRPC spans, the `platform_http_*` Prometheus series, structured Zap logging, panic recovery, gateway header authentication, tenant context propagation, per-route RBAC, per-request timeout middleware, and graceful telemetry shutdown. See §1.6 for the full middleware integration.
- **Database**: PostgreSQL (schema: `workflow_definition`)
- **Database Driver**: `platform-pgcommon/v2` v2.2.1 — wraps `github.com/jackc/pgx/v5` with RLS GUC injection (`app.tenant_id`, `app.user_id`, `app.tenant_roles`), slow-query logging, OTel tracing, Prometheus pool metrics, transaction helpers, pool health check, and a golang-migrate-based `migrate.Runner`. See §1.7 for the full integration.
- **Database Tooling**: `sqlc` for type-safe query generation, `platform-pgcommon/v2 migrate.Runner` for schema migrations.
- **Distributed Cache / Store**: Valkey 8.0 (Redis-compatible), via `github.com/redis/go-redis/v9`. Used for: compiled-plan caching, idempotency key deduplication (`Idempotency-Key` header), and distributed draft-edit locking (prevents concurrent draft overwrites between sessions).
- **Events**: this service publishes none and keeps no outbox. `platform-events/v2` v2.7.0 supplies only the typed envelope that inbound events arrive in. The Definition Service is **API-only on the inbound path** and runs no SQS consumer. Inbound events (`DepartmentMembershipRevoked`, `MembershipRevoked`, `TenantMembershipsPurged`, `TenantStateChanged`) are consumed by the **shared workflow-events consumer** service, which forwards them over HTTP to `POST /api/v1/internal/events`. See §1.8 for the full integration.
- **Structured Logging**: `go.uber.org/zap` via `platform-gincommon/v2/pkg/logger` — used by middleware chain and all application code. See `coding_style_rules.md §5.1`.
- **Mocks**: `go.uber.org/mock` (GoMock / `mockgen`) — generates mocks for all `core/port/` interfaces. See §1.5.3.

### 1.2 Key Integration Points

The Definition Service operates within a broader ecosystem and interacts with the following components:

1. **Frontend / UI**: Supplies the raw BPMN 2.0 XML from the canvas modeler for upload and template editing. During node authoring, the modeler calls Org & Membership directly (`GET /tenants/:id/users?department=:dept&level=:level`) to populate filtered user pickers.
2. **PostgreSQL**: Stores the compiled DSL, draft XMLs, historical versions, and default node assignee mapping records (`workflow_node_assignee`).
3. **Internal API (HTTP)**: Serves the compiled plan of a workflow version to the Execution Service and its Temporal Worker (§3.4.1), and a workflow and a version's nodes to the Tender Service (§3.4.3), on the internal route group, `/api/v1/internal`, specified in `api/internal-openapi.yaml`.
4. **Org & Membership Service (Outbound REST)**: During publish/execution transactions and validation passes, the Definition Service calls `GET /api/v1/internal/tenants/:t/members/:u/eligibility?department_id=:dept&required_level=:level` as a backend defense-in-depth check to ensure all default assignees are eligible. The call carries the `iam-system` system principal (`x-user-id`, `x-tenant-roles`) and `x-tenant-id`; the tenant in the path is authoritative. The answer is `200` with an `eligible` flag, and `eligible: false` is the only answer that makes an assignee ineligible. Any other status, a `404` included, a transport error and a `200` without the flag are an unavailable dependency, never an ineligible user. The client makes at most 3 attempts, retrying a transport error or a `5xx` after 50 ms, then 100 ms. Any other status ends the call without a retry.
5. **Event Bus (inbound only)**: This service publishes no events and has no outbox (§7.2, §10.7). It does **not** consume SQS: the shared workflow-events consumer subscribes to `membership-workflow-q` (`iam-membership-events`) and forwards its events (`DepartmentMembershipRevoked`, `MembershipRevoked`, `TenantMembershipsPurged`, `TenantStateChanged`) to `POST /api/v1/internal/events` (§7.4), which invalidates templates or records the tenant for the purge.
6. **Shared Workflow-Events Consumer (Inbound HTTP)**: A separate engine-wide service consumes the SQS queues and HTTP-routes each envelope to the respective workflow service (Definition or Execution). For the Definition Service it calls the internal `POST /api/v1/internal/events` endpoint.
7. **Execution Service (Outbound HTTP)**: The Definition Service makes two calls on the Execution Service's internal API (§3.4.2). (a) During archive (`POST /workflows/:id/archive`): the active-instances read refuses the archive with `ACTIVE_INSTANCES_EXIST` (409) if any instance is RUNNING or PAUSED. (b) During membership revocation (`POST /api/v1/internal/events`, §7.4.2): the pause-tasks call has Execution pause the instances that hold the revoked user's active tasks: for a department revocation the call names the department, so only the instances that hold the user's task in that department are paused, and for a removal from the tenant it names none, so every instance that holds a task of the user is paused. Both calls wrap errors as `ErrUpstreamUnavailable` after retries.
8. **Outbound clients**: Every outbound HTTP client of this service (Org & Membership, Execution, Catalog / Admin Config, Entitlements, OpenBao) never follows a redirect. A `3xx` answer is the response of the call and counts as a failed call, so the system identity, the vault token and the body are never replayed at another address.
9. **User Profile Service (Display Enrichment)**: The Definition Service stores only UUID references for users (`workflow_node_assignee.user_id`). It does **not** make outbound calls to User Profile — display enrichment (name, email, job title) is performed directly by the frontend calling `POST /api/v1/users:batch` with the UUID list returned by the Definition Service. This keeps the Definition Service identity-agnostic at the service layer.

### 1.3 High-Level Component Diagram

```mermaid
---
config:
  layout: elk
---
graph TD
    %% Actors and Entry
    UI[Frontend Modeler]
    Gateway[Envoy API Gateway]
    ExecSvc[Execution Svc / Workers]

    %% Definition Service Core
    subgraph Workflow_Definition_Service [Workflow Definition Service]
        API[Gin HTTP API]
        Internal[Internal HTTP API]
        Parser[BPMN Parser]
        Compiler[DSL Compiler]
        Validator[Validation Engine]
        InternalEvents[POST /api/v1/internal/events]
        
        API --> Validator
        API --> Parser
        Internal --> DB
        Parser --> Compiler
    end

    %% External Systems
    subgraph Persistence [RDS PostgreSQL]
        DB[(workflow_definition DB)]
    end

    subgraph External_Integrations [External Services]
        OrgMembership[Org & Membership Service]
        EventsConsumer[Shared Workflow-Events Consumer]
        SQS_Membership[SQS: membership-workflow-q]
    end

    %% Flows
    UI -->|1. Get Eligible Users per Node| OrgMembership
    UI -->|2. Upload BPMN| Gateway
    Gateway -->|Headers: x-tenant-id, etc.| API
    ExecSvc -->|HTTP: compiled plan| Internal
    
    Compiler -->|3. Validate Assignee Eligibility| OrgMembership
    Compiler -->|4. Store Draft/Publish| DB
    SQS_Membership -.->|5. Consume Revocation Events| EventsConsumer
    EventsConsumer -->|6. POST /api/v1/internal/events| InternalEvents
    InternalEvents -->|Invalidate Affected Templates| DB
    
```

### 1.4 Core Module Responsibilities & I/O Contracts

Below is a detailed breakdown of each internal module within the Workflow Definition Service boundary, detailing its responsibilities and precise Input/Output (I/O) contracts:

- **Gin HTTP API (Handler Layer)**
  - Implemented using the shared **`platform-gincommon`** library (`pkg/gincommon`, `pkg/logger`).
  - **Responsibility**: Exposes REST endpoints, validates incoming JSON/XML request schemas, extracts tenant and user context from gateway-injected headers, and formats structured HTTP responses.
  - **Input**: Raw HTTP request body (JSON/XML) and the gateway's identity headers `x-tenant-id`, `x-user-id`, `x-tenant-roles` and `x-plan` (§3.1).
  - **Output**: HTTP status codes (200, 201, 4xx, 5xx) and structured response payloads (JSON).
  - **Context Access**: After the identity checks of §3.1, every handler reads the caller's tenant id, user id and roles from the request's verified identity and never parses the identity headers itself (§8.2). The template-limit calls read `x-plan` (§3.1).
  - **RBAC**: Read-only endpoints (`GET`) require a valid `x-tenant-id` and `x-user-id`; mutating endpoints additionally require `x-tenant-roles` to contain `tenant_admin` or `tenant_owner` and answer `403 FORBIDDEN` otherwise; a write to the global catalogue also requires `platform_operator`.
  - **Internal routes**: `/api/v1/internal` skips the gateway-identity middleware and is guarded by the system caller identity check instead (§3.4); it shares the HTTP server, its metrics and its tracing.

- **BPMN Parser**
  - **Responsibility**: Unmarshals raw BPMN 2.0 XML bytes into standard Go memory structures and extracts customized task metadata (`extensionElements`).
  - **Input**: Raw BPMN XML data (`[]byte`).
  - **Output**: Go BPMN Graph AST (`bpmn.Definitions` / `bpmn.Process` structs).

- **Validation Engine**
  - **Responsibility**: Performs comprehensive structural checks, metadata validation, and guarded-loop checks (classifying back-edges via DFS and using Tarjan's SCC to ensure every cycle has a guarded exit. see §4.4) on the parsed BPMN elements.
  - **Input**: Go BPMN Graph AST (`bpmn.Process` struct).
  - **Output**: Validation success status (`bool`) and a structured multi-error slice (`[]error`).

- **DSL Compiler**
  - **Responsibility**: Performs forward/backward adjacency mapping on the parsed node graph, groups sequential tasks, resolves split-to-join gateways, and compiles the result into the hierarchical JSON DSL structure.
  - **Input**: Validated Go BPMN Graph AST (`bpmn.Process` struct).
  - **Output**: Orchestration-ready compiled JSON DSL (`domain.WorkflowDef` struct).

- **Internal Event Ingest Handler (`POST /api/v1/internal/events`)**
  - **Responsibility**: Receives domain-event envelopes forwarded over HTTP by the shared workflow-events consumer, dispatches by `env.Type`, and drives the `HandleDepartmentMembershipRevoked` invalidation logic. Redelivery is absorbed by handler idempotency (§2.3.1, §10.9); injects the RLS GUC from the envelope `tenant_id`, as every internal route does (§3.4, §14).
  - **Input**: `events.Envelope[json.RawMessage]` JSON body on the internal (non-gateway) route group, authenticated by service-to-service auth.
  - **Output**: 2xx on success, 4xx on malformed payload, 5xx on transient error (signals the consumer to retry).

### 1.5 Internal Package Layout

The service follows clean architecture: nothing in `core/` imports from `adapter/`. The only place concrete adapters are wired to interfaces is `cmd/server/main.go`.

- **`workflow-definition-service/`** (Project Root)
  - **`cmd/server/`**
    - `main.go` — Application bootstrap (concurrently starts the Gin HTTP server and the metrics server) and dependency injection wire-up. Inbound membership events arrive via `POST /api/v1/internal/events`, forwarded by the shared workflow-events consumer.
  - **`internal/`**
    - **`core/`** — Core business domain logic, fully decoupled from external libraries.
      - `domain/` — Core entities, workflow definitions, and compiled DSL models.
      - `port/` — Inbound and outbound interface contracts (e.g. `WorkflowRepository`).
      - `port/mocks/` — GoMock-generated mocks for all port interfaces. **Gitignored**; regenerated via `make mock`.
      - `service/` — Use case services orchestrating operations (e.g. publication).
    - **`adapter/`** — Outward-facing transport and driver implementations.
      - `inbound/http/` — Gin HTTP handlers, routes, and custom authentication middleware (using `platform-gincommon` helpers).
      - `inbound/http/middleware/` — Service-specific middleware: payload size limit, content-type check, idempotency key.
      - `outbound/http/` — Clients for Org & Membership, OpenBao and the Execution Service's internal API.
      - `outbound/postgres/` — sqlc-generated DB layer (`db/` sub-package, gitignored) and hand-written repo adapters.
    - **`bpmn_compiler/`** — Stateless XML parser, structural compilers, and graph cycle validators. Organised as four sub-packages:
      - `bpmn_compiler/` (root) — `Compiler` struct, `parse`, `securityScan`, `scanRejected`, `stagetype` registry, BPMN hasher.
      - `bpmn_compiler/bpmncore/` — Shared types (`BPMNDefinitions`, `CompileState`, graph), traversal engine, and the `Compile` entry point.
      - `bpmn_compiler/validator/` — All structural/semantic/topological validation functions (`Validate`, `ValidateDiagramCompleteness`, etc.).
      - `bpmn_compiler/element/` — `ElementHandler` implementations for each BPMN node type (start, end, user task, sub-process, gateways, boundary events).
    - **`config/`** — Env var loading into a typed `Config` struct; fails fast on missing required values.
  - **`api/`** — Contracts (committed).
    - `internal-openapi.yaml` — The internal API this service serves (§3.4).
    - `contracts/` — A byte-identical copy of the Execution Service's internal document, with `SOURCES` naming where it comes from (§3.4).
    - `asyncapi.yaml` — The four inbound messages this service consumes (§7).
  - **`db/`** — Database migrations and schema definitions.
    - `migrations/` — SQL schema migrations run by the `platform-pgcommon` golang-migrate runner. **Committed**.
    - `queries/` — SQL query definitions consumed by sqlc. **Committed**.
  - `sqlc.yaml` — Config file mapping schemas and queries to sqlc Go builders.
  - `.golangci.yml` — Linter configuration.
  - `docker-compose.yml` — Local infra: PostgreSQL 18, Valkey 8, PgBouncer.
  - `.env.example` — All required env vars documented with defaults.
  - `Makefile` — Targets: `tools`, `generate`, `mock`, `migrate`, `build`, `test`, `test-integration`, `lint`, `contract-check`, `contract-breaking`, `docker-up/down`.

#### 1.5.1 Layer Responsibilities

- **core/domain**: Domain models for Workflow templates and DSL structure.
- **core/port**: Repository and event publisher interface contracts.
- **core/service**: Core business logic and use cases (draft, publish, archive).
- **adapter/inbound/http**: Request handlers, routes, custom Gin middleware.
- **adapter/outbound/postgres**: Database persistence adapters (sqlc implementations).
- **bpmn_compiler**: XML parser, graph compiler, and validation rules engine.

#### 1.5.2 Generated File Strategy

All code-generated files are **gitignored** and must never be committed. They are regenerated in CI via `make generate` and `make mock`. Only the source files that drive generation are committed.

| Generated output | Source (committed) | Regenerate via |
| --- | --- | --- |
| `internal/adapter/outbound/postgres/db/` (sqlc Go) | `db/queries/*.sql` | `make generate` (sqlc) |
| `internal/core/port/mocks/` (GoMock) | `internal/core/port/*.go` interfaces | `make mock` (mockgen) |

`.gitignore` entries covering these paths:

```gitignore
gen/
internal/adapter/outbound/postgres/db/
internal/core/port/mocks/
.env
bin/
.tools/
```

#### 1.5.3 Mock Strategy

GoMock (`go.uber.org/mock`, `mockgen`) is the project's mock framework. A mock is generated for every interface defined in `internal/core/port/`. Mocks live in `internal/core/port/mocks/` and are gitignored.

```text
make mock
  └─ mockgen -source=internal/core/port/repository.go   -destination=internal/core/port/mocks/repository_mock.go
  └─ mockgen -source=internal/core/port/publisher.go    -destination=internal/core/port/mocks/publisher_mock.go
  └─ mockgen -source=internal/core/port/cache.go        -destination=internal/core/port/mocks/cache_mock.go
  └─ ... (one invocation per port file)
```

Test files import the generated mocks directly — no hand-written test doubles.

#### 1.5.4 Docs Infrastructure

Developer documentation is the repository's Markdown: the README, ARCHITECTURE, this LLD and the `.claude` notes. No static-site generator is used.

#### 1.5.5 Dependency Direction and Component Class Diagram

```mermaid
---
config:
  layout: elk
---
classDiagram
    direction LR
    class HTTPHandler {
        +CreateWorkflow()
        +GetWorkflowById()
        +PublishDraft()
        +ArchiveWorkflow()
        +CloneWorkflow()
        +ValidateWorkflow()
    }

    class HTTPMiddleware {
        +TenantContext()
        +ValidatePlanQuotas()
    }

    class PublisherService {
        +PublishDraft()
        +CreateDraft()
        +ArchiveWorkflow()
        -validateAndCompile()
        -applyStructuralGuard()
        -validateAssignees()
    }

    class Validator {
        +ValidateBPMN()
        -checkCycles()
        -validateExtensions()
    }

    class DraftCompiler {
        +CompileToDSL()
        -buildGraph()
        -resolveSequenceFlows()
        -processGateways()
    }

    class PlanService {
        <<interface>>
        +EnforcePlanQuotas()
    }

    class MembershipService {
        <<interface>>
        +ValidateAssigneeEligibility()
    }

    class WorkflowRepository {
        <<interface>>
        +CreateWorkflowVersion()
        +GetWorkflowVersion()
        +UpdateActiveVersion()
        +ArchiveVersion()
    }

    HTTPHandler --> HTTPMiddleware : Uses middleware chain
    HTTPHandler --> PublisherService : Dispatches requests
    HTTPHandler --> Validator : Calls stateless validation

    PublisherService --> Validator : Validates BPMN
    PublisherService --> DraftCompiler : Compiles execution plan
    PublisherService --> PlanService : Verifies template quotas
    PublisherService --> MembershipService : Verifies assignee eligibility
    PublisherService --> WorkflowRepository : Persists workflow and versions

```

##### Core Component Descriptions

- **HTTPHandler (Inbound Adapter)**: Exposes REST APIs, enforces the 10 MiB request body cap on incoming payloads, validates request schemas, and delegates workflow management use cases to core services.
- **HTTPMiddleware (Inbound Adapter)**: Extracts gateway-injected identity headers (`x-tenant-id`, `x-user-id`, `x-tenant-roles`, etc.) and manages transactional session boundaries (such as configuring the PostgreSQL GUC for RLS).
- **PublisherService (Core Application Service)**: Orchestrates the draft compilation and publish lifecycle. Initiates database transactions, calls the validation engine and compiler, and verifies assignee eligibility via external ports.
- **DraftCompiler (Domain Service)**: Traverses the unmarshalled BPMN sequence flows to construct the compiled JSON DSL execution plan for the runtime.
- **Validator (Domain Service)**: Runs topological correctness rules (back-edge classification, guarded-loop checking, and gateway matching over the forward graph — see §4.4) on the parsed process definition.
- **Ports (WorkflowRepository, PlanService, MembershipService)**: Explicit interface contracts isolating the core business logic from database schema libraries (`sqlc`) and external HTTP services.

---

#### 1.5.6 Key Component File Mapping

- **publish.go**: Entrypoint orchestrator for publishing a draft workflow version.
- **validator.go**: Structural, semantic, metadata, and guarded-loop validation (back-edge classification + Tarjan SCC).
- **compiler.go**: Graph traversal engine mapping BPMN sequence flows to the JSON DSL execution steps.

#### 1.5.7 Interface Contracts (Ports)

To maintain clean architecture, core services rely on explicitly defined port interfaces located in `core/port/`:

- **`WorkflowRepository`**: Handles transaction boundaries and schema interactions (`GetDraft`, `CreateVersion`, `UpdateActiveVersion`).
- **`Transactor`**: Wraps `pgcommon.RunInTx`. Publish and the other serializable transactions require `SERIALIZABLE` isolation with retry on `40001`/`40P01` — the port interface must expose a `RunInTxWithRetry` method (or accept `pgx.TxOptions` + retry config) so `VersionService.Publish` can use `pgcommon.RunInTxWithRetry` without importing pgcommon directly. See §10.8.

---

### 1.6 Middleware Integration (`platform-gincommon`)

The Definition Service wires `platform-gincommon` in two tiers: observability middleware runs globally on every route (including `/healthz`, `/readyz`, and `/metrics`), while authentication and tenant-context middleware are scoped to the protected `/api` group only.

#### 1.6.1 HTTP Middleware Chain

```text
Incoming HTTP request
  → r.MaxMultipartMemory = 10 MiB (Gin router setting) — caps multipart form in-memory buffer; pairs with
                                                         LimitRequestBody for large-body protection
  → PanicRecoveryMiddleware     (gincommon) — catches panics, writes the library's problem 500 + platform_http_panics_total metric
  → RequestIDMiddleware         (gincommon) — reads x-request-id or generates UUID; echoes on response
  → TracingMiddleware           (gincommon) — starts OTel HTTP server span; stores trace_id in Gin context
  → CorrelationHeadersMiddleware(gincommon) — writes X-Trace-ID and X-Request-ID onto the response
  → MetricsMiddleware           (gincommon) — records platform_http_requests_total, platform_http_request_duration_seconds
  → LoggingMiddleware           (gincommon) — emits structured http_request log via Zap on completion
  → TimeoutMiddleware(30s)      (gincommon, innermost via Config.RequestTimeout) — sets the per-request deadline;
                                              answers 503 REQUEST_TIMEOUT only when the handler wrote nothing,
                                              and counts platform_http_request_timeouts_total{method,route}
  → [/healthz, /readyz — public; no further middleware; /metrics is served on the separate metrics port]
  → RequireIdentityHeaders       (service)   — returns 401 when x-tenant-id or x-user-id is missing or blank,
                                              the tenant header checked first
  → RequireAuth + ContextMiddleware (gincommon) — shared authentication; builds RequestContext{TenantID, UserID,
                                              Roles, TraceID} and stores it in the Gin context for handler access
  → RequireIdentity             (service)   — reads RequestContext from the Gin context, parses the tenant and
                                              user ids as UUIDs once (401 when either is not one), stores the
                                              typed identity for the handlers, and sets the validated GUC set
                                              (pgcommon.WithValidatedGUCSet) so the pgx pool injects
                                              app.tenant_id / app.user_id on every connection. Without it RLS
                                              fires against a NULL GUC and returns zero rows, so a request
                                              that reaches it without a RequestContext is refused with 500
                                              rather than served. Must follow ContextMiddleware.
  → LimitRequestBody            (service)   — wraps c.Request.Body with http.MaxBytesReader(10 MiB);
                                              reads exceeding the limit return *http.MaxBytesError →
                                              errResponse maps to 413 PAYLOAD_TOO_LARGE
  → RequireJSONContentType      (service)   — returns 415 UNSUPPORTED_MEDIA_TYPE for a request with a body whose
                                              Content-Type is not application/json
  → [read endpoints — GET /workflows, GET /workflows/:id, ...]
  → [mutating endpoints — POST / PUT / DELETE]
  → handler                     — checks x-tenant-roles; returns 403 if the caller lacks
                                  tenant_admin or tenant_owner, before any work is done
```

On the authenticated API group the steps run in this order: the identity header check, the shared authentication and context step, identity parsing, the body limit, and the content-type check. Identity parsing runs once, after the shared context step, because it needs the request context that step builds. A request that reaches it without a context is a wiring fault and is refused with 500 rather than served. The idempotency step and the role check run per route, after these steps, with the role check before a stored answer is replayed. The content-type check runs last, so a request that fails identity is answered 401 whatever its Content-Type. The body limit applies when a handler reads the body. A request whose body is not `application/json` is refused with 415 before any handler reads the body, so it is never answered 413.

The router answers a request that no handler serves itself, after the global observability middleware and before any authentication: a path no route serves is `404 NOT_FOUND`, and a path that a route serves for other methods only is `405 METHOD_NOT_ALLOWED` with an `Allow` header that lists those methods. A path is matched exactly, so one with a trailing slash is an unknown path and answers `404`; the service never redirects. The router matches the raw path, so an encoded slash never reads as a path separator or as part of the internal prefix, and a path that contains an encoded slash (`%2F` in either letter case) answers `404 NOT_FOUND` before any authentication. The probes answer on their exact paths with `GET` only, so `HEAD` and every other method on `/healthz` or `/readyz` is `405`. No identity header is needed to see either answer. In the dev environment the documentation routes of §3.4 are public as well, and no other environment registers them.

```mermaid
  flowchart TD
    A[Incoming HTTP Request]
        --> B[Core Middleware]

    subgraph B [Core Middleware]
        B1[Panic Recovery]
        B2[Request ID]
        B3[Tracing]
        B4[Correlation Headers]
        B5[Metrics]
        B6[Logging]

        B1 --> B2 --> B3 --> B4 --> B5 --> B6
    end

    B --> C{Endpoint Type}

    C --> D[Public Endpoints]
    D --> D1["/healthz<br/>/readyz<br/>/metrics"]

    C --> E[Authenticated Endpoints]

    E --> EH[RequireIdentityHeaders]
    EH --> F[RequireAuth]
    F --> G[ContextMiddleware]
    G --> GG[RequireIdentity]
    GG --> GH[LimitRequestBody]
    GH --> GC[RequireJSONContentType]

    GC --> H{Operation Type}

    H --> I[Read Endpoints]
    I --> J[Handler]

    H --> K[Mutating Endpoints<br/>POST / PUT / DELETE]
    K --> L["Role check in the handler<br/>(tenant_admin / tenant_owner)"]
    L --> J

    classDef middleware fill:#eef,stroke:#447;
    classDef auth fill:#efe,stroke:#474;
    classDef handler fill:#fee,stroke:#744;

    class B1,B2,B3,B4,B5,B6 middleware;
    class EH,F,G,GG,GH,GC,L auth;
    class J handler;
```

Tracing starts once at startup, before the metrics identity is fixed and before any pool or collector exists. Every span and every metric carries the same service name, domain (`workflow`) and environment (`APP_ENV`). Trace export can be turned off with `OTEL_EXPORTER_OTLP_ENDPOINT=none`; trace and request IDs still work.

**Graceful shutdown sequence** (LIFO):

```text
1. OS signal received
2. Readiness fails (`/readyz` answers 503) and the pod waits `SHUTDOWN_DRAIN_DELAY` (default 5 s), so the gateway and the Execution Service drop it from their endpoint lists
3. Background jobs (the violation exporter and the tenant purger) are cancelled
4. HTTP server, then the metrics server: stop accepting new connections and finish in-flight requests
5. The service waits for the violation exporter and the tenant purger to return, so neither is mid-query when the pools close; steps 4 and 5 are together bounded by one `SHUTDOWN_GRACE` (default 30 s), and a worker still running when it ends is logged at Warn
6. DB pools: each drains within its own `SHUTDOWN_POOL_DRAIN_TIMEOUT` (default 10 s), the application pool first, then the system pool
7. Valkey client closed
8. gincommon.Shutdown(logger)   — flushes OTel HTTP spans + Zap buffer (platform-gincommon/v2)
```

Tracing and the log buffer flush last, so spans written while the pools drain are exported. The sequence drains and closes both pools. The drain delay, the grace and two pool drains stay within the pod's termination grace period (5 + 30 + 2 x 10 s against 60 s). A listener that fails to bind or stops with an error marks the service draining and stops it at once, without waiting for `SHUTDOWN_DRAIN_DELAY`, then runs the remaining shutdown steps, and the process exits non-zero; a panic in a long-lived goroutine is recovered and logged, and does not stop the others. The violation exporter and the tenant purger are restarted one second after a panic; a panic in any other long-lived goroutine is logged and the goroutine is not restarted. The startup role check tolerates a schema that is not migrated yet.

**Request deadline** (30 s): every request runs under it. A deadline that passes, or a caller that disconnects, while the service is parsing BPMN, resolving modules or reading the database answers `503 UPSTREAM_UNAVAILABLE`. The event ingest answers `500` instead, so the consumer retries (§3.3.17). The shared library answers `503` with the code `REQUEST_TIMEOUT` only when the deadline has passed and the handler has written nothing. The event ingest is the one route that can get it, because its success is a `200` without a body (§3.3.17). `platform_http_request_timeouts_total` counts those answers apart from other 5xx errors. The deadline runs innermost in the middleware chain, so the metrics, the access log and the server span record the status the client receives.

#### 1.6.1.1 Logger

`logger.NewLogger(cfg.AppEnv)` from `platform-gincommon` builds the one `port.Logger` (`Debug/Info/Warn/Error/Fatal(msg string, fields map[string]any)`). The same instance is the gincommon `Config.Logger` and the logger of every service and adapter, so middleware and application logs share one format and level. No adapter type exists in this service.

#### 1.6.2 gincommon Environment Variables (Definition Service)

| Variable | Value (production) | Purpose |
| --- | --- | --- |
| `APP_ENV` | `prod` | Required; one of `local`, `dev`, `test`, `staging`, `prod`, and any other value fails startup. Sets Gin release mode, Zap production format, OTLP TLS, and the metrics `environment` label |
| `BUILD_VERSION` | Set via `-ldflags` at build | Prometheus `platform_build_info` gauge and OTel `service.version` |
| `OTEL_SERVICE_NAME` | `workflow-definition-service` | OTel `service.name` attribute on all spans |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | `otel-collector:4317` | OTLP/gRPC collector address (in-cluster) |
| `OTEL_EXPORTER_OTLP_INSECURE` | `false` | TLS required in production (collector uses mutual TLS) |
| `OTEL_TRACES_SAMPLER_RATIO` | `0.1` | 10 % head sampling; increase to `1.0` for full trace debugging |

**Startup configuration.** `APP_ENV` is required and is one of `local`, `dev`, `test`, `staging`, `prod`; a missing or any other value stops startup. A `.env` file is read in `local` and `dev` only; `local` otherwise carries the requirements of a deployed environment, and only `dev` relaxes them. A setting that does not parse (a port with trailing text, a malformed duration) stops startup, and so does a zero or negative duration for any timeout or TTL; every problem is reported in one error, not the first. Outside `dev` the service also refuses to start without `VALKEY_ADDR`, the Org & Membership base URL, a plan limit source (the Entitlements base URL `ENTITLEMENTS_BASE_URL`, or the Catalog / Admin Config base URL `CATALOG_ADMIN_BASE_URL`), the Execution Service URL, and the OpenBao address and token; `prod` additionally requires `SYSTEM_DATABASE_URL`. A plan limit source is required because a replica that cannot read a limit answers `503` on every request that needs one. When both addresses are set, Entitlements is the source and the plan table is not read. In `dev` an empty upstream address disables that integration. An empty Execution Service address skips the archive guard and pauses no tasks. An empty Org & Membership address skips the publish-time eligibility check. An empty OpenBao address makes credential writes and deletes answer `503 UPSTREAM_UNAVAILABLE`. With both the Entitlements and the Catalog / Admin Config address empty there is no plan limit source, so every request that needs a plan limit answers `503 UPSTREAM_UNAVAILABLE`. Startup logs the plan limit source it chose at Info: `entitlements` or `plan_table`, with a field saying that the plan table is ignored when both addresses are set. Startup logs a Warn when no source is configured. `OTEL_*` settings are read by the platform library alone, not by the service. The `PG_*` pool settings are read by the platform library alone as well: a malformed value there is reported as a startup warning and the default is used, and it does not stop startup.

**Defaults.** In `dev` an unset `VALKEY_ADDR` defaults to `localhost:6379` so the local stack starts without extra setup; every other environment must set it. The migration connection uses `MIGRATION_DATABASE_URL`, which `migrate` always requires: it never falls back to `DATABASE_URL`, which may point at PgBouncer, and without it `migrate` stops before connecting. The system pool uses `SYSTEM_DATABASE_URL` when set and `DATABASE_URL` otherwise; `prod` requires it. `OPENBAO_MOUNT` defaults to `secret`. `TENANT_PURGE_INTERVAL` defaults to `24h` and `TENANT_PURGE_BATCH` to `100`. `MEMBERSHIP_CLIENT_TIMEOUT` defaults to `10s`, and `CATALOG_CLIENT_TIMEOUT`, `SECRETS_CLIENT_TIMEOUT` and `EXECUTION_CLIENT_TIMEOUT` to `5s`. `PLAN_TABLE_TTL` defaults to `10m`. `ENTITLEMENTS_CLIENT_TIMEOUT` defaults to `5s`, `ENTITLEMENTS_CACHE_TTL` to `60s` and `ENTITLEMENTS_FRESHNESS_BOUND` to `10m`; the bound is the limit of the fallback after a failed read, and it must not be shorter than the cache TTL. `RLS_VIOLATION_EXPORT_INTERVAL` defaults to `30s` and `RLS_VIOLATION_RETENTION` to 7 days.

**Value parsing.** For the service's own settings, a boolean setting accepts `1`, `t`, `T`, `TRUE`, `true`, `True`, `0`, `f`, `F`, `FALSE`, `false` or `False`; any other value stops startup. `HTTP_PORT` and `METRICS_PORT` must be between 1 and 65535. A setting set to an empty string is treated as unset and takes its default, as does a text setting of only spaces, so an empty value cannot switch a setting off. For an upstream address in `dev`, unset means the integration is off. `CONNECTOR_ALIAS_ALLOWED_HOSTS` is a comma-separated list; spaces around an entry and empty entries are ignored, and a list with no entry rejects every alias write.

#### 1.6.3 Response Headers (gincommon-injected)

Every HTTP response carries:

| Header | Value |
| --- | --- |
| `X-Request-ID` | The request id (§3.1, `x-request-id`) |
| `X-Trace-ID` | The server span's trace id (§3.1, `traceparent`) |

Handlers read the tenant, user and roles from the request's verified identity (§8.2).

---

### 1.7 Database Pool Integration (`platform-pgcommon`)

The Definition Service uses `platform-pgcommon` as the single source of truth for PostgreSQL connectivity. A single `*pgcommon.Pool` is created at startup, passed into any component that needs a DB connection, and closed during graceful shutdown.

#### 1.7.1 Pool Construction

`pgcommon.NewPool` is called once in `cmd/server/main.go` after config is loaded. It pings the database at construction — if unreachable, startup fails immediately, unless `DATABASE_FALLBACK_URL` is set. That setting is optional: when `DATABASE_URL` cannot connect at startup, the application pool connects through the fallback without PgBouncer mode, and when both fail startup stops. The system pool has no fallback.

```go
base, warnings := pgcommon.ConfigFromEnv()   // PG_MAX_CONNS, PG_MIN_CONNS, PG_BOUNCER_MODE, PG_SLOW_QUERY_THRESHOLD,
                                              // PG_STATEMENT_TIMEOUT, PG_LOCK_TIMEOUT, PG_POOL_NAME
base.Logger = newPGCommonLogger(log)          // pglogger.go — see below
base.Tracer = gincommon.NewSpanTracer(cfg.OTELServiceName)

app := base
app.DSN = cfg.DatabaseURL
app.GUCProvider = pgcommon.GUCSetFromContext

system := base                                // the BYPASSRLS pool for global-catalog writes and the violation log
system.DSN = cfg.SystemDSN()
system.MaxConns, system.MinConns = 3, 0
system.PoolName = "system"                    // platform_db_* tells the two pools apart
system.PGBouncerMode = true                   // simple protocol whatever the app pool does
system.GUCProvider = nil                      // a BYPASSRLS role must see every tenant

pool, err := pgcommon.NewPool(ctx, app)
```

> The pool settings have one implementation, `pgcommon.ConfigFromEnv`; invalid values are logged as startup warnings. **After both pools exist the service reads each pool's role and refuses to start** when the application role is a superuser or has `BYPASSRLS` (in every environment), or when the system role cannot bypass row-level security or cannot write the module, starter and violation-log tables outside dev, local and test or whenever `SYSTEM_DATABASE_URL` is set; dev without it logs a warning. The local stack (`scripts/init-db.sql`) creates the split roles, so row-level security is exercised locally.
>
> **`Config.Logger` is wired** via `cmd/server/pglogger.go`'s `pgCommonLogger`, which adapts this service's own `port.Logger` (`map[string]any` fields) to `platform-pgcommon`'s public `pkg/domain.Logger` interface (`Debug/Info/Warn/Error(msg string, fields ...domain.Field)`), converting the variadic `Field` slice into a map. Wired into every `pgcommon.Config` construction site (`newDBPool`/`newSystemDBPool` both), so slow-query warnings and GUC-injection failures flow through the service's real logger. Both pools carry the shared span tracer, so every query exports a `db.query` span through the same pipeline as HTTP spans.

The shutdown sequence (§1.6.1) drains and closes both pools after all servers have stopped.

#### 1.7.2 RLS GUC Injection

`platform-pgcommon` injects PostgreSQL GUC parameters (`app.tenant_id`, `app.user_id`, `app.tenant_roles`) automatically on every connection acquired from the pool, using the value stored in the request context by the GUC middleware.

**Middleware responsibility.** After the gateway headers are read, the identity middleware parses `x-tenant-id` and `x-user-id` as UUIDs and sets the GUC set (`app.tenant_id`, `app.user_id`, `app.tenant_roles`) on the request context through `pgcommon.WithValidatedGUCSet`. A header that is missing, not a UUID, or not acceptable to the library answers `401 UNAUTHORIZED` before any handler or database access.

#### 1.7.3 Readiness Check

A draining pod answers `/readyz` with 503 first, without checking the database (§3.3.16). Otherwise `/readyz` checks the database pool and pings Valkey, but only the database decides readiness: it returns `503 Service Unavailable` when the pool is unhealthy, and `200` with `"cache":"degraded"` when Valkey is unreachable. Compiled-plan reads fail open, so a Valkey failover must not take every pod out of rotation and stop plan serving. A pod also starts while Valkey is down, logging a warning, because the client reconnects on its own.

```go
func readyzHandler(pool *pgcommon.Pool, cache port.CacheStore, draining *atomic.Bool) gin.HandlerFunc {
    return func(c *gin.Context) {
        if draining.Load() {
            c.JSON(http.StatusServiceUnavailable, gin.H{"status": "draining"})
            return
        }
        hs := pool.Health(c.Request.Context())
        if !hs.Healthy {
            c.JSON(http.StatusServiceUnavailable, gin.H{
                "status": "unavailable",
                "db":     "unreachable",
            })
            return
        }
        cacheState := "ok"
        if err := cache.Ping(c.Request.Context()); err != nil {
            cacheState = "degraded"
        }
        c.JSON(http.StatusOK, gin.H{
            "status":         "OK",
            "cache":          cacheState,
            "db_utilization": hs.Utilization,
            "db_conns":       hs.AcquiredConns,
            "db_max_conns":   hs.MaxConns,
        })
    }
}
```

#### 1.7.4 Environment Variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `DATABASE_URL` | — | Full pgx DSN (`postgres://user:pass@host:5432/db`) |
| `PG_MAX_CONNS` | `10` | Pool ceiling (read by `platform-pgcommon`) |
| `PG_MIN_CONNS` | `2` | Minimum idle connections (`0` under PgBouncer) |
| `PG_SLOW_QUERY_THRESHOLD` | `200ms` | Slow-query log threshold |
| `PG_STATEMENT_TIMEOUT` | `0` (server setting) | Per-transaction statement timeout; a cancelled query answers `503` |
| `PG_LOCK_TIMEOUT` | `0` (server setting) | Per-transaction lock timeout |
| `PG_POOL_NAME` | `default` | `pool` label of the application pool; the system pool is `system` |
| `PG_BOUNCER_MODE` | `false` | PgBouncer transaction-pooling mode for the application pool (the system pool always uses it) |
| `SHUTDOWN_GRACE` | `30s` | Bound on finishing in-flight HTTP requests at shutdown, shared with the metrics server |
| `SHUTDOWN_POOL_DRAIN_TIMEOUT` | `10s` | Bound on each pool drain |

#### 1.7.5 Prometheus Metrics

The metrics identity is fixed before the pool is created, so the pool registers its collectors under the same `domain`, `service` and `environment` as every other series. Database queries export `db.query` spans through the same pipeline as HTTP spans.

| Metric | Type | Description |
| --- | --- | --- |
| `platform_db_queries_total` | Counter | Queries executed, by `pool`, `operation` and `outcome` |
| `platform_db_query_duration_seconds` | Histogram | Query latency |
| `platform_db_pool_acquires_total` | Counter | Connection acquires, by `outcome` |
| `platform_db_pool_acquire_duration_seconds` | Histogram | Time waiting for a connection from the pool |
| `platform_db_slow_queries_total` | Counter | Queries exceeding `SlowQueryThreshold` |
| `platform_db_transaction_retries_total` | Counter | Transaction retries |
| `platform_db_transaction_retries_exhausted_total` | Counter | Retries that exhausted their budget without succeeding |

All of the above, §6.1.1's pool gauges, and this service's own `workflow_definition_service_*` metrics land on the same `gincommon.MetricsRegisterer()`, exposed together on the `/metrics` endpoint.

### 1.8 Events and Startup Migration

The Definition Service publishes no events and keeps no outbox (§7.2). `platform-events` supplies only the typed envelope that inbound events arrive in (§1.8.2).

#### 1.8.1 Schema Migration

The server does not migrate at boot. The chart's pre-install and pre-upgrade hook runs `/server migrate` (`make migrate` locally), which applies the service's domain migrations through `platform-pgcommon`'s `migrate.Runner` before the Deployment rolls out:

```go
svcRunner := &migrate.Runner{
    FS:              migrations.FS,
    DSN:             cfg.MigrationDSN(),
    MigrationsTable: "wf_definition_migrations",
}
if err := svcRunner.Up(ctx); err != nil {
    return fmt.Errorf("domain migrations: %w", err)
}
```

The migrate command loads and validates the same configuration as the server (§1.6.2). The migration Job is given every setting the server requires in its environment. A configuration error stops the command before any migration runs.

The service's own tracking table, `wf_definition_migrations`, coexists with any `pgcommon_migrations` table, with no version-number collisions.

**Migration file format:** `db/migrations/NNNN_name.up.sql` / `NNNN_name.down.sql` pairs (golang-migrate convention). No goose annotations. The pgx/v5 driver executes each file as a single unit, so PL/pgSQL function bodies with semicolons inside `$$...$$` blocks work without any special delimiters.

On application startup the tracing initialisation runs first, then the pool is built and `observability.Register(cfg.OTELServiceName, cfg.BuildVersion, pool)` registers the metrics. `observability.Register` needs the constructed `*pgcommon.Pool` (for `PoolStatsCollector`), so it runs after `newDBPool` — see §1.7.5.

#### 1.8.2 Inbound Event Ingest (HTTP)

Inbound domain events are consumed by the shared workflow-events consumer service, which forwards each envelope over HTTP to `POST /api/v1/internal/events`. The handler injects the RLS tenant context (`pgcommon.WithGUCSet`) from the envelope `tenant_id` — the same manual-injection pattern every internal route uses (§3.4, §14) — and dispatches by `env.Type` to the handler for that type. Redelivery is absorbed by handler idempotency (§2.3.1, §10.9). See §7.4 for the full flow.

#### 1.8.3 Prometheus Metrics

| Metric | Type | Description |
| --- | --- | --- |
| `workflow_definition_service_internal_events_ingest_total` | Counter | Inbound envelopes received at `POST /api/v1/internal/events` (labels: `event_type`, `result`). `event_type` is the envelope type of a handled type and `unknown` for a type with no handler. `result` is `ok`, `bad_payload`, `decode_failed` or `error` (§6.1.1) |

---

**Import rules enforced by `go-arch-lint`**:

- `core/domain` imports nothing outside stdlib.
- `core/port` imports only `core/domain`.
- `core/service` imports only `core/domain` and `core/port`.
- `adapter/*` imports `core/port` (to implement) and `core/domain` (types).
- `bpmn_compiler/bpmncore` imports `core/domain` only.
- `bpmn_compiler/validator` imports `core/domain` and `bpmn_compiler/bpmncore`.
- `bpmn_compiler/element` imports `core/domain`, `bpmn_compiler/bpmncore`, and `bpmn_compiler/validator`.
- `bpmn_compiler` (root) imports all three sub-packages plus `core/domain` and `core/port`.
- Nothing in `core/` or `bpmn_compiler/` imports from `adapter/`.

### 1.9 Valkey Cache Integration

The service uses Valkey 8.0 (Redis-compatible, via `github.com/redis/go-redis/v9`) as an in-process performance layer and distributed coordination store. It is a pure operational dependency — it holds no primary data and is not part of the recovery point objective (RPO).

#### 1.9.1 What IS Cached

| Purpose | Key format | TTL | Invalidated by |
| --- | --- | --- | --- |
| Compiled workflow plan | `wf:plan:<tenantID>:<versionID>` | 1 h | Archive, or a membership revocation that marks the version invalid (key deleted); only published, valid versions are cached, and the entry is deleted again when a re-read after the write finds the version no longer published and valid |
| Idempotency key | `idem:<tenantID>:<userID>:<method>:<path>:<idempotency-key>` | 24 h | Not invalidated — expires naturally; only 2xx responses are cached |
| Idempotency pending marker | `idem:<tenantID>:<userID>:<method>:<path>:<idempotency-key>:pending` | 1 min | Taken before the handler runs and released when it finishes; a concurrent request with the same key is refused |
| Draft-edit lock | `draft-lock:<tenantID>:<workflowID>` | 30 s | Taken for the duration of a save with a per-save token and released only by that token, so a save that outlived the lock cannot delete the next editor's. A failed release never fails a save that committed, and the lock expires on its own after 30 s |

The compiled-plan cache is populated lazily: on the first internal compiled-plan read (§3.4.1) after a version is published, the plan is fetched from Postgres and written to Valkey. Subsequent requests on the same version hit the cache without a DB round-trip.

After writing an entry the service reads the version again and deletes the entry when the version is no longer `PUBLISHED` and valid, or when that read fails, so a revocation that runs between the first read and the write leaves no entry. A published version that is marked not valid is never cached. A cache hit is served without a status check. A cached published plan can outlive an archive or a membership revocation, by at most `CACHE_COMPILED_PLAN_TTL`, only when a delete fails; the TTL bounds that window. A failed delete does not fail a compiled-plan read or an archive. On a membership revocation event it makes the ingest answer `500` after the tasks are paused, so the consumer redelivers the event (§7.4.2).

**Valkey client timeouts**: the client bounds opening a connection at `VALKEY_DIAL_TIMEOUT` (default 2 s) and each command at `VALKEY_READ_TIMEOUT` and `VALKEY_WRITE_TIMEOUT` (default 1 s), as §1.9.4 lists. A timeout is a cache miss and the request falls through to Postgres. The startup check and the `/readyz` cache check use a separate Valkey client that makes one attempt and never retries, so an unresponsive Valkey delays `/readyz` by at most the read timeout before it reports `"cache":"degraded"`. The client the cache operations use keeps the default of three retries. The readiness probe's timeout is longer than the one-attempt bound. A failed startup check is logged at Warn and the service starts without the cache. A failed `/readyz` ping is logged at Warn and counted in `workflow_definition_service_readiness_cache_ping_failures_total`.

#### 1.9.2 What is NOT Cached

- **Workflow list / metadata** — `GET /workflows`, `GET /workflows/:id` always reads from Postgres.
- **Raw `bpmn_xml`** — stored only in Postgres; never cached.
- **Workflow version history** — always from Postgres.
- **Assignee eligibility** — checked live against Org & Membership at publish time; not cached. The address `ORG_MEMBERSHIP_BASE_URL` is required in every environment except `dev`; in `dev` it may be unset, and publish then skips the membership check and accepts well-formed assignee ids unverified (an id that is not a valid UUID version 7 is refused as `ASSIGNEE_INELIGIBLE` regardless). A refusal is logged with the user, department, required level and the `reason` Org & Membership gives (`member_not_active`, `not_member`, `department_not_active`, `not_in_department`, `level_insufficient`).

#### 1.9.3 Cache Failure Behaviour

| Scenario | Behaviour |
| --- | --- |
| Compiled-plan cache miss (normal) | Falls through to Postgres; response is back-filled into Valkey before returning |
| Idempotency cache set failure | Logged at `WARN`; request continues without caching — duplicate protection is degraded, not lost |
| Draft-edit lock held by another save | The save is refused at once with `409 DRAFT_CONCURRENCY` and without `current_record_version`, because the holder's result is not yet known; the client reads the draft again and retries |
| Draft-edit lock release fails | A save that committed never fails because of it; the lock expires on its own after 30 s |
| Draft-edit lock: Valkey unavailable | Lock acquisition fails; handler returns `503 Service Unavailable` rather than silently proceeding without the lock |
| Valkey fully down | `/readyz` stays `200` and reports `"cache":"degraded"` (§3.3.16); the pod stays in rotation and serves plans from Postgres |

#### 1.9.4 Environment Variables

| Variable | Default | Purpose |
| --- | --- | --- |
| `VALKEY_ADDR` | — (`localhost:6379` in `dev`) | ElastiCache endpoint (host:port) |
| `CACHE_COMPILED_PLAN_TTL` | `1h` | TTL for compiled-plan cache entries |
| `IDEMPOTENCY_TTL` | `24h` | TTL for the idempotency response cache of the public mutation routes |
| `VALKEY_DIAL_TIMEOUT` | `2s` | Bound on opening a connection |
| `VALKEY_READ_TIMEOUT` | `1s` | Per-command read timeout; a timeout is treated as a cache miss |
| `VALKEY_WRITE_TIMEOUT` | `1s` | Per-command write timeout |

The draft-edit lock lasts 30 s and is not a setting.

---

## 2. Database Schema

The database uses PostgreSQL Row-Level Security (RLS) to enforce strict multi-tenant isolation. Under this system, all queries are automatically filtered by `tenant_id` at the database level, preventing cross-tenant data leaks.

### 2.1 Table Schema Definitions

```mermaid
erDiagram
    direction LR

    WORKFLOW {
        UUID id PK
        UUID tenant_id
        UUID created_by_user_id
        VARCHAR template_key
        VARCHAR name
        TEXT description
        UUID active_version_id FK
        BIGINT record_version
        TIMESTAMPTZ created_at
        TIMESTAMPTZ updated_at
    }

    WORKFLOW_VERSION {
        UUID id PK
        UUID workflow_id FK
        UUID tenant_id
        ENUM status
        TEXT bpmn_xml
        JSONB compiled_plan_json
        TEXT artifact_hash
        INT version_number
        TIMESTAMPTZ published_at
        UUID created_by_user_id
        BOOLEAN is_valid
        JSONB validation_errors_json
        JSONB module_refs "library module versions this version resolved"
        BIGINT record_version
        TIMESTAMPTZ created_at
        TIMESTAMPTZ updated_at
    }

    WORKFLOW_NODE_ASSIGNEE {
        UUID id PK
        UUID tenant_id
        UUID workflow_version_id FK
        VARCHAR node_key
        UUID user_id
        TEXT department_id
        VARCHAR role
        TIMESTAMPTZ created_at
    }

    WORKFLOW ||--o{ WORKFLOW_VERSION : has_versions
    WORKFLOW_VERSION ||--o{ WORKFLOW_NODE_ASSIGNEE : defines_assignees
    WORKFLOW ||--o| WORKFLOW_VERSION : active_version
```

Reusable modules and starter workflows (§3.3.18/§3.3.19, §10.16):

```mermaid
erDiagram
    direction LR

    WORKFLOW_MODULE {
        UUID id PK
        UUID tenant_id "NULL iff scope='global'"
        VARCHAR scope "'global' | 'tenant'"
        VARCHAR name
        TEXT description
        VARCHAR process_id "fixed for every version; what calledElement names"
        UUID active_version_id FK
        BIGINT record_version
        TIMESTAMPTZ created_at
        TIMESTAMPTZ updated_at
    }

    WORKFLOW_MODULE_VERSION {
        UUID id PK
        UUID module_id FK
        UUID tenant_id "denormalized from parent, NULL iff scope='global'"
        VARCHAR scope
        ENUM status "DRAFT | PUBLISHED | ARCHIVED"
        TEXT bpmn_xml
        VARCHAR process_id "the bpmn:process id callActivity references"
        INT version_number
        BOOLEAN is_valid
        JSONB validation_errors_json
        TIMESTAMPTZ published_at
        UUID created_by_user_id
        BIGINT record_version
        TIMESTAMPTZ created_at
        TIMESTAMPTZ updated_at
    }

    WORKFLOW_TEMPLATE {
        UUID id PK
        UUID tenant_id "NULL iff scope='global'"
        VARCHAR scope "'global' | 'tenant'"
        VARCHAR name
        TEXT description
        VARCHAR category
        TEXT bpmn_xml
        UUID source_workflow_version_id "informational only, no FK cascade"
        UUID created_by_user_id
        BIGINT record_version
        TIMESTAMPTZ created_at
        TIMESTAMPTZ updated_at
    }

    WORKFLOW_MODULE ||--o{ WORKFLOW_MODULE_VERSION : has_versions
    WORKFLOW_MODULE ||--o| WORKFLOW_MODULE_VERSION : active_version
```

```mermaid
erDiagram
    direction TB

    PROCESSED_EVENT {
        UUID event_id PK
        TEXT consumer PK
        TEXT event_type
        TIMESTAMP processed_at
    }
```

The full database DDL migrations and RLS policies are documented in [Appendix A: Database Migration Scripts](#appendix-a-database-migration-scripts).

---

### 2.1.1 Schema integrity rules

- Every time column is `TIMESTAMPTZ`. `created_at` and `updated_at` are `NOT NULL DEFAULT now()`; `published_at` is null until a publish.
- A child row names its parent by the pair (parent id, `tenant_id`): a version names its workflow, an assignee names its version, a workflow names its active version and a tenant module version names its module. A row cannot point at another tenant's parent whatever the application sends. Deleting the active version clears only the active pointer, never the workflow's tenant. A module version also names its module together with its scope, so a global version belongs to a global module only and a tenant version to a tenant module only; this is what holds a global version, whose `tenant_id` is NULL, to its module.
- The parent key of a child (`workflow_version.workflow_id`, `workflow_module_version.module_id`, `workflow_node_assignee.workflow_version_id`) is `NOT NULL`, so a row read back always has a parent.
- `record_version` is positive on every table that carries it.

### 2.2 Data Model

#### `workflow`

| Column | Type | Notes |
| --- | --- | --- |
| `id` | UUID | Primary key |
| `tenant_id` | UUID | Tenant isolation key |
| `created_by_user_id` | UUID | Creator (admin) |
| `template_key` | VARCHAR(255) | Business identifier (e.g. `tender-review`) |
| `name` | VARCHAR(255) | Workflow template name |
| `description` | TEXT | Optional description |
| `active_version_id` | UUID | Foreign key pointing to the current published version |
| `record_version` | BIGINT | Monotonic optimistic-lock counter (starts at 1, incremented by trigger on every update) |
| `created_at` | TIMESTAMPTZ | Creation timestamp |
| `updated_at` | TIMESTAMPTZ | Last update timestamp |

**Constraints**:

- Unique `(tenant_id, template_key)`

**Rules**:

- **Optimistic locking via `record_version`**: `PUT /workflows/:id/draft` supplies the token via the `If-Match: "<record_version>"` header (preferred) or the `record_version` body field (§10.11). The update query filters on `AND record_version = :client_version`; if another update has been applied in the interim, `RowsAffected = 0` → `DRAFT_CONCURRENCY` (409). Using a monotonic counter rather than `updated_at` avoids false negatives from sub-millisecond concurrent writes.

**Purpose**:
Stores the logical workflow definition independent of versions.

---

#### `workflow_version`

| Column | Type | Notes |
| --- | --- | --- |
| `id` | UUID | Primary key |
| `workflow_id` | UUID | Foreign key referencing `workflow(id)` (cascades on delete) |
| `tenant_id` | UUID | Tenant isolation key |
| `status` | ENUM | Version status: `DRAFT`, `PUBLISHED`, `ARCHIVED` |
| `bpmn_xml` | TEXT | Raw BPMN XML source |
| `compiled_plan_json` | JSONB | Pre-compiled JSON DSL execution plan |
| `artifact_hash` | TEXT | Normalized SHA-256 hash for change detection |
| `version_number` | INT | Monotonically increasing version number (NULL on DRAFT rows) |
| `published_at` | TIMESTAMPTZ | Publish timestamp |
| `created_by_user_id` | UUID | Version author |
| `is_valid` | BOOLEAN | Assignee validity flag (default true). Set to `false` when a default assignee loses department membership. Versions with `is_valid = false` cannot start new instances. |
| `validation_errors_json` | JSONB | Array of `{"node_id", "error"}` objects written when `is_valid` becomes false. Null when valid. |
| `record_version` | BIGINT | Monotonic optimistic-lock counter (starts at 1, incremented by trigger on every update) |
| `created_at` | TIMESTAMPTZ | Creation timestamp |
| `updated_at` | TIMESTAMPTZ | Last update timestamp |

**Rules**:

- **Only one draft per workflow**: A unique index `idx_wv_single_draft` enforces that at most one draft exists per workflow.
- **Drafts have NULL version numbers**: The version number is assigned atomically at publish time.
- **Published/archived versions must have a version number**: Enforced by constraint `chk_version_number_on_publish`.
- **Published versions are immutable to user**: State edits are only permitted on the active draft.
- **Version numbers are unique per workflow**: Index `uq_workflow_version_published` enforces uniqueness for non-null version numbers.
- **Optimistic locking via `record_version`**: `PUT /workflows/:id/draft` supplies the token via `If-Match: "<record_version>"` header (preferred) or the `record_version` body field (§10.11). The update query filters on `AND record_version = :client_version`; if the row has been concurrently modified, `RowsAffected = 0` → `DRAFT_CONCURRENCY` (409). Using a monotonic counter rather than `updated_at` avoids false negatives from sub-millisecond concurrent writes.

---

#### `workflow_node_assignee`

A **denormalized reverse index** that inverts the compiled DSL's `default_assignees` lists from "version → assignees" to "assignee → versions". Because a node may have multiple default assignees, **one row is stored per (node, user) pair**, and only for a stage that creates a human task; a send task, a receive task or a connector stage keeps its free-text group and user in the plan and stores no row, because nothing is routed to a person there and the `role` column holds an IAM role level of at most 64 characters. All rows for a version are inserted atomically during the publish transaction from the same data that produces the `compiled_plan_json`, and the two must never diverge.

**Why this table exists**: When a `DepartmentMembershipRevoked` event arrives, the system must answer: *"Which published workflow versions reference user X in department Y?"* Without this table, every event would require scanning the `compiled_plan_json` JSONB of every `workflow_version` row, traversing nested `departments[] → stages[] → default_assignees[]` paths — a query pattern that GIN indexes cannot efficiently support. This table reduces that operation to a single btree index scan on `(user_id, tenant_id)`.

> [!NOTE]
> This table is **read-only after publish**. It is never updated independently of the compiled DSL. If a default assignee needs to change, a new version must be published, which creates new rows in this table.

| Column | Type | Notes |
| --- | --- | --- |
| `id` | UUID | Primary key |
| `tenant_id` | UUID | Tenant isolation key |
| `workflow_version_id` | UUID | Foreign key referencing `workflow_version(id)` (cascades on delete) |
| `node_key` | VARCHAR(255) | Key of the workflow step |
| `user_id` | UUID | Assigned user |
| `department_id` | VARCHAR(255) | Department identifier from the BPMN lane configuration. Format is determined by the workflow admin; current examples (e.g. "design", "qa-hse") are placeholders. Revisit when the Org & Membership service LLD is complete. |
| `role` | VARCHAR(64) | IAM role level for eligibility validation. Passed as `required_level` to the Org & Membership eligibility read at publish time. Maps to the IAM role tier (e.g. "preparator", "reviewer", "approver"). |
| `created_at` | TIMESTAMPTZ | Creation timestamp |

---

### 2.2.2 Table and Column Details

1. workflow Table

    id (UUID): Primary key, utilizing globally unique identifiers to prevent ID exhaustion and coordinate seamlessly with multi-tenant data boundaries.

    tenant_id (UUID): Strict tenant identifier. Crucial for the PostgreSQL RLS policy filter.

    created_by_user_id (UUID): The tenant admin who created the root workflow entity. Provides root-level lineage.

    template_key (VARCHAR): The template's key within its tenant (e.g. `tender-review`), a human-readable handle that is unique per tenant. It names the template only: it never reaches the Execution Service, whose instance business key is a different identifier (an instance is addressed by its subject and business key, unique per tenant, subject and key among live instances).

    active_version_id (UUID): A nullable foreign key pointing to the currently active/published workflow_version. It names only a `PUBLISHED` version of the same workflow, or nothing; the database refuses any other value. This allows O(1) reads of the running template schema when spawning new workflow instances, bypassing sequential version scans.

    record_version (BIGINT): Monotonic optimistic-lock counter. Starts at 1, incremented by a `BEFORE UPDATE` trigger on every row change. `PATCH /workflows/:id` (planned, not built) supplies the client's last-read value via `If-Match` header or body field; a mismatch returns `409 WORKFLOW_CONCURRENCY_VIOLATION`.

    updated_at (TIMESTAMPTZ): Last modification time, maintained automatically by the same `BEFORE UPDATE` trigger as `record_version`.

    UNIQUE (tenant_id, template_key): Guarantees key uniqueness per tenant, allowing different tenants to declare identical keys without collision.

2. workflow_version Table

    workflow_id (UUID, not null): References the parent root record together with the tenant, so a version cannot name another tenant's workflow. Cascades deletion to prevent orphaned draft/version rows.

    version_number (INT, nullable): Monotonically increasing integer assigned at publishing time, not at draft creation. The column is NULL while the version remains a DRAFT. This avoids conflicts when multiple admins create consecutive drafts before any is published; the next version number is computed as COALESCE (MAX (version_number), 0) + 1 across all non-null published versions for the workflow and written atomically inside the publish transaction. A partial unique index (WHERE version_number IS NOT NULL) enforces uniqueness without blocking drafts.

    status (Enum): DRAFT, PUBLISHED, or ARCHIVED. Ensures draft modifications never leak into production-ready execution environments.

    bpmn_xml (TEXT): Retains the original raw BPMN XML source so the frontend modeller canvas can easily reload and render the graph or copy as a base for new versions.

    compiled_plan_json (JSONB): The compiled, validated JSON DSL, always stored as a `CompiledCollaboration` (§7.5). Pre-compilation avoids XML parsing during runtime workflow starts.

    artifact_hash (TEXT): A canonical SHA-256 hash computed from the normalized BPMN XML elements of every process in the bundled XML, called processes and bundled modules included, and from the document's message and error definitions and message flows. The order of properties inside any element does not change it. Stored at publish and returned with the version. The version diff compares the expanded compiled plans; no code path reads `artifact_hash`.

    created_by_user_id (UUID): The tenant admin who created/updated this specific version. Provides strict revision history auditing.

    is_valid (BOOLEAN): Reflects assignee validity — not BPMN structural validity. Default `true`. Set to `false` by the `DepartmentMembershipRevoked` handler (`POST /api/v1/internal/events`, §7.4) when an assigned user loses the required department role. A version with `is_valid = false` cannot be promoted or used to start new workflow instances; existing running instances are not affected. The version must be updated (re-assign the affected node) and republished to restore validity.

    module_refs (JSONB): The library module versions a published version resolved, one `{module_id, version_id, process_id, version_number}` per module version, written at publish (§3.3.18). The version holds a snapshot of each: a later module version or an archived module never changes it. `GET /modules/:id/usages` reads it. `[]` on drafts.

    validation_errors_json (JSONB): Array of error objects written when `is_valid` is set to `false`. Each element has the shape `{"node_id": "<node_key>", "error": "<reason>"}`. Null when the version is valid. Example: `[{"node_id": "Task_design_prep", "error": "Default assignee is no longer eligible: Department membership revoked"}]`.

    record_version (BIGINT): Monotonic optimistic-lock counter. Starts at 1, incremented by a `BEFORE UPDATE` trigger on every row change. `PUT /workflows/:id/draft` supplies the client's last-read value via `If-Match` header or body field; a mismatch returns `409 DRAFT_CONCURRENCY`.

    updated_at (TIMESTAMPTZ): Last modification time, maintained automatically by the same `BEFORE UPDATE` trigger as `record_version`.

3. workflow_node_assignee Table

    id (UUID): Primary key, utilizing globally unique identifiers to isolate mappings.

    tenant_id (UUID): Tenant identifier to enforce multi-tenant isolation via the PostgreSQL RLS policy.

    workflow_version_id (UUID): References the specific workflow version template. Deletes cascade to clean up mappings when templates are deleted.

    node_key (VARCHAR): Identifies one node of the compiled plan: `dsl.NodeKey` over the expanded plan, `<department id>/<BPMN element id>` (workflow-models LLD §2.3). The Execution Service keys its tasks and `override_map` with the same function, so one node carries one name across both services. The element id rather than the stage type, because a department may hold two stages of the same type and the type alone would name them both.

    user_id (UUID): Represents one of the assigned eligible users for the node. One row per (node_key, user_id) pair. Checked for invalidation when memberships change.

    department_id (VARCHAR): Represents the department context of the assignment (using the string slug identifier, e.g. "design", "qa-hse").

    role (VARCHAR): The functional role level required for the assignment (e.g. preparator, reviewer, approver).

---

### 2.3 Event Publishing

The service has no outbox table: none of its state changes emits an event (§7.2). A future outbound event designs its own contract and consumer first, and brings its own outbox, relay and schema registry client in the same change.

---

### 2.3.1 Consumer Idempotency

The Definition Service keeps no dedup registry. At-least-once delivery is absorbed by the handlers themselves: every inbound type this service consumes converges on the same state when reprocessed, so a redelivered envelope needs no `processed_event` row to detect it (§10.9).

Both revocation types — `DepartmentMembershipRevoked` and `MembershipRevoked` (§7.4.2, §7.4.5) — reduce to two writes:

- `SetVersionInvalid` sets `is_valid` to `false` and adds the revoked user's nodes to `validation_errors_json`: the stored list first, then the new one, without repeating an entry. Two revocations on one version therefore leave both lists, and a redelivery changes nothing. The payload is built from the revoked user's assignee rows and `ListAssigneesByUser` orders by `(workflow_version_id, node_key)`, so each version's new entries follow `node_key` order rather than the heap's.
- The Execution Service's pause-tasks call (§3.4.2) signals `instance-pause` only for instances it reads as `RUNNING`. The status transition is applied asynchronously by Temporal, so a redelivery arriving inside that window re-sends the signal; the interpreter's own pause handling absorbs the repeat.

**A revocation applies to the assignees that existed when the event was produced.** An assignee row created after the envelope `time` is left alone, so a redelivered or reordered revocation that arrives after the user was added back and a new version was published with them as default assignee does not invalidate that version. The user's open tasks are still paused, since this service cannot tell whether the user was added back. An envelope without `time` applies to every assignee row. The version's compiled-plan cache entry is evicted after the write; if the eviction fails the handler still pauses the tasks and then answers `500`, so the consumer redelivers the event. The compiled-plan read caches only a published, valid version and re-reads it after writing the entry, evicting it when a revocation landed in between.

**A redelivery cannot undo an operator's recovery.** Recovery from an invalidation is a new version (§7.4.3 Flow A), never a revalidation of the invalidated one: no query sets `is_valid = true` on a PUBLISHED row. `UpdateDraftVersion` is guarded on `status = 'DRAFT'`, `CreateWorkflowVersion` inserts only DRAFT rows, and `PublishVersion` does not touch the column.

Reprocessing is not bit-for-bit inert. `SetVersionInvalid` writes `updated_at = now()`, which defeats the update trigger's `OLD.* IS DISTINCT FROM NEW.*` guard and bumps `record_version`. That token is the optimistic-lock guard for **draft** mutations (§9.1), and an invalidated version is PUBLISHED, so no client edit path holds a token against the row — the bump is observable in the row and consequential nowhere.

**This property belongs to these two handlers, not to the endpoint.** A new inbound type whose handler is not idempotent by construction needs the dedup registry introduced with it — tracked in Appendix E.

---

### 2.4 Indexing Strategy

| Table | Index Name | Purpose / Optimized Query |
| --- | --- | --- |
| `workflow` | `idx_workflow_tenant_id` | Tenant-scoped list queries (paginated GET `/workflows`) |
| `workflow` | `idx_workflow_active_version` | Active version lookup joins |
| `workflow` | `idx_workflow_name_trgm` | Trigram GIN index for fuzzy search on workflow name |
| `workflow_version` | `idx_wv_workflow_id` | Fetching version history lists |
| `workflow_version` | `idx_wv_tenant_status` | Status filtering (active drafts, published list) |
| `workflow_version` | `idx_wv_single_draft` | Partial unique index enforcing single draft per workflow |
| `workflow_version` | `idx_wv_artifact_hash` | Lookup by hash among published versions; no query uses it today |
| `workflow_version` | `uq_workflow_version_published` | Unique version numbers per workflow template |
| `workflow_node_assignee` | `idx_wnas_user_tenant` | Assignee invalidation query on membership revocation |
| `workflow_node_assignee` | `idx_wnas_version` | Join index for loading node assignees of a version |

### 2.5 Triggers — `updated_at` and `record_version`

`updated_at` and `record_version` are maintained by **database triggers**, not application code. This ensures every write path — application code, platform migrations, and direct operator SQL — keeps the columns correct without relying on the caller to remember.

The triggers are defined in migration `00002_create_tables.sql`:

```sql
CREATE OR REPLACE FUNCTION update_workflow_meta_column()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at     = NOW();
    NEW.record_version = OLD.record_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_touch_workflow
    BEFORE UPDATE ON workflow
    FOR EACH ROW WHEN (OLD.* IS DISTINCT FROM NEW.*)
    EXECUTE FUNCTION update_workflow_meta_column();
```

(An equivalent `update_workflow_version_meta_column` trigger covers `workflow_version`.)

**Design notes:**

- **`WHEN (OLD.* IS DISTINCT FROM NEW.*)` guard**: the trigger fires only when a row actually changes. If a future SQS replay produces an identical row (same field values, no business change), `record_version` does not increment and a concurrent optimistic-lock holder is not spuriously invalidated.
- **`BEFORE UPDATE` timing**: the application's `WHERE record_version = :client_version` clause compares against the pre-trigger value. The new incremented value is committed atomically in the same statement — there is no window where the check and the write are inconsistent.
- **No application-layer `record_version` management**: application SQL never sets `record_version`; the trigger owns it, and it moves only when a row actually changes. A save that changes nothing therefore returns the `record_version` the row already holds, and the next save with that value succeeds. A statement that must mark an otherwise identical row as touched sets `updated_at` itself, which the guard counts as a change (§2.2). See §2.6 for the convention.

Cross-reference: Appendix A contains the full DDL. §10.11 documents how clients supply the optimistic-lock token (`If-Match` header or `record_version` body field).

### 2.6 Migration Practices

- **Tool**: `platform-pgcommon migrate.Runner` (golang-migrate, pgx/v5 driver). Runs as the chart's pre-install and pre-upgrade hook and locally through `make migrate`; the server does not migrate at boot (§1.8.1).
- **File format**: `db/migrations/NNNN_description.up.sql` + `NNNN_description.down.sql` pairs. No goose annotations. PL/pgSQL function bodies (`$$...$$`) work without special delimiters — the pgx/v5 driver executes each file as a single unit.
- **`lock_timeout`**: auto-appended (`30s`) by `migrate.Runner` — no manual DSN parameter needed. This prevents a blocked migration from holding the advisory lock across rolling deploys.
- **Tracking table**: `wf_definition_migrations` (service-specific, set via `MigrationsTable` field). Isolated from any `pgcommon_migrations` table — no version-number collisions.
- **Forward-only additive**: new columns are added as `NOT NULL DEFAULT x`; column drops are split across two releases (deprecate → stop using → drop) to stay compatible with in-flight pods during rolling deploys.
- **No `record_version` in UPDATE queries**: the column is trigger-managed (§2.5). A write that returns the row's `record_version` reads it back from the statement, never computes it.
- **Migrator role**: the DB role used at startup (`definition_svc_migrator`) must have `BYPASSRLS` to avoid being blocked by the service's own RLS policies during data migrations. The application role (`definition_svc_app`) must **not** have `BYPASSRLS`.
- **CI verification** (run after every migration): `SELECT rolname FROM pg_roles WHERE rolname = 'definition_svc_app' AND rolbypassrls = true` must return 0 rows; `SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND (rowsecurity = false OR forcerls = false)` must also return 0 rows.

---

---

## 3. API Contracts

The Workflow Definition Service exposes a set of REST endpoints for design-time operations and an internal HTTP API for service-to-service calls (§3.4).

### 3.1 Global Gateway Headers & Security

The Envoy API Gateway performs JWT verification and injects standardized context headers into all upstream REST requests. These headers are inherited by all endpoints:

- `x-tenant-id` (UUID, Required): Enforces tenant isolation inside the database using RLS. After trimming it is at most 256 bytes and holds no control character, DEL, U+2028 or U+2029. A value that breaks this rule, or a repeated header, is refused with `401` in the shared library's problem format (§3.1, Standard Error Patterns).
- `x-user-id` (UUID, Required): Denotes the executing administrative user. Subject to the same validation rules as `x-tenant-id`. Both must parse as UUIDs, in any spelling the parser accepts (upper case, without hyphens, in braces or as `urn:uuid:`), and are carried in lower-case hyphenated form, so two spellings name the same tenant or user; a value that does not parse is `401 UNAUTHORIZED` before any handler or database work. A request whose `x-tenant-id` or `x-user-id` is missing or blank is refused with `401 UNAUTHORIZED` in this service's problem format before the shared authentication step runs, the tenant header checked first; the UUID format is checked afterwards and is also `401`.
- `x-tenant-roles` (String; required by mutating calls): Comma-separated roles (e.g. `tenant_admin`, `tenant_owner`). A role token that does not match `[a-zA-Z0-9_-]+` is dropped. A header over 4,096 bytes or naming more than 64 distinct roles is refused with `401` in the shared library's problem format. Mutating calls require administrative access (§8.2).
- `x-departments` and `x-feature-flags`: the gateway sends them to every Workflow service, and this service does not read them. `x-departments` holds comma-separated `<department-uuid>:<role>` pairs (§8.2). Who may change a template is decided by `x-tenant-roles`, and department membership matters only for a template's default assignees, which publish checks with Org & Membership (§5).
- `x-plan` (String, set by the authorization layer): the tenant's plan code (`starter`, `pro` or `enterprise`). With the plan catalog as the limit source, workflow creation, clone and a promote on a workflow with no active version look up the plan's template limit by it, and a missing or unknown code fails the request with `503 UPSTREAM_UNAVAILABLE`. With Entitlements as the source the header is not used for the limit (§5.6.4).
- `x-request-id` (String, Optional): Client-supplied correlation id. After trimming, a value of 1 to 128 characters of `[a-zA-Z0-9._-]` is used; any other value is replaced by a new UUID and never refused. Every response carries the id used as `X-Request-ID`.
- `traceparent` (W3C, Optional): Upstream trace context. A valid value makes the server span its child; otherwise the span starts a new trace. Every response carries the span's trace id as `X-Trace-ID`.

#### Security & Payload Constraints

- **Payload Limits**: A request body is capped at 10 MiB (10,485,760 bytes) on every authenticated and internal route. The cap takes effect when a handler reads the body, so a body over the cap is refused with `413 PAYLOAD_TOO_LARGE`.
- **Entity Expansion**: Disallowed in XML parser to prevent Billion Laughs / XXE attacks.
- **Rate Limiting**: Enforced at the gateway (Envoy) level per tenant based on plan tier (burst limit `plans.api_rate_limit_rps` and monthly budget `plans.api_request_budget_monthly`).
- **Plan Quotas & Entitlements**: During workflow creation (`POST /workflows`), the service takes the tenant's `workflow_template_limit` from its limit source (§5.6.4), and enforces it against the tenant's workflow templates that are in use: those with an active version or a draft. A null limit means unlimited and `0` is a hard cap. Workflow clone and the reactivation of an archived workflow by Promote (§3.3.11) are counted the same way. Requests exceeding this quota return a `403 Forbidden` that names the plan, its limit and the current count (§5.6.3). The source is the Commercial service's effective-entitlements read for the tenant when `ENTITLEMENTS_BASE_URL` is set, so per-tenant overrides apply and `x-plan` is not used. Otherwise it is the plan catalog owned by Catalog / Admin Config, by the plan code in the `x-plan` header. When the limit cannot be determined the request returns `503 UPSTREAM_UNAVAILABLE`, never a default tier. With the plan catalog as the source that is a missing or unknown plan code or a plan table never read; with Entitlements as the source it is a tenant with no limit held within the freshness bound whose read fails (§5.6.4).
- **Idempotency**: A state-changing operation of the authenticated API (`POST`, `PUT`, and `DELETE` of a draft, a module or a starter) that carries an `Idempotency-Key` header of at most 256 bytes (a longer one is `400 BAD_REQUEST` with the detail `Idempotency-Key must be at most 256 bytes`) runs once per key. The key is scoped to the tenant, the user, the method and the path, so one user's stored response is never served to another. A request whose key is still running is refused with `409` `IDEMPOTENCY_REQUEST_IN_PROGRESS` instead of running twice; the marker is released when the first request finishes, so a client retry after a failure runs. The stored key is built from the parsed tenant and user ids, so every spelling of one id (upper case, without hyphens, in braces) names the same key and a replay in another spelling is recognised. The administrative role is checked before a stored answer is replayed, so a caller who has lost the role is refused with `403 FORBIDDEN` even for a key whose first request succeeded. The key is optional and the cache fails open: an unavailable cache runs the request without the protection and logs a warning that names the key only by its hash. Three routes are exempt: `POST /workflows/validate`, because it stores nothing, `DELETE /connectors/credentials/{connector_type}/{field_name}`, because revoking a credential is safe to repeat, and `POST /connectors/credentials`, because writing the same secret twice only adds a version and a cached fingerprint of the request would hold the secret's hash. A credential write ignores the header: nothing is cached for it, and a repeat with the same key and another body writes another version.
- **Identifiers**: A path or query id is accepted in any spelling the UUID parser reads (upper case, without hyphens, in braces or as `urn:uuid:`) and resolves to the same record. Responses and cache keys always use the lower-case hyphenated form. A value the parser rejects is `400 BAD_REQUEST`.
- **Absent values**: A response field of the public API that has no value is left out of the body, never sent as `null`: an absent `active_version_id`, `version_number`, `published_at`, `artifact_hash` or module `tenant_id` means there is no value (no active version, a draft, a global module). The exceptions are the `version_number` of the responses that create or save a draft (create workflow, initialise draft, save draft, clone a version), which is `null` because a draft has no number. The internal compiled-plan read (§3.4.1) is not part of the public API and keeps its `null` fields. A `description` that was not given is returned as an empty string, for workflows, modules and starters. Most list fields of a response are an empty array when they have no entries, never `null` and never left out. This holds for `default_user_ids` and `waits` of the node read, `issues` of the validation reads, `inputs` and `outputs` of a connector registry entry, and the lists of a module contract. The exceptions are `validation_errors` of the version read and `enum_values` of a connector field, which are left out when they have no entries.

#### Input Validation Rules

Input validation is enforced at the service layer before any DB write. Violations return `422 UNPROCESSABLE_ENTITY` unless otherwise noted.

**Free-text field length caps** (enforced in service layer; DB column widths are a secondary backstop):

| Field | Max length | Notes |
| --- | --- | --- |
| `workflow.name` | 255 chars | Matches VARCHAR(255) column; a value of only whitespace is `422 INVALID_INPUT` on create and clone |
| `workflow.description` | 2 000 chars | TEXT column; cap enforced at service layer only |
| `workflow.template_key` | 255 chars | Any string up to the column width; unique per tenant (`409 DUPLICATE_TEMPLATE_KEY`); a value over the limit, or of only whitespace, is `422 INVALID_INPUT` |
| `module.name` | 255 chars | A value of only whitespace is `422 INVALID_INPUT` |
| `module.description` | 2 000 chars | Cap enforced at service layer |
| `starter.name` | 255 chars | A value of only whitespace is `422 INVALID_INPUT` |
| `starter.description` | 2 000 chars | Cap enforced at service layer |
| `starter.category` | 64 chars | Cap enforced at service layer |
| `workflow_version.bpmn_xml` | 10 MiB (10,485,760 bytes) | Governed by the request body cap; a larger body is refused with 413 before the service layer |

**Blank and NUL values**: a name or key made only of whitespace — a workflow key or name, a clone's new key or new name, a starter name, a module name — is `422 INVALID_INPUT`; a value that is not blank is stored as sent, without trimming. The blank-value rule for a workflow name applies to workflow create, clone and draft save. A draft save that carries a name made only of whitespace is `422 INVALID_INPUT` (`request fields must not be blank`), and a name left out of a draft save keeps the stored name. A NUL character in any free-text field (a name, key, description or category of a workflow, draft, clone, module or starter) is `422 INVALID_INPUT` as well, never a `500`. Lengths count characters, not bytes. A request with several fields that are blank, over their limit or hold a NUL character is refused with one `422 INVALID_INPUT` that names each of them in `validationErrors`.

**`scope` value**: the `scope` of a module or a starter is `global` or `tenant`, compared exactly, letter case included. An empty `scope` is the same as an absent one: both scopes in a list, `tenant` on create. Any other value is `422 INVALID_INPUT`. A create checks the value before the `platform_operator` check, so an unknown scope is `422` for every tenant administrator. A list checks `page` and `limit` first, and a fault there is the only one reported.

**`template_key` format**: free-form text up to 255 characters, with no slug pattern. It is never parsed or composed into anything else; the Execution Service's instance business key is a separate identifier.

**Concurrency tokens**: `PUT /workflows/:id/draft` accepts the lock token as an `If-Match` header (preferred) holding the `record_version` as a plain or quoted integer, or as `record_version` in the JSON body; the planned `PATCH /workflows/:id` will follow the same rule. A header that is not a plain or quoted integer, a weak validator, `*` and a list are ignored. Header takes precedence when both are present. `PUT /workflows/:id/draft` requires the token: a request that supplies neither, or a value that is not a positive integer, is `400 BAD_REQUEST` naming `record_version`, since a save without it would silently overwrite another administrator's edit. See §10.11.

**Pagination params** (every list endpoint): `page` ∈ [1, 100000] (default 1), `limit` ∈ [1, 100] (default 20). `versions_limit` on `GET /workflows/:id` is in [1, 100] (default 20). A value that is not an integer or is out of range is `400 INVALID_INPUT` with every offending parameter named in `validationErrors`; nothing is clamped. Every list is ordered by creation time, newest first, with the record id as a second key, so rows created at the same instant never repeat or vanish between pages. A search term matches literally: the characters `%` and `_` stand for themselves, so a term of `%` finds only names that contain a percent sign. A page beyond the last page returns `200` with an empty list and the true `total_count`. When a query parameter is repeated, its first value is used. Unknown query parameters are ignored.

#### Standard Error Patterns (RFC-9457)

Every error response is platform-gincommon's shared RFC 9457 problem, sent as `application/problem+json`: `{type, title, status, detail, instance, traceId, errorCode, tenantId, timestamp, validationErrors}` followed by the extension members a code defines. The service has no error format of its own: a recovered panic, the identity refusals of §3.1, the deadline answer of §1.6.1 (`503 REQUEST_TIMEOUT`), an unrouted path and a wrong method are written by the library in the same format. `errorCode` is the code in the catalogue below. A code the library defines (`BAD_REQUEST`, `VALIDATION_FAILED`, `UNAUTHORIZED`, `FORBIDDEN`, `NOT_FOUND`, `ROUTE_NOT_FOUND`, `METHOD_NOT_ALLOWED`, `PAYLOAD_TOO_LARGE`, `UNSUPPORTED_MEDIA_TYPE`, `INTERNAL_ERROR`) has the type `https://errors.company.com/platform/<slug>`; every other code has `https://errors.company.com/definition/<slug>`. `traceId` correlates the logs and traces; the request id is the `X-Request-ID` response header only. `tenantId` is present when the request has a verified tenant. A `500` carries no detail. A missing or blank identity header, or one that is not a UUID, is answered with a `401` problem. The health and readiness bodies are not problem documents. A path no route serves, a path with a trailing slash and a path with an encoded slash are a `404` problem with `errorCode` `ROUTE_NOT_FOUND`; a path that a route serves only for other methods is a `405` problem with `errorCode` `METHOD_NOT_ALLOWED` and an `Allow` header; both come before authentication (§1.6.1). A request body that is empty, is not JSON, is not an object, has data after the JSON value, has a field the endpoint does not define or breaks a field rule is a `400` problem with `errorCode` `VALIDATION_FAILED`, written by the library's binding error: its fixed detail, and in `validationErrors` each field by its JSON path with the library's fixed message (`is required`, the bound of a length, the JSON kind the field needs, `is not a known field`); a submitted value is never repeated. The `detail` of a `404` or `409` problem is one fixed text per code and never carries the internal error chain or an identifier from the request: `resource not found` for `NOT_FOUND`, `a workflow with this key already exists` for `DUPLICATE_TEMPLATE_KEY`, and the code's own sentence for the others. A `422` detail can carry the validation message. The AsyncAPI document endpoint's failure is a `500` problem that does not name its cause. The base structure is defined as:

```json
{
  "type": "https://errors.company.com/definition/structural-divergence",
  "title": "Structural Divergence",
  "status": 409,
  "detail": "structural divergence from the active version",
  "instance": "/api/v1/workflows/7ca648b2-b432-4744-884c-35fd556a310c/versions/11abcc22-3844-42bc-938b-665cd42c1111/publish",
  "traceId": "4bf92f3577b34da6a3ce929d0e0e4736",
  "errorCode": "STRUCTURAL_DIVERGENCE",
  "tenantId": "11111111-1111-4111-8111-111111111111",
  "timestamp": "2026-12-02T09:30:00Z"
}
```

A BPMN validation failure returns `422 BPMN_VALIDATION_FAILED`. `validationErrors` has one entry per failure, with the BPMN element id as `field`, the message as `message` and the BPMN error code as `code`. A failure that belongs to the document as a whole, such as a missing namespace, has an empty element:

```json
{
  "type": "https://errors.company.com/definition/bpmn-validation-failed",
  "title": "BPMN Validation Failed",
  "status": 422,
  "detail": "BPMN semantic or structural validation failed.",
  "instance": "/api/v1/workflows/7ca648b2-b432-4744-884c-35fd556a310c/versions/11abcc22-3844-42bc-938b-665cd42c1111/publish",
  "traceId": "4bf92f3577b34da6a3ce929d0e0e4736",
  "errorCode": "BPMN_VALIDATION_FAILED",
  "tenantId": "11111111-1111-4111-8111-111111111111",
  "timestamp": "2026-12-02T09:30:00Z",
  "validationErrors": [
    { "field": "UserTask_112", "message": "userTask is missing zeebe:taskDefinition", "code": "MISSING_TASK_DEFINITION" },
    { "field": "ExclusiveGateway_2", "message": "Unbalanced split gateway: no corresponding join gateway found", "code": "UNMATCHED_GATEWAY" }
  ]
}
```

#### Error Catalog

The complete registry of the codes returned in `errorCode`:

| Error Code | HTTP Status | Problem Title | Description & Context |
| --- | --- | --- | --- |
| `VALIDATION_FAILED` | `400 Bad Request` | Validation failed | The request body could not be bound: empty, not JSON, not an object, data after the JSON value, a required field absent, a field out of its bounds or of the wrong JSON kind, or a field the endpoint does not define (message `is not a known field`; request bodies are strict, so a misspelt field is refused rather than ignored). Field names match exactly, case included, at every depth, and every unknown field is named (a nested one by its path, such as `items[1].name`), up to twenty, sorted. Written by the shared library's binding error; the response never repeats a submitted value or an internal type name. |
| `BAD_REQUEST` | `400 Bad Request` | Bad Request | A path or query value that is not valid, or a missing draft lock token (`record_version`), named in `validationErrors`. |
| `INVALID_BPMN_XML` | `400 Bad Request` | Invalid BPMN XML | The BPMN document cannot be parsed — not valid XML, a forbidden `DOCTYPE`/entity, or the XML-bomb token cap. A draft save checks well-formedness only (§3.3.6). (Distinct from `BPMN_VALIDATION_FAILED` 422, which is a parseable-but-invalid document.) |
| `XXE_ENTITY_DETECTED` | _(internal log signal — not returned)_ | External Entities Prohibited | A forbidden `DOCTYPE`/external-entity or XML-bomb attempt. The client receives the generic `400 INVALID_BPMN_XML` (detection is not disclosed); the service emits an internal security-alert log with the client IP and tenant. |
| `UNAUTHORIZED` | `401 Unauthorized` | Unauthorized | Missing, expired, or invalid gateway-injected identity headers (`x-tenant-id`, `x-user-id`). |
| `FORBIDDEN` | `403 Forbidden` | Forbidden | The user lacks the required administrative role (`tenant_admin` or `tenant_owner`) to perform this action. |
| `PLAN_QUOTA_EXCEEDED` | `403 Forbidden` | Plan Quota Exceeded | The tenant has reached its workflow template limit. The detail is fixed text, and the problem carries the optional members `plan_code`, `limit` and `current_count` (§5.6.3). |
| `NOT_FOUND` | `404 Not Found` | Resource Not Found | The requested workflow, module, starter or version ID does not exist or belongs to a different tenant. Listing the versions of a workflow or module that does not exist, requesting a version under a workflow or module that does not own it on any route that names both ids, and creating a version for a workflow that is deleted at that moment answer it as well, The detail is the fixed text `resource not found`. |
| `ROUTE_NOT_FOUND` | `404 Not Found` | Not Found | No route serves the path, a path with a trailing slash or an encoded slash included. Written by the shared library with its fixed detail; answered before authentication. |
| `DRAFT_NOT_FOUND` | `404 Not Found` | Draft Not Found | The workflow exists but has no active DRAFT version. Returned by the read, the save and the discard of the draft; for a workflow that does not exist those answer `NOT_FOUND`. |
| `METHOD_NOT_ALLOWED` | `405 Method Not Allowed` | Method Not Allowed | The path is served, but not for the request's method. The `Allow` header lists the methods it serves. Written by the shared library; answered before authentication, so no identity header is needed. |
| `PAYLOAD_TOO_LARGE` | `413 Payload Too Large` | Request Entity Too Large | The request payload exceeds the maximum transfer size limit (10 MiB, 10,485,760 bytes). |
| `UNSUPPORTED_MEDIA_TYPE` | `415 Unsupported Media Type` | Unsupported Media Type | A request carrying a body whose `Content-Type` is not `application/json`, compared without regard to case. Enforced by the `RequireJSONContentType` middleware on the authenticated API group. |
| `RATE_LIMIT_EXCEEDED` | `429 Too Many Requests` | Rate Limit Exceeded | The tenant has exceeded their allocated rate limits (requests per second or monthly quota). _(gateway-enforced — not returned by this service) |
| `DUPLICATE_TEMPLATE_KEY` | `409 Conflict` | Workflow Template Key Conflict | A workflow with the specified `template_key` already exists within the tenant boundary. |
| `DRAFT_ALREADY_EXISTS` | `409 Conflict` | Draft Already Exists | An active workspace draft already exists for this workflow (must publish or discard it first). |
| `DRAFT_CONCURRENCY` | `409 Conflict` | Draft Concurrency Violation | Stale draft update — client's `record_version` does not match the current value; another update has been applied since the draft was last read. A draft save refused on a stale `record_version` carries `current_record_version`, the value to retry with after the client has reconciled. A save refused because another save holds the draft-edit lock carries none, because the holder's result is not yet known; the client reads the draft again and retries. A refused publish carries no such value, because the client retries by publishing again. |
| `IDEMPOTENCY_KEY_REPLAY` | `409 Conflict` | Idempotent Request Replayed | The request was submitted with a previously processed `Idempotency-Key` but a different body or `If-Match`. |
| `IDEMPOTENCY_REQUEST_IN_PROGRESS` | `409 Conflict` | Idempotency Request In Progress | A request with the same `Idempotency-Key` is still running; retry once it finishes. |
| `MODULE_IN_USE` | `409 Conflict` | Module In Use | The module cannot be archived because, in the caller's tenant, a published workflow version holds it in its module list or a workflow draft has a call activity that names its process id. The problem lists each use under `uses` (§3.3.18). |
| `NO_ACTIVE_VERSION` | `409 Conflict` | No Active Version | Draft initialisation and archive act on the current active version, and none is set. Adding a module version without `bpmn_xml` needs the module's active version as well. Promote does not require an active version, so a workflow with none, an archived one for example, can have a published version promoted, subject to the plan quota. |
| `MODULE_PROCESS_ID_CONFLICT` | `409 Conflict` | Module Process Id Conflict | A new module's process id is already used by a module the tenant can call, or a new module version's process id differs from its module's. |
| `STRUCTURAL_DIVERGENCE` | `409 Conflict` | Structural Divergence Detected | The compiled graph has structural shifts. Blocked unless `force_publish_structural` is `true`. |
| `ACTIVE_INSTANCES_EXIST` | `409 Conflict` | Active Instances Running | The workflow cannot be archived because there are active running or paused instances. |
| `INVALID_VERSION_STATUS` | `409 Conflict` | Invalid Version Status | The requested operation is not permitted for the version's current status (e.g. cloning a DRAFT, promoting an ARCHIVED version). |
| `BPMN_VALIDATION_FAILED` | `422 Unprocessable Entity` | BPMN Validation Failed | BPMN semantic or structural validation failed. `validationErrors` names each element with the BPMN error code in `code` (§3.1.4). |
| `ASSIGNEE_INELIGIBLE` | `422 Unprocessable Entity` | Ineligible Assignee | A default assignee validation failed eligibility checks against the Org & Membership Service. |
| `INVALID_INPUT` | `400 Bad Request` or `422 Unprocessable Entity` | Invalid Input | A query parameter or a field value is outside what the endpoint accepts (a malformed list filter, among them an `is_valid`, `has_draft` or `status` value of the workflow list other than the ones §3.3.1 names, a field over its length limit, a name or key of only whitespace, a NUL character in a free-text field, a `scope` of a module or starter other than `global` or `tenant`, a module field the module rules refuse). |
| `EVENT_DECODE_FAILED` | `502 Bad Gateway` | Event Decode Failed | The inbound event's schema-registry framed payload could not be decoded for an event type the service handles; the shared consumer redelivers it (§7.4). An event type the service does not handle is acknowledged with `200` without its payload being decoded. |
| `INTERNAL_ERROR` | `500 Internal Server Error` | Internal Server Error | An unexpected server error occurred that the service cannot classify (e.g., an unhandled panic, or a database error that is not an outage). A database outage answers `503 UPSTREAM_UNAVAILABLE` instead, so that the client retries once the database is back. The internal event ingest endpoint is the exception: it answers every processing failure with `500` (§3.3.17), so the shared consumer redelivers. Neither response discloses the cause. |
| `UPSTREAM_UNAVAILABLE` | `503 Service Unavailable` | Upstream Service Unavailable | An upstream dependency is unreachable or returned an error: the Execution Service during the archive guard or the pause call, Org & Membership during the publish-time eligibility check, the Catalog Service during the plan read or the Entitlements service during the limit read, OpenBao during a credential write or revocation, or PostgreSQL when it is unreachable, out of connections, shut down, closed, or when the statement timeout cancels a statement, because the caller can retry once the dependency is back. The same code answers a request whose deadline passes or whose caller disconnects while it is being served, a transaction that loses every serialization-conflict retry (§10.8), and an Org & Membership answer of `200` whose body cannot be read. An error that includes an upstream outage always answers `503`, even when it also matches a not-found or validation case, so a client never reads an outage as a final answer. The archive is not committed while the guard is unresolvable. |

#### 3.1.3 Error Code Flow & Trigger Logic

Below is a detailed walkthrough of the endpoints, checks, and flow execution transitions that trigger each specific application error code:

1. **`INVALID_BPMN_XML`** (HTTP 400)
   - **Endpoints**: `POST /workflows`, `PUT /workflows/:id/draft`, `POST /workflows/validate`
   - **Trigger Scenario**: A user imports or uploads a corrupted BPMN XML file from their local computer, or makes a manual API call with a malformed XML payload.
   - **Technical Cause**: The HTTP router passes the request body to Go's `xml.Unmarshal` decoder. If the decoder encounters malformed XML (e.g., tag mismatch, unclosed elements, or invalid characters), it returns a parsing syntax error.
   - **Step-by-Step Flow**:
     1. The client submits a REST request containing the raw XML payload.
     2. The handler reads the request body via a `MaxBytesReader` stream.
     3. The handler passes the buffer to `xml.Unmarshal` to unmarshal into the internal Go AST struct representation.
     4. The compiler's parse step (security scan → token cap → `xml.Unmarshal`) returns a non-namespace parse failure, wrapped as `domain.ErrMalformedBPMN`.
     5. The handler halts execution and returns an RFC-9457 error with `code: INVALID_BPMN_XML` (HTTP 400). A forbidden-construct cause is additionally logged (see `XXE_ENTITY_DETECTED`).
   - **Database & Transaction Impact**: The request is halted before database access; no SQL transaction is initiated, and database state remains unaffected.
   - **Resolution**: The client must check the XML file syntax, ensure it complies with valid XML standards, and correct the malformed elements before re-submitting.

2. **`XXE_ENTITY_DETECTED`** (internal security-log signal — the client receives `400 INVALID_BPMN_XML`)
   - **Endpoints**: `POST /workflows`, `PUT /workflows/:id/draft`, `POST /workflows/validate`
   - **Trigger Scenario**: An attacker attempts to exploit the parser using an XML External Entity (XXE) injection or a nested entity expansion ("XML Bomb" or "Billion Laughs") to cause denial of service or read arbitrary local files.
   - **Technical Cause**: `securityScan` rejects a `<!DOCTYPE>`/`<!ENTITY>` declaration anywhere in the document outright, and a token-count cap guards against expansion; both tag the failure with `domain.ErrForbiddenXML`.
   - **Step-by-Step Flow**:
     1. The client sends a request with an XML payload that includes a `<!DOCTYPE ...>` block (or a token stream exceeding the cap).
     2. `securityScan`/`countTokens` reject it before unmarshal, wrapping `domain.ErrForbiddenXML` (which also satisfies `domain.ErrMalformedBPMN`).
     3. The handler emits an internal security-alert **log** containing the client's IP and tenant context.
     4. The client receives the **generic** `400 INVALID_BPMN_XML` — detection is **not** disclosed, so a probe is not confirmed to the caller.
   - **Database & Transaction Impact**: The request is rejected during parsing. No database transaction is started.
   - **Resolution**: Remove all `<!DOCTYPE>` headers and external entity declarations from the BPMN XML document.

3. **`IDEMPOTENCY_KEY_REPLAY`** (HTTP 409)
   - **Endpoints**: All mutating REST endpoints (POST / PUT / DELETE).
   - **Trigger Scenario**: Due to a network retry or client-side bug, a client re-submits a request carrying a previously used `Idempotency-Key` header, but with a different body payload or a different `If-Match` value.
   - **Technical Cause**: The Idempotency Middleware reads the `Idempotency-Key` (any text of at most 256 bytes). A stored idempotent response is looked up by tenant, user, method, path and `Idempotency-Key`, so one user's response is never replayed to another. If the key already exists in the Valkey cache, the middleware compares the SHA-256 checksum of the new request body and `If-Match` value with the checksum stored in cache. A mismatch indicates that the same key is being reused for a different operation — a conflict on the idempotency record.
   - **Step-by-Step Flow**:
     1. The client sends a mutating request with an `Idempotency-Key` header.
     2. The Idempotency Middleware reads the header and looks up the key in Valkey: `GET idem:<tenantID>:<userID>:<method>:<path>:<key>`.
     3. Valkey returns the cached response details, including the SHA-256 hash of the initial body and `If-Match` value.
     4. The middleware computes the SHA-256 hash of the incoming request body and `If-Match` value and finds it does not match the cached hash.
     5. The middleware aborts the request chain immediately and returns `409 Conflict` with `code: IDEMPOTENCY_KEY_REPLAY`.
   - **Database & Transaction Impact**: Halts execution at the middleware level. No database transaction is created.
   - **Resolution**: Use a unique, random UUID v7 for each distinct request's `Idempotency-Key`.

4. **`UNAUTHORIZED`** (HTTP 401)
   - **Endpoints**: All public-facing REST endpoints.
   - **Trigger Scenario**: A client directly invokes the microservice bypass ports or Keycloak JWT authentication failed, leading to missing identity attributes at the gateway.
   - **Technical Cause**: The custom authentication middleware parses the gateway-injected headers. If the mandatory headers `x-tenant-id` or `x-user-id` are missing, malformed (non-UUID format), or empty, identity verification fails.
   - **Step-by-Step Flow**:
     1. The client sends a REST request to the service.
     2. The custom identity middleware executes.
     3. The middleware inspects the request context and headers.
     4. It determines that `x-tenant-id` is absent, or that it is not a UUID in any spelling the parser reads.
     5. The request processing is halted immediately with `code: UNAUTHORIZED`.
   - **Database & Transaction Impact**: Execution is blocked at the boundary. No database connection is acquired, and no transaction is opened.
   - **Resolution**: The client must ensure that a valid JWT bearer token is supplied in the `Authorization` header so the Envoy gateway can verify identity and inject headers.

5. **`FORBIDDEN`** (HTTP 403)
    - **Endpoints**: All REST endpoints.
    - **Trigger Scenario**: A tenant user with standard credentials (non-admin) attempts to invoke an administrative action (e.g. creating, deleting, or archiving workflows).
    - **Technical Cause**: Role validation middleware checks the `x-tenant-roles` header for required admin values.
    - **Step-by-Step Flow**:
      - *RBAC Failure*:
        1. The middleware parses `x-tenant-roles`.
        2. The roles string does not contain `tenant_admin` or `tenant_owner`.
        3. The middleware aborts execution and returns `code: FORBIDDEN`.
    - **Database & Transaction Impact**: In the RBAC failure, no transaction is started and no DB context is opened.
    - **Resolution**: The user must be assigned the appropriate role level (`tenant_admin` or `tenant_owner`) to perform admin actions.

6. **`PLAN_QUOTA_EXCEEDED`** (HTTP 403)
    - **Endpoints**: `POST /workflows`, the version clone, and the promote of a published version on a workflow that has no active version and no draft
    - **Trigger Scenario**: A tenant on a limited subscription tier (e.g. "Starter", which is capped at 5 workflow templates) attempts to register a new workflow key.
    - **Technical Cause**: The workflow creation handler counts the active definitions in a database transaction with a serializable isolation level to prevent parallel bypasses. If the count meets or exceeds the tenant's template limit (§5.6.4), the request is blocked.
    - **Step-by-Step Flow**:
      1. The admin posts a template creation request.
      2. The service resolves the tenant's template limit from its limit source (§5.6.4) before the transaction opens.
      3. The handler starts a transaction with `db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})`.
      4. The handler counts the tenant's definitions that are in use: the workflows with an active version or a `DRAFT` version. An archived workflow has neither, so it is not counted.
      5. The handler determines the count exceeds the threshold (e.g., 5).
      6. The transaction is rolled back immediately, and the handler returns `code: PLAN_QUOTA_EXCEEDED` with a fixed detail and the members `plan_code` (the plan's code in lower case, trimmed), `limit` and `current_count` (§5.6.3).
    - **Database & Transaction Impact**: A database transaction is opened under `SERIALIZABLE` isolation, reads the count, and is rolled back without modifying any rows.
    - **Resolution**: The tenant must upgrade their subscription tier (e.g. to "Pro" or "Enterprise") or archive existing, unused workflow templates, which frees their slot.

7. **`NOT_FOUND`** (HTTP 404)
    - **Endpoints**: All REST endpoints targeting specific resource IDs.
    - **Trigger Scenario**: A user requests a workflow, draft version, or history record using an ID that does not exist in the database, or attempts to access a resource belonging to another tenant (cross-tenant RLS breach).
    - **Technical Cause**: The query executes against the database. Due to the RLS policy filtering or absence of the record, the database driver returns `sql.ErrNoRows`. By silently returning `NOT_FOUND` for RLS breaches, the system prevents leaking whether a resource exists under another tenant (security through obscurity).
    - **Step-by-Step Flow**:
      1. The client requests `/workflows/c0a80101-3844-42bc-938b-665cd42c1111`.
      2. The service starts a transaction and sets the tenant context via the GUC session parameter.
      3. The query `SELECT * FROM workflow WHERE id = :id` is executed.
      4. If the resource belongs to another tenant or doesn't exist, RLS filters it out, and the database returns no matches (`sql.ErrNoRows`).
      5. The application catches this error, rolls back the transaction, and returns `code: NOT_FOUND`.
    - **Database & Transaction Impact**: A database transaction is opened, performs a lookup, and rolls back cleanly.
    - **Rule for related reads**: the versions of a workflow or module that does not exist are not an empty list but `404 NOT_FOUND`, as is reading the same id; publishing a version that belongs to another workflow of the tenant is `404 NOT_FOUND` before its status is looked at. A version requested under a workflow id that does not own it answers `404 NOT_FOUND` on every route that names both ids, the same as an unknown version, so the response never confirms that the version exists under another workflow. A missing draft of an existing workflow is `DRAFT_NOT_FOUND` instead.
    - **Resolution**: Verify that the requested ID is valid, formatted correctly as a UUID v7, and that the resource has not been permanently deleted or discarded.

8. **`PAYLOAD_TOO_LARGE`** (HTTP 413)
   - **Endpoints**: `POST /workflows`, `PUT /workflows/:id/draft`, `POST /workflows/validate`
   - **Trigger Scenario**: An admin uploads a massive BPMN XML process map containing complex layout elements or embedded binary attachments, exceeding the 10 MiB file transfer limit.
   - **Technical Cause**: A request body limits middleware restricts the maximum readable bytes of the HTTP request payload stream to 10 MiB (10,485,760 bytes) on every authenticated and internal route. The limit applies when a handler reads the body. A request whose body is not `application/json` is refused with 415 before any handler reads it, so it is never answered 413.
   - **Step-by-Step Flow**:
     1. The client starts sending a POST request with a large request body.
     2. The service's request wrapper middleware limits the HTTP body stream to 10 MiB (10,485,760 bytes).
     3. During reading, the stream reader exceeds the 10 MiB boundary.
     4. The reader triggers an error (`http: request body too large`).
     5. The handler halts reading, logs the event, and responds with `code: PAYLOAD_TOO_LARGE`.
   - **Database & Transaction Impact**: The request is rejected early in the HTTP processing chain. No database connections are utilized.
   - **Resolution**: Simplify the BPMN model by modularizing large processes into sub-processes, or stripping unused documentation and graphical metadata before upload.

9. **`UNSUPPORTED_MEDIA_TYPE`** (HTTP 415)
   - **Endpoints**: `POST /workflows`, `PUT /workflows/:id/draft`, `POST /workflows/validate`
   - **Trigger Scenario**: A client sends a request **with a body** whose `Content-Type` is missing or is something other than `application/json` (e.g. `text/plain`, `application/xml`, `application/x-www-form-urlencoded`).
   - **Technical Cause**: The `RequireJSONContentType` middleware (authenticated API group) inspects requests that carry a body and requires `application/json` (a `;charset=…` suffix is allowed, and the media type is compared without regard to case, so `Application/JSON` passes). The check runs after the identity checks and the body limit, so a request that fails identity is answered `401` whatever its `Content-Type`.
   - **Step-by-Step Flow**:
     1. The client sends a request carrying a non-empty body.
     2. The middleware checks `Content-Length` (body-less GET/DELETE and empty-body POSTs pass through untouched). A request counts as carrying a body unless its declared length is zero, so a body of unknown length, such as a chunked upload, is checked for `application/json` like any other.
     3. It reads the `Content-Type` header; if (after stripping `;charset`, and compared without regard to case) it is not `application/json`, it aborts.
     4. The middleware returns the shared `415` problem with `errorCode` `UNSUPPORTED_MEDIA_TYPE`.
   - **Database & Transaction Impact**: Request rejected at boundary. Database is not contacted.
   - **Resolution**: Send the HTTP header `Content-Type: application/json`.

10. **`RATE_LIMIT_EXCEEDED`** (HTTP 429)
    - **Endpoints**: All REST endpoints.
    - **Trigger Scenario**: A tenant runs automated polling scripts or rapid UI interactions that exceed the allowed burst rate limits.
    - **Technical Cause**: The Envoy gateway or application-level rate limiter checks the request rate using a Token Bucket algorithm tied to the tenant's identifier.
    - **Step-by-Step Flow**:
      1. The client fires a burst of requests.
      2. Envoy gateway (or the service rate-limiting middleware) checks the token bucket in Redis: `rate_limit:tenant:<tenant_id>`.
      3. The bucket has 0 tokens available.
      4. The request is rejected at the gateway boundary.
      5. The gateway responds with HTTP 429 and `code: RATE_LIMIT_EXCEEDED`.
    - **Database & Transaction Impact**: Blocked at gateway/middleware. Database is unaffected.
    - **Resolution**: Implement exponential backoff retry logic in client applications, or contact support to upgrade the API rate limit tier.

11. **`DUPLICATE_TEMPLATE_KEY`** (HTTP 409)
    - **Endpoints**: `POST /workflows`, `POST /workflows/:id/versions/:version_id/clone`
    - **Trigger Scenario**: An admin tries to register a new workflow using a key (e.g., `tender-review`) that is already assigned to an existing workflow in the same tenant.
    - **Technical Cause**: The database enforces a unique constraint on `(tenant_id, template_key)`. If an insert violates this constraint, PostgreSQL returns error code `23505` (unique violation).
    - **Step-by-Step Flow**:
      1. The admin submits a creation request with `template_key = 'procurement-check'`.
      2. The service starts a transaction.
      3. The repository attempts to execute: `INSERT INTO workflow (tenant_id, template_key, ...) VALUES (:tenant, 'procurement-check', ...)`.
      4. PostgreSQL detects a collision on the unique key constraint `uq_workflow_template_key`.
      5. The database aborts the execution and returns code `23505`.
      6. The transaction is rolled back, the handler catches the unique constraint violation, and maps it to `code: DUPLICATE_TEMPLATE_KEY`.
    - **Database & Transaction Impact**: A transaction is opened, executes an insert, collides, aborts the insert statement, and is rolled back.
    - **Resolution**: Choose a unique `template_key` or update the existing workflow using the `/draft` updates instead.

12. **`DRAFT_ALREADY_EXISTS`** (HTTP 409)
    - **Endpoints**: `POST /workflows/:id/draft`
    - **Trigger Scenario**: An admin attempts to initialize a new workspace draft for a workflow that already has an active, un-published draft.
    - **Technical Cause**: The database partial unique index `idx_wv_single_draft` enforces that a workflow can have only one version row in `DRAFT` status at any time.
    - **Step-by-Step Flow**:
      1. The admin clicks "Edit Workflow" which triggers a POST to `/workflows/:id/draft`.
      2. The service starts a transaction.
      3. It checks for active drafts, or tries to execute: `INSERT INTO workflow_version (workflow_id, status, ...) VALUES (:id, 'DRAFT', ...)`.
      4. The index `idx_wv_single_draft` (defined as `UNIQUE(workflow_id) WHERE status = 'DRAFT'`) blocks the write and throws a unique violation.
      5. The database aborts the statement, the transaction rolls back, and the handler returns `code: DRAFT_ALREADY_EXISTS`.
    - **Database & Transaction Impact**: Opened transaction is aborted on constraint violation and rolled back.
    - **Resolution**: Discard the existing draft (`DELETE /draft`) or publish it (`POST /publish`) before attempting to start a new draft.

13. **`DRAFT_CONCURRENCY`** (HTTP 409)
    - **Endpoints**: `PUT /workflows/:id/draft`
    - **Trigger Scenario**: Two administrators are concurrently editing the same draft in the Modeler UI. Admin A saves their work, then Admin B attempts to save their work, which would overwrite Admin A's changes. A save is refused with the same code while another save holds the draft-edit lock; the answer then carries no `current_record_version`, and the client reads the draft again before retrying.
    - **Technical Cause**: Optimistic concurrency control via `record_version` (a monotonic BIGINT counter). The update query filters on `AND record_version = :client_version`. If another update has incremented `record_version` in the database, the query matches 0 rows.
    - **Step-by-Step Flow**:
      1. Admin B clicks "Save" sending a PUT request with `If-Match: "3"` (or body field `record_version: 3`).
      2. The service starts a transaction.
      3. The repository executes: `UPDATE workflow_version SET bpmn_xml = :xml WHERE workflow_id = :id AND status = 'DRAFT' AND record_version = 3`. The `record_version` increment and `updated_at` refresh are applied automatically by the `BEFORE UPDATE` trigger.
      4. Because Admin A already saved, the database row's `record_version` is now `4`. The query updates `0` rows.
      5. The repository detects `0` rows affected, rolls back the transaction, and returns `code: DRAFT_CONCURRENCY` with `current_record_version` read back from the draft.
    - **Database & Transaction Impact**: A transaction is opened, executes an update that matches 0 rows, determines optimistic locking failure, and rolls back.
    - **Resolution**: The client UI must prompt the user that the draft has changed, fetch the latest draft version (which includes the new `record_version`), display a merge/overwrite diff, and retry with the updated `record_version`.

14. **`NO_ACTIVE_VERSION`** (HTTP 409)
    - **Endpoints**: `POST /workflows/:id/draft`, `POST /workflows/:id/archive`, `POST /modules/:id/versions` without `bpmn_xml`, `DELETE /modules/:id`
    - **Trigger Scenario**: An admin tries to archive a workflow or initialize a draft, but the parent workflow has no active published version (e.g. it was just created and only exists as a draft, or it is archived). Promote does not require an active version, so a published version can be promoted on a workflow with none, subject to the plan quota.
    - **Technical Cause**: The workflow root database record has `active_version_id` set to `NULL`. The application verifies this pointer before executing the requested transition.
    - **Step-by-Step Flow**:
      1. The client requests a draft initialization from the active version.
      2. The service starts a transaction and fetches the parent workflow record: `SELECT * FROM workflow WHERE id = :id`.
      3. The service checks `active_version_id`. It is `NULL`.
      4. The service aborts the flow, rolls back the transaction, and returns `code: NO_ACTIVE_VERSION`.
    - **Database & Transaction Impact**: Transaction opens, reads the null pointer, and rolls back cleanly.
    - **Resolution**: Publish the initial draft first using `/publish` before archiving or initializing a draft, or promote a published version to make it active.

15. **`STRUCTURAL_DIVERGENCE`** (HTTP 409)
    - **Endpoints**: `POST /workflows/:id/versions/:version_id/publish`
    - **Trigger Scenario**: An admin edits a draft, deleting a user task or changing split/join gateway structures, and clicks "Publish" with `force_publish_structural = false`.
    - **Technical Cause**: The compiler compares the topological execution plan of the active version with the new draft version. If it detects added/removed nodes or rewritten path sequence flows, it flags a structural divergence that could break active runtime instances.
    - **Step-by-Step Flow**:
      1. The admin requests publishing for version `v2`.
      2. The service retrieves both `v1` (active) and `v2` (draft) process definitions.
      3. The compiler runs a structural diff check and determines topological elements have diverged.
      4. The request payload carries `force_publish_structural = false`.
      5. The compiler returns a structural divergence warning.
      6. The handler rolls back the transaction and returns `code: STRUCTURAL_DIVERGENCE` with a suggested action to register a new workflow key.
    - **Database & Transaction Impact**: Transaction opens, reads data, runs compilation checks, aborts, and rolls back.
    - **Resolution**: Set `force_publish_structural = true` in the publish request to override and deploy, or create a brand new workflow using a different key.

16. **`BPMN_VALIDATION_FAILED`** (HTTP 422)
    - **Endpoints**: `POST /workflows/:id/versions/:version_id/publish`
    - **Trigger Scenario**: An admin designs a workflow process that contains an unguarded loop (a cycle with no guarded exit, or a back-edge not originating from an exclusive gateway), unconnected task nodes, or multiple start events.
    - **Technical Cause**: The validation engine runs graph traversal and semantic check rules on the parsed BPMN AST. If any structural validation rules fail, it yields a list of failures.
    - **Step-by-Step Flow**:
      1. The admin clicks publish or runs validation check.
      2. The service parses the BPMN XML to Go structs.
      3. The validation engine classifies back-edges (DFS), runs Tarjan's SCC guarded-loop detection, and performs start/end node counts and sequence flow checks.
      4. One or more validation rules are violated (e.g. an unguarded loop).
      5. The engine halts processing, rolls back the transaction (if publishing), and returns `errorCode` `BPMN_VALIDATION_FAILED` with each finding and its validation code in `validationErrors`.
    - **Database & Transaction Impact**: Transaction is opened (for publish), validation fails, and the transaction rolls back. For validate endpoint, no database transaction is opened.
    - **Resolution**: Edit the workflow canvas to make loops guarded (route the back-edge through an exclusive gateway that has a forward exit), connect orphan nodes, or remove duplicate start/end elements.

17. **`ASSIGNEE_INELIGIBLE`** (HTTP 422)
    - **Endpoints**: `POST /workflows/:id/versions/:version_id/publish`
    - **Trigger Scenario**: An admin sets a default assignee user or department on a task, but the user does not belong to that department or lacks the required role level in the Organization registry.
    - **Technical Cause**: The validation engine extracts default assignee attributes and makes an outbound REST check to the Org & Membership Service. If the target service returns that the user is ineligible, validation fails. A stage whose role is not one of the three department role levels, and a stage that creates no human task, is never sent to it: the first is refused here without a call, the second is not checked.
    - **Step-by-Step Flow**:
      1. The client requests publishing.
      2. The service extracts assignee ID `user-123` and department ID `dept-456` from task `Task_1`.
      3. The service calls the Org Service: `GET /api/v1/internal/tenants/tenant-id/members/user-123/eligibility?department_id=dept-456&required_level=reviewer`.
      4. The Org Service answers `eligible: false` with the reason `not_in_department`.
      5. The validation pass fails, the transaction rolls back, and the service returns `code: ASSIGNEE_INELIGIBLE` detailing the node ID and error message.
    - **Database & Transaction Impact**: Opened transaction is aborted and rolled back.
    - **Resolution**: Assign an eligible user who belongs to the department and holds the correct role clearance.

18. **`INTERNAL_ERROR`** (HTTP 500)
    - **Endpoints**: All endpoints.
    - **Trigger Scenario**: The application code triggers a null pointer panic, or the database returns an error that is not an outage, such as a statement fault the service does not classify. A PostgreSQL connection failure, exhausted connections, administrator shutdown, closed pool or statement cancelled on timeout answers `503 UPSTREAM_UNAVAILABLE` instead, so that the client retries once the database is back. The internal event ingest endpoint is the exception: it answers every processing failure with `500` (§3.3.17), so the shared consumer redelivers.
    - **Technical Cause**: Handlers catch panics via recovery middleware and answer any database error that is not a connection, pool or timeout failure with a sanitized 500.
    - **Step-by-Step Flow**:
      1. The client invokes an API endpoint.
      2. During execution, a database statement fails with an error that is not a connection, pool or timeout failure.
      3. The repository returns the error unclassified.
      4. The handler logs the precise error details using `Zap` with a trace correlation ID.
      5. The handler rolls back the transaction and returns a sanitized HTTP 500 payload with `code: INTERNAL_ERROR`.
    - **Database & Transaction Impact**: The transaction is automatically rolled back by the database connection or the defer block.
    - **Resolution**: Infrastructure operators must investigate service logs or review code stack traces. A client retry does not fix this error.

19. **`INVALID_VERSION_STATUS`** (HTTP 409)
    - **Endpoints**: `POST /workflows/:id/versions/:version_id/promote`, `POST /workflows/:id/versions/:version_id/clone`
    - **Trigger Scenario**: An admin attempts to promote a version that is in `DRAFT` or `ARCHIVED` status, or attempts to clone a version that is in `DRAFT` status.
    - **Technical Cause**: The promotion endpoint requires the target version status to be `PUBLISHED`. The cloning endpoint requires the target version status to be `PUBLISHED` or `ARCHIVED`.
    - **Step-by-Step Flow**:
      1. Admin requests promotion for version `v2` (which is a draft).
      2. Service queries the target version status.
      3. Service checks the status. Since it is `DRAFT` (not `PUBLISHED`), the promotion is rejected.
      4. The handler rolls back the transaction and returns `code: INVALID_VERSION_STATUS` with details on the illegal transition.
    - **Database & Transaction Impact**: Clean rollback.
    - **Resolution**: Target a version with a valid status.

---

20. **`MODULE_PROCESS_ID_CONFLICT`** (HTTP 409)
    - **Endpoints**: `POST /modules`, `POST /modules/:id/versions`
    - **Trigger Scenario**: A new module's `<bpmn:process>` id is already the `process_id` of a module the caller can call — the tenant's own or a global one; for a global module, any module. Or a new version's process id differs from its module's.
    - **Technical Cause**: a call names a module by process id (§3.3.18), so the id must identify one module and stay the same across its versions. A partial unique index per scope backs the check; module create checks the other scope.
    - **Resolution**: give the module's process a different id, or keep the module's own id in the new version.

21. **`MODULE_IN_USE`** (HTTP 409)
    - **Endpoints**: `DELETE /modules/:id`
    - **Trigger Scenario**: An administrator archives a module while a workflow of the tenant still depends on it.
    - **Technical Cause**: Archiving a module clears its active version, so a workflow that calls it would stop publishing or compiling. The archive is refused while, in the caller's tenant, a `PUBLISHED` workflow version holds the module in its module list, or a workflow draft has a call activity that names the module's process id. Archived workflow versions do not count. The check runs inside the archive's serializable transaction, so a use added at the same moment is seen or the archive retries. A global module is checked against the caller's tenant only.
    - **Response**: `409` with `code: MODULE_IN_USE` and `uses`, one entry per use with the workflow id, the workflow key, the status (`PUBLISHED` or `DRAFT`) and, for a published version, its version number.
    - **Resolution**: publish a version of each listed workflow that no longer calls the module, or remove the call from each listed draft, then archive again. Publishing a new version of an archived module makes it active again.

### 3.1.4 BPMN Semantic & Structural Validation Sub-Errors

When a request returns the top-level error `BPMN_VALIDATION_FAILED` (HTTP 422), the response payload carries a `validationErrors` list. Each item carries a specific sub-validation code from the `BpmnErrorCode` registry in its `code` member, the BPMN element id in `field` and the message in `message`. Below is the detailed trigger logic for each validation rule:

1. **`REJECTED_ELEMENT`**
   - **Trigger Scenario**: The uploaded XML contains a Tier 3 element that will never be supported (§4.1.2 / §4.1.4). Examples: `<bpmn:serviceTask>`, `<bpmn:scriptTask>`, `<bpmn:complexGateway>`, data elements.
   - **Trigger Logic**: The parser scans the raw XML token stream for tag names in the `rejectedElements` map (§4.1.4). One error per offending node ID is emitted. The scan runs before `encoding/xml` unmarshal so that elements the decoder silently drops are still surfaced. A workflow that calls library modules is scanned as authored, before the modules are bundled into it, so a rejected element beside a call is reported the same as one in a workflow with no call.

2. **`MISSING_NAMESPACE`**
   - **Trigger Scenario**: The uploaded XML lacks standard BPMN 2.0 namespaces or the Zeebe custom modeler extension namespaces in the root `<bpmn:definitions>` tag.
   - **Trigger Logic**: The parser checks the real namespace declarations: the root element must be in the BPMN namespace `http://www.omg.org/spec/BPMN/20100524/MODEL`, and the Zeebe namespace `http://camunda.org/schema/zeebe/1.0` must be declared on some element of the document (a module declares it on nested elements). If absent, compiling Zeebe properties is impossible, triggering this error. A namespace that is only named inside a comment or text is not a declaration: such a document answers this issue, not `400 INVALID_BPMN_XML`.

3. **`MISSING_TASK_DEFINITION`**
   - **Trigger Scenario**: A `<bpmn:userTask>` lacks a `<zeebe:taskDefinition>` extension element.
   - **Trigger Logic**: The validator checks each `userTask` for a `zeebe:taskDefinition` child inside `extensionElements`. If absent, validation fails with this code against the task node ID.

4. **`TASK_NOT_IN_LANE`**
   - **Trigger Scenario**: A `<bpmn:userTask>` is not listed under any lane via `<bpmn:flowNodeRef>`.
   - **Trigger Logic**: The validator builds a `nodeID → laneID` map from all `flowNodeRef` entries. Any `userTask` whose ID is absent from this map triggers this error. A task listed in the `flowNodeRef` of two lanes belongs to the first lane that lists it and is not refused: a modeller writes each task into one lane, so a second listing arises only from hand-edited or merged XML, and keeping a task in one lane is the modeller's responsibility. The department is the lane that holds the task. The lane carries a `dept_id` Zeebe property with the IAM department UUID, which a task inherits from its lane; a lane without one is refused with `MISSING_DEPT_ID` and a value that is not a UUID with `INVALID_DEPT_ID`.

5. **`UNKNOWN_STAGE_TYPE`** *(warning severity)*
   - **Trigger Scenario**: The `type` attribute of `<zeebe:taskDefinition>` does not match any registered `StageTypeHandler` ID (e.g. `prep`, `review`, `approve`).
   - **Trigger Logic**: The validator looks up `taskDefinition.type` in the `StageTypeHandler` registry. If no handler is registered for that value, a **warning** (not an error) is emitted with code `UNKNOWN_STAGE_TYPE`. Compilation proceeds: the task compiles to a passthrough `StageDef` whose `type` and `activity` fields equal the raw string and whose `engine_note` field reads `"stage type '<type>' is not a defined class in the workflow engine"`. This behaviour exists because IAM is the authoritative owner of role/department definitions and may introduce stage types unknown to this service at design time.
   - **Note**: `INVALID_TASK_DEFINITION_TYPE` remains a registered error code but is never emitted; `UNKNOWN_STAGE_TYPE` is the only code used for this condition.

6. **`CANDIDATE_GROUPS_EMPTY`**
   - **Trigger Scenario**: A user task has a `<zeebe:assignmentDefinition>` but `candidateGroups` is absent, empty or made only of spaces, or exceeds 256 bytes.
   - **Trigger Logic**: The validator reads `assignmentDefinition.candidateGroups`. If the value is missing, empty after trimming (a value of only spaces included), or longer than 256 bytes of UTF-8 text, this error is emitted.

7. **`INVALID_CANDIDATE_USER`**
   - **Trigger Scenario**: The `candidateUsers` attribute on `<zeebe:assignmentDefinition>` is present but is not a single valid UUID v7. In a global module (§3.3.18), also any `candidateUsers` at all, and any call's `Assignees` input.
   - **Trigger Logic**: A dedicated validator function (`validateCandidateUser`) requires a UUID v7 (`IsUserID`), the form of every IAM user id, so a value publish's eligibility check would refuse is refused here first. A value that is not one, including a comma-separated list, emits this error. The named function is the single change point for multi-user support.

8. **`CANDIDATE_USERS_EMPTY`**
   - **Trigger Scenario**: A user task that names a role but nobody. It is judged on a document alone, and again on a workflow's plan with its calls expanded.
   - **Trigger Logic**:
     - *On a document, warning severity.* `ValidateDefaultAssignee` emits it for a user task whose `candidateUsers` is empty after trimming. A module may leave its users to the workflows that call it, and a global module must (code 7), so this blocks neither a module nor a workflow draft.
     - *For publish, error severity.* `CompileForPublish` expands the plan (`dsl.ExpandCalls`) and emits it for every human stage that still has no default user: every stage but connector, send and receive stages, the Execution Service's own rule for which stages become tasks. A task inside a module takes its default from the `Assignees` of a call that runs it (§4.1.2), which can name a task in a nested module by the path of calls to it, else from its own `candidateUsers`. The error is on the task, or, for a task inside a module, on the workflow's top-level call that runs it, and names the node key. `POST /workflows/validate` and the stored-version validation read judge the same (§3.3.12), in place of the document warnings.
   - **Why**: a published workflow gives every task a default assignee. The start request's `override_map` replaces a default per node, and the Execution Service refuses a start whose task resolves to nobody or to someone ineligible (422 `ASSIGNEE_INELIGIBLE`, execution LLD §5.5).
   - **Scope**: user tasks only. `sendTask`/`receiveTask` keep an optional `assignmentDefinition` — the interpreter resolves them through the message buffer and creates no task, so they need no assignee.

9. **`TASK_LIMIT_EXCEEDED`**
   - **Trigger Scenario**: The process model contains more than 1000 user task nodes, its compile makes more than 1000 stages or visits more than 10000 nodes, or its plan does once its calls are expanded. Exclusive splits whose branches merge only in part compile the merged tail once per branch, so a chain of them can pass 1000 stages with few tasks; the compile stops there (`bpmncore.StageBudget`, and a node budget for a tail of gateways alone).
   - **Trigger Logic**: `ValidateCounts` counts the process's task nodes: `<bpmn:userTask>`, `<bpmn:task>` and connector `<bpmn:serviceTask>`. Above 1000 the model is rejected. A called process runs once at every call site, so `ValidateCallGraph` also counts, for each process that makes calls and that no other process calls, its own task nodes plus, for every call site, one plus the called process's count. Above 1000 the error names that process. Without it, a chain of small modules that each call the next twice stays under the per-process count while the plan doubles at every level. At publish, `CompileForPublish` also expands the compiled collaboration (`dsl.ExpandCalls`, `workflow_models_lib.md` §2.6) with a budget of 1000 stages, subprocess bodies included, and refuses a plan over it with this code. `POST /workflows/validate` expands the same way; the module gates run the static counts only.

10. **`LANE_LIMIT_EXCEEDED`**
   - **Trigger Scenario**: The process contains more than 100 lanes.
   - **Trigger Logic**: The parser counts `<bpmn:lane>` elements. If `len(lanes) > 100`, it fails validation.

11. **`MULTIPLE_START_EVENTS`**
    - **Trigger Scenario**: The XML defines more than one `<bpmn:startEvent>` in the process flow.
    - **Trigger Logic**: The process structure validator counts start event nodes. If `count > 1`, validation fails because execution cannot have ambiguous entry points.

12. **`MULTIPLE_END_EVENTS`**
    - **Deprecated**: the validator does not raise it. A process with more than one `<bpmn:endEvent>` is valid; the code is kept only so stored validation results that carry it still decode.
13. **`NO_START_EVENT`**
    - **Trigger Scenario**: There is no `<bpmn:startEvent>` in the process.
    - **Trigger Logic**: The validator checks if a start event exists. If `count == 0`, the model is rejected.

14. **`NO_END_EVENT`**
    - **Trigger Scenario**: There is no `<bpmn:endEvent>` in the process.
    - **Trigger Logic**: The validator checks if an end event exists. If `count == 0`, the model is rejected. A process that has no start event and takes an implicit root (§4.2) may end without an end event.

15. **`DANGLING_NODE`**
    - **Trigger Scenario**: A task, gateway, sub-process, call activity or event lacks a sequence flow it needs, as the rules below state. A timer or error boundary event with no outgoing sequence flow is dangling as well; a message boundary event with none is exempt, because it ends its path when it fires (§4.4). A boundary event whose `attachedToRef` names no node is dangling as well.
    - **Trigger Logic**: Every task, gateway, sub-process and call activity needs at least one incoming and one outgoing sequence flow, because a flow that stops at a node cannot be compiled. A start event needs an outgoing flow and an end event an incoming flow. A timer or error boundary event needs an outgoing flow. A message boundary event may have none. A node that lacks a required flow is marked as dangling.

16. **`UNREACHABLE_NODE`**
    - **Trigger Scenario**: A node exists in the model but is unreachable from the Start Event.
    - **Trigger Logic**: The validator runs a Depth-First Search (DFS) traversal starting from the single `<bpmn:startEvent>`. Any node that is not visited in the traversal is flagged as unreachable. A boundary event is a starting point of its own for reachability, since no flow enters it, so a boundary event and the branch behind it are never reported only because the flow of its host task does not reach them. When the host task is itself unreachable, only the task is reported.

17. **`CYCLE_DETECTED` / `UNGUARDED_LOOP`** *(redefined — see §4.4 Guarded-Loop Enforcement)*
    - **Trigger Scenario**: The sequence flows create an **unguarded** cyclic loop — a cycle that cannot be exited. Guarded rework loops (a back-edge from a diverging exclusive gateway that also has a forward exit branch) are **valid** and no longer trigger this error.
    - **Trigger Logic** (`CYCLE_DETECTED`): The compiler classifies back-edges via DFS and runs Tarjan's SCC over the graph to enumerate loops. A loop (SCC with more than one node) is rejected when it has no guarded exit; i.e. it contains no exclusive gateway with an outgoing edge leaving the SCC.
    - **`UNGUARDED_LOOP`**: A separate code emitted when a back-edge is structurally illegal; its source is not a diverging exclusive gateway, an exclusive gateway's outgoing edges are all back-edges (no forward exit), or a node has a self-edge (`u → u`). The validator checks each back-edge's source node type and confirms its originating exclusive gateway retains at least one forward branch. (A self-edge forms an SCC of size 1, so it is caught here rather than by SCC size.) A loop whose only way out is a parallel gateway is `UNGUARDED_LOOP` as well. A receive task is never the source of a revert flow: the compiler follows forward flows only, so a revert out of a receive task would be dropped; a receive task may be the place a revert returns to.

18. **`UNMATCHED_GATEWAY`**
    - **Trigger Scenario**: A split gateway (e.g. Exclusive, Parallel) does not have a corresponding join gateway to merge the execution branches.
    - **Trigger Logic**: The compiler maps split-to-join routing blocks. It traces all path permutations from a split gateway. If any branch terminates or merges at an mismatched gateway type, the gateway is flagged.

19. **`INVALID_SEQUENCE_FLOW_REF`**
    - **Trigger Scenario**: A `<bpmn:sequenceFlow>` references a non-existent `sourceRef` or `targetRef` ID, or has an empty or missing `sourceRef` or `targetRef`, in the main flow or inside a sub-process.
    - **Trigger Logic**: The parser parses sequence flows and builds an adjacency list. If `sourceRef` or `targetRef` is empty or does not correspond to a parsed element ID, the reference is invalid and the error is on the flow's id. A half-drawn flow is never dropped without a message, because a path would vanish from the plan unseen. A stored draft that holds one fails its next validation.

20. **`MULTIPLE_PROCESSES`**
    - **Trigger Scenario**: More than one process would run: two or more processes are executable, not marked ignore and not called by another process. A module file that holds more than one top-level process is refused with the same code.
    - **Trigger Logic**: A workflow runs exactly one process (§4.1.2, pools), so every outside party's pool must carry the zeebe property `ignore=true`. Calls drawn in an outside pool do not count.

21. **`INVALID_SLA_DURATION`**
    - **Trigger Scenario**: A timer boundary event or intermediate timer catch event declares a duration in an invalid format, or one the Execution Service cannot run: it fires a zero timer at once and disables one it cannot parse.
    - **Trigger Logic**: The unified duration converter (`parseDuration`) is applied to the `timeDuration` value. Accepted formats: ISO 8601 (`P3D`, `PT72H`) or Go duration (`72h`, `3h30m`), and the duration must be positive and short enough for the Execution Service to run as a timer (about 292 years at most). Any other format, a zero or negative duration, or one too long emits this error against the boundary event or intermediate catch event node ID. An ISO 8601 duration uses days, weeks, hours, minutes and seconds only, with upper-case designators. Years and months are refused, since they have no fixed length. A week is not combined with other units. The total is above zero. The legacy `sla_duration` Zeebe property is not read; SLA is modelled exclusively via timer boundary events.

22. **`INVALID_BOUNDARY_ATTACHMENT`**
    - **Trigger Scenario**: A boundary event is attached to a node that does not legally host that boundary type, or its `cancelActivity` is not `true`, `false`, `1` or `0` (`1` and `0` mean the same as `true` and `false`). Specifically: an error boundary event attached to anything other than `bpmn:subProcess` or `bpmn:callActivity`, or a timer boundary event whose host is anything other than `bpmn:userTask` or `bpmn:subProcess`. Message boundary events may attach to `bpmn:userTask`, `bpmn:subProcess`, or `bpmn:callActivity`. A timer boundary event may also attach to `bpmn:callActivity`. A node has at most one timer boundary and at most one message boundary, and an error boundary's `errorRef` names a `bpmn:error` of the document. A boundary event carries exactly one event definition: timer, error or message. One with none or with more than one is `INVALID_BOUNDARY_ATTACHMENT`. A boundary event whose `attachedToRef` names no node is `DANGLING_NODE`. After either error no further check runs on that event, so one fault gives one error. An invalid `cancelActivity` is reported and the other checks continue. `cancelActivity` `0` means non-interrupting on every host (user task, sub-process, call activity), as `false` does.
    - **Trigger Logic**: `ValidateBoundaryEvents` in `bpmn_compiler/validator/boundary.go` iterates all boundary events. If `attachedToRef` resolves to an unsupported host element, a second timer or message boundary repeats a host, or an `errorRef` names no error, this error is emitted against the boundary event node ID.

23. **`UNSUPPORTED_ELEMENT`**
    - **Trigger Scenario**: The uploaded XML contains a Tier 2 element that is on the roadmap but not yet supported (§4.1.2 / §4.1.4). Examples: `<bpmn:intermediateCatchEvent>` with a message or signal definition.
    - **Trigger Logic**: `parser.go` checks each scoped element against an `unsupportedElements` map. If a match is found, this error is emitted against the element ID. A `callActivity` inside a `subProcess` is refused with it too: a call is made from the main flow. Distinct from `REJECTED_ELEMENT` — signals "this will be supported in a future version" rather than "permanently rejected".

22a. **`MISSING_DIAGRAM`**
    - **Trigger Scenario**: The uploaded BPMN document has no `<bpmndi:BPMNDiagram>` element.
    - **Trigger Logic**: `ValidateDiagramCompleteness` (in `bpmn_compiler/validator/diagram.go`) returns this error immediately when `len(defs.Diagrams) == 0`. A BPMN document without diagram interchange data cannot be displayed or edited in a visual modeler, so the service rejects it during both validation and compilation.

22b. **`MISSING_DIAGRAM_SHAPE`**
    - **Trigger Scenario**: A node or sequence flow in the process has no corresponding `<bpmndi:BPMNShape>` or `<bpmndi:BPMNEdge>` entry in the diagram interchange section.
    - **Trigger Logic**: `ValidateDiagramCompleteness` builds a set of all shape/edge `bpmnElement` refs in the `BPMNDiagram`. For each activity, gateway, event, and sequence flow it checks that a corresponding shape/edge exists; any missing shape or edge emits this error with the missing element ID as the node ID.

24. **`MISSING_ASSIGNMENT_DEFINITION`**
    - **Trigger Scenario**: A `<bpmn:userTask>` lacks a `<zeebe:assignmentDefinition>` extension element.
    - **Trigger Logic**: The validator checks each `userTask` for a `zeebe:assignmentDefinition` child inside `extensionElements`. If absent, this error is emitted against the task node ID.

25. **`INVALID_ZEEBE_PROPERTY`**
    - **Trigger Scenario**: A `<zeebe:property>` element carries an unrecognized name or a structurally invalid value for a property the compiler actively validates.
    - **Trigger Logic**: *Error severity* — on a `callActivity`, emitted on the call:
      - a `target="Depts"` or `target="Assignees"` input whose source is not a JSON object of strings, written plain or with a leading `=`;
      - a `Depts` key naming a lane the called process does not have or that holds no work, a lane fixed by its own `dept_id`, or one lane twice; or a value naming a lane the calling process does not have;
      - an `Assignees` key that names no task under the call — a key is a task id of the called process, or the ids of the called process's calls leading to a task further down, then that task's id, joined by `::` — or a value that is not a UUID v7;
      - a `target="dept_id"` input, which is not used: a laneless module takes the call's lane;
      - a call that gives `Depts`, `Assignees` or `dept_id` twice, because the value that counts would depend on the order written.

    *Error severity* — on any process, lane, task, call activity, sub-process or sequence flow (inside pools as well): a `zeebe:property` name written twice on one element. Every reader of the properties then sees one value, so the department, the step and the ignore flag cannot disagree. A stored draft that holds one fails its next validation; published versions are unchanged.

      Every `zeebe:property` on a userTask is forwarded verbatim into `StageDef.Extras` without validation; the compiler does not special-case any property name.

26. **`MISSING_MESSAGE_DEFINITION`** *(error or warning severity)*
    - **Trigger Scenario**: A `<bpmn:messageFlow>` whose `messageRef` names a message that is not declared as a `<bpmn:message>` in the root `<bpmn:definitions>` is an **error**: it blocks validation, draft compile and publish. A message flow that ends at a receive task or a message boundary event, or a message boundary event itself, whose message name cannot be resolved is a **warning**, and compilation proceeds.
    - **Trigger Logic**: The declared message IDs are collected from the root definitions. A message that a receive task or message boundary event waits for is named by its `messageRef`, else by the first message flow that ends at it and gives a name (a flow with no name is skipped, so a named later flow still decides), else, for a receive task, by its own `id`; when no name can be found the result is a warning. A send task takes its message name from its `messageRef` alone and raises no issue when that reference does not resolve.

27. **`UNMATCHED_MESSAGE_FLOW`**
    - **Trigger Scenario**: A `<bpmn:messageFlow>` has a source or target that is not a valid endpoint: it does not exist, or it is not a participant or a start event, end event, task, subProcess, callActivity or boundary event of a top-level process. A gateway, or an element inside a subProcess body, is not a valid endpoint although it exists.
    - **Trigger Logic**: Each `messageFlow.sourceRef` and `messageFlow.targetRef` is checked against the participants and the flow nodes of the top-level processes. Any other endpoint triggers this error.

28. **`MAX_DEPTH_EXCEEDED`**
    - **Trigger Scenario**: The longest forward path from the start event to the end event exceeds the maximum node depth (2000), guarding against stack exhaustion / DoS during recursive graph compilation (§4.4). Subprocess paths are counted independently.
    - **Trigger Logic**: After back-edges are stripped, the validator computes the longest forward path (memoised DFS). If it exceeds `maxPathDepth` (2000), this error is emitted against the start event.

29. **`UNRESOLVED_CALLED_ELEMENT`**
    - **Trigger Scenario**: A `<bpmn:callActivity>` is missing its `<zeebe:calledElement processId="...">`, or names something that cannot be called: a `processId` that is neither a process in the document nor a library module the tenant can call (§3.3.18); a pinned version that does not exist or was never published; an archived module; an expression `processId` (a call must name a module); a `versionTag` that is not a positive integer or is missing with `bindingType="versionTag"`; a `versionTag` pinning a library version of a process id the document itself defines, which would leave the local process uncalled; `bindingType="deployment"` without the process in the document; or a `bindingType` other than `latest`, `versionTag` or `deployment`.
    - **Trigger Logic**: at `/validate` and at publish, the library calls are resolved first (`ModuleCalls`, then the module version repository), and each unresolvable one is reported on its call, naming the module and version. A call that gives a `bindingType` other than `latest`, `versionTag` or `deployment` is refused with this code on the call, before any module lookup. A call picks its module version by one of the three binding types, so an unknown value is never read as `latest`. A global starter resolves its calls against global modules only, and a tenant starter against its tenant's modules and the global ones. `ValidateCallActivity` in `bpmn_compiler/validator/call_activity.go` then checks every call against the bundled document.

30. **`NESTED_SUBPROCESS_NOT_SUPPORTED`**
    - **Trigger Scenario**: A `<bpmn:subProcess>` element contains another `<bpmn:subProcess>` directly.
    - **Trigger Logic**: `ValidateProcess` in `bpmn_compiler/validator/validator.go` checks each subProcess for nested child subProcess elements. Only one level of subprocess nesting is supported.

31. **`MISSING_DEPT_INPUT_FOR_MODULE`**
    - **Trigger Scenario**: A `<bpmn:callActivity>` leaves a lane of the called process without a department: the called process has two or more open lanes (lanes with no `dept_id` property) and the call's `Depts` input does not map every one of them.
    - **Trigger Logic**: `ValidateCallActivity` in `bpmn_compiler/validator/call_activity.go` lists the called process's open lanes: lanes that hold work (a task, a callActivity or a subProcess) and no `dept_id`; a laneless process counts as one open lane. A single open lane left unmapped takes the call's own lane. With two or more, each must be mapped, and the error, on the call, names the unmapped lanes. Every open lane has a department in the called plan, even one whose only work is a call that binds nothing in it.

32. **`CALLED_ELEMENT_CYCLE`**
    - **Trigger Scenario**: A chain of `<bpmn:callActivity>` calls returns to a process already on it: a process that calls itself, or A calls B and B calls A.
    - **Trigger Logic**: `ValidateCallGraph` in `bpmn_compiler/validator/call_graph.go` walks the calls of every process in the bundled document. The error is emitted on the callActivity that closes the cycle. The walk follows only calls made by processes that run, and a process marked ignore takes no part in it. A called process runs inside its caller, so a cycle has no finite plan. When a module is saved or published, the library resolution also emits it for a call that reaches the module itself at its latest version (§3.3.18), which would be a cycle once that version is published.

33. **`DUPLICATE_PROCESS_ID`**
    - **Trigger Scenario**: Two `<bpmn:process>` elements in the document share an `id`, or the main process is named like another process of the document: the main plan is named by the process name and a called plan by its id, so the two would share a plan name.
    - **Trigger Logic**: `ValidateCallGraph` in `bpmn_compiler/validator/call_graph.go` emits one error per repeated id. A `calledElement` must resolve to exactly one process. Library modules are bundled under their plan names, so only the author's own file can repeat an id.

34. **`UNSUPPORTED_BOUNDARY_TARGET`**
    - **Trigger Scenario**: A boundary event whose path reaches a `callActivity`, `sendTask` or `receiveTask` before any `userTask`, `subProcess` or end event, or reaches a `subProcess` whose body does not start with a `userTask`.
    - **Trigger Logic**: `ValidateBoundaryEvents` in `bpmn_compiler/validator/boundary.go` follows the boundary's first outgoing flow. A compiled boundary either moves to the department of the first task or subProcess on its path, or terminates when the path reaches an end event first or, for a message boundary event, when it has no outgoing flow (workflow-models LLD §2.3). A path that starts with a call or a message task has neither, so it is refused on the boundary event; putting a userTask before the call or message task gives it one.

35. **`MISSING_DEPT_ID`**
    - **Trigger Scenario**: A task in a workflow lane that has no `dept_id` property; a `callActivity` that binds a module lane to such a lane, through `Depts` or by running a module with one open lane in the call's own lane; or, at publish and `/validate`, any work in a workflow with no lanes at all, and any human task of the expanded plan that runs in no IAM department.
    - **Trigger Logic**: `ValidateDeptID` checks each task's lane, and `ValidateCallActivity` each binding, on the call. A module's own open lanes are exempt: the workflow that calls it binds them. `CompileForPublish` refuses every task, call and subProcess of a workflow with no lanes, on the document before expansion, and then every human task of the expanded plan in no IAM department, on the task or the top-level call that runs it. Work with no IAM department has nobody who could be checked eligible for it.

36. **`INVALID_DEPT_ID`**
    - **Trigger Scenario**: A lane's `dept_id` property is not a UUID.
    - **Trigger Logic**: `ValidateDeptID` parses the value; it is the IAM department every task in the lane runs in.

37. **`INVALID_LANE_NAME`**
    - **Trigger Scenario**: A lane's `name` contains `/`, `::` or `~`; a lane that holds work has no name or a blank one; or two lanes have the same name, compared without case or surrounding space. A lane with no work may stay unnamed.
    - **Trigger Logic**: `ValidateLaneNames` in `bpmn_compiler/validator/process.go` checks every lane of every process in the document. A lane's name is the first part of its tasks' node keys, which consumers split at the first `/`; `::` separates the calls in a scoped key; `~` numbers a lane's later segments (§4.2). A lane name is also its department key, so one name is one department: a blank name would key a task to no department, and a repeated name would merge two lanes into one.

38. **`NO_RUNNABLE_PROCESS`**
    - **Trigger Scenario**: No process would run: every process is marked ignore, or, in a document with several processes, is not executable or is called by another; and a module document that holds no process at all.
    - **Trigger Logic**: A workflow runs exactly one process (§4.1.2, pools); the pool it runs must not carry `ignore=true`. A module file holds exactly one top-level process, whatever its ignore or executable markers. A file with none is `NO_RUNNABLE_PROCESS` and a file with more than one is `MULTIPLE_PROCESSES`, both `422`, and the message gives the count. When no single process can be chosen to run, validation reports the root problem (`NO_RUNNABLE_PROCESS` or `MULTIPLE_PROCESSES`) and the call-graph problems only. The structural rules apply to the process that runs, so they are checked once a root exists.

39. **`IGNORED_LANE_WORK`**
    - **Trigger Scenario**: A lane marked ignore holds a `callActivity`, a `subProcess` or a connector task; a boundary event is attached to a task in such a lane; or a loop's way back holds only such tasks.
    - **Trigger Logic**: An ignored lane's tasks are skipped (§4.1.2, lanes). A call, subprocess or connector there would drop a module or work of the workflow's own, a boundary would wait on a task that never runs, and such a loop would run nothing again.

40. **`CONNECTOR_SECRET_AUTHORED`**
    - **Trigger Scenario**: A connector `serviceTask`'s `<zeebe:ioMapping>` has an input whose `target` is a secret field of its connector type (`storage`'s `accessKey`, `send-email`'s `apiKey`, and so on).
    - **Trigger Logic**: `ValidateConnectorNoAuthoredSecret` in `bpmn_compiler/validator/connector_task.go` compares each input's `target` with the secret fields in `workflow-connectors`' `pkg/registry`. A connector always uses the tenant's stored credential, at `connectors/<tenant>/<type>/<field>`; a diagram never names one, so a secret never appears in a stored plan or a diagram.


41. **`SPLIT_WITHOUT_GATEWAY`**
    - **Trigger Scenario**: A start event, a task, a send or receive task, a `subProcess`, a `callActivity` or a boundary event has more than one outgoing sequence flow.
    - **Trigger Logic**: A flow splits only at a gateway. The error is emitted on the node with the extra flows, inside sub-process bodies as well, and counts forward flows only: the flow of a revert loop back to an earlier node is not a split. A second flow out of an activity cannot be run as a parallel branch, because every activity continues along one flow; a workflow that needs parallel or alternative branches places a parallel, exclusive or inclusive gateway after the activity.


42. **`END_EVENT_WITH_OUTGOING_FLOW`**
    - **Trigger Scenario**: An end event has an outgoing sequence flow.
    - **Trigger Logic**: An end event ends the path it is on, so the compiler stops there and drops whatever the flow leads to. The error is emitted on the end event, in sub-process bodies as well.

43. **`DUPLICATE_ELEMENT_ID`**
    - **Trigger Scenario**: Two elements of one process, flow nodes or sequence flows, share an `id`, a sub-process body included: its elements share the process's id space.
    - **Trigger Logic**: The compiler identifies a node by its id, so a repeated id merges two elements into one stage. One error is emitted per repeated id.

44. **`GATEWAY_BRANCH_WITHOUT_CONDITION`** *(warning)*
    - **Trigger Scenario**: An exclusive gateway has more than one forward flow without a `conditionExpression`.
    - **Trigger Logic**: The Execution Service takes the first flow whose condition holds, or else the first flow with no condition, so at most one flow of a split is the default and a second flow without a condition can never run. The warning is emitted on the gateway and does not block publishing. Revert flows are not counted.

45. **`INVALID_TASK_SCHEDULE`**
    - **Trigger Scenario**: A task's `zeebe:taskSchedule` carries a `dueDate` or `followUpDate` that is neither an RFC 3339 date-time nor an ISO 8601 duration with an optional sign.
    - **Trigger Logic**: The Execution Service reads an RFC 3339 value as a fixed date and a duration as an offset from the instance's base date: `-P5D` is five days before it, `PT4H` four hours after it, `PT0S` the base date itself. A duration has at least one number, so `P` and `PT` are refused. A plain date or any other value would silently remove the task's SLA timers. An empty attribute is allowed. One error is emitted per invalid attribute, on the task.

46. **`INVALID_CONDITION_EXPRESSION`**
    - **Trigger Scenario**: A `conditionExpression` on a flow that leaves a split is longer than 4096 bytes of UTF-8 text, or is not one comparison of a result field with a literal (`[= ] field (=|==|!=) literal`).
    - **Trigger Logic**: The Execution Service evaluates branch conditions with the same shared condition parser of `workflow-models` and fails the gateway at run time on any other form, so a condition it cannot evaluate is refused at validation. A whitespace-only expression is refused too, since it would count as conditional.

47. **`CANDIDATE_GROUPS_INVALID`**
    - **Trigger Scenario**: A user task's `candidateGroups` is present but is not `preparator`, `reviewer` or `approver`.
    - **Trigger Logic**: The value is the department role level a user must hold for the task, and Org & Membership accepts only these three levels, so any other value is refused here instead of reaching it as a malformed request. The three levels are one platform-wide set, not a tenant setting. An absent, empty or over-long value is `CANDIDATE_GROUPS_EMPTY`. Elements other than a user task are not checked.

48. **`UNSUPPORTED_REVERT_TARGET`**
    - **Trigger Scenario**: A revert flow leads back to a `subProcess` or a `callActivity` (the first task on its way back is one of them), or leads back to nothing that runs: its way back reaches no task. When the way back enters a gateway, every branch of it is followed, and the revert is refused when any branch reaches a `subProcess` or `callActivity` first, or when the first path reaches no task.
    - **Trigger Logic**: A revert runs its target's department again from the target, then decides at the gateway once more. A `subProcess` or `callActivity` is a step of its own, not a stage of a department, so the Execution Service has nothing to run again, and a way back with no task has nothing to run at all. The error is emitted on the exclusive gateway the revert flow leaves; looping back to a userTask before the call or subProcess is valid. A stored draft that holds one fails its next validation; published versions are unchanged. The path of a boundary event is judged along its first flow only.

49. **`CONNECTOR_TASK_HAS_ASSIGNMENT`** *(warning severity)*
    - **Trigger Scenario**: A connector `serviceTask` also carries a `<zeebe:assignmentDefinition>`.
    - **Trigger Logic**: Connector tasks are automation-only. The assignment is ignored, and compilation continues.
    - **Resolution**: Remove the `<zeebe:assignmentDefinition>` from the connector task.

50. **`DUPLICATE_SEQUENCE_FLOW`**
    - **Trigger Scenario**: A parallel, exclusive or inclusive gateway has two or more flows to the same target.
    - **Trigger Logic**: A gateway's branches go to different targets: two identical flows from a gateway to one node count as one branch twice, and when both carry a condition the later one would win unseen. One error is emitted per repeated target, on the gateway, inside sub-process bodies as well.
    - **Resolution**: Keep one flow from the gateway to each target.

---

### 3.2 Endpoint Registry

Complete JSON schemas, parameter rules, and data structures are maintained in the [OpenAPI Specification](definition_openapi.yaml).

| Endpoint | Method | Required Roles | Description |
| --- | --- | --- | --- |
| `/workflows` | `GET` | Any | List tenant workflows (paginated, with search, key, is_valid, status, & has_draft filters) |
| `/workflows` | `POST` | Admin | Register new workflow key and create its initial DRAFT workspace |
| `/workflows/:id` | `GET` | Any | Get root workflow metadata and inline version history list (capped by versions_limit) |
| `/workflows/:id/versions` | `GET` | Any | Get paginated list of all versions for a workflow |
| `/workflows/:id/versions/:version_id` | `GET` | Any | Retrieve raw BPMN XML and compiled JSON plan for a version |
| `/workflows/:id/draft` | `GET` | Any | Retrieve detail of the active DRAFT version (XML & compiled plan if valid) |
| `/workflows/:id/draft` | `POST` | Admin | Initialize a new active workspace DRAFT from the current active version |
| `/workflows/:id/draft` | `PUT` | Admin | Update active workspace DRAFT XML/name/description |
| `/workflows/:id/draft` | `DELETE` | Admin | Discard/delete the active workspace DRAFT |
| `/workflows/:id/versions/:version_id/publish` | `POST` | Admin | Compile and publish DRAFT, promoting it to active status |
| `/workflows/:id/archive` | `POST` | Admin | Archive the workflow and set active version to NULL |
| `/workflows/:id/versions/:version_id/clone` | `POST` | Admin | Clone a published/archived version into a new workflow key (as a new draft) |
| `/workflows/:id/versions/:version_id/promote` | `POST` | Admin | Promote an older published version to active (rollback/rollforward) |
| `/workflows/validate` | `POST` | Any | Validate raw BPMN XML on-the-fly (stateless validation) |
| `/workflows/:id/versions/:version_id/validation` | `GET` | Any | Re-run the structural validator against a stored version's own BPMN, read-only (§3.3.12.1) |
| `/workflows/:id/versions/:version_id/nodes` | `GET` | Any | List a published version's human tasks, module tasks included, with each one's node key, department, role level and default users (§3.3.12.2) |
| `/workflows/:id/versions/:version_id/export` | `GET` | Any | Export raw BPMN XML file attachment (supports DRAFT & published versions) |
| `/workflows/:id/versions/:version_id/diff/:target_version_id` | `GET` | Any | Get structural and metadata diff between two versions |
| `/connectors/registry` | `GET` | Any | Serve the modeler-facing element-template (authoring form) catalogue as one object under the `connectors` key, keyed by connector type, generated from `pkg/registry` (§10.14/§10.15). There is no per-connector detail call. Inputs and outputs of an entry are arrays, empty when the connector has none, and an empty registry is `{"connectors":{}}` |
| `/connectors/credentials` | `POST` | Admin | Accept a provider credential for a connector task at authoring time (`storage`/`send-email`), write it to OpenBao, and return the resulting secret path for use in the task's compiled `IOMapping` (§10.15); the `value` is stored as sent, and one made only of whitespace is refused with `400 INVALID_INPUT` |
| `/connectors/credentials/:connector_type/:field_name` | `DELETE` | Admin | Revoke a provider credential for a connector task at authoring time; `connector_type` must be a registered connector type and `field_name` matches `^[a-zA-Z0-9_-]+$` and is at most 128 characters before either reaches the secret path; the answer is `204` for a field that has no secret, as for one that exists |
| `/bpmn/allowed-elements` | `GET` | Any | Serve the modeler-facing BPMN element allowlist (§4.1.2's enforcement list, mirrored) so the frontend's Camunda-based canvas can restrict its palette to what this service will actually accept. UX convenience only — this service's own §4.1.2 422 rejection remains the authoritative enforcement, not the palette (§10.17) |
| `/modules` | `GET` | Any | List reusable BPMN modules visible to the caller (global + their own tenant's), `?scope=`/`?q=` filters (§3.3.18) |
| `/modules` | `POST` | Admin | Create a new module (tenant-scoped; `platform_operator` role required for `scope=global`, §10.16) |
| `/modules/:id` | `GET` | Any | Get a module's metadata + its latest published version's BPMN XML |
| `/modules/:id/versions` | `GET` | Any | List a module's version history, `page`/`limit` (§3.3.18) |
| `/modules/:id/versions/:version_id` | `GET` | Any | Get a specific module version, including a pending DRAFT (§3.3.18) |
| `/modules/:id/versions/:version_id/contract` | `GET` | Any | Get what a caller of the module version binds and names: its slots, its human tasks by `Assignees` key, its messages and error codes, and whether it names users (§3.3.18) |
| `/modules/:id/versions` | `POST` | Admin | Add a new draft version to an existing module; `bpmn_xml` optional, copies the active version forward when omitted (§3.3.18) |
| `/modules/:id/versions/:version_id/publish` | `POST` | Admin | Publish a module draft version, promoting it to active |
| `/modules/:id/usages` | `GET` | Any | List the caller's workflow versions that hold a snapshot of the module, with the module version each uses and whether it is behind (§3.3.18) |
| `/modules/:id` | `DELETE` | Admin | Archive a module (soft delete — published workflow versions keep their snapshot; new publishes can no longer reference it) |
| `/starters` | `GET` | Any | List starter workflows visible to the caller (global + their own tenant's), `?scope=`/`?category=`/`?q=` filters (§3.3.19) |
| `/starters` | `POST` | Admin | Create a starter directly from a raw BPMN XML payload (tenant-scoped; `platform_operator` role required for `scope=global`) |
| `/starters/from-workflow-version/:version_id` | `POST` | Admin | Snapshot one of the caller's own published workflow versions into a new tenant-scoped starter ("save as reusable") |
| `/starters/:id` | `GET` | Any | Get a starter's metadata + its BPMN XML, ready to submit via `POST /workflows` |
| `/starters/:id` | `DELETE` | Admin | Delete a starter (tenant-scoped rows only, or `platform_operator` for `scope=global`) |
| `/healthz` | `GET` | Any | Liveness probe (returns 200 OK) |
| `/readyz` | `GET` | Any | Readiness probe (performs database dependency connection checks, returns 200/503) |
| `/api/v1/internal/events` | `POST` | Internal (service-to-service) | Ingest a domain-event envelope forwarded by the shared workflow-events consumer (`DepartmentMembershipRevoked`, `MembershipRevoked`, `TenantMembershipsPurged`, `TenantStateChanged`). Not exposed on the public gateway. |
| `/api/v1/internal/workflow-versions/:version_id/compiled-plan` | `GET` | Internal (service-to-service) | A workflow version and its stored compiled plan, read by the Execution Service (§3.4.1) |
| `/api/v1/internal/workflows/:id` | `GET` | Internal (service-to-service) | A workflow and its newest versions, read by the Tender Service (§3.4.3) |
| `/api/v1/internal/workflows/:id/versions/:version_id/nodes` | `GET` | Internal (service-to-service) | The human tasks and outside waits of a published version, read by the Tender Service (§3.4.3) |
| `/api/v1/internal/connector-aliases` | `GET` | Internal (service-to-service) | List every REST-call connector alias, read by the connector worker |
| `/api/v1/internal/connector-aliases/rest` | `POST` | Internal (service-to-service) | Create or update a REST-call connector alias |
| `/api/v1/internal/connector-aliases/rest/:alias` | `DELETE` | Internal (service-to-service) | Delete a REST-call connector alias |

---

### 3.3 Endpoint Specifications

#### 3.3.1 List Tenant Workflows

- **GET** `/workflows`
- **Query Params**:
  - `page` (default 1): Pagination page number.
  - `limit` (default 20): Page size (max 100).
  - `search` (optional): Case-insensitive substring search on `name`; the characters `%` and `_` match themselves.
  - `key` (optional): Exact template key match (`template_key = :key`). Used by downstream services (e.g. Execution Service) to bootstrap a workflow start.
  - `is_valid` (optional): Filters on `workflow_version.is_valid` of the workflow's active version (`workflow.active_version_id → workflow_version.id`). `true` returns workflows whose active version has all assignees valid; `false` returns those invalidated by a `DepartmentMembershipRevoked` event. Workflows with no active version (`active_version_id IS NULL`) are excluded when this filter is set because there is no active version to evaluate. The value is `true` or `false`, in lower case.
  - `status` (optional): Filters by workflow active-version state. `active` → `active_version_id IS NOT NULL` (has a published active version). `archived` → `active_version_id IS NULL` (no active published version — either the active version was archived via §3.3.8, or the workflow was never published and only has drafts). The `workflow` table has no status column; this filter is derived entirely from the presence or absence of `active_version_id`. The value is `active` or `archived`, in lower case.
  - `has_draft` (optional, boolean): Filters workflows that have an active draft. Implemented as `EXISTS (SELECT 1 FROM workflow_version WHERE workflow_id = w.id AND status = 'DRAFT')`. The value is `true` or `false`, in lower case.
  - **Filter values**: `is_valid`, `has_draft` and `status` accept only the values named above. Any other non-empty value (`yes`, `TRUE`, `1`, `ARCHIVED`) is `400 INVALID_INPUT` naming the parameter in `validationErrors`, and no query runs. An empty value is the same as leaving the filter out.
- **Response (`200 OK`)**: List of workflows with metadata, current active version pointer, and status:

  ```json
  {
    "workflows": [{
      "id": "7ca648b2-b432-4744-884c-35fd556a310c",
      "key": "tender-review",
      "name": "Tender Document Review Process",
      "active_version_id": "8fa88cde-824c-47bc-836b-665cd42c2222",
      "active_version_number": 3,
      "has_draft": true
    }],
    "pagination": { "total_count": 1, "page": 1, "limit": 20 }
  }
  ```

#### 3.3.2 Create Workflow Definition

- **POST** `/workflows`
- **Request Body**: `key` (business identifier), `name`, `description`, `bpmn_xml` (BPMN 2.0 source).
- **Validation**: Creating a workflow validates the BPMN with the structural rules (§3.3.12) before anything is written. A blocking finding refuses the request with `422 BPMN_VALIDATION_FAILED` and stores nothing. Validation runs before the plan limit is read, so an invalid document never costs a plan lookup. A failure of the validator itself is reported as an error of the service, never as a validation result. A document with warnings only is accepted. The `422` response lists every finding, warnings included, so the author sees all issues in one pass.
- **Response (`201 Created`)**:

  ```json
  {
    "workflow_id": "7ca648b2-b432-4744-884c-35fd556a310c",
    "version_id": "11abcc22-3844-42bc-938b-665cd42c1111",
    "status": "DRAFT",
    "version_number": null
  }
  ```

#### 3.3.3 Get Workflow Root Details

- **GET** `/workflows/:id`
- **Query Params**:
  - `versions_limit` (default 20, max 100): Caps the inline `versions` history array returned.
- **Response (`200 OK`)**: Retrieves the root details along with a simplified array of version history entries (draft, published, or archived) up to `versions_limit`:

  ```json
  {
    "id": "7ca648b2-b432-4744-884c-35fd556a310c",
    "key": "tender-review",
    "name": "Tender Document Review Process",
    "description": "Standard review process for tender proposal documents",
    "active_version_id": "8fa88cde-824c-47bc-836b-665cd42c2222",
    "active_version_number": 2,
    "has_draft": true,
    "created_at": "2026-05-10T08:00:00Z",
    "versions": [
      {
        "id": "8fa88cde-824c-47bc-836b-665cd42c2222",
        "version_number": 2,
        "status": "PUBLISHED",
        "is_valid": true,
        "created_by_user_id": "4da18bde-7244-47ac-986c-665cd42caaaa",
        "created_at": "2026-05-13T10:00:00Z",
        "published_at": "2026-05-14T09:00:00Z"
      }
    ]
  }
  ```

  `has_draft` is true while the workflow holds a `DRAFT` version, the same value the list (§3.3.1) reports. `active_version_number` is returned alongside `active_version_id`, and both are left out when the workflow has no active version. The `versions` array holds the newest versions first, ordered by creation time and then id, at most `versions_limit` of them. Older versions are read with `GET /workflows/:id/versions`.

#### 3.3.3.1 Get Paginated Workflow Versions

- **GET** `/workflows/:id/versions`
- **Query Params**:
  - `page` (default 1): Pagination page index.
  - `limit` (default 20, max 100): Page size.
- **Response (`404 Not Found`)**: The workflow does not exist or belongs to another tenant; the list of its versions is not an empty `200`.
- **Response (`200 OK`)**: Retrieves a page of the workflow's version history. Each item is a summary; the BPMN, the compiled plan and the module references come from the single-version read (§3.3.4), so a page stays small however large the plans are. Each item carries `id`, `status`, `is_valid`, `created_by_user_id` and `created_at`. `version_number` and `published_at` are present once the version is published and are left out for a draft:

  ```json
  {
    "versions": [
      {
        "id": "8fa88cde-824c-47bc-836b-665cd42c2222",
        "version_number": 2,
        "status": "PUBLISHED",
        "is_valid": true,
        "created_by_user_id": "4da18bde-7244-47ac-986c-665cd42caaaa",
        "created_at": "2026-05-13T10:00:00Z",
        "published_at": "2026-05-14T09:00:00Z"
      }
    ],
    "pagination": { "total_count": 1, "page": 1, "limit": 20 }
  }
  ```

#### 3.3.4 Get Workflow Version Details

- **GET** `/workflows/:id/versions/:version_id`
- **Response (`200 OK`)**: Returns the detailed version metadata, validation flags, the raw `bpmn_xml` payload, and the pre-compiled `compiled_plan_json` block.

#### 3.3.4.1 Get Active Workflow Draft

- **GET** `/workflows/:id/draft`
- **Response (`200 OK`)**: Returns the active draft version details. Has the exact same response schema as `GET /workflows/:id/versions/:version_id` (but status is guaranteed to be `DRAFT`).
- **Response (`404 Not Found`)**: `DRAFT_NOT_FOUND` when the workflow exists and has no active draft workspace; `NOT_FOUND` when the workflow does not exist. The save (§3.3.6) and the discard (§3.3.9) answer the same two codes.

#### 3.3.5 Initialize Workflow Draft

- **POST** `/workflows/:id/draft`
- **Invariant**: A workflow may hold at most one `DRAFT` version at any time. If a draft already exists, returns a `409 Conflict` (`DRAFT_ALREADY_EXISTS`).
- **Response (`201 Created`)**: Creates a new version with `DRAFT` status. The draft carries the active version's BPMN XML and nothing else of it. The draft is marked valid and its author is the caller. Its compiled plan, artifact hash, version number, publish time, module references and validation errors are empty. The plan is compiled again when the draft is published.
- **Edge Case (No Active Version)**: If the workflow has never been published (i.e., it only had an initial draft) and the draft was discarded using `DELETE /workflows/:id/draft`, the workflow has no active version pointer (`active_version_id = NULL`). In this state, calling `POST /workflows/:id/draft` has no base version to copy from and returns `409 Conflict` with code `NO_ACTIVE_VERSION`. The admin must delete and recreate the workflow definition or upload a brand new XML via `POST /workflows` to start again.

#### 3.3.6 Update Workflow Draft

- **PUT** `/workflows/:id/draft`
- **Request Body**:

  ```json
  {
    "name": "Tender Document Review Process (Updated)",
    "description": "Updated review process with additional stages",
    "bpmn_xml": "<bpmn:definitions ...>...</bpmn:definitions>",
    "record_version": 3
  }
  ```

- **Semantics**: Updates the active workspace draft. Implements optimistic concurrency control via `record_version` (a monotonic counter): the caller supplies the token via `If-Match: "<record_version>"` header (preferred) or the `record_version` body field — header takes precedence when both are present, and one of them is required (§10.11). The update query filters on `AND record_version = :client_version`; if another update has been applied in the interim, `RowsAffected = 0` → `409 Conflict` (`DRAFT_CONCURRENCY`). The response includes the new `record_version` value. Using a monotonic counter rather than `last_updated_at` avoids false conflicts from sub-millisecond concurrent clock resolution. Validates that the input is well-formed XML on save, but defers semantic graph validation and compilation to the explicit **publish** or **validate** actions. Well-formedness is the whole check: a `bpmn_xml` that is empty text, has no root element or more than one, has a syntax error, carries a document type declaration or exceeds 1,000,000 tokens is refused with `400 INVALID_BPMN_XML` and nothing is stored; a document that is well-formed but not valid BPMN is stored and judged at validation or publish. Saving new BPMN XML to a draft marks the draft valid again, clears its stored validation errors and discards any compiled plan and artifact hash it held, because validity is judged afresh at validation and publish. A save that carries only a name or description leaves them as they were. A name that is present must not be blank: a name made only of whitespace is `422 INVALID_INPUT`, as on create, and a name left out keeps the stored name. A save that carries a name or description updates the workflow's name and description and the draft in one transaction, so a stale `record_version` or a failed write leaves both unchanged. A save that carries only `bpmn_xml` changes the draft alone. When a save loses a concurrency race, the response carries `current_record_version` read back from the draft; if that read finds the draft gone or the database unavailable, the response is `DRAFT_NOT_FOUND` or `503 UPSTREAM_UNAVAILABLE`, never a bare `409`. A save that finds the draft-edit lock held by another save is refused at once with `409 DRAFT_CONCURRENCY` and without `current_record_version`, because the holder's result is not yet known. The client reads the draft again and retries. A failed release of the lock never fails a save that committed; the lock expires on its own after 30 seconds. A name or description over its limit is `422 INVALID_INPUT`. A workflow name is stored as sent, and a field left out of the save keeps its stored value.

#### 3.3.7 Publish Workflow Version

- **POST** `/workflows/:id/versions/:version_id/publish`
- **Request Body**: `{"force_publish_structural": false}`
- **Semantics**: Computes structural diff compared to the previous version. If structural elements changed (e.g. split/join gateways, routing steps) and `force_publish_structural` is `false`, returns `409 Conflict` (recommending a new workflow key).
- **Ownership**: A version that belongs to another workflow of the tenant is `404 NOT_FOUND`, checked before the version's status.
- **Overriding**: If `force_publish_structural` is `true`, the publish transaction overrides the warning and registers the new version under the existing key.
- **Consistency**: The plan, hash, assignees and module references a publish stores always come from the BPMN as it was when the publish compiled it. If the draft is saved after the publish read it and before the publish commits, the publish is refused with `409 Conflict` (`DRAFT_CONCURRENCY`) and the draft stays as saved; the client publishes again.
  A membership revocation that lands between a publish's eligibility check and its commit is not seen by that publish, because the version's assignee rows do not exist yet; the version publishes valid and the next revocation or publish corrects it.

#### 3.3.8 Archive Workflow

- **POST** `/workflows/:id/archive`
- **Semantics**: Sets the active published version status to `ARCHIVED` and clears the active pointer on the root record (`active_version_id = NULL`). Physical SQL deletion of workflows/versions is strictly prohibited due to audit trail requirements.
- **Precondition**: Before archiving, the Definition Service reads the workflow's active instances from the Execution Service's internal API (§3.4.2) to verify that no instances are in `RUNNING` or `PAUSED` state for this workflow definition. If any active instances are detected, the request immediately terminates and returns `409 Conflict` (`ACTIVE_INSTANCES_EXIST`). See §3.4.2 for the contract.
- **Archive semantics**: Archive is non-destructive to in-flight instances. Running instances hold their compiled plan from the moment they started — they never re-fetch it, so archiving the template version has no effect on them. Archive only blocks *new* instance starts. The active-instances guard is an operational safety net to prevent accidental archiving while work is actively in progress; it does not protect running instances from being broken by archive (they cannot be).
- **Concurrency**: Archive acts on the version that is active when it commits, in a serializable transaction that retries. A publish or promote landing at the same moment cannot leave a published version the workflow no longer points to. Archiving a module follows the same rule.

#### 3.3.9 Discard Workspace Draft

- **DELETE** `/workflows/:id/draft`
- **Response (`204 No Content`)**: No response body — the draft is gone.
- **Semantics**: Deletes the un-published `DRAFT` record. Physical deletion is safe here as no runtime instances have been spawned from this draft.
- **Response (`404 Not Found`)**: `DRAFT_NOT_FOUND` when the workflow exists and has no draft; `NOT_FOUND` when it does not exist.

#### 3.3.10 Clone Workflow Version

- **POST** `/workflows/:id/versions/:version_id/clone`
- **Request Body**: `{"new_key": "tender-review-copy", "new_name": "...", "new_description": "..."}`
- **Semantics**: Registers a new root workflow and initializes its first draft using the source version's XML.
  - **Status Constraint**: Only `PUBLISHED` or `ARCHIVED` versions are cloneable. Attempting to clone a `DRAFT` version returns `409 Conflict` (`INVALID_VERSION_STATUS`).
  - **Plan Quota Checking**: Because cloning registers a new root workflow definition, it must check the tenant's plan quota. If the workflow template limit has been reached, the transaction fails with `403 Forbidden` (`PLAN_QUOTA_EXCEEDED`). The quota count and both inserts run in one serializable transaction that retries on a serialization failure, so two clones racing for the last slot cannot both succeed.
  - **Event Emission**: None. A clone creates a DRAFT — no downstream service needs to react until the draft is published, and publish itself emits no event either (§7.2, §10.7).
- **Response (`201 Created`)**: Registers a new root workflow and draft version.

#### 3.3.11 Promote Version to Active (Rollback/Rollforward)

- **POST** `/workflows/:id/versions/:version_id/promote`
- **Semantics**: Atomic pointer swap to select an older published version as the active pointer (`active_version_id`).
  - **Status Constraint**: Only `PUBLISHED` versions can be promoted. Attempting to promote a version in `DRAFT` or `ARCHIVED` status returns `409 Conflict` (`INVALID_VERSION_STATUS`).
  - **Validity Constraint**: A version with `is_valid = false`, one whose assignees lost a required department role, cannot be promoted and returns `409 Conflict` (`INVALID_VERSION_STATUS`). The database enforces it with the status rule, so a revocation that lands after the check and before the write still cannot activate the version.
  - **No Active Version**: Promote is a pointer swap, so it also makes a published version active on a workflow with no active version, for example one that was archived.
  - **Plan Quota Checking**: Making a published version active on a workflow that has no active version and no draft puts that workflow back among the tenant's templates in use, so it is counted against the plan's template limit exactly as a new workflow is. At the limit the request fails with `403 Forbidden` (`PLAN_QUOTA_EXCEEDED`); a limit that cannot be determined (§3.1) fails with `503 UPSTREAM_UNAVAILABLE`. The workflow is read again inside the transaction, together with the check and the pointer swap, which run in one serializable transaction; a concurrent promote of the same version that already won is a success, not a second count. A workflow that already has a draft is already counted, and a swap on a workflow that already has an active version never changes the count, so neither is checked.
  - **Already Active Pointer (Early Exit / Silent No-Op)**: If the target version is already set as the `active_version_id` for the workflow, the API returns a silent `200 OK` early exit without creating a new audit record.
  - **Event Emission**: None. Promote's own state transition (the atomic `active_version_id` pointer swap) commits without enqueueing any outbound event (§7.2, §10.7).

#### 3.3.12 Raw BPMN Validation

- **POST** `/workflows/validate`
- **Request Body**: `{"bpmn_xml": "..."}`
- **Semantics**: Judges the document as publish does. Besides the structural rules, a single-root workflow's plan is compiled and its calls expanded, so the task limit and a task with no default user (codes 8 and 9) are reported here as at publish. The publish checks run only when the structural rules report no error. A document with a structural error returns the structural issues alone, and the task limit and the missing default user errors appear once the structural errors are fixed. `POST /workflows` runs the structural rules only, so a draft can be saved before every task has its user.
- **Response (`200 OK`)**: Returns stateless validation results on-the-fly to support real-time builder linting. `is_valid` is false when any issue has error severity; a missing namespace is such an issue (`MISSING_NAMESPACE`). XML that cannot be parsed, or that holds a forbidden construct, answers `400 INVALID_BPMN_XML`.

  ```json
  {
    "is_valid": false,
    "issues": [
      {
        "code": "MISSING_TASK_DEFINITION",
        "node_id": "UserTask_112",
        "message": "userTask is missing zeebe:taskDefinition",
        "severity": "error"
      }
    ]
  }
  ```

#### 3.3.12.1 Stored Version Validation

- **GET** `/workflows/:id/versions/:version_id/validation`
- **Semantics**: Re-runs `POST /workflows/validate`'s checks against a stored version's own BPMN, in any status. A draft's library calls resolve against the library as it is now; any other version's resolve to the module versions in its `module_refs`, archived or not, so a later module version or an archived module does not change its result (§3.3.18). Read-only — nothing is written, and a version already `PUBLISHED` keeps its status and its `is_valid` flag. If the stored XML cannot be parsed, the read answers `400 INVALID_BPMN_XML`, because the check has nothing to give a verdict on.
- **Why it exists**: a validator rule added after a version was published does not retroactively invalidate it, so a template published under the older rules can still hold a defect that only surfaces when the Execution Service refuses to instantiate it. This endpoint lets an operator find those templates first, one version at a time, and the fix is an ordinary new version (§7.4.3 Flow A).
- **Response (`200 OK`)**: `{"version_id", "status", "is_valid", "issues"}`. The `issues` array carries the same element shape §3.3.12 returns, so one renderer serves both lists; `version_id` and `status` identify which stored version the result describes, which the stateless endpoint has no need of.
- **Implementation**: the version read, then the validation service's `ValidateVersion`, which picks the live library or the version's snapshot by its status.

#### 3.3.12.2 Published Version Nodes

- **GET** `/workflows/:id/versions/:version_id/nodes`
- **Semantics**: Lists the nodes of a `PUBLISHED` or `ARCHIVED` version, read from its stored compiled plan with its calls expanded (`dsl.ExpandCalls`, workflow-models LLD §2.6). A node is a stage of the expanded main plan for which `StageDef.CreatesHumanTask()` holds, in a department that is not ignored: the stages the Execution Service checks for eligibility at instance start and keys in `override_map` (`execution_service.md` §5.5). Nodes come in plan order: department by department, a workflow's own lane segments first, then each call's departments in the order the calls are expanded. A department is a lane segment (§4.2): a task where the flow returns to a lane has the key `<lane>~<n>/<task id>`. Segments are numbered in compile order, so a version that adds a task earlier in a lane, or a branch, can renumber an unchanged task's key: node keys are read per version, never carried from one version to the next.
  The same read lists the version's **waits**: the receive tasks and message boundaries of the expanded main plan that no send task of the plan feeds (`dsl.ExternalWaits`, workflow-models LLD §2.6). Only an outside party's answer completes such a wait, and the Execution Service takes that answer by the wait's key (`execution_service.md` §5.11). Waits come in plan order.
- **Who reads it**: the Tender Service maps a Deliverable's Sections to a workflow's nodes and may name a different assignee per node when it starts the workflow (Tender HLD §6.3, §12.4), matches a node's `extras` to a Deliverable's tiers, finds the node after a Deliverable in `successors`, and reads the waits to know which instance steps an outside party's answer completes; the workflow UI renders the start-time assignee form from it.
- **Response (`200 OK`)**:

  ```json
  {
    "workflow_id": "…", "version_id": "…", "version_number": 3,
    "nodes": [
      {
        "node_key": "CA_Eng::Process_Review/Review_Task",
        "node_id": "Review_Task",
        "name": "Review",
        "stage_type": "review",
        "role_level": "reviewer",
        "department": { "id": "CA_Eng::Process_Review", "label": "Engineering", "iam_department_id": "2200a5ae-…" },
        "default_user_ids": ["018f2d3c-…"],
        "extras": { "tier": "review" },
        "successors": ["CA_Eng::Process_Review/Approve_Task"]
      }
    ],
    "waits": [
      { "key": "Ops/Receive_Bid", "kind": "receive_task", "message": "bid-received" },
      { "key": "Ops/Prepare#Boundary_Withdraw", "kind": "message_boundary", "message": "withdraw" }
    ]
  }
  ```

  A wait's `key` is the receive task's node key, or, for a message boundary, `dsl.BoundaryWaitKey(host, boundary id)`: the host stage's node key, or the id of the subprocess or call the boundary is attached to, then `#` and the boundary's BPMN id. `kind` is `receive_task` or `message_boundary`; `message` is the BPMN message name, for display. `waits` is an empty list when the plan has none.

  `node_key` is `dsl.NodeKey(department.id, stage)` (workflow-models LLD §2.3), the key the Execution Service accepts in `override_map`. A module task's `department.id` is call-scoped (`<call id>::<department>`), and its `label` and `iam_department_id` are those of the lane the call binds it to. `default_user_ids` are the users the published version assigns when the start request names none for the node.

  `extras` are the properties authored on the task (`<zeebe:property>`), by name, and an empty object when there are none. The service does not interpret them. A `tier` property names the approval tier the task serves, and the Tender Service matches it to a Deliverable's tiers.

  `successors` are the node keys of the steps that follow the node on the forward flow. A caller that forces an instance past a node takes its target from them:
  1. Within a department the successor is the next stage. After the last stage it is the first stage of the step that follows.
  2. After an exclusive or parallel split there is one successor per branch, in branch order. A branch with no step of its own gives the step after the join.
  3. The last step of a parallel branch has the step after the join as its successor. The Execution Service refuses a force-forward to it while the parallel step is open (`execution_service.md` §5.10).
  4. A flow that reverts to earlier work gives no successor, and a boundary path is no successor of its host. The steps inside a boundary path have their own successors, and its last step has none.
  5. A successor can be a connector, send or receive step. `nodes` lists only human tasks, so such a key is not in it.
  6. The list is empty when the path ends at the node.
- **Response (`409 Conflict`, `INVALID_VERSION_STATUS`)**: the version is a `DRAFT`, which has no stored plan.
- **Response (`404 Not Found`)**: no such version under this workflow.
- **Implementation**: the version read, then the stored plan's expanded main plan (§7.5), a walk of its departments, a walk of its steps for the successors, and `dsl.ExternalWaits` over the expanded collaboration. Nothing is written.

#### 3.3.13 Export Workflow BPMN

- **GET** `/workflows/:id/versions/:version_id/export`
- **Semantics**: Exports the raw BPMN XML file for any version. `DRAFT` versions are fully exportable, allowing administrators/designers to export work-in-progress XML structures.
- **Response (`200 OK`)**: File download attachment with content type `application/xml`. The download is named `<template_key>-v<version_number>.bpmn`. A draft has no version number, so its file is named `<template_key>-vdraft.bpmn`. A slash, a backslash or a control character in the key is replaced by an underscore, so the name never carries a path. The name is written into `Content-Disposition` as a quoted or encoded value, so a key with a space or non-ASCII characters still gives a valid header.

#### 3.3.14 Get Version Diff

- **GET** `/workflows/:id/versions/:version_id/diff/:target_version_id`
- **Ownership**: both versions must belong to the workflow in the path. If either belongs to another workflow, the response is `404 NOT_FOUND`.
- **Response (`200 OK`)**: Structured JSON payload highlighting added/removed departments, step-level structural alterations and `stage_changes`. A stage present in only one of the two versions is listed in `stage_changes` ("stage added" or "stage removed") and is a structural change. A stage whose timer boundary, message boundary, connector type or required role differs is a structural change as well and is listed in `stage_changes` with the first of "timer boundary changed", "message boundary changed", "connector type changed" and "role changed" that applies, so `metadata_only` is false and a publish needs `force_publish_structural`. The role is the one a task requires in the diagram (its candidate group), not a user's role assignment. A stage whose due date differs is listed in `metadata_changes` as "due date changed", keyed like `stage_changes`; it is metadata, leaves the change type `METADATA_ONLY` and needs no force flag, and the same stage can appear in both lists. `metadata_changes` is an empty array when nothing changed. Assignee and input mapping changes are metadata and are not listed. Steps are compared by position, and each position whose step differs is one step change, so inserting a step lists every later step as changed and a step that moves is reported at every position it shifts. The lists of added and removed department ids are in ascending order. Each list in the response is an empty array when it has no entries.
- **Plan compared**: each version is compared through its stored compiled plan when that plan can be read and expanded, so a published version diffs as it was published. Otherwise the plan is compiled from the version's BPMN: a draft with the tenant's current library modules, a published or archived version with the module versions pinned in its `module_refs`. An unreadable stored plan is not an error and falls back to this compile.
- **Response (`422 Unprocessable Entity`)**: a version that has to be compiled and cannot be built, `BPMN_VALIDATION_FAILED`, with one `validationErrors` entry per issue.

#### 3.3.15 Liveness Probe

- **GET** `/healthz`
- **Response (`200 OK`)**: Standard service health probe returning `{"status": "ok"}` in JSON format. The readiness probe answers `"OK"` (§3.3.16).

#### 3.3.16 Readiness Probe

- **GET** `/readyz`
- **Semantics**: Readiness depends on the database only. The cache state is reported and never fails the probe. The cache ping uses the one-attempt client of §1.9, and a failed ping is logged at Warn and counted in `workflow_definition_service_readiness_cache_ping_failures_total`.
- **Response (`200 OK`)**: The database is healthy. `cache` is `ok`, or `degraded` when Valkey is unreachable. Returns:

  ```json
  {
    "status": "OK",
    "cache": "ok",
    "db_utilization": 0.3,
    "db_conns": 3,
    "db_max_conns": 10
  }
  ```

- **Response (`503 Service Unavailable`)**: The pod is draining → `{"status":"draining"}`; or the database pool health check failed → `{"status":"unavailable","db":"unreachable"}`. A draining pod answers 503 with status `draining` without checking the database. Draining is final for the pod, so the database state no longer matters once it has begun.

---

#### 3.3.17 Internal Event Ingest

- **POST** `/api/v1/internal/events`
- **Caller**: The shared workflow-events consumer (service-to-service). Mounted on an internal route group — **not** behind `ProtectedMiddlewares` and **not** exposed through the Envoy gateway. Admitted by the system caller identity check, and by the `events` rule of the authorization policy for the shared events consumer (§3.4).
- **Semantics**: Accepts a single `events.Envelope[json.RawMessage]`, injects the RLS GUC from the envelope `tenant_id` (`pgcommon.WithGUCSet`, §14), and dispatches on `type`. It handles the four inbound types: `DepartmentMembershipRevoked` and `MembershipRevoked` invalidate templates (§7.4.2, §7.4.5); `TenantMembershipsPurged`, and `TenantStateChanged` with a status of `offboarded`, record the tenant for the purge (§7.4.4, §7.4.6). Any other type is acknowledged and ignored. Redelivery is absorbed by handler idempotency (§2.3.1, §10.9).
- **Request body**:

  ```json
  {
    "id": "f0a11222-3844-42bc-938b-665cd42c9999",
    "type": "DepartmentMembershipRevoked",
    "tenant_id": "7ca648b2-b432-4744-884c-35fd556a310c",
    "data": { "user_id": "3fa1...", "department_id": "..." }
  }
  ```

- **Responses**:
  - `200 OK` / `204 No Content` — processed. A redelivered `id` is reprocessed and converges on the same state (§2.3.1). The consumer marks the message handled.
  - `400 Bad Request` — an envelope that cannot be decoded (a typed member of the wrong JSON type, a `time` that is not RFC 3339), or a handled type's payload or ids that are missing or malformed. Non-retryable; the consumer routes the message to its DLQ after one delivery.
  - `401 Unauthorized` — the system caller identity is missing (§3.4).
  - `405 Method Not Allowed` — a method other than `POST`, answered before the identity check.
  - `413 Payload Too Large` — a body over 10 MiB. Non-retryable.
  - `500 Internal Server Error` — any processing failure, an unavailable database included. The consumer retries and eventually DLQs per its `maxReceiveCount`.
  - `502 Bad Gateway` — `EVENT_DECODE_FAILED`: a handled event type whose schema-registry framed payload cannot be decoded. The consumer retries it.
  - `503 Service Unavailable` — `REQUEST_TIMEOUT` from the shared library, when the 30-second deadline passed before the bodiless `200` was sent (§1.6.1). The event may have been applied; the consumer retries it and the redelivery converges on the same state.
- **Note**: The whole envelope is decoded first, so a typed member (`id`, `type`, `tenant_id`, `time` and the other string members) of the wrong JSON type is `400` whatever the type; `data` is checked only for a handled type. The envelope has no required member; each handled type checks the members it uses. Unknown `type` values are acknowledged with `200` and ignored (logged) without their payload being decoded, whatever the payload holds, so adding new event types upstream does not break delivery and a payload the service cannot read for a type it does not handle is never retried. A type the service handles that reaches the dispatch with no case answers `500 INTERNAL_ERROR`, counted with the event type `unknown` and the result `error`, so the consumer redelivers it.

---

#### 3.3.18 Reusable BPMN Modules

Modules are tenant-authored (or platform-authored, `scope=global`) BPMN processes that a workflow's `<bpmn:callActivity>` calls. They are the one source of module content: a workflow never carries module XML of its own.

- **Identity.** A module's `process_id` is its `<bpmn:process>` id, set when the module is created and kept by every version. It is unique among a tenant's own modules and the global ones: a tenant module cannot take a global module's process id, nor a global module any tenant's (`409 MODULE_PROCESS_ID_CONFLICT`, also returned for a new version whose process id differs). The check and the insert run in one `SERIALIZABLE` transaction with retry, so a tenant module and a global module created at once with one process id cannot both succeed; the database's unique indexes hold each scope on its own. The transaction first takes a lock on the process id that it holds until it ends, so a second create of that process id, in any tenant or the global scope, waits for the first to commit or roll back and is then refused `409 MODULE_PROCESS_ID_CONFLICT` (or proceeds when the first rolled back); it is never left to lose every retry against a create still in progress.
- **Resolution.** A call names a module by `<zeebe:calledElement processId="<process_id>">` and pins a version with `bindingType="versionTag" versionTag="<version_number>"`. With `bindingType` `latest` or absent it takes the module's active version. A call that gives any other `bindingType` than `latest`, `versionTag` or `deployment` is refused with `UNRESOLVED_CALLED_ELEMENT` on the call, before any module lookup, so an unknown value is never read as `latest`. A tenant's calls see its own modules and the global ones; a global module's calls see global modules only. A `versionTag` names a library module. Pinning a process id the file also defines is refused (`UNRESOLVED_CALLED_ELEMENT`), except for a module's call to an earlier version of itself. Whether a call is a library call is judged in the document it was written in, so a module's call never takes over a workflow's local process of the same id. Resolution happens when a workflow or starter is created, at `/workflows/validate`, at publish and for a draft's diff, never at runtime, and walks each module's own calls the same way. A problem inside a module, a call there that does not resolve or a rule its body breaks in the bundled document, is reported on every call of the workflow that reaches it, once per call, its message naming the chain of modules: the module's own nodes are not in the workflow's diagram. A process the file itself defines keeps its problems on its own nodes. A tenant module and a global one cannot share a process id (the create checks inside a serializable transaction); were one pair to exist, the tenant's own would resolve.
- **Snapshot.** A published workflow version records the versions it resolved in `module_refs` and compiles each into its own plan, named `<process_id>@v<version_number>`, so two versions of one module can coexist in a workflow (§4.1.2, §7.5). A stored module list that cannot be read is an error, never read as "no modules", and an entry that names no usable module version is reported as an unresolved call. For a version that is not a draft, a call that names no module version resolves to the highest version of that module in the version's `module_refs`, and a call that names one resolves only to that exact pinned version. A call that matches no pin, or whose pinned module version the caller's tenant cannot read, is an unresolved call. The check never falls back to the live library. A later module version, or archiving the module, never changes a published workflow or a running instance; a workflow picks up a new module version when it is republished with the new pin or with `latest`.
- **Rules for module content.** A module is validated with its own process as the root and its open lanes allowed (§4.1.2), and a module that validates is also compiled and its calls expanded, so one that cannot compile (for instance `TASK_LIMIT_EXCEEDED`) is refused at create, draft and publish rather than when a workflow first calls it. Only errors block; warnings such as `CANDIDATE_USERS_EMPTY` do not, and a refused module upload lists the blocking findings only, where a refused workflow or starter upload lists every finding, warnings included. A global module names no user (`INVALID_CANDIDATE_USER`), neither in a task's `candidateUsers` nor in a call's `Assignees`, because user ids are per tenant; its fixed lanes use catalogue departments, which every tenant shares. A call from a module to itself at its latest version, directly or through other modules, is `CALLED_ELEMENT_CYCLE` when the module is saved or published: once published, latest would be that very version. A call to an earlier pinned version of itself is allowed.

- **GET** `/modules`
  - **Query Params**: `scope` (`global`|`tenant`, optional — omitted returns both; any other value is `422 INVALID_INPUT`, see the `scope` value rule in §3.1), `q` (name substring search; `%` and `_` match themselves), `page`/`limit` (pagination, same defaults as §3.3.3.1).
  - **Search**: `q` matches names that contain the text, ignoring letter case, and does not search descriptions. An empty `q` applies no filter. Any text is accepted, and a term that matches nothing gives an empty list. A query parameter given more than once takes its first value.
  - **Response (`200 OK`)**:

    ```json
    {
      "modules": [
        {
          "id": "9b2e1a10-...",
          "scope": "tenant",
          "name": "Standard Two-Level Approval",
          "description": "Manager approval followed by finance sign-off.",
          "process_id": "Process_TwoLevelApproval",
          "active_version_id": "c1d2e3f4-...",
          "created_at": "2026-08-10T12:00:00Z"
        }
      ],
      "pagination": { "total_count": 1, "page": 1, "limit": 20 }
    }
    ```

- **POST** `/modules`
  - **Request Body**: `name`, `description`, `bpmn_xml` (must contain exactly one top-level `<bpmn:process>`, whose id becomes the module's fixed `process_id`, the value a calling `callActivity`'s `calledElement` names), `scope` (`tenant`, the default; `global` requires the caller to hold `platform_operator`, returning `403` otherwise — mirrors Org & Membership's own `platform_operator`-only gate on its global department catalog, §10.16).
  - **Response (`201 Created`)**: `module_id`, `version_id`, `status` `DRAFT` and `message` `Module created`. The first version is always a draft. It has no `version_number` until it is published, and it is usable in a compile only after the next endpoint publishes it.
  - The submitted `bpmn_xml` runs through the same parser and element allowlist as a workflow (§4.1), with the module rules above, before being stored.

- **POST** `/modules/:id/versions` — add a new draft version to an existing module. `bpmn_xml` is optional: supplied, it's validated and stored as the new draft's content (same validation as create); omitted, the new draft copies the current active version's content forward instead (mirrors `/workflows/:id/draft`'s copy-forward semantics). A supplied `bpmn_xml` that is the empty string is `400 BAD_REQUEST`, as it is on create. The single-DRAFT-per-module invariant is a DB partial unique index, not an app-level pre-check. Adding a version to a module, publishing one and archiving the module check the module's scope before the state of the module or version. A caller who may not change a global module gets `403 FORBIDDEN` even when the module has no active version, so the state of a module the caller may not change is not disclosed. A module that has never been published, or whose active version was archived, has no active version. Adding a version without `bpmn_xml` to such a module is `409 NO_ACTIVE_VERSION`, because there is no active content to copy.
- **POST** `/modules/:id/versions/:version_id/publish` — publishes a draft version. It takes no request body. It validates the version with the module rules, its calls resolved, and stores no compiled plan and no hash, because a module is compiled only as part of a workflow that calls it. It runs neither the structural-divergence check nor the assignee-eligibility check of workflow publish. Numbering the version, setting its status to `PUBLISHED` and making it the module's active version happen in one serializable transaction, retried on conflict. A publish that loses a race to another publish of the same draft is `409 INVALID_VERSION_STATUS`, and a clash on the version number is `409 DRAFT_CONCURRENCY`. In every other respect a module version follows the DRAFT, PUBLISHED, ARCHIVED lifecycle of §2.1.
  - **Numbering**: a module version is numbered one more than the highest number among the module's published and archived versions. A module has at most one `DRAFT`, so two different drafts of one module are never published at once.
- **GET** `/modules/:id` — module metadata, including `process_id`, and its active (published) version's `bpmn_xml`. A module that has no active version, because none is published yet or because it was archived, is returned with its metadata and without `active_version` and `active_version_id`.
- **GET** `/modules/:id/versions` — a module's version history (`page`/`limit` pagination), so the frontend can review non-active versions, including a pending DRAFT before it's published. A module that does not exist, or belongs to another tenant, is `404 NOT_FOUND`, not an empty list.
- **GET** `/modules/:id/versions/:version_id` — a specific module version's metadata + `bpmn_xml`. A module version can be read in any status, a DRAFT and an ARCHIVED one included. A module version is addressed through its own module. A version that belongs to another module than the one in the path is `404 NOT_FOUND` on a read and on a publish, checked before the version's status, so the path cannot be used to find versions of other modules.
- **GET** `/modules/:id/versions/:version_id/contract` — what a workflow calling this module version binds and names, for the call's `Depts` and `Assignees` forms. Any status, a DRAFT included. If the stored XML cannot be parsed, the read answers `400 INVALID_BPMN_XML`. The module's own library calls resolve against the library as it is now, as when the version is saved, and the module is compiled with its own process as the root and its open lanes allowed.
  - `slots`: the module's own lanes, in plan order, each `{id, label, open}`, one per lane however many segments it has (§4.2). A slot's `id` is its lane's name, the key a call's `Depts` maps, which binds every segment of the lane. An open slot has no `dept_id` and a call binds it (§4.1.2); a fixed slot carries its `iam_department_id`. A laneless module has one open slot, named by its process id. The module is compiled as a call compiles it, so an open lane that holds only a call is a slot too.
  - `tasks`: every human task the module runs, its called modules' included, each `{assignee_key, node_id, name, slot, stage_type, role_level, default_user_ids}`. `assignee_key` is the key a call's `Assignees` takes: the task's id, or the ids of the calls leading to it and then its own, joined by `::`. `slot` is the module's own slot the task runs in, found by following each call's `Departments` binding back up; a task in a called module's fixed lane has no `slot` and carries that lane's `iam_department_id`. The module's own tasks come first, department by department, then each call's tasks in the order the calls run.
  - `messages` and `error_codes`: the names of the `<bpmn:message>` elements and the codes of the `<bpmn:error>` elements in the module's document and its called modules', deduplicated and sorted.
  - `names_users`: whether any task has a default user. A global module never names one.
  - **Response (`422`, `BPMN_VALIDATION_FAILED`)**: the version no longer compiles, for example a `latest` call whose module was archived; `validationErrors` names each problem.
- **GET** `/modules/:id/usages` — the caller's workflow versions whose `module_refs` include the module: `workflow_id`, `workflow_key`, `workflow_name`, `version_id`, `version_number`, `status`, `module_version_number`, and `behind` (true when the module's active version is newer). The basis for "update available" in a UI. The usages are returned in one response, without paging, under the `usages` key. The list holds one entry per module reference, so a workflow version that references two versions of the module appears twice. Entries are ordered by workflow name, then workflow version number from newest to oldest, then module version number from oldest to newest. Only published and archived workflow versions hold module references, so every entry has a workflow version number. A module with no usage returns an empty list.
- **DELETE** `/modules/:id` — archives the module (`active_version_id → NULL`, and the archived version's own `status → ARCHIVED`, mirroring §3.3.8). New publishes can no longer reference any of its versions; published workflow versions keep their snapshot. A module with no active version has nothing to archive and is `409 NO_ACTIVE_VERSION`. Archive reads the active version inside its serializable transaction, so concurrent archives retire it once.
  - **Refused while in use** (`409 MODULE_IN_USE`): the archive is refused while, in the caller's tenant, a `PUBLISHED` workflow version holds the module in its `module_refs` (the data `GET /modules/:id/usages` reads) or a workflow draft has a call activity that names the module's process id. Archived workflow versions do not count. The problem lists each use under `uses`: the workflow id, the workflow key, the status (`PUBLISHED` or `DRAFT`) and, for a published version, its version number. The check runs inside the archive's serializable transaction. A global module is checked against the caller's tenant only, because no read crosses tenants, so a tenant that uses a global module never blocks, and is never blocked by, another tenant. Archiving is not permanent: publishing a new draft of an archived module makes it active again.

#### 3.3.19 Starter Workflows

Starters are complete, ready-to-use BPMN diagrams a tenant can start authoring from — a point-in-time snapshot, not a live link to any workflow. "Using" a starter is nothing more than handing its `bpmn_xml` to the ordinary `POST /workflows` (§3.3.2) a human pasting hand-authored XML would use — this service gains no new compile-time or publish-time behavior for starters at all.

- **GET** `/starters`
  - **Query Params**: `scope` (`global`|`tenant`, optional — omitted returns both), `category` (free-text filter, e.g. `approval`, `onboarding`), `q` (name search; `%` and `_` match themselves), `page`/`limit`. A `scope` other than `global` or `tenant` is `422 INVALID_INPUT` (the `scope` value rule in §3.1).
  - **Filters**: `category` matches the stored category exactly, letter case included, and an empty `category` applies no filter. `q` matches names that contain the text, ignoring letter case, and does not search descriptions. An empty `scope`, `category` or `q` is the same as omitting it. A query parameter given more than once takes its first value.
  - **Response (`200 OK`)**:

    ```json
    {
      "starters": [
        {
          "id": "4f5e6d7c-...",
          "scope": "global",
          "name": "Standard Purchase Approval",
          "description": "Two-step manager + finance approval for purchase requests.",
          "category": "approval",
          "created_at": "2026-08-01T09:00:00Z"
        }
      ],
      "pagination": { "total_count": 1, "page": 1, "limit": 20 }
    }
    ```

- **GET** `/starters/:id` — returns the starter's full `bpmn_xml` alongside its metadata. The frontend submits that `bpmn_xml` unmodified as the `bpmn_xml` field of a `POST /workflows` call to actually create a new tenant workflow from it — this endpoint does not itself create anything.
- **POST** `/starters` — `name`, `description`, `category`, `bpmn_xml`, `scope` (same `tenant`-default/`platform_operator`-for-`global` rule as modules). Runs through the same parser/element-allowlist validation as any BPMN upload before being stored. The `201` carries the stored `created_at` and `updated_at`. A name made only of whitespace is `422 INVALID_INPUT`. A `name` is at most 255 characters, a `description` at most 2 000 and a `category` at most 64 (§3.1). An unknown `scope` is `422 INVALID_INPUT` before the `platform_operator` check.
  - **Library calls**: creating a starter resolves the library calls in its `bpmn_xml` as §3.3.18 describes, so a starter never calls a module that cannot be called. A global starter resolves its calls against global modules only. A tenant starter resolves them against its tenant's modules and the global ones. Each call that does not resolve is reported on its call id as `UNRESOLVED_CALLED_ELEMENT`, and no starter is stored. The stored `bpmn_xml` is exactly the text the caller submitted.
  - **Validation findings**: findings with warning severity do not block the creation of a starter and are not returned on success. Any other finding blocks it with `422 BPMN_VALIDATION_FAILED`, and `validationErrors` then lists every finding, warnings included.
- **POST** `/starters/from-workflow-version/:version_id` — convenience endpoint: reads the caller's own `workflow_version` row (must belong to their tenant, RLS-enforced; must be `PUBLISHED` or `ARCHIVED`, same status constraint as `/clone`, §3.3.10) and snapshots its `bpmn_xml` into a new `scope=tenant` starter — the "save one of my own workflows as a reusable starter" action. Request body: `{"name": ..., "description": ..., "category": ...}`. `source_workflow_version_id` is recorded for traceability only (informational; the starter's content is copied, not linked, so a later edit to the source workflow never changes an already-created starter).
- **DELETE** `/starters/:id` — deletes the row (tenant-scoped rows only via the normal RLS-bound role; `platform_operator` required for `scope=global`, same as creation).

#### 3.3.20 BPMN Element Allowlist Discovery

- **GET** `/bpmn/allowed-elements`
- **Response (`200 OK`)**: the allowlist that §4.1.2's compiler enforcement reads, one shared source from the `workflow-models` library (§10.17) with no separate maintenance. The response lists every element the compiler accepts, structural and diagram-only elements included. The list comes from the shared models library and is returned unfiltered, so the endpoint cannot drift from the compiler. A client that builds a palette selects the palette elements from the list itself. The example is illustrative and does not fix the content of the list:

  ```json
  {
    "elements": [
      "definitions", "process", "startEvent", "endEvent", "userTask",
      "exclusiveGateway", "parallelGateway", "inclusiveGateway",
      "sequenceFlow", "callActivity", "subProcess", "sendTask",
      "receiveTask", "boundaryEvent", "serviceTask"
    ]
  }
  ```

  `serviceTask`'s presence in this list is unconditional — the `connector:`-prefix scoping (§4.1.2, §10.13) is a compile-time attribute check this endpoint does not attempt to encode; a modeler UI restricting its palette to this list still relies on the compiler's own 422 to catch a `serviceTask` with no valid `connector:` type. This endpoint is a UX convenience for configuring the palette, never the enforcement boundary (§10.17) — a bug or bypass in the frontend's palette restriction cannot let an actually-disallowed element through; §4.1.2's server-side rejection is unconditional and doesn't consult this endpoint or trust anything the client sends.

---

### 3.4 Internal HTTP API

The Definition Service and the Execution Service call each other over HTTP, on each service's internal route group, `/api/v1/internal`. The public gateway does not route that group, and requests on it carry no gateway identity headers.

**Contracts.** Each service owns an OpenAPI document for the internal endpoints it serves, `api/internal-openapi.yaml`, with a design-repo copy (`definition_internal_openapi.yaml`, `execution_internal_openapi.yaml`). A service that calls another keeps a byte-identical copy of the callee's document in `api/contracts/`. `api/contracts/SOURCES` names the commit it was taken from and the routes the caller uses. `make contract-check` passes a copy that equals the callee's file, and one that differs only in ways that cannot break those routes (oasdiff from the copy to the callee's file). A breaking change on a route the caller uses fails it, so a callee's wording, examples and other routes never stop a caller's build. Each side tests against the document:

- the server sends requests through its real router and validates each response against its own document;
- the client validates each request it sends, and parses the document's response examples, against its copy.

**Documentation routes.** The API documentation routes are served only when `APP_ENV` is `dev`: `/swagger/`, `/asyncapi`, `/api/openapi.yaml` and `/api/internal-openapi.yaml`. In every other environment they are not registered and answer as a path no route serves, a `404 NOT_FOUND` problem, so the service does not publish its contracts. These routes sit outside the authenticated groups and need no identity header.

- The public and internal OpenAPI documents are served as files at `/api/openapi.yaml` and `/api/internal-openapi.yaml`, so Swagger UI at `/swagger/` can load them. Swagger UI offers the internal document beside the public one.
- `GET /asyncapi` renders `api/asyncapi.yaml` as an HTML page. It exposes the contract and never tenant data. A schema reference cycle in the document is rendered once and does not end the process. An unreadable document answers the `500` problem.

**Authentication.** Internal calls follow the convention the IAM services use among themselves. A caller sends the reserved system identity: `x-tenant-roles` holding `iam-system` and an `x-user-id`, and `x-tenant-id` when the call concerns one tenant. The callee answers a request without both with `401` and a ProblemDetails body. The headers are not a credential. Mutual TLS in the mesh names the calling workload by its service account, and the authorization policy admits each internal route group for its own callers only. The policy holds one rule per route group: `events` (`/api/v1/internal/events`) admits the shared events consumer; `compiled-plans` (`/api/v1/internal/workflow-versions/*`) admits the Execution Service API and the Execution Service worker; `workflow-reads` (`/api/v1/internal/workflows/*`) admits the Tender Service; `connector-alias-read` (`/api/v1/internal/connector-aliases`) admits the Execution Service connector worker; `connector-alias-write` (`/api/v1/internal/connector-aliases/*`) admits the service that owns the aliases, the Tender Service, a placeholder until Platform confirms it. A route group with no caller has no rule and stays closed, and a first rule admits every path outside `/api/v1/internal/` so that gateway traffic, the probes and the metrics are unaffected. A Kubernetes NetworkPolicy admits the named caller pods on the HTTP port: the Execution Service and the shared events consumer from the release namespace, and the Tender Service, which reads workflows and writes the aliases, from its own namespace through an `allowedCallers` entry with a `namespaceSelector`. The namespace `tender-app` and the pod `tender-service` are placeholders until Platform confirms them. Every caller of every route group appears in both the authorization policy and the NetworkPolicy, because a caller the NetworkPolicy does not admit never reaches the mesh check. The policy needs a sidecar with mutual TLS on both ends, and the mesh-wide `PeerAuthentication` is Platform's. The chart refuses to render with the policy off for `staging` and `prod` unless it is explicitly allowed, since only the NetworkPolicy would then stand in front of the internal routes. A request refused for a missing system identity is counted in `workflow_definition_service_system_caller_rejected_total` with the reason `missing_user` or `missing_role`. The router matches the raw path and answers `404` for a path with an encoded slash (§1.6.1), so the policy and the router read an internal path the same way. No shared secret exists, and a local run without a mesh trusts the headers.

**Tenant scope.** The tenant travels in the request, as a `tenant_id` query parameter or body field, or in the event envelope. The handler sets the `app.tenant_id` GUC from it before any database access. The request log of a read names the query's tenant as `tenant_id`, whatever `x-tenant-id` the caller sends.

---

#### 3.4.1 Served — compiled plan

- **GET** `/api/v1/internal/workflow-versions/{version_id}/compiled-plan?tenant_id={uuid}`
- **Callers**: the Execution Service, at instance start, from its compiled-plan cache, and from the Temporal `GetCompiledPlan` activity in `cmd/worker`.
- **Response (`200 OK`)**: `{workflow_id, version_id, version_number, status, is_valid, compiled_plan}`.
  - `compiled_plan` is the stored `dsl.CompiledCollaboration` as a JSON object, its calls not expanded, or `null` for a version with none. Its own `schema_version` is the DSL schema major version.
  - `version_number` is `null` for a `DRAFT`.
  - Every status is returned; the caller refuses a version that is not `PUBLISHED` or not valid.
- **Errors**: `400` for a `version_id` or `tenant_id` that is not a UUID in any spelling (§3.1); `401`; `404` when the tenant has no such version; `503 UPSTREAM_UNAVAILABLE` when Postgres is unreachable on a cache miss, so the caller can tell a transient outage from a defect; `500` for any other failure. A cache hit needs no database.
- **Cache**: a fail-open Valkey entry under `wf:plan:<tenant_id>:<version_id>` (TTL `CACHE_COMPILED_PLAN_TTL`). The entry is written on a miss only for a version that is `PUBLISHED` and valid. A draft, an archived version and a published version that is marked not valid are read from Postgres on every call and are never cached, so publish and archive leave no stale entry. After writing an entry the service reads the version again and deletes the entry when the version is no longer `PUBLISHED` and valid, or when that read fails, so a revocation that runs between the first read and the write leaves no entry. Archive and a membership revocation that marks the version not valid also delete the entry. A cache hit is served without a status check. When a delete fails the entry stays until `CACHE_COMPILED_PLAN_TTL` expires, and the failure does not fail this read. A cache error falls through to Postgres.

The other served endpoints, `POST /events` (§7.4) and the connector-alias registry (§10.15), are in the same document.

#### 3.4.2 Called — the Execution Service

From the Execution Service's internal document (`execution_service.md` §5.3):

| Endpoint | Called from | Result |
|---|---|---|
| `GET /api/v1/internal/workflows/{workflow_id}/active-instances?tenant_id=` | the archive guard (§3.3.8) | `{has_active, count}`; `has_active` refuses the archive with `409 ACTIVE_INSTANCES_EXIST` |
| `POST /api/v1/internal/users/{user_id}/pause-tasks`, body `{tenant_id, department_id?}` | membership-revoked events (§7.4.2, §7.4.5) | `204` |

- **Department scope**: the body carries `department_id`, the UUID of the revoked department, when a department revocation causes the call. Execution then pauses only the instances that hold the user's active task in that department; an instance that also holds the user's task in another department is paused as a whole, because a pause stops the instance. A removal from the tenant sends no `department_id`, and Execution pauses every instance that holds a task of the user. The field is optional on Execution's side, and a value that is not a UUID is a `400` there.
- **Retries**: the client (`internal/adapter/outbound/http/execution_client.go`) makes 3 attempts, each bounded by `EXECUTION_CLIENT_TIMEOUT`. It retries a transport error or a `5xx` after 50ms, then 100ms, capped at 500ms.
- **Errors**: any failure is `UPSTREAM_UNAVAILABLE` (`503`), and the archive is never committed while the guard is unresolved.
- **Address**: `EXECUTION_SERVICE_URL`. With it empty (`APP_ENV=dev` only) no client is built: the archive guard is skipped and no tasks are paused.

#### 3.4.3 Served — workflow and version nodes

- **GET** `/api/v1/internal/workflows/{id}?tenant_id={uuid}&versions_limit={1..100}`
- **GET** `/api/v1/internal/workflows/{id}/versions/{version_id}/nodes?tenant_id={uuid}`
- **Callers**: the Tender Service. Its jobs start a Stage for a tenant with no user, so they hold no gateway identity and cannot use the public routes.
- **Response (`200 OK`)**: the bodies of the public `GET /workflows/:id` (§3.3.3) and `GET /workflows/:id/versions/:version_id/nodes` (§3.3.12.2), from the same reads. `versions_limit` defaults to 20.
- **Errors**: those of the public routes, except that the identity is the system caller's and the tenant is the query's. `400 BAD_REQUEST` for a path id or a `tenant_id` that is not a UUID, the path ids checked first; `400 INVALID_INPUT` for `versions_limit`; `401`; `404` when the tenant has no such workflow or version; `409 INVALID_VERSION_STATUS` for the nodes of a `DRAFT` or of a version with no stored plan; `503 UPSTREAM_UNAVAILABLE`; `500`.
- **Cache**: none. Each call reads Postgres under the tenant's row-level security.

## 4. Core Modules: Parser, Compiler & Validation

This section details the internal mechanics of the BPMN Parser, the Graph Compilation Engine, and the Validation Rules.

### 4.1 BPMN Parser Internals

The Parser maps raw BPMN 2.0 XML using Go's standard `encoding/xml` package. It extracts workflow structure from standard BPMN elements and runtime configuration from Zeebe extension properties inside `<bpmn:extensionElements>`. Only the elements and properties listed below are recognized; anything outside this allowlist is silently ignored during parsing and flagged during validation.

---

#### 4.1.1 Required XML Namespace Declarations

A valid BPMN file submitted to this service **must** declare the following namespaces on the root `<bpmn:definitions>` element. The parser validates namespace presence before attempting any structural parsing.

| Prefix | Namespace URI | Required | Purpose |
| --- | --- | --- | --- |
| `bpmn` | `http://www.omg.org/spec/BPMN/20100524/MODEL` | Yes (Enforced) | Core BPMN 2.0 model elements |
| `zeebe` | `http://camunda.org/schema/zeebe/1.0` | Yes (Enforced) | Zeebe extension properties (custom metadata) |
| `bpmndi` | `http://www.omg.org/spec/BPMN/20100524/DI` | Expected (Not Enforced) | Diagram interchange (layout) |
| `dc` | `http://www.omg.org/spec/DD/20100524/DC` | Expected (Not Enforced) | Diagram common (bounds) |
| `di` | `http://www.omg.org/spec/DD/20100524/DI` | Expected (Not Enforced) | Diagram interchange (edges) |

A namespace counts only as a real declaration: the root element in the BPMN namespace and the Zeebe namespace declared on some element; a namespace named only in a comment does not count. Missing `bpmn` or `zeebe` namespaces end parsing before it starts and are reported as `MISSING_NAMESPACE` inside a `422 BPMN_VALIDATION_FAILED` answer. The diagram interchange namespaces (`bpmndi`, `dc`, `di`) contain layout bounds and coordinates used by visual canvas modeling tools, but are not strictly enforced during execution plan compilation.

---

#### 4.1.2 Supported BPMN Elements

Elements are classified into three tiers. The raw-XML denylist scan (`rejectedElements` / `unsupportedElements` in `parser.go`) covers all Tier 2 and Tier 3 tag names explicitly, because `encoding/xml` silently drops unknown elements rather than surfacing errors. The Tier 1 allowlist this section documents is sourced from `workflow-models`' shared `pkg/enums.AllowedBPMNElements` (§10.17) — this compiler's own enforcement, not just a description of it; a modeler UI's palette-configuration copy comes from the same source via `GET /bpmn/allowed-elements` (§3.3.20), but that endpoint is never the enforcement boundary — a bug or bypass there cannot let a disallowed element through this parser.

##### Tier 1: Fully Supported

> Root Structure

- `<bpmn:definitions>` — attrs: `id`, `targetNamespace`. Exactly 1.
- `<bpmn:collaboration>` — optional wrapper for multi-pool models. **One pool runs.** The workflow is the one process that is executable, not called by another process, and not marked ignore. Every other pool is an outside party, drawn for context: it produces nothing. Two runnable processes are `MULTIPLE_PROCESSES`; none is `NO_RUNNABLE_PROCESS`. A document with exactly one process that is not ignored runs that process whether or not it is marked executable; the executable flag decides only when there are several processes.
- `<bpmn:participant>` — attrs: `id`, `name`, `processRef`.

  **Ignored pool** — a process carrying `<zeebe:property name="ignore" value="true"/>` in its process-level `<zeebe:properties>` is an outside party's pool. It is never run, and no plan is compiled for it. Its tasks and sequence flows are not checked, and the calls drawn in it are never made: they run no module, and do not make the process they name a called one. The document as a whole still uses only recognized elements. A pool that is not executable and that nothing calls is treated the same way. The pool that runs talks to an outside pool only through message flows: its receive tasks and message boundaries wait for a message the Tender Service delivers into the instance, and its send tasks have no effect outside the instance. A real outward action is a connector task.

  **Modules always run.** A process that another process calls runs as a module (`callActivity` below), whether or not it is executable. A call to a process marked ignore is `UNRESOLVED_CALLED_ELEMENT`: a process cannot be both an outside party and a module.

- `<bpmn:process>` — attrs: `id`, `name`. The one that runs, its modules, and any outside parties' pools.
- `<bpmn:laneSet>` — attr: `id`. Exactly 1 per process.
- `<bpmn:lane>` — attrs: `id`, `name`. 1–100 per laneSet. Its stretches on each path become `DepartmentDef`s (§4.2). Lane `name` is the authoritative department identifier; the Profile Service owns the format.

  **Ignored lane** — a lane carrying `<zeebe:property name="ignore" value="true"/>` stands for an outside party inside a process that runs, as an ignored pool does outside it. Its user, send and receive tasks are skipped: they compile to no stage and no department, and need no task type, user or `dept_id`. Its events and gateways still apply, and the flow runs on to the next task outside the lane; a boundary's path runs on past skipped tasks the same way. A gateway after a skipped task decides on the result of the last task that ran: the person doing that task waits for the outside party and records its answer. A message flow into a skipped task names nothing to wait for. A `callActivity`, `subProcess` or connector task in an ignored lane, a boundary event on a skipped task, and a loop whose way back to its gateway holds only skipped tasks are `IGNORED_LANE_WORK`; a loop that also passes a task of the workflow's own returns to that task. A module's ignored lane is not one of its slots, and a call's `Depts` cannot map a module lane to an ignored lane of the caller (`INVALID_ZEEBE_PROPERTY`). A boundary whose path enters a `subProcess` whose tasks all sit in ignored lanes is valid: its target is the lane that holds the sub-process, since the sub-process runs no task of its own and so holds no department segment.
- `<bpmn:flowNodeRef>` — text content is a node ID. Associates flow elements to a lane. Determines task department.
- `<bpmn:error>` — root-level named error definition; `id` and `errorCode` attrs. Referenced by error end events and error boundary events.
- `<bpmn:message>` — root-level message definition; `id` and `name` attrs. Referenced by `messageFlow`, `receiveTask`, and message start events.

> Flow Nodes

- `<bpmn:startEvent>` — Exactly 1 per process. Supported definitions: blank (manual trigger), `<bpmn:messageEventDefinition>` (correlated start from a messageFlow), `<bpmn:timerEventDefinition>` (scheduled start). A `<bpmn:signalEventDefinition>` start is refused with `UNSUPPORTED_ELEMENT`. No incoming flows.
- `<bpmn:endEvent>` — At least 1 per process. Named end events compile to outcome labels. Inside a subprocess, `<bpmn:errorEventDefinition errorRef="..."/>` declares a rejection throw.
- `<bpmn:userTask>` — 1–1000 per process. Must carry `zeebe:taskDefinition` and `zeebe:assignmentDefinition` (§4.1.3). Belongs to one lane; if the XML lists it in two lanes, the first lane that lists it holds it.
- `<bpmn:sendTask>` — Outbound message to another participant. Must carry `<zeebe:taskDefinition type="..."/>` identifying the message worker.
- `<bpmn:receiveTask>` — Waits for an inbound message, named, in order, by its `messageRef`'s `<bpmn:message>`, by the message flow into it (Message Flow Name Resolution below), or by its own `id`. The name is `StageDef.Extras["message"]`.
- `<bpmn:sendTask>` — its message name is the name of its `messageRef`'s `<bpmn:message>`; when the reference does not resolve, the stage carries no message name and no issue is raised.
- `<bpmn:serviceTask>` — **Scoped exception to the Tier 3 rejection below.** Recognized only when `<zeebe:taskDefinition type="connector:<name>"/>` carries the `connector:` prefix — an automatic task, run without a human. Compiles to `StageDef.Type = enums.StageTypeConnector` (`"connector"`) plus `StageDef.ConnectorType = "<name>"` (the prefix is stripped once, at compile time — Execution Service never re-parses it), and `StageDef.IOMapping` from the element's `<zeebe:ioMapping>` (`workflow_models_lib.md` §2.3). Dispatch of the actual connector call happens outside this service entirely — see `workflow_connectors.md` (worker placement is decided there, a `cmd/connector-worker` binary inside `execution_service`'s own repo; this compiler's output was written placement-agnostic and needed no change either way). A `serviceTask` with any other `type`, or none, is still `REJECTED_ELEMENT` exactly as before; this is not a general un-rejection of `serviceTask`. Input mapping via `<zeebe:ioMapping>`, same as `callActivity` (§4.1.2 above). See §4.1.3.3 for the full extension contract.
- `<bpmn:parallelGateway>` — 0–N. Concurrent department execution. Split/join pairs required.
- `<bpmn:inclusiveGateway>` — 0–N. Split/join pairs required. A gateway whose outgoing flows carry no `<bpmn:conditionExpression>` compiles exactly like a `parallelGateway`: every branch runs and the join waits for all of them. A condition on any outgoing flow is refused with `UNSUPPORTED_ELEMENT`, because running only some of the branches is not supported; use an exclusive gateway to choose one.
- `<bpmn:exclusiveGateway>` — 0–N. Routing-only branching + guarded rework loops. Every outgoing flow of a split carries `<bpmn:conditionExpression>` except at most one default flow, which the Execution Service takes when no condition holds (code 44). Split/join pairs required.
- `<bpmn:subProcess>` (embedded, non-event, non-ad-hoc) — 0–N. Grouped sub-flow with its own start/end events, userTasks, and gateways. Must **not** contain an internal `<bpmn:laneSet>` — tasks inside a subprocess belong to the department of the subprocess's containing lane in the parent process. If a subprocess logically spans multiple departments, those tasks must be modelled as separate activities in the parent process lanes connected via parallel gateways. Must use `<bpmn:userTask>` (not plain `<bpmn:task>`) for all internal activities.
- `<bpmn:callActivity>` — 0–N. References a named reusable sub-process via `<zeebe:calledElement processId="..."/>`. The called process runs as a module whether or not it is executable, and must not be marked ignore. It is either a process in the same file, private to the workflow, or a library module resolved by `processId` and version (§3.3.18). Each called process is **compiled once, into its own plan** in `CompiledCollaboration.Plans`, named by its process id — `<process_id>@v<version_number>` for a library module version — and each call site compiles to one `ExecutionStep.CallPlan` naming that plan (`workflow_models_lib.md` §2.5). Consumers expand calls with `dsl.ExpandCalls` (§2.6 there), so the same module called from two places gives two separate sets of tasks, each in the department its call binds.
  - **Departments.** A lane of the called process that holds work (a task, a callActivity or a subProcess) becomes one of its plan's departments. With a `dept_id` property it is *fixed* to that department, and no call can remap it. Without one it is *open*, and each call binds it to one of the caller's lanes: through the `Depts` input, or, when the called process has exactly one open lane (a laneless process counts as one), by default to the lane the callActivity itself sits in. A bound lane takes the caller lane's department and IAM id. Open lanes are the one place a lane may lack `dept_id`. See the **Depts dict-injection** pattern below and codes 25 and 31.
  - **A laneless called process** has one department, named by its process id without the version, so a module task's node key, `<call id>::<process_id>/<task id>`, stays the same when a call moves to another version of the module.
  - **Call-site assignees.** An optional `target="Assignees"` input maps a task to a user id, a default for this call only (code 8). The key is a called task's id, or, for a task in a nested module, the ids of the calls leading to it, then its id, joined by `::` (`Review_Check::Check_Task`). The outermost call's entry wins over an inner call's own, so a workflow can name the user of any task it runs.
  - **Messages and errors.** A library module's `<bpmn:message>` and `<bpmn:error>` definitions come with it into the bundle, their ids prefixed with its plan name and its references renamed to match (the message and error definitions of the module's start and end events included), so its message names and error codes are the ones it declared and cannot collide with the workflow's or another module's. The message names themselves are shared across the instance (execution LLD §2.4).
  - **Boundaries.** Message, timer and error boundary events attach to a callActivity as they do to a subProcess, and compile to the call step's `MessagePaths`, `TimerPaths` and `ErrorPaths`. Each boundary moves to the department of the first task or subProcess on its path (in a laneless process, its own department), or terminates when the path reaches an end event first (`Terminates`, workflow-models LLD §2.3); a path starting with a call or a message task is refused (code 34).
  - **Mappings.** The call's other `zeebe:ioMapping` inputs and outputs compile to the call step's `IOMapping`, and its `zeebe:properties` to its `Extras`.

  In a single-root BPMN, every called process reachable from the root is validated once, with the root's rules and without the diagram check (module diagrams are not bundled). The call graph follows only calls made by processes that run, and a process marked ignore takes no part in it. An error found in the body of a library module is reported on every call in the workflow that reaches the module, through any chain of modules, and the message names the route of calls. An error in a process of the same file names that process's own element. An error about a whole process, such as `NO_END_EVENT`, names the process id. A module validated as the root reports its own errors on its own elements. A call or module is named in messages by its name, or by its id when it has none. A called process with no start event is reported only at its call site. A call cycle is `CALLED_ELEMENT_CYCLE`, and two processes sharing an `id` is `DUPLICATE_PROCESS_ID`.

  **`target="Depts"` dict-injection** — the `Depts` input lets one module with generic lane names (such as "Sender" / "Receiver") serve many call sites, each binding those lanes to its own departments. The `source` is a JSON object of strings, written plain or with a leading `=`, mapping a module lane name to a lane name of the calling process, both matched case-insensitively — e.g. `{"sender":"Consultant","receiver":"Tender"}`. It compiles to the call step's `Departments`, keyed by the module's lane names and valued by the caller's, and never reaches `IOMapping`. A UI is expected to render it as a form rather than ask for JSON.

> Events (boundary / intermediate)

- `<bpmn:boundaryEvent>` with `<bpmn:timerEventDefinition>` — 0–N. Attached to a `userTask`, `subProcess` or `callActivity`. `cancelActivity="true"` (interrupting) or `"false"` (non-interrupting escalation). Duration: ISO 8601 or Go duration string. Compiles to `StageDef.BoundaryTimer` (userTask), `SubWorkflowStep.TimerPaths` (subProcess) or `CallPlanStep.TimerPaths` (callActivity).
- `<bpmn:boundaryEvent>` with `<bpmn:errorEventDefinition>` — 0–N. Attached to a `subProcess` or `callActivity`; always interrupting. Catches named errors (or any error when `errorRef` is empty). Compiles to `SubWorkflowStep.ErrorPaths` (subProcess) or `CallPlanStep.ErrorPaths` (callActivity).
- `<bpmn:boundaryEvent>` with `<bpmn:messageEventDefinition>` — 0–N. Attached to a `userTask`, `subProcess`, or `callActivity`. Interrupting or non-interrupting per `cancelActivity`. Zero outgoing sequence flows is valid — a terminal interrupt notification. Compiles to `StageDef.BoundaryMessage` (userTask), `SubWorkflowStep.MessagePaths` (subProcess), or `CallPlanStep.MessagePaths` (callActivity). Message name resolution: the boundary event's own `messageEventDefinition messageRef` first, falling back to any collaboration `messageFlow` targeting the boundary event's node ID (see §Message Flow Name Resolution).

> Connectivity & Zeebe Extensions

- `<bpmn:sequenceFlow>` — 1–N. Both endpoints must resolve to known nodes; an empty or missing `sourceRef` or `targetRef` is `INVALID_SEQUENCE_FLOW_REF`, never dropped.
- `<bpmn:messageFlow>` — Cross-pool connectors within a `<bpmn:collaboration>`. `sourceRef`/`targetRef` must resolve to known participant elements; `messageRef`, if present, must reference a declared `<bpmn:message>`.

  **Message Flow Name Resolution**: `name`/`messageRef` on the flow element itself are optional and rarely set in practice — real diagrams almost always put the `messageRef` on the *connected node* instead. `ResolveMessageFlowName` (`bpmncore/compile.go`) resolves a flow's message name in this order: (1) the flow's own `name` attribute; (2) the flow's own `messageRef`, resolved against a root `<bpmn:message>`; (3) the target node's own `messageRef` (a `sendTask`/`receiveTask` attribute, or a boundary event's `messageEventDefinition messageRef`, via `nodeMessageRef`); (4) the same lookup on the source node. `ResolveMessageFlowTarget` provides the inverse (node ID → name), for a receive task or a message boundary whose own `messageRef` does not resolve. A flow with no name into a receive task or message boundary that runs, in the pool that runs or a module it calls, is `MISSING_MESSAGE_DEFINITION` as a **warning**; a flow into anything else needs none, since nothing waits for it.
- `<bpmn:extensionElements>` — 0–1 per `userTask`, `sendTask`, `receiveTask`, or `sequenceFlow`.
- `<zeebe:taskDefinition type="...">` — Required on `userTask` and `sendTask`. `type` identifies the stage handler (e.g. `prep`, `review`, `approve`) from the `StageTypeHandler` registry.
- `<zeebe:assignmentDefinition candidateGroups="..." candidateUsers="...">` — Required on `userTask`. `candidateGroups` → role level (one of the three, code 47; the default assignee is validated against Membership at publish); `candidateUsers` → optional single UUID v7 default assignee (code 8).
- `<zeebe:subscription messageCorrelationKey="...">` — Required on `receiveTask`. Key used at runtime to correlate incoming messages to the correct process instance.
- `<zeebe:properties>` / `<zeebe:property>` — Optional domain flags. Every property is forwarded verbatim into `StageDef.Extras`; the compiler does not special-case any property name (`requires_comment` is just one convention the Execution Service happens to interpret).
- `<bpmn:conditionExpression>` (child of `sequenceFlow`) — a single comparison of one result field with one literal: `[= ] field (=|==|!=) literal`, where the literal is a double-quoted string, a number, or `true` or `false`; the optional leading `=` is the designer's expression marker. The Execution Service evaluates exactly this form, so the validator refuses anything else with `INVALID_CONDITION_EXPRESSION`. Required on all outgoing flows of an exclusive or inclusive gateway split except one default flow. Max 4096 bytes of UTF-8 text. Stored verbatim; evaluated by Execution Service at runtime.

##### Tier 2: Unsupported (Planned — `UNSUPPORTED_ELEMENT`)

These elements are recognized but not yet compiled. They return a structured `UNSUPPORTED_ELEMENT` error (not `REJECTED_ELEMENT`) to distinguish "planned" from "never".

- `<bpmn:eventBasedGateway>` with `<bpmn:intermediateCatchEvent>` branches (timer, message or signal) — exclusive wait for the first of several events. Refused with `UNSUPPORTED_ELEMENT` for the same reason.
- `<bpmn:startEvent>` with `<bpmn:signalEventDefinition>` — broadcast signal start. Refused with `UNSUPPORTED_ELEMENT`.
- The shared element allowlist of `workflow-models` and the response of `/bpmn/allowed-elements` leave out `eventBasedGateway` and `intermediateCatchEvent`, which the compiler refuses.
- `<bpmn:intermediateCatchEvent>` with `<bpmn:signalEventDefinition>` — broadcast signal catch.
- `<bpmn:intermediateThrowEvent>` with `<bpmn:messageEventDefinition>` — outbound notification.
- `<bpmn:multiInstanceLoopCharacteristics>` on `userTask` — panel voting (all-must-complete with N independent instances).

##### Tier 3: Rejected (`REJECTED_ELEMENT`)

> Tasks / Activities

`bpmn:serviceTask` (except a `connector:`-prefixed `zeebe:taskDefinition type` — see Tier 1 above and §4.1.3.3), `bpmn:scriptTask`, `bpmn:businessRuleTask`, `bpmn:transaction`, `bpmn:adHocSubProcess`

> Gateways

`bpmn:complexGateway`

> Event Definitions

`bpmn:terminateEventDefinition`, `bpmn:compensateEventDefinition`, `bpmn:cancelEventDefinition`, `bpmn:escalationEventDefinition`, `bpmn:conditionalEventDefinition`, `bpmn:linkEventDefinition`, `bpmn:standardLoopCharacteristics`. A loop marker (`bpmn:standardLoopCharacteristics` or `bpmn:multiInstanceLoopCharacteristics`) inside a connector `serviceTask` is `REJECTED_ELEMENT` on the task, because a connector task runs once

> Collaboration

`bpmn:conversation`, `bpmn:choreography`

> Data / Object elements (see also §Visual Annotations below)

`bpmn:dataObject`, `bpmn:dataObjectReference`

> Boundary events with rejected definitions

`bpmn:boundaryEvent` with `cancelEventDefinition`, `compensateEventDefinition`, `conditionalEventDefinition`, `escalationEventDefinition`, or `signalEventDefinition`



##### Visual Annotations (Ignored — no execution semantics)

These elements are explicitly **ignored** by the workflow engine. They carry no execution semantics and are treated as diagram-only decorations. They are parsed and collected into `CompiledPlan.visual_elements` for informational output but do not affect compilation or validation.

- `bpmn:dataStore` — logical data store symbol.
- `bpmn:dataStoreReference` — visual reference to a data store; commonly used to annotate that a task writes to an external store.
- `bpmn:dataOutputAssociation`, `bpmn:dataInputAssociation`, with their `sourceRef`/`targetRef` children — connecting arrows between tasks and data store references. Silently dropped by the XML decoder; no action is taken.
- `bpmn:textAnnotation` with its `text`, and the `bpmn:association` linking it to a node — comments a modeler draws on the diagram. Dropped by the decoder.
- `bpmn:documentation`, and the `bpmn:property` placeholder a modeler writes on a task a data input association targets. Dropped by the decoder.

---

#### 4.1.3 User Task Extension Contract

Every `<bpmn:userTask>` **must** carry a `<bpmn:extensionElements>` block with the following Zeebe standard extension elements. The parser reads these to construct the `StageDef` struct.

**`<zeebe:taskDefinition type="...">` *(required)***

Stage type — identifies the job worker that handles the task. The default registered set is `prep`, `review`, `approve`, but IAM is the authoritative owner of role/department definitions and may introduce additional types. If `type` is not in the `StageTypeHandler` registry, the task compiles as a passthrough stage (see `UNKNOWN_STAGE_TYPE` warning) — it is **not rejected**. Compiles to `StageDef.Type`, `StageDef.Activity`, and (for unknown types) `StageDef.engine_note`. Example: `<zeebe:taskDefinition type="prep"/>`.

**`<zeebe:assignmentDefinition candidateGroups="..." candidateUsers="...">` *(required)***

- `candidateGroups` — one of the department role levels `preparator`, `reviewer`, `approver` (`CANDIDATE_GROUPS_INVALID` otherwise); passed as `required_level` to Membership at publish; max 256 chars. Compiles to `StageDef.Role`.
- `candidateUsers` — single UUID v7 (current limit; enforced via a named validation function for easy relaxation later). Compiles to `StageDef.DefaultAssignees`.

**`<zeebe:properties>` / `<zeebe:property name="..." value="...">` *(optional, any number)***

Every `<zeebe:property>` is forwarded verbatim into `StageDef.Extras` (`map[string]string`) — the compiler does not special-case any property name; the Execution Service and job workers own interpretation. For example, `<zeebe:property name="requires_comment" value="true"/>` appears as `extras["requires_comment"] = "true"` (the Execution Service reads this to require a non-empty comment before task completion), and `<zeebe:property name="sla_category" value="high"/>` appears as `extras["sla_category"] = "high"`.

**Department** — derived from lane membership via `<bpmn:flowNodeRef>`. The lane carries a `dept_id` Zeebe property holding the IAM department UUID (publish refuses a lane without one, `MISSING_DEPT_ID`, or with a value that is not a UUID, `INVALID_DEPT_ID`). Lane `name` → `DepartmentDef.ID` + `DepartmentDef.Label`. Format is owned by the Profile Service and trusted as-is.

**Condition expressions** — use standard `<bpmn:conditionExpression>` as a direct child of `<bpmn:sequenceFlow>` (not a Zeebe property). one comparison of a result field with a literal (`= decision = "bid"`, `decision != "no-bid"`, `amount == 5`, `approved == true`); max 4096 bytes. For routing decisions only — not for approval state (use error events for rejection/rework; see §4.1.3.1).

**Example XML block** — user task with all required extensions and a non-interrupting SLA timer:

```xml
<bpmn:userTask id="Task_tender_prep_bnb" name="Prepare Bid-No-Bid">
  <bpmn:extensionElements>
    <zeebe:taskDefinition type="prep"/>
    <zeebe:assignmentDefinition
      candidateGroups="preparator"
      candidateUsers="018e1f2a-0000-7000-8000-000000000001"/>
    <zeebe:properties>
      <zeebe:property name="requires_comment" value="false"/>
    </zeebe:properties>
  </bpmn:extensionElements>
</bpmn:userTask>
<!-- Non-interrupting timer: escalation path fires concurrently if not completed in 48h -->
<bpmn:boundaryEvent id="Timer_bnb_prep" attachedToRef="Task_tender_prep_bnb" cancelActivity="false">
  <bpmn:timerEventDefinition>
    <bpmn:timeDuration>PT48H</bpmn:timeDuration>
  </bpmn:timerEventDefinition>
</bpmn:boundaryEvent>
```

#### 4.1.3.1 Routing vs Rejection Semantics

**XOR + `<bpmn:conditionExpression>`** = process routing. Use when a human or system makes an explicit choice that determines the execution path. Examples: bid decision (proceed/decline), tender value routing (standard vs legal review).

**Error events** = rejection / rework. Use when a stage rejects and the work must loop back. The approve-stage worker throws an error code; an error boundary event on the enclosing subprocess catches it and routes the rework path.

```xml
<!-- Inside a subProcess "Strategy Approval" -->
<bpmn:endEvent id="End_strategy_rejected" name="Strategy Rejected">
  <bpmn:errorEventDefinition errorRef="Err_strategy_rejected"/>
</bpmn:endEvent>
<!-- Error boundary on the subProcess itself -->
<bpmn:boundaryEvent id="Catch_strategy_rejected" attachedToRef="SubProcess_strategy">
  <bpmn:errorEventDefinition errorRef="Err_strategy_rejected"/>
</bpmn:boundaryEvent>
```

#### 4.1.3.2 Task SLA / Deadline Modeling

Attach a `<bpmn:boundaryEvent>` with a `<bpmn:timerEventDefinition>` to the user task (see §4.1.2 Tier 1). Duration is expressed in ISO 8601 (`PT24H`, `P3D`) or Go duration syntax (`72h`, `3h30m`). The compiler stores the duration in `StageDef.BoundaryTimer`. The Execution Service creates a Temporal timer that fires at the deadline.

- `cancelActivity="false"` (non-interrupting): task continues; escalation path runs concurrently.
- `cancelActivity="true"` (interrupting): task is cancelled; only the escalation path continues.

**Order follows the flows**: tasks run in the order the sequence flows reach them, **not** in XML document order and not grouped by lane. A lane says who does a task, never when. A department is one stretch of a lane on one path (a *segment*, §4.2): consecutive tasks in one lane form its stage sequence, and a flow that returns to a lane later starts another segment of that lane.

#### 4.1.3.3 Service Task / Connector Extension Contract

Full design in `workflow_connectors.md`; this is the parser-facing contract only.

**`<zeebe:taskDefinition type="connector:<name>">` *(required)***

`<name>` names a connector from the v1 catalogue (`workflow_connectors.md` §6.4 — the registry lists storage, send-email and rest-call) — a plain string, not a fixed enum, checked against `workflow-connectors`' lightweight `pkg/registry` package, imported at compile time (deliberately not `pkg/connectors`, the heavier package holding the actual `Execute()` implementations and their AWS/OpenAI/DB-driver SDK dependencies — this service only ever needs the name+schema lookup `pkg/registry` provides; see §10.14). An unrecognized `<name>` (`chat-notify` included, which has no provider and no per-tenant credential and is no longer in the registry) warns (`UNKNOWN_CONNECTOR_TYPE`) rather than failing the publish, the same treatment an unrecognized `userTask` type already gets (§4.1.3) — the named connector might still be registered before the workflow is ever instantiated, so hard-failing the publish over it would only block authors prematurely. Whether it's actually registered is a runtime question now, and runtime treats it as a real, visible workflow failure if it isn't (`workflow_connectors.md` §2/§6.5) — not a silently-tolerated gap. A `type` with no `connector:` prefix at all is not a warning — it's `REJECTED_ELEMENT`, per §4.1.4. Compiles to `StageDef.Type`/`StageDef.ConnectorType` as described in §4.1.2 above.

A task type of `connector:` with no name is not a connector task: on a user task or plain task it is an unknown stage type, reported as an `UNKNOWN_STAGE_TYPE` warning, and on a service task it is refused as `REJECTED_ELEMENT`.

**`<zeebe:ioMapping>` *(required)*** — the connector's declared inputs, in the exact same `<zeebe:input source="..." target="..."/>` shape `callActivity` already uses (§4.1.2). No new XML element or parsing code; only a new element handler feeding the already-parsed `ZeebeIOMapping` into `StageDef.IOMapping` (`workflow_models_lib.md` §2.3) instead of `callActivity`'s department-remap shape. For the `rest-call`/`sql-query` connector types, one input entry is a pre-registered alias name (e.g. `target="endpointAlias"`/`target="queryAlias"`) rather than a raw URL or SQL string — the compiler does not validate the alias itself (that resolution happens at runtime against `cmd/connector-worker`'s own internal-service registry, `workflow_connectors.md` §6.2); a dangling alias fails the workflow the same way an unrecognized connector type does. An input's `source` is `=name`, which reads the instance variable `name` when the task is created, or any other text, which is a literal (workflow-models LLD §2.5); an output's `source` names a key of the connector's result, and its `target` is the instance variable the key becomes. **A secret field is never authored:** the worker reads each of the connector's secret fields from the tenant's stored credential, `connectors/<tenant>/<type>/<field>`, so an input whose `target` is a secret field is refused (`CONNECTOR_SECRET_AUTHORED`, §3.1.4).

**No `<zeebe:assignmentDefinition>`** — a connector task has no human assignee at compile time, and none is ever assigned at runtime either: it completes or fails entirely on its own (`workflow_connectors.md` §5.3/§10 Decision #9), never something authored in the diagram.

**Department** — same as `userTask`: derived from lane membership via `<bpmn:flowNodeRef>`, with the lane's `dept_id` property.

---

#### 4.1.4 Rejected and Unsupported Elements

Two distinct error codes distinguish "never" from "planned":

- **`REJECTED_ELEMENT`** — the element will never be supported in this service.
- **`UNSUPPORTED_ELEMENT`** — the element is on the roadmap but not yet implemented. When implemented, it is removed from the unsupported set and handled by its registered `ElementHandler`; no other parser change is needed.

See §4.1.2 Tier 2 / Tier 3 for the full classification. The code-level lists in `parser.go`:

```go
// rejectedElements — REJECTED_ELEMENT (never)
var rejectedElements = map[string]bool{
    // serviceTask is deliberately NOT in this flat denylist — unlike every other
    // entry here, it needs a conditional check, not a blanket rejection (see below).
    "scriptTask": true, "businessRuleTask": true,
    "transaction": true, "adHocSubProcess": true,
    "complexGateway": true,
    "terminateEventDefinition": true, "compensateEventDefinition": true,
    "cancelEventDefinition": true, "escalationEventDefinition": true,
    "conditionalEventDefinition": true, "linkEventDefinition": true,
    "standardLoopCharacteristics": true,
    "conversation": true, "choreography": true,
    "dataObject": true, "dataObjectReference": true,
    // dataStore and dataStoreReference are NOT rejected — they are visual annotations
    // collected into CompiledPlan.visual_elements (see §Visual Annotations).
}

// unsupportedElements — UNSUPPORTED_ELEMENT (planned; remove when handler is registered)
var unsupportedElements = map[string]bool{
    "eventBasedGateway":      true,
    "intermediateCatchEvent": true,
}
```

Note: `messageEventDefinition` and `signalEventDefinition` on `intermediateCatchEvent` are NOT in `rejectedElements` (that would block Tier 2 implementation). They are handled at the `TimerCatchHandler` level: if the catch event's definition is not `timerEventDefinition`, the handler emits `UNSUPPORTED_ELEMENT`.

**`serviceTask` is handled the same way, at the element level, not the flat denylist scan.** Every other Tier 3 entry above is rejected outright regardless of its content; `serviceTask` is the one exception with a real, registered Tier 1 handler (§4.1.2) that inspects its `zeebe:taskDefinition type` first: a `connector:`-prefixed value compiles (`workflow_connectors.md`); anything else — including no `type` at all — still emits `REJECTED_ELEMENT`, with a message naming the actual reason (`"serviceTask is only supported with a connector: type"`) rather than the generic Tier-3 message the flat-denylist scan produces for every other entry.

---

#### 4.1.5 XML Security & Upload Hardening

Before any XML parsing begins, the service enforces the following hard limits to prevent XML-based attacks:

| Rule | Limit | Error |
| --- | --- | --- |
| Max upload size | 10 MiB (10,485,760 bytes) | `413 Request Entity Too Large` |
| XXE protection | `xml.Decoder` with `Strict: true`; external entity resolution disabled | `400 Bad Request` |
| XML Bomb (entity expansion) | Custom `TokenReader` wrapper; token count limit of 1,000,000 | `400 Bad Request` |
| Max task nodes (`userTask`, `task`, connector `serviceTask`) | 1000 per process, and 1000 stages and calls once its calls are expanded | `422 Unprocessable Entity` |
| Max `<bpmn:lane>` count | 100 lanes per process | `422 Unprocessable Entity` |

---

#### 4.1.6 Go Struct Mapping (Parser Internal Types)

The parser unmarshals BPMN XML into the following internal Go types before the Compiler converts them to the DSL:

```go

type bpmnDefinitions struct {
    XMLName      xml.Name           `xml:"definitions"`
    Processes    []bpmnProcess      `xml:"process"`
    Collaboration *bpmnCollaboration `xml:"collaboration"` // nil for single-process BPMN
    Messages     []bpmnMessage      `xml:"message"` // root-level <bpmn:message> declarations
    Errors       []bpmnError        `xml:"error"` // root-level error definitions (boundary events)
}
type bpmnMessage struct {
    ID   string `xml:"id,attr"`
    Name string `xml:"name,attr"`
}
type bpmnCollaboration struct {
    ID           string            `xml:"id,attr"`
    Participants []bpmnParticipant `xml:"participant"`
    MessageFlows []bpmnMessageFlow `xml:"messageFlow"`
}
type bpmnParticipant struct {
    ID         string `xml:"id,attr"`
    Name       string `xml:"name,attr"`
    ProcessRef string `xml:"processRef,attr"`
}
type bpmnMessageFlow struct {
    ID         string `xml:"id,attr"`
    Name       string `xml:"name,attr"`
    SourceRef  string `xml:"sourceRef,attr"`
    TargetRef  string `xml:"targetRef,attr"`
    MessageRef string `xml:"messageRef,attr"`
}
type bpmnProcess struct {
    ID      string      `xml:"id,attr"`
    Name    string      `xml:"name,attr"`
    LaneSet bpmnLaneSet `xml:"laneSet"`

    UserTasks              []bpmnUserTask              `xml:"userTask"`
    SubProcesses           []bpmnSubProcess            `xml:"subProcess"`
    StartEvents            []bpmnStartOrEndEvent       `xml:"startEvent"`
    EndEvents              []bpmnStartOrEndEvent       `xml:"endEvent"`
    IntermediateCatchEvents []bpmnIntermediateCatchEvent `xml:"intermediateCatchEvent"`
    BoundaryEvents         []bpmnBoundaryEvent         `xml:"boundaryEvent"`
    ParallelGateways       []bpmnGateway               `xml:"parallelGateway"`
    ExclusiveGateways      []bpmnGateway               `xml:"exclusiveGateway"`
    EventBasedGateways     []bpmnGateway               `xml:"eventBasedGateway"`
    CallActivities         []bpmnCallActivity          `xml:"callActivity"`
    SequenceFlows          []bpmnSequenceFlow          `xml:"sequenceFlow"`
}
type bpmnCallActivity struct {
    ID                string                `xml:"id,attr"`
    Name              string                `xml:"name,attr"`
    ExtensionElements bpmnExtensionElements `xml:"extensionElements"`
}
type bpmnLaneSet struct {
    Lanes []bpmnLane `xml:"lane"`
}
type bpmnLane struct {
    ID           string   `xml:"id,attr"`
    Name         string   `xml:"name,attr"`
    FlowNodeRefs []string `xml:"flowNodeRef"`
}
type bpmnUserTask struct {
    ID                string                `xml:"id,attr"`
    Name              string                `xml:"name,attr"`
    ExtensionElements bpmnExtensionElements `xml:"extensionElements"`
}
type bpmnSubProcess struct {
    ID                string                `xml:"id,attr"`
    Name              string                `xml:"name,attr"`
    ExtensionElements bpmnExtensionElements `xml:"extensionElements"`
    // Embedded process graph
    LaneSet            bpmnLaneSet                  `xml:"laneSet"`
    UserTasks          []bpmnUserTask               `xml:"userTask"`
    StartEvents        []bpmnStartOrEndEvent        `xml:"startEvent"`
    EndEvents          []bpmnStartOrEndEvent        `xml:"endEvent"`
    BoundaryEvents     []bpmnBoundaryEvent          `xml:"boundaryEvent"`
    ParallelGateways   []bpmnGateway                `xml:"parallelGateway"`
    ExclusiveGateways  []bpmnGateway                `xml:"exclusiveGateway"`
    SequenceFlows      []bpmnSequenceFlow           `xml:"sequenceFlow"`
}
type bpmnBoundaryEvent struct {
    ID             string               `xml:"id,attr"`
    Name           string               `xml:"name,attr"`
    AttachedToRef  string               `xml:"attachedToRef,attr"`
    CancelActivity bool                 `xml:"cancelActivity,attr"` // default true if absent
    Timer          *bpmnTimerDef        `xml:"timerEventDefinition"`
    Error          *bpmnErrorRef        `xml:"errorEventDefinition"`
    Message        *bpmnMessageEventDef `xml:"messageEventDefinition"`
}
type bpmnMessageEventDef struct {
    MessageRef string `xml:"messageRef,attr"`
}
type bpmnIntermediateCatchEvent struct {
    ID    string        `xml:"id,attr"`
    Name  string        `xml:"name,attr"`
    Timer *bpmnTimerDef `xml:"timerEventDefinition"`
}
type bpmnTimerDef struct {
    Duration string `xml:"timeDuration"`
}
type bpmnErrorRef struct {
    ErrorRef string `xml:"errorRef,attr"` // empty = catch any error
}
type bpmnError struct {
    ID        string `xml:"id,attr"`
    Name      string `xml:"name,attr"`
    ErrorCode string `xml:"errorCode,attr"`
}
type bpmnStartOrEndEvent struct {
    ID   string        `xml:"id,attr"`
    Name string        `xml:"name,attr"`
    Error *bpmnErrorRef `xml:"errorEventDefinition"` // end events only (inside subprocess)
}
type bpmnExtensionElements struct {
    TaskDefinition       *bpmnTaskDefinition       `xml:"taskDefinition"`
    AssignmentDefinition *bpmnAssignmentDefinition `xml:"assignmentDefinition"`
    CalledElement        *bpmnCalledElement        `xml:"calledElement"` // callActivity only
    ZeebeProperties      []zeebeProperty           `xml:"properties>property"`
}
type bpmnTaskDefinition struct {
    Type string `xml:"type,attr"`
}
type bpmnAssignmentDefinition struct {
    CandidateGroups string `xml:"candidateGroups,attr"`
    CandidateUsers  string `xml:"candidateUsers,attr"`
}
type bpmnCalledElement struct {
    ProcessID string `xml:"processId,attr"`
}
type zeebeProperty struct {
    Name  string `xml:"name,attr"`
    Value string `xml:"value,attr"`
}
type bpmnGateway struct {
    ID   string `xml:"id,attr"`
    Name string `xml:"name,attr"`
}
type bpmnSequenceFlow struct {
    ID                   string                `xml:"id,attr"`
    SourceRef            string                `xml:"sourceRef,attr"`
    TargetRef            string                `xml:"targetRef,attr"`
    ExtensionElements    bpmnExtensionElements `xml:"extensionElements"`
}
```

---

#### 4.1.7 Temporal Naming Contract

This subsection defines the canonical names that the compiled DSL writes into `activity` fields and that the Temporal Workers **must** register under. These names form the contract between the Definition Service (which writes the DSL) and the Workers LLD (which implements the handlers). Any mismatch causes a Temporal `ActivityNotRegistered` panic at runtime.

##### Workflow Type Name

| Workflow | Temporal Type Name |
| --- | --- |
| Main DSL orchestrator | `DSLWorkflow` |

##### Task Queue Names

| Scope | Queue Name Format | Example |
| --- | --- | --- |
| Default (shared, non-isolated) | `wf-queue-default` | `wf-queue-default` |
| Tenant-isolated (enterprise tier) | `wf-queue-<tenant_uuid>` | `wf-queue-7ca648b2-b432-4744-884c-35fd556a310c` |

The `task_queue` field in the compiled DSL carries the resolved queue name. The Definition Service writes the shared default queue (`wf-queue-default`) and no tenant identity, so a plan stays valid when a tenant's plan changes. The Execution Service chooses the queue at instance start: the tenant's own queue (`wf-queue-<tenant_uuid>`) when the tenant holds the `dedicated_workflow_queue` grant, or, with no Entitlements address or an unreadable grant, when the registry holds a routable queue for it, and the plan's queue otherwise (`execution_service.md` §3.2).

##### Activity Names (DSL `activity` Field)

The `activity` field in each `StageDef` is written by the Compiler based on the `zeebe:taskDefinition type` attribute. The `StageTypeHandler` registry maps each `type` value to a Temporal activity name. Workers must register exactly these names:

| `zeebe:taskDefinition type` | DSL `activity` value | Worker Handler |
| --- | --- | --- |
| `prep` | `PrepActivity` | Starts a Prep task; creates `workflow_task` row via Temporal Local Activity |
| `review` | `ReviewActivity` | Starts a Review task; awaits signal before progressing |
| `approve` | `ApproveActivity` | Starts an Approve task; requires MFA assertion in signal payload |

##### Signal Channel Names (Temporal Signal Types)

Temporal Workers listen on these signal channel names. Defined here so the Definition Service's DSL is the authoritative source; the Execution Service and Workers must use these exact strings when calling `SignalWorkflow`.

| Channel Name | Direction | Payload Type | Purpose |
| --- | --- | --- | --- |
| `stage-transition` | Execution Svc → Worker | `StageTransitionSignal{dept_id, to_stage, user_id, mfa_token?}` | Advance a stage to the next step |
| `stage-defer` | Execution Svc → Worker | `StageDeferSignal{dept_id, from_stage, reason, user_id}` | Defer back to previous stage or preparator |
| `admin-route` | Execution Svc → Worker | `AdminRouteSignal{action: "goto"\|"terminate", dept_id?, stage_type?}` | Admin override of routing |
| `assignee-override` | Execution Svc → Worker | `AssigneeOverrideSignal{dept_id, stage_type, old_user_id, new_user_id}` | Runtime reassignment. `old_user_id` identifies which specific slot is being replaced; required for multi-assignee nodes. |

A **structural revert branch** authored in the BPMN (a back-edge from an exclusive gateway — see §4.4) compiles to a revert target on the `exclusive` DSL step keyed by `(dept_id, stage_type)`. At runtime the Execution Service realises it with `stage-defer` (revert to an earlier stage/department) or `stage-transition` (advance on the forward branch). Because a guarded exit only makes termination *possible*, the Execution Service bounds the loop itself: it re-enters the gateway after each revert resolves and fails the instance after 50 cycles rather than taking the forward branch the condition did not select (`execution_service.md` §2.6). Nothing in the compiled plan carries or configures that bound.

##### Query Handler Names

| Query Name | Returns | Purpose |
| --- | --- | --- |
| `get-workflow-status` | `WorkflowStatusResult` (full state) | Dashboard polling / SSE pre-flight |

---

### 4.2 Graph Compilation Engine & DSL Generation

The Graph Compiler translates the raw, flat BPMN elements into a structured, hierarchical `ExecutionPlan` JSON DSL that can be cleanly orchestrated. A compile failure returns no plan. A plan with more than 1000 stages is refused with `TASK_LIMIT_EXCEEDED`, wherever the extra stage sits (the last node of the process and a boundary path included); a plan of exactly 1000 compiles. A boundary target that no compiled segment holds, which happens when the sub-process it enters has all its tasks in ignored lanes, names the lane that holds the sub-process, so no target is ever empty unless it terminates. A process that calls itself and a call that names an unknown module are compile errors, never a crash.

```mermaid
    graph TD
    Start --> Parse
    Parse --> Context
    Context --> DepMap
    Context --> Traversal
    Traversal --> Assembler
```

#### Graph Context Generation & Adjacency Mapping

1. **Adjacency Mapping**: The compiler parses sequence flows to generate explicit forward and backward lookup tables:
   - `outgoing`: `Map<SourceRef, []TargetRef>`
   - `incoming`: `Map<TargetRef, []SourceRef>`
2. **Gateway Type Categorization**:
   - Gateways with multiple outgoing flows (`len(outgoing) > 1`) are flagged as **Split Gateways** (`splitGWs`).
   - Gateways with multiple incoming flows (`len(incoming) > 1`) are flagged as **Join Gateways** (`joinGWs`).
3. **Back-edge Classification**: A DFS from the Start Event, then from each boundary event, labels each
   sequence flow as a forward edge or a **back-edge** (target is an ancestor on the DFS stack — a
   revert/loop flow; see §4.4), so a loop reached only through a boundary is classified too. The set
   of back-edges is computed once and shared by validation and compilation. The **forward graph**
   (all edges minus back-edges) is a DAG; split→join matching and traversal run over it, so they always
   terminate.

#### Graph Traversal & Parsing Engine

Starting at the primary `StartEvent`'s ID, the compiler traverses the graph node-by-node over the forward graph:

1. **Task Nodes and lane segments**: a task's stage is appended to the department of its lane *segment*, a stretch of one lane on one path. The traversal keeps the segment it is filling open while consecutive tasks stay in that lane. It starts the lane's next segment when a task's lane differs from the open one, and every step other than `Sequential` (a gateway, a subprocess, a call) closes the open segment. A lane's first segment is keyed by the lane's `name`, and its n-th by `<name>~<n>`. Every segment carries the lane's `name` as `Label` and its `dept_id` as `IAMDepartmentID`. Each segment opened is appended to a running sequential buffer (`seqBuf`), so the Execution Service, which runs a department's stages in order (`execution_service.md` §2.5), runs the tasks in the order the flows give. A subprocess body shares its parent's segments, and a body task outside every lane takes the subprocess's lane. A called process numbers its own segments in its own plan, and a laneless one names its segments by its process id.
2. **Split Gateways (Parallel/Exclusive)**:
   - Flushes any pending `seqBuf` to a `Sequential` execution step.
   - Finds the join: the split's immediate post-dominator in the forward graph, the nearest node every forward path from the split passes through. A merge inside one branch, or a loop head reached again by a back-edge, is never taken for the join.
   - Compiles each forward branch with its own state, from the branch's first node up to the join, into that branch's `Steps`: tasks in their own segments, nested gateways, subprocesses and calls alike. A parallel branch's `DeptID` is the first department its steps run, found through a leading gateway or subprocess, or empty when its first step is a call. Each branch stops at the join, so a region is compiled once whatever the order of the flows. A node that two exclusive branches pass through before the join is compiled into each, since only one branch runs; a revert to it names the copy on the revert's own path, and a boundary to it names the first copy, which starts a segment of its own.
   - Emits a `Parallel` step, or an `Exclusive` step whose forward branches carry their `Steps`, `ConditionExpression` and, for display, `Target`/`TargetNodeID`/`TargetName` of the branch's first department and node. A branch that goes straight to the join has no `Steps` and no `Target`.
   - Continues traversal from the join.
3. **Revert / Loop Branches (Exclusive Gateways)**: When an exclusive gateway has an outgoing
   **back-edge** (a revert/loop flow), that branch is not traversed forward; instead it is emitted on
   the `exclusive` step as a revert branch naming the segment and node of the first task on the
   back-edge's path, **(dept_id, node_id)**, never a `user_id`, plus its `condition_expression`. Forward
   branches of the same gateway compile as normal. The Execution Service maps the revert branch onto its
   `stage-defer` / `stage-transition` signals (§4.1.7) and enforces a loop-iteration bound at runtime.

#### Parser-to-DSL Mapping Example

Below is an abstract example of how a parsed process with sequential and parallel nodes maps directly into the JSON DSL structure.

**Input Flow Representation**:

```plantuml
@startuml
' œBPMN-style swimlane workflow

|Design / Engineering|
start
:StageStartedActivity;
note right
Role: preparator
Default Assignee: user-uuid-alice
Type: prep
end note

fork

|Contract Management|
:StageStartedActivity;
note right
Role: reviewer
Type: prep
end note

fork again

|Planning|
:StageStartedActivity;
note right
Role: preparator
Type: prep
end note

end fork

|Procurement|
:StageStartedActivity;
note right
Role: approver
Type: review
Requires Comment: true
end note

stop

@enduml
```

**Compiled DSL Output**:

> [!IMPORTANT]
> **`default_assignees` is a publish-time snapshot.** These fields are the authoritative source of the default assignees for this specific version. They are baked into the immutable compiled DSL at publish time and are never mutated after publication. The `workflow_node_assignee` table is a denormalized copy of this data (one row per user per node), populated in the same transaction, used exclusively as a reverse index for invalidation queries. If any referenced user later becomes ineligible, the version's `is_valid` flag is set to `false` — the DSL itself remains unchanged to preserve audit integrity. Changing default assignees requires publishing a new version.

```json
{
  "name": "Project Initiation Workflow",
  "task_queue": "wf-queue-default",
  "departments": [
    {
      "id": "design",
      "label": "Design / Engineering",
      "stages": [
        {
          "type": "prep",
          "activity": "PrepActivity",
          "role": "preparator",
          "default_assignees": ["user-uuid-alice"],
          "boundary_timer": { "duration": "24h", "interrupting": false }
        }
      ]
    },
    {
      "id": "contracts",
      "label": "Contract Management",
      "stages": [
        {
          "type": "prep",
          "activity": "PrepActivity",
          "role": "reviewer",
          "default_assignees": ["user-uuid-bob"],
          "boundary_timer": { "duration": "48h", "interrupting": false }
        }
      ]
    },
    {
      "id": "planning",
      "label": "Planning",
      "stages": [
        {
          "type": "prep",
          "activity": "PrepActivity",
          "role": "preparator",
          "default_assignees": ["user-uuid-charlie"]
        }
      ]
    },
    {
      "id": "procurement",
      "label": "Procurement",
      "stages": [
        {
          "type": "review",
          "activity": "ReviewActivity",
          "role": "approver",
          "default_assignees": ["user-uuid-david", "user-uuid-eve"],
          "extras": { "requires_comment": "true" }
        }
      ]
    }
  ],
  "execution": {
    "steps": [
      {
        "sequential": ["design"]
      },
      {
        "parallel": ["contracts", "planning"]
      },
      {
        "sequential": ["procurement"]
      },
      {
        "exclusive": [
          { "target": "construction", "condition_expression": "$.approved == true" },
          { "target": "", "revert_to_dept": "procurement", "revert_to_stage": "review", "condition_expression": "$.approved == false" }
        ]
      }
    ]
  }
}
```

> **Exclusive Gateway condition expressions**: When the compiler encounters a `<bpmn:exclusiveGateway>` split, it reads the `<bpmn:conditionExpression>` child element from each outgoing `<bpmn:sequenceFlow>` and populates a `condition_expression` field on the outgoing `exclusive` `ExecutionStep` entry. When an outgoing flow is a **back-edge** (revert/loop), the entry additionally carries a revert target keyed by `(dept, stage_type)` (an additive field, e.g. `revert_to_dept` / `revert_to_stage`) instead of advancing to a forward department. Runtime evaluation of the expression — and realisation of the revert via `stage-defer` / `stage-transition` — is the responsibility of the Temporal Worker (Workers LLD §Exclusive Routing). The worker evaluates the conditions in order and takes the first branch whose condition holds, or else the first branch without a condition. When the target of a branch or of a revert is a connector task, `target_stage` and `revert_to_stage` name its stage type `connector`, the type the stage itself carries, never `connector:<name>`; the Execution Service routes by node id, so the connector name is not needed there.

#### Per-Element Plugin Architecture

The `Compiler` struct holds two registries: one for BPMN flow-node handlers (`ElementHandler`) and one for stage type handlers (`StageTypeHandler`). Adding a new element means implementing the appropriate sub-interface and registering it — nothing else changes.

```go
// ElementHandler is the base interface for all BPMN flow-node handlers.
type ElementHandler interface {
    NodeType() nodeType
    Validate(nodeID string, proc *bpmnProcess, g *graph) []domain.BPMNValidationError
    Compile(nodeID string, cs *compileState) error
}

// EventHandler extends ElementHandler for BPMN event nodes.
type EventHandler interface {
    ElementHandler
    EventKind() string // "start" | "end" | "boundary" | "intermediateCatch"
}

// ActivityHandler extends ElementHandler for BPMN activity nodes.
type ActivityHandler interface {
    ElementHandler
    ActivityKind() string // "userTask" | "subProcess"
}

// GatewayHandler extends ElementHandler for BPMN gateway nodes.
type GatewayHandler interface {
    ElementHandler
    GatewayKind() string // "exclusive" | "parallel" | "eventBased" | "inclusive"
}

// StageTypeHandler encapsulates a single stage-type concept (prep/review/approve).
// Custom stage types are registered via WithStageType.
type StageTypeHandler interface {
    ID() string           // Zeebe value: "prep", "review", "approve"
    ActivityName() string // Temporal worker activity name
    ValidateProps(taskID string, props map[string]string) []domain.BPMNValidationError
}

type Compiler struct {
    stageTypes map[string]StageTypeHandler
    elements   map[nodeType]ElementHandler
}

func NewCompiler(opts ...CompilerOption) *Compiler
func WithStageType(h StageTypeHandler) CompilerOption
func WithElementHandler(h ElementHandler) CompilerOption
```

**Built-in handler implementations:**

| Category | Node types with a handler |
| --- | --- |
| Events | start event, end event, error boundary event, timer boundary event, message boundary event |
| Activities | user task, send task, receive task, sub-process, call activity |
| Gateways | exclusive gateway, parallel gateway, inclusive gateway |
| Stage types | `PrepStage`, `ReviewStage`, `ApproveStage` (built-in) |

The compiler registers one handler for each of these node types. Event-based gateways and intermediate catch events have no handler, because they are refused as `UNSUPPORTED_ELEMENT` before compilation. A node type without a handler is passed through: the compiler follows all of its forward flows.

#### DSL Types

These types are not defined in `internal/core/domain/`. `CompiledPlan`, `CompiledCollaboration`, `DepartmentDef`, `StageDef`, `BoundaryTimer`, `ExecutionPlan`/`ExecutionStep` and its branch/step variants (`ParallelBranch`, `ExclusiveBranch`, `SubWorkflowStep`, `ErrorPath`, `TimerPath`, `MessagePath`, `IOMapping`/`IOVar`, `VisualElementDef`) are all imported directly from the shared `workflow-models` Go module's (`github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-models`, pre-release `v0.1.0-beta.1`) `pkg/dsl` package — every compiler/service call site references `dsl.CompiledPlan` etc., not `domain.CompiledPlan`. `StageDef.Type`/`ExclusiveBranch.TargetStage` discriminator values live in the module's `pkg/enums`.

The authoritative field-by-field reference for every type above is `workflow_models_lib.md` §2. Two facts worth keeping here since they're compiler-behavior notes, not type-shape ones:

- `schema_version` is an integer field of the stored `CompiledCollaboration` JSON, not of `CompiledPlan` and not a `workflow_version` column. The compiled-plan read (§3.4.1) returns the blob as it is, so the Execution Service reads the schema version from the plan itself.
- `EventBasedStep`/`EventBranch` are Tier-2 design reservations for event-based gateway compilation, not implemented on `pkg/dsl.ExecutionStep` (confirmed absent from the module as of `v0.1.0-beta.1`) or in this repo. Event-based gateways are parsed/graph-validated today but have no compile handler (`UNSUPPORTED_ELEMENT`) — forward design intent only.

**New DSL example — subprocess with timer + error boundary, followed by event-based gateway:**

```json
{
  "steps": [
    {
      "sub_workflow": {
        "name": "ITB Preparation",
        "plan": {
          "steps": [
            { "sequential": ["engineering"] },
            { "parallel": ["contracts", "procurement"] }
          ]
        },
        "error_paths": [
          { "error_code": "BUDGET_EXCEEDED", "short_circuit": true, "target_dept": "finance" }
        ],
        "timer_paths": [
          { "duration": "72h", "interrupting": false, "target_dept": "project management" }
        ]
      }
    },
    {
      "event_based": {
        "branches": [
          { "type": "timer", "duration": "5d", "target_dept": "project management" },
          { "type": "signal", "signal": "review-complete", "target_dept": "procurement" }
        ]
      }
    }
  ]
}
```

#### All-Branches-Terminate Exclusive Gateway

When an exclusive gateway's forward paths share no node (each ends at its own end event), it has no join. Each forward branch is compiled with its own state into its `Steps`, through to its end event, and carries `Terminates: true`: the Execution Service runs the chosen branch's `Steps` and then ends the path. A branch whose first node is an end event has no `Steps`. Revert back-edges on the same gateway are appended as revert branches.

#### Single-Forward Exclusive Gateway With Revert Back-Edges

A gateway with exactly one forward exit and one or more revert back-edges compiles to an `exclusive` step whose forward branch carries its condition and, when the forward flow leads directly to an end event, `Terminates: true`. It carries no `Target`, `TargetStage`, `TargetNodeID` or `TargetName`. The forward path's own steps follow, appended by continuing traversal from the forward node. The Execution Service ends the path when a branch with `Terminates` is chosen. The branch exists to let the Execution Service tell "go forward" apart from "send back"; the forward path *is* the following steps, so naming a target on the branch as well makes that department run twice, once from the branch and once from the continuation. The split shapes above carry their branches' work as `Steps` instead, because their branches diverge and their continuation begins at the join. `execution_service.md` §2.6 step 4 carries the runtime half of this contract.

This pattern is needed for bid/no-bid style decisions where one branch exits early and the other continues through a complex subprocess and parallel section.

#### Boundary Continuation Paths

A boundary's path, timer, message or error, can lead to tasks the main path never reaches (`Task_escalate_...`). After the main traversal, in a process and in each subprocess body or called process, each such path not yet compiled is compiled with its own state: its tasks go into their own segments, it stops where it meets a node already compiled, and its steps never join the main steps. A boundary names, as its `TargetDept`, the segment of the first task or subprocess on its path, or terminates when an end event comes first (boundary event rules below). Each node a boundary leads to starts a segment of its own, so the boundary runs from that task and never re-runs the tasks before it. The boundary also carries the whole path as `Steps`, in the order the flows give, with the boundary event's ID as `BoundaryID`: when it fires, the Execution Service runs those steps, and an interrupting boundary then ends its path, so nothing the host would have gone on to runs. A path that meets a node the main flow already compiled, so that it continues into the main flow, carries no `Steps`; it names only its `TargetDept`, whose department runs alone. Publishing raises no warning for such a path: the diagram draws a route that continues into the main flow, and the run stops after that first department. A boundary path that is to rejoin the main flow is a deferred extension (Appendix E).

#### Implicit Process Root (No Explicit Start Event)

The pool that runs in a collaboration may have no explicit `<bpmn:startEvent>`, as when an outside party's message starts it. The compiler then takes as its root the **single node with no incoming sequence flow and at least one outgoing sequence flow**. If no such unique node exists, the process is `NO_START_EVENT`. A document without a collaboration always needs a start event.

The implicit root is exempt from the `DANGLING_NODE` no-incoming check whatever its kind, a gateway as well as a task: a node elected as the implicit root has no incoming edges by definition, so the check would otherwise produce a false positive. A process that takes an implicit root may end without an end event.

In the BNB example, the contractor pool's root is the call to Docs prep, with a message boundary on it for the consultant's RFQ. The consultant's pool is marked ignore and produces nothing. Department IDs are lane segment keys (§4.2) in every plan: only one pool compiles, so no pool prefix is needed.

---

### 4.3 Versioning Strategy & Diff Engine

When publishing an updated draft, the compiler calculates a canonical SHA-256 hash of the normalized XML.

#### Canonical Hash Generation

1. Strip leading and trailing whitespaces from XML elements.
2. Sort all Zeebe properties alphabetically by name.
3. Compute the SHA-256 checksum of the normalized string.

#### Diff & Versioning Suggestions (Integer-Based Versioning)

Because the Workflow Engine maintains strict execution history, the system operates on **monotonically increasing integer versions** (e.g. `1`, `2`, `3`). The Suggestion Engine calculates diffs and prompts the administrator accordingly:

| Detected Difference | Severity | Action & Suggestion |
| :--- | :--- | :--- |
| Only metadata changes (task names, assignees, due dates, default users, or comment requirements changed) | **Minor** | **Suggest Version Upgrade**: Increment the integer version of the existing workflow (e.g., Version `1` ➔ Version `2`). Existing active instances remain on their original version; new instances use the new version. |
| Structural alterations (split/join gateways added, sequence flows changed, new departments introduced, a stage added or removed, a stage's required role changed) | **Critical** | **Suggest New Workflow**: Prompts the user to register a brand-new workflow entity with a different key. This prevents run-time divergence and database record mismatch in running historical execution instances. |

---

### 4.4 Validation Engine

Prior to saving drafts or completing publishing transactions, the compiler runs validation passes. It returns a **structured multi-error slice** if any rules are violated.

#### Structural Rules

- **Single Start Event**: Verify `len(StartEvents) == 1`.
- **Reachability Pass**: A Depth-First Search (DFS) is run from the start event to ensure all declared user tasks and gateways are reachable. A boundary event is a starting point of its own, since no flow enters it.
- **Root first**: When no single process can be chosen to run, validation reports the root problem (`NO_RUNNABLE_PROCESS` or `MULTIPLE_PROCESSES`) and the call-graph problems only. The structural rules apply to the process that runs, so they are checked once a root exists.
- **Dangling Nodes**: Every task, gateway, sub-process and call activity must have at least one incoming and one outgoing sequence flow. A start event must have an outgoing flow and an end event an incoming flow. A timer or error boundary event must have an outgoing flow, and a message boundary event may have none.
- **Closed Gateways**: Each parallel split, and each exclusive split whose branches do not all end at an end event, must have a join: its immediate post-dominator in the forward graph (§4.2). The joins of every split, and whether each branch reaches an end event, come from one pass over the forward graph, so the check's cost grows with the number of nodes, not with the number of splits times the nodes below them; the compiler takes its joins from the same pass. A split from which a forward cycle that no back edge from a start breaks can be reached lies in a part no start reaches, already refused as `UNREACHABLE_NODE` (or as `NO_START_EVENT`), and is not checked for its join.

#### Metadata Rules

- **Required Extensions**: Every `<bpmn:userTask>` must declare a `<zeebe:taskDefinition>` and a `<zeebe:assignmentDefinition>` inside its `extensionElements`.
- **Valid Stage Type**: `taskDefinition.type` must match a registered `StageTypeHandler` ID. The deployment default set is `prep`, `review`, `approve`; the registry is not hardcoded.
- **Lane Membership**: Every `userTask` must appear in a lane via `<bpmn:flowNodeRef>`. A task listed in two lanes takes the first lane that lists it and is not refused; a modeller keeps each task in one lane, so a second listing comes only from edited or merged XML. The department is the lane that holds the task; the lane's `dept_id` property carries the IAM department UUID.
- **Valid Timer Duration**: Timer boundary events and intermediate timer catch events must declare durations in ISO 8601 (`PT24H`, `P3D`) or Go duration syntax (`72h`, `3h30m`).

#### Guarded-Loop Enforcement (Revert / Loopback Flows)

Revert/loopback flows (e.g. an approver sending a task back to the reviewer or preparator)
**may be authored explicitly in the BPMN** as structural cycles, provided each cycle is *guarded*
so that termination is always possible. Uncontrolled cycles are rejected.

- **Back-edge classification**: The compiler classifies sequence flows via a depth-first traversal
  from the Start Event. An edge `(u → v)` is a **back-edge** (loop/revert edge) when `v` is an ancestor
  of `u` on the active DFS stack. Removing the back-edges yields the **forward graph**, which must be a
  DAG — all existing structural checks (reachability, dangling nodes, split→join matching, traversal,
  compilation) operate on this forward graph.
- **Guarded-exit rule**: A loop is valid only when **every back-edge originates at a diverging
  exclusive gateway** that also has at least one forward (non-back-edge) outgoing branch — i.e. the
  gateway can choose to exit the loop. This is the standard BPMN way to express a rework loop. The
  following are rejected (see `CYCLE_DETECTED` / `UNGUARDED_LOOP` in §3.1.4):
  - a back-edge whose source is **not** an exclusive gateway (a task, parallel/AND gateway, or event);
  - an exclusive gateway whose outgoing edges are **all** back-edges (no forward exit);
  - a **self-edge** (`u → u`) — non-standard in BPMN; loops must route through a gateway. (Note a
    self-edge forms an SCC of size 1, so SCC size alone is not a sufficient check.)
- **Tarjan's SCC** is retained, but its role changes: it is used to **enumerate** the loops (strongly
  connected components with more than one node) so each can be checked for a guarded exit, rather than
  to reject any cycle outright.
- **Revert way back**: A revert that enters a gateway follows every branch of its way back. It is refused with `UNSUPPORTED_REVERT_TARGET` when any branch leads to a `subProcess` or `callActivity` before a task, or when its first path reaches no task, because the Execution Service would have nothing to run again (§3.1.4 code 48).
- **Stable findings**: The same document always gives the same findings in the same order: back-edge, cycle, reachability and revert errors are listed in sorted order, as are the departments a version diff reports.
- **Revert-target identity**: A back-edge's target is identified structurally by its node — i.e. by
  **(dept, stage_type)** / node key — **never** by `user_id`. The same user may belong to multiple
  departments, so default assignees are not a valid routing target. The compiled DSL records the revert
  target as a dept/stage reference on the originating exclusive branch.
- **Cross-department reverts** are permitted: a revert may target a stage in an earlier department, as
  long as that target **precedes** the back-edge's source in the forward graph (it must be an ancestor
  — guaranteed by the back-edge definition above).
- **Runtime execution**: The structural revert branches are executed by the Execution Service via the
  existing Temporal signals (`stage-defer` / `stage-transition` / `admin-route`, §4.1.7). The guarded
  exit only makes termination *possible*, not guaranteed, so the Execution Service **must enforce a
  loop-iteration bound** at runtime to protect against an indefinitely repeating revert cycle.

#### Semantic Rules

- **Orphan Nodes/Lanes**: All defined elements (lanes, gateways, tasks) must be part of a continuous reachable sequence from the Start Event. Isolated or disconnected nodes trigger a validation failure.
- **Max Depth**: The length of any forward path from start to end, or from the implicit start of a process that has no start event, cannot exceed 2000 consecutive nodes to prevent stack overflow/DOS during recursive graph compilation (`MAX_DEPTH_EXCEEDED`). Subprocess internal paths are counted independently.
- **Identity-Agnostic Metadata Check**: Validates that `zeebe:taskDefinition`, `zeebe:assignmentDefinition`, and lane membership are present and structurally well-formed, but intentionally does **not** verify UUIDs or role names against the IAM directory during stateless parsing (the Definition Service remains identity-agnostic). Eligibility is checked only at publish time via the Org & Membership Service call.

#### Subprocess Validation Rules

- **Internal completeness**: A `bpmn:subProcess` must contain exactly one start event, at least one end event, at least one user task, and all standard structural rules (dangling nodes, reachability, etc.) apply recursively to the embedded process graph.
- **Single incoming / single outgoing**: The subprocess element in the parent flow must have exactly one incoming and one outgoing sequence flow.
- **No nested subprocesses in v1**: A `bpmn:subProcess` inside a `bpmn:subProcess` is rejected with `NESTED_SUBPROCESS_NOT_SUPPORTED`.
- **No event-based gateway inside subprocess in v1**: An `bpmn:eventBasedGateway` inside a subprocess is rejected with `UNSUPPORTED_ELEMENT`.
- **`bpmn:task` without required extensions**: A plain `bpmn:task` inside a subprocess that lacks `zeebe:taskDefinition` emits `MISSING_TASK_DEFINITION`.
- **Error anchoring**: An error found inside a sub-process body names the inner element. An error about the whole body, such as `NO_END_EVENT`, names the sub-process.

#### Boundary Event Validation Rules

- **Valid attachment**: `attachedToRef` must reference a `bpmn:userTask`, `bpmn:subProcess` or `bpmn:callActivity`; an error boundary attaches only to a `subProcess` or `callActivity`.
- **One definition**: A boundary event carries exactly one event definition: timer, error or message. One with none or with more than one is `INVALID_BOUNDARY_ATTACHMENT`. A boundary event whose `attachedToRef` names no node is `DANGLING_NODE`. After either error no further check runs on that event, so one fault gives one error. An invalid `cancelActivity` is reported and the other checks continue.
- **Timer boundary on userTask**: Generates `BoundaryTimer` on the referenced `StageDef`. Multiple timer boundary events on the same task are rejected (emit first error, stop).
- **Error boundary attachment**: Error boundary events may be attached to `bpmn:subProcess` or `bpmn:callActivity` elements (not individual user tasks). Attachment to a user task emits `INVALID_BOUNDARY_ATTACHMENT`. On a callActivity it compiles to `CallPlanStep.ErrorPaths`.
- **Message boundary attachment**: Message boundary events may be attached to `bpmn:userTask`, `bpmn:subProcess`, or `bpmn:callActivity`. Generates `StageDef.BoundaryMessage`, `SubWorkflowStep.MessagePaths`, or `CallPlanStep.MessagePaths` respectively.
- **Where a boundary leads**: to the department segment of the first task or subProcess on its path, found by following the path's forward flows, or nowhere when the path reaches an end event first or a message boundary has no outgoing flow, in which case it compiles with `Terminates` and ends its path when it fires. A path that starts with a callActivity, sendTask or receiveTask, or with a subProcess whose body does not start with a userTask, is `UNSUPPORTED_BOUNDARY_TARGET`: the boundary names the department of its first task, so that task must be one. A path that enters a `subProcess` whose tasks all sit in ignored lanes is not refused: its target is the lane that holds the sub-process, because that sub-process holds no department segment of its own.
- **Duration format**: `timeDuration` inside a timer event definition must be parseable ISO 8601 (`P3D`, `PT72H`) or Go duration syntax (`72h`, `3h30m`). Invalid format emits `INVALID_SLA_DURATION`.
- **Boundary event outgoing flow**: A boundary event must have exactly one outgoing sequence flow into the parent flow, **with one exception**: a **message boundary event with no outgoing sequence flow** is valid — it models a terminal interrupt (the message fires, the host activity is cancelled, and execution does not continue on that path). No `DANGLING_NODE` error is emitted for such a boundary event. Timer and error boundary events still require at least one outgoing sequence flow. For all other boundary events with outgoing flows, the target must be reachable from the parent start event (after stripping boundary flows from the reachability check to avoid false cycles).

#### Event-Based Gateway Validation Rules

- **Minimum branches**: Must have 2+ outgoing flows.
- **All targets are catch events**: Every outgoing flow's immediate target must be a `bpmn:intermediateCatchEvent`.
- **At least one timer**: At least one branch must target an intermediate catch event with a `bpmn:timerEventDefinition` (prevents infinite blocking).
- **No back-edges**: An event-based gateway may not be the source of a back-edge (loop via event-based gateway not supported in v1).
- **Not inside subprocess in v1**: An event-based gateway inside a subprocess emits `UNSUPPORTED_ELEMENT`.
- **Catch event types**: A `bpmn:intermediateCatchEvent` whose definition is not `timerEventDefinition` emits `UNSUPPORTED_ELEMENT` (Tier 2 — message/signal catch events are planned but not yet compiled).

#### Department & Stage Structural Flexibilities

- **Partial Stage Declarations**: A single department does not need to define all three stage types (`prep`, `review`, `approve`). Any subset of stages is valid based on the BPMN tasks parsed (e.g. a department might only declare `prep` or `review`).
- **Decoupled Progression Verification**: The strict ordering and progression flow rules of department-level stages (e.g. verifying transitions and loopback re-execution routes) are entirely decoupled from definition-time XML compilation. These runtime sequence rules are delegated to external downstream/runtime orchestrators rather than structural definition-time validation.

---

## 4.5 Multi-Assignee Support

This section defines how multiple users are assigned to a single task node at the definition layer — covering BPMN authoring, compiled DSL representation, database storage, and the concurrency semantics the Execution Service and Temporal Workers must enforce at runtime.

### 4.5.1 BPMN Authoring

Default assignee(s) for a `<bpmn:userTask>` are set via `<zeebe:assignmentDefinition>`:

| Attribute | Type | Required | Values |
| --- | --- | --- | --- |
| `candidateGroups` | string | Yes | One of `preparator`, `reviewer`, `approver` |
| `candidateUsers` | UUID v7 | Current: single | Single UUID v7; multi-user support will be added via a named validator function |

**BPMN XML examples**:

```xml
<!-- Prep task with single default assignee -->
<bpmn:userTask id="Task_legal_prep" name="Legal Prep">
  <bpmn:extensionElements>
    <zeebe:taskDefinition type="prep"/>
    <zeebe:assignmentDefinition
      candidateGroups="preparator"
      candidateUsers="018e1f2a-0000-7000-8000-000000000001"/>
  </bpmn:extensionElements>
</bpmn:userTask>

<!-- Review task with comment required -->
<bpmn:userTask id="Task_design_review" name="Design Review">
  <bpmn:extensionElements>
    <zeebe:taskDefinition type="review"/>
    <zeebe:assignmentDefinition
      candidateGroups="reviewer"
      candidateUsers="018e1f2a-0000-7000-8000-000000000002"/>
    <zeebe:properties>
      <zeebe:property name="requires_comment" value="true"/>
    </zeebe:properties>
  </bpmn:extensionElements>
</bpmn:userTask>
```

The UI modeler calls `GET /tenants/:id/users?department=:dept&level=:level` to populate a user picker per node. The selected user UUID is placed in `candidateUsers`.

### 4.5.2 Compiled DSL Representation

The Graph Compiler reads `candidateUsers` from `<zeebe:assignmentDefinition>` and emits a `default_assignees` string array (currently one element). Multi-assignee support (multiple `candidateUsers`) is planned; when implemented it will be enforced by relaxing the `validateCandidateUser` function without a DSL break, since `default_assignees` is already an array.

```json
{
  "id": "design",
  "label": "Design",
  "stages": [
    {
      "type": "review",
      "activity": "ReviewActivity",
      "role": "reviewer",
      "default_assignees": ["uuid-alice", "uuid-bob", "uuid-charlie"],
      "extras": { "requires_comment": "true" },
      "boundary_timer": { "duration": "24h", "interrupting": false }
    }
  ]
}
```

`default_assignees` is always a JSON array, even for single-assignee nodes.

### 4.5.3 Database Storage

The `workflow_node_assignee` table stores one row per `(workflow_version_id, node_key, user_id)` tuple. For a node with three default assignees, three rows are inserted atomically inside the publish transaction. No schema change is required — the existing design already supports this natively.

**Publish-time insert (per assignee)**:

```sql
INSERT INTO workflow_node_assignee
    (id, tenant_id, workflow_version_id, node_key, user_id, department_id, role)
VALUES
    (gen_random_uuid(), :tenant_id, :version_id, :node_key, :user_id, :dept_id, :role);
-- Repeated for each user_id in the node's default_assignees list
```

**Invalidation read** — the query selects the revoked user's rows within the tenant, ordered so a redelivery rebuilds a byte-identical payload (§2.3.1). A `DepartmentMembershipRevoked` event is scoped to one department, and that narrowing is applied in the service rather than the query, because the tenant-level handler (§7.4.5) shares this read and passes no department. Narrowing matters: revoking a user from Engineering must not flag their assignments in Design.

```sql
SELECT id, tenant_id, workflow_version_id, node_key, user_id, department_id, role, created_at
FROM workflow_node_assignee
WHERE tenant_id = :tenant_id AND user_id = :revoked_user_id
ORDER BY workflow_version_id, node_key;
```

### 4.5.4 Concurrency Semantics

The Definition Service defines the mode; the **Execution Service and Temporal Workers enforce it at runtime**. The two modes and their runtime implications:

| Mode | Trigger to advance workflow | Effect on other assignees |
| --- | --- | --- |
| `any` | First assignee to complete (or claim, in claim-required flows) | Remaining open task records for that node are cancelled / closed by the Temporal activity |
| `all` | Last assignee completes — workflow advances only when all `workflow_task` records for the node reach `COMPLETED` | No cancellation; each assignee works their own copy independently |

**Race condition under `any` mode**: Two assignees may attempt to complete simultaneously. The Execution Service uses the optimistic locking `version` column on `workflow_task` to ensure only the first completion signal is accepted; subsequent completions are rejected with a `409 Conflict` (stale version) and the UI rolls back optimistically. Full implementation is in the Execution Service LLD §4.5.

**Assignee override (current: single-assignee)**: An admin override via `POST /tasks/{id}/reassign` (Execution Service) replaces the sole assignee. Temporal receives `AssigneeOverrideSignal{dept_id, stage_type, old_user_id, new_user_id}` (canonical definition in §4.1.7); the workflow continues uninterrupted.

**Assignee override (planned: multi-assignee)**: When multi-assignee support lands, override semantics will depend on the concurrency mode:

- *First-to-complete*: targeted slot is swapped; remaining assignees continue uninterrupted.
- *All-must-complete*: workflow is **paused** first; admin must resume after resolving the replacement, since removing any participant breaks the "all must complete" contract.

The Definition Service is only responsible for defining the signal contract. The branching logic above is implemented in the Execution Service (LLD §3.2.5 and §4.5.4 S4).

### 4.5.5 Validation Rules

The following rules apply specifically to multi-assignee nodes. The first three are structural and run in the validator, so they surface on `POST /workflows/validate` and on the version-validation read (§3.3) as well as at publish, which recompiles. The eligibility rule needs Org & Membership and runs at publish only.

| Rule | Error Code |
| --- | --- |
| `zeebe:assignmentDefinition` must be present | `MISSING_ASSIGNMENT_DEFINITION` |
| `candidateGroups` must be non-empty and ≤ 256 chars | `CANDIDATE_GROUPS_EMPTY` |
| `candidateGroups` of a user task must be `preparator`, `reviewer` or `approver` | `CANDIDATE_GROUPS_INVALID` |
| `candidateUsers` should be present (warning on a document; an error at publish and `/validate` when the expanded plan leaves the task with no default, §3.1.4 code 8) | `CANDIDATE_USERS_EMPTY` |
| `candidateUsers` must be a single valid UUID v7 | `INVALID_CANDIDATE_USER` |
| UUID in `candidateUsers` must pass Org & Membership eligibility check | `ASSIGNEE_INELIGIBLE` |

---

## 5. Publish Transaction Flow

The transition of a workflow `DRAFT` into an active, immutable `PUBLISHED` version is a critical process. It must be executed with strict atomic consistency to prevent partial updates, and it must validate the structural and metadata rules of the BPMN diagram before any database mutations are committed.

### 5.1 Step-by-Step Execution Sequence

When the tenant administrator triggers a publish operation via `POST /workflows/:id/versions/:version_id/publish`, the compilation engine and the persistence layer execute the following steps in sequence:

```mermaid
sequenceDiagram
    autonumber
    actor Admin as Tenant Admin
    participant API as Handler / Middleware
    participant Val as Validation Engine
    participant Comp as Graph Compiler
    participant IAM as Org & Membership Service
    participant DB as Postgres Database
    
    Admin->>API: POST /workflows/:id/versions/:version_id/publish
    API->>DB: Fetch Draft XML & Check Existence
    DB-->>API: Draft BPMN XML
    
    API->>Val: Run Validation Pass (DFS, Metadata, Guarded-Loop)
    alt Validation Fails
        Val-->>API: Structured Multi-Error Slice ([]error)
        API-->>Admin: 422 Unprocessable Entity
    end
    
    API->>Comp: Compile BPMN to Execution Plan (DSL)
    Comp-->>API: compiled_plan_json
    
    API->>Comp: Compute SHA-256 Canonical Hash
    Comp-->>API: artifact_hash
    
    API->>DB: Check Structural Diff (Compare with previous version)
    alt Structural Divergence & force_publish_structural = false
        DB-->>API: Flag: Structural Change Detected
        API-->>Admin: 409 Conflict (Suggest new workflow key)
    end
    
    API->>API: Extract Default Assignees from Plan (default_assignees[] per node)
    loop For each user_id in default_assignees across all nodes
        API->>IAM: GET /api/v1/internal/tenants/:t/members/:u/eligibility?department_id=:dept&required_level=:level
        IAM-->>API: Response { eligible: true/false }
        alt User not eligible
            API-->>Admin: 422 Unprocessable Entity (Assignee Ineligible)
        end
    end
    
    Note over API,DB: Begin SQL Transaction (Serializable Isolation)
    API->>DB: BEGIN TRANSACTION
    
    API->>DB: Calculate Next version_number (Max + 1)
    
    API->>DB: UPDATE workflow_version SET status='PUBLISHED', compiled_plan_json, artifact_hash, version_number, published_at=NOW() WHERE id=:version_id
    loop For each default assignee mapping
        API->>DB: INSERT INTO workflow_node_assignee (id, tenant_id, workflow_version_id, node_key, user_id, department_id, role) VALUES (...)
    end
    API->>DB: UPDATE workflow SET active_version_id=:version_id WHERE id=:id
    
    API->>DB: COMMIT TRANSACTION
    DB-->>API: Transaction Committed Successfully
    API-->>Admin: 200 OK (Published version details)
```

Publish checks structural divergence before assignee eligibility, so the cheaper local refusal comes before any Org & Membership call. A default assignee id that is not a valid UUID version 7 is refused as `ASSIGNEE_INELIGIBLE` in every environment, also when no Org & Membership address is configured; it is never dropped from the plan.

### 5.2 Transactional Integrity and Locking Strategy

To avoid race conditions where multiple admins attempt to concurrently publish the same draft (only one DRAFT per workflow is permitted — §10.1), the database operations are wrapped inside a single **PostgreSQL Transaction** under `SERIALIZABLE` isolation using the following constraints:

1. **No separate row lock**:
   Publish and promote run in one serializable transaction that retries on a serialization failure or deadlock, and take no separate lock on the workflow row. The structural-divergence check runs before the transaction, so a publish or promote that lands before the commit is not detected by it.

2. **Atomic Upgrades**:
   To avoid "split-brain" or half-published states:
   - The draft's status is changed from `DRAFT` to `PUBLISHED` in the `workflow_version` table.
   - The computed `version_number` is written (the highest `version_number` among the workflow's published and archived versions, plus one, so a number is never reused).
   - The parent `workflow.active_version_id` is updated to point directly to the newly published version.
   - A module version is numbered by the same rule among its module's published and archived versions, in the serializable transaction that sets its status to `PUBLISHED` and moves the module's active version, retried on conflict (§3.3.18).

3. **Draft Concurrency (Optimistic Locking)**:
   Because only one active `DRAFT` is allowed per workflow, multiple admins modifying the same draft could trigger lost updates (e.g., two admins saving the canvas simultaneously). The draft update endpoint uses an **Optimistic Locking** strategy via the `record_version` column (§10.11), supplied via `If-Match`/the `record_version` body field, per §5.1's `PUT /workflows/:id/draft` semantics. If the client submits a draft save with a stale `record_version`, the update affects 0 rows, and the API returns a `409 Conflict`.

4. **Racing publishes**:
   A publish that loses a race to another publish of the same draft is refused with `409 INVALID_VERSION_STATUS`, because the version is no longer a draft. A clash on the published version-number index is `409 DRAFT_CONCURRENCY` and is only a backstop. When a write matches no row, the version's status is judged before its `record_version`.

### 5.3 Structural Diff Resolution

To protect active running execution instances from breaking due to structural updates in the workflow graph, the publishing endpoint checks structural changes before executing the transaction:

- **Structural Check**:
  The system compares the compiled execution plan's `steps` list of the draft against the currently active published version's `steps` list.
- **Assignee/Metadata Changes**:
  If the diff only contains changes to due dates, default assignees, requires comment flags, or labels, it is considered **Minor**. The publication proceeds directly, and a new version is created.
- **Structural Divergence**:
  If there are additions/deletions of execution steps or whole stages, a change of a stage's required role, gate transformations (e.g. converting a sequential flow to parallel splits), or new department insertions, it is considered **Critical**.
  - If `force_publish_structural` in the request is `false`, the publish request is aborted, returning a `409 Conflict` containing a warning and a recommendation to register a new workflow key (`CREATE_NEW_WORKFLOW`).
  - If `force_publish_structural` is `true`, the administrator explicitly acknowledges the risk, and the system proceeds to publish the draft as a new version under the existing key.

---

### 5.4 Draft Save (Update) Flow

When the admin saves progress in the BPMN modeler canvas without publishing, the following lightweight flow executes. No compilation or validation occurs — the raw BPMN XML, once found well-formed (`400 INVALID_BPMN_XML` otherwise), is stored as-is, the draft is marked valid again, its stored validation errors are cleared and any compiled plan and artifact hash it held are discarded.

```mermaid
sequenceDiagram
    autonumber
    actor Admin as Tenant Admin
    participant API as Handler / Middleware
    participant DB as Postgres Database

    Admin->>API: PUT /workflows/:id/draft
    Note over API: Extract x-tenant-id, x-user-id from headers
    API->>DB: SELECT id, status FROM workflow_version WHERE workflow_id=:id AND status='DRAFT' AND tenant_id=:tid
    alt Version not found or not DRAFT
        DB-->>API: 0 rows
        API-->>Admin: 404 DRAFT_NOT_FOUND (NOT_FOUND when the workflow is missing) / 409 Conflict
    end
    DB-->>API: DRAFT row confirmed
    API->>DB: UPDATE workflow_version SET bpmn_xml=:xml, is_valid=true, validation_errors_json=NULL, compiled_plan_json=NULL, artifact_hash=NULL WHERE workflow_id=:id AND status='DRAFT' AND record_version=:client_version
    DB-->>API: 1 row updated
    API-->>Admin: 200 OK (version_id, record_version)
```

> No compile or validate occurs during a draft save. Those are deferred to the explicit publish or validate actions — only well-formed XML is checked here. A save that carries a name or description updates the workflow and the draft in one transaction.

#### 5.4.1 Concurrent Draft Initialization Race Condition

When two admins attempt to call `POST /workflows/:id/draft` simultaneously to initialize a draft from the active version, a database race condition can occur. The database partial unique index `idx_wv_single_draft` prevents more than one `DRAFT` status version from coexisting for a given workflow.

```mermaid
sequenceDiagram
    autonumber
    actor AdminA as Admin A (Tenant 1)
    actor AdminB as Admin B (Tenant 1)
    participant API as Gin Handler
    participant DB as Postgres Database

    AdminA->>API: POST /workflows/:id/draft
    AdminB->>API: POST /workflows/:id/draft
    
    Note over API,DB: Concurrent Execution starts
    API->>DB: INSERT INTO workflow_version (status='DRAFT', ...) (Admin A)
    API->>DB: INSERT INTO workflow_version (status='DRAFT', ...) (Admin B)
    
    alt Admin A Transaction commits first
        DB-->>API: 1 Row Inserted (Admin A success)
        API-->>AdminA: 201 Created
    else Admin B Transaction attempts commit
        Note over DB: Unique Index Collision on status='DRAFT'
        DB-->>API: PG Error 23505 (Unique Violation)
        Note over API: Handler maps PG 23505 to RFC-9457 Problem Details
        API-->>AdminB: 409 Conflict (DRAFT_ALREADY_EXISTS)
    end
```

---

### 5.5 Validation-Only Flow (§3.3.12)

The `POST /validate` endpoint runs the full parser + validation pass on an uploaded BPMN file without persisting anything. Used by the modeler to provide real-time feedback before the admin uploads to a draft.

```mermaid
sequenceDiagram
   autonumber
   actor Admin as Tenant Admin
   participant API as Handler / Middleware
   participant Parser as BPMN Parser
   participant Val as Validation Engine

   Admin->>API: POST /validate (JSON with bpmn_xml)
   API->>API: Enforce the 10 MiB body cap&#59; XXE token-bomb guard
   alt Oversized body, wrong Content-Type or malformed XML
       API-->>Admin: 413 PAYLOAD_TOO_LARGE, 415 UNSUPPORTED_MEDIA_TYPE or 400 INVALID_BPMN_XML
   end
   API->>Parser: ParseXML([]byte)
   alt Parse fails (namespace missing, unrecognized root)
       Parser-->>API: parse error
       API-->>Admin: 200 with MISSING_NAMESPACE as an issue and is_valid false for a missing namespace; 400 INVALID_BPMN_XML for malformed XML
   end
   Parser-->>API: BPMNProcess AST
   API->>Val: Validate(BPMNProcess)
   Val-->>API: []ValidationError (may be empty)
   alt Errors present
       API-->>Admin: 200 OK { is_valid: false, issues: [...] }
   end
   API-->>Admin: 200 OK { is_valid: true, issues: [] }
```

> Nothing is written to the database. This endpoint is stateless and safe to call on every canvas save.

---

### 5.6 Plan Quota Verification and Enforcement Logic

To enforce platform monetization and subscription tiers, the Definition Service implements strict plan quota checks during the creation of new workflow templates.

#### 5.6.1 Subscription Tiers and Constraints

With the plan catalog as the limit source, the plan code received in the `x-plan` header selects the plan's `workflow_template_limit` in the catalog. The catalog ships these limits, and the catalog, not this service, is their source of truth. With Entitlements as the source, the tenant's effective limit applies, which differs from the plan's limit when an override is set:

| Plan Tier (`x-plan`, plan catalog source) | Maximum Workflow Definitions | Enforced Limit Type |
| --- | --- | --- |
| `starter` | 5 | Hard limit (Template count) |
| `pro` | 50 | Hard limit (Template count) |
| `enterprise` | Unlimited | No limit enforced |

*Note: If the limit cannot be determined (§3.1), the request fails with `503 UPSTREAM_UNAVAILABLE`; no tier is assumed. With the plan catalog as source that means an `x-plan` header that is missing or names no plan in the catalog, or no plan table ever read. The count covers workflows with an active version or a draft, so archiving a workflow, which clears its active version, frees its slot once it has no draft. Older versions that are no longer active do not hold a slot. The list's `archived` filter, which means only "no active version", is a separate notion: a workflow that was never published is listed as archived there and still counts here, because its draft is in use.*

#### 5.6.2 Verification Flow & Database Concurrency Safety

The quota verification is performed synchronously during `POST /workflows`. To prevent race conditions where a tenant administrator submits multiple template creation requests concurrently in parallel to bypass the quota, the check and insertion occur within a single serializable SQL transaction:

```mermaid
sequenceDiagram
    autonumber
    actor Admin as Tenant Administrator
    participant API as Gin Handler / Middleware
    participant Core as PublisherService
    participant DB as Postgres (workflow)

    Admin->>API: POST /workflows {key, name, xml} (Header: x-plan)
    API->>API: Extract x-plan & x-tenant-id
    API->>Core: CreateWorkflow(ctx, plan, tenantID, xml)
    Note over API,Core: With Entitlements as the source the limit read does not use x-plan
    
    Core->>DB: BEGIN TRANSACTION (Serializable Isolation)
    
    Note over Core,DB: Row Count & Lock Check
    Core->>DB: SELECT COUNT(*) FROM workflow w WHERE w.tenant_id = :tenant_id AND (w.active_version_id IS NOT NULL OR EXISTS (SELECT 1 FROM workflow_version wv WHERE wv.workflow_id = w.id AND wv.status = 'DRAFT'))
    DB-->>Core: CurrentCount (e.g. 5)
    
    alt CurrentCount >= PlanLimit
        Core->>DB: ROLLBACK
        DB-->>Core: Rolled Back
        Core-->>API: Error: PLAN_QUOTA_EXCEEDED (403 Forbidden)
        API-->>Admin: 403 Forbidden (Problem Details JSON)
    else CurrentCount < PlanLimit
        Core->>DB: INSERT INTO workflow (id, tenant_id, template_key, name) VALUES (...)
        Core->>DB: INSERT INTO workflow_version (id, workflow_id, status, status='DRAFT', ...)
        Core->>DB: COMMIT
        DB-->>Core: Transaction Committed
        Core-->>API: Success (Workflow & Version IDs)
        API-->>Admin: 201 Created
    end
```

#### 5.6.3 Quota Exceeded Response (RFC-9457)

If the count check fails, the API immediately aborts and returns an HTTP `403 Forbidden` response utilizing the RFC-9457 Problem Details schema, carrying the `PLAN_QUOTA_EXCEEDED` error code:

```json
{
  "type": "https://errors.company.com/definition/plan-quota-exceeded",
  "title": "Plan Quota Exceeded",
  "status": 403,
  "detail": "the workflow template limit of the plan has been reached; archive a workflow that is no longer used or move to a larger plan",
  "instance": "/api/v1/workflows",
  "traceId": "4bf92f3577b34da6a3ce929d0e0e4736",
  "errorCode": "PLAN_QUOTA_EXCEEDED",
  "tenantId": "11111111-1111-4111-8111-111111111111",
  "timestamp": "2026-12-02T09:30:00Z",
  "plan_code": "starter",
  "limit": 5,
  "current_count": 5
}
```

The `detail` is the same fixed text for workflow create, clone and the promote of §3.3.11, and never carries internal error text. The three optional members name the plan code (in lower case, trimmed), the tenant's template limit (`0` when no workflow may be created) and the count of workflows the tenant has now; a client that does not read them is unaffected, and the status, the code and the problem type are those of every other `403`.

---


#### 5.6.4 Plan Table Source

The Definition Service reads the plan table from Catalog / Admin Config's internal plans read, authenticating with the reserved internal-system identity that route requires. It keeps the table in memory per replica for a bounded freshness window (`PLAN_TABLE_TTL`). One read runs at a time per replica, independent of any single request's cancellation: a replica that holds no table, and a request that re-reads for an unknown plan code, wait for the read; every other request uses the held table at once, including one that finds it past its freshness window, which starts the refresh in the background, so a slow catalog never delays a request that has a table. A read that panics counts as a failed read. When a refresh fails the replica keeps using the last table it read, logs the failure, and does not read again for a short backoff; it never answers from a built-in table. A replica that has never read the table answers `503 UPSTREAM_UNAVAILABLE` on every request that needs a limit until a read succeeds. With no Catalog / Admin Config address (`dev` only) there is no plan limit source, and every request that needs a limit answers `503 UPSTREAM_UNAVAILABLE`. A plan code absent from a table that is more than a few seconds old triggers one re-read, so a plan added to the catalog is found without waiting for the freshness window. A plan entry with no code or no `workflow_template_limit` field fails the whole read, since an absent field must not read as unlimited; an explicit null is the only unlimited. A negative limit, and a plan code that appears twice after trimming and lower-casing, fail the whole read as well, since the first would block every creation and the second could turn a capped plan into an unlimited one. The read goes through the shared outbound client: traced, response-capped, and recorded in the dependency metric. The plan table is global, so one read serves every tenant. 

**Entitlements source.** With `ENTITLEMENTS_BASE_URL` set, the limit comes from the Commercial service's effective-entitlements read for the tenant, and the plan table is not read. The read carries the same reserved internal-system identity as the other internal reads, under the mesh's mutual TLS, with the tenant it asks about in `x-tenant-id`. The service takes `workflow_template_limit` from the answer. An explicit null is unlimited. An answer without the limit or its value, or with a negative or non-integer value fails the read, since an absent value must not read as unlimited. Each replica keeps the limit per tenant in memory. The TTL of each entry is `ENTITLEMENTS_CACHE_TTL` varied by a random factor between 0.8 and 1.2, so tenants read together do not expire together. A limit older than its TTL and younger than twice its own jittered TTL is served at once while one background read per tenant renews it, and the caller does not wait; the window ends at `ENTITLEMENTS_FRESHNESS_BOUND` when that comes first. A limit older than the window makes the caller wait for the read, and the caller honours its own context. When that read fails, or the caller arrives inside the failure backoff, the held limit is served only while it is within `ENTITLEMENTS_FRESHNESS_BOUND`, and the serve counts as a stale serve. A caller with no limit within the bound gets `503 UPSTREAM_UNAVAILABLE` when the read fails or when the caller arrives inside the backoff of a failed read. No refresh starts while one runs or inside the failure backoff of 5 s, varied by 20%. A failed refresh is logged once at Warn and counted, and the held limit stays in use inside the window. While the upstream is healthy, a lowered limit or a revoked grant is visible after at most about twice the TTL. A read outlives the caller that started it, so one caller giving up does not fail the others. At most 32 reads run at once per replica. A reader panic is recovered, counts as a failed read, and is logged at Error with a stack and counted in `workflow_definition_service_entitlements_read_panics_total`. The answer must carry the asked tenant's `tenant_id`: an absent, empty, malformed or different value fails the read. A null `value` stays unlimited, and data after the first JSON value is refused. The cache holds at most 10,000 entries; entries past the freshness bound are dropped first, then the oldest. A failed read is never kept as a limit. A `404` answer, which Entitlements gives for a tenant whose first set is not computed yet, is a failed read like any other: the request answers `503 UPSTREAM_UNAVAILABLE` and the next read follows the failure backoff. It is counted under its own reason, so a new tenant does not read as an outage. Startup stops for a TTL of zero or less and for a bound below the TTL. The read goes through the shared outbound client.

### 5.7 Version Cloning Flow (§3.3.10)

The cloning endpoint creates a brand new root workflow and initializes its draft using the source version's XML in a transactional execution block. The plan quota count, the workflow insert and the draft insert run in one serializable transaction that retries on a serialization failure, as workflow creation does. The count covers the workflows of the tenant that have an active version or a draft, as §5.6.1 defines. Two clones racing for the last slot cannot both succeed.

```mermaid
sequenceDiagram
    autonumber
    actor Admin as Tenant Admin
    participant API as Gin Handler
    participant DB as Postgres Database

    Admin->>API: POST /workflows/:id/versions/:version_id/clone {new_key, new_name}
    Note over API: Verify tenant admin role and extract tenant ID
    API->>DB: SELECT status, bpmn_xml FROM workflow_version WHERE id = :version_id AND tenant_id = :tid
    DB-->>API: Source version details
    Note over API: Verify status is PUBLISHED or ARCHIVED.<br/>If status is DRAFT, return 409 (INVALID_VERSION_STATUS)

    API->>DB: BEGIN TRANSACTION (Serializable Isolation, retried on serialization failure)
    Note over API: Plan Quota Check
    API->>DB: SELECT COUNT(*) FROM workflow w WHERE w.tenant_id = :tid AND (w.active_version_id IS NOT NULL OR EXISTS (SELECT 1 FROM workflow_version wv WHERE wv.workflow_id = w.id AND wv.status = 'DRAFT'))
    DB-->>API: Workflows in use (active version or draft)
    Note over API: Compare count against plan template limit.<br/>If exceeded, rollback and return 403 (PLAN_QUOTA_EXCEEDED)
    
    API->>DB: INSERT INTO workflow (id, tenant_id, template_key, name, created_by_user_id) VALUES (...)
    API->>DB: INSERT INTO workflow_version (id, workflow_id, status='DRAFT', bpmn_xml, created_by_user_id) VALUES (...)
    API->>DB: COMMIT
    DB-->>API: Transaction Committed
    API-->>Admin: 201 Created (workflow_id, version_id)
```

---

### 5.8 Version Promotion / Rollback Flow (§3.3.11)

Promoting a previously published version is an atomic pointer swap on the root workflow record. It emits no outbound event (§7.2, §10.7). The rest of the transaction — locking, status/version checks, the early-exit no-op, and the pointer swap itself — proceeds as shown below.

```mermaid
sequenceDiagram
    autonumber
    actor Admin as Tenant Admin
    participant API as Gin Handler
    participant DB as Postgres Database

    Admin->>API: POST /workflows/:id/versions/:version_id/promote
    Note over API: Verify tenant admin role and extract tenant ID
    API->>DB: BEGIN TRANSACTION (Serializable)
    API->>DB: SELECT id, active_version_id FROM workflow WHERE id = :id AND tenant_id = :tid
    DB-->>API: Workflow record details
    API->>DB: SELECT status, version_number FROM workflow_version WHERE id = :version_id AND workflow_id = :id
    DB-->>API: Target version details (verify status = 'PUBLISHED')

    Note over API: If active_version_id == version_id
    API->>DB: COMMIT (or ROLLBACK)
    DB-->>API: Transaction Finished
    API-->>Admin: 200 OK (Early exit / No-op)
    
    Note over API: If active_version_id != version_id
    API->>DB: UPDATE workflow SET active_version_id = :version_id WHERE id = :id
    API->>DB: COMMIT
    DB-->>API: Transaction Committed
    API-->>Admin: 200 OK (active_version_id promoted)
```

---

## 6. Observability

To ensure high operational reliability, fast debugging, and multi-tenant performance tracking, the Definition Service implements a comprehensive observability framework using **Prometheus** for metrics collection, **OpenTelemetry** for distributed tracing, and **Structured Logging (Zap)** with correlated context.

### 6.1 Metrics Strategy (Prometheus)

All metrics are exposed via a standard HTTP `/metrics` endpoint scraped by Prometheus, unauthenticated (access control is enforced by network policy/ingress at the infra layer, not the app — same reasoning as `/api/v1/internal/events`'s reliance on Kubernetes `NetworkPolicy`). None of the service-specific business metrics below carry a `tenant_id` label today — cross-tenant noisy-neighbor attribution for these particular counters/histograms is not currently possible; `wf_*` metrics are process-wide only.

**Platform HTTP metrics** are emitted for every route without service code:

| Metric | Type | Description |
| --- | --- | --- |
| `platform_http_requests_total` | Counter | Requests by `method`, `route`, `status_class` and `error_class` |
| `platform_http_request_duration_seconds` | Histogram | Request latency |
| `platform_http_panics_total` | Counter | Handler panics recovered by the middleware stack |
| `platform_http_rate_limited_requests_total` | Counter | HTTP 429 responses |
| `platform_http_request_timeouts_total` | Counter | Requests cancelled by the request deadline |
| `platform_build_info` | Gauge | `version` label from `BUILD_VERSION` |

Every series carries the constant `domain`, `service` and `environment` labels. The platform registry has three tiers: platform-shared `platform_*` series emitted by the platform libraries in every service, workflow domain-shared `workflow_*` series (none defined yet), and service-specific `workflow_definition_service_<metric>` series. A test validates every series of the service against the registry, and `docs/observability/metric-registry.md` lists them all. `platform_library_info` identifies the platform library version in each scrape.


The following **service-specific metrics** supplement the platform series:

#### 6.1.1 Core Metrics Catalog

- **`workflow_definition_service_submissions_total`** (CounterVec)
  - **Description**: Total workflow creation attempts.
  - **Labels**: `status` (`ok`, `err` — via the `outcomeLabel(err)` helper)
- **`workflow_definition_service_archive_total`** (CounterVec)
  - **Description**: Total workflow archive attempts.
  - **Labels**: `status` (`ok`, `err`)
- **`workflow_definition_service_publish_total`** (CounterVec)
  - **Description**: Total version publish attempts.
  - **Labels**: `status` (`ok`, `err`)
- **`workflow_definition_service_publish_latency_seconds`** (Histogram)
  - **Description**: End-to-end latency of `PublishVersion` (compile + DB tx combined). Serves as the primary SLI for publish performance. The histogram uses the buckets 0.05, 0.1, 0.25, 0.5, 1, 2.5 and 5 seconds, so the 2-second publish alert threshold lies inside the bucket range.
  - **Labels**: none
- **`workflow_definition_service_clone_total`** (CounterVec)
  - **Description**: Total version clone attempts.
  - **Labels**: `status` (`ok`, `err`)
- **`workflow_definition_service_promote_total`** (CounterVec)
  - **Description**: Total version promote attempts.
  - **Labels**: `status` (`ok`, `err`)
- **`workflow_definition_service_compile_duration_seconds`** (Histogram)
  - **Description**: Duration of the compile of a publish only (BPMN XML → JSON DSL), isolated from database transaction time. The recompile that a version diff and the structural-divergence check run when a stored plan cannot be read is not measured. Export never compiles, promote never compiles, and validation runs the cheaper structural check. The histogram uses the buckets 0.05, 0.1, 0.25, 0.5, 1, 2.5 and 5 seconds.
  - **Labels**: none
- **`workflow_definition_service_validation_failures_total`** (Counter)
  - **Description**: Total BPMN validation calls (`ValidationService.Validate`) that returned at least one blocking validation error.
  - **Labels**: none
- **`workflow_definition_service_internal_events_ingest_total`** (CounterVec)
  - **Description**: Inbound events received at `POST /api/v1/internal/events` from the shared consumer.
  - **Labels**: `event_type` (the envelope type of a handled type, e.g. `DepartmentMembershipRevoked`; `unknown` for a type with no handler, for a body that is not a valid envelope and for a body over the size limit), `result` (`ok`; `bad_payload` for a body or payload that cannot be read; `decode_failed` for a registry-framed payload that cannot be decoded; `error` when the handler failed)
  - **Note**: `sqs_queue_depth` / `sqs_dlq_depth` for `membership-workflow-q` are emitted by the shared workflow-events consumer, not the Definition Service.
- **`workflow_definition_service_cache_hits_total`** (Counter)
  - **Description**: Total compiled-plan cache hits on the internal compiled-plan read (§3.4.1).
  - **Labels**: none
- **`workflow_definition_service_cache_misses_total`** (Counter)
  - **Description**: Total compiled-plan cache misses on the internal compiled-plan read (fetched from the DB instead).
  - **Labels**: none
- **`workflow_definition_service_rls_violations_total`** (CounterVec)
  - **Description**: Sampled row-level-security violations recorded in `rls_violation_log` (§10.6).
  - **Labels**: `violation_type` (`missing_or_invalid_guc`, `cross_tenant_access`)
- **`workflow_definition_service_tenant_purge_rows_deleted_total`** (CounterVec)
  - **Description**: Rows the tenant data purge deleted (§7.4.6).
  - **Labels**: `table` (`workflow`, `workflow_module` or `workflow_template`)
- **`workflow_definition_service_tenant_purge_failures_total`** (Counter)
  - **Description**: Tenant purge failures, a part of a purge or the listing of the tenants due, that are retried on the next sweep.
  - **Labels**: none
- **`workflow_definition_service_readiness_cache_ping_failures_total`** (Counter)
  - **Description**: Readiness checks where the cache ping failed. The pod stays ready and reports the cache as degraded (§3.3.16).
  - **Labels**: none
- **`workflow_definition_service_system_caller_rejected_total`** (CounterVec)
  - **Description**: Internal API requests refused for a missing system caller identity (§3.4).
  - **Labels**: `reason` (`missing_user`, `missing_role`)
- **`workflow_definition_service_entitlements_call_errors_total`** (CounterVec)
  - **Description**: Failed Entitlements limit reads (§5.6.4).
  - **Labels**: `reason` (`transport`, `status`, `not_found`, `response`)
- **`workflow_definition_service_entitlements_stale_served_total`** (Counter)
  - **Description**: Workflow template limit answers served from a held value older than its TTL: while a refresh runs inside twice the TTL, or after a read failed inside the freshness bound (§5.6.4).
  - **Labels**: none
- **`workflow_definition_service_entitlements_oldest_served_age_seconds`** (Gauge)
  - **Description**: Age in seconds of the oldest held limit served past its TTL over the last TTL window; 0 when none was served.
  - **Labels**: none
- **`workflow_definition_service_entitlements_read_panics_total`** (Counter)
  - **Description**: Entitlements reads that panicked and were recovered; each counts as a failed read (§5.6.4).
  - **Labels**: none

**DB connection-pool gauges** (`platform-pgcommon/v2`, registered by `pgcommon.NewPool` once `pgmetrics.InitWithIdentity` has run):

| Metric | Type | Description |
| --- | --- | --- |
| `platform_db_pool_connections` | Gauge | Connections by `pool` and `state` (`total`, `idle`, `acquired`, `constructing`) |
| `platform_db_pool_max_connections` | Gauge | Configured connection limit |
| `platform_db_pool_empty_acquires_total` | Counter | Cumulative acquires that waited because the pool was exhausted — a rising value indicates the pool is undersized |

All carry the constant `domain`, `service` and `environment` labels.

#### 6.1.2 Recommended Prometheus Alerting Rules

```yaml
groups:
  - name: definition_service_alerts
    rules:
      - alert: HighValidationFailureRate
        expr: rate(workflow_definition_service_validation_failures_total[5m]) / rate(workflow_definition_service_submissions_total[5m]) > 0.3
        for: 10m
        labels:
          severity: warning
        annotations:
          summary: "High XML validation failure rate"
          description: "Over 30% of BPMN submissions are failing validation checks in the last 10 minutes. Process-wide only — neither metric carries a tenant_id label today, so per-tenant breakdown is not available from this alert alone."

      - alert: PublishTransactionLatencyDegraded
        expr: histogram_quantile(0.95, rate(workflow_definition_service_publish_latency_seconds_bucket[5m])) > 2.0
        for: 5m
        labels:
          severity: critical
        annotations:
          summary: "Slow publish execution"
          description: "95th percentile of PublishVersion (compile + DB tx combined) is exceeding 2.0 seconds. If workflow_definition_service_compile_duration_seconds is also elevated, the regression is in BPMN compilation rather than the DB transaction."

      - alert: RLSMissingGUC
        expr: increase(workflow_definition_service_rls_violations_total{violation_type="missing_or_invalid_guc"}[5m]) > 0
        for: 1m
        labels:
          severity: warning
        annotations:
          summary: "RLS GUC not set or malformed on a pool connection"
          description: "app.tenant_id was missing or invalid — likely a pool misconfiguration or raw admin session without the GUC set. rls_violation_log captures 1% of violations; one alert event ≈ 100 actual attempts (see §10.6)."

      - alert: RLSCrossTenantAccess
        expr: increase(workflow_definition_service_rls_violations_total{violation_type="cross_tenant_access"}[5m]) > 0
        for: 0m
        labels:
          severity: critical
        annotations:
          summary: "Cross-tenant row access blocked by RLS"
          description: "A correctly-authenticated session attempted to read another tenant's rows. Possible service bug or active attack. One alert event ≈ 100 actual attempts (§10.6). Page immediately."

```

### 6.2 Distributed Tracing (OpenTelemetry)

The service utilizes OpenTelemetry (OTel) to trace execution paths across decoupled services. The trace context is propagated inbound from Envoy API Gateway and outbound over HTTP.

**Base HTTP server spans** are created automatically by `gincommon.TracingMiddleware` (part of `ObservabilityMiddlewares`). Each incoming HTTP request produces a root span named after its route; the OTel trace ID is stored in the Gin context under the key `trace_id` and echoed on the response as `X-Trace-ID`. OTLP/gRPC export is initialized via `gincommon.InitTracingFromEnv()` in `main.go`.

The service adds the following **additional child spans** on top of the gincommon baseline:

#### 6.2.1 Critical Trace Spans

1. **`HTTP POST /workflows/:id/versions/:version_id/publish` (Root Span)**:
   - Captures the entire publish request lifecycle.
   - Traces identity verification, context extraction, and structural diff checks.
2. **`BPMN_Compilation` (Child Span)**:
   - Measures raw XML parsing, graph traversal, split-join pairing, and JSON DSL generation.
3. **`DB_Publish_Transaction` (Child Span)**:
   - Measures the serializable publish transaction and the workflow and version schema writes.

#### 6.2.2 Context Propagation

Distributed tracing context is propagated across network boundaries as follows:

1. **Outbound HTTP Calls**: For outbound HTTP requests (such as calling the Org & Membership Service `GET /api/v1/internal/tenants/:t/members/:u/eligibility`), the client uses a transport that starts a client span with the platform tracing library and injects its W3C context into the `traceparent` header. Every outbound client (Org & Membership, the Execution Service, OpenBao) shares one construction: that transport, a 1 MiB cap on a decoded response body, a 1 KiB cap on an error body kept for logging, and one `platform_dependency_request_seconds` observation per call by `dependency` (`membership`, `execution`, `openbao`), `operation` and `outcome`.
2. **Inbound Internal Calls**: The internal routes (§3.4) run behind the same `gincommon.TracingMiddleware`, which extracts the W3C `traceparent` header, so a compiled-plan read joins the Execution Service's span for the call.

### 6.3 Structured Logging and Auditing

The service implements structured logging in JSON format using **Zap** via the `pkg/logger` package from `platform-gincommon`. The logger is instantiated once in `main.go` via `logger.NewLogger(appEnv)` and passed to `gincommon.Config{Logger: log}`.

`gincommon.LoggingMiddleware` (part of `ObservabilityMiddlewares`) automatically emits a structured `http_request` log on every request completion. Sensitive fields are redacted by `service.Sanitize` before logging. Business-logic code uses the same Zap logger instance obtained from the config to emit additional log lines at the appropriate level.

#### 6.3.1 Correlated Context Fields

Every log statement within the request path automatically injects the following fields:

- `tenant_id`: Strict tenant isolation context.
- `user_id`: Identity of the performing administrator.
- `correlation_id` / `trace_id`: The distributed tracing reference.
- `workflow_id` & `version_id`: Target entity markers.

#### 6.3.2 Audit Log for Denied Actions & Security Events

To satisfy strict regulatory audit compliance and maintain debugging visibility, all denied operations, validation failures, or unauthorized access attempts are explicitly captured in structured security logs. These log events do not simply trigger silent HTTP error returns; they generate structured `TaskActionDenied` and `UnauthorizedAccessAttempt` warnings containing full audit lineage:

```json
{
  "level": "warn",
  "ts": "2026-05-18T16:40:00.123Z",
  "logger": "security.audit",
  "msg": "TaskActionDenied",
  "correlation_id": "c7a88192-3c22-4412-a128-665cd42c8888",
  "tenant_id": "7ca648b2-b432-4744-884c-35fd556a310c",
  "user_id": "4da18bde-7244-47ac-986c-665cd42caaaa",
  "action": "PUBLISH_WORKFLOW",
  "target_workflow_id": "8bb759c8-cd99-4aac-bfcc-448dd66fffff",
  "reason": "TOPOLOGICAL_DIVERGENCE",
  "details": {
    "force_publish_structural": false,
    "divergent_step_index": 2,
    "validation_error": "Structural elements have diverged. Draft contains new parallel splits not present in published template."
  }
}
```

This structured security logging ensures that compliance teams can trace exactly who attempted an operation, when they attempted it, what boundaries were violated, and the technical rationale for the system rejection.

---

## 7. Eventing & Integration

This service publishes no events. It has no transactional outbox, relay worker, SNS publisher or Glue schema registry client. Inbound events arrive over HTTP (§7.4).

### 7.1 No Outbox

Nothing in the service writes an event inside a transaction, so there is no outbox table, no relay and no dead-letter table. A future outbound event designs its contract and names a consumer first, and brings its own outbox, relay and schema registry client in the same change.

### 7.2 Event Payload Schemas

The Definition Service emits **no outbound event** today (§10.7). None of its state-changing operations require one:

- **Archive** — the archive guard (the active-instances read, §3.4.2) ensures no instances are running before archive completes. No downstream consumer starts new instances on an archived key; if a stale client attempts it, the compiled-plan read returns `status=ARCHIVED` and the caller rejects. No proactive push is required.
- **Eligibility invalidation** — handled by a direct internal HTTP call from Definition to Execution (pause-tasks, §3.4.2). Execution pauses the instances that hold the user's tasks, found by `user_id` (and by the revoked department for a department revocation) from its own runtime data — no SNS fan-out or separate SQS subscription is needed on the Execution side. See §7.4.2 step 5.
- **Clone** — a clone creates a DRAFT. No downstream service has anything to do with a DRAFT.
- **Publish / Promote** — emit no event (§10.7).

`api/asyncapi.yaml` documents the four inbound messages.

### 7.3 Decoupled Service Integrations

This service has no outbound event and therefore no downstream consumers today (§7.2). Execution Service reads a compiled plan from this service when it starts an instance and keeps no `workflow_key → version_id` mapping (a workflow's key never reaches it); archive is guarded directly by the synchronous active-instances read (§3.3.8), and eligibility invalidation is delivered by a direct pause-tasks call (§7.4.2 step 5) — none of these depend on an outbound event from this service. Whether Audit & Compliance or Notification need a replacement signal for publish/promote is an open product question, not resolved here; structured logs (§8.5) are the audit trail for these operations regardless.

### 7.4 Inbound Event Ingest (`POST /api/v1/internal/events`)

The Definition Service does **not** consume SQS directly. The shared workflow-events consumer subscribes to `membership-workflow-q` (itself subscribed to the `iam-membership-events` SNS topic) and forwards each envelope to the Definition Service's internal HTTP endpoint `POST /api/v1/internal/events`, which applies the invalidation logic described in §7.4.2.

#### 7.4.1 Transport & Delivery Contract

The queue topology (`membership-workflow-q`, its `membership-workflow-q-dlq` DLQ, visibility timeout `30s`, max receive count `5`) is owned by the **shared consumer's** infrastructure, not the Definition Service. Between the consumer and this endpoint:

- The consumer POSTs the full `events.Envelope[json.RawMessage]` (carrying `id`, `type`, `tenant_id`, `data`) to `/api/v1/internal/events`.
- The endpoint is on an **internal route group** (the system caller identity check, mutual TLS and the `events` rule of the authorization policy, §3.4), **not** the gateway-authenticated public API. It is never exposed through the Envoy gateway.
- **Unknown types are acknowledged with `200` and ignored.** The decode order is that of §3.3.17; an unknown type's payload is never decoded, so a payload the service could not read, a registry-framed one included, is acknowledged and not redelivered. A producer adding an event type this service has no handler for never breaks delivery. A type the service handles that reaches the dispatch with no case answers `500 INTERNAL_ERROR` (§3.3.17).
- **Schema-registry payloads.** A producer that encodes through a schema registry (IAM's Org & Membership does when a registry is configured) puts a `dataschema` on the envelope and a base64 string of the registry-framed JSON in `data`. The endpoint decodes that frame with the platform library's decode-only Glue codec, which needs no registry access, before it reads the payload of a type it handles. For such a type, a payload that is not a base64 string, an unreadable frame, a compressed frame and a non-JSON frame each answer `502 EVENT_DECODE_FAILED`, counted with the result `decode_failed`. An envelope without `dataschema` is read as plain JSON, as before.
- **Retry contract**: `2xx` marks the message handled; `400`, `413` and `422` (malformed request) are permanent, and the consumer routes the message to its DLQ after one delivery; every other failure, `5xx`, timeouts and `401`, `403`, `404`, `408` and `429` included, is redelivered with backoff and dead-lettered after the consumer's receive threshold. A `502` is retried and is not a malformed event, as in the Execution Service's ingest.
- **Consumer behaviour.** The acknowledgement rule (a message is deleted only after every target it was routed to answers `2xx`), the receive threshold, the dead-letter alert and the consumer's receive-health check are specified in the Workflow Events Consumer LLD §4 and §7. A type absent from the consumer's routes is sent to every target (Workflow Events Consumer LLD §3.2), and this endpoint acknowledges and ignores a type it has no handler for, so an event type that no route names yet reaches this service and is dropped without a retry.

#### 7.4.2 Handling `DepartmentMembershipRevoked` Event

- **Event Type**: `DepartmentMembershipRevoked`
- **JSON Payload Schema**:

  ```json
  {
    "id": "f0a11222-3844-42bc-938b-665cd42c9999",
    "type": "DepartmentMembershipRevoked",
    "time": "2026-05-25T13:51:06.000Z",
    "tenant_id": "7ca648b2-b432-4744-884c-35fd556a310c",
    "data": {
      "user_id": "3fa18cde-7244-47ac-986c-665cd42caaaa",
      "department_id": "0198c0a2-5b1e-7c3d-8a11-2f4e6d9b7a10"
    }
  }
  ```

  > **`department_id` format**: The department's UUID, the `dept_id` of the lane it names. A value that is not a UUID is answered `400 Bad Request` and is not retried, since a redelivery would fail the same way.

- **AsyncAPI documentation**: also documented as a `receive` operation in `api/asyncapi.yaml` (messages `DepartmentMembershipRevoked` and `MembershipRevoked`, schemas `DepartmentMembershipRevokedInbound` and `MembershipRevokedInbound`) — non-`Payload`-suffixed so `schema-gov`'s extractor skips it, since this event is owned/registered by the Org & Membership service, not Definition. Mirrors `execution_service`'s own convention for its inbound events.

- **What and How Happens** (executed by the `POST /api/v1/internal/events` handler after dispatching on `env.Type`):

  1. **Set Tenant Context**: The handler injects the RLS GUC from the envelope `tenant_id` via `pgcommon.WithGUCSet` (`SET LOCAL app.tenant_id = :tenant_id`) — the manual-injection pattern every internal route uses (§3.4, §14), since this is a service-to-service call without gateway identity headers.

  2. **Find Affected Versions**: Read the revoked user's assignee rows, ordered so the invalidation payload is deterministic across a redelivery (§2.3.1):

     ```sql
     SELECT id, tenant_id, workflow_version_id, node_key, user_id, department_id, role, created_at
     FROM workflow_node_assignee
     WHERE tenant_id = :tenant_id AND user_id = :user_id
     ORDER BY workflow_version_id, node_key;
     ```

     The department narrowing is applied in the service, not the query: the tenant-level handler (§7.4.5) shares this read and passes no department.

  3. **Invalidate Versions**: For each identified `workflow_version_id` of a draft or published version (a draft is included because a draft published later would carry an ineligible assignee; an archived version is left unchanged, because it can no longer start an instance or be published):

     - Set `is_valid = false` on `workflow_version`.
     - Add one structured error object per affected node to the version's `validation_errors_json`, after the stored entries and without repeating one:

        ```json
        {
          "node_id": :node_key,
          "error": "Default assignee is no longer eligible: Department membership revoked"
        }
        ```

     A version that no longer exists when read is skipped and the event continues. Any other failure to read or write a version stops the event with `500` before tasks are paused, so the consumer redelivers and the handlers converge on the same state (§2.3.1). Each version is invalidated in its own write, with no transaction across versions; a failed write stops the event the same way, and the redelivery repeats the writes already made without changing the outcome.

  4. **Notify Execution Service**: After the invalidations are written, call the pause-tasks endpoint of the Execution Service's internal API (§3.4.2) with the tenant, the user and the revoked department's id. Execution queries its own runtime task records for the active assignments of the revoked user in that department and pauses the instances that hold them, so the user's tasks in other departments are not paused for this event. This is a synchronous call with retries (3 attempts, bounded backoff); if Execution is unreachable after retries, the handler returns `5xx` so the shared consumer retries the full event and Execution is notified on the next attempt. **Why a direct call instead of SNS:** avoids requiring Execution to maintain a separate SQS subscription to `wf.template.events`; Execution targets by `user_id` (runtime assignment data it owns) rather than `version_id` (a template-design-time concept), so the derived event carried no useful extra information.

  5. **User Deletion Safety Net Handling**: When a user is deleted from the platform, the Org & Membership Service automatically revokes all of their department memberships, emitting individual `DepartmentMembershipRevoked` events. As a result, the Definition Service does not need to consume `UserDeleted` events directly; any template containing the deleted user as a default assignee will be transitively invalidated via the membership revocation flow.

  6. **Impact on Running Instances (Execution Service cross-reference)**: Step 4 instructs Execution to pause the instances that hold the revoked user's active task assignments in the revoked department. Execution uses `user_id` to locate affected tasks in its own runtime store — this is more precise than a version-scoped pause, which would over-pause tasks that had already been reassigned to a different user. An admin must use `POST /tasks/{id}/reassign` on the Execution Service to assign a new eligible user and unblock paused tasks. See Execution Service LLD §4.5 (Task Assignee Lifecycle) for the full reassignment flow.

  7. **Admin Recovery Path**: To restore the ability to start new instances:
     1. Admin creates a new draft from the invalidated version (inheriting the BPMN XML).
     2. Admin updates the default assignee in the BPMN XML to a new eligible user.
     3. Admin publishes the new version — this triggers a fresh eligibility check and creates new `workflow_node_assignee` rows (publish itself emits no event, §7.2).
     4. Running instances on the old (invalidated) version are **not migrated**. They continue with their runtime-reassigned users until completion. Only new instances use the new version.

### 7.4.3 Default Assignee Change Flows

The Definition Service is exclusively responsible for **template-level default assignees** — the `default_assignees` values baked into published versions. There are two distinct paths through which a default assignment can be changed or invalidated at this layer.

#### Flow A: Manual Admin Update (New Version Publish)

This is the standard path when an admin intentionally wants to change who gets assigned by default on future instances.

1. Admin creates a new draft from the existing published version (inheriting the BPMN XML).
2. Admin updates the `candidateUsers` in `<zeebe:assignmentDefinition>` for the relevant node in the BPMN XML.
3. Admin calls `POST /workflows/:id/versions/:versionId/publish`.
4. The publish handler validates the new assignee's eligibility via `GET /api/v1/internal/tenants/:t/members/:u/eligibility?department_id=:dept&required_level=:level` on the Org & Membership Service.
5. On success, the new `compiled_plan_json` is written and new rows are inserted into `workflow_node_assignee` in the same transaction. No event is emitted (§7.2, §10.7).

**Scope**: affects only **new** workflow instances started from this point forward. All running instances retain the `assignee_user_id` that was resolved when they were started — they are never retroactively re-pointed.

#### Flow B: Membership Revocation Event (`DepartmentMembershipRevoked`)

This is the automated path triggered when an assignee loses their department membership via an IAM event. The full processing steps are documented in §7.4.2. In summary:

1. The shared workflow-events consumer receives the event from `membership-workflow-q` and forwards it to `POST /api/v1/internal/events`; the handler queries `workflow_node_assignee` to find the draft and published versions referencing the revoked user.
2. Affected versions are marked `is_valid = false` with a structured validation error appended to `validation_errors_json`.
3. Definition calls `ExecutionClient.PauseUserTasks(tenantID, userID)` — Execution pauses active task assignments for that user from its own runtime data.

4. The admin recovery path is identical to Flow A: create a new draft, assign an eligible user, publish.

#### Out of Scope for the Definition Service — Runtime Reassignment

The following IAM events affect **live task assignments on running instances**. These events are not consumed by the Definition Service. They reach the Execution Service through `event_consumer`, which polls `membership-workflow-q`, `user-wf-q` and `delegation-workflow-q`:

| Event | Source | Runtime Effect |
| --- | --- | --- |
| `UserAvailabilityChanged` | User Profile | Pauses the user's instances on out-of-office and resumes them on available; a delegation, not this event, reroutes work |
| `DelegationStarted` / `DelegationEnded` | Delegation Service, topic `iam.delegation.events` | Temporarily reassigns pending activities to the delegate and back |
| `UserDeleted` | User Profile | Vacates the user's active assignments in Execution, per assignment, as a safety net |

`TenderAssigneeOverridden` reaches no consumer in the Workflow Engine. The Execution Service applies an assignee override synchronously through its own node-override endpoint, so `event_consumer`'s routing table declares the type with an empty target list, dropping it rather than letting it fall through to the broadcast default. Its consumers elsewhere on the platform are Audit and Notification (`event_consumer`'s routing table records this). The event is owned by IAM's Org & Membership service and published on `iam-membership-events` (confirmed with IAM's Tender question set, item 17).

Runtime reassignment flows — including the `POST /tasks/{id}/reassign` admin endpoint, the `AssigneeOverrideSignal` to Temporal, and the `workflow_task_assignment` audit trail — will be documented in the Execution Service LLD §4.5 (Task Assignee Lifecycle).

#### 7.4.4 Tenant Offboarding Events

The Definition Service consumes two tenant lifecycle events for the purge ledger: `TenantMembershipsPurged`, and `TenantStateChanged`. `event_consumer`'s routing table sends both to this service and to the Execution Service. `TenantMembershipsPurged`, and `TenantStateChanged` whose status is `offboarded`, record the tenant for the template purge (§7.4.6); recording is idempotent, a redelivery keeps the first recorded dates. `TenantStateChanged` with any other status means the tenant is back: it records the return time on the tenant's ledger row (creating the row when none exists) unless the recorded offboarding or return is newer. An offboarding is recorded only when it is newer than the last recorded return, so a redelivered or late offboarding never brings a returned tenant back into the purge. Both handlers meet the rule in Appendix E without a dedup registry. Any other tenant-lifecycle type is acknowledged and ignored by the unknown-type default (§7.4.1). Because the Definition Service only handles design-time template compilation and version drafts, active tenant locks are enforced upstream at the API Gateway (which rejects incoming user requests for suspended tenants) and downstream in the Execution Service (which handles pausing in-flight Temporal workflow executions).

---

#### 7.4.5 Handling `MembershipRevoked` Event

- **Event Type**: `MembershipRevoked` — Org & Membership emits it unconditionally whenever a user is removed from a tenant. Its payload carries `user_id`, `tenant_id` and `actor_id` and no `department_id`: the removal is tenant-wide. Only `user_id` is read; the tenant comes from the envelope.
- **Effect**: every draft and published version in that tenant where the user is a default assignee is marked `is_valid=false` (an archived version is left unchanged), with no department filter, followed by the same pause-tasks call the department-scoped handler makes, without a department: Execution pauses every instance that holds a task of the user. `HandleDepartmentMembershipRevoked`'s department filter is optional for exactly this reason — the two events share one implementation, differing only in whether a department narrows the invalidation set.
- **Redelivery**: absorbed by the same handler-idempotency argument as `DepartmentMembershipRevoked` (§2.3.1) — this handler shares that one's implementation.
- **Why both handlers exist**: `DepartmentMembershipRevoked` is one department losing one member; `MembershipRevoked` is the user leaving the tenant entirely. A removal that emitted only the tenant-level event would otherwise leave every affected template valid and every live task assigned.

#### 7.4.6 Tenant Data Purge

An offboarded tenant's design-time data is kept for a retention period and then purged.

- **Recording.** An offboarding event (§7.4.4) records the tenant in `tenant_retention`: tenant id, the offboarding time, `credentials_purge_after` (the offboarding time plus the credential retention, 30 days by default) and `artifacts_purge_after` (plus the artifact retention, 7 years by default, the audit period of the approvals the workflows governed), each with its own completion mark (`credentials_purged_at`, `purged_at`), the time the tenant came back (`returned_at`), the failed attempts so far and the time of the next attempt, and the standard `record_version`, `created_at` and `updated_at`. A row for a tenant that came back without an offboarding on record holds only the return time. The table has no row-level security: like the connector alias registry it is operational bookkeeping read across tenants by the sweep.
- **Purge.** A sweep removes each part once its own period has passed, and the two parts are independent. Credentials: it destroys, through OpenBao's metadata endpoint, each secret path the connector registry defines for the tenant (`connectors/<tenant>/<connector type>/<field>`, a path with no secret being already gone), then sets `credentials_purged_at`; a failure leaves them due for the next run. Where no secrets store is configured (a development setup only), nothing is deleted and `credentials_purged_at` stays unset, so the step stays pending and a later run with a store deletes the secrets. Workflows: in batches, as the tenant under its own row-level security (no `BYPASSRLS` role is involved), it deletes the tenant's workflows (their versions and default assignees go with them), its own modules and module versions, and its own starter workflows, then sets `purged_at` only after a check finds nothing left for the tenant: a pass that deleted nothing can mean another replica took the rows, so it counts as a failure and the next run retries. A run that stops part-way resumes where it left off; a part already purged is ignored; the global catalog and other tenants are never touched.
- **A tenant that comes back.** A status change newer than the offboarding marks the row returned; a returned row is never due, and only an offboarding newer than the return records afresh (§7.4.4). Each batch of deletes runs in one transaction that first locks the ledger row at the version read and refuses if it changed or the tenant returned, and each credential delete checks the same before it runs, so a return recorded before a batch or a delete stops the purge there.
- **Failures and concurrency.** A run that fails for a tenant counts the attempt and sets the next one after the sweep interval doubled for each earlier failure, at most seven days. A real failure is recorded on the ledger row even when shutdown stops the same pass; the due list skips a tenant until its next attempt and orders the rest by due date, so tenants that keep failing never hold back the others. A part that completes clears the count, so a failure in the other part of the same run counts as the first. Every ledger write names the `record_version` it read, and a write or check that finds the row changed (marked returned, or moved on by another replica) stops that tenant for this run without counting a failure.
- **Not purged.** Compiled plans cached in Valkey expire by their own TTL; the Execution Service's instance history follows its own retention.
- **Configuration.** The credential retention, the artifact retention, the sweep interval and batch size are settings, offboarding is recorded whether or not the sweep runs, a retention of zero is refused, and the sweep can be switched off, so the compliance rule changes a value, not code. The purge batch size must be at least 1, and a smaller value stops startup. A batch of zero would delete nothing and look the same as a finished purge. A credential written under a field name the registry no longer defines is not found and stays in OpenBao.
- **Observability.** Deleted rows are counted per table (`workflow`, `workflow_module`, `workflow_template`), each table present at zero from startup when the sweep runs; a failed purge is counted, and a failure of the listing of the tenants due is counted as well; a pass stopped by shutdown is not a failure. The metric `workflow_definition_service_tenant_purge_failures_total` carries the help text "Tenant purge failures, a part of a purge or the listing of the tenants due, that are retried on the next sweep." The alert on failures looks back over the sweep interval plus two hours, so one failed run alerts until the next run has had time to succeed. The sweep interval is set in whole hours.

### 7.5 Contract with Execution Service (DSL Schema)

The Definition Service owns the compilation of the `compiled_plan_json` (DSL). This structure forms a strict API contract with the downstream Execution Service and Temporal Workers:

- **Stored shape**: publish always stores a `dsl.CompiledCollaboration`, the shape the Execution Service decodes. It is built by one compiler entry point, `CompileForPublish`, which also stamps `schema_version = dsl.CurrentSchemaVersion`. A BPMN with one root process becomes a collaboration of one plan, with `main_plan` set to that plan's name. The name is the process `name`, or its `id` when the process has none. Each called process, a library module version or a process in the same file, compiles once into its own plan beside it, named `<process_id>@v<version_number>` or by its process id. A BPMN with a `<bpmn:collaboration>` publishes its one runnable pool (§4.1.2, pools) in the same way, with its modules; outside parties' pools produce nothing.
- **Readers**: the structural-divergence check (§5.3) and the version diff (§3.3.14) compare the expanded main plan (`dsl.ExpandCalls`) of each stored collaboration. A version whose stored plan cannot be read, and a draft, which stores none, is compiled again from its BPMN with its structural rules only (`CompileDraft`), so a draft not yet publishable still compares: a draft against the library as it is now, any other version against the module versions in its `module_refs`. When the active version does not compile under the current rules, nothing proves the draft keeps its structure, so it counts as divergent (`STRUCTURAL_DIVERGENCE`, which `force_publish_structural` accepts); a failure to read it is returned as that failure. Assignee eligibility and `workflow_node_assignee` rows come from the expanded main plan, so a task inside a call has the node key `<call id>::<lane>/<task id>` and its call's department, as in the Execution Service. The node read (§3.3.12.2) reads the same expanded main plan; it reads only the stored plan, so a version whose stored plan cannot be read is an internal error there.

- **Backward Compatibility**: The DSL schema is strictly additive. No existing keys (e.g., `sequential`, `parallel`, `subworkflow`) can be removed or renamed without a major version upgrade of the Execution Service workers.
- **Runtime Interpretation**: The Definition Service provides the *structure*. It does not evaluate runtime conditions (e.g. `condition_expression` on exclusive gateways). The Execution Service is exclusively responsible for interpreting these conditions using runtime instance data payload.

---

## 8. Security

This section consolidates all security controls enforced by the Definition Service. Controls are split into three layers: transport, application, and data.

### 8.1 Transport Security

- **mTLS between all pods**: Enforced by Envoy service mesh. No service can be called without a valid client certificate; the Definition Service trusts that headers were injected by Envoy and cannot be spoofed by arbitrary callers.
- **TLS termination**: All external traffic terminates at the Envoy API Gateway. The service never directly handles raw TLS.
- **Route-level gateway policy**: a route-level Envoy Gateway `SecurityPolicy` (CORS) merges with the gateway-level policy (`mergeType: StrategicMerge`, Envoy Gateway 1.8 or later), so the gateway's JWT validation and authorisation filter keep running on this service's routes. Without the merge the most specific policy replaces the gateway's, and the identity headers, `x-plan` included, would reach the service unwritten by the filter.
- **Calls to the identity subsystem**: the service runs in `workflow-app` inside the mesh with mTLS, because Org & Membership and Catalog admit it by its mesh identity (namespace `workflow-app`, ServiceAccount `workflow-definition-service`) and by a NetworkPolicy keyed on that namespace and its pod label. Its own NetworkPolicy allows egress to Org & Membership (namespace `iam`, port 8080) and Catalog (namespace `iam`, port 8081) only. With the Entitlements address set, egress to the Commercial service in namespace `commercial` is allowed as well, and that service admits this one by the same mesh identity.
- **Internal route authorization**: the mesh authorization policy admits each internal route group for its own callers (§3.4). It needs the sidecar and mutual TLS of the first bullet; a caller without a mesh identity is refused on the internal paths.
- **Header validation**: Every public endpoint requires `x-tenant-id` and `x-user-id`; mutating endpoints also require `x-tenant-roles` (§3.1). The headers read and not read are listed in §3.1. _Note: `traceparent` is proxied by Envoy from upstream; if not present, tracecontext is generated at the boundary via OpenTelemetry (OTel) HTTP middleware.

### 8.2 Authentication & Authorisation

- **Identity**: Authentication is handled entirely upstream by Keycloak + the ext_authz service. The Definition Service does not validate JWTs; it trusts the injected headers. A request whose `x-user-id` or `x-tenant-id` fails the identity checks of §3.1 receives `401 Unauthorized` before the handler is reached.
- **Tenant context propagation**: the validated headers become the request's verified identity (tenant id, user id and roles). Every handler reads that identity and never parses the identity headers itself; the tenant id sets the row-level security scope of every database call.
- **Role enforcement**: Every mutating endpoint (`POST`, `PUT`, `PATCH`, `DELETE`) checks the `x-tenant-roles` header before doing any work and rejects callers whose roles do not include `tenant_admin` or `tenant_owner` with `403 Forbidden`; writes to the global catalogue also require `platform_operator`. Read endpoints (`GET`) require a valid `x-tenant-id` and `x-user-id` and no role (§3.1).
- **Department/role header**: `x-departments` carries the caller's department memberships as comma-separated `<department-uuid>:<role>` pairs. §3.1 lists the headers the service reads and those it does not. The Execution Service reads it for task and instance visibility (`execution_service.md` §9.2).
- **Audit of credential and alias writes**: a credential write or revoke logs one Info line with the tenant, the user, the connector type, the field name and the trace id, and an alias write, or the delete of an alias that existed, logs the alias and the trace id (deleting an alias that does not exist writes no audit line). No line carries a credential value. A vault that refuses this service's own token is reported as `503`, since the caller's login is not at fault, and the vault's error body is logged only up to 1 KiB.
- **Tenant boundary**: Every database query sets the `app.tenant_id` GUC via `pgcommon.WithGUCSet` before any DB access. The `tenant_id` is always sourced from the validated `x-tenant-id` gateway header — never from the request body. This prevents callers from self-selecting a different tenant's data. Cross-tenant data access is impossible regardless of application-layer checks because RLS enforces it at the DB layer.
- **Connection Role Restrictions**:
  - **The API, internal routes included,** connects to PostgreSQL using a dedicated application role (e.g. `definition_svc_app`) that has `BYPASSRLS=false` explicitly set. This role cannot bypass row-level security, ensuring that missing `app.tenant_id` configurations result in no rows returned rather than cross-tenant leaks.
  - **Global-catalog writes** (`scope=global`, §10.16) connect through `SYSTEM_DATABASE_URL`, a separate system role with `BYPASSRLS=true`; no other process bypasses RLS.

#### Trust Boundary

The service trusts `x-*` identity headers because mTLS in the service mesh guarantees they originate from Envoy after `jwt_authn` validates the Bearer token and `ext_authz` injects the enriched headers. The service performs no JWT validation itself — that responsibility sits entirely upstream. `RequireAuth` (from `gincommon.ProtectedMiddlewares`) rejects any request whose `x-user-id` or `x-tenant-id` header is missing, empty, longer than 256 bytes, or contains control characters, returning `401 Unauthorized` before the handler is reached. Requests that pass `RequireAuth` are therefore guaranteed to carry a Keycloak-validated identity; the service treats them as trusted.

Internal routes are further isolated. The gateway routes only the public path prefixes, never `/api/v1/internal`; the authorization policy admits each route group for its own callers and a Kubernetes `NetworkPolicy` admits only the named caller pods (§3.4); and every internal route requires the system caller identity (§3.4). They receive no gateway-injected headers: each handler takes `tenant_id` from its request (the query, or the forwarded envelope) and calls `pgcommon.WithGUCSet` directly to set the RLS GUC (design decision 14, §14).

### 8.3 Input Validation & XML Security

All BPMN uploads pass through a hardening pipeline before any parsing occurs (cross-reference §4.1.5):

- **Size cap**: 10 MiB (10,485,760 bytes), enforced when a handler reads the body. A larger body is refused with `413 PAYLOAD_TOO_LARGE` (§3.1).
- **XXE prevention**: The XML decoder runs with external entity resolution disabled. The service does not follow `DOCTYPE` declarations or `SYSTEM` entity references.
- **XML bomb guard**: A custom `TokenReader` wrapper counts XML tokens and aborts if the count exceeds 1,000,000.
- **Element allowlist**: Only elements in §4.1.2 are accepted. All other BPMN elements are rejected with a structured 422 error.
- **Zeebe property validation**: All five Zeebe properties are validated for type, value range, and cross-referential consistency before compilation proceeds.

### 8.4 Data Security

- **No plaintext secrets**: Database credentials and the internal API tokens are injected via AWS Secrets Manager at pod startup. They are never in environment variables in plaintext.
- **BPMN XML at rest**: Stored in `workflow_version.bpmn_xml` (TEXT). No field-level encryption is applied; the column is protected by RLS and database-level encryption at rest (AWS RDS encryption).
- **Compiled DSL**: Stored as JSONB in `workflow_version.compiled_plan_json`. Same protections as above.

### 8.5 Audit Trail

All state-changing operations (create, publish, archive, discard, clone, promote) write a structured log entry at `INFO` level with the following fields: `tenant_id`, `user_id`, `workflow_id`, `version_id`, `action`, `timestamp`, `trace_id`. These fields are indexed and queryable (cross-reference §6.3.2). Structured logs are the sole audit trail for every state-changing operation (§7.2, §10.7), the same as archive already relies on.

### 8.6 PII and Data Classification

The Definition Service stores **no PII**. All user references are stored as opaque UUIDs (`created_by_user_id`, `workflow_node_assignee.user_id`). No display names, email addresses, phone numbers, or any other personal data are stored or cached. As a result:

- GDPR soft-delete and field-scrubbing obligations do not apply to this service.
- Logs and audit trails reference `user_id` (UUID) only. The User Profile Service is the authoritative store for resolving UUIDs to display names.

If a future change introduces a cached display name or any other personal field, this section must be revisited and GDPR obligations assessed before merging.

### 8.7 PgBouncer & Connection Pools

To ensure optimal connection management, the service connects to PostgreSQL through PgBouncer.

- **Pool Size**: The connection pool is strictly capped at **10 connections** for the service instance, aligning with the target specified in HLD §7.1.
- **Role Isolation & Configuration**:
  - **API Handler Role**: Connects using a role lacking the `BYPASSRLS` attribute. Session variables are set dynamically using `SET LOCAL app.tenant_id = :tenant_id` at transaction initialization.
  - **System Role**: The global-catalog pool (`SYSTEM_DATABASE_URL`, §10.16) connects using a database role with `BYPASSRLS = true`, for `scope=global` writes only.
- **PgBouncer Pool Mapping**: PgBouncer is configured in Transaction Mode to allow sharing server connections, ensuring efficient scalability of connection slots.

---

## 9. Non-Functional Requirements

### 9.1 Performance Targets

- **BPMN upload & parse**: p99 ≤ 300 ms for files up to 10 MiB on a `t3.medium` equivalent instance.
- **Every endpoint's p99 target is the one in §9.3.** That table is binding; this section repeats none of its numbers.
- **The shipped latency alerts are service-wide guards**, not the per-endpoint targets: a warning when the p99 of all requests stays above 2 s for ten minutes, a critical alert above 25 s for five minutes. A regression against a single endpoint's target is read from `platform_http_request_duration_seconds`.

### 9.2 Dependency Failure Matrix

| Dependency | Failure mode | Service behaviour | Data loss risk |
| --- | --- | --- | --- |
| **PostgreSQL** | Down / unreachable | Connection failures, exhausted connections, an administrator shutdown, a closed pool, a statement cancelled by `PG_STATEMENT_TIMEOUT`, a transaction that loses every serialization-conflict retry, and a request whose deadline passes or whose caller disconnects answer `503 UPSTREAM_UNAVAILABLE`, not `500`, so clients know to retry; an error that is both an outage and a not-found or validation failure answers `503`. The internal event ingest endpoint is the exception: it answers every processing failure with `500`, an unavailable database included (§3.3.17). `/readyz` fails → pod removed from load balancer rotation. | None — no write is acknowledged without a successful DB commit. |
| **Valkey (cache)** | Down / unreachable | Three effects: (1) compiled-plan cache miss falls through to Postgres transparently (no caller-visible impact); (2) idempotency middleware — cache miss → request passes through uncached (duplicate protection degraded, not lost); (3) draft-edit lock acquisition fails → handler returns `503`. `/readyz` stays `200` with `"cache":"degraded"` — the pod stays in rotation. | None for business data. Duplicate-mutation window open for the outage duration. |
| **Execution Service internal API** | Down / timeout | `ArchiveWorkflow` reads the workflow's active instances before archiving (§3.4.2). On timeout (default 5 s), the handler returns `503 UPSTREAM_UNAVAILABLE`. No archive proceeds. The workflow remains in its current state. | None. |
| **Inbound event ingest** (`POST /api/v1/internal/events`) | Definition pod down, or shared consumer down | The shared consumer holds `DepartmentMembershipRevoked` messages on `membership-workflow-q` (SQS retention: 14 days) and retries the HTTP POST until the Definition Service is healthy. On recovery, events are reprocessed; the handlers converge on the same state either way (§2.3.1). `is_valid` flags may be stale for the duration of the outage. | None — SQS retains the messages and the consumer retries. |
| **Org & Membership eligibility endpoint** | Down at publish time | Publish calls the membership eligibility check once for each distinct (user, department, role), at most eight at a time, and reports the first failure in plan order. A transport failure or a `5xx` is tried up to three times with a short backoff, and any other status is tried once. A timeout, an answer other than `200` (a `404` included), an answer without the `eligible` flag, or a `200` whose body cannot be read makes publish return `503 UPSTREAM_UNAVAILABLE`; an unavailable read is never read as an ineligible user. The draft is not promoted. | None. |

### 9.3 Service-Level Objectives

The following SLOs are the implementation targets for this service. They are referenced by alerting thresholds in §6.1.2.

#### Per-endpoint p99 latency

| Endpoint | p99 Target | Scenario |
| --- | --- | --- |
| `GET /workflows` (list) | 30 ms | Filtered DB query; no cache |
| `GET /workflows/:id` (single + version list) | 20 ms | DB read; no compiled-plan fetch |
| `GET /workflows/:id/draft`, `GET /versions/:id` | 20 ms | Valkey compiled-plan hit |
| `GET /workflows/:id/draft`, `GET /versions/:id` | 50 ms | Cache miss → DB fallback + back-fill |
| `PUT /draft`, `POST /discard`, `POST /promote`, `POST /clone` | 100 ms | Single transaction; promote and clone run serializable with retry (none of these emit an event, §7.2) |
| `POST /versions/:id/publish` | 500 ms | BPMN compile + assignee eligibility check + SERIALIZABLE tx |
| `POST /workflows/validate` | 300 ms | Stateless compile; no DB write |
| Internal compiled-plan read | 10 ms | Valkey hit |
| Internal compiled-plan read | 40 ms | Cache miss → DB read + back-fill |
| Availability | 99.9% monthly | Per HLD |

#### Cache targets

| Target | Value | Alert threshold |
| --- | --- | --- |
| Compiled-plan cache hit ratio (steady state) | ≥ 90% | Alert `workflow_definition_service_cache_misses_total / (workflow_definition_service_cache_hits_total + workflow_definition_service_cache_misses_total) > 0.1` sustained for 5 m |
| Valkey client timeouts | `VALKEY_DIAL_TIMEOUT` 2 s; `VALKEY_READ_TIMEOUT` and `VALKEY_WRITE_TIMEOUT` 1 s | Timeout treated as cache miss; falls through to Postgres (§1.9.1). |

---

## 10. Design Decisions

This section captures the key architectural and design decisions made for the Workflow Definition Service along with their technical rationales.

### 10.1 Single Draft Limitation per Workflow

- **Decision**: Enforce a strict database and logic constraint that a workflow definition can have at most one active workspace in `DRAFT` status at any given time.
- **Rationale**: Simplifies the state model and canvas editing interface. It forces a git-like branch-and-merge flow, preventing concurrent conflicts where multiple administrators override each other's work in separate draft branches for the same workflow.

### 10.2 ~~Transactional Outbox Pattern for Event Publishing~~ — Removed

- **Removed.** This decision adopted a transactional outbox with a background relay in place of direct SNS writes. The service publishes no events (§7.2, §10.7), so the outbox table, relay, SNS publisher and Glue codec are gone; an outbound event added later designs its own.

### 10.3 Row-Level Security (RLS) for Multi-Tenant Isolation

- **Decision**: Leverage native PostgreSQL Row-Level Security (RLS) driven by connection GUC settings (`app.tenant_id`) to enforce data isolation instead of relying solely on application-layer `WHERE tenant_id = ...` clauses.

- **Rationale**: Provides database-level defense-in-depth. RLS policies act as an absolute barrier at the database driver layer, ensuring that even if a developer makes a coding error (e.g., omitting a tenant filter in sqlc queries), the database will not leak data across tenants.

- **Required RLS policy properties** (see Appendix A for DDL):
  - `FORCE ROW LEVEL SECURITY` — prevents the table owner role from bypassing RLS.
  - `REVOKE ALL ON <table> FROM PUBLIC` — strips default PUBLIC privileges.
  - `USING (tenant_id = current_setting('app.tenant_id', true)::uuid)` — `missing_ok=true` returns NULL instead of raising an error when the GUC is unset, producing zero rows (fail-closed).
  - `WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid)` — constrains INSERTs and UPDATEs to the caller's tenant, not just reads.

- **Required integration test coverage** (three canonical cases in `test/integration/postgres/`):
  1. **Correct GUC**: query with `app.tenant_id = <tenant_A_id>` → rows for tenant A returned, tenant B rows invisible.
  2. **Wrong GUC**: query with `app.tenant_id = <tenant_B_id>` → zero rows for tenant A data (no error).
  3. **Missing GUC** (`missing_ok=true`): query without setting `app.tenant_id` → zero rows for any data (no error, fails closed).

### 10.4 Separation of Database Connection Roles (API vs. System)

- **Decision**: Force the API handlers to connect to PostgreSQL using a role configured with `BYPASSRLS=false`, while `scope=global` catalog writes (§10.16) use a system role configured with `BYPASSRLS=true`.

- **Rationale**: Adheres to the principle of least privilege. The API handler's database role is strictly isolated and can never bypass RLS, reducing the impact of potential API security vulnerabilities. Only the global-catalog writes, which have no single tenant, need to bypass RLS.

### 10.5 Stateless Guarded-Loop and Topological Validation

- **Decision**: Perform graph validation statelessly during parser/compiler execution rather than relying on runtime interpretation failures. Back-edges are classified via DFS, and Tarjan's SCC enumerates loops so each can be checked for a guarded exit; the forward graph (edges minus back-edges) must remain a DAG.

- **Rationale**: Fail-fast validation. Catching unguarded loops, disconnected nodes, and malformed gateways during parsing or draft save stages prevents invalid configurations from entering the system, ensuring runtime engines (the Execution Service and Temporal) never encounter unexecutable topologies. Guarded rework loops are permitted because they always retain a structural exit; runtime termination is additionally protected by the Execution Service's loop-iteration bound.

### 10.6 RLS Violation Logging via `rls_check_tenant()`

- **Decision**: Every tenant-scoped table forces row-level security with a policy that calls a `SECURITY DEFINER` function, `rls_check_tenant(row_tenant_id, table_name)`, or `rls_check_tenant_or_global(row_tenant_id, row_scope, table_name)` for the global-catalog tables. A row that fails the check is filtered, and a 1% sample of such rows is written to `rls_violation_log` with the violation type (`missing_or_invalid_guc` when the tenant GUC is absent or malformed, `cross_tenant_access` otherwise), the tenant GUC, the row's tenant, the table, the session role and the query.

- **Rationale**: PostgreSQL RLS has no native violation callback — a row that fails the `USING` clause is silently filtered, indistinguishable from an empty result set. Without the log, a misconfigured pool connection (GUC not set), a cross-tenant bug, or a deliberate probe produces no observable signal. The 1% sampling rate prevents log flooding under high-volume scans while still making systematic issues visible.

- **Export**: the service reads the log through the system pool every `RLS_VIOLATION_EXPORT_INTERVAL` and adds the new rows to `workflow_definition_service_rls_violations_total{violation_type}`; rows older than `RLS_VIOLATION_RETENTION` are deleted by the same loop. Rows present at startup are not counted. The system role holds `SELECT` and `DELETE` on the log. The exporter retries its first read until it succeeds, so a pod that started while the database was unavailable still exports. Each replica counts the rows it sees, so the alerts use `increase(...) > 0` and a sum across replicas overcounts; one replica prunes per tick, chosen by a transaction-scoped advisory lock. The policy functions read the caller's tenant through a regex-guarded helper that returns no tenant for an unset or malformed value, so no row check opens a subtransaction. §6.1.2 lists the alerts. See Appendix A for the DDL.

### 10.7 ~~`workflow.template.published` Reference-Only Payload~~ — Removed

- **Removed.** This decision fixed a payload-shape rule for the `workflow.template.published` SNS event — reference-only (`workflow_id`, `version_id`, `version_number`, `artifact_hash`), never embedding the compiled plan JSON, to stay under SNS's 256 KB message limit. That event has since been retired platform-wide: this service no longer builds or enqueues it from `Publish()`/`Promote()` (§5.1, §5.8, §7.2), and Execution Service's corresponding consumer, route, and schema are gone too (`execution_service.md` §6.1/§6.2, Appendix A.5 decision 19 — the cache-warm behavior the event existed to drive had itself already become redundant once Execution's cache-aside read was fixed to write through on a miss). With no event left to carry a payload, the reference-only-vs-embedded-plan question this decision answered no longer applies.
- **Numbering note**: this decision slot is left in place rather than renumbered, since decisions 10.8–10.17 are cited by number from other documents (`execution_service.md`, `workflow_connectors.md`, `workflow_management_service.md`) that this task does not touch — renumbering here would silently break those citations.

### 10.8 SERIALIZABLE Transactions — `RunInTxWithRetry`

- **Decision**: Every transaction that needs `SERIALIZABLE` isolation (publish, promote, workflow create, workflow archive, version clone, and the module create, publish and archive transactions) runs under `SERIALIZABLE` isolation and uses `pgcommon.RunInTxWithRetry` (or `RunInTxWithRetryOpts` with exponential backoff) to automatically retry on serialization failures (`SQLSTATE 40001`) and deadlocks (`SQLSTATE 40P01`).

- **Rationale**: `platform-pgcommon/v2` v2.0.1 includes `RunInTxWithRetry` and `RunInTxWithRetryOpts` in `retry.go` — both retry automatically on `40001`/`40P01`. The service layer uses the `Transactor` port (`internal/core/port/transactor.go`) which exposes `RunInTx` and `RunInTxWithRetry`. Every transaction that needs `SERIALIZABLE` isolation runs through the retrying transaction helper: publish, promote, workflow create, workflow archive, version clone, and the module create, publish and archive transactions. A serialization failure or deadlock is retried up to five attempts with exponential backoff. In practice, concurrent publishes on the same version are rare (only one DRAFT per workflow), but SERIALIZABLE failures are non-deterministic and should not surface as 500 errors to the caller. A transaction that loses every retry (five attempts) writes nothing and answers `503 UPSTREAM_UNAVAILABLE`, so the client retries later; it is never a `500`.

### 10.9 No Dedup Registry — Inbound Handlers Absorb Redelivery

- **Decision**: This service keeps no `processed_event` table. At-least-once delivery on `POST /api/v1/internal/events` is absorbed by handler idempotency (§2.3.1). The Execution Service, whose inbound surface includes types that are not idempotent by construction, carries the registry instead.

- **Rationale**: Both revocation types converge on the same terminal state (§2.3.1). `SetVersionInvalid` sets `is_valid` to `false` and adds the new errors to the stored list without repeating an entry, and no query sets `is_valid = true` on a PUBLISHED row, so a redelivery cannot undo an operator's recovery — recovery is a new version (§7.4.3 Flow A). The pause-tasks call signals only instances Execution reads as `RUNNING`. A registry would add a table, an index, a daily pruner and a write on the hot path of every inbound event to detect a duplicate whose only trace is a bumped `record_version` on a row no client edit path locks against.

- **Constraint this places on future work**: the property belongs to these two handlers, not to the endpoint. Adding an inbound type whose handler is not idempotent by construction means introducing the registry alongside it (Appendix E).

### 10.10 `workflow_node_assignee` — Single-Column FK, No Composite Tenant Guard

- **Decision**: `workflow_node_assignee.workflow_version_id` references `workflow_version(id)` with a single-column foreign key. There is no `(workflow_version_id, tenant_id)` composite FK.

- **Rationale**: PostgreSQL composite FKs require both columns to be in the referenced table's unique constraint. Adding `(id, tenant_id)` as a unique constraint on `workflow_version` purely to enable a composite FK on the child table is mechanical overhead with marginal benefit — tenant isolation is already enforced by RLS (`WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid)`). An `INSERT` into `workflow_node_assignee` with a mismatched `tenant_id` is blocked by the RLS `WITH CHECK` before it could reference a row belonging to another tenant. A composite FK would add a second guard, but the primary risk vector (a service-layer bug passing the wrong tenant_id) is already closed by RLS.

### 10.11 Optimistic Lock Token — `If-Match` Header or `record_version` Body Field

- **Decision**: Mutating endpoints that enforce optimistic concurrency accept the lock token via either the `If-Match: "<record_version>"` HTTP header or the `record_version` field in the JSON body. The header takes precedence if both are present. Consistent with `user_service.md` §9.1.

- **Rationale**: The `If-Match` header is the RFC 7232 standard for conditional updates and is idiomatic REST — it keeps the concurrency token out of the business payload and is compatible with HTTP caches and standards-compliant clients. Supporting both the header and the body field matches the user_service pattern and avoids breaking existing clients that pass the token in the body. The header is read before the body is bound; a plain or quoted integer overrides the body field, and any other value is ignored. A request that supplies neither is refused with `400 BAD_REQUEST` naming `record_version`, since an unconditional save loses another administrator's edit; a header value that is not an integer is ignored in favour of the body field.

### 10.12 ~~AWS Glue Schema Registry for Event Contracts~~ — Removed

- **Removed.** This decision adopted the Glue Schema Registry to encode outbound event payloads. The service publishes no events (§7.2), so it has no registry client; an outbound event added later chooses its own contract mechanism.

### 10.13 Scoped Tier-3 Amendment: `connector:`-Prefixed Service Tasks

- **Decision**: Allow `<bpmn:serviceTask>` to compile, but only when its `zeebe:taskDefinition type` carries a `connector:` prefix naming a connector the shared connector library implements (`workflow_connectors.md`). Every other `serviceTask` — any other `type`, or none — remains `REJECTED_ELEMENT`, unchanged. `scriptTask`/`businessRuleTask`/`transaction`/`adHocSubProcess` are untouched by this decision.

- **Rationale**: A small, fixed, developer-registered catalogue of automatic tasks (fetch-from-storage, LLM-verify, send-email, more later) needs a real BPMN element, not properties bolted onto `sendTask`/`receiveTask`, which were never designed to carry this meaning. `serviceTask` is the correct BPMN element for an automatic, non-human step; scoping the exception to a `connector:` prefix keeps the original Tier-3 rationale intact for what it was actually protecting against — arbitrary, end-user-authored scripts or business rules, which stay rejected. This is not a general reversal of the Tier-3 boundary, only a named, narrow hole in it. Camunda's own connector type identifiers and element templates are deliberately not adopted for this — their out-of-the-box connectors and engine require a paid Enterprise license for commercial/production use (`workflow_connectors.md` §7); this uses an original `connector:` naming convention and original template content instead.

### 10.14 Connector Registry Import Scope: `pkg/registry` vs `pkg/connectors`

- **Decision**: This service imports only `workflow-connectors`' `pkg/registry` package (connector type names, display metadata, JSON-schema-shaped input/output descriptions) for §4.1.3.3's compile-time `UNKNOWN_CONNECTOR_TYPE` check and for this service's own authoring-template generator (§10.15). It never imports `pkg/connectors` — the package holding the actual `Execute()` implementations and their AWS SDK / OpenAI client / DB driver dependencies.
- **Rationale**: This service's only real need is a name+schema lookup; pulling in every connector's runtime SDK dependency transitively for that would bloat this service's build/dependency graph and its blast radius for a lookup it could get from a package a fraction of the size. Full package layout in `workflow_connectors.md` §6.3.

### 10.15 Connector Authoring UI + Credential Custody Absorbed Into This Service

- **Decision**: This service owns the modeler-facing connector authoring experience end to end — serving the element-template form for each registered connector type (generated from `pkg/registry`, §10.14) and, at form-submission time, writing any provider credential (`storage`/`send-email`) to OpenBao and returning only the resulting secret path for the compiled task's `IOMapping` (`workflow_connectors.md` §4.3/§6.2). BE-for-UI, the service this responsibility would otherwise have belonged to, does not exist (`execution_service.md` Appendix A.2 #31); the module/starter library (§10.16) is likewise modeled into this service's own schema rather than a separate service's.
- **Credential lifecycle**: *write* is the authoring-form submission above. *Rotation* needs no separate operation — OpenBao KV-v2 versions on overwrite, so re-calling `WriteCredential` on the same path rotates the value, and the read side (`execution_service`'s `openbao.Reader`, at dispatch time) always resolves the latest version; no version is ever pinned. *Revocation* is `DELETE /api/v1/connectors/credentials/{connector_type}/{field_name}`, which calls OpenBao's **metadata** endpoint so every version is destroyed outright rather than soft-deleted. An OpenBao write succeeds on 200 or 204 and a revocation on 200, 204 or 404. Revoking a credential field that has no secret therefore answers `204`, as revoking one that exists does, and a client can repeat a revoke after a lost response. Any other status, or a transport failure, answers `503 UPSTREAM_UNAVAILABLE` with a generic detail and is not retried; OpenBao's own response text goes to the log only. There is deliberately **no** credential table in Postgres: a secret is addressed purely by its deterministic path, so there is no `created_at`/`rotated_at`/`expires_at` to drift out of sync with OpenBao's own. The consequence, tracked in `workflow_connectors.md` §9, is that nothing sweeps a secret whose owning connector task or workflow version is gone — cleanup is on-demand only, apart from the purge of a departed tenant's credentials (§7.4.6).
- **Path-injection control**: both `connector_type` and `field_name` are interpolated into the OpenBao path, so both are bounded before they touch it — `^[a-zA-Z0-9_-]+$`, a credential `field_name` of at most 128 characters (a longer one is `400 INVALID_INPUT`; the public API specification leaves the length out of the schema), plus a `registry.All()` membership check on `connector_type` against the closed set of real connector types. `execution_service` re-declares equivalent regexes independently on the read side rather than importing these, because there the path arrives inside untrusted event-payload data.
- **Alias `BaseURL` host allowlist**: a `rest-call` alias write is rejected unless the URL's host appears in `CONNECTOR_ALIAS_ALLOWED_HOSTS` — exact hosts, or a leading-dot suffix rule such as `.svc.cluster.local` — and unless its scheme is `http`/`https` with no embedded userinfo, query or fragment (the connector worker could never load one, so it is `400` at write time); a base URL may carry a path (`https://svc.internal/v2`), which is checked by the path rules below, otherwise `400`; an entry that names a port (`host:8443`) matches that port only, a URL without a port counting as the scheme's default (80 or 443), and an entry without a port matches any port. The alias name is 1 to 64 characters of `[a-zA-Z0-9_-]` and the timeout is at most 60 seconds. The path template starts with `/`, is at most 2048 bytes and holds no `#`. The base URL path and the path template share one check: in the plain form and percent-decoded up to three rounds, neither holds `..`, `@` or a backslash, so a double-encoded dot is refused; the plain form holds no whitespace or control character, and a base path holds none in any decoded form either (a template may carry `%20`); `//` is refused anywhere in a base path and only as a prefix in a template, because the connector library accepts `//` inside a template. A template is also refused for `"`, `<`, `>`, `^`, a backtick or `|`, with the placeholders `{name}` skipped for that rule; for an unterminated `{`; for a `%` in its path that does not start a valid escape; and for a query that holds `;` or cannot be parsed. The refusals of the last sentence are the ones the connector worker applies to every template at its start, so a stored template never stops alias loading. An alias method is one of `GET`, `POST`, `PUT`, `PATCH`, `DELETE`, `HEAD` or `OPTIONS`, matched without regard to letter case; any other method is refused with `400 INVALID_INPUT`. The method is stored as submitted, and the connector worker reads it in upper case. Host matching for the allowlist ignores letter case. Spaces around an allowlist entry are ignored and a blank entry is skipped, so a list of only blank entries admits no host. The check **fails closed**: an empty allowlist rejects every alias write, so an unconfigured deployment cannot silently accept any host. The chart's allowlist names the alias target namespace only, `.tender-app.svc.cluster.local` (the Tender Service and the LLM subsystem); a suffix covering the whole cluster would also admit the identity subsystem's services, which are never alias targets. The connector worker attaches the caller identity (`x-tenant-id`, `x-user-id`) and an alias-call token to whatever host an alias names, and the alias registry is org-wide with no RLS, so an outward-pointing alias hands that host the caller identity ("never a raw URL, always an internal service", `workflow_connectors.md` §6.4.4). Enforcement lives on this write path rather than in the connector library because the allowlist is deployment configuration and the library takes none.
- **Rationale**: Connector-authoring templates are fixed, code-generated catalogue metadata with no tenant-stored content of their own — not a new stored-entity type — so there's no data-ownership reason to keep them in a separate, undesigned service rather than the service that already owns design-time workflow authoring/compilation and already imports `pkg/registry` for a closely related compile-time check (§10.14). The module/starter library (§10.16) is modeled into this service's schema for the same reason. A workflow's calls resolve against the module store (§10.16, §3.3.18) at validate and publish.

### 10.16 Reusable Module & Starter-Workflow Library Absorbed Into This Service

- **Decision**: The "custom BPMN module"/"reusable authoring component" library, and a new "starter/predesigned workflow" library, are both modeled into this service's own schema (`workflow_module`/`workflow_module_version`/`workflow_template`, §2.1, Appendix A) rather than a separate service's database. Both support a `scope` dimension — `global` (platform-authored, `tenant_id NULL`, visible to every tenant) and `tenant` (that tenant's own saved-for-reuse content, RLS-scoped) — per an explicit product requirement that tenants can maintain their own reusable modules/starters alongside platform-provided ones. Global-row writes are gated by the `platform_operator` role at the handler layer (mirroring Org & Membership's identical pattern for its own global department catalog, OP-1) and go through the `BYPASSRLS` system-role connection (§10.4) — the ordinary RLS-bound API role's `WITH CHECK` clause structurally cannot write a `scope='global'` row (§2.1's RLS DDL).
- **Rationale**: This service already owns the entire versioned-BPMN-content lifecycle a module/starter library needs — draft → publish → version → clone (§3.3.10), `record_version` optimistic locking, RLS — and is the *only* consumer of module content, through `<bpmn:callActivity>` (§3.3.18). Colocating storage with its only consumer lets a workflow's calls resolve against it directly, and reuses infrastructure (this service's Postgres instance, already shared with Execution Service via separate schemas per §4.1/§5.1's database-per-service exception) instead of standing up a new deployable, database, and RLS/migration/CI surface for what is structurally more of the same kind of content this service already stores. A starter is deliberately **not** given the same DRAFT/PUBLISHED/ARCHIVED version history a module gets (§2.1) — "using" a starter is nothing more than submitting its `bpmn_xml` to the ordinary `POST /workflows` a hand-authored upload would use (§3.3.19), so it needs no lifecycle machinery of its own beyond simple CRUD.
- **Open item, not resolved by this decision:** if the intended UI for browsing this content turns out to be CMS-like (cross-tenant search, tagging, thumbnails, marketplace-style discovery) rather than "just another versioned BPMN entity," that product shape could still justify pulling this back into a dedicated service later. Not pre-built for here — see Appendix E.
- **Implementation note**: `scope=global` writes go through a dedicated second database pool (`SYSTEM_DATABASE_URL`), distinct from the primary pool the API uses (§1.7.1), gated at the handler layer by the `platform_operator` role check. The RLS policies on `workflow_module`/`workflow_module_version`/`workflow_template` use the same inline-policy style as every other table in this service (Appendix A). The `platform_operator` role/claim itself is provisional — no code confirms how a cross-tenant claim would reach `x-tenant-roles`, which is otherwise populated per-tenant (tracked in Appendix E).

### 10.17 BPMN Element Allowlist Sourced From `workflow-models`

- **Decision**: The BPMN element allowlist this service's compiler enforces (§4.1.2) is sourced from a new shared export in `workflow-models` (`pkg/enums.AllowedBPMNElements`) rather than being defined only as inline Go logic in this service's own `bpmn_compiler` package. `GET /bpmn/allowed-elements` (§3.3.20) serves the same list to the frontend for palette configuration. The list is served unfiltered, with every element the compiler accepts, structural and diagram-only elements included, and a client that builds a palette selects the palette elements from it.
- **Rationale**: `workflow-models` (`platform-workflow-models`) is the shared module whose stated purpose is keeping concepts like this in sync across Definition and Execution — it did not yet carry the element allowlist (verified: as of this decision it only exported `pkg/dsl`/`pkg/enums`/`pkg/events`, no element-allowlist content), which is a gap relative to that stated purpose, not evidence the allowlist belongs somewhere else. Sourcing both this service's own enforcement and the new discovery endpoint from one shared, versioned list removes any drift risk between "what the compiler actually accepts" and "what the modeler UI's palette claims is allowed," without needing a new HTTP round-trip between the two backend services. Client-side palette restriction remains UX only — §4.1.2's server-side 422 rejection is the actual enforcement boundary regardless of what this endpoint reports (§3.3.20).

---

## 11. Deployment, Scaling & DR

### 11.1 Deployment & Scaling Configuration

- **Namespace**: `workflow-app`
- **Container ports**: `8080` (HTTP — the public REST API, the internal API at `/api/v1/internal`, `/healthz`, `/readyz`) and `9091` (`/metrics`).
- **Container health check**: the binary accepts a `-healthcheck` argument for container health probes. It loads no configuration. It requests `/healthz` on `127.0.0.1` at `HTTP_PORT` (default `8080`) and exits 0 only when the answer is `200` within 3 seconds; any other outcome exits 1. The container image's health check runs it.
- **Replica Configuration**: Base deployment of 2 replicas to ensure high availability across availability zones.
- **Horizontal Pod Autoscaling (HPA)**:
  - Target CPU utilization: 70%
  - Target Memory utilization: 80%
- **Resource Limits**:
  - Request: CPU 250m, Memory 512Mi
  - Limit: CPU 500m, Memory 1024Mi
- **Mesh**: the namespace is in the Istio mesh with sidecar injection and mTLS (§8.1). The chart sets no `nameOverride` or `fullnameOverride`, so the pod label `app.kubernetes.io/name` and the ServiceAccount are both `workflow-definition-service`, the values the identity subsystem's policies name. The authorization policy holds one rule per internal route group (§3.4), and the chart's render guard refuses a disabled policy for `staging` and `prod` unless it is explicitly allowed.
- **Ingress NetworkPolicy**: the NetworkPolicy admits the ingress controller on the HTTP port, Prometheus on the metrics port, and the named caller pods of the internal API on the HTTP port (§3.4). A caller entry without a `namespaceSelector` matches pods of the release namespace; an entry with one matches pods of that namespace only, which is how the alias writer in `tender-app` is admitted. A chart test checks that every caller of every internal route group is admitted.
- **Deployment mechanism**: `deploy/helm/` (Helm chart) is the source of truth for the values above — do not let this section drift out of sync with the chart. Includes NetworkPolicy (with egress to Entitlements when it is the limit source), AuthorizationPolicy, ServiceMonitor, and PrometheusRule (domain alerts sourced from §6.1.2) alongside the Deployment/Service/HPA/PDB.
- **Migrations**: there is no auto-migration at server boot (`cmd/server/main.go` special-cases a `migrate` subcommand). The chart runs `/server migrate` as a `pre-install,pre-upgrade` Helm hook Job before the main Deployment rolls out, so every `helm upgrade --install` applies pending migrations first.
- **Release pipeline**: `release.yml`'s `deploy-gate` job runs `helm upgrade --install --wait --atomic`, verifies the deployed image digest against the signed/published digest, waits for rollout, and gates on a 2-minute Prometheus error-rate check (`platform_http_requests_total` 5xx ratio > 1%) — auto-rolling back via `helm rollback` on failure. A GitHub Release is only published if this gate passes.

### 11.2 Disaster Recovery Specifications

- **RTO (Recovery Time Objective)**: 15 minutes for Multi-AZ automatic failover; less than 1 hour for Cross-Region database recovery.
- **RPO (Recovery Point Objective)**: Less than 5 minutes for database backup transactions.
- **Database Backup & PITR**: RDS automated snapshots taken daily with a 30-day retention window, supporting Point-in-Time Recovery.

#### Per-Component DR Posture

##### Valkey (ElastiCache)

Valkey is a pure operational cache — it holds no primary data and contributes nothing to the RPO. The service uses it for three purposes (§1.9):

- Compiled plan cache_ (`wf:plan:<tenantID>:<versionID>`, 1 h TTL): On failover or cold-start, the cache is empty. The first compiled-plan read for each version triggers a DB fallback and repopulates the entry; subsequent calls are served from cache. No data is lost — the compiled plan is always re-derivable from `compiled_plan_json` in `workflow_version`.
- Idempotency keys_ (`idem:<tenantID>:<userID>:<method>:<path>:<key>`, 24 h TTL): A cache outage opens a window where duplicate HTTP mutations from the same `Idempotency-Key` may be re-applied. The window is bounded by the cache downtime. SQS-delivered events are unaffected: their redelivery safety is a property of the handlers themselves (§2.3.1), not of the cache.
- Draft-edit locks_ (`draft-lock:<tenantID>:<workflowID>`, 30 s TTL): The lock is taken for the duration of a save. While the cache is unreachable a draft save fails, since the lock cannot be taken; the `record_version` optimistic-lock check in Postgres remains the hard guarantee that only one of two saves commits. Readiness reports the cache as `degraded` while it is unreachable and stays ready.

ElastiCache Multi-AZ replication (with automatic failover) is the primary mitigation. RTO for the cache tier matches ElastiCache's automatic replica promotion, typically under 60 seconds.

##### No Stored Object URLs

`workflow_version.compiled_plan_json` is stored as JSONB directly in Postgres — there are no S3 presigned URL references embedded in any column. A region migration or cross-region recovery requires no rewrite of stored data; only the service configuration (`DATABASE_URL`, `VALKEY_ADDR`) needs updating.

---

## 12. Testing Strategy

All automated tests live under `test/` (black-box) or co-located `_test.go` files (white-box). The CI gate requires ≥ 95% unit coverage against business logic packages (see Makefile `COVER_EXCLUDE_PKG`). The `Iint` job covers repository adapters and integration scenarios with real containers; it runs in parallel with the unit-test gate on every PR.

| Layer | Approach | Key scenarios |
| --- | --- | --- |
| Unit — `core/service`, `core/domain` | Pure Go; ports mocked with GoMock (`make mock`) | BPMN sub-error codes fire on correct invalid input; plan quota enforcement (Starter 5, Pro 50, Enterprise unlimited — skips DB count); optimistic `record_version` conflict → `ErrDraftConcurrency` |
| Unit — BPMN compiler (`internal/bpmn_compiler`) | Pure Go; no DB or network | Every BPMN validation code fires; cycle detection (SCC); split/join gateway pairing; well-formed BPMN produces expected DSL shape; XXE entity and XML token bomb rejected; empty process → `NO_START_EVENT` |
| Unit — HTTP handlers (`test/unit/handler`) | Hand-rolled fakes; `gincommon.ProtectedMiddlewares` for request context | Each handler maps domain errors to correct HTTP status + RFC-9457 code; missing `x-tenant-id` → 401; non-admin role → 403; idempotency header absent → passes through; `record_version` absent on PUT /draft → 400 |
| Unit — inbound event handler (`test/unit/handler`) | Hand-rolled `fakeMembershipRevoker` + `fakeLogger` | `HandleDepartmentMembershipRevoked` marks affected versions `is_valid=false`; skips a version that no longer exists and stops the event on any other read error; a redelivered envelope reprocesses to the same result |
| Unit — outbound clients | `httptest.NewServer` | `ExecutionClient` reads active instances and pauses tasks, every request held to the copy of the Execution Service's spec (`test/contract`); `MembershipClient` returns eligibility; both return `ErrUpstreamUnavailable` on connection failure |
| Integration — repository (`test/integration/postgres`) | testcontainers real Postgres; `migrate.Runner` applied | RLS: cross-tenant read with foreign GUC returns zero rows; `WITH CHECK` rejects INSERT with foreign `tenant_id`; single-draft partial-unique index blocks second DRAFT row; `record_version` trigger increments on every UPDATE; `statusOrNotFound` returns correct sentinel (absent vs wrong-status) |
| Integration — idempotency middleware | Real Valkey container | Cache hit replays stored response; body-hash mismatch → 409 `IDEMPOTENCY_KEY_REPLAY`; absent header passes through transparently; nil cache passes through transparently |
| Integration — draft concurrency | testcontainers Postgres | Two concurrent PUT /draft with same `record_version` → one wins 200, one gets `DRAFT_CONCURRENCY` 409 |
| Contract — internal API | The real router (`test/contract`) | Every response of the compiled-plan, workflow and version-nodes reads is one `api/internal-openapi.yaml` declares; both documents are valid OpenAPI 3; `make contract-breaking` lists each breaking change against `main` as a warning to announce, and never fails on one, and `make contract-check` a copy whose callee breaks a route the caller uses |
| Event correctness | Unit (`core/service`) | No event is emitted by Publish, Promote, Clone, or Archive — this service has no outbound event of any kind (§7.2); the pause-tasks call made with the correct `tenantID`/`userID` on membership revocation |
| Security | Integration | DB role has `BYPASSRLS=false`; BPMN with XXE → 400 `INVALID_BPMN_XML`; BPMN token bomb → 400 `INVALID_BPMN_XML`; missing `x-tenant-id` → 401; cross-tenant GUC → zero rows; `RLSCrossTenantAccess` alert rule fires when counter increments |
| Smoke (post-deploy) | Scripted | `/healthz` 200; `/readyz` 200 with `db_utilization`; one `GET /workflows`; one internal compiled-plan read for a known PUBLISHED version |

### 12.1 CI Gates

| Gate | Job | Pass criterion |
| --- | --- | --- |
| Unit coverage | `validate-test` | ≥ 95% line coverage against `./internal/...` excluding `postgres/`, `postgres/db/`, `port/mocks/` |
| Unit tests | `validate-test` | All `./internal/...` and `./test/unit/...` tests pass with `-race` |
| Integration tests | `validate-test` | All `./test/integration/...` tests pass against a fresh testcontainers Postgres |
| RLS isolation | `validate-test` | Cross-tenant read returns zero rows; `WITH CHECK` rejects foreign `tenant_id` |
| Compatibility | `validate-test` | The Execution Service's compatibility suite passes against this checkout |
| Static checks | `validate-quality` | Format, tidy, vet, lint, contracts, chart, alert rules, vulnerabilities and the CHANGELOG entry |
| Dependencies | `validate-dependencies` | OWASP Dependency-Check finds nothing at CVSS 7 or above in `go.mod` |

---

## Appendix A: Database Migration Scripts

The database schema and policies are defined in SQL migration files using golang-migrate format (e.g., `db/migrations/0001_create_schema.up.sql`). Below is the combined DDL for all tables, constraints, indexes, and RLS policies.

```sql
CREATE TYPE workflow_version_status AS ENUM ('DRAFT', 'PUBLISHED', 'ARCHIVED');

-- Root table representing a unique workflow template type
CREATE TABLE workflow (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    created_by_user_id UUID NOT NULL,
    template_key VARCHAR(255) NOT NULL,
    name VARCHAR(255) NOT NULL,
    description TEXT,
    active_version_id UUID,
    record_version BIGINT NOT NULL DEFAULT 1 CHECK (record_version > 0),  -- optimistic-lock counter
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, template_key),
    UNIQUE (id, tenant_id)
);

ALTER TABLE workflow ADD CONSTRAINT fk_active_version
    FOREIGN KEY (active_version_id, tenant_id) REFERENCES workflow_version(id, tenant_id)
    ON DELETE SET NULL (active_version_id) DEFERRABLE INITIALLY DEFERRED;

-- Version table representing drafts and published immutable iterations
CREATE TABLE workflow_version (
    id UUID PRIMARY KEY,
    workflow_id UUID NOT NULL,
    tenant_id UUID NOT NULL,
    status workflow_version_status NOT NULL,
    bpmn_xml TEXT NOT NULL,
    compiled_plan_json JSONB,
    artifact_hash TEXT,
    version_number INT,   -- NULL on DRAFT rows; assigned atomically at publish time only
    published_at TIMESTAMPTZ,
    created_by_user_id UUID NOT NULL,
    is_valid BOOLEAN NOT NULL DEFAULT true,
    validation_errors_json JSONB,
    module_refs JSONB NOT NULL DEFAULT '[]',  -- library module versions resolved at publish (§3.3.18)
    record_version BIGINT NOT NULL DEFAULT 1 CHECK (record_version > 0),  -- monotonic optimistic-lock counter; incremented on every update
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),

    -- Drafts have no version number; only PUBLISHED/ARCHIVED rows must have one
    CONSTRAINT chk_version_number_on_publish
        CHECK (status = 'DRAFT' OR version_number IS NOT NULL),
    UNIQUE (id, tenant_id),
    FOREIGN KEY (workflow_id, tenant_id) REFERENCES workflow(id, tenant_id) ON DELETE CASCADE
);

-- Unique version numbers per workflow, only among published/archived rows
CREATE UNIQUE INDEX uq_workflow_version_published
    ON workflow_version(workflow_id, version_number)
    WHERE version_number IS NOT NULL;

-- Maps default user assignments of templates and drafts to support fast invalidation/reassignment lookup
CREATE TABLE workflow_node_assignee (
    id UUID PRIMARY KEY,
    tenant_id UUID NOT NULL,
    workflow_version_id UUID NOT NULL,
    node_key VARCHAR(255) NOT NULL,
    user_id UUID NOT NULL,
    department_id UUID NOT NULL,
    role VARCHAR(64) NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    FOREIGN KEY (workflow_version_id, tenant_id) REFERENCES workflow_version(id, tenant_id) ON DELETE CASCADE
);

-- Reusable BPMN modules (§3.3.18, §10.16). scope='global' rows are
-- platform-authored and have tenant_id NULL; scope='tenant' rows are
-- tenant-authored and RLS-scoped normally. A workflow's calls resolve against
-- these tables at validate and publish; the published version keeps a snapshot
-- (workflow_version.module_refs).
CREATE TYPE catalog_scope AS ENUM ('global', 'tenant');

CREATE TABLE workflow_module (
    id UUID PRIMARY KEY,
    tenant_id UUID,  -- NULL iff scope = 'global'
    scope catalog_scope NOT NULL,
    name VARCHAR(255) NOT NULL,
    description TEXT,
    process_id VARCHAR(255) NOT NULL,  -- fixed for every version; what a callActivity's calledElement names
    active_version_id UUID,
    created_by_user_id UUID,  -- NULL for platform-authored global modules
    record_version BIGINT NOT NULL DEFAULT 1 CHECK (record_version > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT chk_module_scope_tenant CHECK (
        (scope = 'global' AND tenant_id IS NULL) OR
        (scope = 'tenant' AND tenant_id IS NOT NULL)
    ),
    UNIQUE (id, tenant_id),
    UNIQUE (id, scope)
);

CREATE TABLE workflow_module_version (
    id UUID PRIMARY KEY,
    module_id UUID NOT NULL,
    tenant_id UUID,  -- denormalized from workflow_module, NULL iff scope = 'global'
    scope catalog_scope NOT NULL,
    status workflow_version_status NOT NULL,
    bpmn_xml TEXT NOT NULL,
    process_id VARCHAR(255) NOT NULL,  -- the bpmn:process id inside bpmn_xml; always its module's process_id
    version_number INT,  -- NULL on DRAFT rows, same convention as workflow_version
    is_valid BOOLEAN NOT NULL DEFAULT true,
    validation_errors_json JSONB,
    published_at TIMESTAMPTZ,
    created_by_user_id UUID,
    record_version BIGINT NOT NULL DEFAULT 1 CHECK (record_version > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT chk_module_version_number_on_publish
        CHECK (status = 'DRAFT' OR version_number IS NOT NULL),
    UNIQUE (id, tenant_id),
    FOREIGN KEY (module_id, tenant_id) REFERENCES workflow_module(id, tenant_id) ON DELETE CASCADE,
    FOREIGN KEY (module_id, scope) REFERENCES workflow_module(id, scope) ON DELETE CASCADE
);

ALTER TABLE workflow_module ADD CONSTRAINT fk_module_active_version
    FOREIGN KEY (active_version_id) REFERENCES workflow_module_version(id)
    ON DELETE SET NULL DEFERRABLE INITIALLY DEFERRED;

-- A module's process_id is unique within its scope; module create also checks
-- the other scope, since a tenant sees global modules.
CREATE UNIQUE INDEX uq_module_process_id_global ON workflow_module(process_id) WHERE scope = 'global';
CREATE UNIQUE INDEX uq_module_process_id_tenant ON workflow_module(tenant_id, process_id) WHERE scope = 'tenant';
CREATE INDEX idx_workflow_version_module_refs ON workflow_version USING gin (module_refs jsonb_path_ops);

CREATE UNIQUE INDEX uq_module_version_published
    ON workflow_module_version(module_id, version_number)
    WHERE version_number IS NOT NULL;

-- Starter workflows (§3.3.19, §10.16) — a point-in-time BPMN XML snapshot, not
-- versioned and not compiled by this service; "using" one is nothing more than
-- submitting its bpmn_xml to the ordinary POST /workflows a hand-authored
-- upload would use, so no lifecycle machinery beyond simple CRUD is needed here.
CREATE TABLE workflow_template (
    id UUID PRIMARY KEY,
    tenant_id UUID,  -- NULL iff scope = 'global'
    scope catalog_scope NOT NULL,
    name VARCHAR(255) NOT NULL,
    description TEXT,
    category VARCHAR(64),
    bpmn_xml TEXT NOT NULL,
    source_workflow_version_id UUID,  -- informational only; no FK — the content is copied, not linked, so a later edit to the source workflow never changes an already-created starter
    created_by_user_id UUID,
    record_version BIGINT NOT NULL DEFAULT 1 CHECK (record_version > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),

    CONSTRAINT chk_starter_scope_tenant CHECK (
        (scope = 'global' AND tenant_id IS NULL) OR
        (scope = 'tenant' AND tenant_id IS NOT NULL)
    )
);

-- BEFORE UPDATE Trigger: manages updated_at and increments record_version
-- The WHEN guard skips no-op updates (no WAL write, no spurious record_version bump)
CREATE OR REPLACE FUNCTION update_workflow_meta_column()
RETURNS TRIGGER AS $$
BEGIN
   NEW.updated_at = NOW();
   NEW.record_version = OLD.record_version + 1;
   RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION update_workflow_version_meta_column()
RETURNS TRIGGER AS $$
BEGIN
   NEW.updated_at = NOW();
   NEW.record_version = OLD.record_version + 1;
   RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER update_workflow_updated_at
BEFORE UPDATE ON workflow FOR EACH ROW
WHEN (OLD.* IS DISTINCT FROM NEW.*)
EXECUTE FUNCTION update_workflow_meta_column();

CREATE TRIGGER update_workflow_version_updated_at
BEFORE UPDATE ON workflow_version FOR EACH ROW
WHEN (OLD.* IS DISTINCT FROM NEW.*)
EXECUTE FUNCTION update_workflow_version_meta_column();

-- workflow_module and workflow_module_version were missing their own triggers
-- in this Appendix's first draft — without one, record_version/updated_at
-- would never move, breaking the optimistic-lock story those columns exist
-- for. As shipped, both reuse one shared function (identical body to the two
-- above) rather than adding two more near-duplicate per-table functions —
-- the two functions above predate this generalization and were left as-is.
CREATE OR REPLACE FUNCTION update_meta_columns()
RETURNS TRIGGER AS $$
BEGIN
   NEW.updated_at = NOW();
   NEW.record_version = OLD.record_version + 1;
   RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER update_workflow_module_updated_at
BEFORE UPDATE ON workflow_module FOR EACH ROW
WHEN (OLD.* IS DISTINCT FROM NEW.*)
EXECUTE FUNCTION update_meta_columns();

CREATE TRIGGER update_workflow_module_version_updated_at
BEFORE UPDATE ON workflow_module_version FOR EACH ROW
WHEN (OLD.* IS DISTINCT FROM NEW.*)
EXECUTE FUNCTION update_meta_columns();

-- PostgreSQL Row-Level Security (RLS) Policies
-- Notes:
--   FORCE ROW LEVEL SECURITY: prevents table owner from bypassing RLS
--   REVOKE ALL FROM PUBLIC:   strips default public access
--   current_setting(..., true): missing_ok=true — unset GUC returns NULL instead of raising ERROR (fail-closed)
--   WITH CHECK:               constrains INSERTs and UPDATEs, not only SELECTs and DELETEs

REVOKE ALL ON workflow FROM PUBLIC;
ALTER TABLE workflow ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON workflow
    FOR ALL
    USING      (rls_check_tenant(tenant_id, 'workflow'))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);

REVOKE ALL ON workflow_version FROM PUBLIC;
ALTER TABLE workflow_version ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_version FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON workflow_version
    FOR ALL
    USING      (rls_check_tenant(tenant_id, 'workflow_version'))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);

REVOKE ALL ON workflow_node_assignee FROM PUBLIC;
ALTER TABLE workflow_node_assignee ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_node_assignee FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON workflow_node_assignee
    FOR ALL
    USING      (rls_check_tenant(tenant_id, 'workflow_node_assignee'))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::uuid);

-- workflow_module / workflow_module_version / workflow_template use
-- rls_check_tenant_or_global (below), NOT the plain rls_check_tenant used
-- above — rls_check_tenant is declared STRICT, so passing it a NULL
-- tenant_id (every scope='global' row) would short-circuit to NULL, which a
-- USING clause treats as false, silently hiding every global row from every
-- tenant. This is exactly the kind of bug the STRICT/NULL interaction can
-- cause if the plain function is reused unmodified on a nullable-tenant-id
-- table — do not do that.
REVOKE ALL ON workflow_module FROM PUBLIC;
ALTER TABLE workflow_module ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_module FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON workflow_module
    FOR ALL
    USING      (rls_check_tenant_or_global(tenant_id, scope, 'workflow_module'))
    WITH CHECK (scope = 'tenant' AND tenant_id = current_setting('app.tenant_id', true)::uuid);
    -- WITH CHECK intentionally excludes scope='global': the RLS-bound API role can
    -- never write a global row through this policy. Global catalog writes go
    -- through the BYPASSRLS system role
    -- (§10.4), gated at the handler layer by the platform_operator role check
    -- (§10.16) — mirrors Org & Membership's identical global-department-catalog
    -- pattern (OP-1: "only platform_operator may create/modify global-catalog
    -- rows, enforced at the handler layer before any DB write").

REVOKE ALL ON workflow_module_version FROM PUBLIC;
ALTER TABLE workflow_module_version ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_module_version FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON workflow_module_version
    FOR ALL
    USING      (rls_check_tenant_or_global(tenant_id, scope, 'workflow_module_version'))
    WITH CHECK (scope = 'tenant' AND tenant_id = current_setting('app.tenant_id', true)::uuid);

REVOKE ALL ON workflow_template FROM PUBLIC;
ALTER TABLE workflow_template ENABLE ROW LEVEL SECURITY;
ALTER TABLE workflow_template FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON workflow_template
    FOR ALL
    USING      (rls_check_tenant_or_global(tenant_id, scope, 'workflow_template'))
    WITH CHECK (scope = 'tenant' AND tenant_id = current_setting('app.tenant_id', true)::uuid);

-- Schema Indexes (Created Concurrently)
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE INDEX idx_workflow_name_trgm ON workflow USING gin (name gin_trgm_ops);
CREATE INDEX idx_workflow_tenant_id ON workflow(tenant_id);
CREATE INDEX idx_workflow_active_version ON workflow(active_version_id) WHERE active_version_id IS NOT NULL;
CREATE INDEX idx_wv_workflow_id ON workflow_version(workflow_id);
CREATE INDEX idx_wv_tenant_status ON workflow_version(tenant_id, status);
CREATE UNIQUE INDEX idx_wv_single_draft ON workflow_version(workflow_id) WHERE status = 'DRAFT';
CREATE INDEX idx_wv_artifact_hash ON workflow_version(workflow_id, artifact_hash) WHERE status = 'PUBLISHED';
CREATE INDEX idx_wnas_user_tenant ON workflow_node_assignee(user_id, tenant_id);
CREATE INDEX idx_wnas_version ON workflow_node_assignee(workflow_version_id);
CREATE INDEX idx_module_name_trgm ON workflow_module USING gin (name gin_trgm_ops);
CREATE INDEX idx_module_scope_tenant ON workflow_module(scope, tenant_id);
CREATE INDEX idx_module_active_version ON workflow_module(active_version_id) WHERE active_version_id IS NOT NULL;
CREATE INDEX idx_mv_module_id ON workflow_module_version(module_id);
CREATE UNIQUE INDEX idx_mv_single_draft ON workflow_module_version(module_id) WHERE status = 'DRAFT';
CREATE INDEX idx_starter_name_trgm ON workflow_template USING gin (name gin_trgm_ops);
CREATE INDEX idx_starter_scope_tenant_category ON workflow_template(scope, tenant_id, category);

-- Sampled RLS violations written by rls_check_tenant() and
-- rls_check_tenant_or_global() (000004). RLS stays disabled on this table: the
-- functions are SECURITY DEFINER and write here, so a policy would recurse.
CREATE TABLE rls_violation_log (
    id               BIGSERIAL   PRIMARY KEY,
    occurred_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    session_role     TEXT        NOT NULL DEFAULT session_user,
    violation_type   TEXT        NOT NULL CHECK (violation_type IN ('missing_or_invalid_guc', 'cross_tenant_access')),
    app_tenant_id    UUID,
    row_tenant_id    UUID        NOT NULL,
    table_name       TEXT        NOT NULL,
    client_addr      INET        DEFAULT inet_client_addr(),
    application_name TEXT        DEFAULT current_setting('application_name', true),
    query_text       TEXT
);

REVOKE ALL ON rls_violation_log FROM PUBLIC;

CREATE INDEX idx_rls_violation_log_time ON rls_violation_log (occurred_at);

-- The caller's tenant, or NULL when app.tenant_id is unset or not a UUID. A
-- regex guard replaces a cast inside an exception block: that block opens a
-- subtransaction for every row a policy checks, and past 64 of them in one
-- transaction every concurrent reader slows down.
CREATE OR REPLACE FUNCTION rls_app_tenant()
RETURNS uuid
LANGUAGE sql
STABLE
PARALLEL SAFE
SET search_path = public
AS $$
    SELECT CASE
        WHEN current_setting('app.tenant_id', true) ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        THEN current_setting('app.tenant_id', true)::uuid
    END
$$;

-- Tenant checks with sampled violation logging. A row that fails a plain USING
-- clause is silently filtered; these functions record 1% of such rows so a pool
-- connection with no tenant GUC, a cross-tenant bug or a probe leaves a signal.
CREATE OR REPLACE FUNCTION rls_check_tenant(row_tenant_id uuid, tbl text)
RETURNS boolean
LANGUAGE plpgsql
STRICT
SECURITY DEFINER
SET search_path = public
AS $$
DECLARE
    app_tenant uuid;
BEGIN
    app_tenant := rls_app_tenant();

    IF row_tenant_id = app_tenant THEN
        RETURN true;
    END IF;

    IF random() < 0.01 THEN
        INSERT INTO rls_violation_log (violation_type, app_tenant_id, row_tenant_id, table_name, query_text)
        VALUES (
            CASE WHEN app_tenant IS NULL THEN 'missing_or_invalid_guc' ELSE 'cross_tenant_access' END,
            app_tenant,
            row_tenant_id,
            tbl,
            current_query()
        );
    END IF;

    RETURN false;
END;
$$;

-- Not STRICT: a scope='global' row has a NULL tenant_id, and a STRICT function
-- would return NULL (false in a USING clause) for it, hiding every global row.
CREATE OR REPLACE FUNCTION rls_check_tenant_or_global(row_tenant_id uuid, row_scope catalog_scope, tbl text)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = public
AS $$
DECLARE
    app_tenant uuid;
BEGIN
    IF row_scope = 'global' THEN
        RETURN true;
    END IF;

    app_tenant := rls_app_tenant();

    IF row_tenant_id = app_tenant THEN
        RETURN true;
    END IF;

    IF random() < 0.01 THEN
        INSERT INTO rls_violation_log (violation_type, app_tenant_id, row_tenant_id, table_name, query_text)
        VALUES (
            CASE WHEN app_tenant IS NULL THEN 'missing_or_invalid_guc' ELSE 'cross_tenant_access' END,
            app_tenant,
            row_tenant_id,
            tbl,
            current_query()
        );
    END IF;

    RETURN false;
END;
$$;
```

---

---

## Appendix B: Coding Style & Formatting Rules

This section defines the official coding style and formatting standards for all backend Go services in the platform. These rules are designed to ensure codebase consistency, high maintainability, clean telemetry integration, and robust testing patterns.

### B.1 Code Layout & Formatting

#### B.1.1 Line Length

- **Limit**: Maximum **100 characters** per line.
- Long lines (e.g., function signatures, struct instantiations, string concatenations) must be wrapped readable when they exceed this limit.

#### B.1.2 File Length & Splitting

- **Limit**: There is no hard limit on the number of lines per file.
- **Rule**: Split files when they become **structurally unwieldy** (e.g., when a file spans too many unrelated domains, contains a mix of core models and adapter logic, or makes navigation difficult).
- Keep core business entities separated from concrete delivery adapters (enforced by Clean Architecture).

#### B.1.3 Import Grouping

Imports must be grouped into exactly **three blocks**, separated by a single empty line, in the following order:

1. **Standard Library**: Packages from Go's standard library (e.g., `context`, `errors`, `fmt`).
2. **Third-Party Libraries**: External dependencies (e.g., `github.com/gin-gonic/gin`, `github.com/google/uuid`).
3. **Internal Packages**: Local project packages (e.g., `github.com/org/workflow-service/internal/core/domain`).

Example:

```go
import (
 "context"
 "fmt"
 "time"

 "github.com/google/uuid"
 "go.uber.org/multierr"

 "github.com/org/workflow-service/internal/core/domain"
 "github.com/org/workflow-service/internal/core/port"
)
```

---

### B.2 Function & Method Design

#### B.2.1 Function Complexity & Length

- **Cognitive Complexity**: Keep cognitive complexity **below 15**. Developers should install and run the **SonarQube** linting plugin within their IDE to check complexity before committing.
- **Length**: No strict line-of-code (LOC) limit is enforced if a function's logic inherently requires it, but functions exceeding 80 lines should be evaluated for potential decomposition into smaller helpers.

#### B.2.2 Method Grouping & Ordering

- **Grouping**: All methods belonging to a specific struct must be grouped consecutively within the same Go file.
- **Ordering**: Sort methods either **alphabetically** or by **visibility** (public methods listed first, followed by the private helper methods they invoke).

---

### B.3 Naming Conventions

All symbols must adhere to **strict, idiomatic Go naming conventions**:

- **camelCase**: Used for unexported (private) struct fields, local variables, and private functions/methods (e.g., `userID`, `workflowDef`, `activeDraft`).
- **PascalCase**: Used for exported (public) structs, interfaces, fields, and functions/methods (e.g., `WorkflowRepository`, `VersionService`, `CheckActiveInstances`).
- **Initialisms & Acronyms**: Must be fully capitalized to maintain readability (e.g., `JSON`, `XML`, `URL`, `ID`, `UUID`, `BPMN`, `RLS`, `GUC`, `mTLS`, `SNS`, `SQS`, `AST`, `DSL`).
  - *Correct*: `userID`, `workflowXML`, `GetWorkflowByID`
  - *Incorrect*: `userId`, `workflowXml`, `GetWorkflowById`

---

### B.4 Comments & Documentation

The codebase prioritizes **self-documenting code** over extensive commenting.

- **Minimize Comments**: Do not write comments unless they are absolutely necessary. Rely on descriptive variable names, clean control flows, and visible, self-explanatory logic.
- **Documenting the Obscure**: If a code block is obscure or relies on specific low-level behavior (e.g., complex graph operations, database locking hints, or reflection), write a brief, high-level comment explaining *why* it is written this way.
- **References**: For complex background logic, include brief references pointing to the corresponding architectural designs or external documentation inside the comment block.

---

### B.5 Error Handling & Structured Logging

#### B.5.1 Structured Logging (`zap`)

- **Framework**: Use the Zap logger (`go.uber.org/zap`) for structured, structured logging.
- **Metric Integration**: All error scenarios must emit structured logs to ensure easy consumption by telemetry and monitoring tools (e.g., Prometheus, Grafana).
- **Attribute Binding**: Do not format variable contexts into string messages. Pass them as structured fields:
  - *Correct*: `logger.Error("failed to publish workflow draft", zap.Error(err), zap.String("tenant_id", tenantID))`
  - *Incorrect*: `logger.Error(fmt.Sprintf("failed to publish workflow draft for tenant %s: %v", tenantID, err))`

#### B.5.2 Error Formatting & Context

- **Wrapping**: Wrap errors with meaningful context as they traverse boundary layers using `fmt.Errorf("context: %w", err)`.
- **Sentinel Errors**: Define static sentinel errors at the package or service level (e.g., `var ErrWorkflowNotFound = errors.New("workflow not found")`) to allow callers to verify failures using `errors.Is`.

---

### B.6 Unit Testing & Mocking

#### B.6.1 Test File Organization

- **Unit Tests**: Place unit tests in standard `*_test.go` files adjacent to the source code being tested.
- **Integration Tests**: Isolate integration tests (e.g., testing database drivers, live SQS listeners) into files matching `*_integration_test.go` and protect them using build tags to keep normal unit tests fast:

  ```go
  //go:build integration
  
  package postgres_test
  ```

#### B.6.2 Table-Driven Testing

- **Pattern**: Always write unit tests as **table-driven tests**. Define test cases within a slice of anonymous structs to handle happy-path and failure scenarios uniformly.

Example:

```go
func TestValidateKey(t *testing.T) {
 tests := []struct {
  name    string
  key     string
  wantErr bool
 }{
  {
   name:    "valid key",
   key:     "tender-review",
   wantErr: false,
  },
  {
   name:    "invalid characters",
   key:     "tender/review",
   wantErr: true,
  },
 }

 for _, tt := range tests {
  t.Run(tt.name, func(t *testing.T) {
   err := ValidateKey(tt.key)
   if (err != nil) != tt.wantErr {
    t.Errorf("ValidateKey() error = %v, wantErr %v", err, tt.wantErr)
   }
  })
 }
}
```

#### B.6.3 Mocking Conventions

- **Mocks**: Use **third-party mock generators** (e.g., Mockery, GoMock) to automatically construct mock implementations of repository and outbound client interfaces (`core/port/*`).
- Avoid writing mock implementations manually to minimize boilerplate and prevent mock maintenance drift.

### B.7 Commit Styles & Pull Request Guidelines

#### B.7.1 Commit Messages (Conventional Commits)

All commits must follow the **Conventional Commits** specification. The format is:

```text
<type>(<scope>): <description>

[optional body]

[optional footer(s)]
```

**Common Types:**

- `feat`: A new feature for the user.
- `fix`: A bug fix.
- `docs`: Documentation-only changes.
- `style`: Formatting, white-space, missing semi-colons, etc. (no behavior changes).
- `refactor`: A code change that neither fixes a bug nor adds a feature.
- `perf`: A code change that improves performance.
- `test`: Adding missing tests or correcting existing tests.
- `build`: Changes that affect the build system or external dependencies.
- `ci`: Changes to CI configuration files and scripts.
- `chore`: General maintenance tasks that do not modify source or test files.
- `revert`: Reverting a previous commit.

**Rules:**

- **Imperative Mood**: Use the imperative present tense in the description (e.g., "add feature" instead of "added feature" or "adds feature").
- **Character Limit**: Keep the subject line (first line) under **50 characters** if possible, and never exceed **72 characters**.
- **Body & Footer**: Separate the subject from the body with a blank line. Use the body to explain *what* was changed and *why*. Reference issue tracker keys in the footer (e.g., `Resolves: #123`).
- **Keep Commits Small**: Each commit should represent a single logical change. Avoid monolithic commits that mix refactoring, feature work, and formatting.

**Examples:**

- `feat(auth): add Keycloak support for RLS context`
- `fix(parser): handle XML bomb with custom TokenReader`
- `docs(lld): add detailed PR and commit guidelines`

#### B.7.2 Branch Naming Conventions

Branch names must align with the conventional commit type and follow a consistent structure:
`<type>/<short-description-or-ticket>`

- **Feature branches**: `feat/add-bpmn-modules` or `feat/WF-402-bpmn-validation`
- **Bug fixes**: `fix/db-rls-leak` or `fix/WF-409-visibility-timeout`
- **Refactoring**: `refactor/simplify-tarjan-scc`
- **Documentation**: `docs/update-security-standards`

#### B.7.3 Pull Request (PR) Guidelines

To maintain code quality and delivery speed, every pull request must adhere to the following standards:

- **Size Constraint**: PRs should be small, targeting **under 300 lines of code changes** (excluding auto-generated code like mocks or schema definitions). If a task requires larger changes, break it down into incremental, stackable pull requests.
- **Description Requirements**: Every PR description must include:
  - **Summary**: A concise explanation of the implementation.
  - **Ticket Link**: A reference to the issue tracker (e.g., `Closes #123`).
  - **Verification**: A description of how the change was tested (both automated tests and manual runs).
  - **Migration & Operational Impact**: Explicit highlights if a database migration or configuration change is included.
- **Merge Requirements**:
  - Must receive at least **one approved peer review**.
  - All automated checks (linting, unit tests, integration tests) must pass.

---

## Appendix C: Glossary

This section provides definitions for key terms, concepts, and acronyms used throughout the Definition Service LLD.

### Core Concepts

| Term | Category | Definition |
| --- | --- | --- |
| **Tenant** | Core Concept | The top-level organizational boundary. All workflows, versions, and assignments are strictly isolated by tenant ID. Multi-tenancy is enforced at the gateway (headers), database (RLS), and orchestrator (task queues) layers. |
| **Workflow Template** | Core Concept | A versioned blueprint of a business process defining routing logic, department sequencing, and task assignment criteria. Each template is identified by a unique `template_key` within a tenant. |
| **Workflow Version** | Core Concept | An immutable iteration of a workflow template. Versions are either `DRAFT` (editable), `PUBLISHED` (active for new instances), or `ARCHIVED` (no longer startable). Only one draft may exist per workflow at any time. |
| **Workflow Instance** | Core Concept | A live, durable execution of a template linked to a specific business entity (e.g., tender ID). Instances are managed by the Execution Service and Temporal, not the Definition Service. |
| **Node** | Core Concept | A single step in a workflow, represented as a `<bpmn:userTask>` in the BPMN XML. Each node is bound to a Department (from its lane membership), Stage Type (from `zeebe:taskDefinition type`), and Role Level (from `zeebe:assignmentDefinition candidateGroups`). |
| **Stage** | Core Concept | A logical grouping of one or more nodes within a department, representing a phase of work (e.g., `prep`, `review`, `approve`). Stages are ordered topologically based on sequence flows. |
| **Department** | Core Concept | A logical organizational unit (e.g., Design, Procurement, Legal) represented as a `<bpmn:lane>` in BPMN. Departments execute in parallel or sequentially based on gateway routing. |
| **Execution DSL** | Core Concept | The high-performance JSON representation of a BPMN diagram compiled by the Definition Service. The DSL is consumed by the Execution Service and Temporal Workers for orchestration. Stored in `workflow_version.compiled_plan_json`. |
| **Template Key** | Core Concept | A human-readable identifier (e.g., `tender-review`, `procurement-check`) that identifies a workflow template within a tenant. Unique per tenant; distinct from the Execution Service's instance business key. |
| **Default Assignee** | Core Concept | A user ID pre-assigned to a node at template publish time, declared via `<zeebe:assignmentDefinition candidateUsers="..."/>`. Currently limited to one UUID v7 per node; multi-user support is planned. When a workflow instance reaches that node, this default is used unless overridden at runtime. Stored in `workflow_node_assignee` for fast invalidation lookup. Full concurrency semantics are defined in §4.5. |
| **Side-by-Side Versioning** | Core Concept | The ability to run multiple versions of the same workflow template concurrently. Existing instances continue on their original version while new instances start on the latest published version. Enables safe template updates without disrupting active work. |

### Architecture & Design Patterns

| Term | Category | Definition |
| --- | --- | --- |
| **Identity Agnostic** | Architecture | The principle where the Definition Service stores only UUID references to users and departments, without managing or validating user profiles. Identity validation is delegated to the Org & Membership Service. |
| **Triple-Layer Isolation** | Architecture | Multi-tenancy enforcement across three layers: (1) Gateway headers (`x-tenant-id`), (2) Database RLS policies, and (3) Orchestrator task queues (tenant-isolated or shared). Provides defense-in-depth against cross-tenant data leaks. |
| **Clean Architecture** | Architecture | Layered design where core business logic (`core/domain`, `core/port`, `core/service`) is decoupled from concrete adapters (`adapter/inbound/*`, `adapter/outbound/*`). Enforced by `go-arch-lint` import rules. |
| **Structural Divergence** | Architecture | A breaking change in workflow topology (e.g., adding/removing gateways, changing sequence flows, introducing new departments) that could break active execution instances. Detected at publish time; requires admin override or new workflow key. |
| **Optimistic Locking** | Architecture | Concurrency control mechanism using the `record_version` counter column (§10.11) on workflow/draft records. Prevents lost updates when multiple admins edit the same draft simultaneously. |

### Security & Data Protection

| Term | Category | Definition |
| --- | --- | --- |
| **Row-Level Security (RLS)** | Security | A PostgreSQL feature that restricts data access based on the `app.tenant_id` session variable. All queries are automatically filtered at the database layer, preventing cross-tenant data leaks regardless of application-layer bugs. |
| **Grand Unified Configuration (GUC)** | Security | PostgreSQL session variables (e.g., `app.tenant_id`) used to pass validated tenant context to RLS policies. Set via `SET LOCAL app.tenant_id = $1` at the start of each transaction. |
| **BYPASSRLS** | Security | A PostgreSQL role permission that allows bypassing RLS policies. API handlers use roles with `BYPASSRLS=false` for strict isolation; background processes use roles with `BYPASSRLS=true` for efficient cross-tenant batching. |
| **XXE (XML External Entity)** | Security | An XML injection attack exploiting external entity resolution. Prevented by disabling entity resolution in the XML decoder and enforcing token count limits. |
| **XML Bomb** | Security | A denial-of-service attack using nested entity expansion (e.g., "Billion Laughs"). Prevented by a custom `TokenReader` wrapper that aborts if token count exceeds 1,000,000. |

### Database & Persistence

| Term | Category | Definition |
| --- | --- | --- |
| **Artifact Hash** | Database | A canonical SHA-256 hash of every process in the bundled BPMN. Computed at publish time and stored in `workflow_version.artifact_hash`. |
| **Workflow Node Assignee Table** | Database | A denormalized reverse index (`workflow_node_assignee`) mapping users to workflow versions. Enables fast lookup of affected templates when a user loses department membership. Populated atomically during publish; never updated independently. |
| **sqlc** | Database | A Go code generator that produces type-safe database query functions from hand-written SQL. Eliminates runtime SQL errors and provides compile-time type checking. |
| **migrate.Runner** | Database | `platform-pgcommon/v2/pkg/migrate.Runner` — a golang-migrate wrapper that applies service schema migrations (`db/migrations/NNNN_name.up.sql` / `.down.sql`) as the chart's pre-install and pre-upgrade hook and through `make migrate`, tracked under `wf_definition_migrations`; the server does not migrate at boot. |

### Validation & Compilation

| Term | Category | Definition |
| --- | --- | --- |
| **BPMN Parser** | Compilation | The component that unmarshals raw BPMN 2.0 XML into Go memory structures (`bpmn.Definitions`, `bpmn.Process`). Extracts custom Zeebe properties from `<bpmn:extensionElements>`. |
| **Graph Compiler** | Compilation | The component that traverses the parsed BPMN graph, resolves split-to-join gateways, groups sequential tasks, and generates the hierarchical JSON DSL. Produces `compiled_plan_json`. |
| **Validation Engine** | Compilation | The component that performs structural checks (cycles, reachability, dangling nodes), metadata validation (required properties, enum values), and semantic rules (orphan lanes, max depth). Returns a structured multi-error slice. |
| **Forward Graph / Back-edge** | Compilation | A sequence flow is a *back-edge* when its target is an ancestor on the DFS stack from the Start Event (a revert/loop flow). The *forward graph* (all edges minus back-edges) must be a DAG; reachability, gateway matching, and traversal run over it. See §4.4. |
| **Guarded Loop** | Compilation | A structural cycle whose back-edge originates at a diverging exclusive gateway that also has a forward (exit) branch, so the loop can always terminate. Guarded loops are valid; unguarded cycles are rejected (`CYCLE_DETECTED` / `UNGUARDED_LOOP`). |
| **Tarjan's SCC Algorithm** | Compilation | An efficient graph algorithm for detecting strongly connected components (cycles). Used to enumerate the loops in a definition so each can be checked for a guarded exit (§4.4). |
| **Zeebe Extension Elements** | Compilation | Standard Camunda 8 extension elements attached to BPMN user tasks inside `<bpmn:extensionElements>`. Required: `<zeebe:taskDefinition type="..."/>` (stage type, registry-based) and `<zeebe:assignmentDefinition candidateGroups="..." candidateUsers="..."/>` (role + default assignee). Optional: any number of `<zeebe:property name="..." value="..."/>` elements, forwarded verbatim to `StageDef.Extras` (e.g. `requires_comment`, `sla_category`) — no property name is special-cased by the compiler. Department is not a Zeebe property — it is derived from the task's lane membership via `<bpmn:flowNodeRef>`. |

### Eventing & Integration

| Term | Category | Definition |
| --- | --- | --- |
| **`workflow.template.published` Event** *(retired)* | Eventing | The Definition Service's only outbound SNS event, back when it had one. Emitted when a draft was promoted to `PUBLISHED` status, as a cache-warm push hint telling the Execution Service to pre-fetch the compiled plan. Retired platform-wide — producer, consumer, schema, and both services' AsyncAPI/OpenAPI entries all removed (§7.2, §10.7; `execution_service.md` §6.1/§6.2, Appendix A.5 decision 19) — once Execution's own cache-aside read was fixed to write through on a miss, making the eager prewarm this event drove redundant. The Definition Service currently emits no outbound event. |
| **DepartmentMembershipRevoked Event** | Eventing | An inbound event from the Org & Membership Service indicating a user has been removed from a department. Triggers template invalidation if the user is a default assignee. Consumed from SQS queue `membership-workflow-q` by the shared workflow-events consumer, which forwards it to the Definition Service via `POST /api/v1/internal/events`. |
| **Shared Workflow-Events Consumer** | Eventing | A separate engine-wide service that consumes the SQS queues (e.g. `membership-workflow-q`) and HTTP-routes each envelope to the respective workflow service (Definition or Execution). Keeps the Definition Service API-only on the inbound path. |
| **SQS Queue** | Eventing | Amazon Simple Queue Service queue (`membership-workflow-q`) subscribed to the `iam-membership-events` SNS topic. Provides durable, ordered delivery of membership revocation events to the shared workflow-events consumer (which then forwards them to the Definition Service over HTTP). |

### Observability & Monitoring

| Term | Category | Definition |
| --- | --- | --- |
| **Prometheus Metrics** | Observability | Time-series metrics (counters, histograms, gauges) exposed via `/metrics` endpoint. Labeled with `tenant_id` to prevent noisy neighbor issues and enable strict SLAs. |
| **OpenTelemetry (OTel)** | Observability | Distributed tracing framework used to propagate execution context across service boundaries. Trace context is injected into HTTP headers (`traceparent`). |
| **Structured Logging (Zap)** | Observability | JSON-formatted logging using Go's `uber-go/zap` library. All logs include correlated context fields (`tenant_id`, `user_id`, `trace_id`, `workflow_id`) for easy filtering in Loki. |
| **Correlation ID** | Observability | A unique identifier (UUID) assigned to each request and propagated across all downstream calls. Enables end-to-end tracing of a single user action through multiple services. |
| **Audit Log** | Observability | Structured security logs capturing all denied operations, validation failures, and unauthorized access attempts. Includes full audit lineage (who, what, when, why) for compliance. |

### API & Contracts

| Term | Category | Definition |
| --- | --- | --- |
| **RFC-9457 Problem Details** | API | A standardized error response format (formerly RFC-7807) providing machine-readable error information. Every error of this service is platform-gincommon's shared form: `type`, `title`, `status`, `detail`, `instance`, `traceId`, `errorCode`, `tenantId`, `timestamp`, `validationErrors` and a code's extension members. |
| **Idempotency Key** | API | A header (`Idempotency-Key`, any text of at most 256 bytes; a random UUID v7 is recommended) used to prevent duplicate processing of mutating requests. Cached in Valkey; requests with the same key and a different body or `If-Match` value are rejected. |
| **Plan Quota** | API | A subscription-tier limit on the number of workflow templates a tenant can create (e.g., Starter: 5, Pro: 50, Enterprise: Unlimited). Enforced at template creation time. |
| **Internal API** | API | The service-to-service routes under `/api/v1/internal`, specified in `api/internal-openapi.yaml` and admitting the system caller identity (§3.4); the Execution Service reads compiled plans from it. |
| **Payload Limit** | API | A hard cap (10 MiB, 10,485,760 bytes) on the size of incoming HTTP request bodies, applied when a handler reads the body, to prevent resource exhaustion. |

### Temporal & Orchestration

| Term | Category | Definition |
| --- | --- | --- |
| **Temporal Cluster** | Infrastructure | The durable orchestration engine managing workflow state, retries, and signal delivery. Provides strong consistency guarantees and automatic recovery from failures. |
| **Temporal Worker** | Infrastructure | Specialized Go services that execute workflow logic and database activities. Register activity handlers (e.g., `PrepActivity`, `ReviewActivity`) and listen on task queues. |
| **Temporal Signal** | Infrastructure | An external asynchronous request sent to a running workflow to trigger a state transition (e.g., `stage-transition`, `stage-defer`, `admin-route`). Enables reactive, event-driven orchestration. |
| **Temporal Activity** | Infrastructure | A unit of work within a workflow that can have side effects and automatic retries. Used to create tasks, update assignments, and persist state changes. |
| **Task Queue** | Infrastructure | A Temporal queue name where workers listen for activities. Can be tenant-isolated (e.g., `wf-queue-<tenant_uuid>`) or shared (e.g., `wf-queue-default`) based on plan tier. |
| **Workflow Type** | Infrastructure | The registered name of a Temporal workflow (e.g., `DSLWorkflow`). Workers must register this exact name to execute instances. |

### Compliance & Governance

| Term | Category | Definition |
| --- | --- | --- |
| **Audit Trail** | Compliance | A complete, immutable record of all state-changing operations (create, publish, archive, clone, promote). Includes actor, timestamp, and action details. Enables regulatory compliance and forensic investigation. |
| **Encryption at Rest** | Compliance | BPMN XML and compiled DSL are encrypted at the AWS RDS layer. No field-level encryption is applied; RLS and database-level encryption provide sufficient protection. |
| **Tenant Isolation** | Compliance | Strict enforcement of tenant boundaries at three layers (gateway, database, orchestrator). Prevents any cross-tenant data leaks or unauthorized access. |

---

## Appendix D: Docs Infrastructure

Developer documentation is the repository's Markdown: `README.md`, `ARCHITECTURE.md`, this LLD, the BPMN designer and UI enrichment guides under `docs/`, and the notes under `.claude/`. No static-site generator is used and no documentation build target exists.

### Changelog

| Version | Date | Notes |
| --- | --- | --- |
| 0.1 | May 2026 | Initial draft from HLD |
| 0.2 | Jun 2026 | Renamed `xml` → `bpmn_xml` in POST /workflows and PUT /workflows/:id/draft; renamed `valid` → `is_valid` in validate response; added `idx_workflow_name_trgm` trigram index and `pg_trgm` extension for fuzzy name search; narrowed search filter to name only; expanded `is_valid`, `status`, and `has_draft` query param docs with exact SQL semantics; fixed invalidation query to filter by `department_id` to prevent over-invalidation; added 204 response to DELETE /draft |
| 0.3 | Jun 2026 | Service layer, all 16 HTTP handlers, gRPC `GetCompiledWorkflow`, SQS `DepartmentMembershipRevoked` consumer, `TemplateCloned` event, `TemplateEligibilityInvalidated` payload aligned with §7.2.3; `InjectGUCSet` RLS bridge, `LimitRequestBody` 10 MiB cap, `TimeoutMiddleware`, `RequirePermission` added to §1.6.1 chain; plan quota enforcement, idempotency SHA-256 body hash; `record_version` added to `workflow` and `workflow_version` tables (Appendix A); `TemplatePublished` switched to reference-only payload (§7.2.1, §10.7); `rls_violation_log` + `rls_check_tenant()` (Appendix A, §10.6); dependency failure matrix (§9.2); PII classification (§8.6); `platform-pgcommon` v1.0.0 → v1.1.1, `platform-events` v1.0.0 → v1.2.0, `platform-gincommon` v1.0.0 → v1.2.0; pgmetrics, gRPC health service, processed_event pruner, OTel trace propagation via `WithTraceID`; replaced goose with `platform-pgcommon migrate.Runner` + `platform-events outbox.ApplySchema` for programmatic startup migrations (GAP-7, §1.8.1, §2.6); UUID v7 enforced for all application-level ID generation (GAP-4); OpenAPI spec fixes — `required: xml` → `bpmn_xml`, 413 responses added to POST /workflows and PUT /draft (GAP-5); `db.dbml` synced — `record_version` on both tables, `processed_event` at canonical composite-PK schema (GAP-6 documented); Appendix A ownership split noted for outbox tables; PostgreSQL upgraded to 18-alpine; `schema_version` field — `events.WithSchemaVersion("1")` available in v1.2.0 |
| 0.4 | Jun 2026 |BPMN and collaboration model overhaul: Collaboration BPMN promoted to Tier 1 with support for collaboration, participant, messageFlow, bpmn:message, sendTask, receiveTask, inclusiveGateway, message/timer/signal start events, and CompiledCollaboration linking plans via MessageDef. BPMN extension contract migrated from custom Zeebe properties to standard Camunda 8 constructs: stage type via <zeebe:taskDefinition>, assignment via <zeebe:assignmentDefinition>, department derived from lanes, SLA modelled exclusively through timer boundary events. XOR semantics clarified: sequence-flow conditions perform routing only; rejection/rework handled through error boundary events. Event topology simplified to a single workflow.template.published event; archive, clone, and eligibility invalidation events removed, with user-task pausing handled through direct gRPC calls. Compiler correctness fixes include consultant-pool modelling, message-flow plan resolution using element-to-process mapping, correct traversal of non-terminal XOR branches, compilation of timer-boundary-only paths, and collaboration-wide department ID namespacing using planName/deptId. Validation catalog updated with new BPMN-specific error codes and removal of obsolete property-validation errors. Documentation, AsyncAPI, glossary, validation rules, tier tables, activity metadata, and BNB collaboration examples updated throughout.|
| 0.5 | Jul 2026 | Message boundary events promoted from Tier-3-rejected to Tier-1-supported on `userTask`, `subProcess`, and `callActivity` — compile to `StageDef.BoundaryMessage`, `SubWorkflowStep.MessagePaths`, and `ExecutionStep.MessagePaths` respectively (new `MessagePath` DSL type); error boundary attachment corrected to allow `callActivity` (attachment-valid, still compile-rejected, same as timer). `requires_comment` de-special-cased: removed from `StageDef` as a dedicated field and the `userTask` boolean-parse validation removed — every `zeebe:property` now forwards verbatim to `StageDef.Extras` with no compiler special-casing. Added message-flow name resolution fallback (`ResolveMessageFlowName`/`ResolveMessageFlowTarget`): resolves via the flow's own name/messageRef, then the connected send/receive task or boundary event's own messageRef — real diagrams rarely annotate the messageFlow element itself; a new `MISSING_MESSAGE_DEFINITION` warning flags collaboration message flows whose name resolves to empty. Fixed a callActivity `zeebe:ioMapping` `Depts` dict-remap bug where `DepartmentDef.ID` was remapped but the called process's own compiled `ExecutionStep` dept references were not, producing steps that pointed at a department absent from the plan. Fixed two validation-severity bugs: `MISSING_NAMESPACE`/`MULTIPLE_PROCESSES` errors now carry `Severity: error` (previously unset, serialized as `""`); `POST /workflows/validate`'s `is_valid` now only goes `false` on a `Severity: error` issue, not on warnings-only. §4.1.6 Go Struct Mapping expanded with previously-undocumented `bpmnCollaboration`, `bpmnParticipant`, `bpmnMessageFlow`, `bpmnMessage`, `bpmnCallActivity`, `bpmnTaskDefinition`, `bpmnAssignmentDefinition`, `bpmnCalledElement`, and `bpmnMessageEventDef` types.|
| 0.6 | Jul 2026 | §11 finalized (STC tag removed): documented `deploy/helm/` chart (dual HTTP:8080/gRPC:9090 container ports, `migrate-job` pre-install/pre-upgrade Helm hook running `/server migrate` since there is no auto-migration at server boot, NetworkPolicy/ServiceMonitor/PrometheusRule with domain alerts sourced from §6.1.2) and `release.yml`'s `deploy-gate` job (`helm upgrade --install --atomic`, deployed-digest verification, rollout wait, 2-minute Prometheus error-rate gate with `helm rollback` on failure). Local git hooks (`.githooks/pre-commit`: `make tidy`/`fmt-check`/`lint`/`arch-lint`, installed via `make setup`/`make install-hooks`) added to the service repo — dev-workflow only, not reflected in this LLD. |
| 0.7 | Aug 2026 | Automatic connector tasks (new `automatic_connector_tasks.md`, a standalone cross-service design) — this document's own footprint. **§4.1.2**: `<bpmn:serviceTask>` moves from a blanket Tier-3 rejection to a scoped exception — compiles when `zeebe:taskDefinition type` carries a `connector:` prefix, still `REJECTED_ELEMENT` otherwise. **§4.1.3.3** (new): the Service Task/connector extension contract — reuses `zeebe:ioMapping` as-is, no `zeebe:assignmentDefinition`. **§4.1.4**: `serviceTask` removed from the flat `rejectedElements` denylist map in favor of a conditional, element-level check, documented alongside the existing `messageEventDefinition`/`signalEventDefinition` precedent for element-level (not blanket) handling. **§10.13** (new): the design decision and rationale, including why Camunda's own connector definitions/templates are not adopted (their license requires a paid Enterprise tier for commercial/production use). |
| 0.8 | Aug 2026 | Connector worker/catalogue design deepened into new `workflow_connectors.md` (worker runtime + full v1 catalogue of 7 connector types); this document's footprint tightened to match. **§4.1.2/§4.1.3.3**: name the concrete `workflow-models` fields now — `StageDef.Type = enums.StageTypeConnector`, `StageDef.ConnectorType = "<name>"`, `StageDef.IOMapping` (all new fields, `workflow_models_lib.md` §2.3/§4.1) — replacing the earlier vaguer "compiles like a task-producing node" phrasing. Compile-time registry citation moved from `automatic_connector_tasks.md` §6 to `workflow-connectors`' `pkg/registry` package specifically. Noted the `rest-call`/`sql-query` alias-input convention (no new compiler validation — a dangling alias degrades the same as an unrecognized connector type). **§10.14** (new): why this service imports only `pkg/registry`, never `pkg/connectors`. |
| 0.9 | Aug 2026 | `automatic_connector_tasks.md` consolidated into `workflow_connectors.md`; the former deleted. Every citation into it throughout §4.1.2/§4.1.3/§4.1.4/§10.13/§10.14 repointed at `workflow_connectors.md`'s own (renumbered) sections — no compiler behavior changed, citation-only pass. |
| 1.0 | Aug 2026 | **§3.1**: `x-departments`'s format documented explicitly for the first time — comma-separated `<department-uuid>:<role>` pairs, with a worked example. Previously untyped ("Comma-separated user department memberships," no example, no stated whether department was named by code or UUID). Cross-team note added flagging that IAM's own `workflow-service-integration-sync.md`/item B4 in `iam-lld-org-membership-v1_6.md` currently document a different format (bare UUIDs, no role) — a follow-up for IAM's document owner, not resolved here. **§4.1.3.3**: the connector-catalogue example list and the alias-resolution citation synced against `workflow_connectors.md` rev 4.0 — `llm-verify` removed (dropped from the v1 catalogue), and alias resolution now cites `cmd/connector-worker`'s own internal-service registry rather than "the owning domain service," which no longer runs any connector code. |
| 1.1 | Aug 2026 | IAM's org-membership LLD was renamed (`iam-lld-org-membership-v1_6.md` → `org_membership_lld_v12.md`, now rev 1.73) — §3.1's cross-team note repointed at the current filename. Sharpened the same note: that revision now cites an "AuthZ Enrichment LLD" ("AE-11") and an IAM HLD v1.41 supposedly finalizing the bare-UUID format, neither of which exists (`iam-hld.md` is still v1.38; no such LLD file exists in the design repo) — an inconsistency inside IAM's own docs, not a reason to reconsider `dept_uuid:role` here. New **§8.2** bullet: `x-departments`'s format stated in the Authentication & Authorization section directly, not just §3.1's header table — this service doesn't currently gate anything on it, documented for completeness. |
| 1.2 | Aug 2026 | **§3.1's cross-team note trimmed** — the AE-11/HLD-v1.41 inconsistency detail now lives in a separate cross-team tracking note, not repeated in this LLD; the note here now just flags that IAM documents a different format and points elsewhere for the detail. `dept_uuid:role` remains this document's format, unaffected. |
| 1.3 | 2026-08-12 | Citation-only pass syncing against `workflow_connectors.md` rev 6.0, which made connector tasks fully automation-only (no human fallback, ever). **§4.1.2**: dropped the stale "worker placement is deliberately still open" parenthetical (already fixed once placement was decided) — now says placement is decided, this compiler's output needed no change either way. **§4.1.3.3**: an unrecognized connector-type name's compile-time leniency no longer justified by "the runtime already degrades this safely to a plain manual task" — re-derived as "might still get registered before the workflow is ever instantiated; runtime settles it as a real, visible failure now, not a compiler concern." A dangling `endpointAlias`/`queryAlias` now "fails the workflow" the same way, not "degrades." The "no `assignmentDefinition`" note no longer says "who (if anyone) completes it manually is a runtime decision" — no one ever does, by design. No compiler behavior changed anywhere in this pass. |
| 1.4 | 2026-08-13 | IAM sync check against the newly-updated `iam_1.41.md` (a real HLD v1.41, unlike the citation checked in rev 1.1 that referenced a v1.41 which didn't exist yet). **§3.1**: `x-departments`'s cross-team note rewritten — IAM's HLD now explicitly documents the same `<department_id>:<role_level>` format this document already used, resolving the discrepancy at the HLD level; only IAM's own org-membership LLD reportedly still lags, tracked in `Notes/conf.md`, not here. No other discrepancy found against IAM's current HLD/LLDs this pass. |
| 1.5 | 2026-08-13 | BE-for-UI/build-vs-absorb architecture review: this service absorbs connector-authoring templates and credential custody, previously assigned to BE-for-UI, a separate not-yet-designed service (new **§10.15**; §10.14 updated to match). New `/connectors/registry` (serve element-templates) and `/connectors/credentials` (write a provider credential to OpenBao, return its secret path) endpoints added to §3.2. Explicitly does **not** absorb BE-for-UI's "custom BPMN module"/"reusable authoring component" library — that stays in BE-for-UI's own database (`execution_service.md` §1.3/Appendix A.2 #31); this service's existing `callActivity`/`module_bpmn_xmls`/`Bundle()` compile-time merge mechanism (§4.1.3.3) is unchanged. |
| 1.6 | 2026-08-21 | **BE-for-UI retired entirely** (`execution_service.md` Appendix A.2 #31, rev 1.34) — reverses rev 1.5's exclusion. This service absorbs the "custom BPMN module"/"reusable authoring component" library and a new starter/predesigned-workflow library, both with a `global`/`tenant` scope dimension (new **§10.16**; §10.15 updated to match, no longer excludes the module library). New tables `workflow_module`/`workflow_module_version`/`workflow_template` (§2.1, Appendix A), a global-catalog-aware RLS function `rls_check_tenant_or_global` (Appendix A — the plain `rls_check_tenant` is `STRICT` and would silently hide every global row given a NULL `tenant_id`, so it isn't reused unmodified), and new endpoints `/modules`, `/modules/:id`, `/modules/:id/versions[/:version_id/publish]`, `/starters`, `/starters/:id`, `/starters/from-workflow-version/:version_id` (§3.2, §3.3.18, §3.3.19). Separately, new **§10.17**: the BPMN element allowlist (§4.1.2) is now sourced from a new shared export in `workflow-models` rather than only inline compiler logic, with a matching discovery endpoint `GET /bpmn/allowed-elements` (§3.3.20) for the frontend's modeler palette — UX convenience only, §4.1.2's server-side 422 remains the actual enforcement. New Appendix E (Open Items — this document's first, "Appendix C" already names the Glossary): the module/starter library's CMS-like-UI uncertainty (§10.16), and a pre-existing, independently-found gap where the shipped `WriteConnectorCredential` handler performs no role check despite §3.2 documenting `/connectors/credentials` as Admin-only. |
| 1.7 | 2026-08-21 | **§7.4.2**: `DepartmentMembershipRevoked` is now also documented in `api/asyncapi.yaml` as a `receive` operation (message `DepartmentMembershipRevoked`, schema `DepartmentMembershipRevokedInbound`, non-`Payload`-suffixed since Org & Membership owns registration) — this service's asyncapi coverage was previously outbound-only, mirroring the gap `execution_service.md` §7.4 already closed for its own inbound events. Code-side: `internal/adapter/inbound/http/asyncapi.go`'s render-order lists updated to surface it, and a pre-existing, independently-found bug fixed in the same pass — that handler's `Type` field couldn't unmarshal the multi-type YAML idiom (`["string", "null"]`) `promoted_from_version_id` already used, meaning `GET /asyncapi` had likely been erroring already, unrelated to this change. |
| 1.8 | 2026-08-26 | **§10.16 and §10.17 both fully implemented** — the module/starter-template library (Module CRUD+lifecycle, Template CRUD, RLS, a genuinely new BYPASSRLS pool + `platform_operator` handler gate) and the BPMN element allowlist (real enforcement wired into `parser.go`, `GET /bpmn/allowed-elements` live) both shipped this session. Renamed `workflow_starter_template` → `workflow_template` throughout (Appendix A, §2.1, §10.16) to match this schema's existing singular-noun table-naming convention (`workflow`, `workflow_version`, `workflow_module`). **§3.2/§3.3.18**: added `GET /modules/:id/versions` and `GET /modules/:id/versions/:version_id` (not in the original endpoint list — without them a module's pending DRAFT content could never be retrieved for review before publish) and resolved a self-contradiction between the endpoint registry and §3.3.18's own prose over whether `POST /modules/:id/versions` takes a body (it does, optionally — omitted copies the active version forward, supplied replaces it). Fixed the `§10.18` cross-reference typo (should always have been §10.17) in three places. **Appendix A**: fixed two real DDL bugs found while implementing against it — `workflow_module_version` was missing `updated_at` (every sibling table has it), and `workflow_module`/`workflow_module_version` had no `BEFORE UPDATE` triggers at all (would have left `record_version`/`updated_at` frozen forever); also documented, via a new implementation note beneath the module/template RLS block, that `rls_check_tenant_or_global()`/`FORCE ROW LEVEL SECURITY`/`REVOKE ALL FROM PUBLIC`/this Appendix's `rls_violation_log` schema were never implemented for *any* table in this service (a pre-existing, platform-wide gap, not something newly introduced) and that the shipped RLS for these three tables therefore uses the same simpler inline-policy style already in production elsewhere — `rls_check_tenant_or_global()` as written would also have thrown at runtime, since its sampled violation-log insert targets columns the real `rls_violation_log` table doesn't have. **New Appendix E entry**: the `platform_operator` role/claim source is provisional and needs sign-off from the gateway/IAM claim-contract owner; the connector-credentials role-check gap (rev 1.6) and the global-catalog-write-path gap (rev 1.6) are both marked resolved. `workflow-models`' `AllowedBPMNElements` first pass (audited against this service's own parser, `bpmncore`) was missing 8 already-supported elements (`task`, `dataStoreReference`, `timerEventDefinition`, `errorEventDefinition`, `messageEventDefinition`, `timeDuration`, `incoming`, `outgoing`) — fixed upstream and tagged `workflow-models` `v1.2.0-rc.3`. Also fixed two independent, pre-existing `parser.go` bugs found while wiring §4.1.2's enforcement: `intermediateCatchEvent` and `eventBasedGateway` were missing from the Tier 2 denylist and had been silently dropped by `encoding/xml` with no validation feedback. |
| 1.9 | 2026-08-26 | Post-implementation review of rev 1.8's module/starter library found and fixed one critical and two minor gaps, none previously documented. **Critical**: `POST /modules/:id/versions/:version_id/publish` (§3.3.18) was missing the `platform_operator` gate every other `scope=global` mutation on `/modules`/`/starters` has — any `tenant_admin` could discover a global module's DRAFT version through the (correctly ungated) read endpoints and publish it, flipping a platform-wide `active_version_id`. Fixed by fetching the module and gating on scope before publishing, matching `AddModuleVersion`/`ArchiveModule`'s existing pattern. **Minor**: the `scope` query parameter on `GET /modules`/`GET /starters` (§3.3.18/§3.3.19) was cast to the `catalog_scope` enum without validation, so a bad value reached Postgres and surfaced as a 500 instead of a 422 — fixed with the same tenant/global validation `POST` already applied to its own `scope` field. Also corrected §3.3.18/§3.3.19's own query-param documentation: `scope`'s accepted values are `global`/`tenant` only, not `global`\|`tenant`\|`all` as originally written here — omitting the parameter already returns both scopes, so `all` was redundant surface not implemented in code, not a bug in the implementation. **Config**: `SYSTEM_DATABASE_URL` (rev 1.8) is now required-in-prod in `Validate()`, matching `INTERNAL_API_TOKEN`'s existing fail-fast-at-startup convention — previously a missing value would only surface as a failed write the first time a `platform_operator` created or published global-scope content. |
| 1.10 | 2026-08-29 | **`workflow.template.published` removed entirely** — this service's own footprint of the platform-wide retirement (`execution_service.md` rev 1.38, Appendix A.5 decision 19): `Publish()`/`Promote()` (§5.1, §5.8) no longer build or enqueue this event's payload, the rest of each transaction (state transition, artifact hash, locking, the early-exit no-op) unchanged; the AsyncAPI channel/message/schema and `internal/eventschema/workflow_template_published.json` are deleted. §7.2 rewritten to state this service currently emits no outbound event at all; former §7.2.1 (the event's own payload/StartWorkflow-flow writeup) removed outright, and former §7.2.2 renumbered to the new §7.2.1 (AWS Glue Schema Registry), now describing the mechanism generically rather than around this one event. §7.3's downstream-consumer list (Execution, Audit, Notification) marked historical — none of it is live now that there's no event to fan out; whether Audit/Notification need a replacement signal for publish/promote is left an open question, not resolved here. §10.7's reference-only-payload decision removed (content replaced with a removal note; the slot itself is left in place, not renumbered, since decisions 10.8–10.17 are cited by number from `execution_service.md`, `workflow_connectors.md`, and `workflow_management_service.md`, none of which this pass touches). Also updated to match: §1.2's outbound-events summary, §2.2.2's `event_type` example, §3.3.10/§3.3.11's Clone/Promote endpoint specs, §8.5's audit-trail note (structured logs are now the sole audit trail for every state-changing operation, not just archive), §8.6's PII bullet (removed — no outbox payload exists to describe), §9.1/§9.3's performance-target and SLO-table outbox references, §10.12's Glue-adoption rationale, §12's "Event correctness" test row, Appendix B.3's `TemplatePublished` naming example (→ `VersionService`), and the Glossary's `workflow.template.published` entry (marked retired). |
| 1.11 | 2026-08-30 | **Observability consolidated** (mirrors `execution_service.md`'s own same-day observability revision): new `internal/observability` package replaces 3 scattered `promauto` call sites (`internal/core/service/metrics.go`, `internal/adapter/inbound/grpc/server.go`, `internal/adapter/inbound/http/handler/internal_events.go`) with nil-until-`Register()` vars and one `Register(serviceName, buildVersion, pool)`, registering against `gincommon.MetricsRegisterer()` instead of the bare default registry — §6.1.1's metric catalog itself is unchanged (same names, same labels), only where and how they're constructed. Folds the previously-standalone `pgmetrics.Init` + `prometheus.MustRegister(pgmetrics.NewPoolStatsCollector(...))` (`cmd/server/wire.go`) into that same `Register` call, now via `pgmetrics.InitWithRegisterer` — §1.7.5 rewritten with the full, previously-undocumented `pgcommon_query_total`/`query_duration_seconds`/`slow_query_total`/`retry_total`/`retry_exhausted_total` set this activates (was documented as only 2 of the library's 7 built-in collectors). **§1.7.1's stale "`Config.Logger` not wired" callout corrected**: `platform-pgcommon` v1.2.0 replaced the field's type with the public `pkg/domain.Logger`, previously an unexported internal type no external module could implement; a new `cmd/server/pglogger.go` adapter wires this service's own logger through, on both `newDBPool` and `newSystemDBPool`. `Config.Tracer` is unrelated and still unwired — not touched by this pass, flagged as a separate, still-open item. **Version bumps**: `platform-gincommon` v1.2.0 → v1.3.0 (§1.1 — a hard prerequisite, `MetricsRegisterer()`/`MetricsConstLabels()` don't exist before v1.3.0), `platform-pgcommon` v1.1.1 → v1.2.1 (§1.1, §1.7). |
| 1.12 | 2026-09-05 | **Wire-type casing bug fixed, platform-wide, following IAM's direct confirmation that every one of its event types is PascalCase, no exceptions**: this service's inbound handler (`internal/adapter/inbound/http/handler/internal_events.go`) matched on the dotted-lowercase string `department.membership.revoked` — real production code, not just this document's own prose — while IAM's actual wire `type`/SNS `EventType` value has always been `DepartmentMembershipRevoked`. Every citation in this document, the handler's dispatch `case`/error strings, `api/asyncapi.yaml`'s channel key, and the `processed_event` dedup row's stored `event_type` label are all corrected to match. New Appendix E row: whether IAM's `MembershipRevoked` (full tenant-membership removal) cascades into per-department `DepartmentMembershipRevoked` events is unconfirmed by IAM's own Org & Membership AsyncAPI spec — §7.4.2's "transitively covered" assumption for `user.deleted` may not hold. |
| 1.13 | 2026-09-10 | Seven residual dotted-lowercase IAM event names corrected to PascalCase in §7.4.2 and the §7.4 consumed-events table (`user.deleted` → `UserDeleted`, `user.availability.changed` → `UserAvailabilityChanged`, `delegation.started`/`delegation.ended` → `DelegationStarted`/`DelegationEnded`, `department.membership.revoked` → `DepartmentMembershipRevoked`). Rev 1.12 fixed the handler dispatch, the AsyncAPI channel key, and the `processed_event` label, but left these prose/table citations behind. Documentation-only; no code or contract change. |
| 1.14 | 2026-09-15 | **`MembershipRevoked` is consumed** (new §7.4.5, Appendix E). A tenant-wide membership removal arrives as `MembershipRevoked`, carries no `department_id`, and previously had no handler — every affected published version stayed valid and every live task stayed assigned. It now invalidates each version where the user is a default assignee, unfiltered by department, and calls the same `PauseUserTasks` gRPC the department-scoped handler does; `HandleMembershipRevoked`'s department filter is optional so both events share one implementation. The Appendix E row asking whether Org & Membership also fans out per-department events narrows accordingly: it now decides only whether the department-scoped handler is redundant, not whether the removal is seen. **Connector credential lifecycle and the alias-host allowlist specified** (§10.15). Rotation needs no operation of its own — OpenBao KV-v2 versions on overwrite and the read side always resolves the latest — and revocation destroys every version through the metadata endpoint rather than soft-deleting. No credential table exists in Postgres, so nothing sweeps a secret whose owning task or version is gone; on-demand cleanup only, tracked in `workflow_connectors.md` §9. A `rest-call` alias write now requires its `BaseURL` host to be on `CONNECTOR_ALIAS_ALLOWED_HOSTS` and fails closed on an empty allowlist: dispatch attaches the caller's real internal-service token to whatever host an alias names, and the registry is org-wide with no RLS, so an unbounded registry is a credential-exfiltration path. The same section records the path-injection bound on `connector_type`/`field_name`, both of which are interpolated into the OpenBao path. |
| 1.15 | 2026-09-15 | **A gateway with one forward exit and revert back-edges compiles its forward branch with no target** (§4 compiler, §5.2 revert branches). The forward path is already emitted as the steps that follow it, so naming a target on the branch as well made the Execution Service dispatch that department twice — once from the branch, once from the continuation. The split shapes are unchanged: their branches diverge and their continuation begins at the join. The revert-loop bound is also stated plainly rather than left as something Execution "may need to define": Execution re-enters the gateway after each revert resolves and fails the instance after 50 cycles, and nothing in the compiled plan carries or configures that bound (`execution_service.md` §2.6). |
| 1.16 | 2026-09-22 | **The `processed_event` dedup registry is removed from the design — it was specified across this document and never built.** Execution Service carries one; this service's migrations never created the table, and the envelope `id` reaches the handler only to be logged. Rather than build it, §10.9 is rewritten from "no tenant scope on an operational table" to the decision itself: both consumed types absorb redelivery in the handler. `SetVersionInvalid` replaces `is_valid` and `validation_errors_json` with the same values, and no query sets `is_valid = true` on a PUBLISHED row — `UpdateDraftVersion` is `status = 'DRAFT'`-guarded, `CreateWorkflowVersion` inserts only DRAFT rows, `PublishVersion` does not touch the column — so a redelivery cannot undo an operator's recovery; recovery is a new version (§7.4.3 Flow A). `PauseUserTasks` signals only instances it reads as `RUNNING`, and Temporal applies the transition asynchronously, so a redelivery inside that window re-signals. Reprocessing is not bit-for-bit inert: `updated_at = now()` defeats the update trigger's distinct-from guard and bumps `record_version`, which no client edit path locks against on a PUBLISHED row. **Code change in support**: `ListAssigneesByUser` gains `ORDER BY (workflow_version_id, node_key)`, without which the rendered `validation_errors_json` was heap-ordered and could differ between replays. §2.3.1 rewritten around that argument; the table's DDL, its index, its schema-section entry, the daily pruner (§7.1.2, whose "two cron jobs" count is corrected to one), the glossary row, the DR-matrix, cache-outage, §1.7, §3.3 and §12 dedup claims, and §7.4.2's idempotency step (steps renumbered, the "Step 5" back-reference corrected) all removed. §7.4.2 step 3 said the handler *appends* to `validation_errors_json` where the query replaces it — corrected, since the idempotency argument rests on replacement. `README.md`, `.claude/database.md` — which described a `processedEvents.RecordIfNew` call that exists only in Execution Service — `.claude/api-and-events.md`, `db_definition.dbml`, `api/asyncapi.yaml` and its design-repo copy, `docs/swagger/openapi.yaml`, `ARCHITECTURE.md` and its mermaid source, the PR template, a migration comment in both services, `workflow_stream_gateway.md` (whose §9.2 rationale cited Definition's table), and `scripts/smoke-test.sh` — which asserted rows in the non-existent table and would have failed against the real schema, and now asserts the property that replaces it: a redelivered envelope rewrites a byte-identical `validation_errors_json` on the published version. **New Appendix E row**: the property belongs to these two handlers, not to the endpoint, so a third inbound type must either be idempotent by construction or bring the registry with it. **Handler rename**: `HandleMembershipRevoked` → `HandleDepartmentMembershipRevoked` and `handleMembershipRevoked` → `handleDepartmentMembershipRevoked`, so the name states which of the two revocation events it serves — Execution Service uses the unqualified name for the tenant-level event, and the collision made the pair unreadable across repos. A code change: handler, service, both test files and their test-function names, `api/asyncapi.yaml` and its design-repo copy, the inbound event schema, `ARCHITECTURE.md`, `CONTRIBUTING.md`, the mermaid source and both alert runbooks. The hand-rolled `fakeMembershipRevoker` keeps its name — it fakes the two-method interface, not either method. **§7.4 reconciled against `event_consumer`'s real routing table.** §7.4.1 restates the unknown-type `200`-and-ignore behaviour (already recorded in §3.3) at the transport contract, matching `acknowledgeUnknownEventType`. §7.4.3's runtime-reassignment table: `tender-wf-q` does not exist (`IAM/iam_hld.md` §9.1 catalogues no Workflow consumer on `iam.tenant.events`, and `event_consumer` declares `membership-wf-q`, `user-wf-q` and `wf-workflow-dash-q`), and `TenderAssigneeOverridden` is removed from the table — `event_consumer` declares it with an empty target list, so it reaches no consumer here; it is owned by IAM's Org & Membership service, not the Tender Service, and its only platform-wide consumers are Audit and Notification. §7.4.4: the exclusion no longer rests on not subscribing to a `tenant-wf-q` that does not exist, but on the routing table sending `TenantStateChanged`/`TenantMembershipsPurged` to Execution alone. **Appendix E**: the Org & Membership fan-out question is resolved — a single-user removal emits both events, a tenant offboarding emits only `TenantMembershipsPurged`. |
| 1.17 | 2026-09-22 | **A user task naming a role but no default assignee is rejected** (§4 code list, §4.5.5, §3.3.12.1). The validator treated an empty `candidateUsers` as acceptable while `candidateGroups` beside it was required, so such a template compiled to an empty assignee list and published. The Execution Service then created the task with `assignee_mode = "single"` and no assignment rows, and its claim path requires both `assignee_mode = "all"` and an existing assignment row for the caller — so the task could be neither claimed nor completed and the instance never advanced. New code `CANDIDATE_USERS_EMPTY`, emitted by a new `ValidateDefaultAssignee` rather than by the publish-time eligibility check, so it surfaces on `POST /workflows/validate` as well as at publish, which recompiles. A separate function from `validateCandidateUser`, which still checks only the format of a value that is present: `sendTask`/`receiveTask` share the format rules and must keep an optional assignee, the interpreter resolving them through the message buffer without creating a task. **The Execution Service re-checks at instantiation** — a stage resolving to nobody is named in the existing `AssigneeIneligibleError`, so a version published before this rule is refused with the offending node named rather than starting an instance that cannot advance. Its skip list mirrors the interpreter's own dispatch, so message stages are exempt there too. That side is recorded in `execution_service.md` §5.5. **New read `GET /workflows/:id/versions/:version_id/validation`** (§3.3.12.1) re-runs the validator against a stored version, so an operator can find versions published before this rule rather than discovering them when an instantiation is refused; it composes the existing version read and raw-validation service and adds no service method. **`node_key` composition corrected** (§2.2.2, §4.5.3): `extractAssignees` built `<department>/<stage type>`, which names two nodes identically wherever a department holds two stages of the same type, and disagreed with the `<department>/<BPMN element id>` form the Execution Service uses for task and override keys. No migration: the column feeds a diagnostic label only, and a version already published keeps the old form since its assignee rows are written once, at publish. §4.5.3's invalidation query, like §7.4.2's, printed a `SELECT DISTINCT … department_id` form that does not exist — both now show the real read. |
| 1.18 | 2026-09-24 | **The membership queue is named `membership-workflow-q`** (§1.2, §1.3, §6.1.1, §7.4, §9.2, glossary). This is the name IAM's Org \& Membership implementation, its AsyncAPI, and the shared consumer's deployment all use. The IAM HLD's `membership-wf-q` is IAM's own document to reconcile. |
| 1.19 | 2026-09-24 | **Publish stores a `CompiledCollaboration`** (§7.5, §2.2). Publish stored a bare `CompiledPlan`, while the Execution Service and `GetCompiledWorkflow` decode a collaboration, so every instance start failed with an empty main plan and `dsl_schema_version` was always 0. A new compiler entry point, `CompileForPublish`, wraps a single root as a one-plan collaboration and stamps `schema_version`. A process without a `name` takes its `id` as the plan name, so `main_plan` is never empty. The structural-divergence check and the version diff read the main plan of the stored collaboration; assignee eligibility and extraction read the main plan just compiled. **`artifact_hash` covers every process** (§2.2): `Hash` refused any bundle with more than one process, so a draft with a called process or a bundled module could not publish. A single-process hash is unchanged. Several processes are ordered by id and then by their own hash, so the XML order never changes the result. **§4 DSL types**: `schema_version` is a field of the collaboration JSON, not a column. **Not changed**: a `<bpmn:collaboration>` BPMN still fails publish with `MULTIPLE_PROCESSES` until the Execution Service can complete an ignored pool's task (§7.5). |
| 1.20 | 2026-09-24 | **Called processes are validated** (§4.1.2 `callActivity`, §3.1.4 codes 32–33). Only the call site was checked, so a module's own tasks published unvalidated (for example a userTask with empty `candidateUsers`), and a module that called itself, directly or through another module, recursed at compile time until the process died. Every called process reachable from the root is now validated once with the root's rules. New `CALLED_ELEMENT_CYCLE` rejects a call cycle, and new `DUPLICATE_PROCESS_ID` rejects two processes with one `id`, which a bundled module could introduce. The call-site checks (`UNRESOLVED_CALLED_ELEMENT`, `MISSING_DEPT_INPUT_FOR_MODULE`) are reported once per call site; they were reported twice. An error about a whole `subProcess` body, such as `NO_END_EVENT`, names the `subProcess`; it named no node. |
| 1.21 | 2026-09-24 | **`TASK_LIMIT_EXCEEDED` covers the inlined plan** (§3.1.4 code 9). The 1000 limit counted each process's own user tasks, while compilation inlines a called process once per call site. So a chain of small modules that each called the next twice validated clean and compiled to millions of steps, which exhausted memory at publish. A process that makes calls now also counts one per call site plus the called process's own count. |
| 1.22 | 2026-09-24 | **Called processes are referenced plans, not inlined** (§4.1.2 `callActivity`, §3.1.4 codes 8, 9, 22, 25, 31, 32, §7.5, qualification). Inlining a module at every call site duplicated its stages inside one department (Execution runs every stage of a department wherever a step names it), collided node keys, kept the module lane's IAM id through a `Depts` remap, gave a laneless module none, and dropped message boundaries. Each called process now compiles once into its own plan, and a call compiles to `ExecutionStep.CallPlan` with its department bindings, call-site `Assignees`, `IOMapping`, `Extras` and boundary paths; both services expand calls with the shared `dsl.ExpandCalls`. A module lane without `dept_id` is an open slot the call binds: through `Depts` (now an error when malformed, and accepted with a leading `=`), or by default to the call's lane when there is one open slot. The `dept_id` input is gone. Timer and error boundaries on a callActivity are accepted. `CANDIDATE_USERS_EMPTY` becomes a warning: the assignee may be supplied at instance start, which the Execution Service already requires. Publish counts the expanded plan's stages against the 1000 limit. |
| 1.23 | 2026-09-25 | **Modules come from the library** (§3.3.18, §10.16, §4.1.2 `callActivity`, §7.5, code 29, Appendix A). A workflow no longer carries module XML: `module_bpmn_xmls` is removed from drafts, versions and `/workflows/validate`. A call names a library module by `processId` and pins a version with `versionTag`, or takes the active version (`latest`); calls resolve at validate, publish and a draft's diff, and modules' own calls resolve the same way. A published version records what it resolved in `module_refs` and compiles each module version into its own plan, `<process_id>@v<version_number>`, so two versions of one module can coexist; a later module version or an archived module never changes it. A module's `process_id` is fixed across versions and unique among a tenant's modules and the global ones (`409 MODULE_PROCESS_ID_CONFLICT`). Modules validate with their own process as the root and their open lanes allowed; only errors block; a global module names no user, in a task or in a call's `Assignees`; a module calling itself at its latest version is `CALLED_ELEMENT_CYCLE`. New `GET /modules/:id/usages`. Workflow and starter creation resolve library calls too, and warnings no longer block them. §3.3.12.1 judges a published version against its `module_refs`. A `versionTag` always names the library; a call is judged local or library in its own document; a problem inside a module is reported on the workflow's call. |
| 1.24 | 2026-09-26 | **Doc corrections** (§2.2.2, the index table, the glossary, §3.1.4 code 9). `artifact_hash` is stored at publish and returned, and no code path reads it; the diff compares expanded compiled plans. Code 9 now says that `/workflows/validate` and the module gates run only the static counts, so a plan that expansion alone puts over the limit is refused at publish. |
| 1.25 | 2026-09-26 | **Module follow-ups** (§3.1.4 codes 7, 8, 9, 25, 29 and new 34–36; §3.3.12; §3.3.12.1; §3.3.18; §4.1.2 `callActivity`; boundary event rules; §7.5 readers). A published workflow gives every task a default user: `CANDIDATE_USERS_EMPTY` stays a warning on a document, since a module may leave its users to its callers, and is an error on the expanded plan at publish and at `/validate`, which now judges as publish does, task limit included. A call's `Assignees` can name a task in a nested module by the path of calls to it, the outermost call winning. A laneless module's department, and so its tasks' node keys, is named by its process id without the version. A module's `<bpmn:message>`/`<bpmn:error>` definitions come with it into the bundle; they were dropped, so a module's receive task waited on an empty message name. A boundary compiles with an explicit `Terminates` when its path reaches an end event, and a boundary leading to a call or message task is refused (`UNSUPPORTED_BOUNDARY_TARGET`): an empty target had been read as the end of a path, so such a boundary ended its instance silently. User ids must be UUID v7 at validate as at publish; a module slot bound to a workflow lane with no `dept_id` is `MISSING_DEPT_ID`; a `versionTag` pinning a process the file also defines is `UNRESOLVED_CALLED_ELEMENT`. `MISSING_DEPT_ID`/`INVALID_DEPT_ID` join the code list. A stored plan that cannot be read is recompiled against the version's own module versions for the diff and the divergence check; an active version that no longer compiles counts as divergent, so a forced publish still gets through. A workflow with no lanes is refused at publish (`MISSING_DEPT_ID`) whatever its work: none of it has an IAM department, and a boundary in it gave `/validate` an internal error. The diff compiles a draft without publish's own rules, so a draft not yet publishable still diffs. A call's `Assignees` reaches a task inside a module's subProcess. The boundary rules no longer say a callActivity rejects error and timer boundaries. |
| 1.26 | 2026-10-01 | **Two reads for the Tender Service and the workflow UI** (§3.2, new §3.3.12.2, §3.3.18, §2.2.2, §7.5 readers, Appendix E). `GET /workflows/:id/versions/:version_id/nodes` lists a published version's human tasks, module tasks included, with each one's node key, department, role level, default users and name: what the Tender Service maps Sections to and may override at start, which it could otherwise only get by expanding the stored plan itself. `GET /modules/:id/versions/:version_id/contract` returns what a call of the module binds and names: its open and fixed slots, every human task by the key a call's `Assignees` takes and the slot it runs in, its messages and error codes, and whether it names users. Node keys and the human-task rule come from workflow-models (`dsl.NodeKey`, `StageDef.CreatesHumanTask`), which the Execution Service uses too, and stages carry their task's `name`. New Appendix E row: declared start variables. |
| 1.27 | 2026-10-01 | **The Execution Service link is internal HTTP; gRPC is gone** (§1.1–§1.5, §1.6 renumbered, new §3.4, §3.2, §3.3.8, §7.4.2, §7.4.5, §8.2, §9.2, §9.3, §11, §12, glossary). The compiled-plan read is `GET /api/v1/internal/workflow-versions/{version_id}/compiled-plan`, its plan a JSON object; `dsl_schema_version` is dropped, the plan's own `schema_version` being the one source. The archive guard and the pause of a removed member's tasks call the Execution Service's internal API. `api/internal-openapi.yaml` is the authority for every internal route, with a design-repo copy; each caller keeps a byte-identical copy in `api/contracts`, checked against its source by `make contract-check`, and `make contract-breaking` refuses a breaking change against `main` with oasdiff, the gate platform-schemagov's `diff` gives event schemas. Tests hold responses from the real router, and every request a client sends, to the documents. Each caller sends the callee's token under the callee's name (`EXECUTION_SERVICE_TOKEN`, `DEFINITION_SERVICE_TOKEN`), compared in constant time. The gateway routes only the public path prefixes: it had routed all of `/api/v1`, `/api/v1/internal` included. §1.6.2's gRPC interceptor chain, which named an auth interceptor that did not exist, is removed. |
| 1.28 | 2026-10-01 | **`INTERNAL_API_TOKEN` is required outside dev** (§3.4). It had been required only for `APP_ENV=prod`, so any other non-dev environment served the internal routes with no token check. `DELETE /api/v1/internal/connector-aliases/rest/{alias}` declares its `404` in `api/internal-openapi.yaml`. |
| 1.29 | 2026-10-02 | **Tasks run in the order the flows give** (§3.1.4 codes 9 and 34 and new code 37, §3.3.12.2, §3.3.18, §4.1.3.2, §4.2, §4.4, boundary event rules). A department was a whole lane, and the Execution Service runs every stage of a department wherever a step names it: a flow returning to a lane ran its later task before the tasks between, the steps after a join ran the lane's earlier tasks again, and an exclusive branch ran every later task in its lane. A department is now a lane segment, a stretch of one lane on one path, keyed `<lane>`, then `<lane>~<n>`; module slots stay one per lane. A gateway's join is its immediate post-dominator in the forward graph, so an inner join or a loop head is no longer taken for it, and each branch stops at that join, so a nested fork no longer compiles the region after its inner join twice. Each exclusive branch carries its work as `Steps` (workflow-models LLD rev 2.14): a call on a branch had been left out of the plan, a subprocess on a branch ran on every branch, and a branch whose first task had a task type named a stage the Execution Service could not find. A boundary's path compiles on its own and stops at a node already compiled, so the task it leads to no longer runs on the normal path, and each node a boundary leads to starts a segment. Back-edges are classified from boundary events too. A compile stops at 1000 stages or 10000 nodes (`TASK_LIMIT_EXCEEDED`): exclusive splits that merge only in part compile their merged tail once per branch. A revert names the segment on its own path. A boundary to a subprocess whose body does not start with a userTask is `UNSUPPORTED_BOUNDARY_TARGET`. New `INVALID_LANE_NAME`: a lane name containing `/`, `::` or `~`. |
| 1.30 | 2026-10-02 | **One pool runs; outside parties' pools and lanes are skipped; modules always run** (§3.1.4 code 20 and new codes 38–39, §4.1.2, §4.2, §4.3). A collaboration had been compiled pool by pool: messages between pools were bridged by a synthetic node, which a call-pool step and an admin stub task completed, department IDs were prefixed by pool, and publish refused a collaboration outright. That machinery is deleted. The workflow is the one process that is executable, not called and not marked ignore; a pool marked ignore, or not executable and not called, is an outside party's and produces nothing. `/validate` judges a collaboration as publish does. A called process runs as a module whether or not it is executable, and a call to a pool marked ignore is refused. A lane marked ignore is an outside party inside the process that runs: its tasks compile to nothing, and the person on the next task waits for the outside party. A call, subprocess or connector task in such a lane, a boundary on one of its tasks and a loop whose way back holds only its tasks are the new `IGNORED_LANE_WORK`, and a call cannot bind a module lane to such a lane; no runnable process is the new `NO_RUNNABLE_PROCESS`. A receive task with no message of its own waits for the message flow into it, or for its own id. `textAnnotation`, `association`, `documentation`, `property` and the data-association children are diagram-only. An outside pool's drawn calls are never made, and only a message flow into a receive task or message boundary that runs needs a name. `CompiledCollaboration.messages`, `CompiledPlan.ignored`, `DepartmentDef.ignore` and `call_pool` steps are gone (workflow-models LLD rev 2.15). |
| 1.31 | 2026-10-07 | **What an outside party can complete, and no authored credentials** (§3.1.4 new code 40, §3.3.12.2, §4.1.3.3). The published-version nodes read gains `waits`: the receive tasks and message boundaries that no send task of the plan feeds, each with the key the Execution Service takes an outside party's answer by. A message boundary keeps its BPMN id (`MessagePath.BoundaryID`, workflow-models LLD rev 2.16) so it can be addressed. A connector input whose target is a secret field of its connector type is refused (`CONNECTOR_SECRET_AUTHORED`): a connector always uses the tenant's stored credential, so a diagram never names a secret path. A connector input's `source` is `=name` for an instance variable or any other text for a literal. |
| 1.32 | 2026-10-08 | **The service has no outbox, relay, SNS publisher or Glue codec** (§1.1, §1.2, §1.4, §1.5, §1.8, §2.2, §2.3, §6, §7, §8, §9, §10.2, §10.4, §10.12, §11, Appendix A). It publishes no event, and the apparatus had been kept against a future producer; it also made every cluster boot require SNS and Glue settings no deployment has. The outbox tables and their RLS migration, the relay worker and its alert, the `OutboxRepository` port, the `AWS_USE_STUB`, `SNS_TOPIC_ARN`, `GLUE_REGISTRY_NAME` and `OUTBOX_*` settings and the Glue codec are gone. The Execution Service and Org & Membership URLs and tokens are required whenever `APP_ENV` is not `dev`. A future outbound event designs its contract and consumer first, and brings its own outbox. |
| 1.33 | 2026-10-08 | **A boundary carries the whole path it leads to** (§4.1.3.2, §4.2, Appendix E). A boundary named only the department it moved to, so a path of several tasks, lanes or gateways ran its first department alone and the flow then went on as if the host had finished. Each boundary, on a task, a subProcess or a call, now carries its path as `Steps` and the boundary event's ID as `BoundaryID`, compiled after the main traversal on a state of its own; the Execution Service runs them and an interrupting boundary ends its path (workflow-models LLD rev 2.17, execution LLD rev 1.72). A path that continues into a node the main flow compiled keeps naming only its department. The outside waits read looks into the steps of boundary paths. |
| 1.34 | 2026-10-09 | **Platform libraries at their latest majors, the platform metric standard, and RLS violation logging** (§1.1, §1.6, §1.7.5, §6.1, §6.2, §7.4.2, §10.6, Appendix A). `platform-events/v2` v2.1.0, `platform-pgcommon/v2` v2.0.0, `platform-gincommon` v1.6.0; `workflow-models` v1.2.0, `workflow-connectors` v1.0.0. Metrics follow the platform tiers: `platform_*` from the libraries, `workflow_definition_service_<metric>` for the service. The request deadline runs innermost. `APP_ENV` is validated; OpenBao is required outside dev. Tenant tables force RLS through the sampled violation-logging functions, exported as `workflow_definition_service_rls_violations_total`. `api/asyncapi.yaml` documents both inbound events. The publish path emits the `BPMN_Compilation` and `DB_Publish_Transaction` spans. |
| 1.35 | 2026-10-12 | **Publish and archive are consistent under concurrent edits, timers must be runnable, and the cache and lock behaviour is stated as built** (§1.1, §1.9, §2.5, §2.6, §3.1.3, §3.1.4, §3.3.7, §3.3.8, §3.4.1, DR posture). A publish is refused when the draft changed after it was read, so the stored plan always belongs to the stored BPMN. A save that changes nothing returns the `record_version` the row holds. Archive of a workflow or module acts on the version active at commit. A timer boundary needs a positive duration the Execution Service can run. Only published versions are cached as compiled plans. The draft-edit lock fails a save while the cache is unreachable. Idempotency and draft-lock key formats match the service. Libraries: `platform-pgcommon/v2` v2.0.1, `workflow-connectors/v2` v2.0.0, `workflow-models/v2` v2.0.0-rc.1. |
| 1.36 | 2026-10-12 | **A flow splits only at a gateway; the container health check; and the write-role guard stated as built** (§1.4, §1.6.1, §3.1.4 new code 41, §8.2). A start event, task, send or receive task, subProcess or callActivity with more than one outgoing flow is refused with `SPLIT_WITHOUT_GATEWAY`; before, the plan kept the first flow and silently dropped the rest. The container image's health check is a probe of the service's own `/healthz`. The write-role guard is a role check at the start of each mutating handler, not a middleware. |
| 1.37 | 2026-10-12 | **The validator refuses what the compiler would drop, and the review's contract fixes** (§3.1.3, §3.1.4 codes 22, 41–44, §3.3.11, §3.3.14, §4.1, §7.4). Boundary hosts, one message boundary per node, a boundary with one flow, a receive task as a revert source, an end event with an outgoing flow, duplicate element ids and an unknown error reference are refused; before, the plan silently dropped the work. An exclusive split with several unconditioned flows warns, since the Execution Service takes the first. A version marked invalid cannot be promoted. The version diff treats a changed timer boundary, message boundary or connector type as structural. A `DepartmentMembershipRevoked` whose department is not a UUID is a 400. |
| 1.38 | 2026-10-12 | **The version list is summaries, shutdown drains, and the review's smaller fixes** (§1.8, §1.9, §2.2, §3.1.4 codes 23 and 33, §3.3.3.1, §3.1.3). A page of versions carries summaries only; a page number is bounded. The pod fails readiness for `SHUTDOWN_DRAIN_DELAY` before it stops listening. The artifact hash covers messages, errors and message flows and ignores property order everywhere. A call inside a sub-process is `UNSUPPORTED_ELEMENT`, and a main process named like a called one is `DUPLICATE_PROCESS_ID`. The active-version pointer names only a published version of its workflow. The draft-edit lock is released only by the save that took it. The bounded windows that remain are stated: a stale cached plan up to the TTL, and a revocation between a publish's eligibility check and its commit. |
| 1.39 | 2026-10-13 | **A task's due and follow-up dates must be RFC 3339** (§3.1.4 code 45). The validator refuses a `dueDate` or `followUpDate` that is not an RFC 3339 date-time, with the new code `INVALID_TASK_SCHEDULE`; the Execution Service dropped any other value and the task ran with no SLA. The plan-expansion budget of 1000 stages is a domain constant shared by the compiler and by the publish, node-read and module-contract paths, since `workflow-models` `v2.0.0` refuses a zero budget. Definition is on `workflow-models/v2` `v2.0.0`. |
| 1.40 | 2026-10-13 | **Branch conditions are one comparison, parsed by the shared parser** (§3.1.4 code 46, §4). The validator parses every `conditionExpression` of a split with `workflow-models` `dsl.ParseCondition` and refuses anything but `[= ] field (=|==|!=) literal` with a string, number or boolean literal as `INVALID_CONDITION_EXPRESSION`, so the form the designer guide documents (`= decision = "bid"`) is the form the Execution Service evaluates and a comparison such as `score < 70` is refused at publish instead of failing the gateway at run time. The internal events and alias routes return 413 for a body over the limit, declared in the internal spec, and a contract test sends every route through the real router against `api/internal-openapi.yaml`. |
| 1.41 | 2026-10-14 | **Data integrity: lanes, revocations, idempotency, back edges** (§3.1.4 codes 1, 22, 37 and 43, §3.3.11, §7.4, §9, §10.9, §12). A lane that holds work needs a name, and lane names are unique without regard to case (`INVALID_LANE_NAME`). A `cancelActivity` other than `true`, `false`, `1` or `0` is refused, and `1` and `0` are read as booleans. Sub-process bodies share the process's id space (`DUPLICATE_ELEMENT_ID`). A DOCTYPE or entity declaration is refused anywhere in the document, not only in its first 4 KiB. A workflow that calls a library module is scanned for rejected elements as authored, not after bundling. The depth-first walk enters a node when it is reached, so a loop through sibling branches is a back edge and the depth check counts the path through a cross edge. A second revocation adds to a version's validation errors instead of replacing them; a revocation leaves assignees added after the event time alone; the plan cache holds only valid published plans and is re-checked after each write; a failed eviction is retried by redelivery. Module activation names only a published version of that module, workflow activation also needs a valid version, and module-version publish and archive and starter delete are scoped to the caller's tenant in SQL. A default assignee's `created_at` is a `timestamptz`, so the revocation time filter compares instants whatever the session time zone. An `Idempotency-Key` is scoped to the user, capped at 256 characters, and a concurrent request with the same key gets `409` `IDEMPOTENCY_REQUEST_IN_PROGRESS`. |
| 1.42 | 2026-10-14 | **Resilience and operations** (§1.6, §1.7, §3.3.16, §10.6, §12). A database outage is `503 UPSTREAM_UNAVAILABLE`: connection failures, exhausted connections, an administrator shutdown, a closed pool and a statement cancelled by the statement timeout. Readiness depends on the database only and reports the cache as `ok` or `degraded`; a pod starts while Valkey is down; a draft save with an unavailable lock store answers `503` and its lock is released even if the client has gone. The HTTP write timeout outlasts the request deadline, a listener failure runs the ordered shutdown and exits non-zero, panics in long-lived goroutines are recovered, and shutdown has configurable bounds (`SHUTDOWN_GRACE`, `SHUTDOWN_POOL_DRAIN_TIMEOUT`) with a separate budget for each pool drain. Both pools are built from `pgcommon.ConfigFromEnv` (`PG_SLOW_QUERY_THRESHOLD` is a duration; `PG_STATEMENT_TIMEOUT`, `PG_LOCK_TIMEOUT` and `PG_POOL_NAME` are new; the system pool is named `system`, small and in bouncer mode). Startup verifies each pool's database role and refuses an application role that can bypass row-level security and a system role that cannot bypass it or cannot write; the local stack creates the split roles. The RLS policy functions read the tenant through a regex-guarded helper instead of an exception block, the violation exporter retries its first read, and one replica prunes the log per tick. |
| 1.43 | 2026-10-14 | **Edge hardening** (§1.6, §3.1, §3.3, §3.4, §5, §6.2, §8, §10.15). The identity headers are parsed as UUIDs once, in one middleware that also sets the validated GUC set; a malformed one is `401`. Configuration parsing is strict, reports every problem together, requires `APP_ENV`, requires a cache address outside dev and reads `.env` in `local` and `dev` only. A bind error names fields only, a vault `403` is `503` and vault error bodies are capped. Credential and alias writes leave an audit line without values. An alias has a name charset, a path-template rule, a timeout bound and a port-aware host allowlist. A bad `page`, `limit` or `versions_limit` is `400 INVALID_INPUT` instead of a clamp. All outbound clients share a traced transport, a response cap and the dependency histogram, and publish checks each distinct assignee once with bounded concurrency. The chart admits the events consumer to the internal API. The public spec declares the idempotency `409` and `400`, the readiness bodies, the `503` and the paging bounds. |
| 1.44 | 2026-10-14 | **Schema integrity** (§2.1.1, §2.2). Every time column is `TIMESTAMPTZ` and every `created_at` and `updated_at` is `NOT NULL`. The parent key of a version, a module version and an assignee is `NOT NULL`, and each child names its parent together with its tenant, so a child cannot point at another tenant's parent. `record_version` must be positive. Both DBML files follow the migrations. |
| 1.45 | 2026-10-14 | **Schema-registry payloads on the event ingest** (§7.4.1). An envelope with a `dataschema` carries a base64 string of a registry-framed payload; the endpoint decodes it with the platform library's decode-only Glue codec and answers `502 EVENT_DECODE_FAILED` for a payload it cannot decode. Before this, any revocation published through a registry was answered `400`. |
| 1.46 | 2026-10-14 | **Connector catalogue at `workflow-connectors/v2` v2.1.0** (§1.1, §2.2, §10.14, §10.15). The registry no longer lists `chat-notify`: a task naming it publishes with the `UNKNOWN_CONNECTOR_TYPE` warning and the template and credential endpoints refuse it. `storage` and `send-email` declare `provider` as required. The registry lists three types: `storage`, `send-email` and `rest-call`. |
| 1.47 | 2026-10-14 | **The public spec and the docs follow the code** (§1.6.1.1, §3.4, §4.2, §10.8, Appendix A). Every body route declares `413` and `415`; a publish takes no required body; limits nothing enforced are removed; validation severities are lowercase; getDraft carries `updated_at`; the registry's `retry` includes `not-delivered`; the compiled-plan schemas carry `iam_department_id`, `connector_type`, `io_mapping`, `boundary_id` and boundary and branch `steps`. A module, starter or draft field over its column or documented limit (name 255, description 2000, starter category 64) is `422 INVALID_INPUT` with `invalid_params`; before, it reached the database and came back as `500`. A version diff sends `step_changes` in snake_case and never `null` for a department list. `MULTIPLE_END_EVENTS` is deprecated and never raised; the logger section describes `logger.NewLogger`; library pins are current. |
| 1.48 | 2026-10-14 | **The template key is named for what it is** (§3, §4, §10, Appendix A). The workflow's key is `template_key`, error code `DUPLICATE_TEMPLATE_KEY`, constraint `uq_workflow_template_key`; the public field stays `key`. The Execution Service keeps its own instance business key (with the subject), so the two no longer share a name or an error code. The LLD no longer claims a slug pattern or a 100-character limit: the key is free-form up to 255 characters, over which it is `422 INVALID_INPUT`. |
| 1.49 | 2026-10-14 | **Two statements follow the code** (§1.6.1, §7.2). The request identity middleware parses both identity headers as UUIDs (it is no longer the gincommon `RequireAuth` length check), and the Execution Service keeps no `workflow_key → version_id` mapping. |
| 1.50 | 2026-10-17 | **The template limit comes from the plan catalog and archiving frees a slot** (§3.1, §5.6, error catalogue). The limits were hard-coded (5, 50, unlimited) and chosen from the client's `x-plan` header, with any unknown value treated as `starter`; the count included archived workflows, so a tenant at its limit could never free a slot although §5.6.2 already described a count that left them out. The limit is read from the plan catalog by plan code, a missing or unknown plan code or an unread table answers `503 UPSTREAM_UNAVAILABLE`, and the count covers workflows with an active version or a draft, so an archived workflow with no draft frees its slot. |
| 1.51 | 2026-10-17 | **The compiled plan names the shared queue only** (§ task queue naming). The text said the Definition Service resolved the tenant-isolated queue at publish time from the plan header; it never did, and a plan holding a tenant's identity would go stale when the plan changes. The Execution Service chooses the queue at instance start. |
| 1.52 | 2026-10-18 | **Reactivating an archived workflow is counted against the template limit** (§3.3.11, §5.6). Archiving cleared the active version and so freed the slot, but Promote could point a workflow with no active version and no draft at an older published version without any check, so a tenant at its limit could create another template and then reactivate the archived one, ending above the limit. Promote now applies the same count, plan lookup and refusal as creation, in one serializable transaction, only when the workflow is not already counted. The plan table is also served stale while it refreshes in the background, and a catalog entry without a limit field fails the read instead of reading as unlimited (§5.6.4). |
| 1.53 | 2026-10-18 | **A tenant data purge for departed tenants** (§7.4.4, §7.4.6, §10.15, Appendix E). The service consumed no tenant lifecycle event, so after IAM's tenant wipe its workflows, modules, starters and connector credentials stayed for ever, with user UUIDs in the assignees and stored plans. It now records a tenant when `TenantMembershipsPurged` or `TenantStateChanged` to `offboarded` arrives (idempotent) and a sweep deletes the tenant's credentials, workflows, modules and starters in batches, as the tenant under row-level security, after `TENANT_CREDENTIAL_RETENTION` (30 days by default) for the credentials and `TENANT_ARTIFACT_RETENTION` (7 years by default) for the workflows, modules and starters, each part with its own completion mark; the periods, the interval and the batch are settings and the sweep can be switched off. A tenant is marked purged only after a check finds no row left. `event_consumer` routes both events here as well as to Execution. |
| 1.54 | 2026-10-19 | **Errors are problem documents with correlation ids, request bodies are strict, and a draft save needs its token** (§3.3.6, §10.11, the error catalog and standard patterns). Errors were sent as `application/json` without the trace and request ids the response headers already carried, unknown request fields were silently accepted, and a draft save that supplied no `record_version` skipped the check and overwrote whatever was stored, although §10.11 offered `If-Match` and the code read only the body. Every problem is `application/problem+json` and carries `trace_id` and `request_id`; a body with a field the endpoint does not define is `400 BAD_REQUEST` naming the first such field (field names match without regard to case, as the decoder does, and a second JSON value after the first is refused); `PUT /workflows/:id/draft` takes the token from `If-Match` or the body, refuses a request with neither, and a stale save answers `409` with `current_record_version`. The library's own flat 401 and timeout bodies are unchanged. Breaking for any client, and none exists yet. |
| 1.55 | 2026-10-19 | **The cache settings table names the settings the service reads** (§1.9.4). The table listed `CACHE_IDEMPOTENCY_TTL`, `CACHE_DRAFT_LOCK_TTL` and `VALKEY_CLIENT_TIMEOUT`, which do not exist; the idempotency TTL is `IDEMPOTENCY_TTL`, the Valkey timeouts are the dial, read and write settings, and the draft lock is a fixed 30 s. No behaviour changes. |
| 1.56 | 2026-10-21 | **The eligibility check uses the Org & Membership assignee eligibility read, I-19** (§1.2, the `workflow_node_assignee` table, §3.1.3 code 17, §4.1.3, §5.1, §6.2.2, §9.2). Publish asks `GET /api/v1/internal/tenants/:t/members/:u/eligibility` with `department_id` and `required_level`, as the `iam-system` principal with the tenant in the path and in `x-tenant-id`. The answer is `200` with an `eligible` flag; `eligible: false` refuses the publish, and no other outcome is read as an ineligible user. |
| 1.57 | 2026-10-21 | **A task's role is one of the three department role levels** (§3.1.3 codes 17 and 47, §4.1.3, §4.5.1, §4.5.5). A user task whose `candidateGroups` is not `preparator`, `reviewer` or `approver` is refused with `CANDIDATE_GROUPS_INVALID`, because Org & Membership answers a malformed request for any other level. Publish checks default assignees only on stages that create a human task, and refuses an unknown role as `ASSIGNEE_INELIGIBLE` without calling Org & Membership. The three levels are one platform-wide set held in one place. |
| 1.58 | 2026-10-22 | **The chart follows the identity subsystem's admission model** (§8.1, §11.1). Org & Membership and Catalog admit the service by namespace `workflow-app`, pod label and ServiceAccount, over mTLS. The NetworkPolicy allowed egress only to same-namespace pods, so both reads were blocked across namespaces; it now allows Org & Membership and Catalog in `iam` on their ports, and no longer names User Profile, which the service does not call. The route-level `SecurityPolicy` merges with the gateway's (`mergeType: StrategicMerge`) so it cannot replace the JWT validation and authorisation filter on these routes. |
| 1.59 | 2026-10-22 | **Alias targets are limited to the `tender-app` namespace** (§10.15). The chart allowed `.svc.cluster.local`, every service in the cluster, the identity subsystem's included; it now allows `.tender-app.svc.cluster.local`, where the Tender Service and the LLM subsystem run. The identity subsystem's services are never alias targets; this service and Execution call them directly. |
| 1.60 | 2026-10-26 | **The assignee index holds only stages that create a human task** (the `workflow_node_assignee` table, §4.1.3). A send task, a receive task or a connector stage may carry a free-text `candidateGroups` and a `candidateUsers`; publish stored them as default assignees, so a group longer than the 64-character `role` column failed the insert with a 500. Such a stage no longer produces rows, which also means a revoked membership invalidates a version only when the user holds a human task in it. |
| 1.61 | 2026-10-26 | **Validation depth for an implicit start, loop markers on connector tasks, and chart hardening** (§4.1.3, §8.1, §11.1). (1) The 2000-node path limit applies from the implicit start of a process that has no start event, as it does from a start event; it was skipped there, and the gateway-join search is quadratic, taking about a second at the limit and tens of seconds without it. (2) A `standardLoopCharacteristics` or `multiInstanceLoopCharacteristics` inside a connector `serviceTask` is `REJECTED_ELEMENT` on the task; the task's subtree was consumed unread, so the author expected a loop and got one run. (3) The migration Job's pod no longer carries the label the Service selects (`app.kubernetes.io/component: api` is on the API pods and in the Service selector), so it never joins the Service endpoints. (4) The deploy step passes the published image digest to Helm (`image.digest`), and the digest check fails when the deployed image is not pinned by digest; it only warned, so it could never fail. (5) The Dockerfile removes the private-module credential in the `RUN` that writes it, and the release and CI builds no longer read or export a registry build cache; earlier caches held the token, so `GO_PRIVATE_TOKEN` needs rotating. (6) The NetworkPolicy selects the platform namespaces `gateway` and `observability` and names OpenBao (placeholder `openbao` namespace and port 8200 until the platform's address is known). |
| 1.62 | 2026-10-27 | **A refusal names its reason, and the purge is observable from startup** (§1, §7.4.6). Publish logs the `reason` Org & Membership gives for an ineligible assignee, as that service asked. The purge counter shows every table at zero from startup, the failure alert's look-back follows the sweep interval (interval plus two hours) instead of a fixed 26 hours, and the alert rules carry unit tests. |
| 1.63 | 2026-10-27 | **Gateway matching costs one pass** (§4.2, structural rules). Finding each split's join and whether its branches end searched below every split, so a chain of exclusive gateways that each also lead to an end event took about a second at the 2000-node path limit and grew with the square of its length. One pass over the forward graph now answers every split that reaches no unbroken cycle, for the validator and the compiler alike, with the same joins. |
| 1.64 | 2026-10-27 | **The purge ledger lets a tenant come back, and failing tenants back off** (§7.4.4, §7.4.6). A `TenantStateChanged` to a status other than `offboarded` that is newer than the recorded offboarding marks the ledger row returned (`returned_at`, a row of its own when none exists), so a tenant that returned is not purged on its old date, a redelivered or late offboarding older than the return is ignored, and a newer offboarding records afresh; each delete batch locks the row at the version read and stops for a returned tenant. A failed purge counts its attempt and waits the sweep interval doubled per failure, at most seven days, so tenants that keep failing no longer fill the 100 due slots. The ledger carries `record_version` and `created_at`, and every write names the version it read. |
| 1.65 | 2026-10-27 | **Request bodies are read exactly, and every error is a problem document** (error catalog, standard patterns). Field names matched without regard to case and only the first unknown field was named; now names match exactly at every depth and every unknown field is named, up to twenty. A path no route serves answers a `404` problem instead of plain text, and the AsyncAPI endpoint's failure is a `500` problem that no longer carries the file error. |
| 1.66 | 2026-10-27 | **A module's process id cannot be taken twice at once** (§10.16 identity). The cross-scope check ran before the create transaction, so a tenant module and a global module created together with one process id both succeeded; the check now runs inside the create, `SERIALIZABLE` with retry. |
| 1.67 | 2026-10-27 | **A module that cannot compile is refused when it is saved** (§10.16 rules for module content). The module check ran the validators and the static call count only, so a module whose branches merge only in part passed and then failed every workflow that called it; the check now also compiles and expands the module. |
| 1.68 | 2026-10-27 | **A problem inside a module is reported on every call that reaches it** (§10.16 resolution). A module version reached by two calls was walked once, so its problems named only the first call; they now name each call that reaches it, through any chain of modules. |
| 1.69 | 2026-10-27 | **A revert to a subProcess or call is refused** (§3.1.4 new code 48). A revert flow whose way back reaches a `subProcess` or `callActivity` before any task compiled, and the instance failed when the gateway took it: a revert runs one department again, and neither is a stage of one. The validator refuses it with `UNSUPPORTED_REVERT_TARGET` on the gateway. |
| 1.70 | 2026-10-27 | **A broken rule in a module's body names the calls that reach it** (§10.16 resolution). The bundled document's check of called bodies reported a library module's problems on the module's own nodes, which are not in the workflow's diagram, and once even when two calls reached the module. They are now reported on each call of the workflow that reaches the module, through any chain of modules, as resolution problems are. |
| 1.71 | 2026-11-01 | **The inbound event contract matches what Org & Membership publishes, and the consumer's delivery rules are stated** (§1, §3.4, §7.4). `DepartmentMembershipRevoked` carries `user_id`, `tenant_id`, `department_id` and `actor_id`; the optional `role` the schema and the examples declared is never published and is removed. The out-of-scope table named Org & Membership as the source of `DelegationStarted` and `DelegationEnded`, said availability changes reroute tasks, and said a deleted user pauses instances; the Delegation Service publishes the first on `iam.delegation.events`, an availability change pauses and resumes, and a deleted user's assignments are vacated. §7.4.1 states the consumer's permanent statuses (`400`, `413`, `422`) against the retried ones, points to the Workflow Events Consumer LLD for acknowledgement, dead-lettering and health, and records that a new type is routed here only after this service handles it. The `platform-events` version is `v2.2.1`. |
| 1.72 | 2026-11-01 | **The membership topic is named as its producer names it** (§1, §7.4). Org & Membership publishes on `iam-membership-events`; the text spelled it with dots. |
| 1.73 | 2026-11-01 | **The consumer's routing and the unknown-type metric are stated as they are** (§7.4.1). The text said the consumer routes a new event type to this service only after the service handles it; the consumer sends a type absent from its routes to every target, and this endpoint acknowledges and ignores it. Unknown types are counted under the label `unknown`, where the text said the received type. |
| 1.74 | 2026-11-02 | **The inbound documentation names all four messages, and the envelope is shown as the library defines it** (§1.1, §1.2, §3.2, §7.4.2, §14, Appendix D). Several sections still described one or two inbound types, a `membership-workflow-q` and `user-wf-q` pair without `delegation-workflow-q`, and an envelope with `event_id`, `event_type`, `timestamp` and `traceparent`. The four types are `DepartmentMembershipRevoked`, `MembershipRevoked`, `TenantMembershipsPurged` and `TenantStateChanged`; the envelope fields are `id`, `type`, `time`, `tenant_id` and `data`. The revocation write adds the new errors to the stored list without repeating an entry, as §2.3.1 states. The revision history is one table again. |
| 1.75 | 2026-11-02 | **The element tiers match the compiler** (§4.1, §4.1.3). The inclusive gateway, the event-based gateway with its catch-event branches, the intermediate timer catch event and the signal start event were listed as Tier 1. The compiler refuses all of them with `UNSUPPORTED_ELEMENT`: it has no compile handler for them and the Execution DSL has no step for them; they have been refused since the compiler's first version. They move to the Tier 2 list. The shared `workflow-models` allowlist and `/bpmn/allowed-elements` still name three of them as allowed elements. |
| 1.76 | 2026-11-02 | **Where a department comes from** (§3.1.4 code 5, §4.1.3, §4.4). Four passages said no `dept_id` property is read. Publish requires a `dept_id` Zeebe property on the lane, holding the IAM department UUID, and refuses a lane without one (`MISSING_DEPT_ID`) or with a value that is not a UUID (`INVALID_DEPT_ID`), as codes 35 and 36 already state. |
| 1.77 | 2026-11-02 | **The Zeebe namespace and the status of a missing one** (§3.1.4 code 2, §5.5). The Zeebe namespace is `http://camunda.org/schema/zeebe/1.0`, as §2.4 and the compiler state. A missing `bpmn` or `zeebe` namespace is reported as `MISSING_NAMESPACE` inside a `422 BPMN_VALIDATION_FAILED` answer, not as an immediate `400`. |
| 1.78 | 2026-11-03 | **An inclusive gateway without conditions is a parallel gateway** (§4.1.2, §4.1.3). The compiler accepted an inclusive gateway in its first version, as a pass-through, and refused it from July 2026 because no handler gave it a meaning. A gateway whose outgoing flows carry no condition now compiles exactly like a parallel gateway: every branch runs and the join waits for all of them, which is what BPMN says an unconditioned inclusive gateway does. A condition on an outgoing flow is refused with `UNSUPPORTED_ELEMENT`, because choosing a subset of branches at run time is not supported. Split and join pairing is checked as for a parallel gateway. Revision 1.75 listed the inclusive gateway as refused; this revision replaces that for this element. |
| 1.79 | 2026-11-03 | **Error catalogue, route registry, tooling and structure match the code** (§1.5, §1.6, §3.1.4, §3.2, §4.1, §12, Appendix D). `INVALID_INPUT` and `EVENT_DECODE_FAILED` join the catalogue; `WORKFLOW_CONCURRENCY_VIOLATION` and `DATABASE_DISCONNECTED`, which no code returns, leave it, and a stale draft save is `DRAFT_CONCURRENCY`. `UPSTREAM_UNAVAILABLE` names every upstream that can cause it. `CONNECTOR_TASK_HAS_ASSIGNMENT` is code 49. The registry lists the credential revoke route and the three connector alias routes, with the internal routes under `/api/v1/internal`. A nested subprocess is `NESTED_SUBPROCESS_NOT_SUPPORTED`; an XXE or token-bomb document is a `400 INVALID_BPMN_XML`; readiness reports the cache as `degraded` and stays ready. The GUC middleware paragraph names the identity middleware and `WithValidatedGUCSet`. Migrations run by the golang-migrate runner, the local database is PostgreSQL 18, the make target is `migrate`, and no static-site generator exists (Appendix D). The LLD has a table of contents and §1.5.5 to §1.5.7 sit inside §1.5. The README endpoint table lists every route, and the smoke test states what it covers. |
| 1.80 | 2026-11-03 | **The outbound transport and the lint gate follow the platform-library rules** (§6.2.2). The outbound HTTP transport starts its client span and injects the trace context through the platform tracing library, not through an OpenTelemetry instrumentation package. |
| 1.81 | 2026-11-03 | **The latency numbers are stated once** (§9.1, §9.3). §9.1 listed endpoint targets that disagreed with §9.3's table (list 100 ms against 30 ms, draft save 50 ms against 100 ms, publish 800 ms against 500 ms, validation 200 ms against 300 ms). §9.3's per-endpoint table is the binding set; §9.1 keeps the upload-and-parse sizing and states that the shipped alerts are the service-wide guards at 2 s and 25 s. |
| 1.82 | 2026-11-03 | **The allowed-elements response matches the compiler** (§4.1.2 Tier 2 notes). The shared allowlist and the `/bpmn/allowed-elements` response no longer name `eventBasedGateway` and `intermediateCatchEvent`; the compiler still refuses both. The service pins `workflow-models` `v2.1.1-rc.1`. |
| 1.83 | 2026-11-06 | **BPMN validation and the version diff state what the compiler does** (§3.1.4 codes 15, 17, 26, 27, 34 and 38; §3.3.12.1; §3.3.14; §3.3.18; §4.1.2; §4.2; §4.4). A stored version or module version whose XML cannot be parsed answers 400 INVALID_BPMN_XML. A version diff uses each version's stored compiled plan, recompiles when it cannot be read, and answers 422 BPMN_VALIDATION_FAILED when a version cannot be built. A document with one process that is not ignored runs it whether or not it is marked executable. A plan over 1000 stages is refused with TASK_LIMIT_EXCEEDED. A task typed `connector:` with no name is not a connector task. A message flow naming an undeclared message is an error, a send task takes its message name from its messageRef alone, and a message flow may connect only participants and the listed element kinds. A loop whose only exit is a parallel gateway is UNGUARDED_LOOP. Only a message boundary event may end its path without an outgoing flow. |
| 1.84 | 2026-11-06 | **Publish order, locking, numbering and idempotency scope match the service** (§3.1 Idempotency; §5.1; §5.2; §5.8). Publish checks structural divergence before assignee eligibility. Publish and promote run in one serializable transaction with retry and take no separate row lock. The next version number is the highest among published and archived versions plus one. A publish that loses a race to another publish of the same draft is 409 INVALID_VERSION_STATUS, and a clash on the version-number index is 409 DRAFT_CONCURRENCY. Idempotency-Key covers POST, PUT and the deletes of drafts, modules and starters, and exempts validate and the credential delete. |
| 1.85 | 2026-11-06 | **Event ingest status and shutdown after a listener failure match the service** (§1.6.1; §3.3.17; §9.2). The internal event ingest endpoint answers every processing failure with 500, an unavailable database included; the 503 rule of §9.2 applies to the public API. A failed listener marks the service draining and stops it at once, without the drain delay, then exits non-zero. |
| 1.86 | 2026-11-06 | **Validate response, health body, id spelling and length limits match the service** (§3.1 Idempotency and Identifiers; §3.1.3 code 16; §3.1.4 codes 6 and 46; §3.3.12; §3.3.15; §3.4.1; §4.1.2; §5.5; §10.15). POST /workflows/validate answers 200 whenever the document can be read, lists its results as `issues` with a severity, and is_valid is false when any issue has error severity, a missing namespace included; XML that cannot be parsed is 400 INVALID_BPMN_XML. GET /healthz answers status `ok`, GET /readyz `OK`. A path or query id is read in any UUID spelling and answered in the lower-case hyphenated form. The limits on a condition expression (4096), candidate groups (256) and an alias path template (2048) count bytes of UTF-8 text. |
| 1.87 | 2026-11-06 | **Membership revocation, publish without a membership address and the startup database fallback match the service** (§1.7.1; §5.1 assignee eligibility; §7.4.2; §7.4.3; §7.4.5; §12). A revocation marks every draft and published version that names the user as a default assignee as not valid and leaves archived versions unchanged. A version that no longer exists is skipped; any other read or write failure stops the event with 500 before tasks are paused. Each version is invalidated in its own write, and redelivery converges on the same state. ORG_MEMBERSHIP_BASE_URL is required in every environment except dev, where publish skips the eligibility check when it is unset. DATABASE_FALLBACK_URL is optional and is used at startup only, for the application pool. |
| 1.88 | 2026-11-06 | **Identity header spelling and refusal, the publish conflict field and the module scope read match the service** (§3.1 identity headers and the DRAFT_CONCURRENCY entry; §3.3.18). `x-tenant-id` and `x-user-id` are read in any UUID spelling and carried in lower-case hyphenated form; a missing or blank header is refused with 401 UNAUTHORIZED in the service's problem format before the shared authentication step, tenant first. A refused draft save carries current_record_version and a refused publish does not. Adding, publishing or archiving a module version reads the module with its active version first to settle the caller's scope. |
| 1.89 | 2026-11-06 | **The shared middleware library is platform-gincommon/v2 v2.3.0** (§1.1; §1.6.1 shutdown order). Every import of the library, the logger package included, carries the `/v2` module path. |
| 1.90 | 2026-11-08 | **Statuses, validation rules, module archive, draft save, connector input and idempotency match the service** (§1.6.1; §3.1 identifiers, absent values, input validation and the error catalogue; §3.1.3 codes 6, 7, 9 and new 21; §3.1.4 codes 2, 4, 6, 19, 22, 25, 26, 38, 41 and 48; §3.3.1; §3.3.3; §3.3.3.1; §3.3.4.1; §3.3.6; §3.3.7; §3.3.9; §3.3.13; §3.3.14; §3.3.17; §3.3.18; §3.3.19; §4.1.2; §4.2; §4.3; §4.4; §5.1; §5.3; §5.4; §5.6.3; §7.4.1; §7.4.6; §9.2; §10.8; §10.15). Archiving a module is refused with `409 MODULE_IN_USE`, listing each use, while a published workflow version holds the module or a workflow draft calls it. A draft save refuses text that is not well-formed XML with `400 INVALID_BPMN_XML` and clears the stored validation errors. The plan-quota `403` carries a fixed detail and `plan_code`, `limit` and `current_count`. A name or key of only whitespace and a NUL character in free text are `422 INVALID_INPUT`. Listing the versions of a missing workflow or module, publishing a version of another workflow and a version insert for a deleted workflow answer `404`; a missing draft of an existing workflow is `DRAFT_NOT_FOUND`. A passed request deadline, a disconnected caller, exhausted serialization retries, an unreadable Org & Membership answer and any error that includes an upstream outage answer `503`. The internal event ingest acknowledges an unknown type with `200` without decoding its payload. Idempotency keys come from the parsed ids, the administrative role is checked before a stored answer is replayed, and the JSON media type is compared without regard to case. A connector alias base URL refuses a query or fragment and its path follows the path-template rules; a credential field name is at most 128 characters; the tenant purge leaves credentials pending when no secrets store exists. Validation refuses a flow with an empty source or target, two identical flows out of a gateway, a property written twice on one element, a call that repeats an input, and a revert whose way back reaches a call, a sub-process or no task on any branch; a task listed in two lanes takes the first lane, a boundary into a sub-process whose tasks all sit in ignored lanes targets the lane, namespaces are read from real declarations, `cancelActivity` `0` is non-interrupting on every host, and a gateway elected as the implicit start is exempt from the incoming-flow check. A stage added or removed is a structural change in the version diff. A refused module upload lists blocking findings only, a response field with no value is left out, list ties are ordered by id and search terms match literally. |
| 1.91 | 2026-11-08 | **The texts of 404 and 409 answers, 405 answers, workflow list filter values, the version comparison of role and due date, and the department-scoped pause match the service** (§1.2; §1.6.1; §3.1 idempotency, standard error patterns and the error catalogue; §3.3.1; §3.3.14; §3.4.2; §4.3; §5.3; §7.3; §7.4.2; §7.4.5). The `detail` of a 404 or 409 problem is one fixed text per code and carries neither the internal error chain nor an identifier from the request. A path that a route serves for other methods only answers `405 METHOD_NOT_ALLOWED` with an `Allow` header, and a path with a trailing slash answers `404` without a redirect; both come before authentication. The `is_valid`, `has_draft` and `status` filters of the workflow list accept only `true` and `false`, and `active` and `archived`, and any other non-empty value is `400 INVALID_INPUT`. The Idempotency-Key limit is 256 bytes. The version comparison lists a changed required role in `stage_changes` as a structural change that needs `force_publish_structural`, and a changed due date in `metadata_changes`, which leaves the change type `METADATA_ONLY`. A department revocation sends the revoked department in the pause-tasks body, so Execution pauses only the instances that hold the user's task in that department; a removal from the tenant sends none and pauses every instance that holds a task of the user. The `Idempotency-Key` is any text of at most 256 bytes; a random UUID v7 is recommended, not required. |
| 1.92 | 2026-11-11 | **Request handling and error answers** (§1.2; §1.6.1; §1.9; §3.1; §3.1.3; §3.3; §3.4; §4.1.5; §5.5; §5.7; §8.3; §9.2; §9.3; §10.8; §10.15; §11.2). A request body is capped at 10 MiB. A stored idempotent response is looked up by tenant, user, method, path and key, and the checksum covers the body and `If-Match`. A database outage and an unreachable OpenBao answer `503 UPSTREAM_UNAVAILABLE`; `500 INTERNAL_ERROR` is an error the service cannot classify. A validation failure carries `invalid_params`. A save refused because another save holds the draft-edit lock answers `409 DRAFT_CONCURRENCY` without `current_record_version`. A version under a workflow that does not own it is `404`. List fields are empty arrays, never `null`. The authenticated chain runs the identity header check, shared authentication, identity parsing, the body limit and the content-type check in that order. The Org & Membership client treats any non-200 answer as an unavailable dependency and retries a transport error or a `5xx` up to three attempts. The transactions that retry on a serialization failure are listed. A version clone runs in one serializable transaction that retries on a serialization failure. The Valkey client bounds opening a connection at 2 s and each command at 1 s, and a timeout is a cache miss. After a compiled plan is cached, the version is read again and the entry is removed when the version is no longer published. |
| 1.93 | 2026-11-11 | **BPMN validation and compilation rules** (§3.1.4; §4.1.2; §4.2; §4.4; §3.3.18). The call-graph checks follow only the calls of processes that run. An error inside a library module is reported on every call that reaches it, with the route of calls. A boundary event has exactly one event definition. A duration follows ISO 8601 with upper-case designators and no years or months. A process with an implicit root may end without an end event, and each element type states the flows it needs. A boundary event is its own reachability starting point. The forward branch of a gateway with revert back-edges carries `Terminates` when the forward flow leads directly to an end event. The handler table lists the registered node types. A module file holds exactly one top-level process. An unknown `bindingType` is `UNRESOLVED_CALLED_ELEMENT` on the call. When no single process can be chosen to run, validation reports the root problem and the call-graph problems only. An error about the whole body of a sub-process names the sub-process. For a version that is not a draft, a call without a pin resolves to the highest module version the version records, a call with a pin resolves only to that version, and the live library is never consulted. |
| 1.94 | 2026-11-11 | **Endpoint behaviour, startup and operations** (§1.6.1; §1.6.2; §1.7; §1.8; §3.1; §3.2; §3.3; §3.4; §5.2; §5.4; §5.6.4; §6.1.1; §7.4.6; §10.15; §10.17; §11.1). A blank workflow name is refused on create and clone, and a draft save keeps a name as sent. The workflow read, version list, export, diff, clone and draft save state their fields and ordering. Module endpoints state the scope values, the version ownership rule, the cases without an active version, the publish rules and the order of usages. A starter resolves library calls against the scope it is created in, and warnings do not block it. Startup states the required settings, the defaults and the value parsing; shutdown runs in a fixed sequence; the `-healthcheck` argument is stated; readiness answers draining first; the documentation routes exist in `dev` only. Alias host matching and methods, the purge settings and the metric catalogue rows are stated. Creating a workflow validates the BPMN before the plan limit is read. `POST /workflows/validate` runs the structural rules first and the publish checks only when those report no error. A new draft carries the active version's BPMN only, is marked valid, and has no plan, hash or module references. The connector registry is one object keyed by connector type, and revoking a credential that has no secret answers `204`. The element allowlist is returned unfiltered. |
| 1.95 | 2026-11-11 | **The plan table read refuses bad catalogue data** (§5.6.4). A negative limit and a plan code that repeats after trimming and lower-casing fail the whole read. |
| 1.96 | 2026-11-11 | **The template limit can come from Entitlements** (§1.6.2; §3.1; §3.1.3; §3.3.11; §4.1.7; §5.6.1; §5.6.2; §5.6.3; §5.6.4; §8.1; §11.1). With `ENTITLEMENTS_BASE_URL` set, the limit is read per tenant from the Commercial service's effective set, so per-tenant overrides apply and `x-plan` is not used. A limit not read within `ENTITLEMENTS_FRESHNESS_BOUND` answers `503 UPSTREAM_UNAVAILABLE`. Without the address the plan table stays the source. |
| 1.97 | 2026-11-11 | **Internal calls carry the system caller identity and no shared token** (§1.4; §3.4; §8.2; §11.1; glossary). The internal routes admit a request whose `x-tenant-roles` holds `iam-system` and whose `x-user-id` is set, and answer `401 UNAUTHORIZED` otherwise; mutual TLS, an authorization policy and the NetworkPolicy decide who can call. `INTERNAL_API_TOKEN` and `EXECUTION_SERVICE_TOKEN` no longer exist, and this service sends the same identity to the Execution Service. |
| 1.98 | 2026-11-11 | **Connector input rules** (§3.1; §3.2; §10.15). A connector credential value of only whitespace is refused with `400 INVALID_INPUT`, and the value is still stored as sent. `POST /connectors/credentials` joins the routes that ignore `Idempotency-Key`, so no fingerprint of the secret is cached. An alias path template also refuses `#` and the percent-encoded forms of the characters it already refuses. |
| 1.99 | 2026-11-11 | **A boundary path that rejoins the main flow** (§4.2). A boundary path that continues into a node the main flow compiled raises no warning at publish and runs only its first department; the extension that lets it rejoin stays deferred. |
| 1.100 | 2026-11-11 | **Alias path rules, the duplicate gateway flow code, the draft name and the raw-path router** (§1.6.1; §3.1; §3.1.4 code 41 and new code 50; §3.3.6; §10.15). The base URL path and the alias path template share one check, in the plain form and percent-decoded up to three rounds: no `..`, `@`, backslash, whitespace or control character, and `//` anywhere in a base path but only as a prefix in a template. A template is also refused for `"`, `<`, `>`, `^`, a backtick, `|`, an unterminated `{`, a bad `%` escape, `;` in the query and an unparsable query. A gateway with two or more flows to the same target is `DUPLICATE_SEQUENCE_FLOW`, and `SPLIT_WITHOUT_GATEWAY` covers elements other than gateways. A draft save that carries a name of only whitespace is `422 INVALID_INPUT`, as on create, and an omitted name keeps the stored name. The router matches the raw path and answers `404` for any path that contains an encoded slash. |
| 1.101 | 2026-11-11 | **Readiness, purge, outbound clients, startup log, metrics and the default for a handled event type** (§1.2; §1.6.1; §1.6.2; §1.9; §3.3.16; §3.3.17; §6.1.1; §7.4.1; §7.4.6). The startup check and the `/readyz` ping use a separate one-attempt Valkey client while the main client keeps the default retries; a failed ping is logged at Warn and counted, and `/readyz` still answers `200` with `"cache":"degraded"`. A real purge failure is recorded even when shutdown stops the same pass, a failure of the listing of the tenants due counts as a purge failure, and shutdown waits for the violation exporter and the purger before the pools drain. Outbound clients never follow a redirect, so a `3xx` is the answer and counts as a failed call. Startup logs the plan limit source it chose and warns when none is configured. A handled event type with no case answers `500 INTERNAL_ERROR`. The metric catalogue lists the readiness ping failures, the refused system caller and the Entitlements call errors, stale answers, oldest served age and read panics. |
| 1.102 | 2026-11-11 | **The Entitlements limit cache** (§3.1; §5.6.4; §6.1.1). Each replica keeps the limit per tenant with a TTL varied by 20% either way. A limit older than its TTL and within the freshness bound is served at once while one background read per tenant renews it. A refresh does not start while one runs or inside a jittered failure backoff. A caller with no limit within the bound waits for the read and a failed read answers `503 UPSTREAM_UNAVAILABLE`. At most 32 reads run at once per replica, a reader panic is a failed read, and the cache holds at most 10,000 entries. The answer must carry the asked tenant's `tenant_id`, and data after the first JSON value is refused. Startup stops for a TTL of zero or less and for a bound below the TTL. |
| 1.103 | 2026-11-11 | **One authorization rule per internal route group** (§3.3.17; §3.4; §7.4.1; §8.1; §8.2; §11.1). The authorization policy holds a rule for each internal route group: `events`, `compiled-plans`, `connector-alias-read` and `connector-alias-write`, each with its own callers. The chart refuses to render with the policy off for `staging` and `prod` unless it is explicitly allowed. The policy needs a sidecar with mutual TLS, and `PeerAuthentication` is Platform's. |
| 1.104 | 2026-11-11 | **The Entitlements stale window ends at twice the TTL, and the NetworkPolicy admits the alias writer** (§3.4; §5.6.4; §6.1.1; §11.1). A limit older than its TTL is served while one background read renews it only up to twice its jittered TTL, and never past the freshness bound. An older limit makes the caller wait for the read; when that read fails, the held limit is served only inside the freshness bound and counts as a stale serve. A lowered limit or a revoked grant is visible after at most about twice the TTL while the upstream is healthy. This replaces the rule of rev 1.102 that served the held limit for the whole freshness bound. The NetworkPolicy admits each named caller pod, and an entry with a `namespaceSelector` is admitted from its own namespace, which admits the alias writer. |
| 1.105 | 2026-11-13 | **Gateway headers, library-written errors and the event ingest specified** (§1.4; §1.6.1; §1.6.3; §3.1; §3.3.17; §4.2 Parser-to-DSL Mapping Example; §7.4.1; §7.4.5; §8.1; §8.2; Appendix E). The earlier text listed headers the service does not read and the flat error envelope of earlier library versions. `x-departments` and `x-feature-flags` are not read, because template rights come from `x-tenant-roles` and department membership matters only for default assignees, which publish checks with Org & Membership. `x-request-id` takes 1 to 128 characters of `[a-zA-Z0-9._-]`; `X-Request-ID` and `X-Trace-ID` are on every response. The identity limits are in bytes, and the roles header is limited to 4,096 bytes and 64 distinct roles. The library writes the panic `500`, its identity `401`s and a deadline `503` in its own problem format; the deadline answer reaches only a handler that wrote nothing, which is the event ingest. The ingest decodes the whole envelope before reading the type, has no required member, and lists its `401`, `405`, `413` and `503`. The example plan uses the default queue and the three role levels, so it passes the validator. New open item: the planned move of the error bodies to the library's member names. |
| 1.106 | 2026-11-13 | **A contract copy fails only on a breaking change to a route the caller uses** (§3.4; §12). `api/contracts/SOURCES` also names the routes the caller uses, and a copy that differs from the callee's file passes unless the callee breaks one of them. The byte comparison failed every caller's build on any edit to a callee's document, wording included, until each copy was refreshed by hand. |
| 1.107 | 2026-11-30 | **An Entitlements `404` is counted apart** (§5.6.4; the metrics list). Entitlements answers `404` for a tenant whose first set is not computed yet. The request still answers `503 UPSTREAM_UNAVAILABLE`; the error counter gives it the reason `not_found` instead of `status`. |
| 1.108 | 2026-12-02 | **Every HTTP error is platform-gincommon's shared RFC 9457 problem** (§1.6.1, §3.1.2 standard patterns and error catalog, §3.1.3, §3.1.4, §5.6.3, the glossary; the planned item of Appendix E is closed). The service has no error format of its own: `code` is `errorCode`, `invalid_params` is `validationErrors` (`{field, message}`), `trace_id` is `traceId`, the request id is the `X-Request-ID` header only, `tenantId` and `timestamp` are added, and the type URIs are `https://errors.company.com/definition/<slug>` (the library's own codes under `.../platform/<slug>`). A request body that cannot be bound is `400 VALIDATION_FAILED` with the library's fixed messages; an unrouted path or an encoded slash is `404 ROUTE_NOT_FOUND`; a `500` has no detail. A BPMN validation failure carries each element's validation code in the `bpmnErrors` extension. Status codes and every other code are unchanged. |
| 1.109 | 2026-12-02 | **BPMN validation codes are in `validationErrors[].code`; strict bodies, outages and migrations follow platform-gincommon v2.8.0 and platform-pgcommon v2.1.0** (§1.6, §3.1.2, §3.1.3, §3.1.4, §5.x responses, the test strategy). A `422 BPMN_VALIDATION_FAILED` carries each finding as `{field, message, code}` in `validationErrors`; there is no `bpmnErrors` member. A strict request body is refused by the shared strict binding for an unknown field or data after the JSON value (detail `The request body has data after the JSON value.`); field names still match exactly, case included, and an echoed name is cut to 64 characters. A database outage, a cancelled statement, a cancelled request and a passed deadline answer `503 UPSTREAM_UNAVAILABLE`. `migrate` always requires `MIGRATION_DATABASE_URL`. The breaking-change check reports and never fails. |
| 1.110 | 2026-12-03 | **Two creates of one module process id are ordered by a lock** (§3.3.18). The create transaction takes a lock on the process id before it checks and inserts, held until the transaction ends. A tenant create and a global create of one process id at once used to rely on serialization retries alone; when the other create was still in progress, every retry could fail and the request was answered `503 UPSTREAM_UNAVAILABLE`. The second create now waits for the first, then is refused `409 MODULE_PROCESS_ID_CONFLICT`. |
| 1.111 | 2026-12-03 | **A task's due and follow-up dates may be relative to the instance's base date** (§3.1.4 code 45). The validator accepts a `dueDate` or `followUpDate` that is an RFC 3339 date-time or an ISO 8601 duration with an optional sign, such as `-P5D` or `PT4H`, which the Execution Service measures from the base date of the instance (Execution LLD rev 1.184). Any other value is still refused with `INVALID_TASK_SCHEDULE`, whose message names both forms. |
| 1.112 | 2026-12-04 | **Revision 1.111 cites the right Execution revision.** It named Execution LLD rev 1.183; relative dates are Execution LLD rev 1.184. |
| 1.113 | 2026-12-16 | **A calling service reads a workflow and a version's nodes on the internal API** (§3.4, §3.4.3). `GET /api/v1/internal/workflows/:id` and `GET /api/v1/internal/workflows/:id/versions/:version_id/nodes` answer the bodies of the public routes to a system caller, for the tenant of the `tenant_id` query. The Tender Service's jobs act for a tenant with no user and could not use the public routes. The mesh policy gains the route group `workflow-reads`, which admits the Tender Service. The request log of an internal read names the tenant it read. |
| 1.114 | 2026-12-16 | **Go 1.27 and the current platform libraries** (§1.1). The service builds with Go 1.27.5 on `platform-gincommon/v2` v2.10.2, `platform-pgcommon/v2` v2.2.1 and `platform-events/v2` v2.5.0. CI and the release run OWASP Dependency-Check on `go.mod` and fail at CVSS 7. The CI jobs are those of the IAM services, and the Execution Service's compatibility suite runs in the test job (§12.1). No route, schema or event changes. |
| 1.115 | 2026-12-16 | **The nodes read returns each node's extras and successors** (§3.3.12.2, §3.4.3). Each node of a published version carries `extras`, the properties authored on its task, and `successors`, the node keys that follow it on the forward flow, on the public and the internal route. The Tender Service reads a node's tier from `extras` and finds the step after a Deliverable in `successors`. The designer guide states that the back flow of an approve and reject loop needs a condition, because the Execution Service picks a gateway's path from the task result alone. |
| 1.116 | 2026-12-17 | **Connector catalogue at `workflow-connectors/v2` v2.5.0** (§1.1, §10.14). The `send-email` entry lists `recipients` and `attachments` among its outputs, so a workflow step can map the addresses an accepted mail went to and the files it carried. No route, schema or event changes. |
| 1.117 | 2026-12-20 | **`platform-gincommon/v2` v2.12.0** (§1.1). The observability registry adds entries for the browser SDK and approves the encryption library's metrics. No metric, route, schema or event of this service changes. |
| 1.118 | 2026-12-23 | **`platform-gincommon/v2` v2.13.0 and `platform-events/v2` v2.7.0** (§1.1). The shared library checks the field names of a request body, case included, and names wrong-case and unknown fields together. A body that is not an object is refused with the detail `The request body must be an object.` The problem's `instance` is the request path as received, escapes included. No route, schema or event changes. |
| 1.119 | 2026-12-24 | **`platform-gincommon/v2` v2.13.1** (§1.1). The field names of a strict request body are checked even when the body holds a number too large for a 64-bit float. This closes a gap in which such a body skipped the check. A name repeated within one object is refused with the message `appears more than once`. No route, schema or event changes. |
---

## Appendix E: Open Items

This document had no dedicated Open Items tracker before rev 1.6 — items below are the first entries, following the same `Theme | Item | Owner` convention `execution_service.md`'s own Appendix B already uses.

| Theme | Item | Owner |
| --- | --- | --- |
| Constraint | **A new inbound event type needs the dedup registry introduced with it, unless its handler is idempotent by construction (§2.3.1, §10.9).** The types consumed today converge on the same state when reprocessed, which is why no `processed_event` table exists here. That property belongs to those handlers, not to `POST /internal/events`, so it has to be re-established — or the registry built, as the Execution Service has — whenever the inbound surface grows. | Definition Service team, at the time a third inbound type is added |
| Deferred | **Declared start variables.** A workflow declares no variables it needs at start, so the node read (§3.3.12.2) lists only what the Execution Service checks at start: each human task's department, role level and default users. Declaring start variables — on the start event, compiled into the plan and checked at instance start — spans this compiler, workflow-models and the Execution Service. | Definition + Execution Service teams, once a caller needs it |
| Deferred | **A boundary path that rejoins the main flow runs only its first department.** A boundary carries its path as `Steps`, but a path that continues into a node the main flow compiled carries none and names only its `TargetDept`, whose department runs alone; expressing a continuation into the main flow needs the path's steps to end by naming the node they rejoin. | Definition + Execution Service teams |
| Deferred | **Module/starter library's product shape (§10.16).** Designed here as "just another versioned BPMN entity" (module) or a simple CRUD row (starter). If the intended UI turns out to be CMS-like — cross-tenant search, tagging, thumbnails, marketplace-style discovery across a large catalog — that product shape could justify pulling this back into a dedicated service later, independent of the data-ownership reasoning that put it here. Not pre-built for; revisit once real product/UI requirements exist. | Definition Service team + product, once UI requirements are known |
| ~~Security~~ | ~~**`POST /connectors/credentials` has no role check despite being documented Admin-only (§3.2, `workflow_connectors.md` §4.3/§6.2).**~~ **Resolved 2026-08-24**: `WriteConnectorCredential` now gates on `requireAdmin` before writing, mirroring `execution_service`'s own `adminRoles`/`requireAdmin` pattern. | Definition Service team |
| ~~Cross-team~~ | ~~**Global-catalog write path for `workflow_module`/`workflow_template` (§10.16) needs its `platform_operator`-gated handler + `BYPASSRLS`-role wiring actually built**~~ **Resolved 2026-08-26**: Module CRUD, Template CRUD, the RLS DDL, and a genuinely new second (`SYSTEM_DATABASE_URL`) pool + `platform_operator` handler-layer gate all shipped — see §10.16's "Implemented" note and Appendix A's implementation note below the module/template RLS block for the two corrections made to the original design along the way. **Not resolved**: the `platform_operator` role/claim source itself is still provisional (see §10.16) — needs sign-off from whoever owns the gateway/IAM claim contract before this path can be trusted in a real environment; tracked as a new row below. | Definition Service team |
| Cross-team | **`platform_operator` role/claim source is unconfirmed.** `isPlatformOperator`/`requirePlatformOperator` (mirroring `isAdmin`/`requireAdmin`) check the same `rc.Roles` the gateway populates per-tenant via `x-tenant-roles` — but no code anywhere available locally (`platform-gincommon`, this service, or elsewhere) defines a `platform_operator` claim or confirms how a claim that's inherently cross-tenant would ever appear in a per-tenant header. Built as the most reasonable default; the global-write path (§10.16) isn't trustworthy in a real environment until this is confirmed one way or the other. | Gateway/IAM claim-contract owner |
| ~~Cross-team~~ | ~~§7.4.2's `UserDeleted` transitive-coverage claim is unconfirmed against IAM's own spec: a full tenant-membership removal arrives as `MembershipRevoked`, which carries no `department_id`, and this service subscribed to `DepartmentMembershipRevoked` only.~~ **Closed on this side (§7.4.5).** `MembershipRevoked` is handled directly: a tenant-wide removal invalidates every published version where the user is a default assignee, with no department filter, then calls the same `PauseUserTasks` gRPC the department-scoped handler does. **RESOLVED (rev 1.16 — Org & Membership emits both).** A single-user removal emits `DepartmentMembershipRevoked` per department and `MembershipRevoked` at tenant level (confirmed with IAM's Tender question set, item 20, citing O&M §15.2.2), so the department-scoped handler is redundant belt-and-braces rather than a coverage gap. Full tenant offboarding emits only `TenantMembershipsPurged`, which this service consumes only to record the tenant for the purge (§7.4.4, §7.4.6). | Closed |
