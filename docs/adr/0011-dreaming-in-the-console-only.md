# ADR 0011: dreaming is in the Brain console only

Status: accepted (2026-12-27, owner decision). Supersedes
[ADR 0008](0008-dream-runs-on-your-own-connection.md).

## Context

What a person can do in a hepos console, they can normally do with hep and the product's API too. Dreaming had ten
`hep brain` commands: its policy, history, queue, estimates, runs, series, defaults, stopping and reviews. The owner
wants a smaller hep.

## Decision

Dreaming is an exception to that rule: people set it up, run, follow, stop and review it in the Brain console. hep has
no command for it, `hep brain api` accepts no dreaming operation, and hep creates, lists or withdraws no run grant.

`hep brain revert-preview --dream-run-id` stays. It inspects what undoing a run's changes would do to Brain entries
and touches neither the run nor its settings.

## Consequences

- A run belongs to Brain, not to the hep that started it. One started with an older hep goes on after the update, within
  the cap and lifetime of its permission.
- Scripts can no longer read or start dreaming with hep.
