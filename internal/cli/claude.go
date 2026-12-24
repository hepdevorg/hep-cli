package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// claudeCode is Claude Code's harness ID.
const claudeCode = "claude-code"

// modelRefreshBudget bounds a model refresh (--models-only), which the
// hepos plugin's session hook runs in the background.
const modelRefreshBudget = 3 * time.Second

// listModels lists the gateway's models with the credential of auth: the
// stored key, or an access token from hep's sign-in.
func (r *gatewayRun) listModels(ctx context.Context, auth string) ([]gateway.Model, error) {
	var credential []byte

	if auth == gateway.AuthKey {
		key, found, err := r.storedKey()

		switch {
		case err != nil:
			return nil, err
		case !found:
			return nil, exit.New(exit.Auth, "no "+r.key.label+" hep_ key stored for --env "+r.profile.Name+
				"; run `hep install gateway --auth key --env "+r.profile.Name+"`")
		case !gateway.ScopedKeyShape(key):
			return nil, r.retiredKey()
		}

		credential = key
	} else {
		minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceGateway, "", "")
		if err != nil {
			return nil, err
		}

		credential = []byte(minted.Access.Token)
	}

	models, skipped, err := gateway.FetchModels(ctx, r.service.HTTP, r.profile, credential, "hep-cli")
	for _, id := range skipped {
		fmt.Fprintf(r.errOut(), "hep: skipped a model with an invalid ID: %q\n", id)
	}

	return models, err
}

// modelHarnesses are the harnesses of selected whose models hep writes and
// refreshes, because they do not list the gateway's themselves.
func modelHarnesses(selected []gateway.Detected) []gateway.Detected {
	var listed []gateway.Detected

	for _, d := range selected {
		if gateway.ModelValue(d.ID) != nil {
			listed = append(listed, d)
		}
	}

	return listed
}

// refreshCommand is the model refresh of harness id.
func (r *gatewayRun) refreshCommand(id string) string {
	return "hep install gateway --harness " + id + " --env " + r.profile.Name + " --models-only"
}

// loginModels lists the models for a login-mode install of modelHarnesses
// with hep's sign-in, and reports whether they stay unlisted (also when
// selected has none of them). Unlisted, the install leaves the models it
// would write as they are, and says so.
func (r *gatewayRun) loginModels(
	ctx context.Context,
	selected []gateway.Detected,
) (models []gateway.Model, unlisted bool) {
	harnesses := modelHarnesses(selected)
	if len(harnesses) == 0 {
		return nil, true
	}

	models, err := r.listModels(ctx, gateway.AuthLogin)
	if err != nil {
		for _, d := range harnesses {
			fmt.Fprintf(r.errOut(), "hep: warning: %s's models were left as they were: %s; once signed in, "+
				"run `%s`\n", d.Name, err, r.refreshCommand(d.ID))
		}

		return nil, true
	}

	return models, false
}

// claudeUserPlan is the user-scope Claude Code plan of plan, if any.
func claudeUserPlan(plan *gateway.InstallPlan) (*gateway.HarnessPlan, bool) {
	i := slices.IndexFunc(plan.Plans, func(p gateway.HarnessPlan) bool { return p.ID == claudeCode })
	if i < 0 || plan.Request.Scope == gateway.ScopeProject {
		return nil, false
	}

	return &plan.Plans[i], true
}

// claudeRegistration is what registerClaudePlugin did: whether Claude Code
// ran (its settings changed, so the caller plans again) and the marketplace
// and plugin it added that were not there before, which the install records
// so uninstall removes only those.
type claudeRegistration struct {
	added []gateway.Package
	ran   bool
	// kept: the marketplace is still added from its former repository.
	kept bool
}

