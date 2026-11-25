package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// registryName is hepos Registry's product name.
const registryName = "hepos Registry"

func registryProduct() product {
	return product{
		id:    gateway.ProductRegistry,
		name:  registryName,
		about: "your workspace's approved agents and skills, installed by pinned agnthub and skills",
		// From `hep install`, a run without picks skips the Registry.
		install: func(ctx context.Context, env *Env, cmd *cobra.Command, flags installFlags) error {
			return registryInstall(ctx, env, cmd, flags, false)
		},
		status:           registryStatus,
		installCommand:   registryInstallCommand,
		uninstallCommand: registryUninstallCommand,
	}
}

func newRegistryRun(env *Env, cmd *cobra.Command, envName string) (*gatewayRun, error) {
	return newProductRun(env, cmd, envName, gateway.ProductRegistry, registryName,
		func(profile gateway.Profile) string { return profile.RegistryConsole })
}

// toolbox is where hep installs and finds the pinned tools.
func (r *gatewayRun) toolbox() (*registry.Toolbox, error) {
	box, err := registry.NewToolbox(r.env.Source, r.errOut(), "hep/"+versionString())
	if err != nil {
		return nil, err
	}

	if hooks := r.env.Gateway; hooks != nil {
		if hooks.Agnthub != nil {
			box.Pin = *hooks.Agnthub
		}

		if hooks.HTTP != nil {
			box.HTTP = hooks.HTTP
		}
	}

	return box, nil
}

// registryAction is one picked entry and the harnesses it goes into.
type registryAction struct {
	registry.Entry
	// Source is the Registry's git URL of the entry's repository.
	Source    string
	Harnesses []string
	// Current is whether every harness already has it at this commit.
	Current bool
}

// tool is the action's pinned tool.
func (a registryAction) tool(tools registry.Tools) string {
	if a.Kind == registry.KindAgent {
		return tools.Agnthub
	}

	return tools.Skills
}

// ---------------------------------------------------------------- install

func registryInstallCommand(env *Env) *cobra.Command {
	var flags installFlags

	command := &cobra.Command{
		Use:   gateway.ProductRegistry,
		Short: "Install approved agents and skills from " + registryName + " into the harnesses you pick",
		Long: "Lists the agents and skills your workspace approved in " + registryName + " and installs the ones " +
			"you pick (or name with --agent and --skill) into each picked harness, at the approved commit, from " +
			"the Registry's git origin. Agents install through agnthub " + registry.Agnthub.Version + " (omp, " +
			"Claude Code, Codex, OpenCode) and skills through the skills CLI " + registry.SkillsVersion +
			" (Claude Code, Codex, OpenCode, Pi): hep downloads both pinned and integrity-checked into its data " +
			"directory (the skills CLI needs Node.js). Your hep-v1- key reaches the tools only through their " +
			"environment, never an argument or a file. hep points agnthub's skill installer at the pinned skills " +
			"CLI (backed up first, restored by `hep uninstall registry`).",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return registryInstall(cmd.Context(), env, cmd, flags, true)
		},
	}

	f := command.Flags()
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&flags.harnesses, "harness", nil,
		"Harnesses to install into (omp, claude-code, codex, opencode, pi); default: pick interactively")
	f.StringSliceVar(&flags.agents, "agent", nil, "Approved agents to install, by name; default: pick interactively")
	f.StringSliceVar(&flags.skills, "skill", nil, "Approved skills to install, by name; default: pick interactively")
	f.BoolVar(&flags.dryRun, "dry-run", false, "Print the changes and the tool commands, and change nothing")
	f.BoolVar(&flags.yes, "yes", false,
		"Do not ask for confirmation; without --harness, install into every supported harness on PATH")
	f.BoolVar(&flags.force, "force", false, "Overwrite managed values you changed since hep wrote them")
	f.BoolVar(&flags.keyStdin, "key-stdin", false, "Read the hep-v1- key from stdin")
	f.BoolVar(&flags.allowFile, "allow-file-storage", false,
		"Without an OS credential store, keep the key in a private mode-0600 file")

	return command
}

