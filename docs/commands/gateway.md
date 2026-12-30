# hepos Gateway

[Command reference](../commands.md)

## hepos Gateway (login mode, the default)

```sh
hep install --env qa                               # pick your tools
hep install --env qa --harness omp,pi,opencode,codex,claude-code
hep login --env qa                                 # hep's own sign-in (Claude Code, Copilot CLI, Codex < 0.166)
```

Each harness signs in to hepos itself; no key and no token is written to any configuration
file:

- omp and Pi get the hepos extension in `<agent dir>/extensions/hepos-gateway-<provider>/`
  (`index.ts`, `gateway.ts`, `profile.json`); sign in inside the harness with
  `/login hep-qa-infra`. OpenCode gets the plugin in
  `${OPENCODE_CONFIG_DIR:-~/.config/opencode}/plugins/hepos-gateway-<provider>/`; sign in with
  `/connect`. The extensions report their sign-in (no tokens) to
  `~/.config/hep/gateway/sessions/<harness>-<env>-<hash of the extension dir>.json`, which `hep status`
  shows as "last reported by the extension".
- Codex 0.166 and later sign in natively (`gateway_oauth`, client `hepg-codex`): Codex opens a
  browser tab when it starts (loopback port 43127). Over SSH or without a display, Codex 0.169 and
  later show a link and a code instead (`device_authorization_url`). Codex would not start there if
  the issuer refused that, so each install asks the issuer first and leaves the setting out when it
  does. Codex 0.164–0.165 run `hep gateway token` (`auth.command`) on hep's sign-in. The install
  output names the variant.
- Codex reads the model list from `<gateway>/v1/codex/models` (`model_catalog_url`) and starts on
  the first one, unless its configuration sets a `model`. Codex saves the last one you picked in
  `config.toml`, often one hepos does not have, and hep's profile inherits it. When the workspace hep
  is signed in to (`hep login`) does not list that model, the install sets the profile's `model` to
  the first one it lists; one you pick there with `/model` stays. hep never changes the `model` in
  `config.toml`. Codex picks its own workspace when it signs in, which hep cannot see, so the install
  and `hep status` name the model, where it is set and the workspace whose list hep compared it with.
  A `model_catalog_json` in `config.toml` or the profile would hide the list, so login mode refuses it.
- Each install asks hepos for that list and for the device sign-in at the same time, for at most 5
  seconds. Without an answer it goes on and leaves both settings as they are. It can take up to about
  20 seconds when hep must renew its own sign-in first: hep finishes that, since stopping halfway could
  sign you out.
- Codex can make hepos its default provider itself ("Use a custom provider or gateway" when it first
  starts), without `web_search = "disabled"`. hepos then refuses its requests on some models and plans.
  `hep status` and `hep doctor` report it, and `hep install --harness codex` adds the setting
  after asking. If hep's profile (`hep.config.toml`) is a link to `config.toml`, the install makes
  hepos the default for all of Codex, and says so. `hep uninstall` removes `model_provider`
  wherever it names hepos in `config.toml` or a `<name>.config.toml` profile, because Codex does not
  start with a provider it does not have; so does an install with another `CODEX_HOME`, in the one it leaves. Your own
  `web_search` comes back then. If you move Codex's default back to OpenAI yourself, web search stays
  off until the next `hep install --harness codex` or uninstall; `hep status` says so. With
  both QA and production installed, the setting belongs to the one that wrote it: after uninstalling
  that one, install the other again if `hep status` asks for it.
- Without an OS credential store, Codex 0.167 and later keep their sign-in in
  `$CODEX_HOME/secrets/gateway_oauth.json` (mode 0600), which the install that starts it says on stderr and `hep status` always; hep
  refuses Codex 0.166 there (upgrade it, or use `--auth key`).