// registerClaudePlugin adds the hepos marketplace and installs the
// environment's plugin with Claude Code's own commands, when plan sets up
// Claude Code at user scope and hep does not manage the marketplace there
// yet. Claude Code installs a plugin only from a marketplace it has added
// (declaring it in settings is not enough), and adding one rewrites its
// settings entry without autoUpdate; so this runs before hep plans the
// settings it writes, which then add autoUpdate.
func (r *gatewayRun) registerClaudePlugin(ctx context.Context, plan *gateway.InstallPlan) (claudeRegistration, error) {
	var done claudeRegistration

	claude, ok := claudeUserPlan(plan)
	if !ok {
		return done, nil
	}

	// What the person confirmed must still be what hep planned on, even
	// though hep plans again once Claude Code has changed its settings.
	if err := claude.Unchanged(); err != nil {
		return done, err
	}

	home, err := r.service.Source.Home()
	if err != nil {
		return done, err
	}

	before, err := gateway.ReadClaudeRegistration(r.service.Source, home)
	if err != nil {
		return done, err
	}

	moved := false

	if before.Former() && claude.Path != "" {
		done.ran = true

		if moved, err = r.moveClaudeMarketplace(ctx, claude.Path, home, before); err != nil || !moved {
			done.kept = true

			return done, err
		}
	}

	installs, err := r.service.Installed(gateway.ProductGateway, r.profile)
	if err != nil {
		return done, err
	}

	plugin := gateway.ClaudePlugin(r.profile)
	managed := slices.ContainsFunc(installs, func(i *gateway.Install) bool {
		return i.Harness == claudeCode && gateway.ClaudeMarketplaceManaged(i)
	})

	// An install whose move failed enabled the plugin without installing it.
	if managed && (!moved || slices.Contains(before.Installed, plugin)) {
		return done, nil
	}

	if claude.Path == "" {
		fmt.Fprintf(r.errOut(), "hep: claude is not on PATH; hep declares the %s marketplace and enables %s in "+
			"Claude Code's settings; if Claude Code does not list the plugin, run `/plugin marketplace add %s` "+
			"in Claude Code\n", gateway.ClaudeMarketplace, plugin, gateway.ClaudeMarketplaceRepo)

		return done, nil
	}

	for _, step := range []struct {
		pkg    gateway.Package
		args   []string
		before bool
	}{
		{
			gateway.Package{Kind: gateway.PackageClaudeMarketplace, Name: gateway.ClaudeMarketplace},
			[]string{"plugin", "marketplace", "add", gateway.ClaudeMarketplaceRepo},
			before.Marketplace,
		},
		{
			gateway.Package{Kind: gateway.PackageClaudePlugin, Name: plugin},
			[]string{"plugin", "install", plugin, "--scope", "user"},
			slices.Contains(before.Installed, plugin) || (!managed && slices.Contains(before.Plugins, plugin)),
		},
	} {
		if moved && step.pkg.Kind == gateway.PackageClaudeMarketplace {
			continue
		}

		done.ran = true

		if out, err := r.service.Run(ctx, claude.Path, step.args...); err != nil {
			fmt.Fprintf(r.errOut(), "hep: `claude %s` failed (%s); once it works, run `claude plugin install "+
				"%s --scope user`, or `/plugin marketplace add %s` in Claude Code\n", strings.Join(step.args, " "),
				shorten(firstLine(string(out), err.Error())), plugin, gateway.ClaudeMarketplaceRepo)

			break
		}

		if !step.before {
			step.pkg.Harness, step.pkg.Source = claudeCode, gateway.ClaudeMarketplaceRepo
			done.added = append(done.added, step.pkg)
		}
	}

	return done, nil
}

// claudeMoveLimit bounds each command of a move: Claude Code clones the
// marketplace, for which it allows itself two minutes.
const claudeMoveLimit = 3 * time.Minute

// runSlow runs Claude Code with claudeMoveLimit and returns the first line of
// why it failed ("" when it did not).
func (r *gatewayRun) runSlow(ctx context.Context, claude string, args ...string) string {
	ctx, cancel := context.WithTimeout(ctx, claudeMoveLimit)
	defer cancel()

	out, err := r.service.Run(ctx, claude, args...)
	if err == nil {
		return ""
	}

	return shorten(firstLine(string(out), err.Error()))
}