// errNothingPicked: hep never installs the whole catalogue.
const errNothingPicked = "name the agents and skills with --agent and --skill, or run in a terminal to pick " +
	"them; hep never installs the whole catalogue"

// registryInstall installs the picked entries. named is `hep install
// registry`; from `hep install` a run that cannot pick skips the Registry.
func registryInstall(ctx context.Context, env *Env, cmd *cobra.Command, flags installFlags, named bool) error {
	run, err := newRegistryRun(env, cmd, flags.envName)
	if err != nil {
		return err
	}

	if err = checkRegistryFlags(flags); err != nil {
		return err
	}

	picking := len(flags.agents)+len(flags.skills) == 0
	if picking && (flags.yes || !run.interactive()) {
		if !named {
			return exit.New(exit.OK, "skipped: "+errNothingPicked+" (hep install registry)")
		}

		return exit.New(exit.Usage, errNothingPicked)
	}

	// The key lists the catalogue, so it is read first.
	key, stored, err := run.gatewayKey(flags.keyStdin)
	if err != nil {
		return err
	}

	client := &registry.Client{
		HTTP: run.service.HTTP, API: run.profile.Registry, Console: run.profile.RegistryConsole,
		UserAgent: "hep/" + versionString(), Key: key,
	}

	picked, err := pickEntries(ctx, run, client, flags)
	if err != nil {
		return err
	}

	selected, err := registrySelectHarnesses(ctx, run, flags, picked)
	if err != nil {
		return err
	}

	box, err := run.toolbox()
	if err != nil {
		return err
	}

	if !flags.dryRun {
		unlock, err := run.service.Lock()
		if err != nil {
			return err
		}

		defer unlock()

		if !flags.keyStdin {
			if err = run.keyUnchanged(key, stored); err != nil {
				return err
			}
		}
	}

	plan, err := run.planRegistryTools(ctx, box, flags.force)
	if err != nil {
		return err
	}

	actions, err := run.registryActions(picked, selected)
	if err != nil {
		return err
	}

	if flags.dryRun {
		return run.printRegistryInstall(plan, actions, box.Paths(), true)
	}

	pending := slices.ContainsFunc(actions, func(a registryAction) bool { return !a.Current })

	if (plan.Changed() || pending) && run.interactive() && !flags.yes {
		run.printSummary(plan.Plans)
		run.printActions(actions, "install")

		ok, err := run.confirm("Install these?")
		if err != nil {
			return err
		}

		if !ok {
			return exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	if !stored {
		location, err := run.service.Store.Save(run.key.credential, key, flags.allowFile)
		if err != nil {
			return err
		}

		if location == credentials.InFile {
			fmt.Fprintln(run.errOut(), "hep: the key is in a private mode-0600 file (no OS credential store).")
		}
	}

	tools, err := box.Ensure(ctx, slices.ContainsFunc(actions, func(a registryAction) bool {
		return !a.Current && a.Kind == registry.KindAgent
	}))
	if err != nil {
		return err
	}

	if err = run.service.Apply(plan); err != nil {
		return err
	}

	run.printKept(plan.Plans)

	if err = run.runInstallActions(ctx, tools, key, actions); err != nil {
		return err
	}

	return run.printRegistryInstall(plan, actions, tools, false)
}

func checkRegistryFlags(flags installFlags) error {
	for _, name := range flags.harnesses {
		if _, ok := gateway.LookupHarness(strings.TrimSpace(name)); !ok {
			return exit.New(exit.Usage, "unknown harness; choose from omp, claude-code, codex, opencode, pi")
		}
	}

	for _, names := range [][]string{flags.agents, flags.skills} {
		for _, name := range names {
			if !registry.ValidName(strings.TrimSpace(name)) {
				// Not echoed: it may be a pasted key.
				return exit.New(exit.Usage, "--agent and --skill take agent and skill names")
			}
		}
	}

	return nil
}

// pickEntries resolves --agent and --skill against the approved catalogue,
// or asks.
func pickEntries(ctx context.Context, run *gatewayRun, client *registry.Client, flags installFlags) (
	[]registry.Entry, error,
) {
	if len(flags.agents)+len(flags.skills) == 0 {
		var all []registry.Entry

		for _, kind := range []string{registry.KindAgent, registry.KindSkill} {
			list, err := client.List(ctx, kind)
			if err != nil {
				return nil, err
			}

			all = append(all, list...)
		}

		if len(all) == 0 {
			return nil, exit.New(exit.NotFound, "your workspace has no approved agents or skills in "+registryName+
				" yet; approve some in "+run.profile.RegistryConsole)
		}

		return pickCatalog(run, all)
	}

	var picked []registry.Entry

	for _, want := range []struct {
		kind  string
		names []string
	}{{registry.KindAgent, flags.agents}, {registry.KindSkill, flags.skills}} {
		if len(want.names) == 0 {
			continue
		}

		list, err := client.List(ctx, want.kind)
		if err != nil {
			return nil, err
		}

		for _, name := range want.names {
			name = strings.TrimSpace(name)

			i := slices.IndexFunc(list, func(e registry.Entry) bool { return e.Name == name })
			if i < 0 {
				// The name is not echoed: it may be a pasted key.
				return nil, exit.New(exit.NotFound, fmt.Sprintf("--%s names no approved %s of your workspace; "+
					"run `hep install registry` in a terminal to see the approved ones", want.kind, want.kind))
			}

			if !slices.ContainsFunc(picked, func(e registry.Entry) bool { return e == list[i] }) {
				picked = append(picked, list[i])
			}
		}
	}

	return picked, nil
}

// pickCatalog is the interactive multi-select of the catalogue; nothing
// starts ticked.
func pickCatalog(run *gatewayRun, all []registry.Entry) ([]registry.Entry, error) {
	ticked := make([]bool, len(all))
	w := run.errOut()

	for {
		fmt.Fprintln(w, "Install these approved agents and skills:")

		for i, e := range all {
			box := "[ ]"
			if ticked[i] {
				box = "[x]"
			}

			line := fmt.Sprintf("  %d. %s %s %s", i+1, box, e.Kind, e.Name)
			if e.Description != "" {
				line += ": " + truncate(e.Description, 72)
			}

			fmt.Fprintln(w, line)
		}

		fmt.Fprint(w, "Type numbers to toggle (e.g. \"2 4\"), Enter to continue, q to cancel: ")

		line, err := run.env.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}

		answer := strings.TrimSpace(line)

		switch {
		case answer == "q" || (answer == "" && errors.Is(err, io.EOF) && line == ""):
			return nil, exit.New(exit.Usage, "cancelled; nothing was changed")
		case answer == "":
			var chosen []registry.Entry

			for i, e := range all {
				if ticked[i] {
					chosen = append(chosen, e)
				}
			}

			if len(chosen) > 0 {
				return chosen, nil
			}

			fmt.Fprintln(w, "Tick at least one agent or skill, or q to cancel.")

			continue
		}

		for field := range strings.FieldsSeq(strings.ReplaceAll(answer, ",", " ")) {
			n, convErr := strconv.Atoi(field)
			if convErr != nil || n < 1 || n > len(all) {
				fmt.Fprintln(w, "Numbers between 1 and", len(all), "only.")

				continue
			}

			ticked[n-1] = !ticked[n-1]
		}
	}
}

func truncate(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}

	return string(runes[:n-1]) + "…"
}

