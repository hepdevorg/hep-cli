# Sign-in and overview

[Command reference](../commands.md)

## hep login

```sh
hep login     # one production sign-in for every product
hep logout    # revoke it at the issuer and delete it
```

`hep` uses production unless you pass `--qa` or `--env qa`. A command that names two different
environments (`--env qa --env prod`, `--qa --env prod`) is refused (exit 2). Run `hep --qa login` once. If you are not
signed in, hep opens the approval page in your browser: confirm the code and choose an
initial workspace in hepos Accounts if you have one. hep also prints the address and code, for
a browser on another device. It opens the page for scripts and agents without a terminal too;
it opens nothing over SSH, on Linux without a graphical session (`DISPLAY` or
`WAYLAND_DISPLAY`), or with `--no-browser`.
Login then names that workspace and its ID (the ID alone when hepos Accounts cannot be read).
Use `--qa` on subsequent commands, in any terminal on the same OS account. Running login again
reuses your identity without prompting. `hep --qa logout` signs out all those terminals on QA.

One approval covers all current and future workspaces. The sign-in lasts up to 30 days, or
seven days idle, whichever comes first. You can sign in even before joining a workspace or
enabling a product. Older workspace-only credentials require one new approval; they are not
expanded automatically.

```sh
hep workspaces list
hep workspaces use "Design Team"
hep --qa workspaces list --json
```

Names match exactly, ignoring case. If several workspaces share a name, use the ID shown for
the one you want. Unknown or ambiguous names leave the selection unchanged. Switching affects
all terminals in that environment. It does not move scoped keys or harnesses with their own
sign-ins. Commands tied to the old selection may need to be
restarted; they never retry in your new workspace. If you lose membership, choose another
workspace explicitly. There is no automatic fallback.

- Each product gets a separate short-lived token. hepos Accounts checks current membership,
  role and product activation when issuing one. Login and offline status report the
  identity, not product permissions.
- A product denial does not sign you out. Check access with your workspace administrator,
  then retry. Only use `hep login --replace` (`hep --qa login --replace` on QA) to change
  accounts or satisfy a fresh sign-in requirement.
- Token refresh, workspace changes, login and logout share an exclusive lock for the OS account and
  environment, even when `HOME` or `XDG_CONFIG_HOME` differs. This keeps two commands from
  refreshing or replacing the same sign-in at once. If two terminals are waiting for
  approval, approve one code. The other terminal picks up the sign-in on its next poll.
- Replacing a sign-in revokes the previous one at the issuer. If the issuer does not confirm
  revocation, hep keeps that sign-in to retry on the next token refresh, login, or logout. Unlock
  the OS credential store before replacing a sign-in or a revocation list it may still hold.
