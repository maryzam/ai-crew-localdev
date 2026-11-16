.PHONY: build build-ai devcontainer-assets phoenix-assets readiness-docs security-claims dist dist-checksums install-script-test env-contract neutral-fixtures journey e2e-live test verify verify-code verify-go verify-telemetry verify-security-claims telemetry-schema docs-check semantic-check dependency-check legacy-freeze legacy-freeze-test source-comments adr-gate-test ci-classifier-test lint clean install readiness readiness-login readiness-devcontainer readiness-project-devcontainer login-check claude-proxy-compat codex-proxy-compat setup-hooks

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS := -ldflags "-X github.com/maryzam/ai-crew-localdev/internal/cli.Version=$(VERSION)"
AI_LDFLAGS := -ldflags "-X github.com/maryzam/ai-crew-localdev/internal/product/cli.Version=$(VERSION)"
BUILDVCS ?= true
GOLANGCI_LINT ?= $(shell go env GOPATH)/bin/golangci-lint
INSTALL_DIR := $(or $(shell go env GOBIN),$(HOME)/.local/bin)
CURRENT_LOGIN := go run ./internal/product/login/current

DIST_GOARCH ?= $(shell go env GOARCH)

build: build-ai
	CGO_ENABLED=0 go build -buildvcs=$(BUILDVCS) $(LDFLAGS) -o bin/ai-agent ./cmd/ai-agent
	ln -sf ai-agent bin/ai-agent-broker
	ln -sf ai-agent bin/ai-agent-gh
	ln -sf ai-agent bin/ai-agent-credential-helper

build-ai:
	CGO_ENABLED=0 go build -buildvcs=$(BUILDVCS) $(AI_LDFLAGS) -o bin/ai ./cmd/ai

phoenix-assets:
	cp contrib/phoenix/collector.yaml internal/runtime/uphost/assets/phoenix/

devcontainer-assets:
	cp .devcontainer/Dockerfile .devcontainer/devcontainer.json .devcontainer/entrypoint.sh internal/runtime/devcontainer/assets/generic/

readiness-docs:
	go run ./internal/app/readiness/cmd/gen-readiness-docs

security-claims:
	go run ./cmd/security-claims

dist:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=$(DIST_GOARCH) go build -buildvcs=$(BUILDVCS) -trimpath $(LDFLAGS) -o dist/ai-agent-linux-$(DIST_GOARCH) ./cmd/ai-agent

dist-checksums:
	cd dist && sha256sum ai-agent-linux-* > SHA256SUMS

install-script-test:
	bash scripts/check-install-script_test.sh

env-contract:
	bash scripts/check-env-contract.sh

test:
	go test ./...

verify: docs-check legacy-freeze verify-code

verify-code: BUILDVCS=false
verify-code: build semantic-check dependency-check legacy-freeze-test env-contract neutral-fixtures source-comments adr-gate-test ci-classifier-test install-script-test verify-telemetry verify-security-claims size-budget verify-go

verify-go:
	go test -race -count=1 ./...
	go test -tags integration -run '^$$' ./...
	go vet ./...
	go vet -tags integration ./...
	$(MAKE) lint

docs-check:
	@set -e; \
	missing=0; \
	for tool in lychee markdownlint-cli2 codespell; do \
		if ! command -v $$tool >/dev/null 2>&1; then \
			echo "docs-check: $$tool is not installed" >&2; \
			missing=1; \
		fi; \
	done; \
	if [ "$$missing" -ne 0 ]; then \
		if [ "$$CI" = "true" ]; then \
			exit 1; \
		fi; \
		echo "docs-check: skipping locally; install lychee, markdownlint-cli2, and codespell to run it" >&2; \
		exit 0; \
	fi; \
	lychee --offline --no-progress 'docs/**/*.md' README.md; \
	markdownlint-cli2 'docs/**/*.md' 'README.md'; \
	codespell docs/ README.md

semantic-check:
	scripts/check-doc-identifiers.sh

dependency-check:
	scripts/check-dependencies.sh

.PHONY: size-budget
size-budget:
	bash scripts/check-go-budget_test.sh
	bash scripts/check-go-budget.sh

legacy-freeze:
	scripts/check-legacy-freeze.sh