// registrySupported is whether the picked kinds' tools install into d.
func registrySupported(picked []registry.Entry) func(gateway.Detected) error {
	return func(d gateway.Detected) error {
		if !d.Found {
			return exit.New(exit.NotFound, d.Name+" ("+d.Binary+") is not on PATH")
		}

		for _, e := range picked {
			if registry.Supports(e.Kind, d.ID) {
				return nil
			}
		}

		return exit.New(exit.Blocked, fmt.Sprintf("%s takes none of the picked agents or skills (agents go into %s; "+
			"skills into %s)", d.Name, strings.Join(registry.SupportedHarnesses(registry.KindAgent), ", "),
			strings.Join(registry.SupportedHarnesses(registry.KindSkill), ", ")))
	}
}

// registrySelectHarnesses resolves --harness, or asks, or (with --yes)
// takes every harness on PATH a picked tool installs into.
func registrySelectHarnesses(
	ctx context.Context,
	run *gatewayRun,
	flags installFlags,
	picked []registry.Entry,
) ([]gateway.Detected, error) {
	detected := run.service.Detect(ctx)
	supports := registrySupported(picked)

	var selected []gateway.Detected

	switch {
	case len(flags.harnesses) > 0:
		for _, name := range flags.harnesses {
			harness, _ := gateway.LookupHarness(strings.TrimSpace(name))

			for _, d := range detected {
				if d.ID != harness.ID {
					continue
				}

				if err := supports(d); err != nil {
					return nil, err
				}

				if !slices.ContainsFunc(selected, func(s gateway.Detected) bool { return s.ID == d.ID }) {
					selected = append(selected, d)
				}
			}
		}
	case run.interactive() && !flags.yes:
		var err error
		if selected, err = pickHarnesses(run, "Install them into these harnesses:", detected, nil,
			supports); err != nil {
			return nil, err
		}
	default:
		for _, d := range detected {
			if supports(d) == nil {
				selected = append(selected, d)
			}
		}

		if len(selected) == 0 {
			return nil, exit.New(exit.NotFound, "no harness the picked agents and skills install into is on PATH")
		}
	}

	for _, kind := range []string{registry.KindAgent, registry.KindSkill} {
		if !slices.ContainsFunc(picked, func(e registry.Entry) bool { return e.Kind == kind }) {
			continue
		}

		if !slices.ContainsFunc(selected, func(d gateway.Detected) bool { return registry.Supports(kind, d.ID) }) {
			return nil, exit.New(exit.Usage, fmt.Sprintf("none of the picked harnesses takes %ss; pick one of %s",
				kind, strings.Join(registry.SupportedHarnesses(kind), ", ")))
		}
	}

	return selected, nil
}

