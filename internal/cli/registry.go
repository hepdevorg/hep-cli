package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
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
		cannotPick:       registryCannotPick,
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

		if hooks.SkillsTree != "" {
			box.SkillsTree = hooks.SkillsTree
		}

		if hooks.HTTP != nil {
			box.HTTP = hooks.HTTP
		}
	}

	return box, nil
}

// ---------------------------------------------------------------- install

func registryInstallCommand(env *Env) *cobra.Command {
	var flags installFlags

	command := &cobra.Command{
		Use:   gateway.ProductRegistry,
		Short: "Install approved agents and skills from " + registryName + " into the harnesses you pick",
		Long: "Lists the agents and skills your workspace approved in " + registryName + " and installs the ones " +
			"you pick (or name with --agent and --skill; owner/repo:name where several sources have the name) " +
			"into each picked harness, at the newest approved commit, from the Registry's git origin. Agents " +
			"install through agnthub " + registry.Agnthub.Version + " (omp, Claude Code, Codex, OpenCode) and " +
			"skills through the skills CLI " + registry.SkillsVersion + " (Claude Code, Codex, OpenCode, Pi): hep " +
			"downloads both pinned and integrity-checked into its data directory (the skills CLI needs Node.js). " +
			"Your hep-v1- key reaches the tools only through their environment, never an argument or a file. hep " +
			"points agnthub's skill installer at its own, which runs the pinned skills CLI only for a source at " +
			"the Registry (backed up first, restored by `hep uninstall registry`), and records only what it " +
			"verified the tools placed.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return registryInstall(cmd.Context(), env, cmd, flags, true)
		},
	}

	f := command.Flags()
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&flags.harnesses, "harness", nil,
		"Harnesses to install into (omp, claude-code, codex, opencode, pi); default: pick interactively")
	f.StringSliceVar(&flags.agents, "agent", nil,
		"Approved agents to install, by name or owner/repo:name; default: pick interactively")
	f.StringSliceVar(&flags.skills, "skill", nil,
		"Approved skills to install, by name or owner/repo:name; default: pick interactively")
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

// registryCannotPick: without named entries the Registry picks them in a
// terminal, and never with --yes.
func registryCannotPick(env *Env, flags installFlags) bool {
	return len(flags.agents)+len(flags.skills) == 0 &&
		(flags.yes || env.Terminal == nil || !env.Terminal(env.Stdin))
}

// registryInstall installs the picked entries. named is `hep install
// registry`; from `hep install` a run that cannot pick skips the Registry.
func registryInstall(ctx context.Context, env *Env, cmd *cobra.Command, flags installFlags, named bool) error {
	if err := flags.checkKeyStdin(env); err != nil {
		return err
	}

	run, err := newRegistryRun(env, cmd, flags.envName)
	if err != nil {
		return err
	}

	if err = checkRegistryFlags(flags); err != nil {
		return err
	}

	if registryCannotPick(env, flags) {
		if !named {
			return exit.New(exit.OK, "skipped: "+errNothingPicked+" (hep install registry)")
		}

		return exit.New(exit.Usage, errNothingPicked)
	}

	box, err := run.toolbox()
	if err != nil {
		return err
	}

	// Before anything changes: the skills CLI must be able to run.
	if err = box.Preflight(ctx); err != nil {
		return err
	}

	// The key lists the catalogue, so it is read first.
	key, stored, err := run.gatewayKey(flags)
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

	// Never take over a name the tools already have from another source.
	if err = run.registryConflicts(actions); err != nil {
		return err
	}

	if flags.dryRun {
		return run.printRegistryInstall(plan, actions, box.Paths(), true)
	}

	pending := slices.ContainsFunc(actions, func(a registryAction) bool { return !a.Current })

	if (plan.Changed() || pending) && run.interactive() && !flags.yes {
		run.printSummary(plan.Plans)
		run.printActions(actions)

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
	}), true)
	if err != nil {
		return err
	}

	// agnthub's own plan, before anything is written: refuse what would
	// change files hep did not place.
	if err = run.planAgents(ctx, tools, key, actions); err != nil {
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
			if !registry.ValidSelector(strings.TrimSpace(name)) {
				// Not echoed: it may be a pasted key.
				return exit.New(exit.Usage, "--agent and --skill take names, or owner/repo:name")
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

			var matches []registry.Entry

			for _, e := range list {
				if e.Matches(name) {
					matches = append(matches, e)
				}
			}

			switch len(matches) {
			case 0:
				// The name is not echoed: it may be a pasted key.
				return nil, exit.New(exit.NotFound, fmt.Sprintf("--%s names no approved %s of your workspace; "+
					"run `hep install registry` in a terminal to see the approved ones", want.kind, want.kind))
			case 1:
			default:
				labels := make([]string, 0, len(matches))
				for _, e := range matches {
					labels = append(labels, e.Label())
				}

				return nil, exit.New(exit.Usage, fmt.Sprintf("several sources have the %s %s; name one: %s",
					want.kind, name, strings.Join(labels, ", ")))
			}

			if !slices.Contains(picked, matches[0]) {
				picked = append(picked, matches[0])
			}
		}
	}

	return picked, nil
}

