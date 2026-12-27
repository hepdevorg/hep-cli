# Conventions

[Command reference](../commands.md)

## Exit codes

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
| 8 | `rejected` | Changes requested, superseded, withdrawn or evidence invalidated; change and ask again |
| 9 | `stale_capture` | An approval covers content your `HEAD` no longer has; capture and propose again |
| 10 | `wrong_workspace` | The credential is for another workspace than `--workspace` names; nothing was sent or written there |
| 130 | `interrupted` | Cancelled |

With `--json`, errors are printed to stderr as `{"error":{"code":"<name>","message":"…"}}`.

## Suggested commands

When hep suggests a command, in an error or in its output, the command carries the environment
(`--env qa`) and the `--workspace` the current one ran with, where that command takes them, so
copying it from QA output runs it against QA. The default environment, `prod`, needs no flag.

## Alpha commands

`hep alpha` holds commands that are not finished, such as [`hep alpha arena join`](arena.md). Any release may
change or remove them without notice, so do not build scripts on them. A command that is ready loses the word
`alpha`, and its alpha name stops working in the same release.

## Credentials

hep keeps secrets in the OS credential store (macOS Keychain, the Linux Secret Service) under
the service `hep` when available at sign-in. Without one (for example WSL or a headless server), hep
keeps each secret in a private mode-0600 file instead, with no flag to pass: the sign-in and
its tokens in `~/.local/state/hep/session/credentials`, the Chat device seat in
`~/.local/state/hep/chat-device/credentials`, keys, and the key of [`hep history`](history.md), in `~/.config/hep/credentials` (each mode
0700).
A command that stores into one says so once on stderr, never on stdout and never with the
secret, for example `hep: keeping hep's sign-in in
/home/you/.local/state/hep/session/credentials (mode 0600)`. hep refuses a credential file or directory with
wider permissions, or a symlink in its place, rather than write through it, and reads each
secret from wherever it was stored. Secrets are never read from arguments or printed to a
terminal.

## Service URLs

`--env` picks the compiled hosts (`qa`: `*.qa.hep.dev`). To reach an environment on other
hosts, set one variable per origin; each applies on top of the chosen `--env`:

| Variable | Replaces |
|---|---|
| `HEP_ISSUER_URL` | the hepos issuer (sign-in) |
| `HEP_ACCOUNTS_API_URL` | hepos Accounts API (`hep workspaces`, `hep key link`) |
| `HEP_ACCOUNTS_CONSOLE_URL` | hepos Accounts console (where keys are made) |
| `HEP_GATEWAY_URL` | hepos Gateway |
| `HEP_GATEWAY_CONTROL_URL` | hepos Gateway API used for BYOK |
| `HEP_GATEWAY_CONSOLE_URL` | hepos Gateway console |
| `HEP_TODO_API_URL` | hepos Todo API |
| `HEP_TODO_CONSOLE_URL` | hepos Todo console (decision inbox links) |
| `HEP_APPROVALS_API_URL` | hepos Approvals API |
| `HEP_APPROVALS_CONSOLE_URL` | hepos Approvals console |
| `HEP_PUBLISH_API_URL` | hepos Publish API |
| `HEP_FLOWS_API_URL` | hepos Flows API |
| `HEP_FLOWS_CONSOLE_URL` | hepos Flows console |
| `HEP_FLOWS_HOOKS_URL` | hepos Flows webhooks |
| `HEP_MCP_URL` | hepos MCP Gateway |
| `HEP_MCP_CONSOLE_URL` | hepos MCP console (`hep mcp list` and `hep overview` links) |
| `HEP_REGISTRY_API_URL` | hepos Registry API |
| `HEP_REGISTRY_GIT_URL` | hepos Registry git |
| `HEP_REGISTRY_CONSOLE_URL` | hepos Registry console |
| `HEP_CHAT_API_URL` | hepos Chat API |
| `HEP_CHAT_CONSOLE_URL` | hepos Chat console |
| `HEP_ARENA_URL` | hepos Arena |
| `HEP_BRAIN_API_URL` | hepos Brain API |
| `HEP_BRAIN_CONSOLE_URL` | hepos Brain console (`hep overview` links) |

QA uses `https://id.qa.hep.dev` and `https://api.brain.qa.hep.dev` without
overrides. To use a different installation, set its trusted origins before signing
in and keep the same variables set when running commands. For example:

```sh
export HEP_ISSUER_URL=https://id.custom.example
export HEP_BRAIN_API_URL=https://api.brain.custom.example
hep --qa login
hep --qa brain ls
```

hep sends access tokens and `hep_` keys to these origins, so:

- Each value must be an origin, `https://host[:port]` with an ASCII host (use the `xn--` form
  of an international name) and no user, path (not even `/`), query or fragment; `http://` only
  for a loopback host (`localhost`, `127.0.0.0/8`, `::1`). Anything else refuses the command
  (exit 2) before any request, naming the variable but never its value.
- Setting a URL to the exact built-in origin for the selected environment has the same
  effect as leaving it unset. Terminals with and without these settings share one login.
  If an older version stored a separate login for redundant settings, revoke that session
  in hepos Accounts. Sign in once if the shared login is missing.
  This also applies when you mix redundant settings with custom origins. Re-enter any
  stored product keys for the new profile. Keys never move between profiles automatically.
- Every command that resolves its `--env` with a changed origin says so on stderr (never
  stdout, so `--json` stays clean), one line per variable: `hep: HEP_TODO_API_URL overrides
  hepos Todo API with https://api.todo.custom.example`.
- Sign-ins, cached access tokens and stored keys belong to the hosts they were made for: with
  any override set, hep keeps them under the `--env` name plus a 128-bit hash of the QA
  realm (if applicable), set variables and their origins. A `hep login --env qa` on the
  compiled hosts and one with overrides are two separate sign-ins, neither ever sent to the
  other's hosts; `hep logout` and
  `hep key` act on the one the current variables select. Keys in `HEP_*_API_KEY` variables are
  used as given.
- `hep install`, `hep uninstall` (including `--logout`), `hep gateway token` and `hep mcp serve`
  refuse changes to the built-in origins: harnesses run hep later with their own environment and the
  hosts hep wrote for the compiled `--env`, and the sign-ins and keys they use belong to those
  hosts.

## Update check

`hep version --check` looks up the newest release on
[hep-cli Releases](https://github.com/hepdevorg/hep-cli/releases/latest) (no GitHub account
needed) and, when it is newer than this build, prints one more line with the upgrade command:
`brew upgrade hepdevorg/hep/hep` for a Homebrew install, else the
[shell installer](../install.md#shell-installer). hep remembers the answer in
`$XDG_STATE_HOME/hep/release-check.json` (default `~/.local/state/hep/release-check.json`) and
asks GitHub again only after a day, or an hour after a lookup that failed; each lookup gives up
after 3 seconds. A build without a release version (built from source) is never told to
upgrade.

With `--json` it adds three fields to `hep version --json`:

```json
{"version":"v0.1.3","go":"go1.26.0","platform":"darwin/arm64","latest":"v0.1.4","update_available":true,"upgrade_command":"brew upgrade hepdevorg/hep/hep"}
```

`hep install` asks for the newest release of the hepos plugin on
[hep-plugins Releases](https://github.com/hepdevorg/hep-plugins/releases/latest) once in every run, for up to 3 seconds too, and
remembers it in `plugin-release-check.json` beside that file. A lookup that fails leaves what is there. `hep status` asks
nobody and uses what is remembered; `--no-plugin` needs neither.

When the release cannot be found (offline, GitHub unreachable), `latest` is `null`,
`update_available` is `false`, and the command still exits 0.
