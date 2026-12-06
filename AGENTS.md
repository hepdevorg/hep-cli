## Agent skills

### Issue tracker

Product tickets live in the planning repository (`hepdevorg/planning`) and the "Hep Planning"
project; repository-local issues live in `hepdevorg/hep-cli` (the delivery checklist is #3).

### Pull requests

Open every pull request as a draft, then mark it ready for review once the local gates pass.
See [RULES.md](RULES.md) for the exact-head CI and local merge evidence. Merge with
`--match-head-commit`. Write commit messages to a file and commit with `git commit -F <file>`.

### Domain docs

Single-context layout: root `GLOSSARY.md` and `docs/adr/`. Use the existing terms and ADRs
rather than inventing parallel conventions. Repository rules are in `RULES.md`.

## Engineering constraints

- `hep` is a client ([ADR 0001](docs/adr/0001-hep-cli-architecture.md)). Commands take their
  streams, environment and credential store from `cli.Env`; nothing reads the process
  environment or writes to the process's streams directly (lint-enforced). There is no Fx.
- hep consumes each product's own client package and never implements a product protocol a
  second time.
- Local development MUST work on both Linux and macOS (arm64 and amd64). Make targets and
  scripts must not assume the host OS, architecture or userland.
- Shared mutable state MUST use `github.com/puzpuzpuz/xsync/v4` concurrent structures or
  `sync/atomic`, never mutexes (including `xsync.RBMutex`) or custom lock substitutes.
- Apply the strict vxlint and vxfmt checks to production and test code. Keep `wsl_v5`, gofumpt
  and golines; no blanket exclusions or suppressed findings.
- Keep the exit-code contract (`internal/exit`, ADR 0001): never change a released code's value
  or meaning.

## Security invariants

- Never accept a secret on argv, print it to a terminal, log it or put it in an error message.
  Read secrets from a no-echo prompt or stdin. A helper that hands a secret to another program
  writes it only to a non-terminal stdout.
- Secrets live in the OS credential store whenever it answers; without one, in a private
  mode-0600 file (mode-0700 directory, never through a symlink or a wider-mode file), announced
  once on stderr per command, never with the secret (ADR 0001 §4).
- A child program gets its environment from `config.Source.Child`: exact variable names only (no
  prefix or wildcard), a base set plus the groups its purpose names (proxy and CA only for network
  I/O), and only the key it is launched with, set through its `extra` argument. Never pass
  `os.Environ()` or a whole `Source` to `exec`.
- Service hosts come from profiles compiled into the binary, never from downloaded files; a
  person may override one origin with its `HEP_<SERVICE>_URL` variable (ADR 0001 §5): only an
  ASCII origin (https, http for loopback), announced on stderr, never echoed when refused, with
  credentials keyed by the hosts they belong to; `hep install`, `hep uninstall`, `hep gateway
  token` and `hep mcp serve` refuse while one is set.
- Files hep writes into other programs' configuration are written atomically, keep their mode,
  are backed up before the first change, and never hold a secret.

## Verification

- Setup, run and test commands belong in `README.md`.
- Behavior is tested through the real commands against fixture home directories (`cli.Env`),
  not through internal helpers alone.