// moveClaudeMarketplace makes Claude Code take the hepos marketplace from
// ClaudeMarketplaceRepo instead of its former repository, with its own
// commands, and updates the plugins installed from it. They stay installed,
// with their data and sign-ins: removing the marketplace would delete them.
// It reports false, and leaves everything as it was, when Claude Code cannot
// add the new one.
func (r *gatewayRun) moveClaudeMarketplace(
	ctx context.Context, claude, home string, before gateway.ClaudeRegistration,
) (bool, error) {
	fmt.Fprintf(r.errOut(), "hep: the hepos plugin is now in %s; moving Claude Code to it…\n",
		gateway.ClaudeMarketplaceRepo)

	move, err := r.service.BeginClaudeMarketplaceMove(home)
	if err != nil {
		return false, err
	}

	add := []string{"plugin", "marketplace", "add", gateway.ClaudeMarketplaceRepo}
	if failed := r.runSlow(ctx, claude, add...); failed != "" {
		// Claude Code can fail, or be stopped, after it added it.
		after, err := gateway.ReadClaudeRegistration(r.service.Source, home)
		if err != nil || !after.Moved() {
			fmt.Fprintf(r.errOut(), "hep: `claude %s` failed (%s); Claude Code keeps the plugin it has, without new "+
				"versions. To try again, run `hep install gateway --harness %s --env %s`\n",
				strings.Join(add, " "), failed, claudeCode, r.profile.Name)

			return false, errors.Join(err, move.Undo())
		}
	}

	if err := move.Finish(); err != nil {
		return true, err
	}

	for _, plugin := range before.Installed {
		if failed := r.runSlow(ctx, claude, "plugin", "update", plugin); failed != "" {
			fmt.Fprintf(r.errOut(), "hep: `claude plugin update %s` failed (%s); Claude Code updates it by itself "+
				"later\n", plugin, failed)
		}
	}

	fmt.Fprintln(r.errOut(), "hep: moved; restart Claude Code to use the current plugin")

	return true, nil
}

// recordClaudePlugin adds to the Claude Code install's record what
// registerClaudePlugin added, keeping what an earlier registration
// recorded. The caller holds the gateway lock and has applied the install.
func (r *gatewayRun) recordClaudePlugin(done claudeRegistration) error {
	if len(done.added) == 0 {
		return nil
	}

	installs, err := r.service.Installed(gateway.ProductGateway, r.profile)
	if err != nil {
		return err
	}

	var packages []gateway.Package

	if i := slices.IndexFunc(installs, func(i *gateway.Install) bool { return i.Harness == claudeCode }); i >= 0 {
		packages = slices.Clone(installs[i].Packages)
	}

	for _, p := range done.added {
		if !slices.ContainsFunc(
			packages,
			func(q gateway.Package) bool { return q.Kind == p.Kind && q.Name == p.Name },
		) {
			packages = append(packages, p)
		}
	}

	return r.service.SetPackages(gateway.ProductGateway, r.profile, claudeCode, packages)
}

// unregisterClaudePlugin undoes registerClaudePlugin for removed installs of
// Claude Code, once hep restored their settings: it uninstalls the plugin
// hep installed, and removes the marketplace hep added while no other hepos
// plugin uses it, with Claude Code's own commands. What was there before
// hep stays.
func (r *gatewayRun) unregisterClaudePlugin(ctx context.Context, removed []*gateway.Install) error {
	var added []gateway.Package

	home, err := r.service.Source.Home()
	if err != nil {
		return err
	}

	for _, install := range removed {
		if install.Harness != claudeCode {
			continue
		}

		added = append(added, install.Packages...)
	}

	marketplace := slices.ContainsFunc(added, func(p gateway.Package) bool {
		return p.Kind == gateway.PackageClaudeMarketplace
	})
	plugins := slices.DeleteFunc(slices.Clone(added), func(p gateway.Package) bool {
		return p.Kind != gateway.PackageClaudePlugin
	})

	if !marketplace && len(plugins) == 0 {
		return nil
	}

	detected := r.service.Detect(ctx)

	i := slices.IndexFunc(detected, func(d gateway.Detected) bool { return d.ID == claudeCode && d.Found })
	if i < 0 {
		for _, p := range plugins {
			fmt.Fprintf(r.errOut(), "hep: claude is not on PATH; uninstall %s in Claude Code: /plugin uninstall %s\n",
				p.Name, p.Name)
		}

		if marketplace {
			fmt.Fprintf(r.errOut(), "hep: claude is not on PATH; once no hepos plugin is left, remove the "+
				"marketplace in Claude Code: /plugin marketplace remove %s\n", gateway.ClaudeMarketplace)
		}

		return nil
	}

	claude := detected[i]

	run := func(args ...string) {
		if out, err := r.service.Run(ctx, claude.Path, args...); err != nil {
			fmt.Fprintf(r.errOut(), "hep: `claude %s` failed (%s)\n", strings.Join(args, " "),
				shorten(firstLine(string(out), err.Error())))
		}
	}

	for _, p := range plugins {
		run("plugin", "uninstall", p.Name, "--scope", "user")
	}

	if !marketplace {
		return nil
	}

	// Removing a marketplace uninstalls every plugin from it.
	left, err := gateway.ReadClaudeRegistration(r.service.Source, home)
	if err != nil {
		return err
	}

	if len(left.Plugins) > 0 {
		fmt.Fprintf(r.errOut(), "hep: kept the %s marketplace, which %s still use\n", gateway.ClaudeMarketplace,
			strings.Join(left.Plugins, " and "))

		return nil
	}

	run("plugin", "marketplace", "remove", gateway.ClaudeMarketplace)

	return nil
}

