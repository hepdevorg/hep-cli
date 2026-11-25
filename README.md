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
| `hep install [product]` | Set up hepos products in your harnesses: without a product, pick them (in a terminal; `--yes` takes every one), then show what is installed. Products: `gateway` (omp, Claude Code, Codex, OpenCode and Pi) and `hepm`; `--auth login\|key`, login by default |
| `hep status [--env]` | What hep installed, per product and harness: each harness's version, its sign-in or key, the Gateway's `/v1/models` check, and drift (`--json`: one document keyed by product) |
| `hep uninstall <product>` | Remove a product and restore what was there before (`--logout` also deletes the product's key, signs hep out once no remaining install uses its sign-in, and for the Gateway signs the harnesses out where possible) |
| `hep login`, `hep logout` | Sign hep in to hepos once for every product (device code); sign it out |
| `hep gateway token --harness <id> --auth login\|key` | Print a hepos Gateway access token from hep's sign-in (login) or the key (key) for a harness's helper; the configuration names which (refuses a terminal) |
| `hep mcp serve --server hepm --auth login\|key` | The stdio MCP server harnesses start for hepos MCP Gateway; adds an access token from hep's sign-in (login) or the stored key (key) to each request |

Every command accepts `--json` for one machine-readable JSON document on stdout; help stays
text.

### hep login

```sh
hep login --env qa      # one device sign-in for every product that runs on it
hep logout --env qa     # revoke it at the issuer and delete it
```

`hep login` signs hep in once as the hepos device client `hep` (accounts ADR 0014): open the
address it shows, confirm the code and pick the workspace. The approval page lists the products
the sign-in grants, those the workspace has turned on: hepos Gateway (`hepg-data`), the hepos
Suite MCP (`https://mcp.os.qa.hep.dev` on QA), hepos MCP Gateway (`hepm-data`) and hepos
Registry (`heps-api`). hep then mints a short-lived access token for one product at a time from
that one sign-in: `hep gateway token` for Claude Code and Codex before 0.166, and
`hep mcp serve --auth login` for hepm. `hep login` lists which products the sign-in grants.

- A product the workspace did not grant (or turned off later) is answered `invalid_target` by
  the issuer; hep says it is not part of the sign-in and, once the product is turned on, to run
  `hep login` again. The other products keep working.
- Every mint rotates the sign-in's one refresh token. hep takes `session-<env>.lock` (an OS
  exclusive lock in `~/.config/hep/gateway`) around reading the stored sign-in, refreshing and
  storing the successor, and reads the sign-in again after taking it, so two harnesses never
  present the same refresh token; `hep login`'s swap and `hep logout` hold the same lock.
- Signing in again replaces the earlier sign-in and revokes it at the issuer, so a re-sign-in
  leaves no session behind. One the issuer does not confirm revoking is kept as
  `session-<env>-revoke` (with its issuer, to which alone it goes, and its sign-in, never
  revoked while still active), apart from the active sign-in, and revoked again at the next
  token (within a 3-second budget), `hep login` or `hep logout`, which revokes the active
  sign-in first. `hep login` refuses while the OS credential store cannot read the sign-in it
  would replace, or that list; with `--allow-file-storage` it goes on only when hep never kept
  them there (the non-secret markers `~/.config/hep/credentials/session-<env>.keyring` and
  `session-<env>-revoke.keyring`, made durable before any keychain write, which goes to the
  private file instead when the keychain did not answer first, and removed only once the
  keychain answers that the secret is gone, are absent).
- hep keeps the sign-in in the credential store as `session-<env>` (refresh token, who, which
  workspace, which products it grants) and each product's last access token as
  `session-<env>-<product>`. Without an OS credential store pass `--allow-file-storage`.
- The hepos account API refuses these tokens: key mode (`--auth key`) still needs a key made in
  the product's console.

### hep install

```sh
hep install --env qa                      # pick the products, then each product's harnesses
hep install gateway --env qa --harness omp,claude-code --yes   # one product, its own flags
hep status --env qa
```

`hep install` takes the products' shared flags (`--env`, `--harness`, `--auth`, `--yes`,
`--dry-run`, `--force`, `--allow-file-storage`, `--key-stdin`, and the Gateway's `--scope`,
`--make-default`, `--opencode-key-file`) and runs each picked product's installer in turn; a
product whose changes you decline is skipped and the others go on. With `--json`, name one
product. Each product has its own key; `--key-stdin` reads one key per line from a pipe (never a
terminal: there, leave it out and paste each key at the no-echo prompt), one for each picked
product in picker order, all read and checked before any product runs.

### hepos MCP Gateway (hepm)

```sh
hep install hepm --env qa --harness omp,claude-code,codex,opencode --yes      # on hep's sign-in
hep install hepm --env qa --auth key --harness omp --yes --key-stdin < key.txt  # with a key
hep uninstall hepm --env qa            # keeps hepm's key and hep's sign-in
hep uninstall hepm --env qa --logout   # also deletes the key (refused while another harness still has hepm) and signs hep out once nothing uses its sign-in
```

