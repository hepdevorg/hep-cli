# Set up coding assistants

[Command reference](../commands.md)

## hep install

```sh
hep install --env qa                      # pick the products, then each product's harnesses
hep install gateway --env qa --harness omp,claude-code --yes   # one product, its own flags
hep status --env qa
```

`hep install` takes the products' shared flags (`--env`, `--harness`, `--omp-profile`, `--auth`,
`--yes`, `--dry-run`, `--force`, `--key-stdin`, and the Gateway's
`--scope`, `--make-default`, `--opencode-key-file`) and runs each picked product's installer in
turn; a product whose changes you decline is skipped and the others go on. With `--json`, name one
product. In key mode (`--auth key`) each product keeps its own copy of a scoped workspace key
(`hep_…`, each with only that product's grants); `--key-stdin` reads one key per
line from a pipe (never a terminal: there, leave it out and paste each key at the no-echo
prompt), one for each picked product in picker order except the Registry (without a terminal
`hep install` skips it; use `hep install registry --agent ...`), all read and checked before any product runs.

The pickers (products, harnesses, omp profiles, Registry entries, Brain scopes) take keys:
↑/↓ or `j`/`k` move, space or a row's number (in a list of up to 9) toggles it, `a` ticks every row (or unticks them
all), Enter confirms, `q` or Esc cancels and Ctrl+C interrupts the whole command (exit 130). The row
under the cursor shows its note, such as how to sign in. Yes/no questions ("Write these changes?")
answer to `y` or `n`, or ←/→ then Enter; Enter alone answers no. With stderr redirected or
`TERM=dumb`, a picker lists numbered rows instead and reads the numbers to toggle as a line, and a
yes/no question reads `y` from a line (`[y/N]`).

Where you choose one row, as for the Brain project, ↑/↓ or a row's number (in a list of up to 9) chooses it and Enter
confirms; the numbered list takes one number.

In a terminal (without `--yes` or `--dry-run`), once the products are installed, `hep install`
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
`hep brain init` and `hep brain sync` run. `hep install gateway` asks the same once Claude Code is
set up. Without a terminal it asks nothing. Pass `--no-brain` to leave the question out once.

## hep doctor

```sh
hep doctor --harness omp --env qa --omp-profile work
hep doctor --harness pi --env prod --json
hep doctor --harness claude-code --env prod --probe
```

