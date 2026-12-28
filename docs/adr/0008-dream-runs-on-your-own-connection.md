# ADR 0008: dream runs on your own connection

Status: superseded 2026-12-27 by [ADR 0011](0011-dreaming-in-the-console-only.md): dreaming is in the Brain
console only, and the commands below no longer exist. Proposed 2026-12-21. Sources: the run grants spec
([planning#425](https://github.com/hepdevorg/planning/issues/425), `products/org/run-grants/spec.md`
sections "Owner decisions", "CLI" and "Security model"), accounts ADR 0024 (run grants), brains
ADR 0004 (manual dream runs paid under a run grant) and hepg ADR 0031 (product calls under a run
grant).

## Context

An owner or admin may let one Brain dream run spend on one of their own personal Gateway
connections, for one model, up to a run cap. The consent is a run grant: an Accounts record the
person creates from their own interactive credential, with a sign-in from the last 15 minutes.
Brain's worker then spends under it, and Gateway enforces it. Whoever can create a grant can
spend somebody's money, so the client that creates one decides how hard it is for an agent or a
key to do it unnoticed.

## Decisions

1. **`hep brain dream-run` keeps one name for both payers.** `--stdin` stays the workspace-model
   run, unchanged. `--scope` with `--connection`, `--model`, `--max-calls` and
   `--max-output-tokens` (any of them may be left out and chosen interactively) is a run on the
   caller's own connection. Mixing both forms is a usage error.

2. **Every personal run needs a person at a terminal, every time.** hep refuses before any request
   without an interactive stdin and stderr, with a scoped key (`HEP_BRAIN_API_KEY` or a stored
   one), or with `--yes`. It shows the summary the UX contract fixes (scope and what it reads,
   connection and who the provider bills, model, cap, the hepos request fee per call and its
   maximum, suggestions only, the 30-minute first-use window and the 24-hour lifetime) and
   accepts only the typed word `start`. Nothing is remembered between runs. This is the CLI half
   of the spec's residual risk R2: an agent driving the person's own terminal can still type
   `start`; the fresh sign-in and the terminal requirement narrow it.

3. **Unknown is never free.** The launch is blocked while Gateway's BYOK plan has no single request
   fee, while the workspace has charges of unknown amount (Gateway then refuses every call, even
   at a $0 fee), when a non-zero fee meets exhausted workspace credits, and for a connection
   Gateway does not mark `run_grant_eligible` (a listing without the field is ineligible). Only
   models Gateway marks `run_grant_available` are offered or accepted with `--model`.

   Where a connection's `output_limit_enforced` is false or absent (a ChatGPT plan on QA, or an
   older Gateway), the token cap is never presented as a limit on a call: hep says, at the choice,
   in the summary and right before the typed confirmation, that one call can use more and Brain
   starts no call after it. For a ChatGPT plan or Claude subscription the payer line names the
   plan's allowance, not provider credits.

4. **hep never repeats a spending step.** The operation is `brain.dream:<scope id>:<operation
   id>` with a fresh UUIDv7, the grant's first-use window is always 1800 seconds. The Brain token
   is minted before the grant exists, so a sign-in failure leaves no grant. A 428 from Accounts
   tells the person to run `hep login --replace` and the command again. A refusal of `dream-run`
   with a reason (a 4xx with a code) revokes the grant just created; `queued: false` is a replayed
   operation whose run is queued, so its grant stays. `pilot_stopped` (a 503) is refused before
   anything is queued, so the run certainly hasn't started and hep revokes its grant at once, for
   both kinds of run (owner decision; at first the grant was left to lapse). Every other answer,
   or none, is an unknown outcome (a Brain 503 can follow a commit): hep lists the person's own
   grants for that exact operation and reports their state; neither request is sent again and
   nothing is revoked.

5. **Grants use Accounts' own audience.** Create, list and revoke send the sign-in's
   `hepaccount-api` token for the pinned workspace; a product token (such as `brains-api`) is
   refused by Accounts, so no product server that receives person tokens can create a grant.
   Gateway reads (connections, models, BYOK plan, credits) use the `hepg-byok` token, which hep's
   client may hold; it never holds `hepg-control`.

6. **Stopping keeps what was paid for; withdrawing is its own choice.** `hep brain dream-stop RUN
   --scope SCOPE` finds the run in the scope's history by `run_id` or `operation_id`, and otherwise
   by the `grant_id` of the person's own grant for that operation, and requires that it is a
   personal run started by the signed-in person. It confirms (or `--yes`) and sends Brain's
   `POST /v1/dream-stop` (brains#86): no further call, and a call already sent finishes and
   publishes unless something changed meanwhile. `--withdraw` revokes the run's grant instead, so
   Brain publishes nothing more. hep never withdraws unasked: when Brain can't stop the run (a Brain
   from before `dream-stop`, a stopped Brain, or a run only the grant knows), hep says nothing was
   stopped and offers withdrawing in a terminal, or exits 6 naming `--withdraw` in a script. A run
   that already ended is reported as such. Keys cannot stop runs. `hep brain api` allows
   `POST /v1/dream-stop` and no run grant route. (Amended for brains#86; at first, stopping was
   revoking.)

7. **A run is named by its operation ID until Brain starts it.** Brain gives a claimed run its own
   `run_id`, so `dream-run` reports `operation_id`, and the commands it prints name the
   environment (`--env`), so a QA run is never stopped against production.

8. **A run with a level takes the estimate's cap through the same grant.** `dream-run --level`
   (brains#86) reads `dream-estimate` for the chosen scope and model and `dream-queue`, shows the
   plan's calls, tokens and what it doesn't compare in the summary, and asks Accounts for the
   plan's `max_calls` (at most 32) and `max_output_tokens`; the flags can only lower them. It
   starts nothing without the typed `start` and the grant, like any run on your own connection.
   The reads (`dream-queue`, `dream-estimate`, `dream-series`) spend nothing and print what a
   plan or run left uncompared in words; their `--json` is Brain's answer.

## Consequences

- `pkg/accounts` gains the person run grant routes and `pkg/byok` the eligibility-aware connection
  listing, model listing, BYOK plan fee and credits reads, mirroring the products' published shapes.
- `hep brain dream-history` keeps returning Brain's JSON answer, now with the run grant fields,
  like every other `hep brain` command; scripts page it with `--before "$next"`.