// finishClaude completes a user-scope Gateway install of Claude Code in
// plan: it removes the hepos MCP Gateway server hep added to Claude Code
// before (the hepos plugin serves it now, signed in by Claude Code itself).
// The caller holds the gateway lock.
func (r *gatewayRun) finishClaude(plan *gateway.InstallPlan) error {
	if _, ok := claudeUserPlan(plan); !ok {
		return nil
	}

	return r.dropClaudeHepm()
}

// dropClaudeHepm uninstalls hepos MCP Gateway from Claude Code for this
// environment, when hep installed it there.
func (r *gatewayRun) dropClaudeHepm() error {
	installs, err := r.service.Installed(hepm.id, r.profile)
	if err != nil {
		return err
	}

	if !slices.ContainsFunc(installs, func(install *gateway.Install) bool { return install.Harness == claudeCode }) {
		return nil
	}

	plan, err := r.service.PlanUninstall(hepm.id, r.profile, []string{claudeCode}, false)
	if exit.CodeOf(err) == exit.Conflict {
		fmt.Fprintf(r.errOut(), "hep: warning: you changed hep's %s server in Claude Code, so hep left it; the "+
			"hepos plugin serves it now: hep uninstall %s --harness claude-code --env %s --force\n",
			hepm.name, hepm.id, r.profile.Name)

		return nil
	}

	if err != nil {
		return err
	}

	if err = r.service.ApplyUninstall(plan); err != nil {
		return err
	}

	r.printKept(plan.Plans)
	fmt.Fprintf(r.errOut(), "hep: removed hep's %s server from Claude Code; the %s plugin serves it now\n",
		hepm.name, gateway.ClaudePlugin(r.profile))

	return nil
}

// firstLine is the first non-empty line of text, else fallback.
func firstLine(text, fallback string) string {
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}

	return fallback
}

// ---------------------------------------------------------------- --models-only

// modelsReport is the result of a model refresh.
type modelsReport struct {
	// Mapped is the gateway model of each Claude Code alias, by its env setting.
	Mapped map[string]string `json:"mapped"`
	// Skipped says why nothing was refreshed (the gateway did not answer).
	Skipped string `json:"skipped,omitempty"`
	Env     string `json:"env"`
	// ContextTokens is the context window hep set for the models Claude Code
	// does not recognise; absent when it set none.
	ContextTokens int64 `json:"context_tokens,omitempty"`
	// Rows is how many other models the picker lists.
	Rows    int  `json:"rows"`
	Changed bool `json:"changed"`
}

