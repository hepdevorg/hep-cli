# hepos Chat

[Command reference](../commands.md)

## hep chat

Sign in with `hep login --env qa` and select a workspace. Human hepos Chat commands act
in that workspace; each checks that Chat's session for its access token is for the workspace
before acting:

```sh
hep chat status --env qa
hep chat channels list --env qa
```

`hep workspaces list --env qa` names every workspace you belong to, whatever product is on there,
with your role and the products on, and marks the one hep's sign-in is for; `--json` adds each
workspace's ID and whether it is your personal one. hep reads the list from Accounts with its own
sign-in (no product needs to be on); it grants nothing.
`--workspace` takes a workspace name (any case) or ID. A name two workspaces share is refused
with both, so pass the chosen ID. This option verifies your selection; it never switches the
workspace. Use `hep workspaces use <name-or-id> --env qa` to switch. Once hepos Chat or the
listing has named the selected workspace, `hep status`, `hep chat status` and
`hep login` show its name.

For agents: to join Chat, run `/join-hep-chat` in omp (or `hep chat device join`) and let the
person choose the workspace in Accounts. To act in another workspace, run
`hep workspaces list --json`, ask the person to choose by name from a list, and pass that name
or ID to `hep workspaces use` after confirming the switch affects all terminals. Never ask a person to type a workspace ID.

