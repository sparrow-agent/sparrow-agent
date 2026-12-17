.DEFAULT_GOAL := help

PKG ?= ./...
ARGS ?=

.PHONY: help build install run test test-race check vet fmt fmt-check tidy-check clean release-check snapshot

help: ## Show available targets
	@awk 'BEGIN { FS = ":.*## "; printf "Usage: make <target>\n\nTargets:\n" } /^[a-zA-Z0-9_-]+:.*## / { printf "  %-16s %s\n", $$1, $$2 }' Makefile
	@printf '\nExamples:\n'
	@printf '  make test PKG=./internal/provider\n'
	@printf '  make run ARGS="--version"\n'

build: ## Build bin/sparrow and the bin/spw alias
	mkdir -p bin
	go build -o bin/sparrow ./cmd/sparrow
	ln -sf sparrow bin/spw

install: ## Install sparrow and the spw alias into GOBIN
	go install ./cmd/sparrow
	@bindir="$$(go env GOBIN)"; \
	if [ -z "$$bindir" ]; then bindir="$$(go env GOPATH)/bin"; fi; \
	ln -sf sparrow "$$bindir/spw" && echo "Installed sparrow and spw -> $$bindir"

run: ## Run the CLI; pass arguments with ARGS="..."
	go run ./cmd/sparrow $(ARGS)

test: ## Run tests; optionally set PKG=./path/to/package
	go test $(PKG)

test-race: ## Run tests with the race detector
	go test -race $(PKG)

check: fmt-check tidy-check vet test-race ## Run all pre-commit checks

vet: ## Run go vet; optionally set PKG=./path/to/package
	go vet $(PKG)

fmt: ## Format Go source files
	gofmt -w .

fmt-check: ## Check Go formatting without changing files
	@unformatted="$$(gofmt -l .)" || { echo "gofmt failed." >&2; exit 1; }; \
	if [ -n "$$unformatted" ]; then \
		echo "The following files need gofmt:" >&2; \
		echo "$$unformatted" >&2; \
		echo "Run 'make fmt'." >&2; \
		exit 1; \
	fi

tidy-check: ## Check go.mod and go.sum without changing files
	@if ! go mod tidy -diff; then \
		echo "go.mod or go.sum is not tidy; run 'go mod tidy'." >&2; \
		exit 1; \
	fi

clean: ## Remove local build and release artifacts
	rm -rf bin dist

release-check: ## Validate the GoReleaser configuration (requires GoReleaser v2)
	@command -v goreleaser >/dev/null 2>&1 || { echo "GoReleaser v2 is required: https://goreleaser.com/install/" >&2; exit 1; }
	goreleaser check

snapshot: tidy-check release-check ## Build release artifacts locally without publishing
	goreleaser release --snapshot --clean
