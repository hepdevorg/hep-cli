SHELL := /bin/sh
.DEFAULT_GOAL := help
export GOWORK := off

VXC_VERSION := v0.5.1
VTC_REVISION := cea22d1453272efaa8b9e61c32064f190e1bc272
QUALITY_GO := go1.27.3
QUALITY_CACHE := $(if $(filter /%,$(XDG_CACHE_HOME)),$(XDG_CACHE_HOME),$(HOME)/.cache)/hep-cli
QUALITY_HOST = $(eval QUALITY_HOST := $$(shell go env GOHOSTOS GOHOSTARCH | paste -sd- -))$(QUALITY_HOST)
QUALITY_GO_BUILD = GOTOOLCHAIN=$(QUALITY_GO) GOWORK=off GOOS="$$(go env GOHOSTOS)" GOARCH="$$(go env GOHOSTARCH)"
VXC_BIN = $(QUALITY_CACHE)/vxc-$(VXC_VERSION)-$(QUALITY_HOST)-$(QUALITY_GO)
VTC_BIN = $(QUALITY_CACHE)/vtc-$(VTC_REVISION)-$(QUALITY_HOST)-$(QUALITY_GO)
VXLINT = $(VXC_BIN)/vxlint
VXFMT = $(VXC_BIN)/vxfmt
VXTEST = $(VXC_BIN)/vxtest
VTC = $(VTC_BIN)/vtc
VXC_CACHE_DIR ?= $(QUALITY_CACHE)/vxc
VXLINT_TIMEOUT ?= 10m
VTC_RUN = "$(VTC)" run --all --serial --ui=stream

# Rename completed binaries into place so simultaneous worktrees never run a partial build.
define install-vxc-tool
	set -eu; mkdir -p "$(VXC_BIN)"; tmp=$$(mktemp -d "$(VXC_BIN)/install.XXXXXX"); \
	trap 'rm -rf "$$tmp"' EXIT; \
	GOBIN="$$tmp" $(QUALITY_GO_BUILD) go install "github.com/versatile-sh/vxc/$(1)/cmd/$(2)@$(VXC_VERSION)"; \
	mv -f "$$tmp/$(2)" "$(VXC_BIN)/$(2)"
endef
GO_PACKAGES := ./cmd/... ./harness/... ./internal/... ./pkg/...
# The harness extensions (harness/*.ts) run their tests on Node's built-in
# type stripping, type-check with tsrs against the pinned harness packages in
# harness/package-lock.json (development only; the extensions have no runtime
# dependencies) and are linted with oxlint and formatted with oxfmt.
NODE ?= node
NPM ?= npm
HARNESS_TSRS := harness/node_modules/.bin/tsrs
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
  GOEXPERIMENT= GOENV=off GOAUTH=off GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org GONOSUMDB= GONOPROXY= GOINSECURE= GOPRIVATE=
RELEASE_FLAGS = -trimpath -buildvcs=false -ldflags "-s -w -buildid= \
  -X github.com/hepdevorg/hep-cli/internal/version.Version=$(VERSION) \
  -X github.com/hepdevorg/hep-cli/internal/version.Commit=$(COMMIT)"
DIST ?= $(CURDIR)/.local/dist
GORELEASER ?= goreleaser
GORELEASER_VERSION := 2.20.6
PUBLIC_RELEASE = $(RELEASE_ENV) GORELEASER_CURRENT_TAG=$(VERSION) "$(GORELEASER)" release --clean --parallelism 2

