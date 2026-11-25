package cli

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// registryAction is one picked entry and the harnesses it goes into.
type registryAction struct {
	registry.Entry
	// Source is the Registry's git URL of the entry's repository.
	Source    string
	Harnesses []string
	// Current is whether every harness already has it, verified, at this
	// commit.
	Current bool
}

// tool is the action's pinned tool.
func (a registryAction) tool(tools registry.Tools) string {
	if a.Kind == registry.KindAgent {
		return tools.Agnthub
	}

	return tools.Skills
}

// is reports whether p is the action's package for harness.
func (a registryAction) is(p gateway.Package, harness string) bool {
	return p.Kind == a.Kind && p.Name == a.Name && p.Source == a.Source && p.Harness == harness
}

// registryActions pairs each picked entry with the selected harnesses its
// tool installs into, noting the ones already installed at that commit.
func (r *gatewayRun) registryActions(picked []registry.Entry, selected []gateway.Detected) (
	[]registryAction, error,
) {
	install, err := r.registryInstall()
	if err != nil {
		return nil, err
	}

	var recorded []gateway.Package
	if install != nil {
		recorded = install.Packages
	}

	actions := make([]registryAction, 0, len(picked))

	for _, e := range picked {
		source, ok := registry.GitURL(r.profile.RegistryGit, e.Source)
		if !ok {
			return nil, exit.New(exit.Blocked, fmt.Sprintf("%s %s comes from a source hep cannot fetch through "+
				"the Registry (%q)", e.Kind, e.Name, e.Source))
		}

		action := registryAction{Entry: e, Source: source, Current: true}

		for _, d := range selected {
			if !registry.Supports(e.Kind, d.ID) {
				continue
			}

			action.Harnesses = append(action.Harnesses, d.ID)
			action.Current = action.Current && slices.ContainsFunc(recorded, func(p gateway.Package) bool {
				return action.is(p, d.ID) && p.Commit == e.Commit && !p.Pending
			})
		}

		if len(action.Harnesses) > 0 {
			actions = append(actions, action)
		}
	}

	return actions, nil
}

// registryConflicts refuses to install a name the tools' locks already
// have from another source: agnthub would keep both, and the skills CLI
// keys skills by name, so either would replace or shadow the other.
func (r *gatewayRun) registryConflicts(actions []registryAction) error {
	agents, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return err
	}

	skills, err := registry.ReadSkillLock(r.env.Source)
	if err != nil {
		return err
	}

	var conflicts []string

	for _, a := range actions {
		if a.Kind == registry.KindAgent {
			for _, locked := range agents.Agents {
				if locked.Agent == a.Name && locked.Key() != registry.AgentKey(a.Source, a.Name) {
					conflicts = append(conflicts, fmt.Sprintf("agent %s is installed from %s (agnthub's lock)",
						a.Name, locked.Source.Locator))
				}
			}

			continue
		}

		if entry, ok := skills[a.Name]; ok && entry.SourceURL != a.Source {
			conflicts = append(conflicts, fmt.Sprintf("skill %s is installed from %s (the skills CLI's lock)",
				a.Name, entry.SourceURL))
		}
	}

	if len(conflicts) > 0 {
		return exit.New(exit.Conflict, "hep installs these from the Registry only once you remove the ones from "+
			"other sources; nothing was changed:\n  "+strings.Join(conflicts, "\n  "))
	}

	return nil
}

