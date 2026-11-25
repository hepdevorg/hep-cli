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
| `hep install [product]` | Set up hepos products in your harnesses: without a product, pick them (in a terminal; `--yes` takes every one), then show what is installed. Products: `gateway` (omp, Claude Code, Codex, OpenCode and Pi; `--auth login\|key`, login by default), `hepm` |
| `hep status [--env]` | What hep installed, per product and harness: each harness's version, its sign-in or key, the Gateway's `/v1/models` check, and drift (`--json`: one document keyed by product) |
| `hep uninstall <product>` | Remove a product and restore what was there before (`hep uninstall gateway --logout` also signs out where possible; `hep uninstall hepm --logout` also deletes hepm's key) |
| `hep gateway login`, `hep gateway logout` | Sign hep in to hepos (device code) for Claude Code and Codex before 0.166; sign it out |
| `hep gateway token --harness <id> --auth login\|key` | Print an access token (login) or the key (key) for a harness's helper; the configuration names which (refuses a terminal) |
| `hep approvals capture --id ID --title … --summary … --rationale … --before URL --after URL [--covered DIR…] [--mockup-before DIR] [--mockup-after DIR] [--out DIR]` | Render the eight captures in your Chrome and write a local bundle for `propose`; prints the revision. Nothing is uploaded |
| `hep approvals propose [DIR] [--policy ID] [--blocks HEP-1,…] [--pr N]` | Upload a capture bundle's missing artifacts and submit it as a revision; prints `{proposal_id, revision, verdict, console_url}` |
| `hep approvals status ID [--revision R]` | A proposal, or one revision with its decisions, commit and covered paths |
| `hep approvals wait ID --revision R [--timeout 10m]` | Wait for a decision on one revision (exit 0, 7, 8 or 9) |
| `hep approvals check ID [--revision R]`, `hep approvals check --pr N [--repository …]` | Whether the current revision is approved for the local `HEAD` (exit 0, 7, 8, 9, or 3 with no linked proposal) |
| `hep approvals withdraw ID` | Withdraw a proposal |
| `hep mcp serve --server hepm` | The stdio MCP server harnesses start for hepos MCP Gateway; adds the stored key to each request |

Every command accepts `--json` for one machine-readable JSON document on stdout; help stays
text.

### hep install

```sh
hep install --env qa                      # pick the products, then each product's harnesses
hep install gateway --env qa --harness omp,claude-code --yes   # one product, its own flags
hep status --env qa
```

`hep install` takes the products' shared flags (`--env`, `--harness`, `--yes`, `--dry-run`,
`--force`, `--allow-file-storage`, `--key-stdin`, and the Gateway's `--auth`, `--scope`,
`--make-default`, `--opencode-key-file`) and runs each picked product's installer in turn; a
product whose changes you decline is skipped and the others go on. With `--json`, name one
product. Each product has its own key; `--key-stdin` reads one key per line from a pipe (never a
terminal: there, leave it out and paste each key at the no-echo prompt), one for each picked
product in picker order, all read and checked before any product runs.

### hepos MCP Gateway (hepm)

```sh
hep install hepm --env qa --harness omp,claude-code,codex,opencode --yes --key-stdin < key.txt
hep uninstall hepm --env qa            # keeps hepm's key
hep uninstall hepm --env qa --logout   # also deletes it (refused while another harness still has hepm)
```

hepm serves your workspace's third-party MCP servers as one MCP server
(`https://gw.mcp.qa.hep.dev/` on QA). `hep install hepm` adds it to each harness with an MCP client
as a stdio server named `hepm-qa` (`hepm` on prod) that runs `hep mcp serve --env qa --server
hepm` by hep's absolute path:

| Harness | Where |
|---|---|
| omp | `<agent dir>/mcp.json` `mcpServers.hepm-qa` (with `cwd` your home, so one process serves every project) |
| Claude Code | `~/.claude.json` (or `$CLAUDE_CONFIG_DIR/.claude.json`) `mcpServers.hepm-qa`, the user scope |
| Codex | `$CODEX_HOME/config.toml` `[mcp_servers.hepm-qa]` |
| OpenCode | `opencode.json` `mcp.hepm-qa` (`"type": "local"`) |
| Pi (1.5.2 and later) | `<agent dir>/mcp.json` (`~/.pi/agent`, or `$PI_CODING_AGENT_DIR`) `mcpServers.hepm-qa`, as `pi mcp add` writes it |

