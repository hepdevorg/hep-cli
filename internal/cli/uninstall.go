package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/style"
)

type uninstallFlags struct {
	envName                    string
	harnesses, ompProfiles     []string
	dryRun, yes, force, logout bool
}

func uninstallCommand(env *Env) *cobra.Command {
	var flags uninstallFlags

	command := &cobra.Command{
		Use:   "uninstall",
		Short: "Take hepos out of your coding tools and restore what was there before",
		Long: "Asks which tools to take hepos out of, then removes what hep added to each: your hepos models, the " +
			"hepos plugin when hep installed it, and earlier skills, agents and permissions of hep's. " +
			"What was there before comes back.",
		Args: onlySetup("uninstall", "hep uninstall takes everything out now"),
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return refuseOverrides(env, cmd, "hep uninstall changes what hep installed for the compiled --env hosts, "+
				"and --logout signs out sign-ins made for them")
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return runUninstall(cmd.Context(), env, cmd, flags) },
	}

	f := command.Flags()
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&flags.harnesses, "harness", nil, "Take hepos out of only these tools")
	addOMPProfileFlag(f, &flags.ompProfiles, "omp profile to take it out of (repeatable; \"default\", or \"all\")")
	f.BoolVar(&flags.yes, "yes", false, "Do not ask; without --harness, take hepos out of every tool")
	f.BoolVar(&flags.dryRun, "dry-run", false, "Show the changes and make none")
	f.BoolVar(&flags.logout, "logout", false, "Also sign out: delete the stored keys, sign hep out once no remaining "+
		"tool uses its sign-in, and sign the tools out where they have a command for it")
	f.BoolVar(&flags.force, "force", false, "Restore what you changed since hep wrote it, too")
	hide(f, "force")

	return command
}

// removal is what one uninstall takes out of one tool (one omp profile).
type removal struct {
	gateway.Detected
	// err is what failed.
	err error
	// stays are the skills and agents hep could not remove.
	stays []string
	// plans are the file changes, by product.
	plans []productRemoval
	// plugin is the tool's hepos plugin, nil for a tool hep installs none
	// into, and packages are what hep added of it.
	plugin   *gateway.Plugin
	packages []gateway.Package
	kept     []gateway.KeptBackup
	// removed are the parts that went; in a dry run, those that would.
	removed []string
	// skills: hep installed skills or agents from hepos Registry there.
	skills bool
	// foreign: hep added nothing there, but the person installed the plugin.
	foreign bool
}

// pluginStays reports whether the tool has the hepos plugin after an uninstall,
// because hep did not install it.
func (t *removal) pluginStays() bool {
	if t.plugin == nil || !t.Found || t.err != nil {
		return false
	}

	status := t.plugin.Status()
	ours := hasPackage(t.packages, gateway.PackagePlugin) || hasPackage(t.packages, gateway.PackageClaudePlugin)

	return status.Installed && (status.Own || !ours)
}

// pluginCommands are the tool's own commands that remove the plugin; none for
// one from a source of the person's own.
func (u *uninstallation) pluginCommands(t *removal) []string {
	if t.plugin.Status().Own {
		return nil
	}

	if t.ID == claudeCode {
		return []string{"claude " + strings.Join(claudeRemoveArgs(gateway.Package{
			Kind: gateway.PackageClaudePlugin, Name: t.plugin.ID(),
		}), " ")}
	}

	var lines []string
	for _, command := range t.plugin.RemoveCommands(false) {
		lines = append(lines, strings.Join(command.Args, " "))
	}

	return lines
}

// keeping says that the plugin stays and how to remove it.
func (u *uninstallation) keeping(t *removal) string {
	if commands := u.pluginCommands(t); len(commands) > 0 {
		return "the hepos plugin stays, as you installed it; to remove it, run `" + strings.Join(
			commands,
			"`, then `",
		) + "`"
	}

	if pin := t.plugin.Status().Pin; pin != "" {
		return "the hepos plugin stays, as you keep it at " + shorten(pin) + "; remove it in " + t.Name
	}

	return "the hepos plugin stays, as it is from a source of your own; remove it in " + t.Name
}

