# hepos Registry (registry)

[Command reference](../commands.md)

## Publish a workspace version

```sh
hep login --env qa
hep skills publish --env qa --file snapshot.json
hep skills publish --env qa --file - --json < snapshot.json
```

Sign in as a workspace owner or admin using `hep login` for the same environment. Publication
uses the sign-in's Registry access token only; stored Registry keys cannot substitute for it.
The workspace and publisher come from the sign-in, not the snapshot.

Supply the complete snapshot as JSON, for example:

```json
{"repository":"team-skills","version":"v1.0.0","files":[{"path":"SKILL.md","content":"IyBUZWFtIHNraWxscwo="}]}
```

Use padded standard base64 for each file's bytes and `"executable": true` when needed. The
Registry allows at most 250 files, and the 1 MiB limit includes JSON and base64. `--file -`
reads piped or redirected stdin, never a terminal. The CLI sends only the bytes you supply;
it does not walk your working tree, read referenced paths, or generate a snapshot. The Registry
validates the snapshot.

The receipt names the recorded version, commit state and Git URL. `--json` includes `source`,
`commit`, `publisher_id`, `version` and `git_url`. A recorded version has not necessarily been
approved for installation. Versions cannot be replaced (exit 4); invalid snapshots exit 2,
and a missing or refused sign-in or publishing role exits 5. The CLI does not retry a publish,
even after a server or connection failure; check the Registry for the version before trying
again if the outcome was not confirmed.

## Native project install preview

```sh
hep skills add owner/repo --skill name --agent claude-code -y
hep skills add owner/repo --subagent name --agent claude-code --yes
```

`--agent` names the tool, here always Claude Code; `--subagent` names an agent that tool runs.
These commands use your production `hep login`. For QA, add `--qa` to the sign-in and
install commands. The Registry resolves
GitHub `owner/repo` and serves the exact approved version subject to workspace install
policy. The client verifies the bundle before writing files and never runs Git, Node,
npm, or the external installers. Run from the project directory. Use `--yes` (`-y`) to
skip confirmation, or `--json` for a machine-readable receipt.

Before it asks for confirmation, and also with `--yes`, the command says on stderr who published
the skill or agent and what the Registry noticed. A check mark means hepos confirmed whose account
it is; it says nothing about what the skill does. A red flag is rare on honest skills: an owner
named like a verified author, a different repository at an address you approved before, a repository
created in the last 30 days, or a link to a throwaway host such as surge.sh. A yellow flag is worth
a look.

```text
Author not verified, from github.com/getpaperclipai/paperclip
RED FLAG: the owner is getpaperclipai, but Paperclip (paperclip.ing) publishes as paperclipai.
RED FLAG: the repository was created 9 days ago.
```

Then it says what a skill does, when that is of concern. Two AI models read every public skill for
the Registry, and hepos's own rules decide what counts. A serious concern is a reason to look at the
skill in the Registry before you go on, not proof that it is bad:

```text
SERIOUS CONCERN: it tells the agent to hide something from you.
It also reads files of yours outside the project.
```

No flag and no concern don't mean the skill is safe. The `--json` receipt has the same under
`identity` and `advice`.

A skill nobody has imported before is read first, which usually takes less than a minute. The command
says so, waits up to a few minutes and goes on by itself. A skill with a serious concern is installed
only once a workspace owner or admin approved it.

When the Registry has refused the skill or agent, or has not approved it yet, the command
names it and says why, without changing anything:

```text
hep: hepos Registry refused the skill pr: its header is not valid (metadata must be a mapping), in skills/engineering/pr/SKILL.md.
hep: The skill deploy is waiting for review in hepos Registry; AI models found that it tells the agent to hide something from you. Ask a workspace owner or admin to review it there, then run this command again.
```

A refused one exits 6, and so does one waiting for a scan, for the AI models or for a dependency; one a person must
review exits 7; a name the Registry does not have exits 3. With `--json` the error also has
the version's `state` (`pending` or `rejected`) and its `reasons`, each with a `code` and,
where known, a `path` and a `detail`. A Registry that does not report reasons gets a general
message.

The skill install creates `.agents/skills/<name>`, preserves its file bytes and
executable bits, links it into `.claude/skills`, and records it in `skills-lock.json`
(v2). The subagent install accepts a standalone, dependency-free Claude Code file
with `name`, `description`, and optional `tools`, `disallowedTools`, or `model`.
It writes `.claude/agents/<name>.md` and `agnthub-lock.json` (v1), without recording
upstream agnthub's machine-local ownership receipts. Existing compatible lock entries
are backed up and preserved; existing artifacts are never overwritten. Repeating
the same install succeeds only while the lock, bytes, and file modes still match.