Run this in a terminal even when the harness cannot start. Choose one of `omp`, `pi`,
`claude-code`, `codex`, `opencode`, `copilot`, `cursor`, `kiro`, `antigravity`, `hermes` or
`openclaw`. For omp, omit `--omp-profile`
to use the [active profile](#omp-profiles), or name one (including `default`, not `all`).
Kiro and Antigravity need no Gateway or Registry installer, and Cursor CLI no Gateway one. Doctor checks the installed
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
  default without turning off its web search (re-run `hep install gateway --harness codex`), and
  `unknown` `model_not_checked` when Codex starts on a `model` from `config.toml`; `hep status`
  compares it with the workspace hep is signed in to.
- `brain.access` (Claude Code) says whether your user settings let it call Brain's
  read tools, and run `hep brain recall`, without asking: `ok` `preapproved`; `skipped` `approval_required`, when
  [`hep install brain`](#brain-reads-without-asking) would; `skipped`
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
hep install --env qa --harness claude-code                               # gateway, Registry, plugin, Brain prompt
hep install gateway --env qa --harness claude-code --yes
hep install gateway --env qa --harness claude-code --models-only         # refresh the models only
hep status --env qa --json
```

`hep install gateway --harness claude-code` writes the Gateway settings
([login mode](gateway.md#hepos-gateway-login-mode-the-default), [key mode](gateway.md#hepos-gateway-key-mode)), and in user
settings (`~/.claude/settings.json`, or `$CLAUDE_CONFIG_DIR/settings.json`) also:

| Setting | Value |
|---|---|
| `env.ANTHROPIC_DEFAULT_OPUS_MODEL`, `…_SONNET_MODEL`, `…_HAIKU_MODEL` | The newest gateway model of each Claude family in your workspace's `GET /v1/models` (of one release, the one served over Anthropic Messages, then the shortest ID), so Claude Code's built-in Opus, Sonnet and Haiku rows, and the background tasks that run on Haiku, run through the Gateway. A family the workspace lacks maps to the nearest one it has: Sonnet to the newest Opus, then Haiku; Haiku to the newest Sonnet, then Opus; Opus to the newest Sonnet, then Haiku |
| `env.ANTHROPIC_DEFAULT_MODEL` | The newest Sonnet, else the model Sonnet maps to (the Gateway's model listing names no workspace default) |
| `modelPicker` | `replaceBuiltInOptions: false` (the built-in rows stay) and one row `{model, label, description}` for every other workspace model, Claude or not; a Claude model listed under another ID than Anthropic's (`anthropic/claude-sonnet-4.6`) gets `behavesAs` with Anthropic's (`claude-sonnet-4-6`). The mapped models get no row of their own |
| `env.CLAUDE_CODE_MAX_CONTEXT_TOKENS` | The smallest context window among the workspace's non-Claude models, for which Claude Code otherwise assumes 1M tokens or another default. See [Context window](#context-window) |
| `extraKnownMarketplaces.hepos` | `{"source": {"source": "github", "repo": "hepdevorg/hep-plugins"}, "autoUpdate": true}` |
| `enabledPlugins["hep@hepos"]` | `true` (`hep-qa@hepos` with `--env qa`) |

and the [direct-session settings](#direct-sessions) next to them (`hep-direct.settings.json`).
When the workspace has no Claude model, hep sets none of the four variables and says Claude Code's
built-in rows won't work until a Claude model is enabled; `hep status --json` then lists no
`mapped_models`.

hep never writes `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC`, which turns the plugin's
auto-update off. Claude Code installs a plugin only from a marketplace it has added (declaring
one in settings is not enough), and adding one rewrites its settings entry without `autoUpdate`.
So the first time, after you confirm, hep runs `claude plugin marketplace add
hepdevorg/hep-plugins` and `claude plugin install hep@hepos --scope user` (`hep-qa@hepos` for
QA), then plans and writes its own settings on top (refusing, exit 4, when the file changed
while you confirmed). A failure is reported with the commands to run later; without `claude` on
`PATH` hep only declares the marketplace and enables the plugin, and you may need
`/plugin marketplace add hepdevorg/hep-plugins` in Claude Code. The plugin was in
`hepdevorg/hep-plugin` before, from where Claude Code can no longer update it. When Claude Code
still has the marketplace from there, hep moves it and updates the installed hepos plugins; their
data and sign-ins stay. It takes the marketplace's entry out of the settings, runs `claude plugin
marketplace add hepdevorg/hep-plugins` and `claude plugin update` for each, and writes the entry
again. When that fails, the settings go back to what they were, the plugin keeps working in the
version it has, and the next `hep install gateway --harness claude-code` tries again. An uninstall
restores your own entry with the new repository in it. The plugin brings hepos MCP
Gateway as a remote server that Claude Code signs in to itself (`/mcp`), so `hep install hepm`
no longer adds hepm to Claude Code, and `hep install gateway --harness claude-code` removes the
`hepm` server an earlier hep added there. Every value is in hep's manifest: a re-install
changes only what differs (and runs no `claude` command, except to move the marketplace), and
`hep uninstall gateway --harness claude-code` restores the settings and removes only what hep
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
so. `--models-only` rewrites only `modelPicker`, the four model variables and the context window from the current
listing, with the install's recorded `--auth` and `--scope` (a project install's own project,
wherever it runs): it prints one line (exit 0), leaves
everything else in the file alone even when you changed it, and changes nothing when the Gateway
does not answer within 3 seconds, or another hep command holds the sign-in or the install lock
that long (exit 0, one line on stderr). It exits 5 when the sign-in or key
is refused, 3 when the Gateway is not set up in Claude Code for that `--env`, 6 when it is set up
in another configuration than this environment selects (`CLAUDE_CONFIG_DIR` changed), and 4 when
you changed a model setting hep wrote (`--force` overwrites it). The hepos plugin's session hook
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
(`--models-only`) in that shell, outside Claude Code; hep then removes its own. The plugin's automatic
refresh runs inside Claude Code, where your export can't be told from the settings, so it keeps hep's
value. To be sure, set your value in the settings instead.

### Brain reads without asking

```sh
hep install brain --harness claude-code --env prod --dry-run   # show the rules
hep install brain --harness claude-code --env prod
hep uninstall brain --env prod
```

Claude Code asks before it calls a Brain tool, and `claude -p` refuses. `hep install brain` allows
the four that only read, and the command agents run when hepos MCP Gateway is not signed in, by
adding these rules to `permissions.allow` in your user settings (with `--env qa`, `hep-qa` instead of
`hep` in the tools and `--env qa` in the command):

- `mcp__plugin_hep_hepm__brain_recall`
- `mcp__plugin_hep_hepm__brain_search`
- `mcp__plugin_hep_hepm__brain_related`
- `mcp__plugin_hep_hepm__brain_get`
- `Bash(hep brain recall --env prod *)`

Every other tool and command still asks, including the ones that write to Brain. hep shows the rules and asks
first; without a terminal it needs `--yes`. **`hep install` never does this for you**, not even with
`--yes`.

A rule you already have stays yours, and uninstall leaves it. When a deny or ask rule of yours
covers one of them, hep adds none for it and names your rule. For the command, only a Bash rule that covers
every use of it counts. If you remove a rule hep added, the next
install exits 4; `--force` adds it back. If you replace hep's rules with your own, the next install forgets hep's. hep
keeps the rules in one Claude Code configuration: with another `CLAUDE_CONFIG_DIR` the install names
the file it removes them from. Other harnesses are refused (exit 6). `hep status` lists
the tools and the command (`brain` with `--json`: `file`, `installed`, `drift`, and `tools` with
`state` `allowed`, `asks`, `denied` or `not_set`, and `managed` for hep's own rules).

If you ran `hep install brain` with a hep that did not have the command rule yet, nothing changes until
you run it again. Until then Doctor says `approval_required`.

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
gateway --harness claude-code` writes it, `--models-only` keeps it, and `hep uninstall gateway
--harness claude-code` removes it. `hep claude --direct` brings it up to date first, recreating
it when it is gone (one line on stderr), and exits 4 without starting Claude Code when you
changed it (`hep install gateway --harness claude-code --force` restores it), and 3 when no
user-scope Gateway install manages those user settings (by path, or through a symlink to the
same directory). Without `--direct`, `hep claude` starts `claude` with exactly the arguments
given. Every argument after hep's own (`--direct`, then an optional `--`), `--help` included,
goes to Claude Code; `claude` not on `PATH` exits 3. hep's `--json` and `--qa` mean nothing to
a session and are refused (exit 2, the error as JSON with `--json`) whether they come before or
after `claude`; put `--` before them to hand them to Claude Code.

## GitHub Copilot CLI

```sh
hep install gateway --harness copilot                  # next to your own providers
hep install gateway --harness copilot --models-only    # refresh the models only
hep install registry --harness copilot                 # approved skills and agents
copilot --model hep-messages/claude-opus-5.5           # or pick one with /model
```

`hep install gateway --harness copilot` adds two providers and their models to Copilot CLI's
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
stop Copilot CLI from starting. `hep install gateway --harness copilot` moves the install there.

`hep install registry` puts agents in Copilot CLI's `agents` directory and skills in
`~/.agents/skills`, which it does not read while `COPILOT_HOME` is set: hep then refuses skills for
it. hepos MCP Gateway comes from the
[hepos plugin](https://github.com/hepdevorg/hep-plugins#github-copilot-cli), not `hep install hepm`.
hep needs Copilot CLI 1.0.129 or later.

## Cursor CLI

```sh
hep install registry --harness cursor                  # approved skills
```

Cursor CLI runs only its own models: it has no setting for another provider, so `hep install
gateway --harness cursor` is refused (exit 6). `hep install registry` puts skills in
`~/.agents/skills`, which it reads; it takes no Registry agents, because only Cursor's editor reads
user agents. hepos MCP Gateway comes from the
[hepos plugin](https://github.com/hepdevorg/hep-plugins#cursor-cli). hep looks for the
`cursor-agent` command.

## Hermes Agent and OpenClaw

```sh
hep install registry --harness hermes                  # approved skills
hep install registry --harness openclaw
```

Skills go into the harness's own directory as real copies, never links: `skills` under
`$HERMES_HOME` (default `~/.hermes`), and `~/.openclaw/skills` (`~/.clawdbot` or `~/.moltbot` while
only that one exists). **Every surface of that Hermes profile
or OpenClaw installation can load them, chat channels included.** They take no Registry agents.

To install into another Hermes profile, run the install with `HERMES_HOME` set to the profile's
directory (`~/.hermes/profiles/<name>`). hep records each directory's copy apart, so a skill can be in
several profiles. An install changes only the directory its environment selects, and names a copy it
leaves at an earlier commit elsewhere; `hep uninstall registry` removes every copy still where hep
placed it, whatever `HERMES_HOME` is then. After `hermes profile rename`, set `HERMES_HOME` to the
renamed profile's directory first.

hep refuses (exit 6), and says what to change, where the harness would not read the skills: when
`hermes profile use` saved another profile and `HERMES_HOME` does not name a profile's directory, and
while `OPENCLAW_STATE_DIR`, `OPENCLAW_CONFIG_PATH`, `OPENCLAW_HOME` or `OPENCLAW_PROFILE` moves
OpenClaw's.

The Gateway's models and hepos MCP Gateway come from the
[hepos plugin](https://github.com/hepdevorg/hep-plugins#hermes-agent) and the harness's own commands, not
`hep install gateway` or `hep install hepm`. For its Gateway sign-in the plugin runs `hep gateway token
--auth login`, once its owner opted in.

## omp profiles

```sh
hep install gateway --env qa --harness omp --omp-profile default --omp-profile work --yes
hep install hepm --env qa --harness omp --omp-profile all --yes
hep uninstall gateway --env qa --omp-profile work      # that profile alone; without it, every one
```

omp keeps each profile's configuration apart: the default profile in `~/.omp/agent` (or
`$PI_CODING_AGENT_DIR`), each named one in `~/.omp/profiles/<name>/agent` (`.omp` is
`$PI_CONFIG_DIR` when set), and `omp --profile <name>` (or `OMP_PROFILE`) runs one. hep installs
each product into each omp profile apart and records one install per profile
(`<product>/<env>/omp:<profile>` in its manifest; a manifest from an earlier hep, keyed without
the profile, is set aside), so `hep status` lists each profile and `hep uninstall` removes from
every profile unless `--omp-profile` names some. hep sees the default profile and every
`~/.omp/profiles/<name>/agent` whose name omp accepts; a profile `--omp-profile` names must be one
of them (run `omp --profile <name>` once to create it).

Which profiles an install goes into: `--omp-profile <name>` (repeatable; `default` is the default
profile) or `--omp-profile all`; else, with `--yes` or without a terminal, the profile omp runs
with (`OMP_PROFILE`, else `PI_PROFILE`, else the default); else, in a terminal, every profile
that already has the product (kept up to date) and those you tick in a list of the ones that do
not. A `PI_CODING_AGENT_DIR` that omp passed down from a named profile (with `PI_PROFILE`) is
that profile's, not the default one's. The Registry installs agents into each omp profile with one
`agnthub add … --harness omp --extra omp.profile=<name>` run per profile (agnthub binds one per
run) and removes them the same way. Profiles whose agent directories are one (a
`PI_CODING_AGENT_DIR` pointing into a named profile) are refused before anything is written. Pi has
no profiles (its configuration is one agent directory, `$PI_CODING_AGENT_DIR` or `~/.pi/agent`),
so it keeps one install; a `PI_CODING_AGENT_DIR` that an omp running a named profile passed down
is omp's, so Pi's files go to `~/.pi/agent`.

Registry **skills** are not kept apart. omp reads them from `~/.agents/skills`, whatever the profile,
and so do other harnesses. `hep install registry --harness omp --skill <name>` says so before it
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
(reducing a plain listing the way hep does). `hep install gateway --auth login` will install them
once [#11](https://github.com/hepdevorg/hep-cli/issues/11) (PR #29) lands; until then this is
the layout it follows: a directory holding `index.ts` (the harness entry), `gateway.ts` (shared)
and the `profile.json` hep writes:

| Harness | Directory | Sign in |
|---|---|---|
| omp | `<agent dir>/extensions/hepos-gateway-<provider>/` (`~/.omp/agent` by default) | `/login <provider>` or `omp login <provider>` |
| Pi | `<agent dir>/extensions/hepos-gateway-<provider>/` (`~/.pi/agent` by default) | `/login <provider>` (Pi 1.5.2's `pi auth login` does not load extensions) |
| OpenCode | `${OPENCODE_CONFIG_DIR:-${XDG_CONFIG_HOME:-~/.config}/opencode}/plugins/hepos-gateway-<provider>/` | `opencode auth login <provider>` or `/connect` |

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