// planRegistryTools plans agnthub's configuration: its skill installer is
// the pinned skills CLI.
func (r *gatewayRun) planRegistryTools(ctx context.Context, box *registry.Toolbox, force bool) (
	*gateway.InstallPlan, error,
) {
	skills := box.Paths().Skills

	return r.service.PlanInstall(ctx, gateway.InstallRequest{
		Profile: r.profile, Auth: gateway.AuthKey, Harnesses: []gateway.Detected{gateway.RegistryTools},
		Force: force, Product: gateway.ProductRegistry,
		Items: func(in gateway.PlanInput, _ gateway.Detected) ([]gateway.Item, error) {
			return gateway.PlanAgnthubSkillInstaller(in, skills)
		},
	})
}

// registryInstall is the Registry's install record for the run's
// environment, or nil.
func (r *gatewayRun) registryInstall() (*gateway.Install, error) {
	installs, err := r.service.Installed(gateway.ProductRegistry, r.profile)
	if err != nil || len(installs) == 0 {
		return nil, err
	}

	return installs[0], nil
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
			action.Current = action.Current && slices.Contains(recorded, gateway.Package{
				Kind: e.Kind, Name: e.Name, Harness: d.ID, Source: source, Commit: e.Commit,
			})
		}

		if len(action.Harnesses) > 0 {
			actions = append(actions, action)
		}
	}

	return actions, nil
}

// runInstallActions runs the pinned tools for each pending action and
// records each installed package as soon as its tool succeeded.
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

	for _, action := range actions {
		if action.Current {
			continue
		}

		args := registry.AddArgs(action.Kind, action.Source, action.Commit, action.Name, action.Harnesses)
		if err = r.runTool(ctx, action.tool(tools), args, env); err != nil {
			return fmt.Errorf("install %s %s: %w", action.Kind, action.Name, err)
		}

		for _, harness := range action.Harnesses {
			packages = slices.DeleteFunc(packages, func(p gateway.Package) bool {
				return p.Kind == action.Kind && p.Name == action.Name && p.Harness == harness
			})
			packages = append(packages, gateway.Package{
				Kind: action.Kind, Name: action.Name, Harness: harness, Source: action.Source, Commit: action.Commit,
			})
		}

		if err = r.service.SetPackages(gateway.ProductRegistry, r.profile, gateway.RegistryTools.ID,
			packages); err != nil {
			return err
		}
	}

	return nil
}

