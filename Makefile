SHELL := /bin/bash

# Auto-load .env if present so make targets pick up DATABASE_URL etc. without
# requiring `source .env` in the shell first.
ifneq ($(wildcard .env),)
  include .env
  export
endif

# Every go command runs the Go version go.mod names, whatever Go is installed (CI's setup-go
# reads the same line), so local runs and CI build with one toolchain.
GO_VERSION   := $(shell sed -n 's/^go //p' go.mod)
export GOTOOLCHAIN := go$(GO_VERSION)

SQLC_VERSION         := v1.31.1
OASDIFF_VERSION      := v1.32.1
MOCKGEN_VERSION      := v0.6.0
GOLANGCI_VERSION     := v2.16.0
GOVULNCHECK_VERSION  := v1.11.0
GOARCHLINT_VERSION   := v1.15.0
HADOLINT_VERSION     := v2.12.0
TRIVY_VERSION        := 0.71.2

# Docker images pulled by integration tests via testcontainers-go.
# Run `make tools-integration` once to warm the local Docker image cache.
TESTCONTAINERS_POSTGRES_IMAGE    := postgres:18-alpine
TESTCONTAINERS_VALKEY_IMAGE      := valkey/valkey:9.2-alpine

TOOLS_DIR          := .tools
BIN_DIR            := bin
COVERAGE_DIR       := .coverage
MODULE             := github.com/BCBP-SOLUTIONS-FZC-LLC/workflow-definition-service

SQLC               := $(TOOLS_DIR)/sqlc
OASDIFF            := $(TOOLS_DIR)/oasdiff
MOCKGEN            := $(TOOLS_DIR)/mockgen
GOLANGCI           := $(TOOLS_DIR)/golangci-lint
GOVULNCHECK        := $(TOOLS_DIR)/govulncheck
GOARCHLINT         := $(TOOLS_DIR)/go-arch-lint
HADOLINT           := $(TOOLS_DIR)/hadolint
TRIVY              := $(TOOLS_DIR)/trivy

BUILD_VERSION      ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS            := -X main.version=$(BUILD_VERSION)

COVER_PROFILE      := $(COVERAGE_DIR)/coverage.out
COVER_HTML         := $(COVERAGE_DIR)/coverage.html
# Exclude generated packages (sqlc db/, mockgen mocks/), the postgres adapter
# (integration-tested separately) from the coverage denominator.
# COVER_EXCLUDE_PKG: end-anchored, used to filter `go list` package paths.
# COVER_EXCLUDE_FILE: path-prefix form, used to filter coverage profile lines (which
#   contain /package/file.go:... rather than ending at the package name).
COVER_EXCLUDE_PKG  := /postgres/db$$\|/postgres$$\|/mocks$$\|/inbound/http$$
COVER_EXCLUDE_FILE := /postgres/db/\|/postgres/\|/mocks/\|/service/noop_logger.go\|/inbound/http/asyncapi.go\|/inbound/http/swagger
COVER_THRESHOLD    := 95  # target 97%; postgres adapter and generated pkgs excluded
# Per-package floors: packages not listed must meet COVER_THRESHOLD.
# internal/adapter/inbound/http: AsyncAPI renderer is 500 lines of HTML template
# logic only exercisable via a live dev server; swagger handlers are trivially tested.
COVER_PKG_FLOORS   := cmd/stub/catalog:90 \
                      cmd/stub/membership:94 \
                      internal/adapter/inbound/http:3 \
                      internal/adapter/outbound/http:85 \
                      internal/bpmn_compiler:90 \
                      internal/bpmn_compiler/element:75 \
                      internal/config:90

.PHONY: platform-guards blackbox blackbox-up blackbox-down alerts-test helm-check metrics-lint metrics-inventory all tools tools-integration generate generate-sqlc mock contract-check contract-check-test contract-breaking design-sync-check design-sync-check-test \
        build migrate test test-integration test-ci merge-coverage \
        cover cover-func cover-html cover-gaps cover-check cover-check-pkg \
        arch-lint lint lint-fix vuln \
        tidy fmt-check fix check \
        setup install-hooks \
        docker-up docker-down docker-reset \
        docker-build docker-lint docker-trivy docker-check pin-base-images \
        clean help