legacy-freeze-test:
	scripts/check-legacy-freeze_test.sh

neutral-fixtures:
	bash scripts/check-neutral-fixtures_test.sh
	scripts/check-neutral-fixtures.sh

source-comments:
	scripts/check-source-comments.sh

adr-gate-test:
	scripts/check-adr-gate_test.sh

ci-classifier-test:
	scripts/classify-ci-changes_test.sh

telemetry-schema:
	go run ./cmd/telemetry-schema

verify-telemetry:
	go test ./internal/platform/telemetry
	go test ./internal/app/adaptive
	go test ./internal/runtime/launcher -run TelemetryInvariant
	go test ./internal/cli -run Runs
	go run ./cmd/telemetry-schema -check

verify-security-claims:
	go test ./internal/quality/securityclaims
	go run ./cmd/security-claims -check

lint:
	$(GOLANGCI_LINT) run

.PHONY: telemetry-check product-telemetry-check phoenix-check
telemetry-check:
	@command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }
	go test -tags integration -count=1 -timeout 30m ./test/telemetry

product-telemetry-check:
	@command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }
	go test -tags integration -count=1 -timeout 30m ./test/product/telemetry

phoenix-check:
	@command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }
	go test -tags 'integration phoenix' -run TestPhoenixBlackBox -count=1 -timeout 10m ./test/telemetry

readiness:
	bash ./scripts/devcontainer-readiness.sh

readiness-login:
	go test -tags integration -run TestLoginPersistsAcrossContainerReplacement -timeout 30m ./test/e2e/ -count=1

readiness-devcontainer:
	go test -tags integration -run TestDevcontainerCLIWorkflow -timeout 30m ./test/e2e/

journey:
	go test -tags integration -run TestCleanHostJourney -timeout 30m ./test/e2e/ -count=1

e2e-live: build readiness readiness-login readiness-devcontainer readiness-project-devcontainer journey
	go test -tags integration -run 'TestLive' -timeout 60m ./test/e2e/ -count=1 -v

readiness-project-devcontainer:
	go test -tags integration -run TestProjectDevcontainerE2E -timeout 45m ./test/e2e/ -count=1

login-check:
	@command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }
	go test -tags integration -run '^(TestPinnedLoginImageProvidesNativeCLIsAndRefreshBinary|TestClaudeProbeIsANativePrintRequest)$$' -timeout 15m ./internal/product/login -count=1 -v

claude-proxy-compat:
	@command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }
	@set -e; credential=$$($(CURRENT_LOGIN) claude credential); AI_CREW_CLAUDE_TOKEN_FILE="$$credential" go test -tags integration -run TestClaudeCodeThroughModelProxy -timeout 30m ./internal/modelproxy -count=1 -v

codex-proxy-compat:
	@command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }
	@set -e; credential=$$($(CURRENT_LOGIN) codex credential); binary=$$($(CURRENT_LOGIN) codex refresh-binary); binary_hash=$$($(CURRENT_LOGIN) codex refresh-binary-sha256); AI_CREW_CODEX_AUTH_FILE="$$credential" AI_CREW_CODEX_BINARY_SHA256="$$binary_hash" PATH="$$(dirname "$$binary"):$$PATH" go test -tags integration -run TestCodexThroughModelProxy -timeout 30m ./internal/modelproxy -count=1 -v

clean:
	rm -rf bin/

setup-hooks:
	git config core.hooksPath .githooks

install: build setup-hooks
	mkdir -p $(INSTALL_DIR)
	cp -f bin/ai $(INSTALL_DIR)/
	cp -f bin/ai-agent $(INSTALL_DIR)/
	ln -sf ai-agent $(INSTALL_DIR)/ai-agent-broker
	ln -sf ai-agent $(INSTALL_DIR)/ai-agent-gh
	ln -sf ai-agent $(INSTALL_DIR)/ai-agent-credential-helper
	@echo "installed ai-agent multi-call binary and symlinks to $(INSTALL_DIR)"

.PHONY: v0-acceptance up-check
up-check:
	@command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }
	go test -tags integration -count=1 -timeout 30m ./test/product/up

v0-acceptance:
	scripts/v0-acceptance.sh
