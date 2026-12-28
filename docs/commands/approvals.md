# hepos Approvals

[Command reference](../commands.md)

`hep approvals` submits visual changes to hepos Approvals and tells an agent whether the
approval still covers its code. Sign in with `hep login --env qa` (use `prod` for production).
Use the same `--env` throughout a workflow.

The CLI uses the public [Approvals Go client](../../pkg/approvals)
and [Todo Go client](../../pkg/todo).
[Planning #91](https://github.com/hepdevorg/planning/issues/91) owns Approvals
CLI/MCP qualification; [Planning #100](https://github.com/hepdevorg/planning/issues/100)
owns the Todo API/MCP/CLI contract and hosted qualification.

An explicitly set `HEP_APPROVALS_API_KEY` takes precedence over a key stored with
`hep key store approvals --env qa [--key-stdin]`, which takes precedence over the human
sign-in. Use a scoped workspace key (`hep_…`) from Accounts → Workspace → API keys; hep does not
fall back to sign-in if the key is invalid or refused. The API receives the key or access token
only in the `Authorization` header, and hep does not follow redirects. Reviewers make decisions
in the console, not through this CLI.
Attestations and offline `hep approvals verify` ([#7](https://github.com/hepdevorg/hep-cli/issues/7))
are not in this build.

```sh
hep login --env qa
hep approvals capture --id checkout-redesign --title "Checkout redesign" \
  --summary "Larger pay button" --harness omp --rationale "People missed it" \
  --before http://127.0.0.1:4317/?story=checkout --after http://127.0.0.1:4318/?story=checkout \
  --covered web --out ./bundle
hep approvals propose ./bundle --pr 12 --blocks HEP-482
hep approvals answers            # what people answered, in omp or Claude Code
hep approvals check --pr 12      # in the pull request's clone, at its head
```

`--summary` is the required note about what changed in this revision (at most 8000 UTF-8 bytes).
`capture` warns on standard error when the summary or rationale offers the reviewer several designs
("I recommend A, or request changes for B"): an approval records only the one captured, so make each
design an `--option`. The capture still completes.
`--harness` identifies the submitting harness, such as `omp`: 2–40 lowercase ASCII letters,
digits or dashes, starting and ending with a letter or digit. Approvals shows both in Activity.
`propose` refuses older bundles missing either value; regenerate them with `capture` before submitting.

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
`{"commit": "<full commit ID>"}`: 40 lowercase hex, or 64 in a SHA-256 repository.
The before preview names a commit available in the local repository;
the after preview must name `HEAD`. The server asserts which commit it built; hep cannot
independently verify that claim. All proofs must stay unchanged during capture (exit 6).
The covered paths (`--covered`: directories or files relative to the repository root; default `.`) must
have no modified, staged or untracked files, submodules included (exit 6). The manifest records
the before commit as `source.base`, the after commit as `source.commit`, and each covered path's
git object at `HEAD`. The gate compares covered paths by name, so name
each path of the repository's rule with `--covered` (the console shows the rule; the gate's
`required`): `.` does not stand for them, and a capture that misses one makes `check` and
`wait` exit 9. Reading the rule from the API would let hep default to it
([hepos-approvals#90](https://github.com/hepdevorg/hepos-approvals/issues/90)). A commit, an
edit under a covered path or a rebuilt preview during the capture refuses it (exit 4 or 6). The
workspace comes from `GET /v1/workspace` using your Approvals credential; nothing is uploaded.
The bundle goes to `--out`, which must not exist, or `~/.cache/hep/approvals/<id>-<time>`; a refused capture
removes it. Mockups (`--mockup-before`, `--mockup-after`) are static directories with
`index.html` as their only HTML file, lowercase `html js mjs css woff2 png webp jpg svg json`
files at paths of letters, digits, `.`, `_` and `-`, within the api's size caps.

People can point at what you captured. With each picture hep records what is where on it: each
control, image and text, its name and what the code calls it, never what a field holds. To each
mockup's `index.html` hep adds a small script, `hep-point.js`, that tells the review page what a
person clicked, only once that page asks. Your own directory stays as it is. A note then says its
place in words, in `hep approvals answers` too:

```text
1. On the button “Track your order” (after, desktop, light, at 412,380, button.track): Make it blue
```

Then say on the page what you did about each note, or ask about one you can't act on. The person sees
each reply where they pointed, and can answer it there:

```sh
hep approvals reply checkout-redesign --done <answer ID>:1='It is blue now.' \
  --ask <answer ID>:2='Between the rows, or a wider box?'
```

`hep approvals answers` shows the answer's ID; the number is the note's. Propose the new revision
first: replies go on the current one. A question alone needs no new revision, and replying again to a
note replaces the reply.

To ask reviewers to **choose a design**, start each one with `--option` and its letter. The flags after
it describe it: `--label` and `--after`, and optionally `--description` and `--mockup-after`. Keep
`--before` and optionally `--mockup-before` for the common starting point:

```sh
hep approvals capture --id checkout-layout --title "Choose a checkout layout" \
  --summary "Compare the space for each item" --harness omp --rationale "Reduce scrolling" \
  --before http://127.0.0.1:4317/checkout --covered web --out ./layout-bundle \
  --option A --label "Wide layout" --after http://127.0.0.1:4318/wide \
  --option B --label "Compact layout" --after http://127.0.0.1:4318/compact \
    --description "Recommended: one row per item" --mockup-after ./compact
```

The letters are the ones the console shows, so they go in order from A, up to F. In JSON the same
options have the IDs `a` and `b`.

To choose the IDs, name the designs in a file instead, with `--options FILE` in place of `--option`.
For example, save this ordered JSON array as `checkout-options.json`:

```json
[
  {"id":"wide","label":"Wide layout","after":"http://127.0.0.1:4318/wide","mockup_after":"wide"},
  {"id":"compact","label":"Compact layout","description":"One row per item","after":"http://127.0.0.1:4318/compact"}
]
```

```sh
hep approvals capture --id checkout-layout --title "Choose a checkout layout" \
  --summary "Compare the space for each item" --harness omp --rationale "Reduce scrolling" \
  --before http://127.0.0.1:4317/checkout --options checkout-options.json \
  --covered web --out ./layout-bundle
hep approvals propose ./layout-bundle
hep approvals status checkout-layout --json
hep approvals wait checkout-layout --revision <revision> --json
```

Use 2–6 options with distinct IDs (`[a-z][a-z0-9-]{0,31}`) and distinct labels (case-insensitive,
no surrounding whitespace, 1–80 UTF-8 bytes). `description` (up to 512 UTF-8 bytes) and
`mockup_after` (a directory relative to the JSON file or an absolute path) are optional.
Each `after` is a loopback preview built at `HEAD`, checked before and after rendering. hep
captures the shared before once and each option at both sizes and themes. The order, names,
descriptions and evidence belong to this revision. The local URLs and directories aren't submitted.

`status` and `wait` show the winning ID (`winning_option_id` in JSON) and each approval's
`option_id`. Only an explicit decision in the console can choose a design. A split vote or
competing quorums give no winner. For a current approved choice with intact evidence, `wait`
exits 0 without checking local code. **This does not approve a merge.** `check` rejects a
design study (exit 8), including when linked to a pull request. After the design wins,
capture the implementation with the **same ID** (`hep approvals capture --id checkout-layout`
in this example), using `--after` instead of `--options`. Propose that new revision for
approval. A different proposal leaves the linked design blocking the pull request.

When **several screens** change together, put them in one proposal: start each with `--screen` and a
short ID. The flags after it describe it: `--label`, `--before` and `--after`, and optionally
`--description`, `--mockup-before` and `--mockup-after`. A screen with designs to choose from takes
`--option` in place of `--after`:

```sh
hep approvals capture --id shorter-checkout --title "A shorter way to buy" \
  --summary "The basket shows the full price; pick a checkout" --harness omp --rationale "People left halfway" \
  --covered web --out ./screens-bundle \
  --screen basket --label "Basket" \
    --before http://127.0.0.1:4317/basket --after http://127.0.0.1:4318/basket \
  --screen checkout --label "Checkout" --before http://127.0.0.1:4317/checkout \
    --option A --label "One page" --after http://127.0.0.1:4318/checkout-one \
    --option B --label "Two steps" --after http://127.0.0.1:4318/checkout-two
```

Use 2–12 screens, in the order to review them. The reviewer approves or requests changes on each and
sends once. The proposal is approved only when every screen is; one that needs changes sends it back,
and rejecting one rejects it. The comment you read says what was decided on each screen, and
`approved_screens` in JSON names the design chosen. When you propose again, keep every screen: the
ones they approved stay approved while their pictures are the same. As with one design choice, `wait` exits 0
without checking local code when a screen had designs; then capture the implementation without them.

`propose` reads a capture bundle (`manifest.json` and `artifacts/sha256/<hex>`), checks every
artifact against its address, uploads the ones the api lacks and submits the revision.
`--policy` binds the manifest to a policy, which rewrites `manifest.json` (a new revision).
`--project` assigns the proposal to an existing project of the workspace, named by its name, slug
or alias exactly as given (hepos Approvals resolves it); without it the assignment is kept, and
`--project ''` clears it, so the proposal follows its repository's project again. A value that
names no project is refused (exit 2) with the workspace's projects listed.

`--metadata KEY=VALUE` attaches your own references to the proposal, and `--webhook URL` a public
https URL that hepos Approvals calls when the proposal is approved or rejected and when changes are
requested. The call carries the decision, the comments and signed URLs of the before and after
pictures. Both are optional and not evidence: change them later with `update`, without a new capture. `KEY=` removes a
key and `--webhook ''` the webhook. `status` shows them, with only the URL's origin, and how the last
call went. Never put a secret in metadata: everyone who can read the proposal reads it. How to
check a call is in the hepos Approvals README, "Metadata and webhooks".

```sh
hep approvals propose ./bundle --metadata build=812 --webhook https://ci.example.com/hooks/hep
hep approvals update checkout-redesign --metadata build=813
```

`ignore ID` keeps a proposal out of your own review queue, also when it gets a new revision, and
`ignore ID --undo` brings it back. Only you are affected, and deciding on it ends the ignore too. It
needs your sign-in: a workspace key is refused.

`projects` lists and manages the workspace's projects. A project has a display name, one slug and
any number of alias slugs; commands name a project by its slug or any alias. A repository
(`github.com/<owner>/<name>`) belongs to at most one project, and its proposals follow that project
unless they name another. `update --slug` keeps the old slug as an alias, `--repo` replaces the
project's repositories (`--no-repos` removes them all); `merge` moves the proposals, repositories and
slugs of one project into another; `delete` asks for confirmation at a terminal (`--yes` skips it and
is required without one), and slugs stay reserved after a delete. Changing projects needs a
personal key of a workspace owner or admin holding `approvals.write_projects` (`HEP_APPROVALS_API_KEY`
or one stored with `hep key store approvals`), or the console; a `hep login` session cannot change
projects (hepos Approvals refuses it with `recent_sign_in_required`).

### Hear the answer

In omp and Claude Code, `propose` notes which session proposed the change, in
`~/.local/state/hep/approvals/sessions` (or under `$XDG_STATE_HOME`). A subagent's proposal belongs to
the session a person talks to.

- **`hep approvals answers`** shows the comments and decisions that session hasn't read yet, on the
  revisions it submitted. Screenshots are saved to private files under `~/.local/state/hep/approvals/images`,
  and their paths are shown. Showing an answer marks it as read; so does a decision that `wait` or
  `status` shows. `hep approvals answers <id>` shows every answer on a proposal, in any terminal.
- **`hep approvals answers --wait`** asks until there is something to tell the session, then prints who
  answered which proposal, and never what they wrote. The hepos plugin runs it while omp or Claude Code
  is idle and starts the agent again with that note. A lost network or an ended sign-in only delays it.
  It asks every 5 seconds at first and every minute after an hour, for 14 days after the last
  submission. It tells of an answer once in each run of the harness, three times at most, until the
  session reads it.
  `--session <id>` names the session, and `--while <pid>` ends it with that process or when the process
  moves to another session. It exits 3 when the session proposed nothing, and 6 when another hep already
  waits for it.

hep removes these files 30 days after their last use. In other tools, use `wait`:

```sh
hep approvals wait checkout-redesign --revision <revision> --timeout 30m
```

`wait` ends at its timeout (exit 7) and hears decisions only, not comments.

For ordinary changes, `check` and `wait` exit 0 only for an approved current revision with
intact evidence whose covered paths are unchanged at the local `HEAD`: each path's tree entry
(mode and object) at
`HEAD` must be the one at the capture commit, and that one the tree the manifest recorded, as
Approvals' GitHub check binds an approval to content, and the capture must name every path the
repository's rule covers (the gate's `missing`). A changed or deleted covered path, a rule path
the capture misses, a revision that covers nothing, or a capture commit the clone does not hold
(fetch it) exits 9 (`stale_capture`) and names the paths. Exit 7 is still pending, 8 changes
requested, superseded, withdrawn or evidence lost. `check` and `wait` need a git work tree of
the revision's repository: its `origin`, or for `check --pr` the `--repository` given (a
fork's checkout); otherwise exit 6. These codes follow ADR 0001,
not the spec's 1/2/3 ([planning#138](https://github.com/hepdevorg/planning/issues/138)).

`hep approvals projects list` (the same as `hep approvals projects`) shows each project's name,
slug, aliases and repositories. `hep approvals capture --type` names the proposal type; `visual`,
the default, is the only one.