hepm serves your workspace's third-party MCP servers as one MCP server
(`https://gw.mcp.qa.hep.dev/` on QA). `hep install hepm` adds it to each harness with an MCP client
as a stdio server named `hepm-qa` (`hepm` on prod) that runs `hep mcp serve --env qa --server
hepm --auth login` (or `--auth key`) by hep's absolute path:

| Harness | Where |
|---|---|
| omp | `<agent dir>/mcp.json` `mcpServers.hepm-qa` (with `cwd` your home, so one process serves every project) |
| Claude Code | `~/.claude.json` (or `$CLAUDE_CONFIG_DIR/.claude.json`) `mcpServers.hepm-qa`, the user scope |
| Codex | `$CODEX_HOME/config.toml` `[mcp_servers.hepm-qa]` |
| OpenCode | `opencode.json` `mcp.hepm-qa` (`"type": "local"`) |
| Pi (1.5.2 and later) | `<agent dir>/mcp.json` (`~/.pi/agent`, or `$PI_CODING_AGENT_DIR`) `mcpServers.hepm-qa`, as `pi mcp add` writes it |

`hep mcp serve` bridges the harness's MCP messages (stdin and stdout) to hepm's Streamable HTTP
endpoint and adds the credential its configuration names. In login mode (the default) that is a
`hepm-data` access token minted from hep's sign-in (`hep login`; installing in a terminal
without one signs in), renewed before it expires and after hepm refuses one (concurrent
refusals renew once). hepm binds an MCP session to the token that opened it, so under a renewed
token of the same sign-in the server first reopens the session with the harness's own
`initialize`; a stream of the old session is not resumed, and once the session holds a
resource subscription (or one is in flight, or one comes in while it reopens) it is not
reopened: the request gets an error, the server stops, and the harness starts it again and
subscribes anew. After a
new `hep login` (perhaps to another workspace) the server answers the next request with an
error and stops, and the harness starts it again under the new sign-in. A product the
sign-in does not grant is answered with that message and `hep login`. In key mode it is
hepm's own `hep-v1-` key, stored as `hepm-<env>` (the Gateway's is `gateway-<env>`):
`hep install hepm --auth key` asks for it (make one at https://app.mcp.qa.hep.dev on QA) or
reads it with `--key-stdin`. The credential stays in that process's memory and is never in a
configuration file, an argument or its log, which names only methods and HTTP statuses. Files
are backed up and restored as for the
Gateway; the Gateway's and hepm's values share Codex's `config.toml` and each uninstall removes
only its own. hep writes Claude Code's `.claude.json` only while holding Claude Code's own lock
(`.claude.json.lock`, as Claude Code does, refreshed while hep holds it and checked again right
before the file is replaced), so neither overwrites the other's change; when Claude Code keeps
that lock for 10 s, or the lock changes under hep, hep gives up without writing. A lock nobody
has refreshed for 10 s is never broken: hep stops and asks you to quit Claude Code and remove the
empty `.claude.json.lock` directory.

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

### hepos Gateway (login mode, the default)

```sh
hep install gateway --env qa                       # pick harnesses
hep install gateway --env qa --harness omp,pi,opencode,codex,claude-code --yes
hep login --env qa                                 # hep's own sign-in (Claude Code, Codex < 0.166)
```

Each harness signs in to hepos itself; no key and no token is written to any configuration
file:

- omp and Pi get the hepos extension in `<agent dir>/extensions/hepos-gateway-<provider>/`
  (`index.ts`, `gateway.ts`, `profile.json`); sign in inside the harness with
  `/login hep-qa`. OpenCode gets the plugin in
  `${OPENCODE_CONFIG_DIR:-~/.config/opencode}/plugins/hepos-gateway-<provider>/`; sign in with
  `/connect`. The extensions report their sign-in (no tokens) to
  `~/.config/hep/gateway/sessions/<harness>-<env>-<hash of the extension dir>.json`, which `hep status`
  shows as "last reported by the extension".
- Codex 0.166 and later sign in natively (`gateway_oauth`, client `hepg-codex`, browser sign-in
  on loopback port 43127). Codex 0.164–0.165 run `hep gateway token` (`auth.command`) on hep's
  sign-in. The install output names the variant. Both read the model list from
  `<gateway>/v1/codex/models` (`model_catalog_url`) and start on its first model; a
  `model_catalog_json` in `config.toml` or the profile would hide that catalog, so login mode
  refuses it. Without an OS credential store, `--allow-file-storage` also lets Codex 0.167 and
  later keep its sign-in in `$CODEX_HOME/secrets/gateway_oauth.json` (mode 0600); hep refuses
  Codex 0.166 there (upgrade it, or use `--auth key`).
- Claude Code gets the same settings as in key mode; its helper `hep gateway token` prints a
  short-lived access token from hep's sign-in, refreshed when 11 minutes or less remain (the
  10 minutes Claude Code and Codex keep it, plus one).

