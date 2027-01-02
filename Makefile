ALKEMIO_CONFIG_PATH ?= $(CURDIR)/alkemio.yml
DATABASE_URL ?= postgres://synapse:synapse@localhost:5432/alkemio_dev_postgres
POC_DATABASE_URL ?= postgres://synapse:synapse@localhost:55439/alkemio_dev_postgres
# Go toolchain: PATH first, else the standard install. Its bin and GOPATH/bin are exported, so recipes and the
# scripts they call (check-sql-actors.py runs `go`) use one toolchain whatever the caller's PATH.
GO ?= $(or $(shell command -v go 2>/dev/null),$(wildcard /usr/local/go/bin/go))
ifneq ($(GO),)
export PATH := $(dir $(GO)):$(shell $(GO) env GOPATH)/bin:$(PATH)
endif

.PHONY: test-coverage check-coverage build run test lint migrate-up migrate-down migrate-down-all migrate-version migrate-create sqlc docker gqlgen gen-connections gen-registry gen-privileges gen-migration check-gates check-types check-uuid-types schema-check generate openapi

build:
	packages=$$(bash scripts/go-packages.sh -f '{{if or .GoFiles .CgoFiles}}{{.ImportPath}}{{end}}') && go build $$packages

docker:
	docker build -t alkemio/server-go:latest .

.PHONY: build-collaboration docker-collaboration
build-collaboration:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o bin/alkemio-collaboration ./cmd/collaboration/cmd/server

docker-collaboration:
	docker build --target collaboration -t alkemio-go-dev/collaboration .

.PHONY: test-collaboration
test-collaboration:
	@set -eu; dir=$$(mktemp -d); trap 'rm -rf -- "$$dir"' EXIT; \
	CGO_ENABLED=0 go build -o "$$dir/file" ./cmd/file; \
	COLLAB_TEST_FILE_BINARY="$$dir/file" go test -race -tags integration ./cmd/collaboration/internal/app -run '^TestNativeCollaborationRoundTrip$$'

# The e2e-tagged collaboration tests: two authorization tests and three against the JavaScript client. The JavaScript
# ones skip without node_modules, so the target installs them and refuses a skip.
.PHONY: test-collaboration-e2e
test-collaboration-e2e:
	npm ci --prefix cmd/collaboration/test/e2e/jsinterop
	@set -eu; out=$$(go test -race -tags e2e -count=1 -v -run '^(TestJSInterop|TestAuthz)' ./cmd/collaboration/test/e2e 2>&1) || { echo "$$out"; exit 1; }; \
	echo "$$out" | grep -E '^(--- |ok|FAIL)'; \
	case "$$out" in *'--- SKIP'*) echo 'test-collaboration-e2e: a test was skipped' >&2; exit 1 ;; esac

run:
	ALKEMIO_CONFIG_PATH="$(ALKEMIO_CONFIG_PATH)" go run ./cmd/core

test:
	@test -n "$$DATABASE_URL" -a -n "$$NATS_URL" -a -n "$$REDIS_ADDR" || { echo "make test: DATABASE_URL, NATS_URL and REDIS_ADDR must be set in the environment — a skipped suite is not a pass"; exit 1; }
	packages=$$(bash scripts/go-packages.sh) && \
	python3 -B tools/gates/evaluator_pending.py go .cache/default-test.json go test -race -count=1 -timeout=30m -json $$(printf '%s\n' "$$packages" | grep -v '/cmd/file/trust-gateway/e2e$$')
	python3 -B -m unittest discover -s bench/etl -p 'test_*.py'

LINT_BASE ?= origin/develop
LINT_FULL ?= 0
lint:
	@LINT_FULL="$(LINT_FULL)" GOLANGCI_LINT_CACHE="$(CURDIR)/.cache/golangci-lint" python3 scripts/lint-go.py "$(LINT_BASE)"

# All generators, in dependency order.
generate: gen-migration gen-registry gen-privileges gen-connections sqlc gqlgen

# Generated code must be fresh (CI drift job).
.PHONY: drift-checks
drift-checks:
	go run ./cmd/tools/gen-migration -check
	go run ./cmd/tools/gen-registry -check
	go run ./cmd/tools/gen-privileges -check
	go run ./cmd/tools/gen-connections
	git diff --exit-code internal/adapter/graphql/schema/connections.gen.graphql
	$(MAKE) sqlc && git diff --exit-code -- internal/adapter/postgres/sqlc/ internal/adapter/postgres/queries/
	$(MAKE) gqlgen && git diff --exit-code internal/adapter/graphql/generated/ internal/adapter/graphql/model/

# Gates that do not need a database.
check-gates: check-sql-actors check-read-bindings check-types check-entity-inserts check-uuid-types check-source-gates