// runInstallActions runs the pinned tools for each pending action. Each
// package is recorded as pending before its tool runs, then as installed
// only once hep verified the tool placed it; the agents and skills agnthub
// newly installed for an agent are recorded as its dependencies.
func (r *gatewayRun) runInstallActions(
	ctx context.Context,
	tools registry.Tools,
	key []byte,
	actions []registryAction,
) error {
	env, err := registry.Env(r.env.Source, r.profile.RegistryGit, key)
	if err != nil {
		return err
	}

	install, err := r.registryInstall()
	if err != nil {
		return err
	}

	packages := slices.Clone(install.Packages)
	record := func() error {
		return r.service.SetPackages(gateway.ProductRegistry, r.profile, gateway.RegistryTools.ID, packages)
	}

	for _, action := range actions {
		if action.Current {
			continue
		}

		var before *registry.AgnthubLock
		if action.Kind == registry.KindAgent {
			if before, err = registry.ReadAgnthubLock(r.env.Source); err != nil {
				return err
			}
		}

		for _, harness := range action.Harnesses {
			packages = slices.DeleteFunc(packages, func(p gateway.Package) bool { return action.is(p, harness) })
			packages = append(packages, gateway.Package{
				Kind: action.Kind, Name: action.Name, Harness: harness, Source: action.Source, Commit: action.Commit,
				Pending: true,
			})
		}

		if err = record(); err != nil {
			return err
		}

		args := registry.AddArgs(action.Kind, action.Source, action.Commit, action.Name, action.Harnesses)
		toolErr := r.runTool(ctx, action.tool(tools), args, env)

		var missing []string
		if packages, missing, err = r.verifyInstall(action, packages); err != nil {
			return err
		}

		if action.Kind == registry.KindAgent && toolErr == nil {
			after, err := registry.ReadAgnthubLock(r.env.Source)
			if err != nil {
				return err
			}

			packages = addDependencies(packages, before, after)
		}

		if err = record(); err != nil {
			return err
		}

		switch {
		case toolErr != nil:
			return fmt.Errorf("install %s %s: %w", action.Kind, action.Name, toolErr)
		case len(missing) > 0:
			return exit.New(exit.Failure, fmt.Sprintf("%s %s: the tool did not place it for %s; hep did not "+
				"record it there", action.Kind, action.Name, strings.Join(harnessNames(missing), ", ")))
		}
	}

	return nil
}

// verifyInstall checks, per harness, that the tool placed the action at
// its source and commit: verified packages lose Pending and gain their
// path; one with no trace is dropped, one with a trace stays pending so
// uninstall removes it. It returns the packages and the harnesses not
// verified.
func (r *gatewayRun) verifyInstall(action registryAction, packages []gateway.Package) (
	[]gateway.Package, []string, error,
) {
	agents, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return nil, nil, err
	}

	skills, err := registry.ReadSkillLock(r.env.Source)
	if err != nil {
		return nil, nil, err
	}

	var missing, untraced []string

	for _, harness := range action.Harnesses {
		i := slices.IndexFunc(packages, func(p gateway.Package) bool { return action.is(p, harness) })

		path, trace, err := r.placed(action.Kind, action.Name, action.Source, action.Commit, harness, agents, skills)
		if err != nil {
			return nil, nil, err
		}

		switch {
		case path != "":
			packages[i].Pending, packages[i].Path = false, path
		case trace:
			missing = append(missing, harness)
		default:
			missing = append(missing, harness)
			untraced = append(untraced, harness)
		}
	}

	return slices.DeleteFunc(packages, func(p gateway.Package) bool {
		return slices.ContainsFunc(untraced, func(harness string) bool { return action.is(p, harness) })
	}), missing, nil
}

// placed is where the tool's lock and the file system show name from
// source at commit installed for harness ("" when not), and whether
// anything of it is there at all.
func (r *gatewayRun) placed(
	kind, name, source, commit, harness string,
	agents *registry.AgnthubLock,
	skills map[string]registry.SkillLockEntry,
) (path string, trace bool, err error) {
	if kind == registry.KindAgent {
		locked := agents.Agent(registry.AgentKey(source, name))
		if locked == nil {
			return "", false, nil
		}

		artifact := locked.Artifact(registry.AgnthubHarness(harness))
		if artifact == nil {
			return "", false, nil
		}

		if locked.Source.Revision == commit && registry.Exists(artifact.Path) {
			return artifact.Path, true, nil
		}

		return "", true, nil
	}

	path, err = registry.SkillPath(r.env.Source, harness, name)
	if err != nil || !registry.Exists(path) {
		return "", false, err
	}

	if entry, ok := skills[name]; ok && entry.SourceURL == source && entry.Commit == commit {
		return path, true, nil
	}

	return "", true, nil
}

