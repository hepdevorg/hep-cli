# hep flows

[Command reference](../commands.md)

`hep flows` uses hep's shared sign-in (`hep login --env qa`; the `hep` device client mints
hepw-api tokens for it) or a scoped workspace key (`hep_`, from Accounts → Workspace → API keys)
in `HEP_FLOWS_API_KEY`, never on the command line. The key needs the Flows grant of each command
(`flows.read`, `flows.write`, `flows.run`, `flows.promote`, `flows.write_triggers`,
`flows.write_secrets`; pausing or resuming a workflow needs `flows.write`
and `flows.run`); a 403 `grant_required` names the one it lacks. A personal key acts within its
person's workspace role. An automation key only reads and runs, whatever its grants: it cannot
create, edit, archive or transfer workflows, push drafts, cut versions, promote, roll back, pause
or resume triggers, or set secrets or token budgets (`member_required`, `owner_required`,
`role_required`); use a personal key or `hep login` for those. A `hep-v1-` key is refused
unsent. Workflows are named by slug or ID.

```sh
hep flows ls                                       # state, active version, last and next run
hep flows get triage-inbox
hep flows pull triage-inbox                        # writes triage-inbox.flow.yaml (and .triage-inbox.flow.yaml.hep)
hep flows validate triage-inbox.flow.yaml          # exit 2 with the validator's problems
hep flows push triage-inbox.flow.yaml              # exit 4 if the draft changed since the pull
hep flows pull triage-inbox --merge                # three-way merge of the draft into your edits
hep flows push triage-inbox.flow.yaml --force      # replace the draft regardless
hep flows version triage-inbox -m "Page on-call for sev1 issues"
hep flows test triage-inbox v6 --input @sample.json   # streams steps; exit 1 if it fails
hep flows promote triage-inbox v6                  # exit 6 without a passing test
hep flows promote triage-inbox v6 --override-reason "Hotfix verified by hand"   # owners and admins
hep flows rollback triage-inbox
hep flows run triage-inbox --input @input.json --wait
hep flows runs triage-inbox --status failed --limit 3
hep flows logs run_8x2mqa
hep flows cancel run_8x2mqa
hep flows triggers triage-inbox                    # the active version's triggers: state, verify, next fire
hep flows triggers pause triage-inbox weekdayMorning   # stays paused across promotions; also: resume
hep flows triggers rotate triage-inbox issueOpened --json > issue-opened-secret.json   # webhook secret, shown once, never to a terminal
hep flows triggers deliveries triage-inbox issueOpened   # a webhook's last deliveries; fires NAME: a schedule's last fires
hep flows budgets triage-inbox                     # token budgets per run and per UTC day
hep flows budgets set triage-inbox --per-day 1000000   # the per-run budget stays as it is
hep flows budgets clear triage-inbox --per-run     # removes the limit per run
hep flows secrets                                  # names only; set NAME reads the value from a prompt or stdin; rm NAME
hep flows usage --from 2026-11-01 --workflow triage-inbox
```

Token budgets limit the input and output tokens a workflow's model steps use: `--per-run` for one
run, `--per-day` across its runs in a UTC day. `budgets set` takes whole decimal numbers of at least 1.
`set` and `clear` change only the budgets you name, and need at least one. With `--json`, all
three commands print `workflow` and `token_budgets` (`per_run`, `per_day`; `null` is no limit).
Once a budget is spent, `run` and `test` exit 6, whether Flows refused the run or it failed at its
next model step (`run` sees that with `--wait`, or when `--dedupe-key` answers a run that already
failed that way). A Flows server without token budgets makes `budgets` exit 6. To show a workflow
whose slug is `set` or `clear`, put `--` before the slug and every flag before that:
`hep flows budgets --env qa -- set`.

`logs` shows who paid for each model step, as hepos Gateway reported it: a workspace provider
connection, hepos credits or a person's own subscription. A source hep does not know is shown by
its name, and a missing one as `not reported`. With `--json` it is `credential_source` in the
step's `model_usage`.

Triggers are start nodes of the workflow definition: add, change or remove one under `triggers`
in the YAML, then version, test and promote it (`triggers add` and `triggers rm` exit 2 and say
so). The `triggers` commands operate the active version's triggers by name; `promote` and
`rollback` print which triggers are on and how to generate a missing webhook secret.

`pull` keeps the pulled revision and source in `.<file>.hep` beside the file: `push` sends
that revision as `if_revision`, and `pull --merge` merges from it; a pull over unpushed edits
without `--merge` or `--force` exits 4 and changes nothing. Exit codes: `2` invalid input or
a draft with errors, `3` not found, `4` a stale draft or overlapping merge, `5` sign-in or
role refused, `6` a precondition (no passing test, no previous version, a spent token budget),
`1` a failed run. With `--json`, a refusal on stderr also names the API's `problem` code and
the `next` command.

Run the fixtures with `go test ./internal/cli -run '^TestFlows'`.

- `hep flows ls --state active|paused|archived` lists only workflows in that state.
- `hep flows pull ID --file PATH` (`-f`) writes the draft to `PATH` instead of `<slug>.flow.yaml`.
- `hep flows version ID --message TEXT` (`-m`) requires a message saying what changed.
- `hep flows run ID --dedupe-key KEY` answers with the run that key started in the last 24 hours,
  if there is one, instead of starting another.
- `hep flows runs` also filters by `--kind test|production` and
  `--trigger manual|schedule|webhook|test`. When there are more runs, it prints the `--cursor` value
  for the next page.
- `hep flows usage --from 2026-11-01 --to 2026-11-30` bounds the report by UTC day; `--from`
  defaults to 30 days ago and `--to` to today.

```sh
hep flows triggers resume triage-inbox weekdayMorning   # resume a paused trigger; prints a schedule's next fire
hep flows triggers fires triage-inbox weekdayMorning    # a schedule's last fires: time in its zone, outcome, run
hep flows secrets set SLACK_TOKEN                       # no-echo prompt at a terminal
hep flows secrets set SLACK_TOKEN < token.txt           # otherwise the first line of stdin
hep flows secrets rm SLACK_TOKEN                        # delete the secret
```