# Source gates (tools/gates). CI sets GATE_BRANCH to the PR's source branch.
.PHONY: check-source-gates check-gate-selftests
check-source-gates:
	python3 tools/gates/gates.py all

# Gate self-tests (the standalone CI job).
check-gate-selftests:
	python3 -m unittest discover -s tools/gates -p 'test_*.py'

check-types:
	go run ./cmd/tools/check-types

# Live schema + guard checks; needs docker (throwaway postgres) or LEDGER_DB.
schema-check:
	bash scripts/schema-check.sh

# Handwritten fields/parameters typed string, *string or []string with ID-ish names,
# Subject/Sub fields, documented map[string]string UUID values, and direct String()
# values at map[string]any claim sinks must be typed UUIDs; exceptions are listed in an
# allowlist that the check compares with the current tree only.
check-uuid-types:
	go run ./cmd/tools/check-uuid-types

# Handwritten-code coverage with the live gates (DATABASE_URL + NATS_URL + REDIS_ADDR required; skips fail).
test-coverage:
	bash scripts/coverage.sh

# Ratchet: handwritten coverage may not fall below coverage.baseline; target 95%.
check-coverage:
	bash scripts/coverage.sh --check
	python3 -B -m unittest discover -s bench/etl -p 'test_*.py'

# Registry mirror (internal/kind/registry.gen.go) from the domain-model seeds.
gen-registry:
	go run ./cmd/tools/gen-registry

# Privilege values (internal/domain/credential/privilege.gen.go) from the authz_privilege enum in db/schema.sql.
gen-privileges:
	go run ./cmd/tools/gen-privileges

# Refresh the current schema's seed section and the bootstrap catalogue.
gen-migration:
	go run ./cmd/tools/gen-migration

gqlgen:
	go run ./tools/gqlgen