// The parts of an uninstall's report.
const (
	pluginPart = "plugin"
	skillsPart = "skills"
)

// productPart names a file product in the report.
func productPart(product string) string {
	switch product {
	case gateway.ProductGateway:
		return "models"
	case gateway.ProductBrain:
		return "brain"
	}

	return product
}

type productRemoval struct {
	*gateway.UninstallPlan
	install *gateway.Install
}

// uninstallation is one `hep uninstall`.
type uninstallation struct {
	*gatewayRun
	logout *logoutReport
	// registry is what went of the Registry's skills and agents; nil for none.
	registry *registryUninstall
	// names are the targets; nil once every one goes.
	names []string
	// keyed are the products that had key-mode installs: their keys go even when
	// the credential store does not answer whether it has them.
	keyed []string
	// keysKept are the keys that stay though no tool uses them any more, and
	// stored what the credential store said of each product's, asked once.
	keysKept []keptKey
	stored   map[string]keyState
	// signInKept is the command that ends hep's own sign-in, which stays though no
	// tool has anything of hep's any more; "" for none.
	signInKept string
	flags      uninstallFlags
}

// fileProducts are the products whose files an uninstall restores per tool.
func fileProducts() []string {
	return []string{gateway.ProductBrain, hepm.id, gateway.ProductGateway}
}

func runUninstall(ctx context.Context, env *Env, cmd *cobra.Command, flags uninstallFlags) error {
	named, err := uninstallTargets(flags.harnesses, flags.ompProfiles)
	if err != nil {
		return err
	}

	run, err := newGatewayRun(env, cmd, flags.envName)
	if err != nil {
		return err
	}

	run.unattended = jsonOutput(cmd)
	asks := run.interactive() && !flags.yes

	if len(named) == 0 && !flags.yes && !asks {
		return exit.New(exit.Usage, "name the tools with --harness, use --yes for every one, or run in a terminal "+
			"to pick them")
	}

	u := &uninstallation{gatewayRun: run, flags: flags}

	all, err := u.installed(ctx)
	if err != nil {
		return err
	}

	chosen, err := u.choose(ctx, all, named, asks)
	if err != nil {
		return err
	}

	if len(chosen) < len(all) {
		u.names = make([]string, len(chosen))
		for i, t := range chosen {
			u.names[i] = t.Target()
		}
	}

	if flags.logout && u.names != nil {
		if err = u.refuseLogout(); err != nil {
			return err
		}
	}

	if err = u.findKeyed(); err != nil {
		return err
	}

	for _, t := range chosen {
		t.err = u.plan(t)
	}

	if flags.dryRun {
		return u.printDryRun(chosen)
	}

	if asks && slices.ContainsFunc(chosen, func(t *removal) bool { return t.err == nil && !t.foreign }) {
		if err = u.confirmRemoval(ctx, chosen); err != nil {
			return err
		}
	}

	if flags.logout {
		u.logout = &logoutReport{Session: "none"}
	}

	for _, t := range chosen {
		if err = ctx.Err(); err != nil {
			t.err = err
		}

		if t.err == nil {
			t.err = u.remove(ctx, t)
		}
	}

	var sharedErrs []error

	if err = u.removeSkills(ctx, chosen); err != nil {
		sharedErrs = append(sharedErrs, err)
	}

	if err = u.settleSkills(chosen); err != nil {
		sharedErrs = append(sharedErrs, err)
	}

	if flags.logout {
		if err = u.signOut(ctx); err != nil {
			sharedErrs = append(sharedErrs, err)
		}
	}

	if u.keysKept, err = u.keysLeft(nil); err != nil {
		sharedErrs = append(sharedErrs, err)
	}

	return u.print(chosen, sharedErrs)
}