.PHONY: help tools need-vxlint need-vxfmt need-vtc need-vxtest need-node need-version need-clean need-goreleaser fmt fmt-check lint lint-go test test-vx test-installer harness-deps ts-check ts-lint ts-fmt ts-fmt-check ts-test race build build-release release reproducible stage-public-assets release-snapshot release-public gate-fast-setup gate-fast gate-release
help:
	@printf '%s\n' \
	  'make tools         Install the pinned vxlint, vxfmt, vxtest and VTC tools' \
	  'make fmt           Apply gofumpt/goimports/golines' \
	  'make fmt-check     Check formatting without rewriting' \
	  'make lint          Strict lint, tests included' \
	  'make test          Run behavior checks' \
	  'make test-vx       Run the behavior checks through vxtest (preview; make test is the gate)' \
	  'make ts-check      Type-check the harness extensions with tsrs against the pinned harness packages' \
	  'make ts-lint       Lint the harness extensions with type-aware oxlint' \
	  'make ts-fmt        Format the harness extensions with oxfmt' \
	  'make ts-fmt-check  Check the harness extensions'"'"' formatting without rewriting' \
	  'make ts-test       Run the harness extension tests (Node 22.18 or later)' \
	  'make race          Run behavior checks under the race detector' \
	  'make build         Build the hep command into .local/hep' \
	  'make release VERSION=v0.1.0-qa.1       Build private QA assets from a clean checkout of a commit on origin/main' \
	  'make reproducible VERSION=v0.1.0-qa.1  Build the release twice (the second fully rebuilt) and require identical checksums' \
	  'make release-snapshot  Build public release assets and local Docker images without publishing' \
	  'make release-public VERSION=v0.1.0    Publish a GitHub release, Homebrew formula and GHCR image from a tagged commit on origin/main' \
	  'make gate-fast-setup  Install the tools and dependencies for the offline fast gate' \
	  'make gate-fast     Offline fmt-check, lint, test, test-installer, ts-check, ts-lint, ts-fmt-check, ts-test' \
	  'make gate-release  gate-fast, race, reproducible'
tools: need-vxlint need-vxfmt need-vxtest need-vtc
need-vxlint:
	@test -x "$(VXLINT)" || { $(call install-vxc-tool,lint,vxlint); }
need-vxfmt:
	@test -x "$(VXFMT)" || { $(call install-vxc-tool,fmt,vxfmt); }
need-vxtest:
	@test -x "$(VXTEST)" || { $(call install-vxc-tool,test,vxtest); }
need-vtc:
	@test -x "$(VTC)" || { \
	  if [ "$${QUALITY_OFFLINE:-}" = 1 ]; then \
	    printf '%s\n' 'Install the pinned Go test coordinator with make gate-fast-setup.' >&2; exit 1; \
	  fi; \
	  set -eu; mkdir -p "$(VTC_BIN)"; tmp=$$(mktemp -d "$(VTC_BIN)/install.XXXXXX"); \
	  trap 'rm -rf "$$tmp"' EXIT; \
	  git -C "$$tmp" init -q; \
	  git -C "$$tmp" fetch --quiet --depth=1 https://github.com/versatile-sh/vtc.git "$(VTC_REVISION)"; \
	  git -C "$$tmp" checkout --quiet --detach FETCH_HEAD; \
	  (cd "$$tmp" && $(QUALITY_GO_BUILD) go build -o "$$tmp/vtc" ./cmd/vtc); \
	  mv -f "$$tmp/vtc" "$(VTC)"; \
	}
need-version:
	@printf '%s' '$(VERSION)' | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$$' || { printf '%s\n' 'VERSION must be a semantic version such as v0.1.0-qa.1' >&2; exit 2; }
need-clean:
	@test -z "$$(git status --porcelain)" || { printf '%s\n' 'Releases build from a clean checkout; commit or stash your changes.' >&2; exit 1; }
	@git fetch -q origin main || { printf '%s\n' 'Could not fetch origin/main to check the release commit.' >&2; exit 1; }
	@git merge-base --is-ancestor HEAD origin/main || { printf '%s\n' 'Releases build from a commit on origin/main.' >&2; exit 1; }
need-goreleaser:
	@"$(GORELEASER)" --version | grep -Fx "GitVersion:    $(GORELEASER_VERSION)" >/dev/null || { printf '%s\n' 'Install GoReleaser v$(GORELEASER_VERSION) or set GORELEASER.' >&2; exit 1; }
fmt: need-vxfmt
	"$(VXFMT)" -config .vxfmt.yml -cache-dir "$(VXC_CACHE_DIR)" -w $(GO_PACKAGES)
fmt-check: need-vxfmt
	"$(VXFMT)" -config .vxfmt.yml -cache-dir "$(VXC_CACHE_DIR)" -check $(GO_PACKAGES)
lint: fmt-check lint-go
lint-go: need-vxlint
	"$(VXLINT)" -config .golangci.yml -cache-dir "$(VXC_CACHE_DIR)" -timeout "$(VXLINT_TIMEOUT)" ./...
test race: need-vtc
	$(VTC_RUN) --gate checks $@
# vxtest preview: the packages and flags of the checks gate's test step; VTC stays the gate.
test-vx: need-vxtest
	"$(VXTEST)" -all -no-tui -count=1 $${GO_TEST_SCHEDULE:-} $(GO_PACKAGES)