all: generate build


## tools: Install all dev tooling into .tools/
tools:
	@mkdir -p $(TOOLS_DIR)
	GOBIN=$(PWD)/$(TOOLS_DIR) go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	GOBIN=$(PWD)/$(TOOLS_DIR) go install github.com/oasdiff/oasdiff@$(OASDIFF_VERSION)
	GOBIN=$(PWD)/$(TOOLS_DIR) go install go.uber.org/mock/mockgen@$(MOCKGEN_VERSION)
	@curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/HEAD/install.sh \
		| sh -s -- -b $(PWD)/$(TOOLS_DIR) $(GOLANGCI_VERSION)
	GOBIN=$(PWD)/$(TOOLS_DIR) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	GOBIN=$(PWD)/$(TOOLS_DIR) go install github.com/fe3dback/go-arch-lint@$(GOARCHLINT_VERSION)
	@OS=$$(uname -s); ARCH=$$(uname -m); \
	if [ "$$OS" = "Darwin" ]; then \
	    if command -v brew >/dev/null 2>&1; then \
	        brew install hadolint >/dev/null && cp "$$(brew --prefix)/bin/hadolint" $(TOOLS_DIR)/hadolint; \
	    else \
	        echo "hadolint: brew not found on macOS — install manually: brew install hadolint"; exit 1; \
	    fi; \
	else \
	    curl -sSfLo $(TOOLS_DIR)/hadolint \
	      "https://github.com/hadolint/hadolint/releases/download/$(HADOLINT_VERSION)/hadolint-$$OS-$$ARCH" && \
	    chmod +x $(TOOLS_DIR)/hadolint; \
	fi
	@OS=$$(uname -s); ARCH=$$(uname -m); \
	if [ "$$OS" = "Darwin" ] && [ "$$ARCH" = "arm64" ]; then TRIVY_OS_ARCH="macOS-ARM64"; \
	elif [ "$$OS" = "Darwin" ]; then TRIVY_OS_ARCH="macOS-64bit"; \
	elif [ "$$ARCH" = "aarch64" ] || [ "$$ARCH" = "arm64" ]; then TRIVY_OS_ARCH="Linux-ARM64"; \
	else TRIVY_OS_ARCH="Linux-64bit"; fi; \
	curl -sSfLo /tmp/trivy.tar.gz \
	  "https://github.com/aquasecurity/trivy/releases/download/v$(TRIVY_VERSION)/trivy_$(TRIVY_VERSION)_$$TRIVY_OS_ARCH.tar.gz" && \
	tar -xzf /tmp/trivy.tar.gz -C $(TOOLS_DIR) trivy && rm /tmp/trivy.tar.gz
	@echo "✓ tools installed to $(TOOLS_DIR)/"

## tools-integration: Pre-pull Docker images used by integration tests (testcontainers-go)
tools-integration:
	docker pull $(TESTCONTAINERS_POSTGRES_IMAGE)
	docker pull $(TESTCONTAINERS_VALKEY_IMAGE)
	@echo "✓ Docker images ready for integration tests"


## generate: Run sqlc (queries → postgres/db/)
generate: generate-sqlc

generate-sqlc:
	@echo "→ sqlc generate"
	$(SQLC) generate
	@echo "sqlc output written to internal/adapter/outbound/postgres/db/"

## mock: Regenerate GoMock stubs for all core/port interfaces
mock:
	@echo "→ mockgen"
	@mkdir -p internal/core/port/mocks
	$(MOCKGEN) -source=internal/core/port/repository.go \
	           -destination=internal/core/port/mocks/repository_mock.go \
	           -package=mocks
	$(MOCKGEN) -source=internal/core/port/cache.go \
	           -destination=internal/core/port/mocks/cache_mock.go \
	           -package=mocks
	$(MOCKGEN) -source=internal/core/port/services.go \
	           -destination=internal/core/port/mocks/services_mock.go \
	           -package=mocks
	$(MOCKGEN) -source=internal/core/port/transactor.go \
	           -destination=internal/core/port/mocks/transactor_mock.go \
	           -package=mocks
	@echo "✓ mocks written to internal/core/port/mocks/"