// runTool runs a pinned tool in the home directory (user scope) with env,
// its output on stderr: stdout stays for hep's own result.
func (r *gatewayRun) runTool(ctx context.Context, tool string, args, env []string) error {
	home, err := r.env.Source.Home()
	if err != nil {
		return err
	}

	command := exec.CommandContext(ctx, tool, args...) //nolint:gosec // G204: a pinned tool with checked arguments.
	command.Env = env
	command.Dir = home
	command.Stdout, command.Stderr = r.errOut(), r.errOut()

	return command.Run()
}

// printActions lists what the tools will do.
func (r *gatewayRun) printActions(actions []registryAction, verb string) {
	for _, a := range actions {
		if a.Current {
			continue
		}

		fmt.Fprintf(r.errOut(), "  %-12s %-7s %s %s (%s)\n", strings.Join(harnessNames(a.Harnesses), ", "), verb,
			a.Kind, a.Name, shortCommit(a.Commit))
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

	for _, entry := range report.Entries {
		status := "up to date"
		if entry.Changed {
			status = "installed"
		}

		fmt.Fprintf(w, "  %s %s (%s): %s in %s\n", entry.Kind, entry.Name, shortCommit(entry.Commit), status,
			strings.Join(harnessNames(entry.Harnesses), ", "))
	}

	for _, file := range report.Config.Files {
		fmt.Fprintf(w, "  agnthub's skill installer is the pinned skills CLI (%s)\n", r.home(file))
	}

	fmt.Fprintln(w, "Start a new session in each harness to use them.")

	return nil
}

// ---------------------------------------------------------------- uninstall

func registryUninstallCommand(env *Env) *cobra.Command {
	var (
		envName            string
		harnesses          []string
		dryRun, yes, force bool
	)

	command := &cobra.Command{
		Use:   gateway.ProductRegistry,
		Short: "Remove the agents and skills hep installed from " + registryName,
		Long: "Removes each agent and skill `hep install registry` installed (with agnthub and the skills CLI, " +
			"which keep files you changed) and, once none is left, restores agnthub's configuration.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := newRegistryRun(env, cmd, envName)
			if err != nil {
				return err
			}

			names := make([]string, 0, len(harnesses))

			for _, name := range harnesses {
				harness, ok := gateway.LookupHarness(strings.TrimSpace(name))
				if !ok {
					return exit.New(exit.Usage, "unknown harness; choose from omp, claude-code, codex, opencode, pi")
				}

				names = append(names, harness.ID)
			}

			if !dryRun {
				unlock, err := run.service.Lock()
				if err != nil {
					return err
				}

				defer unlock()
			}

			return run.uninstallRegistry(cmd.Context(), names, dryRun, yes, force)
		},
	}

	f := command.Flags()
	f.StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&harnesses, "harness", nil, "Harnesses to remove them from (default: every one)")
	f.BoolVar(&dryRun, "dry-run", false, "Print the changes and the tool commands, and change nothing")
	f.BoolVar(&yes, "yes", false, "Do not ask for confirmation")
	f.BoolVar(&force, "force", false, "Restore managed values even if you changed them since hep wrote them")

	return command
}

// registryRemoval is one entry removed from some harnesses.
type registryRemoval struct {
	gateway.Package
	Harnesses []string
	// last is whether no harness keeps the entry afterwards.
	last bool
}