// installed are the tools with something from hep in the environment, in the
// harness table's order.
func (u *uninstallation) installed(ctx context.Context) ([]*removal, error) {
	found := map[string]*removal{}

	var targets []string

	at := func(target string) *removal {
		if found[target] == nil {
			found[target] = &removal{}

			targets = append(targets, target)
		}

		return found[target]
	}

	for _, product := range append(fileProducts(), gateway.ProductPlugin) {
		installs, err := u.service.Installed(product, u.profile)
		if err != nil {
			return nil, err
		}

		for _, install := range installs {
			at(install.Target())
		}
	}

	packages, err := u.registryPackages()
	if err != nil {
		return nil, err
	}

	for _, p := range packages {
		if p.Harness != "" {
			at(p.Harness).skills = true
		}
	}

	detected := u.service.Detect(ctx)

	home, err := u.service.Source.Home()
	if err != nil {
		return nil, err
	}

	for _, d := range detected {
		all, err := u.everyTarget(d)
		if err != nil {
			return nil, err
		}

		for _, d := range all {
			plugin, ok := gateway.PluginFor(u.service.Source, home, u.profile, d)
			if ok && found[d.Target()] == nil && plugin.Status().Installed {
				at(d.Target()).foreign = true
			}
		}
	}

	slices.Sort(targets)

	var all []*removal

	for _, d := range detected {
		for _, target := range targets {
			id, profile := gateway.ParseTarget(target)
			if id != d.ID {
				continue
			}

			t := found[target]
			t.Detected = d.WithProfile(profile)
			t.plugin, _ = gateway.PluginFor(u.service.Source, home, u.profile, t.Detected)
			all = append(all, t)
		}
	}

	return all, nil
}

// everyTarget is d, or each of its omp profiles; none when it is not there.
func (u *uninstallation) everyTarget(d gateway.Detected) ([]gateway.Detected, error) {
	switch {
	case !d.Found:
		return nil, nil
	case d.ID != ompHarness:
		return []gateway.Detected{d}, nil
	}

	profiles, _, err := u.ompProfiles(nil)
	if err != nil {
		return nil, err
	}

	all := make([]gateway.Detected, len(profiles))
	for i, profile := range profiles {
		all[i] = d.WithProfile(profile)
	}

	return all, nil
}

// choose is what the person or the flags pick. A tool with a plugin of the
// person's alone is no row to pick, but goes along when every one does, so hep
// says that it stays.
func (u *uninstallation) choose(ctx context.Context, all []*removal, named []string, asks bool) ([]*removal, error) {
	for _, name := range named {
		if !slices.ContainsFunc(all, func(t *removal) bool { return gateway.MatchesTarget(name, t.Target()) }) {
			return nil, exit.New(exit.NotFound, name+" is not installed for --env "+u.profile.Name)
		}
	}

	if len(named) > 0 {
		return slices.DeleteFunc(slices.Clone(all), func(t *removal) bool {
			return !slices.ContainsFunc(
				named,
				func(name string) bool { return gateway.MatchesTarget(name, t.Target()) },
			)
		}), nil
	}

	rows := slices.DeleteFunc(slices.Clone(all), func(t *removal) bool { return t.foreign })
	if !asks || len(rows) == 0 {
		return all, nil
	}

	s := &multiSelect{
		title: "Take " + heposPlace(u.profile) + " out of:", noun: "tool", choices: make([]choice, len(rows)),
	}
	for i, t := range rows {
		s.choices[i] = choice{label: u.label(t.Harness, t.Profile), ticked: true}
	}

	picked, err := u.env.pick(ctx, u.errOut(), s)
	if err == nil && len(picked) == len(rows) {
		return all, nil
	}

	return pickedOf(rows, picked), err
}

// plan reads what goes and plans the file changes.
func (u *uninstallation) plan(t *removal) error {
	for _, product := range fileProducts() {
		plan, err := u.planProduct(t, product)
		if err != nil {
			return err
		}

		if plan != nil {
			t.plans = append(t.plans, *plan)
		}
	}

	// The last one installed goes first, so two that share a file each find it
	// as they left it.
	slices.SortStableFunc(t.plans, func(a, b productRemoval) int {
		return b.install.InstalledAt.Compare(a.install.InstalledAt)
	})

	if t.ID == claudeCode {
		var err error

		t.packages, err = u.claudePackages()

		return err
	}

	install, err := u.record(gateway.ProductPlugin, t.Target())
	if install != nil {
		t.packages = install.Packages
	}

	return err
}

