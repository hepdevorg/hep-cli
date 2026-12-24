# ADR 0006: hep owns every harness configuration write

Status: accepted (2026-12-14). Sources: the
[hepos for Claude Code spec](https://github.com/hepdevorg/planning/blob/main/products/hep-plugin/spec.md),
[hepdevorg/hep-plugins](https://github.com/hepdevorg/hep-plugins).

## Context

The `hepos` Claude Code marketplace ships the `hep` and `hep-qa` plugins. A Claude Code plugin cannot
set `env`, `apiKeyHelper`, `ANTHROPIC_BASE_URL` or the model: those exist only in settings files, and
with no credential in them a fresh Claude Code opens its own login. Plugins can still run scripts
(hooks, skills), so a plugin could edit `~/.claude/settings.json` itself. `hep install` already writes
Claude Code's gateway settings and MCP servers, with a manifest, backups, symlink refusal and
`.claude.json.lock`, and does the same for omp, Codex, OpenCode and Pi.

## Decision

hep is the only writer of harness configuration. The Claude Code plugins never edit Claude Code's
settings or `.claude.json`. They install `hep` with `install.sh` when it is missing and call
`hep install --harness claude-code` (and `hep install gateway --harness claude-code --models-only`
for a model refresh). Model setup, plugin registration (`extraKnownMarketplaces`, `enabledPlugins`) and
the Brain prompt are features of `hep install`, so a CLI-first setup works before Claude Code has
ever been signed in.

## Considered options

- **Plugin scripts write the settings.** Rejected: a second writer of the same files, without hep's
  manifest, backups and lock, and each harness's plugin would duplicate it.
- **Split** (plugin for Claude Code-specific keys, hep for sign-in). Rejected: two writers again,
  and the CLI-first path would still need hep to know every key.

## Consequences

A permission rule is configuration too, so hep writes it, but only by name (`hep install brain`), after
showing it, and never over a person's own rule. A plain `hep install` widens no permission.

Every Claude Code feature the plugins need ships as a `hep` release first. The plugins depend on
`hep status --json` and `hep install` staying stable enough to call; when they change, the plugins
change in the same rollout.