// command is the tool command that removes it. A skill's last removal
// names no agent, so its shared copy goes too (registry.RemoveArgs).
func (removal registryRemoval) command(tools registry.Tools) []string {
	if removal.Kind == registry.KindAgent {
		return append([]string{tools.Agnthub}, registry.RemoveArgs(removal.Kind, removal.Name, removal.Harnesses)...)
	}

	harnesses := removal.Harnesses
	if removal.last {
		harnesses = nil
	}

	return append([]string{tools.Skills}, registry.RemoveArgs(removal.Kind, removal.Name, harnesses)...)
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

		return r.printRegistryUninstall(nil, nil, registry.Tools{}, dryRun)
	}

	for _, name := range names {
		if !slices.ContainsFunc(install.Packages, func(p gateway.Package) bool { return p.Harness == name }) {
			return exit.New(exit.NotFound, harnessName(name)+" has nothing from "+registryName+" for --env "+
				r.profile.Name)
		}
	}

	removals, remaining := registryRemovals(install.Packages, names)

	// agnthub's configuration is restored once no package is left.
	var plan *gateway.UninstallPlan
	if len(remaining) == 0 {
		if plan, err = r.service.PlanUninstall(gateway.ProductRegistry, r.profile, nil, force); err != nil {
			return err
		}
	}

	box, err := r.toolbox()
	if err != nil {
		return err
	}

	if dryRun {
		return r.printRegistryUninstall(plan, removals, box.Paths(), true)
	}

	if (len(removals) > 0 || plan != nil && plan.Changed()) && r.interactive() && !yes {
		if plan != nil {
			r.printSummary(plan.Plans)
		}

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

	tools, err := box.Ensure(ctx, slices.ContainsFunc(removals, func(removal registryRemoval) bool {
		return removal.Kind == registry.KindAgent
	}))
	if err != nil {
		return err
	}

	// No key: removing reads nothing from the Registry.
	env, err := registry.Env(r.env.Source, r.profile.RegistryGit, nil)
	if err != nil {
		return err
	}

	left := slices.Clone(install.Packages)

	for _, removal := range removals {
		command := removal.command(tools)
		if err = r.runTool(ctx, command[0], command[1:], env); err != nil {
			return fmt.Errorf("remove %s %s: %w", removal.Kind, removal.Name, err)
		}

		left = slices.DeleteFunc(left, func(p gateway.Package) bool {
			return p.Kind == removal.Kind && p.Name == removal.Name && slices.Contains(removal.Harnesses, p.Harness)
		})

		if err = r.service.SetPackages(gateway.ProductRegistry, r.profile, gateway.RegistryTools.ID,
			left); err != nil {
			return err
		}
	}

	if plan != nil {
		// Planned again: the manifest changed as each package went.
		if plan, err = r.service.PlanUninstall(gateway.ProductRegistry, r.profile, nil, force); err != nil {
			return err
		}

		if err = r.service.ApplyUninstall(plan); err != nil {
			return err
		}

		r.printKept(plan.Plans)
	}

	return r.printRegistryUninstall(plan, removals, tools, false)
}

// registryRemovals groups the packages on the named harnesses (every one
// when names is empty) by entry, and returns the packages left.
func registryRemovals(packages []gateway.Package, names []string) ([]registryRemoval, []gateway.Package) {
	var (
		removals  []registryRemoval
		remaining []gateway.Package
	)

	for _, p := range packages {
		if len(names) > 0 && !slices.Contains(names, p.Harness) {
			remaining = append(remaining, p)

			continue
		}

		i := slices.IndexFunc(removals, func(removal registryRemoval) bool {
			return removal.Kind == p.Kind && removal.Name == p.Name
		})
		if i < 0 {
			removals = append(removals, registryRemoval{Package: p})
			i = len(removals) - 1
		}

		removals[i].Harnesses = append(removals[i].Harnesses, p.Harness)
	}

	for i := range removals {
		removals[i].last = !slices.ContainsFunc(remaining, func(p gateway.Package) bool {
			return p.Kind == removals[i].Kind && p.Name == removals[i].Name
		})
	}

	return removals, remaining
}

type registryUninstallReport struct {
	Env     string                `json:"env"`
	Product string                `json:"product"`
	Entries []registryEntryReport `json:"entries"`
	Config  *harnessReport        `json:"config,omitempty"`
	DryRun  bool                  `json:"dry_run"`
}