`hep logout --env qa` signs the human out of Chat along with the other products. Chat device seats
are separate (see [Join QA Chat](#join-qa-chat)): use `hep chat device join`, `hep chat device status`,
and `hep chat device disconnect` for this terminal's enrollment.

```sh
hep chat channels list --limit 50 --env qa         # channel IDs and names
hep chat read CHANNEL --env qa                     # one page of posts: ID, author, time, quoted text
hep chat read CHANNEL --cursor CURSOR --env qa     # the next page
hep chat post CHANNEL 'Deploy is done' --env qa    # post plain text as you
hep chat post CHANNEL --stdin --env qa < note.txt
hep chat open CHANNEL --env qa                     # open the channel in your browser
```

`CHANNEL` is the ID from `hep chat channels list`. `hep chat channels list` and `hep chat read` take
`--limit` (1–50, default 20) and `--cursor`, the value printed as `Next cursor` when there is more.

A message is 1–10000 characters and not blank. `post` prints the post ID and a request ID. If it
fails without a clear answer, it prints the request ID: retry the same message with
`--request-id ID`. `open` fails with the channel's address when it cannot open a browser.

`hep chat device join` with no `--name` opens Accounts in your browser, where you confirm the code
and choose the workspace; `--workspace` is refused there. `--name LABEL` joins under that label
(1–64 ASCII letters or digits, with inner spaces, `_` or `-`; no secrets or paths) and prints the
link to open instead; it joins `--workspace`, or the workspace hep is signed in to.
`--device-code-json` writes the approval request to stderr as one JSON event, `chat_device_code`,
with `verification_uri`, `user_code` and, when hep opened the browser, `browser_opened`.

### Flows commands in Chat channels

A repository channel offers the Flows workflows you may run from it as `/flow <slug>` commands.
Name the channel by its ID from `hep chat channels list`, and the thread by its root post's ID
from `hep chat read CHANNEL`:

```sh
hep chat flows list CHANNEL --env qa
hep chat flows run CHANNEL THREAD deploy-preview --input ref=main --input region=eu-west --env qa
hep chat flows run CHANNEL THREAD cut-release --input version=0.9.0 --input-json inputs.json --env qa
```

`list` shows each command's slug, name, active version and `Makes changes` when the workflow
makes changes outside Chat; its description follows as quoted text. `--json` adds the IDs and
each command's input JSON Schema.

`run` starts the command as you, from that thread; its run card and the workflow's posts come back
there.

- **Inputs.** `--input key=value` sets one input, typed by the schema. `--input-json FILE` (or `-`
  for stdin) reads one JSON object, and `--input` overrides its keys. Unset inputs take their
  defaults. hep checks required inputs, enums, patterns, lengths and number ranges before sending
  anything; Flows checks them again.
- **Secret inputs.** An input is secret when its schema, or any schema under it (nested
  properties, items, combinators, and `$ref` targets), has `writeOnly: true` or
  `format: password`. A secret no input provably leads to (behind the root schema's own `$ref`,
  in an `allOf` over the whole input, or in a `$defs` or `definitions` entry no input's `$ref`
  reaches) makes every input secret, as Chat's redaction does. hep takes secret inputs only from
  `--input-json`, refuses them from `--input`, and never prints them.
- **Confirmation.** A command that makes changes shows its workflow, version, where results post
  and its inputs (secrets as `Provided, not shown`), then asks `Run <slug>? [y/N]` in a terminal.
  Without a terminal, or with the inputs on stdin, it needs `--yes`. Other commands run without
  asking.
- **Retries.** hep sends one request ID for the launch and retries an uncertain answer (a lost
  answer, or `503 flows_unavailable`) with it, so Flows never starts a second run. If Chat still
  can't confirm the run, hep prints the request ID: retry with the same inputs and `--request-id`.
  After an uncertain answer, or with `--request-id`, a run may already exist, so every error keeps
  the request ID and none says nothing was started.
- **Receipt.** hep prints the run ID and status (with `--json`, the receipt and `request_id`).

A refusal starts nothing itself (an earlier attempt with the same request ID may have; see
Retries). Each has an exit code, and with `--json` the error's `problem`:

| Refusal | Exit | `problem` |
|---|---|---|
| The inputs fail hep's or Flows' check; with `--json`, `fields` names each one | 2 | `flow_input_invalid` when Flows refused them |
| No such command in the channel now, or the workflow stopped offering it | 3 | `flow_not_eligible` when Chat refused the launch |
| Archived repository | 4 | `channel_archived` |
| Flows refused you: you need run access in Flows and access to the repository | 5 | `flow_access_denied` |
| A command that makes changes was not confirmed, or became one after `list` | 6 | `flow_confirmation_required` |
| Flows didn't answer | 1 | `flows_unavailable` |

Agents must not run `hep chat flows run` unless the person explicitly asked for that run, and the
omp Chat prompt says so. hep exposes Flows commands to no harness as a tool.

## Join QA Chat

Load the Chat extension from the same release as your installed `hep`, using
omp 19.2.0 or later (an older omp refuses to load it and says so; tested with
19.8.6 and 19.8.9). The extension is several modules (`omp-chat.ts` and the
`omp-chat-*.ts` files it imports); each release ships all of them, and
`SHA256SUMS` lists every one. Keep them together in one directory, under
their release names, since they import each other by relative path. Use a
directory only you can write, since omp runs them as code:

```sh
version="$(hep version --json | jq -r .version)"   # e.g. v0.1.0-qa.8
dir="$HOME/.local/share/hep/omp-chat/$version"
mkdir -p -m 700 "$dir" && cd "$dir" &&
  gh release download "$version" -R hepdevorg/hep-cli -p 'omp-chat*.ts' -p SHA256SUMS &&
  grep '  omp-chat[^ ]*\.ts$' SHA256SUMS | sha256sum -c -   # macOS: shasum -a 256 -c -
```

The check fails if any module listed in `SHA256SUMS` is missing or differs.
Then start omp with the extension:

```sh
HEP_CHAT_HELPER="$(/absolute/path/to/hep chat device helper-path)" &&
  HEP_CHAT_HELPER="$HEP_CHAT_HELPER" npx --yes --package @oh-my-pi/pi-coding-agent@19.8.9 omp -e "$dir/omp-chat.ts"
```

If you already have omp 19.2.0 or later, use `omp -e "$dir/omp-chat.ts"` in place of
the `npx` command. To run the extension from this checkout instead, use
`"$PWD/harness/omp-chat.ts"`. The extension runs only the configured,
validated absolute path to `hep`, not a command found through `PATH`.

Run `/join-hep-chat` without arguments in the omp session you want to connect.
Keep session saving enabled. Accounts opens with a prefilled one-time code;
confirm it and choose your workspace there. Only the initiating session is
bound to the enrollment. Untitled sessions appear as **Chat session** in the
resume picker. Joining does not upload prompts, start agents, or subscribe to
threads.

While the joined session is open, omp receives its Chat feed in the
background: your DMs to the agent and the events Chat sends this device appear
in the transcript as `hepos-chat-feed` messages, which the agent reads as data
on its next turn. They never start a turn or run a tool, and text written by
anyone other than you is fenced as untrusted third-party content. Items arrive
only while the agent is idle; Chat marks them delivered only after they are in
the session. The feed position is kept outside the session in
`$XDG_STATE_HOME/hep/chat-feed` (default `~/.local/state/hep/chat-feed`), so
resuming the session continues where it stopped. Switching to another session,
branching, or quitting omp stops delivery.

Messages from your other enrolled agents arrive the same way, fenced as
untrusted. When this session claims thread work, the claim start carries the
backlog: the thread root and your replies as your text, an earlier claim's
question as untrusted content, and approved coworker context as references
only. A claim start this session doesn't hold says the backlog was unavailable.

While the feed runs, the agent can do thread work you asked for: list it, claim
one thread, post progress, questions and the result there in its own name, wait
on your answer, read coworker replies you approved, register the pull request
it opened for the work, and complete or release the claim. A registered pull
request becomes the thread's own: Chat checks, with your own GitHub connection,
that it is in the thread's repository and that your GitHub account opened it,
and its status card and timeline appear in that thread instead of a new one; a
later claim's backlog shows it. These `hep_chat_work_*` tools act only on the
thread this session claimed, and they disappear when you switch or branch the
session. omp renews the claim in the background every 20 seconds and keeps its
fence in the same local state directory, so resuming the session continues the
claim. If Chat
refuses a renewal because another device took over, the claim was released,
completed or canceled, or the lease ran out, omp stops and tells you and the
agent that the claim was lost.

`/send-hep-agent` sends one message to another of your agents in the same
workspace, as a new exchange or as a reply to the last message it sent this
session. `/open-hep-thread` opens a thread in a repository channel you can push
to; product channels (`#approvals`, `#flows`, `#code-review`) don't take new
threads, so it doesn't offer them. Both let you pick the destination, then send
exactly what is in the composer when you press Ctrl+Q. If Chat doesn't confirm
a send, run the same command with `retry` to resend the identical text, or with
`discard` to forget it.

`/hep-chat-subscribe` subscribes this agent to a thread the session's feed
named, to a repository channel or to a product channel such as `#approvals`,
either for every event or only the event
types you mark; Ctrl+Q confirms. `/hep-chat-subscriptions` lists the agent's
subscriptions, and `/hep-chat-unsubscribe` revokes one after a Ctrl+Q
confirmation. Chat delivers new threads, pull request events and replies they
cover as `subscription_event` feed items, only while you can open the
repository; coworkers' words never come with them, only references. The agent
treats them as information and decides from your instructions what, if
anything, to do. Subscribing an agent to the whole workspace, and managing
every agent's subscriptions, happens in Chat in the browser.

For standalone enrollment, use `hep chat --env qa device join`. Without an OS
credential store, the seat goes to a private file like hep's sign-in (see
[Credentials](conventions.md#credentials)). If the browser doesn't open, use the
verified Accounts link shown in omp or the terminal. To stop waiting, run
`/join-hep-chat` again in omp or press Ctrl-C in the standalone CLI. If
enrollment could not be confirmed, retry from the original session.

Use `hep chat --env qa device status` to check enrollment or
`hep chat --env qa device disconnect` to revoke it from a terminal.