// planProduct plans the removal of product from the tool; nil when it has none.
func (u *uninstallation) planProduct(t *removal, product string) (*productRemoval, error) {
	install, err := u.record(product, t.Target())
	if err != nil || install == nil {
		return nil, err
	}

	plan, err := u.service.PlanUninstall(product, u.profile, []string{t.Target()}, u.flags.force)

	return &productRemoval{UninstallPlan: plan, install: install}, err
}

func (u *uninstallation) confirmRemoval(ctx context.Context, chosen []*removal) error {
	w := u.errOut()
	fmt.Fprintln(w, "hep takes your hepos models, its plugin and its skills out of:")

	for _, t := range chosen {
		if !t.foreign {
			fmt.Fprintln(w, "  "+u.label(t.Harness, t.Profile))
		}
	}

	fmt.Fprint(w, "\nWhat was there before comes back.\n")

	kept, err := u.keysLeft(chosen)
	if err != nil {
		return err
	}

	for _, line := range u.keptLines(kept) {
		fmt.Fprintln(w, line)
	}

	fmt.Fprintln(w)

	ok, err := u.confirm(ctx, "Continue?")
	if err != nil {
		return err
	}

	if !ok {
		return exit.New(exit.OK, "cancelled; nothing was changed")
	}

	return nil
}

// remove takes hepos out of one tool: its sign-in with --logout, while the
// extension that ends it is still there, the plugin, then the files.
func (u *uninstallation) remove(ctx context.Context, t *removal) error {
	// What the person confirmed must still be what hep planned on.
	for _, p := range t.plans {
		for _, plan := range p.Plans {
			if err := plan.Unchanged(); err != nil {
				return err
			}
		}
	}

	if u.flags.logout {
		for _, p := range t.plans {
			if p.Product != gateway.ProductGateway {
				continue
			}

			// A tool whose sign-out failed stays set up, so the same command
			// can retry it.
			if err := u.signOutInstall(ctx, p.install); err != nil {
				return err
			}
		}
	}

	if t.ID != claudeCode {
		return errors.Join(u.removePlugin(ctx, t), u.removeFiles(t))
	}

	// Claude Code's own command must find its settings as they were before hep.
	if err := u.removeFiles(t); err != nil {
		return err
	}

	return u.unregisterClaudePlugin(ctx, t)
}

// removeFiles restores the files of each product under the lock. It plans each
// one again right before: the files may have changed meanwhile, also through the
// product before it.
func (u *uninstallation) removeFiles(t *removal) error {
	unlock, err := u.service.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	// An earlier hep's record of them goes with the Gateway's.
	if t.ID == claudeCode && len(t.packages) > 0 {
		if err = u.service.SetPlugin(u.profile, t.Detected, t.packages); err != nil {
			return err
		}
	}

	for i := range t.plans {
		p, err := u.planProduct(t, t.plans[i].Product)
		if err != nil || p == nil {
			return err
		}

		if err = u.service.ApplyUninstall(p.UninstallPlan); err != nil {
			return err
		}

		t.plans[i] = *p
		t.removed = append(t.removed, productPart(p.Product))

		for _, plan := range p.Plans {
			t.kept = append(t.kept, plan.Kept...)
		}

		u.printKept(p.Plans)

		if p.Product != gateway.ProductGateway {
			continue
		}

		// The extension is gone; so is what it reported.
		if err = gateway.RemoveExtensionStatus(u.service.Dir, u.profile, p.install); err != nil {
			return err
		}
	}

	return nil
}

// removePlugin removes the plugin hep installed. A tool that is gone took its
// plugin's commands with it, so hep only forgets it.
func (u *uninstallation) removePlugin(ctx context.Context, t *removal) error {
	if len(t.packages) == 0 {
		return nil
	}

	switch {
	case !hasPackage(t.packages, gateway.PackagePlugin) && t.plugin.Status().Installed:
		// hep's own install failed, and the person has made one since.
	case t.Found:
		kept, err := t.plugin.Remove(u.runPlugin(ctx), hasPackage(t.packages, gateway.PackagePluginMarketplace))
		if err != nil {
			return err
		}

		if !kept {
			t.removed = append(t.removed, pluginPart)
		}
	default:
		fmt.Fprintf(u.errOut(), "hep: %s is not on PATH; if you still use it, remove its hepos plugin %s there\n",
			t.Binary, t.plugin.ID())
	}

	return u.setPlugin(t.Detected, nil)
}

