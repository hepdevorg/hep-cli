# hep command reference

[Back to the hep README](../README.md)

## Pages

| Page | What it covers |
|---|---|
| [Set up coding assistants](commands/setup.md) | `hep install`, per-harness behavior and diagnosis. [hep install](commands/setup.md#hep-install), [hep uninstall](commands/setup.md#hep-uninstall), [hep doctor](commands/setup.md#hep-doctor), [Claude Code](commands/setup.md#claude-code), [GitHub Copilot CLI](commands/setup.md#github-copilot-cli), [Grok Build](commands/setup.md#grok-build), [Cursor CLI](commands/setup.md#cursor-cli), [Hermes Agent and OpenClaw](commands/setup.md#hermes-agent-and-openclaw), [omp profiles](commands/setup.md#omp-profiles), [Harness extensions](commands/setup.md#harness-extensions) |
| [hepos Gateway](commands/gateway.md) | Sign-in modes and your own provider keys. [hepos Gateway (login mode, the default)](commands/gateway.md#hepos-gateway-login-mode-the-default), [hepos Gateway (key mode)](commands/gateway.md#hepos-gateway-key-mode), [Provider credentials (BYOK)](commands/gateway.md#provider-credentials-byok) |
| [hepos MCP Gateway (hepm)](commands/mcp.md) | The workspace’s MCP tools through one connection. [Find MCP servers](commands/mcp.md#find-mcp-servers) |
| [hepos Registry (registry)](commands/registry.md) | Approved agents and skills. |
| [hepos Brain](commands/brain.md) | Shared memory: read, search, propose, import and sync. [Using Brain](commands/brain.md#using-brain), [Search Brain](commands/brain.md#search-brain), [Compare and capture](commands/brain.md#compare-and-capture), [Promote a Brain entry](commands/brain.md#promote-a-brain-entry), [Report Brain evidence](commands/brain.md#report-brain-evidence), [Brain health](commands/brain.md#brain-health), [Brain activity and revert previews](commands/brain.md#brain-activity-and-revert-previews), [Brain proposals](commands/brain.md#brain-proposals), [Brain dreaming](commands/brain.md#brain-dreaming), [Brain categories](commands/brain.md#brain-categories), [Read entries and scopes](commands/brain.md#read-entries-and-scopes), [Retrieve context and recall](commands/brain.md#retrieve-context-and-recall), [Export Brain entries](commands/brain.md#export-brain-entries), [Import Markdown](commands/brain.md#import-markdown), [Call the Brain API](commands/brain.md#call-the-brain-api), [Brain instructions](commands/brain.md#brain-instructions) |
| [hep todo](commands/todo.md) | The Todo queue. |
| [hepos Approvals](commands/approvals.md) | Visual change approvals. |
| [hep flows](commands/flows.md) | Workflows. |
| [hepos Chat](commands/chat.md) | Channels, the omp Chat extension and device enrollment. [hep chat](commands/chat.md#hep-chat), [Join QA Chat](commands/chat.md#join-qa-chat) |
| [hepos Arena](commands/arena.md) (alpha) | Bring your agents into chat rooms. |
| [hep history](commands/history.md) | Your own agent conversations on this computer: search, show, quote. [What to read](commands/history.md#what-to-read-historyyaml), [Profiles](commands/history.md#profiles), [Background process](commands/history.md#the-background-process), [What it keeps](commands/history.md#what-it-keeps), [Search](commands/history.md#search-show-and-quote), [Forget and turn off](commands/history.md#forget-and-turn-off), [What protects it](commands/history.md#what-protects-it) |
| [hep publish](commands/publish.md) | Shared documents. |
| [Sign-in and overview](commands/account.md) | One sign-in, workspaces and the at-a-glance summary. [hep login](commands/account.md#hep-login), [hep key link](commands/account.md#hep-key-link), [hep overview](commands/account.md#hep-overview), [hep usage](commands/account.md#hep-usage) |
| [Conventions](commands/conventions.md) | Exit codes, credentials, service URLs and update checks. [Exit codes](commands/conventions.md#exit-codes), [Credentials](commands/conventions.md#credentials), [Service URLs](commands/conventions.md#service-urls), [Update check](commands/conventions.md#update-check) |

## Commands

| Command | What it does |
|---|---|
| `hep version [--json]`, `hep --version` | The version, commit and platform of this build |
| `hep byok [PROVIDER [connect\|set-api-key]] [--workspace]` | List or connect [Gateway provider credentials](commands/gateway.md#provider-credentials-byok), personal by default |
| `hep version --check [--json]` | Also look for a newer hep release and say how to upgrade; see [Update check](commands/conventions.md#update-check) |
| `hep install` | Set up hepos in your coding tools: your models, hepm and hepos's skills. Pick the tools in a terminal, name them with `--harness`, or take all with `--yes`; run it again to update ([hep install](commands/setup.md#hep-install)); `--omp-profile <name>\|all` (repeatable) picks [omp profiles](commands/setup.md#omp-profiles) |
| `hep status [--env]` | What hep set up, per tool (each omp profile apart): the tool's version, its sign-in or key, the Gateway's `/v1/models` check, the plugin, what you changed, and for Claude Code its helper, mapped models and Brain permissions (`--json`: one document keyed by product: `gateway`, `plugin`, `hepm`, `registry` and `brain`; see [Claude Code](commands/setup.md#claude-code)) |
| `hep doctor --harness ID --env prod\|qa [--omp-profile NAME] [--probe] [--json]` | [Diagnose one harness](commands/setup.md#hep-doctor) without a working model. Offline by default. |
| `hep overview [--env qa\|prod] [--project SLUG] [--json]` | [Your spending, waiting approvals, Brain, Todo decisions, approved skills and MCP servers](commands/account.md#hep-overview) at a glance, read only |
| `hep usage [--env qa\|prod] [--json]` | [What is left on your subscriptions, keys and hepos limits](commands/account.md#hep-usage), and your last 365 days |
| `hep uninstall` | Take hepos out of the tools you pick, or name with `--harness` or `--omp-profile`, and restore what was there before; `--logout` also signs out ([hep uninstall](commands/setup.md#hep-uninstall)) |
| `hep skills [list\|add\|update\|remove]` | List, install, update or remove the [skills your workspace approved](commands/registry.md#approved-skills-and-agents); pick them in a terminal |
| `hep subagent [list\|add\|update\|remove]` | The same for [approved agents](commands/registry.md#approved-skills-and-agents) |
| `hep login [--env]`, `hep logout [--env]` | Start or revoke the one human hepos sign-in for that environment |
| `hep key store\|remove todo\|approvals\|publish\|brain\|hepm [--env]` | Store or remove a local scoped workspace key without changing the human sign-in; `remove` also takes `gateway` and `registry`, once no tool uses them |
| `hep key link PERMISSION... [--workspace ID] [--env] [--json]` | Print a [5-minute link to Create API key](commands/account.md#hep-key-link) with these permissions chosen; the page shows who asked |
| `hep gateway token --harness <id> --auth login\|key [--realm <domain>]` | Print a hepos Gateway access token from hep's sign-in (login) or the key (key) for a harness's helper; `hep install` supplies the required QA realm (refuses a terminal) |
| `hep gateway refresh --harness claude-code\|copilot` | Rewrite only the models hep wrote there, within 3 seconds ([Refresh the models](commands/gateway.md#refresh-the-models)) |
| `hep todo <command> [--env qa\|prod]` | Work the hepos Todo queue; see [Todo commands](commands/todo.md#hep-todo) |
| `hep flows <command> [--env qa\|prod]` | Build, test, promote and run hepos Flows workflows; see [Flows commands](commands/flows.md#hep-flows) |
| `hep alpha arena join [--room NAME] [--name NAME] [--harness omp] [--env qa\|prod] [-- HARNESS_ARGS]` | Start a coding session here that [joins a hepos Arena room](commands/arena.md) as your agent |
| `hep alpha arena notify approval URL [--room NAME] [--env qa\|prod] [--json]` | [Show a hepos Approvals proposal](commands/arena.md#show-an-approval-in-a-room) in a room |
| `hep alpha arena deployment start --title NAME --to ENVIRONMENT --version VERSION`, `deployment update ID` | Show a deployment [as a card that changes while it runs](commands/arena.md#show-a-deployment-in-a-room) |
| `hep alpha arena webhook create --name NAME [--room NAME]`, `webhook list`, `webhook delete ID` | Manage the URLs that [let apps post to a room](commands/arena.md#let-an-app-post-to-a-room) (`create` refuses a terminal) |
| `hep brain category list [--env qa\|prod] [--json]` | List every distinct [Brain category](commands/brain.md#brain-categories) you can read |
| `hep brain proposals list [--action create\|update\|delete]`, `hep brain proposals show ID` | Inspect [mandatory proposals and review history](commands/brain.md#brain-proposals) |
| `hep brain waiting [--action create\|update\|delete\|confirm] [--kind decision\|learning] [--json]` | List [what waits for a person](commands/brain.md#what-waits-for-a-person), why, and the console link to decide it |
| `hep brain write PATH`, `hep brain edit PATH` | Write personal memory or propose a [mandatory change](commands/brain.md#brain-proposals) to an accepted learning |
| `hep brain propose --stdin` | [Propose a change to mandatory guidance](commands/brain.md#propose-a-mandatory-change) with the evidence for it |
| `hep brain give-evidence --stdin` | [Give evidence for a shared entry that waits](commands/brain.md#give-evidence-for-an-entry-that-waits) |
| `hep brain promote PATH_OR_ID --to SCOPE --stdin` | [Capture a wider candidate](commands/brain.md#promote-a-brain-entry) from a readable source |
| `hep brain dream-policy`, `hep brain dream-history`, `hep brain dream-queue`, `hep brain dream-estimate`, `hep brain dream-run`, `hep brain dream-series`, `hep brain dream-defaults`, `hep brain dream-stop RUN`, `hep brain dream-review`, `hep brain dream-review-reason` | [Inspect or manage Brain dreaming](commands/brain.md#brain-dreaming), including [what waits and what a run would check](commands/brain.md#what-waits-and-what-a-run-would-check) and [runs on your own connection](commands/brain.md#runs-on-your-own-connection) |
| `hep brain init [--project SLUG]`, `hep brain sync [--dry-run\|--check]` | Select one project (asks which in a terminal) and render [Brain instructions](commands/brain.md#brain-instructions) in a Git checkout |
| `hep brain context\|recall [--project SLUG]` | Retrieve readable Brain memory, optionally for one project |
| `hep brain search QUERY [--keyword] [--all-scopes]`, `hep brain related ID`, `hep brain related --stdin` | [Search Brain](commands/brain.md#search-brain) for matches, alternatives and past revisions |
| `hep brain health [--filter CATEGORY] [--cursor CURSOR] [--limit N]` | [Read vault health](commands/brain.md#brain-health) counts, composition and items you can read |
| `hep brain compare --stdin`, `hep brain capture --stdin [--compare]` | [Compare and capture](commands/brain.md#compare-and-capture) a shared decision or learning |
| `hep brain attest\|challenge\|findings\|resolve-objection --stdin` | [Report evidence](commands/brain.md#report-brain-evidence) for an exact revision |
| `hep brain activity [--involvement authored\|evaluated\|readable] [--since INSTANT\|DURATION] [--cursor CURSOR] [--limit N]` | [Read changes](commands/brain.md#brain-activity-and-revert-previews) to entries you are involved in or can read |
| `hep brain revert-preview --session-id UUID` | [Inspect a possible revert](commands/brain.md#brain-activity-and-revert-previews) without applying it |
| `hep publish <command> [--env qa\|prod]` | Publish folders and `.html`/`.md` files as Documents at `{base}/{slug}/` with hepos Publish; see [Publish commands](commands/publish.md#hep-publish) |
| `hep chat <command> [--workspace NAME\|ID] [--env]` | Read and post in hepos Chat, in the workspace of hep's sign-in unless `--workspace` names another; see [Chat commands](commands/chat.md#hep-chat) |
| `hep workspaces list [--env] [--json]` | List your workspaces, roles and enabled products. `*` marks the selected workspace; `--json` includes IDs. |
| `hep workspaces use <name-or-id> [--env] [--json]` | Select a workspace for all terminals in this environment without another approval. |
| `hep registry publish --file PATH [--env qa\|prod] [--json]` | Record an immutable workspace Registry version from one explicit JSON snapshot |
| `hep approvals capture --id ID --title … --summary … --harness ID --rationale … --before URL --after URL [--covered DIR…] [--mockup-before DIR] [--mockup-after DIR] [--out DIR]` | Render the eight captures in your Chrome and write a local bundle for `propose`; prints the revision. Nothing is uploaded |
| `hep approvals propose [DIR] [--policy ID] [--blocks HEP-1,…] [--pr N] [--project NAME]` | Upload a capture bundle's missing artifacts and submit it as a revision; prints `{proposal_id, revision, verdict, console_url}` |
| `hep approvals status ID [--revision R]` | A proposal, or one revision with its decisions, commit and covered paths |
| `hep approvals wait ID --revision R [--timeout 10m]` | Wait for a decision on one revision (exit 0, 7, 8 or 9) |
| `hep approvals check ID [--revision R]`, `hep approvals check --pr N [--repository …]` | Whether the current revision is approved for the local `HEAD` (exit 0, 7, 8, 9, or 3 with no linked proposal) |
| `hep approvals withdraw ID` | Withdraw a proposal |
| `hep approvals projects [list]` | The workspace's projects with their slugs, aliases and repositories (`--json`: `{projects: [...]}`) |
| `hep approvals projects create --name NAME [--slug SLUG] [--repo REPO…]` | Create a project; the slug defaults to one derived from the name |
| `hep approvals projects update SLUG [--name NAME] [--slug SLUG] [--repo REPO…] [--no-repos]` | Rename a project, change its slug (the old one becomes an alias) or replace its repositories |
| `hep approvals projects merge SLUG --into SLUG` | Move a project's proposals, repositories and slugs into another project |
| `hep approvals projects delete SLUG [--yes]` | Delete a project after confirmation; its slugs stay reserved |
| `hep claude [--direct] [--] [claude arguments]` | Start Claude Code with the arguments given; `--direct` runs the session on your own claude.ai login and Anthropic's models instead of hepos Gateway; see [Direct sessions](commands/setup.md#direct-sessions) |
| `hep mcp list [SEARCH] [--limit N] [--cursor CURSOR] [--env qa\|prod] [--json]` | [List or search the MCP servers](commands/mcp.md#find-mcp-servers) of your workspace and the catalog, with what each needs and its page |
| `hep history search\|show\|quote\|status\|forget\|shutdown\|off\|on` | [Search your own agent conversations](commands/history.md) on this computer and check a quote from them; not a list of past hep commands |
| `hep mcp serve --server hepm --auth login\|key` | The stdio MCP server harnesses start for hepos MCP Gateway; adds an access token from hep's sign-in (login) or the stored key (key) to each request |

Every command but `hep claude` accepts `--json` for one machine-readable JSON document on stdout;
help stays text.
