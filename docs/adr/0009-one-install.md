# ADR 0009: one `hep install`

Status: accepted (2026-12-24); amended 2026-12-27 (§10: `hep subagent` is part of `hep skills`,
[ADR 0012](0012-one-command-per-job.md)). Amends [ADR 0003](0003-one-sign-in-for-every-product.md),
[ADR 0004](0004-install-per-omp-profile.md) and
[ADR 0006](0006-hep-cli-owns-harness-configuration.md), which name commands this one replaces. Sources:
[hepdevorg/hep-plugins](https://github.com/hepdevorg/hep-plugins).

## Context

hep installed each product apart: `hep install gateway`, `hepm`, `registry` and `brain`, each with its own
questions, flags and uninstall. A person had to know hepos's products to set up one coding tool, and answered up to
four lists for it. The hepos plugin by then brought hepos MCP Gateway and hepos's skills to eight tools, signed in by
the tool itself, so hep's own stdio server and its copies of those skills were second copies of the same thing.

## Decisions

1. **`hep install` sets up each tool with everything it can take:** the workspace's models where the tool takes
   them, then the hepos plugin with the tool's own commands. There is no product question. `hep uninstall` takes
   everything back. Neither takes an argument; an old spelling such as `hep install gateway` exits 2 and changes
   nothing, so it can never start the full install.

2. **Nothing twice.** hepm and hepos's own skills come only from the plugin. Where the plugin is, hep removes by its
   receipts the stdio server and the skills it installed before. It never removes what it has no receipt for; it
   names it. `hep mcp serve` stays for configurations that still run it.

3. **A tool's state is what a run would change, never the version of hep that wrote it.** `new`, `update` and
   `up to date` come from planning the models and reading the tool's plugin records. `hep status` uses the same rule. A state
   hep cannot read is never taken for an absent plugin.

4. **The person's choice of tools is remembered.** Rows left unticked go into `choices.json` next to the install manifest,
   per environment, with its writer and lock. Leaving a tool out never uninstalls it. The choices are stored once the
   person agreed, so a cancelled run changes nothing.

5. **One question, then one tool after another.** A tool that fails does not stop the others. hep exits with the first failure's
   code after a summary that names the failure and the command to run. With `--json` the report is then on
   stdout and the error on stderr.

6. **Only a person widens permissions.** Claude Code gets the rules to read Brain without asking after a yes in a terminal.
   No flag of `hep install` turns them on. The hepos panel has a narrow hidden command, `hep brain reads allow|ask`. An
   `ask` is remembered in `choices.json`, so `hep install` does not offer the rules again until `allow`.
   The one-hour prompt cache is offered the same way, and only while the person's own Claude plan pays: it changes what
   that plan is used for. The setting is the person's once they change it, so it needs no remembered choice.

7. **Installs are recorded apart, as before.** The plugin hep installed is a record of its own
   (`plugin/<env>/<target>`), without files; an earlier hep recorded Claude Code's with its Gateway install. It is recorded
   once it is there, also when the tool's command failed, and forgotten once it is gone. The record
   also says whether hep added the hepos marketplace; the last environment out removes that. So
   hep never removes a plugin it did not install, and `hep status --json` keeps its keys.

8. **Refreshing the models is `hep gateway refresh`.** It never installs anything.

9. **`--no-plugin` sets up the models alone.** The hepos panel runs inside a plugin hep may not see (a checkout, a
   session's own directory), so hep must not judge or install one from there.

10. **Approved skills and agents are not part of it.** A person adds them by name or from a list with `hep skills` and
    `hep subagent`; `hep uninstall` removes them with the rest.

11. **Running it again repairs and never switches.** Without `--auth`, `--make-default` or `--scope` each tool keeps what its
    record says; only a given flag changes it. One run can mix tools that sign in and tools with a key.

## Considered options

- **Keep the product commands as aliases.** Rejected: two ways to do one thing, and an old command that sets up one
  product would have to start doing more.
- **Merge the records into one per tool.** Rejected: the plugin and `hep doctor` read the present ones, and installs of an
  earlier hep must stay removable.
- **Turn the Brain rules on with `--yes`.** Rejected: an agent can pass a flag.

## Consequences

- The first install starts the tools' plugin commands, which clone a repository: hep allows each three minutes, outside its lock.
- hep and the hepos plugin that calls `hep gateway refresh` and `hep install --no-plugin` are released together.
