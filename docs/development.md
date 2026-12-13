# Development

[Back to the hep README](../README.md)

### Build from source

This repository is public. Building `v0.1.0` requires Go 1.27.1 or later and GitHub read
access to its private Go dependencies. If Git doesn't already have credentials for those
repositories, run `gh auth login` and `gh auth setup-git` once. Then install:

```sh
GOPRIVATE='github.com/hepdevorg/*' go install github.com/hepdevorg/hep-cli/cmd/hep@v0.1.0
```

Use the desired tag. Add your `GOBIN`, or `$(go env GOPATH)/bin` if unset, to `PATH`.
Use Homebrew or a release binary if you don't have dependency access.

### Local checks

Requirements: Go (see `go.mod`), Node 23.6 or later and npm (the harness extension checks).

```sh
make gate-fast-setup # install pinned tools, private Go modules, and locked harness dependencies
make gate-fast       # offline fmt-check, lint, Go/installer/harness tests and ts-check (before each push)
make gate-release    # gate-fast, race, reproducible release check (before every release)
make build          # .local/hep
make ts-test        # harness extension tests on Node's built-in type stripping, against a fake issuer and gateway
make ts-check       # npm ci of the pinned harness packages into harness/node_modules, then tsc
```

`make lint` uses vxlint with `.golangci.yml`; `make fmt` and `make fmt-check`
use vxfmt with `.vxfmt.yml`. VTC (`shinsoku`) runs the Go, Go race, and Node
test suites in full and records logs under `.shinsoku/runs/`.

Tools are built on first use and reused across worktrees under
`${XDG_CACHE_HOME:-~/.cache}/hep-cli/`.

The `cli-quality` workflow runs the fast checks in parallel, then checks the Go
race suite and release reproducibility without publishing anything. See
[RULES.md](../RULES.md) for the exact-head verification required before merge.

### Releases

For internal QA builds, build from a clean checkout of a commit on `origin/main`:

```sh
make gate-release VERSION=v0.1.0-qa.1
make release VERSION=v0.1.0-qa.1
```

Share every file from `.local/dist/v0.1.0-qa.1/` through an access-controlled location,
not a public GitHub release.
`make reproducible VERSION=…` builds twice, the second a full rebuild with an empty cache.

For public releases, use [GoReleaser v2.20.6](https://github.com/goreleaser/goreleaser/releases/tag/v2.20.6)
and Docker Buildx with a multi-platform builder (`docker-container` driver). One-time setup:
both `hepdevorg/hep-cli` and `hepdevorg/homebrew-hep` must be public with branch `main`.
Grant the release token **Contents: write** on both repositories. Some Go dependencies require
repository read access. To authenticate Docker to GHCR, use a classic GitHub personal
access token with `write:packages` (authorize it for org SSO if required). Pass it on stdin to
`docker login ghcr.io --username <github-login> --password-stdin`.
Keep the GHCR package **Internal** unless the owner approves a public image after reviewing
its contents.

1. Run `make release-snapshot` to validate the config and build without uploading. It builds
   four binaries and their tarballs, checks the installer and bundle checksums, generates
   `.local/goreleaser/hep.rb`, and loads two Docker images with `-amd64` and
   `-arm64` suffixes.
   Run `make test-installer` for offline install, pinning and checksum failure checks.
2. From a clean checkout of a reviewed `origin/main` commit, create and push the stable tag
   in **this** repository so `go install` can find it. Use an annotated tag with no private
   content and substitute the intended version for `v0.1.0`:

   ```sh
   git tag -a v0.1.0 -m 'hep v0.1.0'
   git push origin refs/tags/v0.1.0
   make release-public VERSION=v0.1.0  # GITHUB_TOKEN must be in the environment
   ```

   The target runs the fast and race checks, then compares two GoReleaser builds
   (the second has an empty Go build cache). It verifies the final artifacts and generates
   the Homebrew formula from their checksums before the first push. GoReleaser pushes the
   multi-platform GHCR tag and uploads the release assets to `hepdevorg/hep-cli`.
   The target then updates the formula in `hepdevorg/homebrew-hep` to use those assets.
   If only the tap update fails, retry `sh scripts/publish-formula.sh v0.1.0` from the
   same checkout with `GITHUB_TOKEN` set. It compares the local manifest with the one
   GitHub published before updating the formula.
3. Verify that Homebrew, the shell installer, and direct downloads work without GitHub
   credentials. Check the release checksums. With authenticated access, run `go install`
   at the exact tag and pull the GHCR image. Test an anonymous pull only if the package
   is public. Add reviewed release notes to the `hepdevorg/hep-cli` release.

Release binaries are built without cgo, with `-trimpath`, no build ID, the `go.mod` toolchain
and pinned target levels (`GOAMD64=v1`, `GOARM64=v8.0`), and no inherited `GOFLAGS`.
The same commit and version reproduce the binaries.

Each release also carries the omp Chat extension's modules, byte for byte from `harness/`:
`omp-chat.ts`, every non-test `omp-chat-*.ts`, and every module they import, found by
following their relative imports. `SHA256SUMS` lists them with the binaries. The build fails,
and publishes nothing, if an import does not resolve to a module beside it, a module is not a
regular file (a symlink would ship what it points to), a module is not named `omp-chat*.ts`
(the only assets users download), or the staged bundle differs from that set
(`go run ./harness/cmd/omp-chat-release check harness DIR`).
