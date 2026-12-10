# Repository rules

## Local verification before completing a PR

- **Merge gate:** `make gate-fast` (fmt-check, lint, unit tests, ts-check, ts-test) at the PR
  head, from the PR's worktree, is the merge evidence (owner decisions 2026-12-09 and
  2026-12-10, planning `products/org/decisions.md`: a fast gate per PR, each test in one tier).
  hep-cli has no containers, so it never runs under `with-test-lock`. Until hep-cli has a CI
  workflow on the runners, the local run is the evidence.
- **Release gate:** `make gate-release` adds the race detector and the reproducible-release
  check. It runs before every release (`make release`), and before a merge only when the owner
  asks for it on a risky PR.
- A failing or unrunnable suite blocks completion. Fix the cause; do not skip, narrow or retry
  a suite to make it pass. Record the commands and results in the PR description's
  verification section.

## Verifiable changes

Every change MUST be verifiable before it merges. The local checks above are necessary; they
are not the whole proof.

- The PR description states the behavior the change adds, fixes or keeps, and the evidence for
  it at the PR head: exact commands, fixtures or terminal steps, with their observed results. A
  reviewer must be able to reproduce the evidence from the PR alone.
- Evidence is a check that fails without the change and passes with it: a test, a gate step or
  a harness fixture. Write the test first and see it fail. Where no automated seam exists, add
  one; if that is impossible, record the manual procedure, its observed result and why it
  cannot be automated. "It compiles" and "it looks right" are not evidence.
- Changes to what `hep gateway` writes into a coding harness MUST keep the
  [harness fixtures](https://github.com/hepdevorg/hepg/blob/main/harness-fixtures/README.md)
  passing against QA before an internal QA build is handed out; a change that alters what a
  fixture observes updates the fixture in a companion hepg PR.
- A change that cannot be verified does not merge: split it or add the missing seam first.
  Reviewers MUST reject a PR whose evidence is missing or cannot be reproduced.

## Releases

- Internal QA builds (`v0.x.y-qa.N`) are built on the owner's machine with
  `make release VERSION=…` from a merged `main` commit, after `make reproducible` passes for the
  same version. Publish every file in `.local/dist/VERSION`: the binaries, the omp Chat
  extension modules and `SHA256SUMS`. The public first release waits for hep-cli#8.
