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
	return newProductRun(env, cmd, envName, gateway.ProductRegistry, registryName)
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
			"The Registry's requests and the tools' git carry an access token minted from hep's sign-in (`hep " +
			"login`; --auth login, the default) or your hep_ key (--auth key), only through the tools' " +
			"environment, never an argument or a file. hep points agnthub's skill installer at its own, which " +
			"runs the pinned skills CLI only for a source at the Registry (backed up first, restored by `hep " +
			"uninstall registry`), and records only what it verified the tools placed.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return registryInstall(cmd.Context(), env, cmd, flags, true)
		},
	}

	f := command.Flags()
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&flags.harnesses, "harness", nil,
		"Harnesses to install into (omp, claude-code, codex, opencode, pi); default: pick interactively")
	addOMPProfileFlag(f, &flags.ompProfiles, "omp profile to install agents into (repeatable; \"default\" is "+
		"the default profile, \"all\" every profile); default: pick in a terminal, else the active one (OMP_PROFILE)")
	f.StringSliceVar(&flags.agents, "agent", nil,
		"Approved agents to install, by name or owner/repo:name; default: pick interactively")
	f.StringSliceVar(&flags.skills, "skill", nil,
		"Approved skills to install, by name or owner/repo:name; default: pick interactively")
	f.StringVar(&flags.auth, "auth", gateway.AuthLogin,
		"How the Registry is reached: login (hep's sign-in) or key (a hep_ key)")
	f.BoolVar(&flags.dryRun, "dry-run", false, "Print the changes and the tool commands, and change nothing")
	f.BoolVar(&flags.yes, "yes", false,
		"Do not ask for confirmation; without --harness, install into every supported harness on PATH")
	f.BoolVar(&flags.force, "force", false, "Overwrite managed values you changed since hep wrote them")
	f.BoolVar(&flags.keyStdin, "key-stdin", false, "Read the hep_ key from stdin")
	f.BoolVar(&flags.allowFile, "allow-file-storage", false,
		"Without an OS credential store, keep the key or hep's sign-in in a private mode-0600 file")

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
	if err := flags.checkAuth(); err != nil {
		return err
	}

	if err := checkOMPProfiles(flags.ompProfiles); err != nil {
		return err
	}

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

	// The credential lists the catalogue, so it is read first.
	client := &registry.Client{
		HTTP: run.service.HTTP, API: run.profile.Registry, UserAgent: "hep/" + versionString(),
		Holder: "hep's sign-in's access token",
		Remedy: "run `hep login --env " + run.profile.Name + "`, or install with --auth key",
	}

	var (
		key    []byte
		stored bool
	)

	if flags.auth == gateway.AuthLogin {
		signIn := ""

		// A dry run changes nothing: it sends only a token hep cached.
		if !flags.dryRun {
			if signIn, err = run.registrySignIn(ctx, flags.allowFile); err != nil {
				return err
			}
		} else {
			client.Remedy = "a dry run sends only hep's cached access token; " + run.registryDryRunRemedy()
		}

		client.Credential = run.registryTokens(signIn, flags.dryRun)
	} else {
		if key, stored, err = run.gatewayKey(flags); err != nil {
			return err
		}

		client.Credential = func(context.Context, []byte) ([]byte, error) { return key, nil }
		client.Holder = "the key"
		client.Remedy = "create one in " + run.profile.KeysPage() + " and re-run with --auth key --key-stdin"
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

		if key != nil && !flags.keyStdin {
			if err = run.keyUnchanged(key, stored); err != nil {
				return err
			}
		}
	}

	plan, err := run.planRegistryTools(ctx, box, flags)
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

	if key != nil && !stored {
		location, err := run.saveKey(key, flags.allowFile)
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
	if err = run.planAgents(ctx, tools, client.Credential, actions); err != nil {
		return err
	}

	if err = run.service.Apply(plan); err != nil {
		return err
	}

	run.printKept(plan.Plans)

	if err = run.runInstallActions(ctx, tools, client.Credential, actions); err != nil {
		return err
	}

	return run.printRegistryInstall(plan, actions, tools, false)
}