// runModelsOnly rewrites only the models hep wrote for one harness from the
// gateway's current listing, with the recorded install's credential and
// scope. It is bounded by modelRefreshBudget; when the gateway cannot be
// reached in time it changes nothing and succeeds.
func runModelsOnly(ctx context.Context, env *Env, cmd *cobra.Command, flags installFlags) error {
	var harness gateway.Harness
	if len(flags.harnesses) == 1 {
		harness, _ = gateway.LookupHarness(strings.TrimSpace(flags.harnesses[0]))
	}

	only := gateway.ModelValue(harness.ID)
	if only == nil {
		return exit.New(
			exit.Usage,
			"--models-only refreshes the models hep wrote for Claude Code or Copilot CLI; use it "+
				"with --harness claude-code or --harness copilot",
		)
	}

	for _, name := range []string{"auth", "scope", "key-stdin", "opencode-key-file", "make-default", "omp-profile"} {
		if cmd.Flags().Changed(name) {
			return exit.New(exit.Usage, "--models-only keeps the install's own settings; leave out --"+name)
		}
	}

	run, err := newGatewayRun(env, cmd, flags.envName)
	if err != nil {
		return err
	}

	installs, err := run.service.Installed(gateway.ProductGateway, run.profile)
	if err != nil {
		return err
	}

	i := slices.IndexFunc(installs, func(install *gateway.Install) bool { return install.Harness == harness.ID })
	if i < 0 {
		return exit.New(exit.NotFound, "hepos Gateway is not set up in "+harness.Name+" for --env "+run.profile.Name+
			"; run `hep install gateway --harness "+harness.ID+" --env "+run.profile.Name+"`")
	}

	install := installs[i]

	// A project install's settings are in its project, wherever this runs.
	if root, ok := gateway.ClaudeProjectRoot(install); ok {
		run.service.Cwd = root
		if err = run.service.CheckProjectScope(); err != nil {
			return err
		}
	}

	// Models without the providers beside them stop a harness from starting.
	if !run.service.TargetsCurrentConfig(install, run.profile) {
		files := slices.Sorted(maps.Keys(install.Files))
		for i := range files {
			files[i] = run.home(files[i])
		}

		return exit.New(exit.Blocked, "hepos Gateway is set up in "+strings.Join(files, ", ")+", not in the "+
			harness.Name+" configuration this environment selects, so its models were left as they were; run "+
			"`hep install gateway --harness "+harness.ID+" --env "+run.profile.Name+"` to move it here")
	}

	ctx, cancel := context.WithTimeout(ctx, modelRefreshBudget)
	defer cancel()

	report := &modelsReport{Env: run.profile.Name, Mapped: map[string]string{}}

	models, err := run.listModels(ctx, install.Auth)

	switch {
	case exit.CodeOf(err) == exit.Auth:
		return err
	case exit.CodeOf(err) == exit.Blocked:
		return run.skipRefresh(harness, report, err.Error())
	case err != nil:
		return run.skipRefresh(harness, report, "the gateway did not answer: "+err.Error())
	}

	if !flags.dryRun {
		deadline, _ := ctx.Deadline()

		unlock, err := run.service.LockWithin(time.Until(deadline))
		if exit.CodeOf(err) == exit.Blocked {
			return run.skipRefresh(harness, report, err.Error())
		}

		if err != nil {
			return err
		}

		defer unlock()
	}

	version, _ := gateway.ParseVersion(install.HarnessVersion)

	plan, err := run.service.PlanInstall(ctx, gateway.InstallRequest{
		Product: gateway.ProductGateway, Profile: run.profile, Auth: install.Auth, Scope: install.Scope,
		Harnesses: []gateway.Detected{{Harness: harness, Version: version, Found: true, Known: true}},
		Models:    models, Only: only, Force: flags.force,
	})
	if err != nil {
		return err
	}

	for _, warning := range plan.Warnings {
		fmt.Fprintln(run.errOut(), "hep: warning: "+warning)
	}

	if flags.dryRun {
		return run.printInstallPlan(plan, true)
	}

	if err = run.service.Apply(plan); err != nil {
		return err
	}

	run.printKept(plan.Plans)

	report.Rows, report.Changed = len(models), plan.Changed()

	if harness.ID == claudeCode {
		run.warnNoClaudeModel(models)

		setup := gateway.ClaudeSetup(models, run.profile.Display)
		report.Mapped, report.Rows = setup.Mapped, len(setup.Rows)

		if install.Scope == gateway.ScopeProject {
			report.Rows = 0
		}

		if model, ok := gateway.ClaudeContext(models); ok && plan.Plans[0].ManagesClaudeContext() {
			report.ContextTokens = model.ContextLength
		}
	}

	return run.printModels(harness, report)
}

// skipRefresh reports a model refresh that changed nothing because of why.
func (r *gatewayRun) skipRefresh(harness gateway.Harness, report *modelsReport, why string) error {
	report.Skipped = why
	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	fmt.Fprintln(r.errOut(), "hep: "+harness.Name+"'s models were left as they were; "+why)

	return nil
}

// warnNoClaudeModel says Claude Code's built-in rows will not work when the
// gateway listed models but no Claude one, so no alias could be mapped.
func (r *gatewayRun) warnNoClaudeModel(models []gateway.Model) {
	if len(models) == 0 || len(gateway.ClaudeSetup(models, "").Mapped) > 0 {
		return
	}

	fmt.Fprintf(r.errOut(), "hep: warning: your %s workspace has no Claude model, so Claude Code's built-in "+
		"Opus, Sonnet and Haiku rows won't work until one is enabled\n", r.profile.Display)
}