`hep mcp serve` bridges the harness's MCP messages (stdin and stdout) to
hepm's Streamable HTTP endpoint and adds hepm's `hep-v1-` key from the credential store. hepm
has its own key, stored as `hepm-<env>` (the Gateway's is `gateway-<env>`): `hep install hepm`
asks for it (make one at https://app.mcp.qa.hep.dev on QA) or reads it with `--key-stdin`. The
key stays in that process's memory and is never in a configuration file, an argument or its
log, which names only methods and HTTP statuses. Files are backed up and restored as for the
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
| 8 | `rejected` | Changes requested, superseded, withdrawn or evidence invalidated; change and ask again |
| 9 | `stale_capture` | An approval covers content your `HEAD` no longer has; capture and propose again |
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
hep gateway login --env qa                         # hep's own sign-in (Claude Code, Codex < 0.166)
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

Installing Claude Code (or Codex before 0.166) without hep's sign-in runs `hep gateway login` in
a terminal, and otherwise installs and says to run it. hep keeps its sign-in in the credential
store as `gateway-<env>-session` (refresh token, cached access token, who and which workspace).
`hep gateway logout` revokes it at the issuer and deletes it. `hep uninstall gateway --logout`
also signs hep out once no remaining install uses its sign-in; revokes Pi's hepos sign-in at the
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

### hepos Approvals

`hep approvals` submits visual changes to hepos Approvals and tells an agent whether the
approval still covers its code. It authenticates with `HEP_APPROVALS_API_KEY`, a `hep-v1-` key
of hepos Approvals (sent only as the `Authorization` header to the `--env` api, never printed;
redirects are refused). `hep login` follows in a later release; attestations and offline
`hep approvals verify` ([#7](https://github.com/hepdevorg/hep-cli/issues/7)) are not in this
build.

```sh
export HEP_APPROVALS_API_KEY=…   # from the Approvals console
hep approvals capture --id checkout-redesign --title "Checkout redesign" \
  --summary "Larger pay button" --rationale "People missed it" \
  --before http://127.0.0.1:4317/?story=checkout --after http://127.0.0.1:4318/?story=checkout \
  --covered web --out ./bundle
hep approvals propose ./bundle --pr 12 --blocks HEP-482
hep approvals wait checkout-redesign --revision <revision> --timeout 30m
hep approvals check --pr 12      # in the pull request's clone, at its head
```

`capture` renders before and after at desktop 1440×1000 and mobile 390×844, light and dark (the
page loads with `?theme=light|dark` and `prefers-color-scheme` set), in your installed Chrome or
Chromium: hep looks for `google-chrome`, `chromium` and the platform's usual paths, or runs
`HEP_CHROME`. It needs Chrome 132 or later and is tested with Chrome 153. Chrome runs headless
with its sandbox (hep refuses to capture as root), a fresh profile and only the environment it
needs to start (no `HEP_*` variable). As the review studio:

- pages load only `http`/`https` URLs of `127.0.0.1`, `localhost` or `[::1]`: every other
  request, in every frame, worker and popup, goes to hep's own proxy, which refuses it, and
  any such request during a page's load fails the capture; in the captured tab any other
  request or any redirect fails the capture; WebSockets, workers, service workers, WebRTC and
  `window.open` are off; `localhost` keeps its host for HTTP and TLS and is reached at
  `127.0.0.1`, for Chrome and for the build proof;
- a frame without an HTML document fails the capture;
- it emulates reduced motion, waits for no request for 500 ms, fonts, images and two animation
  frames, finishes finite animations and cancels infinite ones, hides the caret, settles
  200 ms, and refuses a page that navigated away from its URL before the screenshot.

Before and after rendering, each preview's server must answer `GET /api/build-proof` with
`{"commit": "<40 hex>"}` naming the repository's `HEAD` (hep's build-proof contract: the server
says it was built from this commit; hep cannot verify the claim); otherwise exit 6. The covered
paths (`--covered`: directories or files relative to the repository root; default `.`) must
have no modified, staged or untracked files, submodules included (exit 6), and the manifest
records `HEAD` and each path's git object. The gate compares covered paths by name, so name
each path of the repository's rule with `--covered` (the console shows the rule; the gate's
`required`): `.` does not stand for them, and a capture that misses one makes `check` and
`wait` exit 9. Reading the rule with a key would let hep default to it
([hepos-approvals#90](https://github.com/hepdevorg/hepos-approvals/issues/90)). A commit, an
edit under a covered path or a rebuilt preview during the capture refuses it (exit 4 or 6). The
workspace comes from the key (`GET /v1/workspace`); nothing is uploaded. The bundle goes to
`--out`, which must not exist, or `~/.cache/hep/approvals/<id>-<time>`; a refused capture
removes it. Mockups (`--mockup-before`, `--mockup-after`) are static directories with
`index.html` as their only HTML file, lowercase `html js mjs css woff2 png webp jpg svg json`
files at paths of letters, digits, `.`, `_` and `-`, within the api's size caps.

`propose` reads a capture bundle (`manifest.json` and `artifacts/sha256/<hex>`), checks every
artifact against its address, uploads the ones the api lacks and submits the revision.
`--policy` binds the manifest to a policy, which rewrites `manifest.json` (a new revision).

`check` and `wait` exit 0 only for an approved current revision with intact evidence whose
covered paths are unchanged at the local `HEAD`: each path's tree entry (mode and object) at
`HEAD` must be the one at the capture commit, and that one the tree the manifest recorded, as
Approvals' GitHub check binds an approval to content, and the capture must name every path the
repository's rule covers (the gate's `missing`). A changed or deleted covered path, a rule path
the capture misses, a revision that covers nothing, or a capture commit the clone does not hold
(fetch it) exits 9 (`stale_capture`) and names the paths. Exit 7 is still pending, 8 changes
requested, superseded, withdrawn or evidence lost. `check` and `wait` need a git work tree of
the revision's repository: its `origin`, or for `check --pr` the `--repository` given (a
fork's checkout); otherwise exit 6. These codes follow ADR 0001,
not the spec's 1/2/3 ([planning#138](https://github.com/hepdevorg/planning/issues/138)).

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
