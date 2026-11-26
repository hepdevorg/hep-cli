# ADR 0004: one install per omp profile

Status: proposed (2026-11-25). Sources: omp v19.2.1 `packages/utils/src/dirs.ts` (profile
directories and names), agnthub 0.11.0 `harness/omp.go` (`--extra omp.profile`), Pi 1.6.1.

## Context

omp keeps each profile's configuration in its own agent directory: the default profile in
`<root>/agent` (or `PI_CODING_AGENT_DIR`), a named one in `<root>/profiles/<name>/agent`, where
`<root>` is `~/.omp` (`PI_CONFIG_DIR` replaces `.omp`). `omp --profile <name>` or `OMP_PROFILE`
(else the legacy `PI_PROFILE`) picks one, and omp passes `OMP_PROFILE`, `PI_PROFILE` and
`PI_CODING_AGENT_DIR` down to what it runs. hep installed into the profile the environment
selected, so a person with several profiles got hepos in one of them, and an install from inside
a profile's session landed there; the manifest keyed the install by harness alone, so a second
profile's install replaced the first one's record. Pi has no profiles: `PI_PROFILE` is only omp's
legacy name for `OMP_PROFILE`, and Pi reads one agent directory.

## Decisions

1. **An install targets a harness and, for omp, one profile.** The manifest keys installs
   `<product>/<env>/<target>`, where the target is the harness ID, or `omp:<profile>` with
   `default` for the default profile; the record names the profile (`harness_profile`). Every
   other harness's target is its ID. The manifest's version moves to 4: one from an earlier hep is
   set aside (with the warning every version change gives), never read as profile-less omp
   installs.

2. **hep sees the profiles omp has.** The default profile, and every
   `<root>/profiles/<name>/agent` directory whose name omp accepts. An `--omp-profile` must be one
   of them: hep never creates a profile, so a typo cannot start one. The default profile's
   directory is `PI_CODING_AGENT_DIR` unless that is the directory of the profile `PI_PROFILE`
   names (omp passed both down from a named profile), as omp itself decides.

3. **Which profiles an install goes into.** `--omp-profile <name>` (repeatable) or
   `--omp-profile all`; else, with `--yes` or without a terminal, the profile omp runs with
   (`OMP_PROFILE`, else `PI_PROFILE`, else the default), so scripts keep installing where omp
   runs; else, in a terminal, every profile that already has the product (re-planned, so it stays
   current) and the ones the person ticks among those that do not. Each product asks on its own,
   as its harness picker does.

4. **Status and uninstall handle each profile.** `hep status` lists each omp profile's install as
   its own row (`omp (profile work)`; the default profile is plain `omp`), and `hep uninstall`
   removes from every profile unless `--omp-profile` names some (alone, it implies `--harness
   omp`).

5. **The Registry binds agnthub to the profile explicitly.** agnthub binds one omp profile per run,
   so hep runs `agnthub add` (and `remove`) once per omp profile with `--extra
   omp.profile=<profile>`, the other harnesses with the first run, never relying on the
   environment's `OMP_PROFILE`. Receipts name the target (`omp:<profile>`), and hep finds each
   profile's file in agnthub's lock by its directory (`<root>[/profiles/<name>]/agent/agents`).

6. **Pi keeps one install.** It has no profiles to choose from.

## Consequences

- Installs made before this change are no longer managed by hep (their manifest is set aside);
  `hep uninstall` cannot restore their files, and installing again starts fresh records.
- An omp profile whose configuration resolves to the same file as another's (a
  `PI_CODING_AGENT_DIR` pointing into a named profile) is refused as another install's settings,
  as two environments are.
- `hep install` asks for omp profiles once per product that installs into omp.