test-installer:
	sh scripts/test-install.sh
need-node:
	@$(NODE) -e 'process.exit(process.features.typescript ? 0 : 1)' 2>/dev/null || { printf '%s\n' 'Node 22.18 or later (built-in TypeScript type stripping) is required; set NODE.' >&2; exit 1; }
# npm ci always installs devDependencies here (--include=dev overrides an
# inherited NODE_ENV=production or omit=dev), and the target is the tsrs it
# provides, so a partial or production-only install is redone.
$(HARNESS_TSRS): harness/package.json harness/package-lock.json
	$(NPM) ci --prefix harness --include=dev --ignore-scripts --no-audit --no-fund
	@test -x "$@" && touch "$@"
harness-deps: need-node $(HARNESS_TSRS)
ts-check: harness-deps
	$(NPM) run --prefix harness typecheck
ts-lint: harness-deps
	$(NPM) run --prefix harness lint
ts-fmt: harness-deps
	$(NPM) run --prefix harness format
ts-fmt-check: harness-deps
	$(NPM) run --prefix harness format:check
ts-test: need-node need-vtc
	NODE="$(NODE)" $(VTC_RUN) --gate checks ts-test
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
stage-public-assets:
	@set -e; out=.local/goreleaser-assets; mkdir -p "$$out"; rm -f "$$out"/omp-chat*.ts; \
	  $(RELEASE_ENV) go run ./harness/cmd/omp-chat-release stage harness "$$out"; \
	  $(RELEASE_ENV) go version > "$$out/GOVERSION"
release-snapshot: need-goreleaser
	$(RELEASE_ENV) "$(GORELEASER)" check
	$(RELEASE_ENV) "$(GORELEASER)" release --snapshot --clean --parallelism 2
release-public: need-version need-clean need-goreleaser
	@set -eu; tag='$(VERSION)'; ref="refs/tags/$$tag"; \
	  printf '%s\n' "$$tag" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$$' || \
	    { printf '%s\n' 'Public releases require a stable vMAJOR.MINOR.PATCH tag.' >&2; exit 1; }; \
	  test "$$(git rev-parse --verify "$$ref^{commit}")" = "$(COMMIT)" && \
	    test "$$(git ls-remote --exit-code origin "$$ref" | cut -f1)" = "$$(git rev-parse --verify "$$ref")" || \
	    { printf '%s\n' 'Push the exact release tag pointing to this commit to origin first.' >&2; exit 1; }; \
	  : "$${GITHUB_TOKEN:?Set GITHUB_TOKEN to a token with write access to hep-cli and homebrew-hep}"; \
	  for repository in hep-cli homebrew-hep; do \
	    test "$$(GH_TOKEN="$$GITHUB_TOKEN" gh api "repos/hepdevorg/$$repository" \
	      --jq '.visibility == "public" and .default_branch == "main" and .permissions.push')" = true || \
	      { printf 'hepdevorg/%s must be public, use main, and grant the release token write access.\n' "$$repository" >&2; exit 1; }; \
	  done
	$(MAKE) --no-print-directory gate-fast race
	@set -eu; work="$$(mktemp -d)"; trap 'rm -rf "$$work"' EXIT; \
	  $(PUBLIC_RELEASE) --skip=publish; \
	  cp .local/goreleaser/SHA256SUMS "$$work/first"; \
	  GOCACHE="$$work/cache" GOCACHEPROG= $(PUBLIC_RELEASE) --skip=publish; \
	  cmp "$$work/first" .local/goreleaser/SHA256SUMS; \
	  printf '%s\n' 'Reproducible: two GoReleaser builds have identical checksums.'; \
	  HEP_RELEASE_REFERENCE="$$work/first" $(PUBLIC_RELEASE) --fail-fast
	sh scripts/publish-formula.sh $(VERSION)
gate-fast-setup: tools harness-deps
	go mod download
gate-fast: export QUALITY_OFFLINE := 1
gate-fast: export GOPROXY := off
gate-fast: export GONOPROXY := none
gate-fast: export GOVCS := *:off
gate-fast: export GOSUMDB := off
gate-fast: export npm_config_offline := true
gate-fast: lint test test-installer ts-check ts-lint ts-fmt-check ts-test
gate-release: gate-fast race
	@$(MAKE) --no-print-directory reproducible VERSION=$${VERSION:-v0.0.0-gate}