# Core's REST surface, openapi.yaml, generated by go-apispec (the go.mod tool) from the route registrations; apispec.yaml
# holds its title and licence. Never hand-edit openapi.yaml. The File and Collaboration specs have their own targets.
# The packages are flags: go-apispec ignores the config file's package filter (antst/go-apispec#88), and without the
# filter it walks the whole module and runs out of memory (antst/go-apispec#87).
OPENAPI_PACKAGES := cmd/core internal/adapter/http internal/adapter/http/** internal/adapter/matrixclient internal/adapter/matrixclient/**
openapi:
	go tool apispec --dir . --config apispec.yaml --auto-include-framework-packages=false \
		$(foreach p,$(OPENAPI_PACKAGES),--include-package 'github.com/alkem-io/server-go/$(p)') --output openapi.yaml

# ── Relay connection codegen ───────────────────────
# Emits connections.gen.graphql from cmd/tools/gen-connections/manifest.txt.
# Edit the manifest, re-run; never hand-edit the generated file.
gen-connections:
	go run ./cmd/tools/gen-connections

.PHONY: poc-seed poc-fixtures
# POC_SEED_PASSWORD is required, dev-only, has no default, and is never persisted.
poc-seed:
	python3 -B bench/etl/poc_seed.py --database-url "$(POC_DATABASE_URL)"

# Opt-in synthetic client-validation rows (packs, templates, homepage) on an
# already-seeded DB; never part of poc-seed. Idempotent; labels and ids only.
# Optional: FIXTURE_USER_A=<uuid> FIXTURE_USER_B=<uuid> FIXTURE_ORG=<uuid>
#           FIXTURE_ACCOUNT_ADMIN=<uuid> (non-owner account admin).
poc-fixtures:
	PGOPTIONS='-c jit=off' psql "$(POC_DATABASE_URL)" -v ON_ERROR_STOP=1 \
		$(if $(FIXTURE_USER_A),-c "SELECT set_config('fx.user_a','$(FIXTURE_USER_A)',false)") \
		$(if $(FIXTURE_USER_B),-c "SELECT set_config('fx.user_b','$(FIXTURE_USER_B)',false)") \
		$(if $(FIXTURE_ORG),-c "SELECT set_config('fx.org','$(FIXTURE_ORG)',false)") \
		$(if $(FIXTURE_ACCOUNT_ADMIN),-c "SELECT set_config('fx.account_admin','$(FIXTURE_ACCOUNT_ADMIN)',false)") \
		-f bench/fixtures/client_fixtures.sql

# ── Migrations ────────────────────────────────────────────────────────────────

migrate-up:
	@test -n "$(MIGRATE_TIMEOUT)" || { echo 'MIGRATE_TIMEOUT is required (for example, 30s)' >&2; exit 1; }
	go run ./cmd/tools/migrate -database "$(DATABASE_URL)" -timeout "$(MIGRATE_TIMEOUT)"

migrate-down migrate-down-all:
	@echo '$@ is unsupported; ship a new up migration to make a correction' >&2
	@exit 1

migrate-version:
	psql "$(DATABASE_URL)" -X -v ON_ERROR_STOP=1 -At -c 'SELECT version, dirty FROM public.schema_migrations'

migrate-create:
	@echo 'migrate-create is unsupported; add the next numbered up SQL file in migrations/' >&2
	@exit 1

# ── sqlc ─────────────────────────────────────────────────────────────────────

sqlc:
	go run ./cmd/tools/gen-page-reads
	sqlc generate

.PHONY: check-entity-inserts
check-entity-inserts:
	python3 scripts/check-entity-inserts.py

.PHONY: check-read-bindings
check-read-bindings:
	go run ./cmd/tools/check-read-bindings

.PHONY: check-sql-actors
check-sql-actors:
	python3 scripts/check-sql-actors.py --self-test
	python3 scripts/check-sql-actors.py

# ARCH-NAMESPACE-A: retained timestamps are explicit sqlc write facts.
.PHONY: check-timestamps
check-timestamps:
	python3 tools/gates/check_timestamps.py
check-gates: check-timestamps
# Every write of an indexed column carries a fact search consumes, proven by a named test.
.PHONY: check-search-facts
check-search-facts:
	python3 tools/gates/check_search_facts.py
check-gates: check-search-facts

# Stand-alone development start without a data set:
# Compose services and gateway, make migrate-up, host-run Core with its bootstrap, development accounts.
.PHONY: dev-up dev-down dev-up-containerized dev-down-containerized
dev-up:
	bash scripts/dev-up.sh

dev-down:
	docker compose --env-file deploy/dev/dev.env -f deploy/dev/compose.yml --profile '*' down --remove-orphans

dev-up-containerized:
	bash scripts/dev-up.sh --containerized

dev-down-containerized:
	docker compose --env-file deploy/dev/dev.env -f deploy/dev/compose.yml -f deploy/dev/compose.containerized.yml down --remove-orphans

.PHONY: dev-qa-up dev-qa-core dev-qa-down
dev-qa-up dev-qa-core dev-qa-down:
	bash deploy/dev/qa-host.sh $(@:dev-qa-%=%)

# Build and check the active module with CGO and libvips. The CI vips job runs this target.
VIPS_TAGS ?= vips
.PHONY: vips-check
vips-check:
	@set -eu; export CGO_ENABLED=1; packages=$$(bash scripts/go-packages.sh -tags "$(VIPS_TAGS)"); \
	build_packages=$$(bash scripts/go-packages.sh -tags "$(VIPS_TAGS)" -f '{{if or .GoFiles .CgoFiles}}{{.ImportPath}}{{end}}'); \
	go build -tags "$(VIPS_TAGS)" $$build_packages; \
	go vet -tags "$(VIPS_TAGS)" $$packages; \
	GOLANGCI_LINT_CACHE=$(CURDIR)/.cache/golangci-lint golangci-lint run --build-tags="$(VIPS_TAGS)" $$packages
	CGO_ENABLED=1 go test -tags "$(VIPS_TAGS)" -count=1 -p=1 ./internal/adapter/imaging/...
	CGO_ENABLED=1 go test -tags "$(VIPS_TAGS)" -count=1 -p=1 $$(go list -tags "$(VIPS_TAGS)" ./cmd/file/trust-gateway/... | grep -v '/e2e$$')
	@set -eu; dir=$$(mktemp -d); trap 'rm -rf -- "$$dir"' EXIT; \
	CGO_ENABLED=1 go build -tags "$(VIPS_TAGS)" -o "$$dir/file" ./cmd/file; \
	FILE_TEST_BINARY="$$dir/file" CGO_ENABLED=1 go test -tags "$(VIPS_TAGS)" -count=1 -p=1 -run 'TestUploadNormalizesImagesThroughTheMountedRoute|TestRequestUploadThenPublishANormalizedImage|TestFileServiceRepairsLegacyImageDimensions|TestFileImageDownscaleUsesTheOrdinaryReadAndCache|TestWithNoTrustSettingTheFileContainerServesFilesAndNoTrustRoute|TestATaggedFileContainerServesTheGatewayWithItsSettings|TestMemoImageTurnsUprightByItsEXIF|TestMemoPDFEmbedsItsOwnImagesThroughLibvips|TestDocumentDownloadServesEachKindsOnePath|TestSigningJourneyAgainstTheReferenceMock|TestTrustedVerbatimImageKeepsBytesAndMeasuresDimensions' ./cmd/file/; \
	SEARCH_TEST_FILE_BINARY="$$dir/file" CGO_ENABLED=1 go test -count=1 -run '^TestCoreOpsRefreshAvatarOverHTTP$$' ./cmd/core/

.PHONY: check-file-references
check-file-references:
	python3 tools/gates/check_file_references.py
check-gates: check-file-references