// registrySignIn makes sure hep holds a sign-in that can mint the
// Registry's tokens, and returns its ID: one that cannot (none, ended, of
// another issuer, or one the OS credential store cannot answer for, where
// --allow-file-storage may let the new one go to a private file) is
// replaced in a terminal. One that does not grant the Registry stops the
// install with the way back, before any request.
func (r *gatewayRun) registrySignIn(ctx context.Context, allowFile bool) (string, error) {
	minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceRegistry, "", "")

	switch {
	case err == nil:
		return minted.Session.ID, nil
	case gateway.IsNotGranted(err) || !r.interactive():
		return "", err
	case errors.Is(err, credentials.ErrUnavailable), exit.CodeOf(err) == exit.Auth:
	default:
		return "", err
	}

	signedIn, err := r.signIn(ctx, allowFile)
	if err != nil {
		return "", err
	}

	// Only the sign-in this install just made: another `hep login` may have
	// replaced it already.
	if _, err = r.service.Mint(ctx, r.profile, gateway.AudienceRegistry, signedIn.Session.ID, ""); err != nil {
		return "", registrySignInChanged(err)
	}

	return signedIn.Session.ID, nil
}

// registrySignInChanged is err, said for an install when it is
// gateway.ErrSignInChanged.
func registrySignInChanged(err error) error {
	if !errors.Is(err, gateway.ErrSignInChanged) {
		return err
	}

	return exit.New(exit.Auth, "hep's hepos sign-in changed during the install (another `hep login`, perhaps "+
		"to another workspace); nothing more was sent to "+registryName+": run the install again")
}

func (r *gatewayRun) registryDryRunRemedy() string {
	return "open the catalogue with `hep install registry --env " + r.profile.Name +
		"` in a terminal and press q to cancel once it loads, then retry the dry run; or use --auth key"
}

// registryTokens hands out the Registry's (heps-api) access tokens of one
// install, every one from the sign-in signIn (empty: the one the first
// came from). The Registry picks the workspace from the bearer, so once
// hep's stored sign-in changes (another `hep login`, perhaps to another
// workspace) nothing more is minted or sent: the install stops. A token is
// valid for at least 11 minutes and never rejected (the one the Registry
// just refused); a dry run hands out only a token hep cached, and neither
// refreshes nor stores anything.
func (r *gatewayRun) registryTokens(signIn string, dryRun bool) registry.Credential {
	return func(ctx context.Context, rejected []byte) ([]byte, error) {
		var (
			minted *gateway.Minted
			err    error
		)

		if dryRun {
			minted, err = r.service.Cached(r.profile, gateway.AudienceRegistry, signIn)
			if err == nil && minted == nil {
				err = exit.New(exit.Auth, "a dry run changes nothing, so it sends only hep's cached "+
					registryName+" access token, and none is usable; "+r.registryDryRunRemedy())
			}
		} else {
			minted, err = r.service.Mint(ctx, r.profile, gateway.AudienceRegistry, signIn, string(rejected))
		}

		if err != nil {
			return nil, registrySignInChanged(err)
		}

		signIn = minted.Session.ID

		return []byte(minted.Access.Token), nil
	}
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

	// The omp profiles that already have the Registry's agents.
	packages, err := run.registryPackages()
	if err != nil {
		return nil, err
	}

	var installed []string

	for _, p := range packages {
		if p.Harness != "" && !slices.Contains(installed, p.Harness) {
			installed = append(installed, p.Harness)
		}
	}

	return run.expandOMP(selected, installed, flags)
}