// removeSkills removes what earlier runs installed from hepos Registry.
func (u *uninstallation) removeSkills(ctx context.Context, chosen []*removal) error {
	install, err := u.registryInstall()
	if err != nil || install == nil {
		return err
	}

	// A tool that failed keeps its skills too: the same command retries both.
	var (
		names  []string
		failed bool
	)

	for _, t := range chosen {
		failed = failed || t.err != nil

		if t.skills && t.err == nil {
			names = append(names, t.Target())
		}
	}

	if u.names == nil && !failed {
		names = nil
	} else if len(names) == 0 {
		return nil
	}

	unlock, err := u.service.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	u.registry, err = u.uninstallRegistry(ctx, names, u.flags.force)

	return err
}

// settleSkills notes which skills and agents each tool still has after
// removeSkills, or that they went.
func (u *uninstallation) settleSkills(chosen []*removal) error {
	packages, err := u.registryPackages()
	if err != nil {
		return err
	}

	for _, t := range chosen {
		if !t.skills || t.err != nil {
			continue
		}

		for _, p := range packages {
			if p.Harness == t.Target() {
				t.stays = append(t.stays, p.Kind+" "+p.Name)
			}
		}

		if len(t.stays) == 0 {
			t.removed = append(t.removed, skillsPart)
		}
	}

	return nil
}

// errKeyInUse refuses --logout while targets, which stay, use a key it deletes.
func errKeyInUse(targets []string) error {
	them := "them"
	if len(targets) == 1 {
		them = "it"
	}

	return exit.New(exit.Usage, "--logout deletes the workspace key that "+stillUse(harnessNames(targets))+
		"; uninstall "+them+" too, or leave out --logout")
}

// refuseLogout refuses --logout while tools that stay use a key it deletes.
func (u *uninstallation) refuseLogout() error {
	for _, product := range []string{gateway.ProductGateway, hepm.id} {
		if err := u.refuseLogoutWhileInstalled(product, u.names); err != nil {
			return err
		}
	}

	install, err := u.registryInstall()
	if err != nil || install == nil || install.Auth != gateway.AuthKey {
		return err
	}

	var remaining []string

	for _, p := range install.Packages {
		if p.Harness != "" && !slices.Contains(u.names, p.Harness) && !slices.Contains(remaining, p.Harness) {
			remaining = append(remaining, p.Harness)
		}
	}

	if len(remaining) > 0 {
		return errKeyInUse(remaining)
	}

	return nil
}

func (u *uninstallation) findKeyed() error {
	for _, product := range keyProducts {
		installs, err := u.service.Installed(product, u.profile)
		if err != nil {
			return err
		}

		if slices.ContainsFunc(installs, func(i *gateway.Install) bool { return i.Auth == gateway.AuthKey }) {
			u.keyed = append(u.keyed, product)
		}
	}

	return nil
}

// signOut deletes the keys no remaining install uses, then signs hep out once
// none uses its sign-in either.
func (u *uninstallation) signOut(ctx context.Context) error {
	unlock, err := u.service.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	var errs []error

	deleted := false

	for _, product := range keyProducts {
		installs, err := u.service.Installed(product, u.profile)
		if err != nil {
			return err
		}

		if slices.ContainsFunc(installs, func(i *gateway.Install) bool { return i.Auth == gateway.AuthKey }) {
			continue
		}

		credential := product + "-" + u.profile.StoreName()

		_, _, loadErr := u.service.Store.Load(credential)
		if loadErr != nil && !slices.Contains(u.keyed, product) {
			continue
		}

		if product == gateway.ProductGateway {
			_, err = deleteKeyFile(u.service, u.profile)
		}

		if err = errors.Join(err, u.service.Store.Delete(credential)); err != nil {
			errs = append(errs, err)
		}

		deleted = deleted || loadErr == nil && err == nil
	}

	u.logout.KeyDeleted = &deleted

	return errors.Join(append(errs, u.signOutHep(ctx, u.logout))...)
}