func (r *gatewayRun) printRegistryUninstall(
	plan *gateway.UninstallPlan,
	removals []registryRemoval,
	tools registry.Tools,
	dryRun bool,
) error {
	report := registryUninstallReport{
		Env: r.profile.Name, Product: gateway.ProductRegistry, DryRun: dryRun, Entries: []registryEntryReport{},
	}

	if plan != nil {
		for _, harness := range plan.Plans {
			report.Config = &harnessReport{
				ID: harness.ID, Name: harness.Name, Files: harness.Files, Changed: len(harness.Changes) > 0,
				Kept: harness.Kept,
			}
		}
	}

	for _, removal := range removals {
		report.Entries = append(report.Entries, registryEntryReport{
			Kind: removal.Kind, Name: removal.Name, Source: removal.Source, Commit: removal.Commit,
			Harnesses: removal.Harnesses, Changed: true, Command: removal.command(tools),
		})
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	w := r.out()

	if len(removals) == 0 && plan == nil {
		fmt.Fprintln(w, registryName+" is not installed for --env "+r.profile.Name+".")

		return nil
	}

	if dryRun {
		if plan != nil {
			for _, harness := range plan.Plans {
				for _, change := range harness.Changes {
					fmt.Fprint(w, gateway.Diff(change))
				}
			}
		}

		for _, entry := range report.Entries {
			fmt.Fprintln(w, "would run: "+strings.Join(entry.Command, " "))
		}

		return nil
	}

	for _, entry := range report.Entries {
		fmt.Fprintf(w, "  %s %s removed from %s\n", entry.Kind, entry.Name,
			strings.Join(harnessNames(entry.Harnesses), ", "))
	}

	if report.Config != nil {
		fmt.Fprintln(w, "  agnthub's configuration restored")
	}

	return nil
}

// ---------------------------------------------------------------- status

type registryStatusReport struct {
	Env      string            `json:"env"`
	API      string            `json:"api"`
	Key      string            `json:"key"`
	Packages []gateway.Package `json:"packages"`
	// Config is agnthub's configuration file hep manages, and its drift.
	Config []string `json:"config"`
	Drift  []string `json:"drift"`
}

func registryStatus(_ context.Context, env *Env, cmd *cobra.Command, envName string) (any, func(), error) {
	run, err := newRegistryRun(env, cmd, envName)
	if err != nil {
		return nil, nil, err
	}

	install, err := run.registryInstall()
	if err != nil {
		return nil, nil, err
	}

	report := &registryStatusReport{
		Env: run.profile.Name, API: run.profile.Registry, Key: run.keyStatus(), Packages: []gateway.Package{},
		Config: []string{}, Drift: []string{},
	}

	if install != nil {
		report.Packages = append(report.Packages, install.Packages...)
		report.Drift = append(report.Drift, gateway.Drift(install)...)

		for path := range install.Files {
			report.Config = append(report.Config, path)
		}

		slices.Sort(report.Config)
	}

	return report, func() { run.printRegistryStatus(report) }, nil
}

func (r *gatewayRun) printRegistryStatus(report *registryStatusReport) {
	w := r.out()
	fmt.Fprintf(w, "%s (%s), key: %s\n", registryName, report.API, report.Key)

	if len(report.Packages) == 0 && len(report.Config) == 0 {
		fmt.Fprintf(w, "Nothing installed. Run `hep install %s`.\n", gateway.ProductRegistry)

		return
	}

	for _, harness := range gateway.Harnesses() {
		var installed []string

		for _, p := range report.Packages {
			if p.Harness == harness.ID {
				installed = append(installed, p.Kind+" "+p.Name+" ("+shortCommit(p.Commit)+")")
			}
		}

		if len(installed) > 0 {
			fmt.Fprintf(w, "  %-12s %s\n", harness.Name, strings.Join(installed, ", "))
		}
	}

	state := "ok"
	if len(report.Drift) > 0 {
		state = "modified: " + strings.Join(report.Drift, "; ")
	}

	for _, file := range report.Config {
		fmt.Fprintf(w, "  %-12s %s: %s\n", gateway.RegistryTools.Name, r.home(file), state)
	}
}
