# Set up coding assistants

[Command reference](../commands.md)

## hep install

```sh
hep install                               # pick your tools; everything else is set up for you
hep install --harness omp,claude-code     # only these
hep install --yes                         # every tool you did not leave out, without questions
hep install --dry-run --yes               # show the changes and commands, change nothing
```

`hep install` gives each of your coding tools everything it can take from hepos:

1. **Models** of your workspace, through [hepos Gateway](gateway.md): omp, Claude Code, Codex, OpenCode,
   Pi and GitHub Copilot CLI. Grok Build, Antigravity and Kiro keep their own models; hepos models are
   [not in Grok Build yet](#grok-build).
2. **The hepos plugin**, installed with the tool's own commands from
   [hepdevorg/hep-plugins](https://github.com/hepdevorg/hep-plugins). It brings hepos MCP Gateway
   (hepm), which the tool signs in to itself, and hepos's own skills.

Cursor CLI, Hermes Agent and OpenClaw [install the plugin themselves](https://github.com/hepdevorg/hep-plugins#install);
`--harness` with one of them exits 6. Skills and agents your workspace approved are installed by
name: see [hepos Registry](registry.md).

In a terminal it lists the tools it finds, a row per [omp profile](#omp-profiles), with what a run would do:

| | Row | Meaning |
|---|---|---|
| `+` | new | Neither hep's models nor the plugin are there |
| `↑` | update | A run would change something |
| `✓` | up to date | hep would write the same models, and the plugin is there in its newest release |

A tool whose hep settings you changed says "changed by you" and starts unticked. hep leaves it alone (exit 4,
naming what you changed) unless you pass `--force`, which overwrites your changes. **A tool you untick stays out of later
runs**, for that environment, until you tick it or name it with `--harness`; unticking never uninstalls. `--yes`
without `--harness` skips those tools and names them.

One question follows. After a yes hep signs in if a tool needs [its sign-in](account.md#hep-login), then
sets up one tool after another. A tool that fails does not stop the others: hep names what failed and the command to
run, and exits with the first failure's code. The last lines say what is left, such as `/login` inside Pi and omp or
`/connect` in OpenCode.

**A plugin older than its newest release is an update**: hep runs the tool's own update command, then reads which version is
installed. One run ends at the newest release, also when a tool first installs from an older copy of the marketplace. When a
tool still has an older one, that tool fails, and the line names the command to run yourself. Your data and sign-ins stay.

hep looks the newest release up at every install, for [up to 3 seconds](conventions.md#update-check). When it can't, it
says so and goes by the newest one it knows of and the oldest one this hep works with. When the one this hep needs is not
published yet, it says that and sets up everything else.

hep never touches a plugin you installed from a fork or a local checkout, nor one you keep at a tag or a commit
(`@<tag>` in Pi and Grok Build, `#<tag>` in OpenCode, a marketplace added at one in Claude Code, Codex and Copilot CLI): it names the tag and goes on.
`--dry-run` names the commands:

| Tool | Update of `hep@hepos` (`hep-qa@hepos` on QA) |
|---|---|
| omp, in each profile | `omp plugin marketplace update hepos`, `omp plugin upgrade hep@hepos` |
| Claude Code | `claude plugin marketplace update hepos`, `claude plugin update hep@hepos` |
| Codex | `codex plugin marketplace upgrade hepos` (it updates both hepos plugins) |
| OpenCode | `opencode plugin update 'github:hepdevorg/hep-plugins#main::path:opencode/hep'` (it starts OpenCode's background service when that is not running) |
| Pi | `pi update git:github.com/hepdevorg/hep-plugins` |
| Copilot CLI | `copilot plugin update hep@hepos` |
| Grok Build | `grok plugin update hep` |
| Antigravity | `agy plugin install` with the plugin's address again |
| Kiro | `kiro-cli powers install` from a fresh clone |

Where the plugin is installed, hep also removes what an earlier hep put there and the plugin now brings: its own
`hepm` server ([hep mcp serve](mcp.md)) and hepos's own skills, by its records. A copy of such a skill hep
did not install stays, and hep names it. It also names a second hepm it did not add in the tool's own
configuration, and a plugin the tool loads from two places. Grok Build loads Claude Code's servers too, so hep looks
there as well.

Pi holds one hepos plugin, so installing QA's replaces prod's. hep says so; `--yes` leaves the plugin and sets up Pi's
models alone, unless `--harness pi` names it. Claude Code takes one environment at a time: while the other one is set
up there, `--yes` skips it and `--harness claude-code` exits 4, both with the commands to switch.

Without a terminal, name the tools with `--harness` or pass `--yes`. `hep install` and `hep uninstall` take no
other words: `hep install gateway` and the like exit 2 and change nothing.

`--json` prints one document: `env`, `provider`, `auth` (left out when the tools differ), `dry_run` and `harnesses`,
each with `id`, `name`, `profile` (omp), `auth`, `state` (`new`, `update` or `up_to_date`), `changed`, `files`, `kept` (backups), `sign_in`,
`sign_in_how`, `plugin` (`installed`, `changed`) and `error`. In a dry run `files` names every file hep would
create, change or remove. It never prompts or opens a browser. When a tool failed, the document is still on stdout, with
the error on stderr. A failure before anything was planned prints only the error.

These flags are left out of `--help`:

| Flag | Use |
|---|---|
| `--auth key` | Use a scoped workspace key instead of signing in ([key mode](gateway.md#hepos-gateway-key-mode)); `--key-stdin` reads it from a pipe (never a terminal: there, leave it out and paste the key at the no-echo prompt) |
| `--opencode-key-file` | In key mode, let OpenCode read the key from a private file |
| `--make-default` | Codex: make hepos the default provider; `=false` takes it back |
| `--scope project` | Claude Code: write this project's settings, without the plugin |
| `--force` | Overwrite what you changed in the tools of this run |
| `--no-plugin` | Only the models of the tools `--harness` names: no plugin, permissions or question about Brain |

A run keeps what each tool already has: the key, Codex's default provider, Claude Code's project. Only a flag changes
it, also back: `--auth login`, `--make-default=false`, `--scope user`. A new tool gets the defaults, so one run
can have tools that sign in and tools with a key. A tool whose key is no longer stored fails with the command that
stores a new one (`--key-stdin` alone replaces the key of the tools that use one), and the others go on.

The lists take keys: ↑/↓ or `j`/`k` move, space or a row's number (in a list of up to 9) ticks it, `a` ticks every
row (or unticks them all), Enter continues, `q` or Esc cancels and Ctrl+C interrupts the whole command (exit 130).
Yes/no questions answer to `y` or `n`, or ←/→ then Enter; Enter alone answers no. With stderr redirected or
`TERM=dumb`, a list has numbered rows instead and reads the numbers to toggle as a line, and a
yes/no question reads `y` from a line (`[y/N]`).

Where you choose one row, as for the Brain project, ↑/↓ or a row's number (in a list of up to 9) chooses it and Enter
confirms; the numbered list takes one number.

In a terminal (without `--yes` or `--dry-run`), once your tools are set up, `hep install`
also offers hepos Brain for the Git checkout you run it in when that has no `.brain.yaml`. In a
[public repository](brain.md#brain-instructions) it advises turning Brain off instead and, if you say yes,
[does it for you](brain.md#turn-brain-off). In any other it reads the
projects you can use for up to 5 seconds, and if it can't, says why and what to do; the install still succeeds. Then it asks
"Initialize hep brain in" the checkout (naming the workspace and the environment): "Yes", "Not now", or
"Never in this repository", which [turns Brain off](brain.md#turn-brain-off) there. After a yes it asks which
[Brain project](brain.md#brain-instructions) the repository is, then lists the scopes Brain resolves for that project
(company, division, team, project, person), all ticked. Of the ones you keep, the project and
`/company` go into the shared `.brain.yaml`; the others (division, team, person: they come from
your own sign-in) into the gitignored `.brain.local.yaml`. Then it runs what
`hep brain init` and `hep brain sync` run. Without a terminal it asks nothing. Pass `--no-brain` to leave the question out once.

## hep uninstall

```sh
hep uninstall                             # pick the tools
hep uninstall --harness pi
hep uninstall --yes --logout              # every tool, and sign out
hep uninstall --omp-profile work          # that omp profile alone
```

Takes everything hep added out of the tools you pick, and restores what was there before: your hepos models, the
plugin if hep installed it (one you installed yourself stays), an earlier `hepm` server, the
[Brain permissions](#brain-reads-without-asking) in Claude Code, and the skills and agents hep installed from
[hepos Registry](registry.md), also in Cursor CLI, Hermes Agent and OpenClaw. It asks once. Without a terminal, name
the tools with `--harness` or pass `--yes` for every one. `--dry-run` shows the changes and commands. Settings you
changed since stop it for that tool (exit 4); `--force` restores them anyway. `--json` prints the same document as
`hep install`, with `removed` for each tool; a tool that failed has `error` beside what did go, and the same command
tries the rest again. A plugin hep did not install stays, and hep says so, with the tool's
own command to remove it (`plugin.remove_with` in `--json`).

A stored workspace key stays, so that a later `hep install --auth key` needs none. When no tool uses it any more, hep says so
before it asks and at the end (`keys_kept` in `--json`), with the command that deletes it: `hep uninstall --logout`, or
`hep key remove gateway` (`registry` for the key you gave `hep skills`) while other tools keep hepos. Once no tool has hepos any
more, hep says in the same place that it stays signed in itself, and that `hep logout` ends that (`sign_in_kept`).

`--logout` also deletes the stored keys (refused while a tool that stays uses one), signs hep out once no remaining
tool uses its sign-in, and signs the tools out where they have a command for it
([details](gateway.md#hepos-gateway-login-mode-the-default)).

## hep doctor

```sh
hep doctor --harness omp --env qa --omp-profile work
hep doctor --harness pi --env prod --json
hep doctor --harness claude-code --env prod --probe
```

Run this in a terminal even when the harness cannot start. Choose one of `omp`, `pi`,
`claude-code`, `codex`, `opencode`, `copilot`, `grok`, `cursor`, `kiro`, `antigravity`, `hermes` or
`openclaw`. For omp, omit `--omp-profile`
to use the [active profile](#omp-profiles), or name one (including `default`, not `all`).
Kiro, Antigravity and Cursor CLI have no Gateway settings of hep's. Doctor checks the installed
environment, so unset service URL overrides first.

Hermes and OpenClaw use their own hepos plugins. Inspect the provider, selected model and
hepm server there, not in `hep install` receipts. A trusted local plugin can opt into using
`hep login` for Gateway via the credential helper with an explicit environment and matching
realm. The helper supplies a short-lived access token to the plugin, never hep's stored key.
A workspace switch affects new CLI-backed requests; reconnect before relying on the new scope.
Do not run the helper yourself or copy its output into a config file.

The default check is local. It reads hep's credentials and installation records, checks
managed settings for changes, and checks the current checkout's Brain configuration and
managed instructions block. A block on disk does not prove the instructions are current
or loaded. Use `hep brain sync --check` separately to compare with Brain.
It never prompts, opens a browser, starts a harness, changes settings, refreshes credentials
or sends a model turn. A configured provider need not be selected. Only the running harness
can confirm its selection, plugin loading and trust, hepm connection, permissions and tool
discovery, or which instructions actually loaded. `hepm.stdio` describes only a local server
installed by hep, not the plugin's independent HTTP connection. An empty Registry selection
is valid. A catalog listing does not verify inference.

`--probe` allows up to three seconds total for read-only Accounts and Gateway requests.
It uses only already cached, usable hep access tokens for the right audience, or the installed
Gateway key. Accounts confirms the CLI workspace and product availability. For a provider
using hep's login or key, Gateway confirms that credential's workspace and lists models.
Doctor never reads the harness's own OAuth credentials. For omp, Pi and OpenCode in login
mode, a saved extension report is historical, even if recent: inspect the running harness
to confirm the current connection. Native Codex login and hepm OAuth also belong to the
harness. An unavailable probe is not a reason to reset another connection. A service that does
not offer a check yet answers `unavailable` with `unsupported_by_service` and no action:
retrying cannot help until the service is updated.

`--json` writes one object with `schema_version: 1`, `environment`, `harness`, `profile`
(omp only), `observed_at` (UTC RFC 3339) and `checks`. Each check has `id`, `state`,
`reason`, `source`, and where available `age_seconds`, `action` (a suggested action ID,
never a command to execute), and `workspace_id`. States are `ok`, `failed`, `pending`,
`skipped`, `not_applicable`, `unknown`, `unavailable` and `stale`. The scope and observation
time apply to every check. Extension observations at least one hour old are `stale`;
newer observations are still not live. Do not treat a historical ID as authorization.

- `cli.session` reports a local credential, not service acceptance. `cli.workspace` and
  `gateway.workspace` with state `ok` carry authenticated workspace IDs. A local pick,
  a display name or an empty search never establishes identity.
- `gateway.comparison` compares only those two live IDs in this report. On
  `workspace_mismatch`, pause conflicting changes and review the Gateway credential
  or explicitly switch the CLI. `hep workspaces use` affects **all CLI terminals** for
  the environment. It does not switch independent grants. Check hepm separately in
  the running harness and recheck after any switch or reconnect.
- `gateway.selection` (Codex) is `failed` `default_without_settings` when Codex made hepos its
  default without turning off its web search (re-run `hep install --harness codex`), and
  `unknown` `model_not_checked` when Codex starts on a `model` from `config.toml`; `hep status`
  compares it with the workspace hep is signed in to.
- `registry.installs` also has `installed`: how many approved skills and agents hep installed there.
- `brain.access` (Claude Code) says whether your user settings let it call Brain's
  read tools, and run `hep brain recall`, without asking: `ok` `preapproved`; `skipped` `approval_required`, when
  [hep](#brain-reads-without-asking) could add them; `skipped`
  `restricted_by_rule`, when your own deny or ask rule covers one; or `failed`
  `configuration_changed`, when rules hep added are gone. Project and managed settings can still
  add rules. For other harnesses it is `not_applicable`.
- A report exits `0` even with failed checks; inspect each state. Invalid scope or flags
  exit `2`, a command failure exits `1`, and interruption exits `130`. If an older hep
  rejects `doctor`, use the harness's plugin manager and `hep status --env prod` (or `qa`)
  for installation details. Status can contact services; it is not an offline check or
  proof of a workspace match. If hep is missing, [install it](../install.md) first.

## Claude Code

```sh
hep install --env qa --harness claude-code
hep gateway refresh --env qa --harness claude-code         # refresh the models only
hep status --env qa --json
```

`hep install --harness claude-code` writes the Gateway settings
([login mode](gateway.md#hepos-gateway-login-mode-the-default), [key mode](gateway.md#hepos-gateway-key-mode)), and in user
settings (`~/.claude/settings.json`, or `$CLAUDE_CONFIG_DIR/settings.json`) also:

| Setting | Value |
|---|---|
| `env.ANTHROPIC_DEFAULT_OPUS_MODEL`, `…_SONNET_MODEL`, `…_HAIKU_MODEL` | The newest gateway model of each Claude family in your workspace's `GET /v1/models` (of one release, the one served over Anthropic Messages, then the shortest ID), so `opus`, `sonnet` and `haiku`, and the background tasks that run on Haiku, run through the Gateway. A family the workspace lacks maps to the nearest one it has: Sonnet to the newest Opus, then Haiku; Haiku to the newest Sonnet, then Opus; Opus to the newest Sonnet, then Haiku |
| `env.ANTHROPIC_DEFAULT_MODEL` | The newest Sonnet, else the model Sonnet maps to (the Gateway's model listing names no workspace default) |
| `modelPicker` | `replaceBuiltInOptions: true` and one row `{model, label, description}` for every workspace model, Claude or not, so `/model` shows each once. Claude Code's own rows would show a model again when two of them map to it, and offer Fable to a workspace without it; a Claude model listed under another ID than Anthropic's (`anthropic/claude-sonnet-4.6`) gets `behavesAs` with Anthropic's (`claude-sonnet-4-6`). |
| `env.CLAUDE_CODE_MAX_CONTEXT_TOKENS` | The smallest context window among the workspace's non-Claude models, for which Claude Code otherwise assumes 1M tokens or another default. See [Context window](#context-window) |
| `promptCacheTtl` | `1h`, only once you agree and only while your own Claude plan pays. See [One-hour cache](#one-hour-cache) |
| `extraKnownMarketplaces.hepos` | `{"source": {"source": "github", "repo": "hepdevorg/hep-plugins"}, "autoUpdate": true}` |
| `enabledPlugins["hep@hepos"]` | `true` (`hep-qa@hepos` with `--env qa`) |

and the [direct-session settings](#direct-sessions) next to them (`hep-direct.settings.json`).
When the workspace has no Claude model, hep sets none of the four variables and says that Claude
Code's `opus`, `sonnet` and `haiku` won't work until one is enabled; `hep status --json` then lists no
`mapped_models`.

hep never writes `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`, which turns the plugin's
auto-update off. Claude Code installs a plugin only from a marketplace it has added (declaring
one in settings is not enough), and adding one rewrites its settings entry without `autoUpdate`.
So the first time, after you confirm, hep runs `claude plugin marketplace add
hepdevorg/hep-plugins` and `claude plugin install hep@hepos --scope user` (`hep-qa@hepos` for
QA), then plans and writes its own settings on top (refusing, exit 4, when the file changed
while you confirmed). When a command fails, the models are still set up, and hep names the command to run
again (exit 1). The plugin was in
`hepdevorg/hep-plugin` before, from where Claude Code can no longer update it. When Claude Code
still has the marketplace from there, hep moves it and updates the installed hepos plugins; their
data and sign-ins stay. It takes the marketplace's entry out of the settings, runs `claude plugin
marketplace add hepdevorg/hep-plugins` and `claude plugin update` for each, and writes the entry
again. When that fails, the settings go back to what they were, the plugin keeps working in the
version it has, and the next `hep install --harness claude-code` tries again. An uninstall
restores your own entry with the new repository in it. A marketplace you added yourself from
`hepdevorg/hep-plugins` in another form (its URL, `#main`, `--sparse`) stays in that form. **A `hepos` marketplace of your own** (a fork, a local checkout,
or one added at a tag) stays: hep runs no `claude` command, writes neither of the two plugin settings, says so in one line, and
sets up the models. When the plugin is not there yet, that line has the command to add it. The plugin brings hepos MCP
Gateway as a remote server that Claude Code signs in to itself (`/mcp`). Every value is in hep's manifest: a re-install
changes only what differs (and runs no `claude` command, except to move the marketplace or update the plugin), and
`hep uninstall --harness claude-code` restores the settings and removes only what hep
added: hep records whether the marketplace (in `extraKnownMarketplaces` or
`plugins/known_marketplaces.json`) and the plugin (in `enabledPlugins` or
`plugins/installed_plugins.json`) were there before its first `claude` command. It runs
`claude plugin uninstall <plugin> --scope user` for a plugin it installed, and `claude plugin
marketplace remove hepos` for a marketplace it added while no other `*@hepos` plugin is installed
or enabled (removing a marketplace uninstalls its plugins); without `claude` on `PATH` it names
the `/plugin` commands. `--scope project` writes only the model
mappings and the context window (Claude Code reads `modelPicker` only from user settings) and registers no plugin. The
picker needs Claude Code 2.1.242 and `behavesAs` 2.1.257, the minimum hep supports.

In login mode the models come from the Gateway with hep's sign-in; without one (or when the
Gateway does not answer) the install leaves Claude Code's model settings as they were and says
so. `hep gateway refresh` rewrites only `modelPicker`, the four model variables, the context window and hep's
`promptCacheTtl` from the current listing, with the install's recorded `--auth` and `--scope` (a project install's own project,
wherever it runs): it prints one line (exit 0), leaves
everything else in the file alone even when you changed it, and changes nothing when the Gateway
does not answer within 3 seconds, or another hep command holds the sign-in or the install lock
that long (exit 0, one line on stderr). It exits 5 when the sign-in or key
is refused, 3 when the Gateway is not set up in Claude Code for that `--env`, 6 when it is set up
in another configuration than this environment selects (`CLAUDE_CONFIG_DIR` changed), and 4 when
you changed a model setting hep wrote (`hep install --harness claude-code --force` overwrites it). The hepos plugin's session hook
runs it at most every 6 hours.

`hep status --json` adds, to the `gateway.installs` entry with `"harness": "claude-code"`:
`scope`; `api_key_helper`, the executable `apiKeyHelper` runs now; `mapped_models`, one
`{alias, variable, model, served}` per mapped alias (`alias` is `opus`, `sonnet`, `haiku` or
`default`; `served` says whether the Gateway still lists the model and is absent when the listing
could not be read); and, for a user-scope install, `plugin`
(`{id, marketplace, registered, enabled}`). The environment is `gateway.env` and the
credential mode the entry's `auth`.

### Context window

Claude Code has one setting for the window of every model it does not recognise,
`CLAUDE_CODE_MAX_CONTEXT_TOKENS`. hep sets it to the smallest `context_length` the Gateway lists
for a non-Claude model, so **larger models compact at that size too**. The install names the model
and the size. Models without a listed size, or under 64,000 tokens, are left out: Claude Code has
little room to work in those, and a very small value would stop every other model.

Claude models keep their own windows. Two cases differ:

- With `DISABLE_COMPACT` on, Claude Code applies the setting to Claude models too. hep then leaves
  it out and says so. It looks in the environment and the settings it installs into, and for a
  project install also in your user settings and the project's shared ones.
- A Claude model newer than your Claude Code is one it does not recognise. Run `claude update`.

A value you put in the settings yourself stays, before or after the install, and even with `--force`.
Remove it to get hep's back at the next refresh.

Claude Code prefers its settings to your shell's environment. If you export the variable before the
install, hep writes none. **If you export it later, hep's value still wins** until you run the refresh
(`hep gateway refresh`) in that shell, outside Claude Code; hep then removes its own. The plugin's automatic
refresh runs inside Claude Code, where your export can't be told from the settings, so it keeps hep's
value. To be sure, set your value in the settings instead.

### One-hour cache

Claude keeps a conversation in a prompt cache, which is much cheaper to read than to write. Signed in to Claude directly,
Claude Code keeps it for an hour. Through a gateway it takes 5 minutes, and after a longer pause the whole
conversation is written again.

When every Claude model in the workspace, and every virtual model that can use one, is paid by **your own Claude
plan**, `hep install` in a terminal offers to
set `promptCacheTtl` to `1h`. Pauses then use less of your plan, and a session without any uses a little more. Sub-agents
stay at 5 minutes.

- **hep never turns it on by itself**: with `--yes`, `--json` or without a terminal it only says so.
- To turn it off, delete `promptCacheTtl`: hep sets it again only after another yes.
- When somebody else starts to pay, the next `hep gateway refresh` takes it out again.
- Your own `promptCacheTtl`, `CLAUDE_CODE_PROMPT_CACHE_TTL`, `ENABLE_PROMPT_CACHING_1H` or
  `FORCE_PROMPT_CACHING_5M` always stays, and hep then offers nothing. To decline for good, set
  `"promptCacheTtl": "5m"`.
- A project install (`--scope project`) does not set it.

### Brain reads without asking

Claude Code asks before it calls a Brain tool, and `claude -p` refuses. When you run `hep install` in a
terminal and answer yes, hep allows the four tools that only read, and the command agents run when hepos MCP Gateway
is not signed in, by adding these rules to `permissions.allow` in your user settings (with `--env qa`, `hep-qa`
instead of `hep` in the tools and `--env qa` in the command):

- `mcp__plugin_hep_hepm__brain_recall`
- `mcp__plugin_hep_hepm__brain_search`
- `mcp__plugin_hep_hepm__brain_related`
- `mcp__plugin_hep_hepm__brain_get`
- `Bash(hep brain recall --env prod *)`

Every other tool and command still asks, including the ones that write to Brain. The question names this before you
answer. **`hep install` never turns it on by itself**: with `--yes`, `--json` or without a terminal, hep leaves your
permissions as they are and says so. `hep uninstall` takes hep's rules out.

The hepos panel in Claude Code changes the rules alone, with `hep brain reads allow` and `hep brain reads ask`, after
you agreed there. After `ask`, `hep install` does not offer the rules again until `allow`.

A rule you already have stays yours, and uninstall leaves it. When a deny or ask rule of yours
covers one of them, hep adds none for it and names your rule. For the command, only a Bash rule that covers
every use of it counts. If you remove a rule hep added, `hep install` does not bring it back. hep
keeps the rules in one Claude Code configuration: with another `CLAUDE_CONFIG_DIR` it moves them. `hep status` lists
the tools and the command (`brain` with `--json`: `file`, `installed`, `drift`, and `tools` with
`state` `allowed`, `asks`, `denied` or `not_set`, and `managed` for hep's own rules).

What the command rule allows, checked with Claude Code 2.1.353:

- `hep brain recall --env prod` with any arguments, also piped into a command Claude Code already
  treats as read-only, such as `head`. `--env` must come first, and `hep` must be the command: a path
  such as `~/.local/bin/hep` still asks.
- The question can hold text from files Claude Code may already read. It goes to Brain, as with
  `brain_recall`.
- Anything joined to it (`;`, `&&`, `|`, a new line, `$(…)`) is checked on its own, and a variable
  such as `HEP_BRAIN_API_URL` set before it asks. Redirecting the answer to a file asks too, unless you let
  Claude Code edit files in the project without asking (`acceptEdits`).

### Direct sessions

```sh
claude                                  # on hepos Gateway, as installed
hep claude --direct                     # on your own claude.ai login and Anthropic's models
hep claude --direct -p "say hi" --model opus
hep claude -- --direct                  # `--` hands the rest to claude unread
```

A Claude Code session has one base URL and one credential, so a Gateway install cannot also
reach Anthropic directly. `hep claude --direct [args…]` starts `claude --settings <file>
args…`, where `<file>` is `hep-direct.settings.json` next to Claude Code's user settings
(`~/.claude/`, or `$CLAUDE_CONFIG_DIR`). Settings passed with `--settings` outrank the user
settings key by key, so the file overrides every Gateway value hep wrote:

| Setting | Value in a direct session |
|---|---|
| `apiKeyHelper` | `""`: no helper, so Claude Code uses your claude.ai login |
| `env.ANTHROPIC_BASE_URL` | `https://api.anthropic.com` |
| `env.CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY` | `"0"` |
| `env.ANTHROPIC_CUSTOM_HEADERS`, `env.CLAUDE_CODE_API_KEY_HELPER_TTL_MS`, `env.CLAUDE_CODE_MAX_CONTEXT_TOKENS`, `env.ANTHROPIC_DEFAULT_OPUS_MODEL`, `…_SONNET_MODEL`, `…_HAIKU_MODEL`, `env.ANTHROPIC_DEFAULT_MODEL` | `""` (unset): Opus, Sonnet, Haiku and the default are Anthropic's own |
| `modelPicker` | No extra rows; `/model` shows only Anthropic's built-in models |

The plugin and its skills (`enabledPlugins`) stay, so they and hepos MCP Gateway work in both
sessions. Claude Code 2.1.309 was checked to honour each override
([hepdevorg/planning#359](https://github.com/hepdevorg/planning/issues/359)).

The file belongs to the user-scope Gateway install of Claude Code, of any `--env`: `hep install
--harness claude-code` writes it, `hep gateway refresh` keeps it, and `hep uninstall
--harness claude-code` removes it. `hep claude --direct` brings it up to date first, recreating
it when it is gone (one line on stderr), and exits 4 without starting Claude Code when you
changed it (`hep install --harness claude-code --force` restores it), and 3 when no
user-scope Gateway install manages those user settings (by path, or through a symlink to the
same directory). Without `--direct`, `hep claude` starts `claude` with exactly the arguments
given. Every argument after hep's own (`--direct`, then an optional `--`), `--help` included,
goes to Claude Code; `claude` not on `PATH` exits 3. hep's `--json` and `--qa` mean nothing to
a session and are refused (exit 2, the error as JSON with `--json`) whether they come before or
after `claude`; put `--` before them to hand them to Claude Code.

## GitHub Copilot CLI

```sh
hep install --harness copilot                          # next to your own providers
hep gateway refresh --harness copilot                  # refresh the models only
copilot --model hep-messages/claude-opus-5.5           # or pick one with /model
```

`hep install --harness copilot` adds two providers and their models to Copilot CLI's
`providers.json` (`~/.copilot`, `$COPILOT_HOME`, or the file `$COPILOT_PROVIDERS_CONFIG` names):
`hep-messages` for the models that serve Anthropic Messages and `hep` for all others
(`hep-qa-infra-messages` and `hep-qa-infra` with `--env qa`). Your own providers and models stay as
they are, byte for byte; an entry of yours with one of those names is replaced and comes back on
uninstall. hep refuses (exit 6) a file whose `providers` or `models` is not an array or has comments
between its entries.

The file holds no credential: Copilot CLI runs `hep gateway token` before each request, for hep's
sign-in or, with `--auth key`, the stored key. A Gateway model needs no GitHub sign-in. In login mode
requests follow the workspace selected in hep; refresh the models after switching it.

`/model` lists hepos's models with "hepos Gateway" after their name. Copilot CLI reads the file only
when it starts. hep does not change the selected model: until you
choose one with `/model` (this session) or `/config model` (the default), Copilot CLI stays on its
own, **which can be a model GitHub hosts and bills**. It ignores the file while
`COPILOT_PROVIDER_BASE_URL` is set. Signed out, the install writes the providers without models and
prints the refresh to run after `hep login`. The hepos plugin refreshes the models at most every 6
hours, unless you changed them. When `COPILOT_HOME` or `COPILOT_PROVIDERS_CONFIG` selects another
file than the installed one, a refresh changes nothing and exits 6: models without their providers
stop Copilot CLI from starting. `hep install --harness copilot` moves the install there.

[hepos Registry](registry.md) puts agents in Copilot CLI's `agents` directory and skills in
`~/.agents/skills`, which it does not read while `COPILOT_HOME` is set: hep then refuses skills for
it. hep needs Copilot CLI 1.0.129 or later.

## Grok Build

```sh
hep install --harness grok
```

**hepos models are not in Grok Build yet.** `hep install` gives it the hepos plugin, which brings hepos's tools (hepm) and
skills. Grok keeps its own models and its own sign-in, and hep hands it no credential. `hep install`, `hep status` and
`hep doctor` say so too; it is no fault. Models that an earlier build of hep wrote into Grok's file go with the next
`hep install` or `hep uninstall` for that environment. If you changed one of them, all of them stay until you add `--force`,
and hep says so.

hep needs Grok Build 2.0.25 or later: `grok --version` starts with `2.`. The Grok CLI before that, and `cursor-agent`
when its version starts with a year, are other programs.

Grok writes `~/.grok/config.toml` (or `$GROK_HOME/config.toml`) anew when it installs a plugin, without your comments. hep
puts your text back, with what Grok added. `hep uninstall` also takes out the plugin's name, which Grok leaves under
`[plugins]`.

hep installs the plugin from the repository, not from a marketplace. **Never run `grok plugin marketplace remove hepos` if
you also use Claude Code:** Grok shares Claude Code's marketplaces, and the plugin then no longer loads in Claude Code.

[hepos Registry](registry.md) puts approved skills in `~/.agents/skills`, which Grok reads. It has no agents for Grok.

## Cursor CLI

Cursor CLI runs only its own models: it has no setting for another provider, and it installs the hepos plugin
itself, so `hep install --harness cursor` is refused (exit 6). [hepos Registry](registry.md) puts approved skills in
`~/.agents/skills`, which it reads; it takes no Registry agents, because only Cursor's editor reads
user agents. hepos MCP Gateway comes from the
[hepos plugin](https://github.com/hepdevorg/hep-plugins#cursor-cli). hep looks for the
`cursor-agent` command.

## Hermes Agent and OpenClaw

Approved skills from [hepos Registry](registry.md) go into Hermes's own directory as real copies, never links: `skills`
under `$HERMES_HOME` (default `~/.hermes`), unless its `config.yaml` lists `~/.agents/skills` in
`skills.external_dirs`. OpenClaw reads the shared `~/.agents/skills`. **Every surface of that Hermes profile or
OpenClaw installation can load them, chat channels included.** They take no Registry agents.

To install into another Hermes profile, run the install with `HERMES_HOME` set to the profile's
directory (`~/.hermes/profiles/<name>`). hep records each directory's copy apart, so a skill can be in
several profiles. An install changes only the directory its environment selects, and names a copy it
leaves at an earlier commit elsewhere; `hep uninstall` removes every copy still where hep
placed it, whatever `HERMES_HOME` is then. After `hermes profile rename`, set `HERMES_HOME` to the
renamed profile's directory first.

hep refuses (exit 6), and says what to change, where the harness would not read the skills: when
`hermes profile use` saved another profile and `HERMES_HOME` does not name a profile's directory, and
while `OPENCLAW_STATE_DIR`, `OPENCLAW_CONFIG_PATH`, `OPENCLAW_HOME` or `OPENCLAW_PROFILE` moves
OpenClaw's.

The Gateway's models and hepos MCP Gateway come from the
[hepos plugin](https://github.com/hepdevorg/hep-plugins#hermes-agent) and the harness's own commands; `hep install`
refuses them (exit 6). For its Gateway sign-in the plugin runs `hep gateway token
--auth login`, once its owner opted in.

## omp profiles

```sh
hep install --env qa --harness omp --omp-profile default --omp-profile work
hep install --env qa --harness omp --omp-profile all
hep uninstall --env qa --omp-profile work      # that profile alone; without it, every one
```

omp keeps each profile's configuration apart: the default profile in `~/.omp/agent` (or
`$PI_CODING_AGENT_DIR`), each named one in `~/.omp/profiles/<name>/agent` (`.omp` is
`$PI_CONFIG_DIR` when set), and `omp --profile <name>` (or `OMP_PROFILE`) runs one. hep installs
into each omp profile apart and records one install per profile
(`<product>/<env>/omp:<profile>` in its manifest; a manifest from an earlier hep, keyed without
the profile, is set aside), so `hep status` lists each profile and `hep uninstall` removes from
every profile unless `--omp-profile` names some. hep sees the default profile and every
`~/.omp/profiles/<name>/agent` whose name omp accepts; a profile `--omp-profile` names must be one
of them (run `omp --profile <name>` once to create it).

The list of `hep install` has a row per profile. While one has hepos, the others start unticked; while none has,
the profile omp runs with (`OMP_PROFILE`, else `PI_PROFILE`, else the default) is ticked alone. Without the list,
`--omp-profile <name>` (repeatable; `default` is the default profile) or `--omp-profile all` names them;
else hep takes every profile that has hepos, or the one omp runs with when none has.
A `PI_CODING_AGENT_DIR` that omp passed down from a named profile (with `PI_PROFILE`) is
that profile's, not the default one's. The Registry installs agents into each omp profile with one
`agnthub add … --harness omp --extra omp.profile=<name>` run per profile (agnthub binds one per
run) and removes them the same way. Profiles whose agent directories are one (a
`PI_CODING_AGENT_DIR` pointing into a named profile) are refused before anything is written. Pi has
no profiles (its configuration is one agent directory, `$PI_CODING_AGENT_DIR` or `~/.pi/agent`),
so it keeps one install; a `PI_CODING_AGENT_DIR` that an omp running a named profile passed down
is omp's, so Pi's files go to `~/.pi/agent`.

Registry **skills** are not kept apart. omp reads them from `~/.agents/skills`, whatever the profile,
and so do other harnesses. `hep skills add <name> --harness omp` says so before it
installs. hep records a receipt for each profile you pick, and removes the skill once no harness or
profile has one; until then `hep uninstall` says who still sees it. A profile with
`skills.enableAgentsUser` off does not read that directory.

## Harness extensions

For omp, Pi and OpenCode, hep also ships its own sign-in modules (`harness/`, compiled into the
binary so each hep installs exactly the version released with it): an omp extension, a Pi
extension and an OpenCode plugin. Each signs in to the hepos account issuer the way the
harness signs in to other providers: the harness opens the browser at the issuer, the person
signs in and approves, and the issuer redirects to a callback the extension serves on
`http://127.0.0.1:<port>/callback` (a port the system picks; authorization code with PKCE S256,
RFC 7636 and 8252), which shows a "signed in" page. The callback listens on 127.0.0.1 only,
answers only its own `Host`, takes exactly one callback carrying the sign-in's random `state`
and closes, and gives up after five minutes. Where no browser can reach that callback (over SSH:
`SSH_CONNECTION`, `SSH_CLIENT` or `SSH_TTY` set; on Linux without `DISPLAY`,
`WAYLAND_DISPLAY` or WSL; or with `HEPOS_GATEWAY_DEVICE_LOGIN=1`) it signs in with the device
grant instead (the person approves a code in any browser). Where the harness offers a paste field
(omp, Pi, OpenCode 2.3 and later), the extension also takes the address the browser landed on,
pasted, when the callback cannot be reached. Each lets the harness store
and refresh the rotating tokens, and lists the person's gateway models from `/v1/models?view=harness`
(reducing a plain listing the way hep does). `hep install` writes each as a directory holding `index.ts` (the harness entry), `gateway.ts` (shared)
and the `profile.json` hep writes:

| Harness | Directory | Sign in |
|---|---|---|
| omp | `<agent dir>/extensions/hepos-gateway-<provider>/` (`~/.omp/agent` by default) | `/login <provider>` or `omp login <provider>` |
| Pi | `<agent dir>/extensions/hepos-gateway-<provider>/` (`~/.pi/agent` by default) | `/login <provider>` (Pi 1.5.2's `pi auth login` does not load extensions) |
| OpenCode | `${OPENCODE_CONFIG_DIR:-${XDG_CONFIG_HOME:-~/.config}/opencode}/plugins/hepos-gateway-<provider>/` | `opencode auth login <provider>` or `/connect` |

omp 19.8 and later also shows the hepos anvil beside the provider in its model picker, for a sign-in and
for a key. hep puts the picture in `<agent dir>/provider-icons/` and names it in `models.yml`, under
`providerIcons.<provider>`. Choose another picture or none, in omp or in that file, and hep leaves
your choice alone. While hep cannot safely edit `models.yml`, or omp has yet to move your old `models.json` into it,
omp shows the provider's initials.

Each model comes with what the gateway lists for it; a fact it leaves out, or an impossible
number, keeps hep's default:

- **Images:** only when the gateway lists `image` for the model; otherwise text only.
- **Reasoning levels (omp):** exactly the listed ones, with no test requests to find them.
- **Output limit:** the listed one, at most 32,000 tokens (16,384 when none is listed). A
  request you cancel can be charged for its whole limit, so a higher one is your choice. Raise
  it for a model with:

  | Harness | File | Setting |
  |---|---|---|
  | omp | `<agent dir>/models.yml` | `providers.<provider>.modelOverrides.<model>.maxTokens` |
  | Pi | `<agent dir>/models.json` | `providers.<provider>.modelOverrides.<model>.maxTokens` |
  | OpenCode | `opencode.json` | `providers.<provider>.models.<model>.limit.output` |
- **Price:** what hepos credits charge; a request on your own connection or subscription may
  cost something else. Without one the model counts as free.

omp and Pi keep the list they last fetched. After an upgrade, or once that list is two hours old,
the next session fetches it again, renewing an expired sign-in if needed, before it sends the
first prompt to a hepos model. That prompt waits at most five seconds from the session's start;
with `omp --max-cost`, which needs the prices, until the gateway answers or times out. omp shows
"Updating hepos prices and limits…" meanwhile, and Esc or Ctrl+C cancels the prompt. Offline or
signed out, the kept list stays in use, and a fetch that failed is not repeated for five minutes
(except with `--max-cost`). OpenCode is [different](#opencode).

`omp --max-cost` stops a run from these prices, so treat it as approximate. It never stops a
model without a price (for a hepos model the session says so once, on stderr with `-p`) and does
not count what a cancelled request was charged.

The extensions have no runtime dependencies and contact only the issuer and the gateway named in
`profile.json` (https, or http on a loopback host): the issuer's endpoints must be on its
origin, redirects are refused, every request is bounded, and no token reaches an error, a log
or the status file (`profile.json`'s `status_file`, mode 0600, read by `hep status`).
omp and Pi give an extension no logout hook: logging out there deletes the stored tokens without
revoking them. Removing an account in OpenCode ends its sign-in at hepos. Any sign-in left over
ends after 7 days idle, or now from the account console, where each harness sign-in can be signed
out.

### OpenCode

- **Models stay hepos models.** The plugin keeps the last model list of each account and
  workspace in OpenCode's own storage (no tokens) and offers it as soon as OpenCode starts, then
  fetches the current one in the background. When the gateway is slow, down or refuses, a prompt
  to a hepos model fails with a hepos error instead of going to another provider's model.
  - After you sign in to another account or remove the active one, the models you had stay until
    the new account's list arrives; prompts already use the new account.
  - A chosen model that is no longer in the list stays chosen, marked "(unavailable)", and a prompt
    to it says so. `/models` no longer lists it.
  - On the first start after installing or upgrading hep there is no list yet: OpenCode waits for
    the gateway, at most five seconds, and then offers the hepos models your earlier sessions
    used, by their IDs. With no such session there are no hepos models until the gateway answers.
  - Removing your last hepos account, or the plugin, removes the models, and OpenCode then picks
    another provider's: check the model name under the prompt.
- **Accounts** are named `you@example.com, workspace …1a2b3c`: your email and the end of the
  workspace's ID (`hep workspaces list --json` shows the IDs). Accounts added before keep their
  name; rename or remove them in `/connect`.
- **A sign-in that has ended** says so in the prompt's error, and its account shows "Sign in
  required" in `/connect`, though sometimes only after you reopen OpenCode. Run `/connect`, choose
  hepos Gateway and sign in again, then remove the old account.
- **On another computer** (SSH, or a background service started on the desktop): open the link in
  any browser and paste the address it ends on, even if that page does not load. OpenCode before
  2.3 has no field for it; run `opencode auth login --standalone <provider>` in the SSH terminal
  instead, which shows a code.
- **Session titles** use the newest small model your workspace has, of those OpenCode looks for:
  GPT Luna, Gemini Flash-Lite, Gemini Flash or Claude Haiku, in that order. Otherwise they use the
  session's own model. Choose another with `agents.title.model` in `opencode.json`.