This is not full `skills` or `agnthub` parity. Only single-artifact `add` is available for a
project: no other harnesses, arbitrary source types or refs, dependency installs,
portable-agent conversion, plugins, upgrades, or removal. Sources with a truncated
resolve listing and locks with unsupported schema versions are refused. Flags of the install
for your user (below), such as `--dry-run`, are refused here.

## Approved skills and subagents

```sh
hep skills                                       # in a terminal: one list to add, update and remove
hep skills list --json
hep skills add xlsx --harness claude-code,pi
hep skills add acme/skills:pdf                   # the source, where several have the name
hep skills update --yes                          # without a terminal
hep skills remove xlsx --harness pi
hep skills add --subagent trend-analyst --harness omp --omp-profile work
hep skills update --subagent all --yes           # every subagent hep installed
```

`hep skills` manages the skills and the subagents your workspace approved in hepos Registry: a skill is an
argument, a subagent a `--subagent NAME`. It installs for your user, not for one project, and uses your
production `hep login`; add `--qa` for QA. `hep install` installs none of them. Agents also
find approved skills and agents on demand through hepm.

`hep skills` in a terminal shows one list, the skills and then the subagents: `+` new, `↑` update (your workspace approved a newer
version), `✓` up to date, `!` no longer approved, and the tools that have each. Tick one to add it,
untick one to remove it; what stays ticked is updated. For what you add, hep then asks which tools
(each omp profile has its own row; those that have hepos start ticked) unless there is only one.
Before the one question at the end it lists every change and, for each new version, who published
it and what the Registry noticed, as in the preview above. An agent can bring other agents and skills
along: hep names each, with the same about its publisher where the Registry lists it. Only agnthub's own
plan tells which, so hep asks for that before the question and in a dry run too, which can download the
pinned tools and changes nothing else. Without a terminal it prints the list.