- Claude Code and [Copilot CLI](setup.md#github-copilot-cli) get the same settings as in key mode; their
  helper `hep gateway token` prints a short-lived access token from hep's sign-in, refreshed when 11
  minutes or less remain (the 10 minutes Claude Code and Codex keep it, plus one).
- hepos models are not in [Grok Build](setup.md#grok-build) yet: it keeps its own, and hep hands it no credential.

Installing Claude Code or Copilot CLI (or Codex before 0.166) without hep's sign-in runs `hep login` in a
terminal, and otherwise installs and says to run it (see [hep login](account.md#hep-login)).
`hep uninstall --logout` also signs hep out once no remaining tool
uses its sign-in; revokes Pi's hepos sign-in at the
issuer and removes it with `pi auth logout <provider>` (a revoke the issuer does not confirm
keeps Pi installed, to retry); removes every stored OpenCode account of the integration with
`opencode auth logout` while the plugin is still installed (the plugin ends each sign-in at hepos
too, unless hepos cannot be reached then; end it in the account console if so); and names what is left:
a sign-in inside omp, with `omp auth-broker logout hep-qa-infra` (`omp --profile <name> auth-broker …` for a named
profile), which works after hep's extension is gone, as omp's own `/logout` does not; and one Codex may keep in
`$CODEX_HOME/secrets`, which Codex has no command to clear. Where hep cannot tell whether
there is a sign-in, as in omp when it has not run since the install, it says "may still be signed in".
Re-installing in the other `--auth` mode removes the first mode's values.

### Refresh the models

```sh
hep gateway refresh --harness claude-code --env qa
hep gateway refresh --harness copilot --env qa --json
```

Claude Code and Copilot CLI do not list the Gateway's models themselves, so hep writes them. `hep gateway refresh`
rewrites only those models from the current listing, with the install's own credential and scope. It takes at most 3
seconds and never installs anything. When the Gateway does not answer, it changes nothing and exits 0. It exits
3 when hepos is not set up in that tool, 4 when you changed a model hep wrote, 5 when the sign-in or key is refused, and
6 when the environment selects another configuration than the one set up. The hepos plugin runs it for you.

### Read stored requests

```sh
hep gateway requests --env qa                       # newest first, without their content
hep gateway requests --session SESSION_ID --json
hep gateway requests REQUEST_ID > request.json      # the body, ready to send again
```

A workspace can store its requests for 7 days (Settings, Stored requests). Its owners and admins read them here with
hep's sign-in, never with a key. A list has 20 requests, or as many as `--limit` says, from 1 to 100. When there are
more, it ends with a cursor: repeat the command with the same `--session` and `--cursor CURSOR`. A body can contain code and personal data, and hepos records who read it. `CHANGED`
is `yes` when a secret in it was masked or hepos had shortened the request; printing such a request warns on stderr.
Otherwise the body is the JSON that the client sent, without `harness_context`, though not its exact bytes.

## hepos Gateway (key mode)

```sh
hep install --env qa --auth key        # pick your tools; prompts for the key without echo
hep install --env qa --auth key --harness omp,claude-code,codex,pi --key-stdin < key.txt
```

The key (`hep_…`, a scoped workspace key from Accounts → Workspace → API keys with the
`gateway.read` grant, for the model listing, and `gateway.execute`, for inference) goes into the
credential store (a stored `hep-v1-` key is refused, never handed out: store a `hep_` key with
`--key-stdin`; a 403 `grant_required` names the grant the key lacks); each harness config
calls `hep gateway token` by hep's absolute path (symlinks resolved, except that a Homebrew
install is named by its link, such as `/opt/homebrew/bin/hep`), so no harness file holds
it. Claude Code's settings can be shared between computers, so its `apiKeyHelper` instead looks for hep in
Homebrew's locations on macOS and Linux, `/usr/local/bin` and `~/.local/bin`, and runs the first one
that you own in a directory that you own. hep writes that command only when it finds this very hep;
otherwise it names the path. That hep must be one no other user can replace: `hep install` refuses (exit 6) a
`go run` build, one under `TMPDIR` (default `/tmp`), or one where the file or any directory
above it is writable by others or owned by someone other than you or root. Where one is
group-writable instead (Homebrew's `/usr/local/bin` on Intel macOS), it installs and warns, unless
the group is your own and holds nobody else according to the local account files (usual on Linux),
naming the path and the group. Install hep in a directory only you can write, such as
`~/.local/bin`. After moving hep, re-run `hep install` so the configs name the new
path. A Homebrew upgrade needs no re-run, unless the configs still name a `Cellar` path: hep
v0.1.16 and earlier wrote those, and hep still does when Homebrew's link is missing or another
user could change it.
OpenCode cannot run a helper, so installing it, or changing the key while it is installed,
needs `--opencode-key-file` (a mode-0600 key file; `hep status` reports when it is out
of date). Existing files are backed up before the first change into
`~/.config/hep/gateway/backups` (mode 0700, never next to the file), `--dry-run` prints a
redacted diff, and `hep uninstall` restores them byte for byte (a backup it could not
restore exactly is kept and named). `--scope project` (Claude Code) writes only
`.claude/settings.local.json` in the project and refuses when it or `.claude` is a symlink, or
when hep's configuration directory (`XDG_CONFIG_HOME/hep`) resolves inside the project's Git
worktree. Then pick a gateway model: `hep-qa-infra/<model>` in omp, OpenCode and Pi, `/model` in
Claude Code (see [Claude Code](setup.md#claude-code)), and `codex --profile hep-qa-infra` in Codex
unless installed with `--make-default`. omp and Pi talk to Claude models over Anthropic
Messages (`/v1/messages`: a model the gateway lists with an Anthropic endpoint, or, listed
without endpoint types, one by Anthropic or named `claude-*`) and to every other model over
Chat Completions. hep fixes each model's wire from the listing at install time (for omp,
`modelOverrides`, needed until the gateway lists endpoint types for slugs, hepg#333); re-run
`hep install` after the workspace's models change. Minimum versions: omp 19,
Claude Code 2.1.257, Codex 0.164, OpenCode 2.1, Pi 1.5.2.

### Prompt cache in omp and Pi

Claude keeps a conversation in its prompt cache for 5 minutes. After a longer pause all of it is written again, at the
highest input price. So in omp and Pi, hep's extension asks for **one hour from the first request after a pause** of
more than 6 minutes, and for the rest of that session, also when you resume it later. A session without pauses
stays at 5 minutes, because an hour costs more to write.

- It applies to Claude models that only Anthropic itself serves, whoever pays. A model that OpenRouter, Vercel or a
  custom provider serves, or may serve under the same name, stays at 5 minutes. To be sure of Anthropic, choose
  Anthropic Coding or a model whose ID starts with `anthropic/`, when your workspace offers them.
- An omp agent with less than 100,000 tokens of context stays at 5 minutes.
- **Your own setting always wins**: `providers.cacheRetention` and `task.agentCacheRetentionOverrides` in omp,
  `PI_CACHE_RETENTION` in both. `short` keeps 5 minutes; `long` asks for an hour from the start.
- For Claude Code see [One-hour cache](setup.md#one-hour-cache).

### Which conversation a request belongs to

omp, Pi, Claude Code, Codex and OpenCode send their own session ID with each request to hepos. hepos keeps it with the
request's record, and a Virtual Model uses it to stay on one model for a conversation. In Pi, hep's extension adds it
as `X-Session-ID`, only for hepos.

### Virtual Models in omp

omp knows from a model's name what the model refuses. Claude Opus 5.6, for example, takes no `temperature` and no
forced tool. A Virtual Model such as Anthropic Coding hides that name, so hep's extension reads from hepos which models
may serve it, and applies omp's own rule for each of them. omp then sends only what all of them accept. For a forced
tool, that means the model is offered the tool and chooses itself, as when you pick Claude Opus 5.6 directly.

### What omp tells hepos about its agents and conversations

Some models can choose a model for each agent, such as Anthropic Coding, or for each conversation too, such as OpenAI
Coding. For those, and only when hepos asks for it, omp says in each request what the request serves, in the field
`harness_context`. hepos removes the field before the request goes to the provider. It grants nothing.

| In `harness_context` | Value |
| --- | --- |
| `request_class` | `main` for your conversation, `subagent` for an agent |
| `session_id` | your conversation, in its agents' requests too |
| `agent_id` | the agent, the same for its whole life |
| `agent_type` | `task`, `reviewer` or `security-reviewer`; `custom` for any other, `scout` too |
| `agent_start` | `true` until the agent, or your conversation, has its first answer |

The IDs are omp's own session IDs. Names you or a model gave an agent are never sent. Other requests have no such field:
titles, summaries, advisors, and agents in a session without a file (`--no-session`). hepos serves them with the model's
General kind of work. If OpenAI Coding chose a stronger model for your conversation, its summary still comes from the
General model, which reads the whole conversation at full price once.

**Your agents follow the default model, not always the one you chose for a session.** After `/model` for one session, the
bundled `scout` and `reviewer` still use the default model. To move all bundled agents, set the model as `default` in
`/model`'s Roles view, or in `config.yml`:

```yaml
modelRoles:
  default: hep-qa/hep/virtual/anthropic-coding # your provider's name, then the model
```

An agent file with its own `model:` keeps that model. `task.agentModelOverrides` changes it without editing the file.

## Provider credentials (BYOK)

After `hep login`, check your personal connections with `hep byok`, or name one
provider with `hep byok openrouter`. Use `--workspace` to show shared connections
instead. This reports connection metadata, never a provider credential.

```sh
hep byok openrouter connect                 # your own OpenRouter account
hep byok huggingface connect --workspace   # shared billing; owner or admin
hep byok claude set-api-key --workspace     # Anthropic API key; hidden prompt
hep byok vercel set-api-key --workspace --key-stdin < "$HOME/.config/vercel-api-key"
```

Browser sign-in requires a browser on the same machine as `hep`. The browser
returns automatically; there's no address or code to paste. OpenRouter and
Hugging Face use browser sign-in rather than pasted keys. Other sign-in methods
depend on what Gateway allows for your workspace. `claude` is an alias for
`anthropic`.

Gateway owns provider credentials. `set-api-key` never takes a key as an
argument or writes it to a local configuration. Built-in pasted keys belong
to the workspace and require `--workspace`, owner or admin access, and a
fresh sign-in. To replace a key, get its ID with `hep byok PROVIDER` (add
`--workspace` for a shared key), then pass `--connection ID` to `set-api-key`
in the same scope. If hepos Gateway asks for a fresh sign-in, run `hep login --replace`
for the same environment and workspace, then rerun the command.

A workspace's custom provider may accept a personal key. Use its provider ID
with `set-api-key` and supply any required non-secret settings with
`--parameter NAME=VALUE`.

With `--json`, personal connections also show Gateway's `run_grant_eligible`,
`ineligible_reason` and `output_limit_enforced`, as Gateway sent them: whether
a [run on your own connection](brain.md#runs-on-your-own-connection) can use the
connection, why not, and whether the provider receives each call's output limit.

For a new OpenAI workspace connection,
`hep byok openai set-api-key --workspace --organization ORG_ID --project PROJECT_ID` also records the
OpenAI organization and project (either flag alone works). `--organization` and `--project` do not
apply to personal keys or to a key replaced with `--connection`.

`--name NAME` names a new `--workspace` connection made by `connect` or `set-api-key`; the default
is the provider ID. It is refused for personal connections and with `--connection`.
