# ADR 0012: one command per job

Status: accepted (2026-12-27, owner decision).

## Context

hep had pairs of commands that did nearly the same: `brain context` and `brain recall` sent one request, and `todo ready`,
`todo search` and `todo list` shared their filters. People and agents had to know which of them to pick. The owner wants
a smaller hep that does everything it did.

## Decisions

1. **Only commands that do the same job are merged.** What told them apart is an argument or a flag: `brain show PATH
   --raw`, `brain recall` without a query, `brain search --like`, `brain report --as used|dispute|resolve|support`,
   `brain waiting [ID] [--all]`, `brain scopes [PATH]`, `brain capture --from … --to …`, `brain capture --template`,
   `todo list [WORDS] [--ready]`, `publish ls [WORDS]` and `publish fetch SLUG/PATH`.

2. **One command goes, `publish open`, and no other operation.** The owner agreed to that one by name: it opened a
   Document's address in a browser, and `publish push` and `publish ls` (with `--state all` for unpublished ones)
   print that address. Every other command's requests, checks, permissions and exit codes stay.
   What people can do with hep, a product's console and its API stays the same, but for dreaming
   ([ADR 0011](0011-dreaming-in-the-console-only.md)).

3. **A clean cutover.** An old form is a usage error (exit 2) that asks nothing of hepos. There is no alias and no
   message that names the new form.

4. **A flag the chosen answer cannot take is refused, never left out.** `todo list WORDS --mine` or `publish ls WORDS
   --state all` exits 2: the API behind a search has no such filter, and a wider result must not pass for a narrow one.

5. **Different kinds, with different flags or sources, keep commands of their own,** also where they share code. The
   owner decided it twice:
   - `hep skills` and `hep subagent`: a subagent is not a skill, and the flags and sources of the two differ.
     `hep registry publish` stays too, since a snapshot is a whole repository, which can hold both.
   - `hep brain import obsidian`, `repo` and `adr`: a vault, a repository's Markdown and decision records. The command
     names the kind, so hep never guesses what a source is.

## Consequences

- The hepos plugin and skills that name an old form change with this release.
