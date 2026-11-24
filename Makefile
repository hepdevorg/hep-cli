SHELL := /bin/sh
.DEFAULT_GOAL := help

GOLANGCI_VERSION := 2.15.0
GOLANGCI_LINT ?= $(CURDIR)/.local/tools/golangci-lint
GO_PACKAGES := ./cmd/... ./internal/...
# Release builds: static, path-free and build-ID-free, so two builds of one
# commit are byte-identical (`make reproducible`).
VERSION ?=
RELEASE_PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
RELEASE_FLAGS = -trimpath -ldflags "-s -w -buildid= -X github.com/hepdevorg/hep-cli/internal/version.Version=$(VERSION)"
DIST ?= $(CURDIR)/.local/dist

.PHONY: help tools need-golangci-lint need-version fmt fmt-check lint test race build release reproducible gate-fast gate-release
help:
	@printf '%s\n' \
	  'make tools         Install the pinned native golangci-lint v2 tool' \
	  'make fmt           Apply gofumpt/goimports/golines' \
	  'make fmt-check     Check formatting without rewriting' \
	  'make lint          Strict lint, tests included' \
	  'make test          Run behavior checks' \
	  'make race          Run behavior checks under the race detector' \
	  'make build         Build the hep command into .local/hep' \
	  'make release VERSION=v0.1.0-qa.1       Linux and macOS binaries plus SHA256SUMS in .local/dist/VERSION' \
	  'make reproducible VERSION=v0.1.0-qa.1  Build the release twice and require identical checksums' \
	  'make gate-fast     fmt-check, lint, test' \
	  'make gate-release  gate-fast, race, reproducible'
tools:
	@mkdir -p .local/tools
	GOBIN="$(CURDIR)/.local/tools" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$(GOLANGCI_VERSION)
need-golangci-lint:
	@version="$$($(GOLANGCI_LINT) version 2>/dev/null)"; case "$$version" in *"version $(GOLANGCI_VERSION)"*) ;; *) printf '%s\n' 'Pinned golangci-lint v$(GOLANGCI_VERSION) is required; run make tools or set GOLANGCI_LINT.' >&2; exit 1 ;; esac
need-version:
	@printf '%s' '$(VERSION)' | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$$' || { printf '%s\n' 'VERSION must be a semantic version such as v0.1.0-qa.1' >&2; exit 2; }
fmt: need-golangci-lint
	$(GOLANGCI_LINT) fmt $(GO_PACKAGES)
fmt-check: need-golangci-lint
	@output="$$($(GOLANGCI_LINT) fmt --diff $(GO_PACKAGES))"; status=$$?; \
	  test $$status -eq 0 || { printf '%s\n' "$$output"; exit $$status; }; \
	  test -z "$$output" || { printf '%s\n' "$$output"; exit 1; }
lint: need-golangci-lint
	$(GOLANGCI_LINT) run --allow-parallel-runners $(GO_PACKAGES)
test:
	go test -count=1 $(GO_PACKAGES)
race:
	go test -race -count=1 $(GO_PACKAGES)
build:
	@mkdir -p .local
	go build -trimpath -o .local/hep ./cmd/hep
release: need-version
	@set -e; out="$(DIST)/$(VERSION)"; rm -rf "$$out"; mkdir -p "$$out"; \
	  for platform in $(RELEASE_PLATFORMS); do \
	    os=$${platform%/*}; arch=$${platform#*/}; \
	    CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build $(RELEASE_FLAGS) -o "$$out/hep_$(VERSION)_$${os}_$${arch}" ./cmd/hep; \
	  done; \
	  cd "$$out"; \
	  if command -v sha256sum >/dev/null 2>&1; then sha256sum hep_* > SHA256SUMS; else shasum -a 256 hep_* > SHA256SUMS; fi; \
	  cat SHA256SUMS
reproducible: need-version
	@set -e; \
	  $(MAKE) --no-print-directory release VERSION=$(VERSION) DIST="$(CURDIR)/.local/repro/a" >/dev/null; \
	  rm -rf "$(CURDIR)/.local/repro/cache"; \
	  GOCACHE="$(CURDIR)/.local/repro/cache" $(MAKE) --no-print-directory release VERSION=$(VERSION) DIST="$(CURDIR)/.local/repro/b" >/dev/null; \
	  rm -rf "$(CURDIR)/.local/repro/cache"; \
	  cmp "$(CURDIR)/.local/repro/a/$(VERSION)/SHA256SUMS" "$(CURDIR)/.local/repro/b/$(VERSION)/SHA256SUMS"; \
	  cat "$(CURDIR)/.local/repro/a/$(VERSION)/SHA256SUMS"; \
	  printf '%s\n' 'Reproducible: two builds have identical checksums.'
gate-fast: fmt-check lint test
gate-release: gate-fast race
	@$(MAKE) --no-print-directory reproducible VERSION=$${VERSION:-v0.0.0-gate}