| Command | What it does |
|---|---|
| `hep skills list [--json]` | The approved and the installed skills and subagents: name, which of the two it is, source, versions (commits), state and tools |
| `hep skills add NAME... [--harness ID,…] [--omp-profile NAME] [--yes] [--dry-run]`, or `--subagent NAME` instead of `NAME...` | Install them, or update them where they are. Without `--harness` a terminal asks; else the tools that have hepos get them. `--skill` and `--agent` select the [project preview](#native-project-install-preview) |
| `hep skills update [NAME...] [--yes] [--dry-run]`, or `--subagent NAME` instead of `NAME...` | Bring the named ones to the newest approved version in each tool that has them. Without a name, every installed skill; with `--subagent all`, every installed subagent |
| `hep skills remove NAME... [--harness ID,…] [--omp-profile NAME] [--yes] [--dry-run]`, or `--subagent NAME` instead of `NAME...` | Remove them from every tool hep installed them in, or only the named tools |

A skill and a subagent that requires a skill of that name can go in one run of the list: from one repository
they share it, and from two hep refuses (exit 4) before it changes anything.

`--subagent` is repeatable. One command takes skills or subagents, not both. NAME is a name, or `owner/repo:name` (or `github.com/owner/repo:name`) where several sources have
it; without the source that exits 2 and names them. One the Registry refused, or that waits for a
review, says why and exits 6 or 7 as in the preview; one nobody approved exits 3. Adding twice
changes nothing. The Registry has an entry for each spelling of a repository's address, such as
`Acme/Skills` and `acme/skills`; hep shows one, the newest, or the one it installed from. A tool that has it
already moves to the new version with the others. `update`
leaves one your workspace no longer approves as it is and says so. `--omp-profile` alone names omp;
`all` is every profile.

`add`, `update` and `remove` ask once before they change anything. Where nobody can be asked (without a
terminal, or with `--json`) they exit 2 and change nothing unless `--yes` (`-y`) says the person agreed.
`list` and `--dry-run` need no `--yes`. The list uses your sign-in; without one, the Registry key hep has
stored, if any. What agnthub, the skills CLI and npm print shows only when they fail.

`--json` prints one document. `list` has `entries` with `kind` (`skill`, or `agent` for a subagent), `name`, `source`, `approved_version`,
`installed_version`, `tools` and `state` (`new`, `update`, `up_to_date` or `not_approved`). `add`
and `update` have `entries` with `harnesses`, `changed`, `state`, the `commands` they run,
`identity`, for an agent `requires` (what it brings along: `kind`, `name`, `source`, `identity`) and, for
one that failed, `error`; `remove` has `removal`. With `--json` hep never asks.

**hepos's own skills are not listed.** They come with the hepos plugin, which `hep install` sets up. hep
refuses them everywhere (from `hepdevorg/skills` and `hepdevorg/hep-plugins`): by name, for a project, and
as a skill an agent brings along. Ones an earlier hep installed from the Registry are removed by
`hep install`, or by name with `hep skills remove`. As soon as one tool that reads `~/.agents/skills` has the
plugin, `hep install` removes them there for every tool, and says which others that takes them from. One you
changed stays, and each run names it.

`hep uninstall` removes every skill and agent hep installed, with the rest of hepos.

### One copy

A skill for several tools is one copy in `~/.agents/skills`, which omp, Codex, OpenCode, Pi, Copilot
CLI, Grok Build, Cursor CLI and OpenClaw read. Claude Code does not read it, so it gets a link in
`~/.claude/skills`; a skill for Claude Code alone is placed there directly, and becomes that link when
another tool gets it. Hermes Agent wants no links, so it gets a copy in its own directory, unless its
`config.yaml` has `~/.agents/skills` in `skills.external_dirs`.

An earlier hep also placed a copy in OpenClaw's own directory. The list then shows an update, and
`hep skills update` removes that copy while it is still what hep placed. When a tool has a skill of the
same name in its own directory that is not from hep, hep leaves it and names it: "pdf is also in
~/.codex/skills/pdf, not from hep; remove one of them".

The skills an agent requires follow the same rule. agnthub installs them, one copy for Claude Code and one in
`~/.agents/skills`, and never replaces a version it has. hep then leaves one copy in `~/.agents/skills`, of the
version installed last (or the one you installed by name), and makes Claude Code's a link to it, once agnthub
says that the agent still installs with it. While `agnthub remove --clean-dependencies` runs, hep takes these
copies and links away (into a hidden `.hep-…` directory beside them) and puts back what an agent still
requires. A copy you changed stays as it is, and hep names both.

A skill of yours that the project also has would be there twice too (Codex lists both). When you are about to
add a skill for yourself that this project has in `.agents/skills` or `.claude/skills` (up to the Git
worktree's root), or to add one that you have to a project, hep says so before its question. With `--yes`
nobody is asked, so it exits 6 and changes nothing. That goes for a skill an agent brings along as well.

### How they install

Each goes into the picked tools and every tool hep already installed it into (an upgrade moves
them together, but leaves a skill in a directory of Claude Code's or Hermes's that this environment
does not select), pinned to the newest approved commit and fetched from the Registry. The Registry
(`https://api.registry.qa.hep.dev` on QA) lists them (`GET /v1/agents` and `/v1/skills`, every page,
each at its newest approved version: the latest, else the detail's `current` when that is
approved); its git origin (`https://git.registry.qa.hep.dev`) serves their sources at those commits.

| Kind | Tool | Harnesses | Runs |
|---|---|---|---|
| Agent | agnthub 0.11.0 | omp, Claude Code, Codex, OpenCode, Copilot CLI | `agnthub add <git origin>/github.com/<owner>/<repo>.git#<commit> --agent <name> --harness <h>… [--extra omp.profile=<profile>] --global --yes`, one run per [omp profile](setup.md#omp-profiles) |
| Skill | skills 1.9.0 | [omp](setup.md#omp-profiles), [Grok Build](setup.md#grok-build) and OpenClaw (`--agent universal`), Claude Code, Codex, OpenCode, Pi, Copilot CLI, Cursor CLI, [Hermes Agent](setup.md#hermes-agent-and-openclaw) | `skills add <git origin>/github.com/<owner>/<repo>.git#<commit> --skill <name> --agent <h>… --global --yes`, with a run of its own for Hermes's copy |

hep installs both tools under `$XDG_DATA_HOME/hep/tools` (default `~/.local/share/hep/tools`);
every directory from a tool up to `/`, and every file of the skills CLI, must be yours (or
root's) and not writable by others. agnthub's release archive for your platform is downloaded
from GitHub and installed only when its SHA-256 and the SHA-256 of the binary in it are the ones
compiled into hep, and run only while the binary still has that hash. The skills CLI is
installed with `npm ci --ignore-scripts` from the lockfile embedded in hep and run only while its
`node_modules` (symlinks resolved inside it) has the tree hash compiled into hep; otherwise npm
installs it again. It needs npm and Node.js at its `engines.node` (>=22.20.0, read from that
lockfile), which hep checks before it changes anything. hep sets every field of agnthub's skill
installer (`skillInstaller` in `$XDG_CONFIG_HOME/agnthub/config.yaml`) to its own
`$XDG_DATA_HOME/hep/tools/skill-installer`, a script that runs the pinned skills CLI beside it
(`args`, `projectArgs` and `globalArgs` as agnthub's default runs skills.sh, with no path agnthub
could read a placeholder in) only for a source at the Registry's git origin, checked as agnthub
installs each skill an agent requires, whatever agnthub resolved since it planned; the file is
backed up and restored like every file hep edits.

In login mode (`--auth login`, the default) hep reaches the Registry on its sign-in (`hep
login`; installing in a terminal without one signs in): the catalogue requests carry a
`heps-api` access token minted from it, and a request the Registry refuses (401) is sent once
more with a token it was not sent; each tool run gets a token minted just before it (valid for
at least 11 minutes) as git's `http.<git origin>/.extraHeader`. The Registry picks the workspace
from the token, so every token of one install comes from the sign-in it began on: when another
terminal switches workspaces or changes the account, nothing more is sent and the
install stops (exit 5); run it again. If hepos Registry access is denied, check product
activation and your role in the selected workspace before retrying. A dry run gets
its access token from the sign-in as `hep skills list` does and changes nothing else; it never starts a
sign-in. The Registry writes nothing that reaches it after the install (agents and skills are files), so
no token outlives the run and no path needs a key; hep never takes the key from the Registry's
`GET /v1/client-env`, which answers a token with a placeholder. In key mode (`--auth key`) it is
a Registry-only scoped workspace key (`hep_…` with only `registry.read` and `registry.install`: the
pinned tools get it in their environment; login mode gives them only a short-lived token), stored
as `registry-<env>` (make one in Accounts → Workspace →
API keys), in the same places. Either credential reaches the tools only in their environment.
Their git reads only hep's settings (`GIT_CONFIG_GLOBAL=/dev/null`,
`GIT_CONFIG_NOSYSTEM=1`, your `GIT_CONFIG_*` and `GIT_CONFIG_PARAMETERS` replaced), fetches only
over https (`GIT_ALLOW_PROTOCOL=https`), and every https, http, git, ssh and file URL from the
Registry (`url.<git origin>/.insteadOf`, with the Registry's own URLs kept), with no SSH
(`GIT_SSH_COMMAND=false`), no active submodule, credential helper, askpass, prompt or redirect;
`SKILLS_DOWNLOAD_URL=<git origin>/skills-sh`, `DO_NOT_TRACK=1` and `DISABLE_TELEMETRY=1`. The
credential is never an argument or in a file. `hep status` shows the install's auth mode and,
in login mode, hep's sign-in. `hep uninstall --logout` deletes the Registry's key
(refused while a harness left keeps a key-mode install, and kept while what the tools could not
remove still records one) and signs hep out once no install of any product uses its sign-in;
removing reads nothing from the Registry.

hep installs only where it can prove it owns what is there. Before anything changes it refuses a
name the tools' locks (`~/.config/agnthub/global-lock.json`, the skills CLI's
`.skill-lock.json`) have from another source or from an install outside hep, an existing skill
copy (`~/.agents/skills/<name>`) or a skill in Claude Code's or Hermes's own directory hep
did not place (or that changed since),
two picks with one destination, whatever agnthub's own plan (`agnthub add --diff --json`)
refuses or would change without hep's receipt, and an agent whose plan requires an agent or skill
from anywhere but a URL at the Registry's git origin. For a skill that is the source agnthub
hands its skill installer (the `{source}` in your installer's arguments, which the pinned skills
CLI gets too), never an argument of the installer's own; an installer whose command does not show
it is refused. A dependency named as a GitHub or GitLab
shorthand (`owner/repo`) is refused: the skills CLI resolves those through GitHub's API,
`raw.githubusercontent.com` and skills.sh as well as git, past the Registry, so the agent's
publisher must name its dependencies by their Registry URL. It records a receipt of each
placement, with where the tool places it, as pending before its tool runs, and as installed only
once the tool's lock names the
Registry source and commit and the file is there with the digest agnthub recorded (an agent) or
is the skill's copy, whose tree hash hep records, Hermes's copy of it with the same
hash, or Claude Code's link to it or copy of it (for Claude Code
alone the skills CLI copies the skill straight into `~/.claude/skills/<name>`, whose tree hash
hep records instead; with `~/.claude/skills` linked to `~/.agents/skills` that is the shared copy,
which a harness added later takes over once hep verified the shared copy); the skill's copy has its
own receipt, and so has each directory of Claude Code's or Hermes's own the skill is in.
A placement already verified at the commit a run installs keeps its receipt while
the run's tool runs, and before Hermes's own run each pending receipt gets the shared copy's tree
hash, which then proves Hermes's copy; a pending receipt
keeps the one verified at an earlier commit, which stands again while the tool's lock still has that commit (the run stopped before its tool changed it),
and one an upgrade did not verify keeps its receipt at the earlier commit. A pending skill
records the tree hep had verified for the skill at that commit when the run began, if any. It
records the agents and skills agnthub newly installed for an agent as dependencies, also after a failed run. Anything new in
the tools' locks that did not come from the Registry fails the install and is removed.
`hep status` lists the receipts. Running the install again takes up a run hep stopped: what a
pending receipt's run shows it placed (the tool's lock records the entry at that commit with
what is there) is hep's, and so is what an earlier verified receipt records while the tool's lock
still has its commit. What the skills CLI left before its lock named it hep cannot tell from
yours: install and uninstall report the path, which you remove (if you did not put it there)
before running the install again.

`hep skills remove` and `hep uninstall` remove an agent with `agnthub remove … -- <key>` (its source and name),
while agnthub's lock still has it at the commit hep installed and each file has the digest hep
recorded. agnthub removes every file of the agent its run selects: for an omp profile, each one
its ownership records (`$XDG_STATE_HOME/agnthub/installations.json`) bind to that profile, under
any omp root; hep refuses while that is more than the file it recorded. hep removes a skill
itself, never through `skills remove`, while the skills CLI's lock has it at a commit hep
recorded for it, in every directory it recorded: Claude Code's link to the
copy (or a copy with the tree hash hep recorded, for it or the shared copy, or, from a run that
stopped before hep verified it, what the run shows it placed: it has the tree its receipt records, or
the lock names it at that run's commit and it links to the copy or, when hep knows no tree, no other
run can have written the lock entry); what hep cannot prove it placed stays and is reported. A copy that
moved with its harness's directory (`hermes profile rename`) is removed when this environment selects
the new directory and the copy is unchanged; otherwise uninstall says it was not found where hep
placed it, and stops recording it. omp, Codex, OpenCode, Pi, Copilot CLI, Grok Build, Cursor CLI and OpenClaw read the copy, which goes, with its lock entry, once
none of hep's harnesses uses it, while it has the tree hash hep recorded (from a stopped run, what
the run shows it placed), the skills CLI's lock has it from the Registry at that commit, and
no harness's own directory links to it; its receipt stays until its lock entry is gone. When an agent went, or nothing hep installed is left, it then runs
`agnthub remove --clean-dependencies -- <names>` for the outstanding dependency
receipts, once per omp profile binding when there are several, each run naming only the ones
agnthub has in its harnesses and binding (agnthub keeps the ones it reused, another agent requires
or you changed). Whatever was
not removed keeps its receipt and is reported (exit 6); once nothing is left, hep restores
agnthub's configuration. A skill hep installed for Claude Code or Hermes alone has no
shared copy; hep removes its lock entry with that harness's copy. A skill agnthub installed as a dependency keeps
its entry in the skills CLI's `.skill-lock.json` after `agnthub remove --clean-dependencies`
removes its files: that file is the skills CLI's and hep leaves it, and a later install of the
skill replaces the entry.

Before you go back to an older hep, uninstall what it does not know: Registry skills in omp, Hermes or
OpenClaw, and a skill in several directories of one harness. While hep's manifest
(`~/.config/hep/gateway/install.json`) records any, it has version 5, and a hep that reads only
version 4 refuses it (exit 6, "was written by a newer hep; upgrade hep") rather than forgetting
those copies. Without them hep writes version 4, as before. Uninstall Registry agents in Copilot CLI
first too: a hep older than this one cannot remove them (it keeps the record and exits 6).

`--dry-run` prints the changes and the tool commands, and changes nothing.