// keptKey is a stored key that no tool uses and an uninstall without --logout
// keeps, so that a later install needs none.
type keptKey struct {
	Product    string `json:"product"`
	RemoveWith string `json:"remove_with"`
	// Unchecked: the credential store did not say whether it is still there.
	Unchecked bool `json:"unchecked,omitempty"`
}

// keyState is what the credential store says of a key.
type keyState int

const (
	keyGone keyState = iota
	keyThere
	keyUnchecked
)

// keyLimit is how long the credential store may take to say it: a locked one can
// wait for a person who sees no prompt.
const keyLimit = 3 * time.Second

// storedKeyState asks the credential store for product's key, once in a run. After
// one question without an answer it asks no more.
func (u *uninstallation) storedKeyState(product string) keyState {
	if state, asked := u.stored[product]; asked {
		return state
	}

	if u.stored == nil {
		u.stored = map[string]keyState{}
	}

	for _, state := range u.stored {
		if state == keyUnchecked {
			u.stored[product] = keyUnchecked

			return keyUnchecked
		}
	}

	limit := keyLimit
	if hooks := u.env.Gateway; hooks != nil && hooks.KeyLimit > 0 {
		limit = hooks.KeyLimit
	}

	answer := make(chan error, 1)

	go func() {
		_, _, err := u.service.Store.Load(product + "-" + u.profile.StoreName())
		answer <- err
	}()

	state := keyUnchecked

	select {
	case err := <-answer:
		if err == nil {
			state = keyThere
		} else if errors.Is(err, credentials.ErrNotFound) {
			state = keyGone
		}
	case <-time.After(limit):
	}

	u.stored[product] = state

	return state
}

// keysLeft are the keys that stay unused once hepos is out of the tools of going.
func (u *uninstallation) keysLeft(going []*removal) ([]keptKey, error) {
	if u.flags.logout {
		return nil, nil
	}

	stays := func(target string) bool {
		return !slices.ContainsFunc(going, func(t *removal) bool { return t.err == nil && t.Target() == target })
	}

	var (
		kept []keptKey
		// left: a tool still has something of hep's, which --logout would take out.
		left bool
	)

	for _, product := range append(fileProducts(), gateway.ProductPlugin, gateway.ProductRegistry) {
		installs, err := u.service.Installed(product, u.profile)
		if err != nil {
			return nil, err
		}

		used := false

		for _, install := range installs {
			here := stays(install.Target())
			if product == gateway.ProductRegistry {
				here = slices.ContainsFunc(install.Packages, func(p gateway.Package) bool {
					return p.Harness != "" && stays(p.Harness)
				})
			}

			left, used = left || here, used || here && install.Auth == gateway.AuthKey
		}

		// Without a key the tools used, nothing is asked: a store can take any time.
		if used || !slices.Contains(u.keyed, product) {
			continue
		}

		if state := u.storedKeyState(product); state != keyGone {
			kept = append(kept, keptKey{
				Product: product, RemoveWith: "hep key remove " + product + " --env " + u.profile.Name,
				Unchecked: state == keyUnchecked,
			})
		}
	}

	u.signInKept = ""

	if !left {
		if u.service.KeepsSignIn(u.profile) {
			u.signInKept = "hep logout --env " + u.profile.Name
		}

		for i := range kept {
			if kept[i].Product != hepm.id {
				kept[i].RemoveWith = "hep uninstall --logout --env " + u.profile.Name
			}
		}
	}

	return kept, nil
}

// keyProducts are the products whose keys tools use.
var keyProducts = []string{gateway.ProductGateway, hepm.id, gateway.ProductRegistry}

// keptLines say what of hep's own stays: the keys, and its sign-in.
func (u *uninstallation) keptLines(kept []keptKey) []string {
	lines := u.keptKeyLines(kept)
	if u.signInKept != "" {
		lines = append(
			lines,
			"hep itself stays signed in to "+heposName(u.profile)+"; `"+u.signInKept+"` signs it out.",
		)
	}

	return lines
}

