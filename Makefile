SHELL := /bin/sh
.DEFAULT_GOAL := help

GOLANGCI_VERSION := 2.15.0
GOLANGCI_LINT ?= $(CURDIR)/.local/tools/golangci-lint
GO_PACKAGES := ./cmd/... ./harness/... ./internal/...
# The harness extensions (harness/*.ts) run their tests on Node's built-in
# type stripping and type-check against the pinned harness packages in
# harness/package-lock.json (development only; the extensions have no runtime
# dependencies).
NODE ?= node
NPM ?= npm
HARNESS_TSC := harness/node_modules/.bin/tsc
# Release builds: built without cgo, path-free and build-ID-free, on the
# go.mod toolchain with pinned target levels, no inherited GOFLAGS, no Go
# workspace and the public module proxy and checksum database, so two builds
# of one commit are byte-identical (`make reproducible`). Go's VCS stamping is
# off (it embeds locally visible tags); the commit is linked in instead.
VERSION ?=
COMMIT := $(shell git rev-parse HEAD 2>/dev/null)
RELEASE_PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
RELEASE_TOOLCHAIN := $(shell sed -n 's/^toolchain //p' go.mod)
RELEASE_ENV = CGO_ENABLED=0 GOTOOLCHAIN=$(RELEASE_TOOLCHAIN) GOFLAGS=-mod=readonly GOWORK=off GOAMD64=v1 GOARM64=v8.0 \
  GOEXPERIMENT= GOENV=off GOPROXY=https://proxy.golang.org,direct GOSUMDB=sum.golang.org GONOSUMDB= GONOSUMCHECK= GOINSECURE= \
  GOPRIVATE=github.com/hepdevorg/*
RELEASE_FLAGS = -trimpath -buildvcs=false -ldflags "-s -w -buildid= \
  -X github.com/hepdevorg/hep-cli/internal/version.Version=$(VERSION) \
  -X github.com/hepdevorg/hep-cli/internal/version.Commit=$(COMMIT)"
DIST ?= $(CURDIR)/.local/dist

.PHONY: help tools need-golangci-lint need-node need-version need-clean fmt fmt-check lint test ts-check ts-test race build build-release release reproducible gate-fast gate-release
help:
	@printf '%s\n' \
	  'make tools         Install the pinned native golangci-lint v2 tool' \
	  'make fmt           Apply gofumpt/goimports/golines' \
	  'make fmt-check     Check formatting without rewriting' \
	  'make lint          Strict lint, tests included' \
	  'make test          Run behavior checks' \
	  'make ts-check      Type-check the harness extensions against the pinned harness packages' \
	  'make ts-test       Run the harness extension tests (Node 23.6 or later)' \
	  'make race          Run behavior checks under the race detector' \
	  'make build         Build the hep command into .local/hep' \
	  'make release VERSION=v0.1.0-qa.1       From a clean checkout of a commit on origin/main: Linux and macOS binaries, the omp Chat extension modules, SHA256SUMS and GOVERSION in .local/dist/VERSION' \
	  'make reproducible VERSION=v0.1.0-qa.1  Build the release twice (the second fully rebuilt) and require identical checksums' \
	  'make gate-fast     fmt-check, lint, test, ts-check, ts-test' \
	  'make gate-release  gate-fast, race, reproducible'
tools:
	@mkdir -p .local/tools
	GOBIN="$(CURDIR)/.local/tools" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$(GOLANGCI_VERSION)
need-golangci-lint:
	@version="$$("$(GOLANGCI_LINT)" version 2>/dev/null)"; case "$$version" in *"version $(GOLANGCI_VERSION)"*) ;; *) printf '%s\n' 'Pinned golangci-lint v$(GOLANGCI_VERSION) is required; run make tools or set GOLANGCI_LINT.' >&2; exit 1 ;; esac
need-version:
	@printf '%s' '$(VERSION)' | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$$' || { printf '%s\n' 'VERSION must be a semantic version such as v0.1.0-qa.1' >&2; exit 2; }
need-clean:
	@test -z "$$(git status --porcelain)" || { printf '%s\n' 'Releases build from a clean checkout; commit or stash your changes.' >&2; exit 1; }
	@git fetch -q origin main || { printf '%s\n' 'Could not fetch origin/main to check the release commit.' >&2; exit 1; }
	@git merge-base --is-ancestor HEAD origin/main || { printf '%s\n' 'Releases build from a commit on origin/main.' >&2; exit 1; }
fmt: need-golangci-lint
	"$(GOLANGCI_LINT)" fmt $(GO_PACKAGES)
fmt-check: need-golangci-lint
	@output="$$("$(GOLANGCI_LINT)" fmt --diff $(GO_PACKAGES))"; status=$$?; \
	  test $$status -eq 0 || { printf '%s\n' "$$output"; exit $$status; }; \
	  test -z "$$output" || { printf '%s\n' "$$output"; exit 1; }
lint: need-golangci-lint
	"$(GOLANGCI_LINT)" run --allow-parallel-runners $(GO_PACKAGES)
test:
	go test -count=1 $(GO_PACKAGES)
need-node:
	@$(NODE) -e 'process.exit(process.features.typescript ? 0 : 1)' 2>/dev/null || { printf '%s\n' 'Node 23.6 or later (built-in TypeScript type stripping) is required; set NODE.' >&2; exit 1; }
# npm ci always installs devDependencies here (--include=dev overrides an
# inherited NODE_ENV=production or omit=dev), and the target is the tsc it
# provides, so a partial or production-only install is redone.
$(HARNESS_TSC): harness/package.json harness/package-lock.json
	$(NPM) ci --prefix harness --include=dev --ignore-scripts --no-audit --no-fund
	@test -x "$@" && touch "$@"
ts-check: need-node $(HARNESS_TSC)
	$(HARNESS_TSC) -p harness
ts-test: need-node
	$(NODE) --test harness/*.test.ts
race:
	go test -race -count=1 $(GO_PACKAGES)
build:
	@mkdir -p .local
	go build -trimpath -o .local/hep ./cmd/hep
# build-release builds every platform into a staging directory, adds the omp
# Chat extension's modules (the entry and everything it imports, from the
# import graph; regular files only, copied by the Go tool so no symlink is
# followed), checks that bundle, and publishes the complete set to
# DIST/VERSION only once every step succeeded. BUILD_ARGS=-a forces a full
# rebuild.
build-release: need-version
	@set -e; stage="$$(mktemp -d)"; trap 'rm -rf "$$stage"' EXIT; \
	  for platform in $(RELEASE_PLATFORMS); do \
	    os=$${platform%/*}; arch=$${platform#*/}; \
	    $(RELEASE_ENV) GOOS=$$os GOARCH=$$arch go build $(BUILD_ARGS) $(RELEASE_FLAGS) -o "$$stage/hep_$(VERSION)_$${os}_$${arch}" ./cmd/hep; \
	  done; \
	  $(RELEASE_ENV) go version > "$$stage/GOVERSION"; \
	  modules="$$(go run ./harness/cmd/omp-chat-release stage harness "$$stage")"; \
	  ( cd "$$stage" && if command -v sha256sum >/dev/null 2>&1; then sha256sum hep_* $$modules > SHA256SUMS; else shasum -a 256 hep_* $$modules > SHA256SUMS; fi ); \
	  go run ./harness/cmd/omp-chat-release check harness "$$stage"; \
	  out="$(DIST)/$(VERSION)"; rm -rf "$$out"; mkdir -p "$$out"; cp "$$stage"/* "$$out"/; \
	  cat "$$out/SHA256SUMS" "$$out/GOVERSION"
release: need-version need-clean
	@$(MAKE) --no-print-directory build-release VERSION=$(VERSION)
reproducible: need-version
	@set -e; repro="$$(mktemp -d)"; trap 'rm -rf "$$repro"' EXIT; \
	  $(MAKE) --no-print-directory build-release VERSION=$(VERSION) DIST="$$repro/a" >/dev/null; \
	  GOCACHE="$$repro/cache" GOCACHEPROG= $(MAKE) --no-print-directory build-release VERSION=$(VERSION) DIST="$$repro/b" BUILD_ARGS=-a >/dev/null; \
	  cmp "$$repro/a/$(VERSION)/SHA256SUMS" "$$repro/b/$(VERSION)/SHA256SUMS"; \
	  cat "$$repro/a/$(VERSION)/SHA256SUMS" "$$repro/a/$(VERSION)/GOVERSION"; \
	  printf '%s\n' 'Reproducible: two builds have identical checksums.'
gate-fast: fmt-check lint test ts-check ts-test
gate-release: gate-fast race
	@$(MAKE) --no-print-directory reproducible VERSION=$${VERSION:-v0.0.0-gate}
