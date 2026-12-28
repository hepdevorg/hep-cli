# ADR 0012: one command per job

Status: accepted (2026-12-27, owner decision). Amends [ADR 0003](0003-one-sign-in-for-every-product.md) and
[ADR 0009](0009-one-install.md) decision 10, which name `hep subagent`.

## Context

hep had pairs of commands that did nearly the same: `brain context` and `brain recall` sent one request, `todo ready`,
`todo search` and `todo list` shared their filters, and `skills` and `subagent` ran the same code. People and agents had
to know which of them to pick. The owner wants a smaller hep that does everything it did.

## Decisions

1. **Commands that do one job are one command.** What told them apart is an argument or a flag: `skills … --subagent
   NAME`, `skills publish`, `brain show PATH --raw`, `brain recall` without a query, `brain search --like`, `brain
   report --as used|dispute|resolve|support`, `brain waiting [ID] [--all]`, `brain scopes [PATH]`, `brain import
   SOURCE [--as …]`, `brain capture --from … --to …`, `brain capture --template`, `todo list [WORDS] [--ready]`,
   `publish ls [WORDS]` and `publish fetch SLUG/PATH`.

2. **One command goes, `publish open`, and no other operation.** The owner agreed to that one by name: it opened a
   Document's address in a browser, and `publish push` and `publish ls` (with `--state all` for unpublished ones)
   print that address. Every other command's requests, checks, permissions and exit codes stay.
   What people can do with hep, a product's console and its API stays the same, but for dreaming
   ([ADR 0011](0011-dreaming-in-the-console-only.md)).

3. **A clean cutover.** An old form is a usage error (exit 2) that asks nothing of hepos. There is no alias and no
   message that names the new form.

4. **A flag the chosen answer cannot take is refused, never left out.** `todo list WORDS --mine` or `publish ls WORDS
   --state all` exits 2: the API behind a search has no such filter, and a wider result must not pass for a narrow one.

5. **hep looks, and asks where two fit.** `brain import` tells a vault from a repository by its files, and says what it
   took the source for. Where two kinds fit, it exits 2 and asks for `--as`. A directory below a Git checkout is such a
   case: taken for a vault, its uncommitted files would go to a shared scope unasked.

6. **`--agent` names a tool, `--subagent` an agent.** One run changes skills or subagents, so its report has one kind.
   The list and the picker show both.

## Consequences

- `hep skills list --json` has no `kind` of its own; each entry has one, `skill` or `agent`.
- `hep skills update` without a name still means the skills; `--subagent all` means every subagent.
- Lock files and receipts keep their format, so what an older hep installed is updated and removed as before.
- The hepos plugin, skills and consoles that name an old form change with this release.