// keptKeyLines say which keys stay, a line per command that deletes them.
func (u *uninstallation) keptKeyLines(kept []keptKey) []string {
	var lines []string

	for i, key := range kept {
		same := func(other keptKey) bool {
			return other.RemoveWith == key.RemoveWith && other.Unchecked == key.Unchecked
		}

		if slices.ContainsFunc(kept[:i], same) {
			continue
		}

		var names []string

		for _, other := range kept[i:] {
			if same(other) {
				names = append(names, keyNames[other.Product])
			}
		}

		line := "hep still keeps your workspace key for " + andList(names)
		if key.Unchecked {
			line = "hep could not check whether it still keeps your workspace key for " + andList(names) +
				": the credential store did not answer"
		}

		line += "; `" + key.RemoveWith + "` deletes it"
		if u.signInKept != "" && strings.Contains(key.RemoveWith, "--logout") {
			line += " and signs hep out"
		}

		lines = append(lines, line+".")
	}

	return lines
}

// deleteKeyFile deletes OpenCode's copy of the environment's key; deleted is
// whether there was one.
func deleteKeyFile(service *gateway.Service, profile gateway.Profile) (deleted bool, err error) {
	err = os.Remove(gateway.OpenCodeKeyFile(credentialsDir(service), profile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	return err == nil, err
}

// refuseLogoutWhileInstalled refuses --logout while key-mode installs of
// product outside names still use the key.
func (r *gatewayRun) refuseLogoutWhileInstalled(product string, names []string) error {
	installs, err := r.service.Installed(product, r.profile)
	if err != nil {
		return err
	}

	var remaining []string

	for _, install := range installs {
		if install.Auth == gateway.AuthKey && !slices.Contains(names, install.Target()) {
			remaining = append(remaining, install.Target())
		}
	}

	if len(remaining) > 0 {
		return errKeyInUse(remaining)
	}

	return nil
}

// ---------------------------------------------------------------- reporting

type uninstallReport struct {
	installReport

	Logout *logoutReport `json:"logout,omitempty"`
	// KeysKept are the stored keys that no tool uses any more.
	KeysKept []keptKey `json:"keys_kept,omitempty"`
	// SignInKept is the command that ends hep's own sign-in, which stays.
	SignInKept string `json:"sign_in_kept,omitempty"`
	// Registry is what went of the skills and agents from hepos Registry.
	Registry *registryUninstallReport `json:"registry,omitempty"`
}

// staying names what hep could not remove.
func (t *removal) staying() string { return "still there: " + strings.Join(t.stays, ", ") }

func (u *uninstallation) report(chosen []*removal) uninstallReport {
	report := uninstallReport{
		installReport: installReport{
			Env: u.profile.Name, Provider: u.profile.Provider, DryRun: u.flags.dryRun,
			Harnesses: make([]harnessReport, 0, len(chosen)),
		},
		Logout: u.logout, KeysKept: u.keysKept, SignInKept: u.signInKept,
	}

	if u.registry != nil {
		report.Registry = u.registry.report()
	}

	for _, t := range chosen {
		entry := harnessReport{
			ID: t.ID, Name: t.Name, Profile: t.Profile, Files: []string{}, Kept: t.kept, Removed: t.removed,
			Changed: len(t.removed) > 0,
		}

		for _, p := range t.plans {
			for _, plan := range p.Plans {
				entry.Files = append(entry.Files, plan.Files...)
			}
		}

		switch {
		case t.err != nil:
			entry.Error = t.err.Error()
		case len(t.stays) > 0:
			entry.Error = t.staying()
		}

		if t.pluginStays() {
			entry.Plugin = &pluginReport{Installed: true, RemoveWith: u.pluginCommands(t)}
		}

		report.Harnesses = append(report.Harnesses, entry)
	}

	return report
}

// print is the summary; shared are the failures outside one tool.
func (u *uninstallation) print(chosen []*removal, shared []error) error {
	var errs []error

	for _, t := range chosen {
		if t.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", u.label(t.Harness, t.Profile), t.err))
		}
	}

	errs = append(errs, shared...)

	if jsonOutput(u.cmd) {
		return errors.Join(append(errs, printJSON(u.cmd, u.report(chosen)))...)
	}

	w := u.out()

	if len(chosen) == 0 && u.registry == nil {
		fmt.Fprintln(w, "Nothing installed for --env "+u.profile.Name+".")
	}

	utf8 := style.UTF8(u.env.Source)

	for _, t := range chosen {
		icon, text := stateMarks[stateCurrent], "removed"

		switch {
		case t.err != nil:
			icon, text = failedMark, oneLine(t.err)
			if len(t.removed) > 0 {
				text += "; removed: " + strings.Join(t.removed, ", ")
			}
		case len(t.stays) > 0:
			icon, text = failedMark, "removed, but "+t.staying()
		}

		if t.pluginStays() {
			icon = keptMark

			if text += ", but " + u.keeping(t); t.foreign {
				text = u.keeping(t)
			}
		}

		fmt.Fprintf(w, "%s %-12s  %s\n", icon.in(utf8), u.label(t.Harness, t.Profile), text)
	}

	if u.registry != nil {
		u.printRegistryUninstall(u.registry)
	}

	if u.logout != nil {
		u.printLogout(u.logout)
	}

	for _, line := range u.keptLines(u.keysKept) {
		fmt.Fprintln(w, line)
	}

	return errors.Join(errs...)
}

// printDryRun shows what an uninstall would change and run.
func (u *uninstallation) printDryRun(chosen []*removal) error {
	var (
		changes []*gateway.Change
		lines   []string
		errs    []error
	)

	for _, t := range chosen {
		if t.err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", u.label(t.Harness, t.Profile), t.err))

			continue
		}

		for _, p := range t.plans {
			for _, plan := range p.Plans {
				changes, lines = append(changes, plan.Changes...), append(lines, plan.Notes...)
			}

			t.removed = append(t.removed, productPart(p.Product))
		}

		commands, edits, err := u.pluginDryRun(t)
		if err != nil {
			errs = append(errs, err)
		}

		changes = append(changes, edits...)

		if len(commands) > 0 {
			t.removed, lines = append(t.removed, pluginPart), append(lines, commands...)
		}

		if t.skills {
			t.removed = append(t.removed, skillsPart)
		}

		if t.pluginStays() {
			lines = append(lines, u.label(t.Harness, t.Profile)+": "+u.keeping(t))
		}
	}

	config, actions, err := u.registryDryRun(u.names, u.flags.force)
	if err != nil {
		errs = append(errs, err)
	}

	changes, lines = append(changes, config...), append(lines, actions...)

	if u.keysKept, err = u.keysLeft(chosen); err != nil {
		errs = append(errs, err)
	}

	if jsonOutput(u.cmd) {
		report := u.report(chosen)
		if len(actions) > 0 || len(config) > 0 {
			report.Registry = &registryUninstallReport{Actions: actions, Restored: len(config) > 0}
		}

		return errors.Join(append(errs, printJSON(u.cmd, report))...)
	}

	for _, change := range changes {
		fmt.Fprint(u.out(), gateway.Diff(change))
	}

	for _, line := range lines {
		fmt.Fprintln(u.out(), line)
	}

	if len(errs) == 0 && len(changes) == 0 && len(lines) == 0 {
		fmt.Fprintln(u.out(), "Nothing to change.")
	}

	for _, line := range u.keptLines(u.keysKept) {
		fmt.Fprintln(u.out(), line)
	}

	return errors.Join(errs...)
}

// pluginDryRun is what removing the plugin would run and what hep would edit.
func (u *uninstallation) pluginDryRun(t *removal) (lines []string, edits []*gateway.Change, err error) {
	switch {
	case len(t.packages) == 0:
		return nil, nil, nil
	case t.ID == claudeCode:
		lines, err = u.claudeDryRun(t)

		return lines, nil, err
	}

	for _, command := range t.plugin.RemoveCommands(hasPackage(t.packages, gateway.PackagePluginMarketplace)) {
		lines = append(lines, "would run: "+strings.Join(command.Args, " "))
	}

	edits, err = t.plugin.RemoveChanges()

	return lines, edits, err
}

// oneLine is err for a summary, which Execute repeats in full.
func oneLine(err error) string { return shorten(err.Error()) }