Installing Claude Code (or Codex before 0.166) without hep's sign-in runs `hep login` in a
terminal, and otherwise installs and says to run it (see [hep login](#hep-login)).
`hep uninstall gateway --logout` also signs hep out once no remaining install of any product
uses its sign-in; revokes Pi's hepos sign-in at the
issuer and removes it with `pi auth logout <provider>` (a revoke the issuer does not confirm
keeps Pi installed, to retry); removes every stored OpenCode account of the integration with
`opencode auth logout` while the plugin is still installed (those tokens stay valid at
hepaccount until they expire, or end them in the account console); and names what is left:
`/logout hep-qa` inside omp, and Codex's own store, which Codex has no command to clear.
Re-installing in the other `--auth` mode removes the first mode's values.

### hepos Gateway (key mode)

```sh
hep install gateway --env qa --auth key        # pick harnesses; prompts for the key without echo
hep install gateway --env qa --auth key --harness omp,claude-code,codex,pi --yes --key-stdin < key.txt
```

The key (`hep-v1-…`, from the console) goes into the credential store; each harness config
calls `hep gateway token` by hep's absolute path (symlinks resolved), so no harness file holds
it. That hep must be one no other user can replace: `hep install gateway` refuses (exit 6) a
`go run` build, one under `TMPDIR` (default `/tmp`), or one where the file or any directory
above it is writable by others or owned by someone other than you or root. Where one is
group-writable instead (Homebrew's `/usr/local/bin` on Intel macOS), it installs and warns,
naming the path and the group. Install hep in a directory only you can write, such as
`~/.local/bin`. After moving or upgrading hep (a Homebrew upgrade moves its Cellar path),
re-run `hep install gateway` so the configs name the new path.
OpenCode cannot run a helper, so installing it, or changing the key while it is installed,
needs `--opencode-key-file` (a mode-0600 key file; `hep status` reports when it is out
of date). Existing files are backed up before the first change into
`~/.config/hep/gateway/backups` (mode 0700, never next to the file), `--dry-run` prints a
redacted diff, and `hep uninstall gateway` restores them byte for byte (a backup it could not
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
`hep install gateway` after the workspace's models change. Minimum versions: omp 19,
Claude Code 2.1.257, Codex 0.164, OpenCode 2.1, Pi 1.5.2.

### Harness extensions

For omp, Pi and OpenCode, hep also ships its own sign-in modules (`harness/`, compiled into the
binary so each hep installs exactly the version released with it): an omp extension, a Pi
extension and an OpenCode plugin. Each signs in to the hepos account issuer with the device
grant (the person approves a code in the browser), lets the harness store and refresh the
rotating tokens, and lists the person's gateway models from `/v1/models?view=harness`
(reducing a plain listing the way hep does). `hep install gateway --auth login` will install them
once [#11](https://github.com/hepdevorg/hep-cli/issues/11) (PR #29) lands; until then this is
the layout it follows: a directory holding `index.ts` (the harness entry), `gateway.ts` (shared)
and the `profile.json` hep writes:

| Harness | Directory | Sign in |
|---|---|---|
| omp | `<agent dir>/extensions/hepos-gateway-<provider>/` (`~/.omp/agent` by default) | `/login <provider>` or `omp login <provider>` |
| Pi | `<agent dir>/extensions/hepos-gateway-<provider>/` (`~/.pi/agent` by default) | `/login <provider>` (Pi 1.5.2's `pi auth login` does not load extensions) |
| OpenCode | `${OPENCODE_CONFIG_DIR:-${XDG_CONFIG_HOME:-~/.config}/opencode}/plugins/hepos-gateway-<provider>/` | `opencode auth login <provider>` or `/connect` |

They have no runtime dependencies and contact only the issuer and the gateway named in
`profile.json` (https, or http on a loopback host): the issuer's endpoints must be on its
origin, redirects are refused, every request is bounded, and no token reaches an error, a log
or the status file (`profile.json`'s `status_file`, mode 0600, read by `hep status`).
None of the three harnesses gives an extension a logout hook. In omp and Pi, logging out deletes
the stored tokens without revoking them. The OpenCode plugin revokes a sign-in once it sees the
credential gone (two reads a second apart, its token stored nowhere else), so only while
OpenCode with the plugin is running. Any sign-in left over ends after 7 days idle, or now from
the account console, where each harness sign-in can be signed out.

## Development

Requirements: Go (see `go.mod`), Node 23.6 or later and npm (the harness extension checks).

```sh
make tools          # pinned golangci-lint v2.15.0 into .local/tools
make gate-fast      # fmt-check, lint, unit tests, ts-check, ts-test
make gate-release   # gate-fast, race, reproducible release check (the merge gate; RULES.md)
make build          # .local/hep
make ts-test        # harness extension tests on Node's built-in type stripping, against a fake issuer and gateway
make ts-check       # npm ci of the pinned harness packages into harness/node_modules, then tsc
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