// addDependencies records the agents and skills agnthub newly installed
// (after, not before) as dependencies.
func addDependencies(packages []gateway.Package, before, after *registry.AgnthubLock) []gateway.Package {
	add := func(p gateway.Package) {
		if !slices.Contains(packages, p) {
			packages = append(packages, p)
		}
	}

	for _, locked := range after.Agents {
		if locked.Origin != "direct" && before.Agent(locked.Key()) == nil {
			add(gateway.Package{
				Kind: gateway.PackageDependency, Name: locked.Key(), Source: locked.Source.Locator,
				Commit: locked.Source.Revision,
			})
		}
	}

	for _, skill := range after.Skills {
		known := slices.ContainsFunc(before.Skills, func(s registry.LockedSkill) bool {
			return s.Skill == skill.Skill && s.Path == skill.Path
		})
		if skill.Mode == "installed" && !known {
			add(gateway.Package{
				Kind: gateway.PackageDependency, Name: skill.Skill, Source: skill.Source.Locator,
				Commit: skill.Source.Revision, Path: skill.Path,
			})
		}
	}

	return packages
}

// toolFailure is why a tool run failed, "" when it did not: a removal the
// tool refuses is reported and its record kept, not a reason to stop.
func toolFailure(err error) string {
	if err == nil {
		return ""
	}

	return err.Error()
}

// runTool runs a pinned tool in the home directory (user scope) with env,
// its output on stderr: stdout stays for hep's own result.
func (r *gatewayRun) runTool(ctx context.Context, tool string, args, env []string) error {
	_, err := r.toolCommand(ctx, tool, args, env, false)

	return err
}

// toolCommand runs a pinned tool; with capture its stdout is returned
// instead of shown.
func (r *gatewayRun) toolCommand(ctx context.Context, tool string, args, env []string, capture bool) (
	[]byte, error,
) {
	home, err := r.env.Source.Home()
	if err != nil {
		return nil, err
	}

	var stdout bytes.Buffer

	command := exec.CommandContext(ctx, tool, args...) //nolint:gosec // G204: a pinned tool with checked arguments.
	command.Env = env
	command.Dir = home
	command.Stdout, command.Stderr = r.errOut(), r.errOut()

	if capture {
		command.Stdout = &stdout
	}

	err = command.Run()

	return stdout.Bytes(), err
}

// printActions lists what the tools will do.
func (r *gatewayRun) printActions(actions []registryAction) {
	for _, a := range actions {
		if !a.Current {
			fmt.Fprintf(r.errOut(), "  %-12s install %s %s (%s)\n", strings.Join(harnessNames(a.Harnesses), ", "),
				a.Kind, a.Label(), shortCommit(a.Commit))
		}
	}
}

func harnessNames(ids []string) []string {
	names := make([]string, 0, len(ids))
	for _, id := range ids {
		names = append(names, harnessName(id))
	}

	return names
}

func shortCommit(commit string) string { return commit[:min(len(commit), 7)] }

type registryEntryReport struct {
	Kind      string   `json:"kind"`
	Name      string   `json:"name"`
	Source    string   `json:"source"`
	Commit    string   `json:"commit"`
	Command   []string `json:"command"`
	Harnesses []string `json:"harnesses"`
	Changed   bool     `json:"changed"`
}

type registryInstallReport struct {
	Env     string                `json:"env"`
	Product string                `json:"product"`
	Entries []registryEntryReport `json:"entries"`
	Config  harnessReport         `json:"config"`
	DryRun  bool                  `json:"dry_run"`
}

