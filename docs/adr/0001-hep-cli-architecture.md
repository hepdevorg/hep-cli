# ADR 0001: the hep command

Status: accepted (2026-11-24); amended 2026-11-25 (exit codes 8 and 9 for `hep approvals`,
[hep-cli#6](https://github.com/hepdevorg/hep-cli/issues/6)); amended 2026-12-09 (§5, per-service
URL overrides, owner decision); amended 2026-12-09 (§4, transparent file storage, owner
decision); amended 2026-12-27 (owner decision: hep has no Chat commands, so the Chat device seat in
§4 and §5 and its `chat-device/` directory no longer exist).
Sources: [hep-cli#2](https://github.com/hepdevorg/hep-cli/issues/2) (the shared binary),
[hep-cli#3](https://github.com/hepdevorg/hep-cli/issues/3) (delivery checklist), the
[connect-and-use spec](https://github.com/hepdevorg/planning/blob/main/products/hepg/connect-and-use/spec.md)
(`hep gateway`, owner decision D7).

## Context

`hep` is the one command-line client for hepos products: `hep gateway` (hepos Gateway), then
`hep todo` (hepos Todo) and `hep approvals` (hepos Approvals). People and coding agents run it,
so its output, exit codes and credential handling are a contract. It is a short-lived client:
it serves nothing and holds no shared state.

## Decisions

1. **Shape.** Go, one binary `hep`, a cobra command tree in `internal/cli`. Each product gets
   one subcommand group backed by a public client in `pkg/<product>`. The CLI originally
   imported those clients from private service modules (hep-cli#3). Public builds must
   work without repository credentials, so the reusable client contract now lives here.
   Unlike the hepos services, hep uses no Fx: a
   command has no lifecycle beyond its run. Every command reads its streams, environment and
   credential store from one `cli.Env`, so tests run real commands against fixture home
   directories, and nothing reads the process environment directly (lint-enforced).

2. **Output.** Lean text by default; `--json` prints one JSON document on stdout (help stays
   text). Errors go to stderr once, as `hep: <message>`, or with `--json` as
   `{"error":{"code":"<name>","message":"…"}}`. Errors never echo arguments or flag values: a
   person may have pasted a secret in the wrong place.

3. **Exit codes** (`internal/exit`; values and names never change once released):

   | Code | Name | Meaning |
   |---|---|---|
   | 0 | `ok` | Done, including "nothing to change" |
   | 1 | `failure` | Unexpected or transient failure (I/O, network, server error) |
   | 2 | `usage` | Invalid flags or arguments; nothing changed |
   | 3 | `not_found` | The named thing does not exist |
   | 4 | `conflict` | The change would overwrite a person's edit; retry with `--force` |
   | 5 | `auth` | Missing, expired or refused credentials |
   | 6 | `blocked` | An unmet precondition outside hep's control (unsupported version, no secure storage, no terminal for a required prompt) |
   | 7 | `waiting` | A person must decide; no hep command can make the decision |
   | 8 | `rejected` | A decision, or what replaced it, refuses the thing waited on (hepos Approvals: changes requested, superseded, withdrawn, evidence invalidated); change it and ask again |
   | 9 | `stale_capture` | An approval covers content the local repository no longer has (a covered path changed since capture); capture and propose again |
   | 10 | `wrong_workspace` | The credential is for another workspace than the command was told to work in; nothing was sent or written there |
   | 130 | `interrupted` | Cancelled by SIGINT, SIGTERM or SIGHUP |

4. **Credentials.** Secrets (product keys, refresh tokens, the Chat device seat) live in the
   OS credential store (Keychain, Secret Service) under service `hep` when available at creation.
   Keep a file-backed sign-in and its access tokens in files on refresh and replacement:
   moving them to a keyring would lock out other terminals of the same OS account.
   Amended 2026-12-09 (owner decision): when it is unavailable, a secret goes into a mode-0600
   file in a mode-0700 `credentials` directory of its state (§5) without an opt-in, so storage
   is transparent to people on machines without a keyring (WSL); each command that stores into
   a file says so once on stderr, never with the secret. Files and directories with wider
   permissions, and symlinks, are refused; a secret is read from wherever it was stored.
   Secrets are never accepted on argv (no-echo prompt or stdin only), never printed to a
   terminal, and never logged. A command that hands a secret to another program (a harness's
   key helper) writes it only to a non-terminal stdout.

5. **Configuration.** hep's configuration (install manifest, backups, product keys) lives
   under `$XDG_CONFIG_HOME/hep` (default `~/.config/hep`). Amended 2026-12-09 (owner decision):
   the OS account's own state (hep's sign-in in `session/`, the Chat device seat in
   `chat-device/`, their locks and markers) lives under `<account home>/.local/state/hep`, the
   home resolved from the OS account database rather than `$HOME` or `$XDG_*`, because a
   sign-in belongs to the OS account: every config directory, harness and agent of that account
   shares the one sign-in, its lock and its revocations. The move from `~/.hep-session` and
   `~/.hep-chat-device` is a clean cutover with no migration or legacy reader: OS credential
   store entries carry over by name, but the old directories' keyring markers, locks and
   file-backed sign-ins do not, so a person signs out (or revokes in Accounts) with the old
   version before upgrading, removes those directories, and signs in again (README,
   "Upgrading"). Service hosts come from profiles compiled into the binary (`--env`), never
   from downloaded files. Amended 2026-12-09 (owner decision): a person may replace any one
   origin of the chosen profile with its `HEP_<SERVICE>_URL` variable, read through `cli.Env`,
   so hep reaches a hepos environment whose hosts the binary does not know
   without a new build. One table in `internal/gateway` maps every
   variable to its profile field; no product keeps hosts of its own. An exact match for the
   compiled origin counts as unset, including in credential names and harness commands.
   Because hep sends access
   tokens and `hep_` keys to these origins and agents can set variables:
   - a value must be an ASCII origin (`https://host[:port]`; `http://` only for a loopback
     host, no userinfo, path, query or fragment), or the command refuses with `usage` before any
     request, naming the variable and never echoing its value;
   - every command that resolves a profile with an override writes
     `hep: <VAR> overrides <service> with <origin>` to stderr, once per variable;
   - sign-ins, cached access tokens and stored keys belong to the compiled environment's realm.
     With overrides, their names include a 128-bit hash of that realm and the set variables and
     origins. Moving QA to `*.qa.hep.dev` requires new credentials, including a new QA
     provider ID for harnesses and a realm on generated Gateway helpers: neither old credentials
     nor new ones may cross the change of hosts. Explicit `HEP_*_API_KEY` keys are used as given;
   - the commands that serve or change harnesses, whose configuration holds the compiled hosts
     and which run hep with their own environment (`hep install`, `hep uninstall`, `hep gateway
     token`, `hep mcp serve`), refuse while any is set.

6. **Releases.** `make release VERSION=…` builds Linux and macOS binaries (amd64, arm64)
   without cgo, with `-trimpath`, no build ID, the `go.mod` toolchain and pinned target levels,
   from a clean checkout of a commit on `origin/main`, plus `SHA256SUMS` and `GOVERSION`;
   `make reproducible` builds twice (the second a full rebuild with an empty build cache) and
   requires identical checksums. Internal QA builds (`v0.x.y-qa.N`) may ship before the first
   public release (owner decision D7). The first release's Todo and Approvals prerequisite
   (backlog decision #13, hep-cli#8) was accepted in [planning#149](https://github.com/hepdevorg/planning/issues/149).
   `make release-public` publishes stable binaries and the Homebrew formula to a public
   distribution repository and the container to GHCR. The CLI source is public.

## Consequences

- Scripts and agents branch on exit codes and `--json`, never on text.
- A machine without a keyring keeps hep's secrets in private files; the stderr notice is the
  person's signal that they are on disk.