// pickCatalog is the interactive multi-select of the catalogue, each entry
// with its source; nothing starts ticked.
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

			line := fmt.Sprintf("  %d. %s %s %s", i+1, box, e.Kind, e.Label())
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
// hep's (registry.SkillInstaller), every field of it.
func (r *gatewayRun) planRegistryTools(ctx context.Context, box *registry.Toolbox, force bool) (
	*gateway.InstallPlan, error,
) {
	installer := registry.SkillInstaller(box.Paths(), r.profile.RegistryGit)

	return r.service.PlanInstall(ctx, gateway.InstallRequest{
		Profile: r.profile, Auth: gateway.AuthKey, Harnesses: []gateway.Detected{gateway.RegistryTools},
		Force: force, Product: gateway.ProductRegistry,
		Items: func(in gateway.PlanInput, _ gateway.Detected) ([]gateway.Item, error) {
			return gateway.PlanAgnthubSkillInstaller(in, installer)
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
		Long: "Removes each agent and skill `hep install registry` installed, with agnthub and the skills CLI, " +
			"while their locks still record it from the Registry at the commit hep installed, and the " +
			"dependencies agnthub installed for those agents that nothing else needs; it keeps the record of " +
			"anything the tools did not remove. Once nothing is left, it restores agnthub's configuration.",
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

	describe := func(p gateway.Package) string {
		text := p.Kind + " " + p.Name + " (" + shortCommit(p.Commit) + ")"
		if p.Pending {
			text += " [not verified]"
		}

		return text
	}

	for _, harness := range gateway.Harnesses() {
		var installed []string

		for _, p := range report.Packages {
			if p.Harness == harness.ID {
				installed = append(installed, describe(p))
			}
		}

		if len(installed) > 0 {
			fmt.Fprintf(w, "  %-12s %s\n", harness.Name, strings.Join(installed, ", "))
		}
	}

	var dependencies []string

	for _, p := range report.Packages {
		if p.Kind == gateway.PackageDependency && !slices.Contains(dependencies, p.Name) {
			dependencies = append(dependencies, p.Name)
		}
	}

	if len(dependencies) > 0 {
		fmt.Fprintf(w, "  %-12s %s\n", "dependencies", strings.Join(dependencies, ", "))
	}

	state := "ok"
	if len(report.Drift) > 0 {
		state = "modified: " + strings.Join(report.Drift, "; ")
	}

	for _, file := range report.Config {
		fmt.Fprintf(w, "  %-12s %s: %s\n", gateway.RegistryTools.Name, r.home(file), state)
	}
}