func (r *gatewayRun) printRegistryInstall(
	plan *gateway.InstallPlan,
	actions []registryAction,
	tools registry.Tools,
	dryRun bool,
) error {
	report := registryInstallReport{
		Env: r.profile.Name, Product: gateway.ProductRegistry, DryRun: dryRun, Entries: []registryEntryReport{},
	}

	for _, harness := range plan.Plans {
		report.Config = harnessReport{
			ID: harness.ID, Name: harness.Name, Files: harness.Files, Changed: len(harness.Changes) > 0,
			Kept: harness.Kept,
		}
	}

	for _, a := range actions {
		report.Entries = append(report.Entries, registryEntryReport{
			Kind: a.Kind, Name: a.Name, Source: a.Source, Commit: a.Commit, Harnesses: a.Harnesses, Changed: !a.Current,
			Command: append([]string{a.tool(tools)}, registry.AddArgs(a.Kind, a.Source, a.Commit, a.Name,
				a.Harnesses)...),
		})
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	w := r.out()

	if dryRun {
		for _, harness := range plan.Plans {
			for _, change := range harness.Changes {
				fmt.Fprint(w, gateway.Diff(change))
			}
		}

		for _, entry := range report.Entries {
			if entry.Changed {
				fmt.Fprintln(w, "would run: "+strings.Join(entry.Command, " "))
			}
		}

		if !plan.Changed() && !slices.ContainsFunc(report.Entries, func(e registryEntryReport) bool {
			return e.Changed
		}) {
			fmt.Fprintln(w, "Nothing to change.")
		}

		return nil
	}

	fmt.Fprintf(w, "%s:\n", registryName)

	for _, a := range actions {
		status := "up to date"
		if !a.Current {
			status = "installed"
		}

		fmt.Fprintf(w, "  %s %s (%s): %s in %s\n", a.Kind, a.Label(), shortCommit(a.Commit), status,
			strings.Join(harnessNames(a.Harnesses), ", "))
	}

	for _, file := range report.Config.Files {
		fmt.Fprintf(w, "  agnthub's skill installer is the pinned skills CLI (%s)\n", r.home(file))
	}

	fmt.Fprintln(w, "Start a new session in each harness to use them.")

	return nil
}

// ---------------------------------------------------------------- uninstall

// registryRemoval is one entry removed from some harnesses.
type registryRemoval struct {
	gateway.Package
	Harnesses []string
}

// is reports whether p is the removal's package for harness.
func (removal registryRemoval) is(p gateway.Package, harness string) bool {
	return p.Kind == removal.Kind && p.Name == removal.Name && p.Source == removal.Source && p.Harness == harness
}

func (removal registryRemoval) command(tools registry.Tools) []string {
	tool := tools.Skills
	if removal.Kind == registry.KindAgent {
		tool = tools.Agnthub
	}

	return append([]string{tool}, registry.RemoveArgs(removal.Kind, removal.Source, removal.Name,
		removal.Harnesses)...)
}

// registryRemovals groups the agents and skills on the named harnesses
// (every one when names is empty) by entry; dependencies are cleaned up
// after the agents.
func registryRemovals(packages []gateway.Package, names []string) []registryRemoval {
	var removals []registryRemoval

	for _, p := range packages {
		if p.Kind == gateway.PackageDependency || len(names) > 0 && !slices.Contains(names, p.Harness) {
			continue
		}

		i := slices.IndexFunc(removals, func(removal registryRemoval) bool { return removal.is(p, p.Harness) })
		if i < 0 {
			removals = append(removals, registryRemoval{Package: p})
			i = len(removals) - 1
		}

		removals[i].Harnesses = append(removals[i].Harnesses, p.Harness)
	}

	return removals
}

// dependencyNames are the dependencies' names for agnthub, once each.
func dependencyNames(packages []gateway.Package) []string {
	var names []string

	for _, p := range packages {
		if p.Kind == gateway.PackageDependency && !slices.Contains(names, p.Name) {
			names = append(names, p.Name)
		}
	}

	return names
}

// registryUninstall is what one uninstall did.
type registryUninstall struct {
	removed []registryEntryReport
	// kept are what stays installed and recorded, and why.
	kept []string
	// leftDependencies are dependencies agnthub kept (reused, still
	// required or changed) that hep no longer tracks.
	leftDependencies []string
	restored         bool
}

func (r *gatewayRun) uninstallRegistry(ctx context.Context, names []string, dryRun, yes, force bool) error {
	install, err := r.registryInstall()
	if err != nil {
		return err
	}

	if install == nil {
		if len(names) > 0 {
			return exit.New(exit.NotFound, registryName+" is not installed for --env "+r.profile.Name)
		}

		return r.printRegistryUninstall(&registryUninstall{}, true, dryRun)
	}

	for _, name := range names {
		if !slices.ContainsFunc(install.Packages, func(p gateway.Package) bool { return p.Harness == name }) {
			return exit.New(exit.NotFound, harnessName(name)+" has nothing from "+registryName+" for --env "+
				r.profile.Name)
		}
	}

	removals := registryRemovals(install.Packages, names)
	removesAgents := slices.ContainsFunc(removals, func(removal registryRemoval) bool {
		return removal.Kind == registry.KindAgent
	})
	removesSkills := slices.ContainsFunc(removals, func(removal registryRemoval) bool {
		return removal.Kind == registry.KindSkill
	})
	cleans := removesAgents && len(dependencyNames(install.Packages)) > 0

	box, err := r.toolbox()
	if err != nil {
		return err
	}

	if dryRun {
		return r.printRegistryDryUninstall(install, removals, box.Paths(), cleans, len(names) == 0, force)
	}

	if len(removals) > 0 && r.interactive() && !yes {
		for _, removal := range removals {
			fmt.Fprintf(r.errOut(), "  %-12s remove  %s %s\n", strings.Join(harnessNames(removal.Harnesses), ", "),
				removal.Kind, removal.Name)
		}

		ok, err := r.confirm("Remove these?")
		if err != nil {
			return err
		}

		if !ok {
			return exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	if removesSkills {
		if err = box.Preflight(ctx); err != nil {
			return err
		}
	}

	tools, err := box.Ensure(ctx, removesAgents || cleans, removesSkills)
	if err != nil {
		return err
	}

	// No key: removing reads nothing from the Registry.
	env, err := registry.Env(r.env.Source, r.profile.RegistryGit, nil)
	if err != nil {
		return err
	}

	result := &registryUninstall{}
	left := slices.Clone(install.Packages)

	for _, removal := range removals {
		gone, kept, err := r.removeEntry(ctx, tools, env, removal, left)
		if err != nil {
			return err
		}

		left = slices.DeleteFunc(left, func(p gateway.Package) bool {
			return slices.ContainsFunc(gone, func(harness string) bool { return removal.is(p, harness) })
		})

		result.kept = append(result.kept, kept...)

		if len(gone) > 0 {
			result.removed = append(result.removed, registryEntryReport{
				Kind: removal.Kind, Name: removal.Name, Source: removal.Source, Commit: removal.Commit,
				Harnesses: gone, Changed: true, Command: removal.command(tools),
			})
		}

		if err = r.service.SetPackages(gateway.ProductRegistry, r.profile, gateway.RegistryTools.ID,
			left); err != nil {
			return err
		}
	}

	if cleans {
		if left, err = r.cleanDependencies(ctx, tools, env, left, result); err != nil {
			return err
		}

		if err = r.service.SetPackages(gateway.ProductRegistry, r.profile, gateway.RegistryTools.ID,
			left); err != nil {
			return err
		}
	}

	if len(left) == 0 {
		plan, err := r.service.PlanUninstall(gateway.ProductRegistry, r.profile, nil, force)
		if err != nil {
			return err
		}

		if err = r.service.ApplyUninstall(plan); err != nil {
			return err
		}

		r.printKept(plan.Plans)

		result.restored = true
	}

	if err = r.printRegistryUninstall(result, false, false); err != nil {
		return err
	}

	if len(result.kept) > 0 {
		return exit.New(exit.Blocked, "hep left these installed and still records them:\n  "+
			strings.Join(result.kept, "\n  "))
	}

	return nil
}

// removeEntry removes one entry from its harnesses while the tool's lock
// still records it from the source and commit hep installed, and returns
// the harnesses it is gone from (verified) and why the others keep it.
func (r *gatewayRun) removeEntry(
	ctx context.Context,
	tools registry.Tools,
	env []string,
	removal registryRemoval,
	left []gateway.Package,
) (gone, kept []string, err error) {
	if removal.Kind == registry.KindAgent {
		return r.removeAgent(ctx, tools, env, removal, left)
	}

	return r.removeSkill(ctx, tools, env, removal, left)
}

func (r *gatewayRun) removeAgent(
	ctx context.Context,
	tools registry.Tools,
	env []string,
	removal registryRemoval,
	left []gateway.Package,
) (gone, kept []string, err error) {
	lock, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return nil, nil, err
	}

	key := registry.AgentKey(removal.Source, removal.Name)
	locked := lock.Agent(key)
	label := "agent " + removal.Name + " in "

	if locked != nil && locked.Source.Revision != removal.Commit {
		return nil, []string{label + strings.Join(harnessNames(removal.Harnesses), ", ") + ": agnthub's lock has " +
			"it at another commit than hep installed (" + shortCommit(locked.Source.Revision) + ")"}, nil
	}

	paths := map[string]string{}

	var present []string

	for _, harness := range removal.Harnesses {
		i := slices.IndexFunc(left, func(p gateway.Package) bool { return removal.is(p, harness) })
		paths[harness] = left[i].Path

		if locked != nil {
			if artifact := locked.Artifact(registry.AgnthubHarness(harness)); artifact != nil {
				paths[harness] = artifact.Path
				present = append(present, harness)

				continue
			}
		}

		if paths[harness] == "" || !registry.Exists(paths[harness]) {
			gone = append(gone, harness)
		} else {
			kept = append(kept, label+harnessName(harness)+": agnthub no longer records "+paths[harness])
		}
	}

	if len(present) == 0 {
		return gone, kept, nil
	}

	args := registry.RemoveArgs(registry.KindAgent, removal.Source, removal.Name, present)
	if failure := toolFailure(r.runTool(ctx, tools.Agnthub, args, env)); failure != "" {
		return gone, append(kept, label+strings.Join(harnessNames(present), ", ")+": agnthub remove failed: "+
			failure), nil
	}

	if lock, err = registry.ReadAgnthubLock(r.env.Source); err != nil {
		return nil, nil, err
	}

	locked = lock.Agent(key)

	for _, harness := range present {
		recorded := locked != nil && locked.Artifact(registry.AgnthubHarness(harness)) != nil
		if !recorded && !registry.Exists(paths[harness]) {
			gone = append(gone, harness)
		} else {
			kept = append(kept, label+harnessName(harness)+": agnthub kept "+paths[harness]+
				" (changed since it was installed?)")
		}
	}

	return gone, kept, nil
}

func (r *gatewayRun) removeSkill(
	ctx context.Context,
	tools registry.Tools,
	env []string,
	removal registryRemoval,
	left []gateway.Package,
) (gone, kept []string, err error) {
	label := "skill " + removal.Name + " in "

	skillLock, err := registry.ReadSkillLock(r.env.Source)
	if err != nil {
		return nil, nil, err
	}

	paths := map[string]string{}
	for _, harness := range removal.Harnesses {
		if paths[harness], err = registry.SkillPath(r.env.Source, harness, removal.Name); err != nil {
			return nil, nil, err
		}
	}

	settle := func(harnesses []string) []string {
		var still []string

		for _, harness := range harnesses {
			if registry.Exists(paths[harness]) {
				still = append(still, harness)
			} else {
				gone = append(gone, harness)
			}
		}

		return still
	}

	entry, locked := skillLock[removal.Name]
	if !locked {
		for _, harness := range settle(removal.Harnesses) {
			kept = append(kept, label+harnessName(harness)+": the skills CLI no longer records "+paths[harness])
		}

		return gone, kept, nil
	}

	if entry.SourceURL != removal.Source || entry.Commit != removal.Commit {
		return nil, []string{label + strings.Join(harnessNames(removal.Harnesses), ", ") + ": the skills CLI's " +
			"lock has it from " + entry.SourceURL + " at " + shortCommit(entry.Commit) + ", not what hep installed"}, nil
	}

	agents := registry.SkillAgents(removal.Harnesses)
	if failure := toolFailure(r.runTool(ctx, tools.Skills, registry.RemoveSkillArgs(removal.Name, agents),
		env)); failure != "" {
		return nil, []string{label + strings.Join(harnessNames(removal.Harnesses), ", ") + ": skills remove " +
			"failed: " + failure}, nil
	}

	still := settle(removal.Harnesses)

	// Pi and Codex read the shared copy, which the skills CLI keeps while
	// any agent it detects could read it. It goes once hep's last record of
	// the skill goes and no agent with its own copy or link uses it.
	shared := slices.ContainsFunc(still, registry.SharesSkills)
	others := slices.ContainsFunc(left, func(p gateway.Package) bool {
		return p.Kind == removal.Kind && p.Name == removal.Name && !slices.Contains(removal.Harnesses, p.Harness)
	})

	if shared && !others {
		users, sharing, err := r.skillUsers(ctx, tools, env, removal.Name)
		if err != nil {
			return nil, nil, err
		}

		if len(users) > 0 {
			for _, harness := range still {
				kept = append(kept, label+harnessName(harness)+": the shared "+paths[harness]+" stays; "+
					strings.Join(users, ", ")+" use it")
			}

			return gone, kept, nil
		}

		agents = append(agents, sharing...)
		if failure := toolFailure(r.runTool(ctx, tools.Skills, registry.RemoveSkillArgs(removal.Name, agents),
			env)); failure != "" {
			return gone, append(kept, label+strings.Join(harnessNames(still), ", ")+": skills remove failed: "+
				failure), nil
		}

		still = settle(still)
	}

	for _, harness := range still {
		reason := ": the skills CLI kept " + paths[harness]
		if others && registry.SharesSkills(harness) {
			reason = ": the shared " + paths[harness] + " stays while hep's other installs of it use it"
		}

		kept = append(kept, label+harnessName(harness)+reason)
	}

	return gone, kept, nil
}

// skillUsers are the agents `skills list` shows using skill name that do
// not just read the shared copy, and the skills CLI IDs of those that do.
func (r *gatewayRun) skillUsers(ctx context.Context, tools registry.Tools, env []string, name string) (
	users, sharing []string, err error,
) {
	output, err := r.toolCommand(ctx, tools.Skills, []string{"list", "--global", "--json"}, env, true)
	if err != nil {
		return nil, nil, fmt.Errorf("skills list: %w", err)
	}

	var listed []struct {
		Name   string   `json:"name"`
		Agents []string `json:"agents"`
	}

	if err = sonic.Unmarshal(output, &listed); err != nil {
		return nil, nil, fmt.Errorf("skills list: %w", err)
	}

	for _, skill := range listed {
		if skill.Name != name {
			continue
		}

		for _, agent := range skill.Agents {
			if id, ok := registry.SharedSkillAgent(agent); ok {
				sharing = append(sharing, id)
			} else {
				users = append(users, agent)
			}
		}
	}

	return users, sharing, nil
}

// cleanDependencies asks agnthub to remove the dependencies hep's installs
// brought in, which it does only where it installed them, they are
// unchanged and no remaining agent requires them; the ones gone are no
// longer recorded, nor (once no agent of hep's is left) the ones agnthub
// kept.
func (r *gatewayRun) cleanDependencies(
	ctx context.Context,
	tools registry.Tools,
	env []string,
	left []gateway.Package,
	result *registryUninstall,
) ([]gateway.Package, error) {
	lock, err := registry.ReadAgnthubLock(r.env.Source)
	if err != nil {
		return nil, err
	}

	var present []string

	for _, name := range dependencyNames(left) {
		if dependencyLocked(lock, name) {
			present = append(present, name)
		}
	}

	if len(present) > 0 {
		if failure := toolFailure(r.runTool(ctx, tools.Agnthub, registry.CleanArgs(present), env)); failure != "" {
			result.kept = append(result.kept, "dependencies "+strings.Join(present, ", ")+": agnthub remove "+
				"--clean-dependencies failed: "+failure)

			return left, nil
		}

		if lock, err = registry.ReadAgnthubLock(r.env.Source); err != nil {
			return nil, err
		}
	}

	agentsLeft := slices.ContainsFunc(left, func(p gateway.Package) bool { return p.Kind == registry.KindAgent })

	return slices.DeleteFunc(left, func(p gateway.Package) bool {
		if p.Kind != gateway.PackageDependency {
			return false
		}

		if !dependencyLocked(lock, p.Name) {
			return true
		}

		if !agentsLeft && !slices.Contains(result.leftDependencies, p.Name) {
			result.leftDependencies = append(result.leftDependencies, p.Name)
		}

		return !agentsLeft
	}), nil
}

// dependencyLocked reports whether agnthub's lock still has the dependency
// name (an agent's key or a skill's name).
func dependencyLocked(lock *registry.AgnthubLock, name string) bool {
	return lock.Agent(name) != nil || slices.ContainsFunc(lock.Skills, func(s registry.LockedSkill) bool {
		return s.Skill == name
	})
}

type registryUninstallReport struct {
	Env     string                `json:"env"`
	Product string                `json:"product"`
	Removed []registryEntryReport `json:"removed"`
	// Kept stays installed and recorded; Dependencies are what agnthub
	// kept of the dependencies (reused, still required or changed).
	Kept         []string `json:"kept"`
	Dependencies []string `json:"dependencies_kept"`
	Restored     bool     `json:"restored"`
	DryRun       bool     `json:"dry_run"`
}

func (r *gatewayRun) printRegistryUninstall(result *registryUninstall, notInstalled, dryRun bool) error {
	report := registryUninstallReport{
		Env: r.profile.Name, Product: gateway.ProductRegistry, Removed: result.removed, Kept: result.kept,
		Dependencies: result.leftDependencies, Restored: result.restored, DryRun: dryRun,
	}

	if report.Removed == nil {
		report.Removed = []registryEntryReport{}
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	w := r.out()

	if notInstalled {
		fmt.Fprintln(w, registryName+" is not installed for --env "+r.profile.Name+".")

		return nil
	}

	for _, entry := range result.removed {
		fmt.Fprintf(w, "  %s %s removed from %s\n", entry.Kind, entry.Name,
			strings.Join(harnessNames(entry.Harnesses), ", "))
	}

	if len(result.leftDependencies) > 0 {
		fmt.Fprintf(w, "  agnthub kept dependencies others use or you changed: %s\n",
			strings.Join(result.leftDependencies, ", "))
	}

	if result.restored {
		fmt.Fprintln(w, "  agnthub's configuration restored")
	}

	return nil
}

// printRegistryDryUninstall shows the tool commands an uninstall runs and,
// when it removes everything, the configuration it then restores.
func (r *gatewayRun) printRegistryDryUninstall(
	install *gateway.Install,
	removals []registryRemoval,
	tools registry.Tools,
	cleans, everything, force bool,
) error {
	commands := make([][]string, 0, len(removals)+1)
	for _, removal := range removals {
		commands = append(commands, removal.command(tools))
	}

	if cleans {
		commands = append(commands, append([]string{tools.Agnthub},
			registry.CleanArgs(dependencyNames(install.Packages))...))
	}

	var plan *gateway.UninstallPlan

	if everything {
		var err error
		if plan, err = r.service.PlanUninstall(gateway.ProductRegistry, r.profile, nil, force); err != nil {
			return err
		}
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, map[string]any{
			"env": r.profile.Name, "product": gateway.ProductRegistry, "dry_run": true, "commands": commands,
			"restores_config": plan != nil && plan.Changed(),
		})
	}

	w := r.out()

	if plan != nil {
		for _, harness := range plan.Plans {
			for _, change := range harness.Changes {
				fmt.Fprint(w, gateway.Diff(change))
			}
		}
	}

	for _, command := range commands {
		fmt.Fprintln(w, "would run: "+strings.Join(command, " "))
	}

	return nil
}