// printClaudeContext says which context window an install set for the models
// Claude Code does not recognise, and whose it is: the others compact at it too.
func (r *gatewayRun) printClaudeContext(plan *gateway.InstallPlan) {
	model, ok := gateway.ClaudeContext(plan.Request.Models)
	if !ok || !slices.ContainsFunc(plan.Plans, func(p gateway.HarnessPlan) bool { return p.ManagesClaudeContext() }) {
		return
	}

	fmt.Fprintf(r.out(), "  %-12s non-Claude models get a %d-token context window, the smallest among them (%s); to "+
		"change it, edit CLAUDE_CODE_MAX_CONTEXT_TOKENS and hep keeps your value\n", "", model.ContextLength, model.Name)
}

// printModels prints a model refresh as one line.
func (r *gatewayRun) printModels(harness gateway.Harness, report *modelsReport) error {
	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	if !report.Changed {
		_, err := fmt.Fprintln(r.out(), harness.Name+"'s models are up to date.")

		return err
	}

	if harness.ID != claudeCode {
		_, err := fmt.Fprintf(r.out(), "%s's models updated (%d in /model); restart it to use them.\n", harness.Name,
			report.Rows)

		return err
	}

	mapped := make([]string, 0, len(gateway.ClaudeAliases))

	for _, alias := range gateway.ClaudeAliases {
		if id, ok := report.Mapped[alias.Variable]; ok {
			mapped = append(mapped, alias.Alias+" "+id)
		}
	}

	window := ""
	if report.ContextTokens > 0 {
		window = fmt.Sprintf("; %d-token context for non-Claude models", report.ContextTokens)
	}

	_, err := fmt.Fprintf(r.out(), "Claude Code's models updated (%s; %d more in /model%s); restart Claude Code to "+
		"use them.\n", strings.Join(mapped, ", "), report.Rows, window)

	return err
}

// ---------------------------------------------------------------- Brain

// claudeSetUp reports whether hepos Gateway is installed in Claude Code
// for envName.
func claudeSetUp(env *Env, cmd *cobra.Command, envName string) bool {
	run, err := newGatewayRun(env, cmd, envName)
	if err != nil {
		return false
	}

	installs, err := run.service.Installed(gateway.ProductGateway, run.profile)

	return err == nil && slices.ContainsFunc(installs, func(i *gateway.Install) bool { return i.Harness == claudeCode })
}

// ---------------------------------------------------------------- status

// claudeMapped is one alias mapping of a Claude Code install.
type claudeMapped struct {
	// Served is whether the gateway lists Model; absent when the listing
	// could not be read.
	Served   *bool  `json:"served,omitempty"`
	Alias    string `json:"alias"`
	Variable string `json:"variable"`
	Model    string `json:"model"`
}

// claudePluginStatus is the hepos plugin's registration in Claude Code.
type claudePluginStatus struct {
	ID          string `json:"id"`
	Marketplace string `json:"marketplace"`
	Registered  bool   `json:"registered"`
	Enabled     bool   `json:"enabled"`
}

// claudeStatus adds a Claude Code install's settings to entry: its helper,
// mapped models (checked against served when it is not nil) and plugin.
func (r *gatewayRun) claudeStatus(entry *statusEntry, install *gateway.Install, served []gateway.Model) {
	home, err := r.service.Source.Home()
	if err != nil {
		return
	}

	state, err := gateway.ReadClaudeState(install, r.profile, home)
	if err != nil {
		return
	}

	entry.Scope = install.Scope
	if entry.Scope == "" {
		entry.Scope = gateway.ScopeUser
	}

	helper := state.APIKeyHelper
	entry.APIKeyHelper = &helper
	mappedModels := []claudeMapped{}
	entry.MappedModels = &mappedModels

	for _, alias := range gateway.ClaudeAliases {
		id, ok := state.Mapped[alias.Variable]
		if !ok {
			continue
		}

		mapped := claudeMapped{Alias: alias.Alias, Variable: alias.Variable, Model: id}

		if served != nil {
			listed := slices.ContainsFunc(served, func(m gateway.Model) bool { return m.ID == id })
			mapped.Served = &listed
		}

		mappedModels = append(mappedModels, mapped)
	}

	if entry.Scope == gateway.ScopeUser {
		_, marketplace, _ := strings.Cut(state.Plugin, "@")
		entry.Plugin = &claudePluginStatus{
			ID: state.Plugin, Marketplace: marketplace, Registered: state.Registered, Enabled: state.Enabled,
		}
	}
}
