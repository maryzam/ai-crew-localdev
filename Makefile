.PHONY: build build-ai test verify verify-code verify-go docs-check dependency-check neutral-fixtures source-comments ci-classifier-test size-budget lint clean install setup-hooks telemetry-check product-telemetry-check login-check up-check v0-acceptance

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS := -ldflags "-X github.com/maryzam/ai-crew-localdev/internal/product/cli.Version=$(VERSION)"
BUILDVCS ?= true
GOLANGCI_LINT ?= $(shell go env GOPATH)/bin/golangci-lint
INSTALL_DIR := $(or $(shell go env GOBIN),$(HOME)/.local/bin)

build:
	CGO_ENABLED=0 go build -buildvcs=$(BUILDVCS) $(LDFLAGS) -o bin/ai ./cmd/ai

build-ai: build

test:
	go test ./...

verify: docs-check verify-code

verify-code: BUILDVCS=false
verify-code: build dependency-check neutral-fixtures source-comments ci-classifier-test size-budget verify-go

verify-go:
	go test -race -count=1 ./...
	go vet ./...
	go vet -tags integration ./...
	go vet -tags acceptance ./...
	$(MAKE) lint

docs-check:
	bash scripts/check-docs-intent_test.sh
	bash scripts/check-docs-intent.sh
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

dependency-check:
	scripts/check-dependencies.sh

neutral-fixtures:
	bash scripts/check-neutral-fixtures_test.sh
	scripts/check-neutral-fixtures.sh

size-budget:
	bash scripts/check-go-budget_test.sh
	bash scripts/check-go-budget.sh

source-comments:
	scripts/check-source-comments.sh

ci-classifier-test:
	scripts/classify-ci-changes_test.sh

lint:
	$(GOLANGCI_LINT) run

telemetry-check:
	@command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }
	go test -tags integration -count=1 -timeout 30m ./test/product/telemetry

product-telemetry-check: telemetry-check

login-check:
	@command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }
	go test -tags integration -run '^(TestPinnedLoginImageProvidesNativeCLIsAndRefreshBinary|TestClaudeProbeIsANativePrintRequest)$$' -timeout 15m ./internal/product/login -count=1 -v

up-check:
	@command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }
	go test -tags integration -count=1 -timeout 30m ./test/product/up

v0-acceptance:
	scripts/v0-acceptance.sh

clean:
	rm -rf bin/

setup-hooks:
	git config core.hooksPath .githooks

install: build setup-hooks
	mkdir -p $(INSTALL_DIR)
	cp -f bin/ai $(INSTALL_DIR)/
	@echo "installed ai to $(INSTALL_DIR)"