// planRegistryTools plans agnthub's configuration: its skill installer is
// hep's (registry.SkillInstaller), every field of it. The record keeps the
// install's auth mode: in login mode it runs on hep's sign-in.
func (r *gatewayRun) planRegistryTools(ctx context.Context, box *registry.Toolbox, flags installFlags) (
	*gateway.InstallPlan, error,
) {
	installer := registry.SkillInstaller(box.Paths(), r.profile.RegistryGit)

	return r.service.PlanInstall(ctx, gateway.InstallRequest{
		Profile: r.profile, Auth: flags.auth, Harnesses: []gateway.Detected{gateway.RegistryTools},
		Force: flags.force, Product: gateway.ProductRegistry,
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
		envName                    string
		harnesses, ompProfiles     []string
		dryRun, yes, force, logout bool
	)

	command := &cobra.Command{
		Use:   gateway.ProductRegistry,
		Short: "Remove the agents and skills hep installed from " + registryName,
		Long: "Removes each agent and skill `hep install registry` installed, with agnthub and the skills CLI, " +
			"while their locks still record it from the Registry at the commit hep installed, and the " +
			"dependencies agnthub installed for those agents that nothing else needs; it keeps the record of " +
			"anything the tools did not remove. Once nothing is left, it restores agnthub's configuration. " +
			"--logout also deletes the Registry's key and signs hep out once no remaining install of any " +
			"product uses its sign-in.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := newRegistryRun(env, cmd, envName)
			if err != nil {
				return err
			}

			names, err := uninstallTargets(harnesses, ompProfiles)
			if err != nil {
				return err
			}

			if !dryRun {
				unlock, err := run.service.Lock()
				if err != nil {
					return err
				}

				defer unlock()
			}

			return run.uninstallRegistry(cmd.Context(), names, dryRun, yes, force, logout)
		},
	}

	f := command.Flags()
	f.StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&harnesses, "harness", nil, "Harnesses to remove them from (default: every one)")
	addOMPProfileFlag(f, &ompProfiles, "omp profile to remove them from (repeatable; \"default\" is the default "+
		"profile); default: every profile")
	f.BoolVar(&dryRun, "dry-run", false, "Print the changes and the tool commands, and change nothing")
	f.BoolVar(&yes, "yes", false, "Do not ask for confirmation")
	f.BoolVar(&force, "force", false, "Restore managed values even if you changed them since hep wrote them")
	f.BoolVar(&logout, "logout", false, "Also delete the stored "+registryName+" key (refused while other "+
		"harnesses still use it) and sign hep out once no remaining install uses its sign-in")

	return command
}

// ---------------------------------------------------------------- status

type registryStatusReport struct {
	// SignIn is hep's sign-in, when a login-mode install uses it.
	SignIn *productSignIn `json:"sign_in,omitempty"`
	Env    string         `json:"env"`
	API    string         `json:"api"`
	// Auth is the install's: login (hep's sign-in) or key; empty when
	// nothing is installed.
	Auth     string            `json:"auth,omitempty"`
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
		report.Auth = install.Auth
		report.Packages = append(report.Packages, install.Packages...)
		report.Drift = append(report.Drift, gateway.Drift(install)...)

		for path := range install.Files {
			report.Config = append(report.Config, path)
		}

		slices.Sort(report.Config)

		if install.SignIn == gateway.SignInHep {
			report.SignIn = run.productSignIn(gateway.AudienceRegistry, registryName)
		}
	}

	return report, func() { run.printRegistryStatus(report) }, nil
}

func (r *gatewayRun) printRegistryStatus(report *registryStatusReport) {
	w := r.out()
	auth := ""

	if report.Auth != "" {
		auth = ", auth: " + report.Auth
	}

	fmt.Fprintf(w, "%s (%s)%s, key: %s\n", registryName, report.API, auth, report.Key)

	if report.SignIn != nil {
		r.printProductSignIn(report.SignIn, registryName)
	}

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

	var targets []string

	for _, harness := range gateway.Harnesses() {
		for _, p := range report.Packages {
			if p.Harness != "" && gateway.MatchesTarget(harness.ID, p.Harness) && !slices.Contains(targets, p.Harness) {
				targets = append(targets, p.Harness)
			}
		}
	}

	for _, target := range targets {
		var installed []string

		for _, p := range report.Packages {
			if p.Harness == target {
				installed = append(installed, describe(p))
			}
		}

		fmt.Fprintf(w, "  %-12s %s\n", targetLabel(target), strings.Join(installed, ", "))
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
