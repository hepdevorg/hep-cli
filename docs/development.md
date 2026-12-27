# Development

[Back to the hep README](../README.md)

### Build from source

Build from a checkout with the Go version in `go.mod`. No GitHub login, private module
access or workspace checkout is required.

```sh
go install ./cmd/hep
```

Add your `GOBIN`, or `$(go env GOPATH)/bin` if unset, to `PATH`.

Import reusable Go clients from `github.com/hepdevorg/hep-cli/pkg/<product>`:
`accounts`, `approvals`, `brain`, `byok`, `flows`, `publish` or `todo`. Keep command parsing,
credential storage and terminal output in `internal/`. Clients take credentials from
the caller and must build using only public dependencies.

The command reference is [`commands.md`](commands.md), an index, plus one page per product
in [`commands/`](commands). Document a command on its product's page: `make test` fails when
a command or flag is missing.

### Local checks

Requirements: Go (see `go.mod`), Node 22.18 or later and npm (the harness extension checks).

```sh
make gate-fast-setup # install pinned tools, public Go modules, and locked harness dependencies
make gate-fast       # offline fmt-check, lint, Go/installer/harness tests, ts-check, ts-lint and ts-fmt-check (before each push)
make gate-release    # gate-fast, race, reproducible release check (before every release)
make build          # .local/hep
make ts-test        # harness extension tests on Node's built-in type stripping, against a fake issuer and gateway
make ts-check       # npm ci of the pinned harness packages into harness/node_modules, then tsrs
make ts-lint        # type-aware oxlint with harness/.oxlintrc.json; inline disable directives fail
make ts-fmt         # oxfmt with harness/.oxfmtrc.json (ts-fmt-check checks without rewriting)
make test-vx        # the Go tests through vxtest (preview; make test stays the gate)
```

`make lint` uses vxlint with `.golangci.yml`; `make fmt` and `make fmt-check`
use vxfmt with `.vxfmt.yml`. VTC (`vtc`) runs the Go, Go race, and Node
test suites in full from `vtc.yml` and records logs under `.vtc/runs/`.

Tools are built on first use and reused across worktrees under
`${XDG_CACHE_HOME:-~/.cache}/hep-cli/`.

The `cli-quality` workflow runs the fast checks in parallel, then checks the Go
race suite and release reproducibility without publishing anything. See
[RULES.md](../RULES.md) for the exact-head verification required before merge.

### The search model of `hep history`

`internal/history/embed` runs BAAI/bge-small-en-v1.5 in Go. Its tests compare tokens and vectors with
Hugging Face's own code on a tiny random model in `testdata/`. A change to the package also needs a
comparison with the real model (133 MB, downloaded after the first `hep history search`), on amd64 and, through QEMU
as below, on arm64. So does another version of `golang.org/x/text`. Each run writes its own
`testdata/compared.<architecture>.sha256`; commit both, or `TestComparedWithTheRealModel` fails. An emulated
run counts, and the record says so:

```sh
HEP_TEST_HISTORY_MODEL=~/.local/share/hep/history/model go test ./internal/history/embed
```

Run the arm64 kernel on an amd64 Linux machine through QEMU (`docker run --privileged --rm
tonistiigi/binfmt --install arm64` once):

```sh
cd internal/history/embed && GOARCH=arm64 go test -c -o /tmp/embed.test . &&
  HEP_TEST_HISTORY_EMULATOR=QEMU HEP_TEST_HISTORY_MODEL=~/.local/share/hep/history/model \
    /tmp/embed.test -test.timeout 30m
```

`GODEBUG=cpu.avx2=off` makes any `hep history` command use the plain Go path on amd64.
`testdata/generate.py` writes the reference files.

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
Grant the release token **Contents: write** on both repositories. To authenticate Docker
to GHCR, use a classic GitHub personal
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
   credentials. Check the release checksums. Run `go install` at the exact tag without
   credentials, then authenticate to pull the GHCR image. Test an anonymous pull only if the package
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
