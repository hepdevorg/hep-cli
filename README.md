# hep-cli: the hepos command-line client

`hep` is the command-line client for hepos products. It will host `hep gateway` (hepos
Gateway), `hep todo` (hepos Todo) and `hep approvals` (hepos Approvals); see
[#2](https://github.com/hepdevorg/hep-cli/issues/2) and
[ADR 0001](docs/adr/0001-hep-cli-architecture.md). Internal QA builds ship before the first
public release (owner decision D7); the public release waits for
[#8](https://github.com/hepdevorg/hep-cli/issues/8).

This is not the CLI of the archived `hepdevorg/hep` proof of concept.

## Commands

| Command | What it does |
|---|---|
| `hep version [--json]`, `hep --version` | The version, commit and platform of this build |
| `hep gateway install` | Configure omp, Claude Code, Codex, OpenCode and Pi to use hepos Gateway |
| `hep gateway status` | Each installed harness, its version, and whether the key works |
| `hep gateway uninstall [--logout]` | Remove hepos Gateway and restore what was there before |
| `hep gateway token --harness <id>` | Print the key for a harness's helper (refuses a terminal) |

Every command accepts `--json` for one machine-readable JSON document on stdout; help stays
text.

### Exit codes

| Code | Name | Meaning |
|---|---|---|
| 0 | `ok` | Done, including "nothing to change" |
| 1 | `failure` | Unexpected or transient failure |
| 2 | `usage` | Invalid flags or arguments; nothing changed |
| 3 | `not_found` | The named thing does not exist |
| 4 | `conflict` | The change would overwrite your edit; retry with `--force` |
| 5 | `auth` | Missing, expired or refused credentials |
| 6 | `blocked` | An unmet precondition outside hep's control |
| 7 | `waiting` | A person must decide; no hep command can |
| 130 | `interrupted` | Cancelled |

With `--json`, errors are printed to stderr as `{"error":{"code":"<name>","message":"…"}}`.

### Credentials

hep keeps secrets in the OS credential store (macOS Keychain, the Linux Secret Service) under
the service `hep`. Without one (for example WSL or a headless server), pass
`--allow-file-storage` where a command stores a secret: hep then writes a mode-0600 file in
`~/.config/hep/credentials` (mode 0700). Secrets are never read from arguments or printed to a
terminal.

### hepos Gateway (key mode)

```sh
hep gateway install --env qa        # pick harnesses; prompts for the key without echo
hep gateway install --env qa --harness omp,claude-code,codex,pi --yes --key-stdin < key.txt
```

The key (`hep-v1-…`, from the console) goes into the credential store; each harness config
calls `hep gateway token` by hep's absolute path (symlinks resolved), so no harness file holds
it. That hep must be one no other user can replace: `hep gateway install` refuses (exit 6) a
`go run` build, one under `TMPDIR` (default `/tmp`), or one where the file or any directory
above it is writable by others or owned by someone other than you or root. Where one is
group-writable instead (Homebrew's `/usr/local/bin` on Intel macOS), it installs and warns,
naming the path and the group. Install hep in a directory only you can write, such as
`~/.local/bin`. After moving or upgrading hep (a Homebrew upgrade moves its Cellar path),
re-run `hep gateway install` so the configs name the new path.
OpenCode cannot run a helper, so installing it, or changing the key while it is installed,
needs `--opencode-key-file` (a mode-0600 key file; `hep gateway status` reports when it is out
of date). Existing files are backed up before the first change into
`~/.config/hep/gateway/backups` (mode 0700, never next to the file), `--dry-run` prints a
redacted diff, and `hep gateway uninstall` restores them byte for byte (a backup it could not
restore exactly is kept and named). `--scope project` (Claude Code) writes only
`.claude/settings.local.json` in the project and refuses when it or `.claude` is a symlink, or
when hep's configuration directory (`XDG_CONFIG_HOME/hep`) resolves inside the project's Git
worktree. Then pick a gateway model: `hep-qa/<model>` in omp, OpenCode and Pi, the plain model
ID in Claude Code (`claude --model claude-opus-5.5`), and `codex --profile hep-qa` in Codex
unless installed with `--make-default`. omp and Pi talk to Claude models over Anthropic
Messages (`/v1/messages`: a model the gateway lists with an Anthropic endpoint, or, listed
without endpoint types, one by Anthropic or named `claude-*`) and to every other model over
Chat Completions. hep fixes each model's wire from the listing at install time (for omp,
`modelOverrides`, needed until the gateway lists endpoint types for slugs, hepg#333); re-run
`hep gateway install` after the workspace's models change. Minimum versions: omp 19,
Claude Code 2.1.257, Codex 0.164, OpenCode 2.1, Pi 1.5.2.

## Development

Requirements: Go (see `go.mod`).

```sh
make tools          # pinned golangci-lint v2.15.0 into .local/tools
make gate-fast      # fmt-check, lint, unit tests
make gate-release   # gate-fast, race, reproducible release check (the merge gate; RULES.md)
make build          # .local/hep
```

There is no CI; the local gate is the merge authority (RULES.md).

### Releases

```sh
make release VERSION=v0.1.0-qa.1        # clean checkout of a commit on origin/main → .local/dist/v0.1.0-qa.1/: binaries, SHA256SUMS, GOVERSION
make reproducible VERSION=v0.1.0-qa.1   # builds twice, the second a full rebuild with an empty cache; checksums must match
```

Release binaries are built without cgo, with `-trimpath`, no build ID, the `go.mod` toolchain
(`GOTOOLCHAIN`) and pinned target levels (`GOAMD64=v1`, `GOARM64=v8.0`), and no inherited
`GOFLAGS`, so anyone with the same commit reproduces the checksums.