- hep keeps the sign-in and its cached tokens in the OS credential store. If that store is not
  available, hep keeps them in private mode-0600 files in `~/.local/state/hep/session/credentials`
  (under the OS account's home, whatever `$HOME` or `$XDG_*` say), shared by every config
  directory, and says so on stderr. Once stored in files, that sign-in and its tokens stay
  there across refreshes, even in a terminal with a working keyring.
- **Upgrading QA to `qa.hep.dev`:** The old QA credentials are not reused, even with
  partial URL overrides. Revoke old QA sign-ins and unused keys in Accounts. Remove any
  temporary QA URL overrides you no longer need, run `hep --qa login` and store fresh QA
  keys if needed. Re-run `hep --qa install` with your usual options for each
  installed harness and restart it. The QA provider is now `hep-qa-infra`; sign in again
  in harnesses that manage their own credentials. Production is unchanged.
- **Upgrading from per-directory file storage:** Before switching versions, revoke sign-ins
  from any other previously used config directories in Accounts. `hep login` and `hep logout`
  retire older file-backed grants in the current config directory only; hep does not look in
  other directories. Until you run one of those commands here, ordinary commands refuse
  to switch to the shared sign-in. Old product-specific sign-ins are not used; run
  `hep login` for the environment and workspace you want.
- **Upgrading to account state under `~/.local/state/hep`:** hep no longer looks in
  `~/.hep-session` (no migration). Before upgrading, with the old version, run
  `hep logout --env <env>` for each environment, or revoke those sign-ins in Accounts; then
  remove `~/.hep-session`, upgrade, and run `hep login` again.
  Skipping the sign-out leaves old sign-ins behind: keyring entries keep their
  names, but the old markers, locks and file-backed sign-ins do not carry over, so with a
  locked keyring or no keyring an old sign-in stays at the issuer unrevoked.
- **A computer that an older hep joined to hepos Chat as a device:** That sign-in is separate, and hep
  no longer reads, renews or revokes it. The easier way is to run `hep chat --env ENV device disconnect` with
  the older hep, before you update. Afterwards, open **Profile and sign-in** in hepos Accounts, find the entry
  under **Harness sign-ins** that reads like "hepos | Chat Device" and choose **Sign out**. A sign-in that
  nothing uses also ends by itself after a while. Then delete what is left: `~/.local/state/hep/chat-device`,
  `~/.hep-chat-device`, `~/.local/state/hep/chat-feed` (`$XDG_STATE_HOME/hep/chat-feed` if you set that
  variable), and in the OS credential store the entries of the service `hep` whose names start with
  `session-chat-device-`.
- **If you set `HEP_CHAT_API_URL` or `HEP_CHAT_CONSOLE_URL` to an origin of your own:** hep no longer reads them,
  and it named the sign-in and keys it stored after them, so you sign in and store your keys again. Before you
  update, run `hep logout` and `hep key remove PRODUCT` with the variables still set; if you already updated,
  revoke that sign-in and those keys in Accounts.
- The hepos account API refuses these tokens: key mode (`--auth key`) still needs a scoped
  workspace key (`hep_…`, [accounts ADR 0015](https://github.com/hepdevorg/accounts/blob/main/docs/adr/0015-scoped-workspace-api-keys.md))
  made in Accounts → Workspace → API keys (https://app.accounts.qa.hep.dev on QA). Give each
  key only the grants its product needs; hep stores a copy per product. `hep-v1-` keys are
  retired: no product takes them, and hep refuses one before sending it.

`hep key store todo|approvals|publish|brain|hepm` reads a scoped workspace key at a no-echo prompt or from
piped stdin with `--key-stdin`. The key is used by that product's commands that accept a key,
unless their API key environment variable is set; `hepm` is for [`hep mcp serve --auth key`](mcp.md). `hep key remove` deletes only the local copy;
it also takes `gateway` and `registry`, the keys of `hep install --auth key` and `hep skills`, once no tool uses them.
To invalidate the key itself, revoke it in Accounts. Human login and logout do not change keys.

## hep key link

```sh
hep key link gateway.read gateway.execute
HEP_ACCOUNTS_API_KEY=… hep key link todo.read --json    # asked by an agent's own key
```

Prints a link that opens **Create API key** in hepos Accounts with these permissions already chosen,
for a person to check, change and create. hep never opens the link and never sees the key. The link
grants nothing by itself.

- Name each permission by its exact ID, such as `todo.read`, up to 64. Wildcards and preset names
  are not taken. If one ID does not exist or is not for keys, no link is made.
- The page shows who asked, as hepos Accounts verified it: the key in `HEP_ACCOUNTS_API_KEY`, or
  else your hep sign-in. Any workspace key made in Accounts works, whatever its permissions. Keys stored
  with `hep key store` are not used. The page does not say whether the request is a good idea.
- The link opens for 5 minutes, and only for members of the workspace. A page that is already
  open can still create the key later.
- The workspace is the key's own, or the selected one (`hep workspaces use`). `--workspace ID` only
  checks it: hep exits 10 when the credential is for another workspace.
- `--json` prints `env`, `auth` (`key` or `login`), `id`, `url` and `expires_at`.

| Exit | When |
|---|---|
| 2 | A permission is not an ID, does not exist or is not for keys |
| 3 | You are not a member of the selected workspace |
| 5 | You are not signed in, or Accounts refused the sign-in or key |
| 6 | Too many links were asked for (`retry_after_seconds`), the workspace is archived, or this Accounts does not make key links yet |
| 10 | The credential is for another workspace than `--workspace` names |

## hep projects

```sh
hep projects list
hep projects create --name "Console" --repo hepdevorg/console
hep projects update console --add-repo hepdevorg/console-docs
```

Lists, adds and changes the projects of the selected workspace (`hep workspaces use`), as hepos
Accounts keeps them for every product. It uses your hep sign-in. Members can list; owners and admins
can add and change. Merging and removing projects is done in the console.

- `update` names the project by its slug or an earlier one. `--name` and `--slug` rename it; the old
  slug keeps naming the project.
- `--repo` (repeatable) sets all repositories, the main one first. `--add-repo` and `--remove-repo`
  (repeatable) change single ones and keep the rest. Write `owner/name` or `github.com/owner/name`.
  A repository belongs to at most one project.
- If someone changed the project at the same time, nothing is saved (exit 4). Run the command again.
- `--json` prints `env`, `workspace_id` and `projects` or `project`, each with `id`, `name`, `slug`,
  `aliases`, `repositories`, `revision`, `created_at` and `updated_at`.

## hep overview

```sh
hep overview --env qa
hep overview --env qa --project accounts --json
```

Shows what is yours to look at in the selected workspace, with a console link for each:

- **Spending**: what hepos Gateway charged for your own requests this calendar month (UTC), your
  own budgets, and how much of a budget shared with your workspace is used (rounded up to 5%).
  Today's amount (UTC) is part of the month's. A Gateway that does not tell it yet shows it only
  if you have a daily budget of your own. BYOK is what your requests on your own connections and on
  the workspace's key cost, as an estimate; hepos does not charge it. See
  [what the amounts mean](#what-the-amounts-mean).
- **Left**: for each of your own subscriptions and keys, the limit with the least left, as in the
  hepos panel. One without a figure is left out, and one read more than a day ago when another is
  newer. Your budgets at hepos are part of Spending. [hep usage](#hep-usage) shows every limit.
- **Approvals**: how many proposals you can decide now and have not.
- **Brain**: how many current shared entries you can read, how many items need attention, and how
  many shared entries changed in the last 7 days. Suspended, contested and quarantined items need
  attention; quarantined ones are not among the entries and can be your personal ones. A change is
  an edit, but also a challenge, a suspension, a resolution or a retirement. `--project` also says
  whether you can read that project; it defaults to the `project` in the checkout's `.brain.yaml`.
- **Todo**: the open decisions of the whole workspace, including ones someone else must answer.
  Todo shows your own inbox only in its console.
- **Registry**: how many skills and subagents of your workspace have an approved version you can
  install now. One whose latest version waits for review counts if an earlier one is approved.
- **MCP**: how many of your workspace's MCP servers work for you, and how many wait for you to
  connect your account or finish their setup. [`hep mcp list`](mcp.md#find-mcp-servers) names them.

hep reads all six at the same time and gives each 4 seconds, so the report comes within 5
seconds. It changes nothing, never starts a sign-in and uses only `hep login`, never a scoped key.
What waits for an OS credential store that does not answer, for example a locked one, is
`unavailable`.

If hep is still storing a renewed sign-in token after the report, it ends a little later. To stop
it, send `SIGTERM`, press Ctrl+C or close the terminal (`SIGHUP`), and hep stores the token first
(for at most 20 seconds). A second `SIGTERM` or Ctrl+C, or `SIGKILL`, ends it at once, and you
might have to sign in again.

`--json` prints one line with `schema: "hep.overview/v1"`, `env`, `checked_at`, `workspace` and
the sections `spending`, `approvals`, `brain`, `todo`, `registry` and `mcp`. Each section has a `state`:

| `state` | Meaning |
|---|---|
| `ok` | Read |
| `signed_out` | The sign-in is missing, ended or does not include this product |
| `unsupported` | The service does not offer this yet |
| `unavailable` | No answer in time, or an error |

- A section that is not `ok` has only its `state` and `url`. A field hep did not read is left out,
  never shown as zero.
- `items` has at most 5 entries, those changed longest ago first. It is left out when there are more
  than hep reads in one page (200 approvals, 50 decisions). `more: true` or `changed_7d_more: true`
  means the count is a lower bound.
- `approvals` items carry `updated_at`, the proposal's last change.
- `todo.scope: "workspace"` means the decisions are the workspace's, not only yours. Its items have
  no `url`: Todo's console opens a decision only for someone who can answer it.
- `registry` has `skills` and `subagents`. `more: true` means that both counts are lower bounds: hep
  reads at most 1,000 of each, and asks for at most 10 of each whether an earlier version is approved.
- `mcp` has `connected` and `needs_you`, from one read of at most 50 servers. `more: true` means that
  both counts are lower bounds. The rest of the catalog is not counted.
- `spending` amounts are dollars as text, with 2 to 6 decimals. They leave out requests without a
  known charge: `unpriced_requests` counts those of the month, `today_unpriced_requests` today's
  and `unpriced_requests` in a budget of your own that budget's. In `budgets`, `kind` is `own` or
  `shared` and `period` is `day`, `week`, `month` or `lifetime`.
- `spending.usage` is the Gateway's own record of what you used, in its own names: `month`, `today`
  (UTC), up to 5 `models` and the rest in `other_models`. Each has `requests`, tokens as
  `{count, unknown}` and amounts as `{micros, unknown}` (1,000,000 micros is 1 dollar). `unknown` is
  how many requests have no such number: `{0, 12}` is "not known for 12 requests", not zero.
  `cached_input_tokens` is a part of `input_tokens`. A model that two payers paid for is there
  twice, with another `paid_by`. `usage` is left out when the Gateway does not send it or hep
  cannot read it.
- `spending.limits` is what is left on every limit that can stop you, as in
  [`hep usage --json`](#hep-usage). It is left out when the Gateway does not send it or hep cannot
  read it.
- Titles and names are untrusted text. hep shortens them and removes control characters.

### What the amounts mean

```text
Spending   today: hepos $0.00 · BYOK ~$4.75
           month: hepos $0.12 · BYOK ~$48.20+
           1,450 requests · 92.2M+ tokens · top gpt-5.4
           ~ estimate at list price · + at least this much
```

- **hepos** is what hepos charged you. In JSON: `today_usd`, `month_usd` and `usage.*.charged`.
- **BYOK** adds your own connections and the workspace's key. It is never part of the hepos amount,
  and there is no BYOK part when no such request cost anything. JSON keeps the two apart:
  `own_connection_*` and `workspace_key_*`.
- `~` marks an estimate: the known cost where there is one, else the tokens at the model's list
  price. A subscription is not billed that way. In JSON an `_estimate` already includes the `_cost`
  beside it: never add them.
- `+` means at least this much: some requests have no known cost, or no known number of tokens.
  `cost not known` means that none has a known cost; `cost not known for 5 requests` that the
  others cost nothing, or are paid for in another way.
- `since Dec 10` means that the Gateway's records of what you used start then. What hepos charged
  is still for the whole month.

### Colors

On a terminal the text has colors and an emoji for each section. It is plain when the output goes
elsewhere, `NO_COLOR` is set, `TERM` is `dumb` or the locale is not UTF-8. `--json` is never
colored.

A printed report exits `0`, also when sections failed. Invalid flags exit `2`; an interruption
exits `130`.

## hep usage

```sh
hep usage --env qa
hep usage --env qa --json
```

Shows what is left on every limit that can stop your requests on hepos Gateway, then your requests
of the last 365 days:

```text
Claude · Max plan · read 4 min ago
  5 hours       ██████░░░░  62% left  resets 15:12
  7 days, Opus  █████████░  91% left  resets Sun 10:00

hepos
  Your monthly quota  ███████░░░  68% left  $6.80 of $10.00, resets 1 Jan 01:00
  hepos credits                   available

Last 365 days
  1,450 requests on 87 days · busiest 22 Dec 2026 with 120
  hepos $0.12 · BYOK ~$48.20+
```

- A provider's figures come with its answers to your requests. Neither hep nor hepos asks the provider,
  so they are as old as `read` says. They count what you used elsewhere up to then.
- `unknown`, `not read yet` and `not reported` mean that nobody knows what is left. That is not zero
  and not `used up`.
- `at most` means that some of your charges are not known yet. `under 5%` is a workspace budget, which
  the Gateway rounds down to 5 points.
- Less than 10% left is shown as a warning, here, in the overview and in the hepos panel.
- Reset times are on your clock. The days of the year are UTC, and each mark below them is a week:
  blank before the Gateway's records start, a dot without requests.
- **hepos** and **BYOK** mean the same as [in the overview](#what-the-amounts-mean), and are never added.
- Your provider account's email address is private. hep does not read, show or store it.

`--json` prints one line with `schema: "hep.usage/v1"`, `env`, `checked_at`, `workspace`, `state`,
`url` and, when `state` is `ok`, `as_of`, `limits` and `activity`. The states, the 4 seconds and the
exit codes are those of `hep overview`.

- `limits` has one entry per source: `provider`, `name`, `plan`, `status` (`active`,
  `reauthorization_required` or `failing`), `read_at` and its `limits`.
- A limit has `kind` (`window`, `key_limit`, `account`, `quota`, `budget` or `credits`), `reading`,
  `rounded`, `reached` and `unknown_charges`, and what applies of `name`, `models`, `window_seconds`,
  `period`, `action`, `left_percent`, `left_micros`, `limit_micros`, `resets_at` and `read_at`.
- Without `left_percent`, what is left is not known, whatever else the limit says. Only
  `reached: true` means used up.
- `activity` has `from`, `to`, `recorded_from` and `days`: only days with requests, each with `requests`,
  `charged` and `byok` as `{micros, unknown}`. A day before `recorded_from` is not known; a later
  one that is missing had none.