## build: Compile server binary to bin/server
build:
	@mkdir -p $(BIN_DIR)
	go build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/server ./cmd/server
	@echo "✓ binary: $(BIN_DIR)/server"

## migrate: Apply DB schema migrations and exit. Run before the server.
migrate:
	go run ./cmd/server migrate

## dev: Run the server locally (requires .env to be populated).
dev:
	go run ./cmd/server

## test: Run unit tests with race detector and coverage (internal, cmd, test/unit, test/contract)
test:
	@mkdir -p $(COVERAGE_DIR)
	go test -race -count=1 \
	    -coverpkg=$$(go list ./internal/... ./cmd/... | grep -v '$(COVER_EXCLUDE_PKG)' | tr '\n' ',' | sed 's/,$$//') \
	    -coverprofile=$(COVERAGE_DIR)/unit.out -covermode=atomic \
	    ./internal/... ./cmd/... ./test/unit/... ./test/contract/...
	@grep -v '$(COVER_EXCLUDE_FILE)' $(COVERAGE_DIR)/unit.out > $(COVERAGE_DIR)/unit.out.filtered && mv $(COVERAGE_DIR)/unit.out.filtered $(COVERAGE_DIR)/unit.out
	@go tool cover -func=$(COVERAGE_DIR)/unit.out | awk '/^total:/{print "total:", $$NF}'

## test-integration: Run integration tests — spins up containers via testcontainers-go (no make docker-up needed)
test-integration:
	@mkdir -p $(COVERAGE_DIR)
	TESTCONTAINERS_RYUK_DISABLED=true \
	go test -race -count=1 -timeout 30m -tags integration \
	    -coverpkg=$$(go list ./internal/... ./cmd/... | grep -v '$(COVER_EXCLUDE_PKG)' | tr '\n' ',' | sed 's/,$$//') \
	    -coverprofile=$(COVERAGE_DIR)/integration.out \
	    -covermode=atomic \
	    ./test/integration/... ./test/e2e/... ./cmd/server/...
	@grep -v '$(COVER_EXCLUDE_FILE)' $(COVERAGE_DIR)/integration.out > $(COVERAGE_DIR)/integration.out.filtered && mv $(COVERAGE_DIR)/integration.out.filtered $(COVERAGE_DIR)/integration.out
	@go tool cover -func=$(COVERAGE_DIR)/integration.out | tail -1

## merge-coverage: Merge unit + integration profiles into coverage.out (max-count-per-block strategy)
merge-coverage:
	@python3 .github/scripts/merge_coverage.py $(COVERAGE_DIR)/unit.out $(COVERAGE_DIR)/integration.out > $(COVER_PROFILE)
	@echo "✓ $(COVER_PROFILE) merged from unit + integration suites"

# Black-box checks against the stack .github/scripts/blackbox-stack.sh starts. `make blackbox` runs both; the CI test job runs it.
API_BASE        ?= http://localhost:8080
METRICS_BASE    ?= http://localhost:9091
SCENARIO_TENANT ?= 11111111-1111-4111-8111-111111111111
SCENARIO_USER   ?= 018f2d3c-0000-7000-8000-0000000000a1
SCHEMATHESIS_VERSION := 4.33.2
FUZZ_SEED ?= 1

## blackbox-up: Build and start the stack the black-box checks run against (Postgres, Valkey, the real peers from their images, the service)
blackbox-up:
	@.github/scripts/blackbox-stack.sh up

## blackbox-down: Stop the black-box stack
blackbox-down:
	@.github/scripts/blackbox-stack.sh down

## blackbox: Start the stack, run hurl and fuzz-api against it, stop it
blackbox:
	@trap '$(MAKE) --no-print-directory blackbox-down' EXIT; \
	$(MAKE) --no-print-directory blackbox-up && \
	$(MAKE) --no-print-directory hurl && \
	$(MAKE) --no-print-directory fuzz-api

## hurl: Run the Hurl scenarios in test/hurl against the running stack (needs hurl: brew install hurl)
hurl:
	@command -v hurl >/dev/null || { echo "hurl is not installed: brew install hurl"; exit 1; }
	hurl --test --jobs 1 --variable host=$(API_BASE) --variable metrics=$(METRICS_BASE) \
	    --variable tenant=$(SCENARIO_TENANT) --variable run=$$(date +%s) \
	    -H 'x-tenant-id: $(SCENARIO_TENANT)' -H 'x-user-id: $(SCENARIO_USER)' \
	    -H 'x-tenant-roles: tenant_admin' -H 'x-plan: enterprise' test/hurl/*.hurl
	hurl --test --jobs 1 --variable host=$(API_BASE) --variable tenant=$(SCENARIO_TENANT) \
	    --variable run=$$(date +%s) test/hurl/auth/*.hurl

## fuzz-api: Fuzz every route of the public spec with Schemathesis against a running local stack; it writes data, so use a throwaway database (needs uv)
fuzz-api:
	@command -v uvx >/dev/null || { echo "uv is not installed: brew install uv"; exit 1; }
	@mkdir -p $(COVERAGE_DIR)/schemathesis
	uvx --from schemathesis==$(SCHEMATHESIS_VERSION) schemathesis run docs/swagger/openapi.yaml --url $(API_BASE) \
	    -H 'x-tenant-id: $(SCENARIO_TENANT)' -H 'x-user-id: $(SCENARIO_USER)' \
	    -H 'x-tenant-roles: tenant_admin' -H 'x-plan: enterprise' \
	    --max-examples 20 --workers 1 --seed $(FUZZ_SEED) --generation-deterministic \
	    --phases examples,coverage,fuzzing --report junit --report-dir $(COVERAGE_DIR)/schemathesis

## test-ci: Run unit + integration suites and merge coverage
test-ci: test test-integration merge-coverage
	@go tool cover -func=$(COVER_PROFILE) | awk '/^total:/{print "total:", $$NF}'

## cover: Print total coverage from last test run (run 'make test-ci' first)
cover:
	@[ -f $(COVER_PROFILE) ] || { echo "no profile — run 'make test-ci' first"; exit 1; }
	@go tool cover -func=$(COVER_PROFILE) | awk '/^total:/{print "total:", $$NF}'

## cover-func: Print per-function coverage breakdown (run 'make test-ci' first)
cover-func:
	@[ -f $(COVER_PROFILE) ] || { echo "no profile — run 'make test-ci' first"; exit 1; }
	@go tool cover -func=$(COVER_PROFILE)

## cover-gaps: Show uncovered and partially-covered functions (run 'make test-ci' first)
cover-gaps:
	@[ -f $(COVER_PROFILE) ] || { echo "no profile — run 'make test-ci' first"; exit 1; }
	@.github/scripts/uncovered.sh $(COVER_PROFILE)

## cover-html: Open HTML coverage report in the browser (run 'make test-ci' first)
cover-html:
	@[ -f $(COVER_PROFILE) ] || { echo "no profile — run 'make test-ci' first"; exit 1; }
	go tool cover -html=$(COVER_PROFILE) -o $(COVER_HTML)
	@echo "✓ report: $(COVER_HTML)"
	@open $(COVER_HTML) 2>/dev/null || xdg-open $(COVER_HTML) 2>/dev/null || true

## cover-check-pkg: Per-package coverage gate — each package must meet its floor (run 'make test-ci' first)
cover-check-pkg:
	@[ -f $(COVER_PROFILE) ] || { echo "no profile — run 'make test-ci' first"; exit 1; }
	@awk \
	  -v module="$(MODULE)/" \
	  -v floors="$(subst \,,$(COVER_PKG_FLOORS))" \
	  -v global="$(COVER_THRESHOLD)" \
	  'BEGIN { \
	    n=split(floors,pairs," "); \
	    for(i=1;i<=n;i++){split(pairs[i],kv,":");thresh[kv[1]]=kv[2]+0} \
	  } \
	  /^mode:/{next} \
	  { \
	    key=$$1; stmts=$$2+0; count=$$3+0; \
	    blk_stmts[key]=stmts; blk_count[key]+=count; \
	    path=key; sub(/:.*$$/,"",path); sub(module,"",path); sub(/\/[^\/]+$$/,"",path); \
	    blk_pkg[key]=path \
	  } \
	  END { \
	    for(key in blk_stmts){ \
	      pkg=blk_pkg[key]; \
	      tot[pkg]+=blk_stmts[key]; \
	      if(blk_count[key]>0) cov[pkg]+=blk_stmts[key] \
	    } \
	    fail=0; \
	    for(pkg in tot){ \
	      if(tot[pkg]==0)continue; \
	      pct=cov[pkg]*100/tot[pkg]; \
	      floor=(pkg in thresh)?thresh[pkg]:global; \
	      if(pct<floor){printf "✗  %-58s %5.1f%% (need %d%%)\n",pkg,pct,floor; fail=1} \
	      else{printf "✓  %-58s %5.1f%%\n",pkg,pct} \
	    } \
	    exit fail \
	  }' $(COVER_PROFILE)

## cover-check: Global + per-package coverage gate (runs unit + integration tests automatically)
cover-check: test-ci cover-check-pkg
	@TOTAL=$$(go tool cover -func=$(COVER_PROFILE) | awk '/^total:/{print $$NF}' | tr -d '%'); \
	echo "total: $${TOTAL}% (floor: $(COVER_THRESHOLD)%)"; \
	if [ $$(echo "$${TOTAL} < $(COVER_THRESHOLD)" | bc -l) -eq 1 ]; then \
		echo "✗ total coverage below $(COVER_THRESHOLD)%"; exit 1; \
	else \
		echo "✓ coverage ok"; \
	fi


## tidy: Run go mod tidy
tidy:
	go mod tidy

## fmt-check: Verify gofmt formatting (read-only; exits non-zero on violations)
fmt-check:
	@files=$$(gofmt -l cmd/ internal/ test/); if [ -n "$$files" ]; then echo "gofmt violations (run 'make fix'):"; echo "$$files"; exit 1; fi

## fix: Auto-fix formatting (gofmt) and lint issues (golangci-lint --fix)
fix:
	@echo "==> gofmt (auto-fix)"
	gofmt -w cmd/ internal/ test/
	@echo "==> lint (auto-fix)"
	$(GOLANGCI) run --fix --build-tags=integration ./cmd/... ./internal/... ./test/...
	@echo "✓ formatting and lint fixes applied"

## check: Verify formatting/lint (read-only), run vet, tests, and coverage gate — full local CI pass
check:
	@echo "==> gofmt"
	@$(MAKE) fmt-check
	@echo "==> lint"
	$(GOLANGCI) run --build-tags=integration ./cmd/... ./internal/... ./test/...
	@echo "==> go vet"
	go vet ./cmd/... ./internal/...
	@echo "==> arch-lint"
	$(MAKE) arch-lint
	@echo "==> platform-guards"
	$(MAKE) platform-guards
	@echo "==> metrics-lint"
	$(MAKE) metrics-lint
	@echo "==> alerts-test"
	$(MAKE) alerts-test
	@echo "==> contract-breaking"
	$(MAKE) contract-breaking
	@echo "==> design-sync-check-test"
	$(MAKE) design-sync-check-test
	@echo "==> contract-check-test"
	$(MAKE) contract-check-test
	@echo "==> test-ci (unit + integration, merged coverage gate)"
	$(MAKE) cover-check
	@echo "✓ all checks passed"

PROMTOOL_IMAGE ?= prom/prometheus:v3.15.0

## alerts-test: Unit-test the alert rules with promtool (a local promtool, else the Prometheus image)
alerts-test:
	@if command -v promtool >/dev/null 2>&1; then promtool test rules deploy/monitoring/app-alerts.test.yml; \
	else docker run --rm --entrypoint promtool -v "$(CURDIR)/deploy/monitoring:/rules:ro" -w /rules \
		$(PROMTOOL_IMAGE) test rules app-alerts.test.yml; fi

## arch-lint: Enforce Clean Architecture import direction via go-arch-lint
arch-lint:
	$(GOARCHLINT) check --project-path .

## platform-guards: Source scans that keep database access, events and the outbox on the platform libraries (complements the depguard lint rules)
platform-guards:
	@bash .github/scripts/check-database-access.sh
	@bash .github/scripts/check-events-platform.sh
	@bash .github/scripts/check-forbidden-events-bypass.sh
	@bash .github/scripts/check-outbox-access.sh

## design-sync-check: Fail if a document kept in the design repository too differs (DESIGN_DIR=<checkout> reads it locally, else GH_TOKEN reads Haroon-BCBP/design)
design-sync-check:
	@.github/scripts/design-sync-check.sh

## design-sync-check-test: Test the design-sync-check script against throwaway directories
design-sync-check-test:
	@.github/scripts/design-sync-check_test.sh

## contract-check: Fail if a copied contract in api/contracts has a breaking change in its source on a route this service calls (routes in SOURCES); the source ref is the same-named branch of the source repo if it exists, else main (CONTRACT_SRC_REF overrides, CONTRACT_SRC_DIR=<checkout> reads it locally)
contract-check:
	@OASDIFF=$(OASDIFF) .github/scripts/contract-check.sh

## contract-check-test: Test the contract-check script against throwaway repositories
contract-check-test:
	@OASDIFF=$(OASDIFF) .github/scripts/contract-check_test.sh

## contract-breaking: Report (never fail on) the breaking changes to api/internal-openapi.yaml and docs/swagger/openapi.yaml against CONTRACT_BASE_REF (default origin/main)
contract-breaking:
	@OASDIFF=$(OASDIFF) .github/scripts/contract-breaking.sh

## lint: Run golangci-lint (read-only; exits non-zero on violations)
lint:
	$(GOLANGCI) run --build-tags=integration ./cmd/... ./internal/... ./test/...

## lint-fix: Run golangci-lint with auto-fix
lint-fix:
	$(GOLANGCI) run --fix --build-tags=integration ./cmd/... ./internal/... ./test/...

## metrics-lint: Observability standard: collector naming, metricslint on a real scrape, alert and doc references, inventory drift
metrics-lint:
	@bash .github/scripts/check-metric-naming.sh
	@bash .github/scripts/metricslint.sh

## metrics-inventory: Regenerate docs/observability/metric-registry.md from the registry and a real scrape
metrics-inventory:
	@METRICS_INVENTORY_WRITE=1 bash .github/scripts/metricslint.sh

## vuln: Run govulncheck to detect known vulnerabilities in dependencies
vuln:
	$(GOVULNCHECK) ./...




IMAGE_TAG ?= local

## docker-build: Build the service container image (requires GO_PRIVATE_TOKEN in env)
docker-build:
	docker buildx build \
	  --secret id=go_private_token,env=GO_PRIVATE_TOKEN \
	  --build-arg BUILD_VERSION=$(IMAGE_TAG) \
	  --load \
	  -t workflow-definition-service:$(IMAGE_TAG) .

## docker-lint: Lint Dockerfile with Hadolint (run 'make tools' to install)
docker-lint:
	$(HADOLINT) --config .hadolint.yaml Dockerfile
	@.github/scripts/dockerfile-credentials-check.sh

## docker-trivy: Scan source and dependencies for HIGH/CRITICAL CVEs (run 'make tools' to install)
docker-trivy:
	$(TRIVY) fs . \
	  --severity HIGH,CRITICAL \
	  --ignore-unfixed \
	  --exit-code 1 \
	  --skip-dirs vendor \
	  --skip-dirs platform-libs \
	  --skip-dirs .design

## docker-check: Run Dockerfile lint + dependency CVE scan (no image build required)
docker-check: docker-lint docker-trivy
	@echo "✓ all container checks passed"

## helm-check: lint the chart, render it with production settings, and require a prod render with no service addresses to fail
HELM_PROD_SETTINGS = --set existingSecret=workflow-definition-service-secrets \
	--set env.ORG_MEMBERSHIP_BASE_URL=http://iam-org-membership.iam.svc.cluster.local:8080 \
	--set env.CATALOG_ADMIN_BASE_URL=http://iam-catalog-admin.iam.svc.cluster.local:8081 \
	--set env.OPENBAO_ADDR=http://openbao.platform.svc:8200 \
	--set env.VALKEY_ADDR=valkey.platform.svc:6379

helm-check:
	helm lint deploy/helm $(HELM_PROD_SETTINGS)
	helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) > /dev/null
	@for caller in workflow-execution-service workflow-events-consumer; do \
		helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/networkpolicy.yaml | grep -q "app.kubernetes.io/name: $$caller" \
			|| { echo "helm-check: the NetworkPolicy does not admit $$caller to the internal API"; exit 1; }; \
	done
	@for target in iam-org-membership:8080 iam-catalog-admin:8081; do \
		helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/networkpolicy.yaml \
			| awk -v name="$${target%%:*}" -v port="$${target##*:}" '/- to:/{ns=0;pod=0} /kubernetes.io\/metadata.name: iam$$/{ns=1} $$0 ~ "app.kubernetes.io/name: "name"$$"{pod=1} ns&&pod&&$$0 ~ "port: "port"$$"{found=1} END{exit !found}' \
			|| { echo "helm-check: the NetworkPolicy does not allow egress to $$target in the iam namespace"; exit 1; }; \
	done
	@np="$$(helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/networkpolicy.yaml)"; \
	for ns in gateway observability; do \
		echo "$$np" | grep -q "kubernetes.io/metadata.name: $$ns$$" \
			|| { echo "helm-check: the NetworkPolicy does not select the $$ns namespace"; exit 1; }; \
	done; \
	! echo "$$np" | grep -qE "kubernetes.io/metadata.name: (envoy-gateway-system|monitoring)$$" \
		|| { echo "helm-check: the NetworkPolicy still selects a pre-rename namespace"; exit 1; }; \
	echo "$$np" | awk '/- to:/{ns=0;pod=0} /kubernetes.io\/metadata.name: openbao$$/{ns=1} /app.kubernetes.io\/name: openbao$$/{pod=1} ns&&pod&&/port: 8200$$/{found=1} END{exit !found}' \
		|| { echo "helm-check: the NetworkPolicy has no egress rule to OpenBao on 8200"; exit 1; }
	@helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/deployment.yaml \
		| grep -A1 "name: CONNECTOR_ALIAS_ALLOWED_HOSTS" | grep -q 'value: ".tender-app.svc.cluster.local"' \
		|| { echo "helm-check: alias targets are not limited to the tender-app namespace"; exit 1; }
	@helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/securitypolicy.yaml \
		--set ingress.enabled=true --set ingress.gateway.name=gw --set ingress.securityPolicy.enabled=true \
		--set ingress.securityPolicy.cors.enabled=true --set 'ingress.securityPolicy.cors.allowOrigins[0]=https://app.example.com' \
		| grep -q "mergeType: StrategicMerge" \
		|| { echo "helm-check: the route SecurityPolicy does not merge with the gateway's (mergeType StrategicMerge)"; exit 1; }
	@helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/prometheusrule.yaml \
		--set serviceMonitor.enabled=true --set env.TENANT_PURGE_INTERVAL=48h \
		| grep -q 'tenant_purge_failures_total{.*}\[50h\]' \
		|| { echo "helm-check: the purge alert window does not follow TENANT_PURGE_INTERVAL (interval plus 2h)"; exit 1; }
	@for tpl in deployment migrate-job; do \
		out="$$(helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/$$tpl.yaml \
			--set podLabels.team=wf --set podAnnotations.owner=wf --set 'imagePullSecrets[0].name=regcred')"; \
		echo "$$out" | grep -q "team: wf" && echo "$$out" | grep -q "owner: wf" && echo "$$out" | grep -q "name: regcred" \
			|| { echo "helm-check: $$tpl does not take podLabels, podAnnotations and imagePullSecrets"; exit 1; }; \
	done
	@helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/service.yaml | grep -q "app.kubernetes.io/component: api" \
		&& helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/deployment.yaml | awk '/template:/{t=1} t&&/app.kubernetes.io\/component: api/{f=1} END{exit !f}' \
		|| { echo "helm-check: the Service selects the API pods by component: api, and the Deployment's pods carry it"; exit 1; }
	@helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/migrate-job.yaml | grep -q "app.kubernetes.io/component: api" \
		&& { echo "helm-check: the migration Job's pod carries the label the Service selects, so it would join the Service endpoints"; exit 1; } || true
	@digest=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef; \
	for t in deployment migrate-job; do \
		helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) --set image.tag=v1 --set image.digest=$$digest -s templates/$$t.yaml \
			| grep -q "image: \".*:v1@$$digest\"" \
			|| { echo "helm-check: $$t does not pin the image by image.digest"; exit 1; }; \
	done; \
	grep -q -- '--set image.digest=' .github/workflows/release.yml \
		|| { echo "helm-check: the release deploy does not pass the published digest, so its digest check can never fail"; exit 1; }
	@if helm template workflow-definition-service deploy/helm --set existingSecret=workflow-definition-service-secrets > /dev/null 2>&1; then \
		echo "helm-check: the chart renders for prod without ORG_MEMBERSHIP_BASE_URL, CATALOG_ADMIN_BASE_URL, OPENBAO_ADDR and VALKEY_ADDR"; exit 1; fi
	@helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/authorizationpolicy.yaml \
		| grep -q 'sa/workflow-execution-service-api' \
		|| { echo "helm-check: the AuthorizationPolicy does not name the Execution Service on the internal routes"; exit 1; }
	@helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) -s templates/authorizationpolicy.yaml \
		| grep -q 'sa/workflow-execution-service-worker' \
		|| { echo "helm-check: the AuthorizationPolicy does not name the Execution worker on the compiled-plan route"; exit 1; }
	@if helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) --set env.APP_ENV=dev --set authorizationPolicy.enabled=false -s templates/authorizationpolicy.yaml > /dev/null 2>&1; then \
		echo "helm-check: authorizationPolicy.enabled=false still renders the AuthorizationPolicy"; exit 1; fi
	@if helm template workflow-definition-service deploy/helm $(HELM_PROD_SETTINGS) --set authorizationPolicy.enabled=false > /dev/null 2>&1; then \
		echo "helm-check: a prod render with authorizationPolicy.enabled=false is not refused"; exit 1; fi

## pin-base-images: Resolve current digests for Dockerfile base images and pin them (writes .docker-digests)
pin-base-images:
	@GOLANG_DIGEST=$$(docker buildx imagetools inspect golang:1.27-alpine | awk '/^Digest:/{print $$2; exit}'); \
	DISTROLESS_DIGEST=$$(docker buildx imagetools inspect gcr.io/distroless/static-debian12:nonroot | awk '/^Digest:/{print $$2; exit}'); \
	sed -i.bak "s|FROM golang:1.27-alpine.*AS builder|FROM golang:1.27-alpine@$$GOLANG_DIGEST AS builder|" Dockerfile; \
	sed -i.bak "s|FROM gcr.io/distroless/static-debian12:nonroot.*|FROM gcr.io/distroless/static-debian12:nonroot@$$DISTROLESS_DIGEST|" Dockerfile; \
	rm -f Dockerfile.bak; \
	printf 'golang:1.27-alpine@%s\ngcr.io/distroless/static-debian12:nonroot@%s\n' "$$GOLANG_DIGEST" "$$DISTROLESS_DIGEST" > .docker-digests; \
	echo "Pinned base images — see .docker-digests"


## setup: First-time onboarding — copy .env.example → .env and install git hooks
setup:
	@test -f .env || cp .env.example .env
	@$(MAKE) --no-print-directory install-hooks
	@echo "✓ Environment ready (.env) and git hooks installed"

## install-hooks: (Re)install the pre-commit and pre-push hooks — run after .githooks/* changes
install-hooks:
	@mkdir -p .git/hooks
	@for hook in pre-commit pre-push; do \
		cp .githooks/$$hook .git/hooks/$$hook && chmod +x .git/hooks/$$hook; \
	done
	@echo "✓ Installed git hooks (pre-commit, pre-push)"

## docker-up: Start local infra (PostgreSQL + Valkey + PgBouncer)
docker-up:
	docker compose up -d
	@echo "postgres on :5432, valkey on :6379, pgbouncer on :6432"

## docker-down: Stop local infra
docker-down:
	docker compose down

## docker-reset: Drop the local volumes and recreate the infra (re-runs scripts/init-db.sql, which creates the app and migrator roles)
docker-reset:
	docker compose down -v
	docker compose up -d
	@echo "postgres on :5432 (roles from scripts/init-db.sql), valkey on :6379"


## clean: Remove build output, generated files, and coverage reports
clean:
	rm -rf $(BIN_DIR)
	rm -rf $(COVERAGE_DIR)
	rm -rf internal/adapter/outbound/postgres/db/
	rm -rf internal/core/port/mocks/


## help: List available targets
help:
	@grep -E '^## ' Makefile | sed 's/## /  /'
