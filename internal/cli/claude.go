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

// modelRefreshBudget bounds a model refresh, which the hepos plugin's session
// hook runs in the background.
const modelRefreshBudget = 3 * time.Second

// listModels lists the gateway's models with credential: the key, or an access
// token.
func (r *gatewayRun) listModels(ctx context.Context, credential []byte) ([]gateway.Model, error) {
	models, skipped, err := gateway.FetchModels(ctx, r.service.HTTP, r.profile, credential, "hep-cli")
	for _, id := range skipped {
		fmt.Fprintf(r.errOut(), "hep: skipped a model with an invalid ID: %q\n", id)
	}

	return models, err
}

// listLoginModels is listModels with hep's sign-in.
func (r *gatewayRun) listLoginModels(ctx context.Context) ([]gateway.Model, error) {
	minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceGateway, "", "")
	if err != nil {
		return nil, err
	}

	return r.listModels(ctx, []byte(minted.Access.Token))
}

// listKeyModels is listModels with the stored key.
func (r *gatewayRun) listKeyModels(ctx context.Context) ([]gateway.Model, error) {
	key, err := r.usableKey()
	if err != nil {
		return nil, err
	}

	return r.listModels(ctx, key)
}

// usableKey is the stored key, or how to store one.
func (r *gatewayRun) usableKey() ([]byte, error) {
	key, found, err := r.storedKey()

	switch {
	case err != nil:
		return nil, err
	case !found:
		return nil, exit.New(exit.Auth, "no "+r.key.label+" hep_ key stored for --env "+r.profile.Name+
			"; "+r.key.remedy)
	case !gateway.ScopedKeyShape(key):
		return nil, r.retiredKey()
	}

	return key, nil
}

// refreshCommand is the model refresh of harness id.
func (r *gatewayRun) refreshCommand(id string) string {
	return "hep gateway refresh --harness " + id + " --env " + r.profile.Name
}

// claudeRegistration is what registerClaudePlugin did: whether Claude Code
// ran, and the marketplace and plugin it added that were not there before, which
// the install records so uninstall removes only those.
type claudeRegistration struct {
	// failed is the command of Claude Code that did not work.
	failed error
	added  []gateway.Package
	ran    bool
	// kept: the marketplace is still added from its former repository.
	kept bool
}

// claudePluginCommands add the hepos marketplace and install the
// environment's plugin with Claude Code's own commands.
func claudePluginCommands(profile gateway.Profile) []gateway.PluginCommand {
	return []gateway.PluginCommand{
		{Args: []string{"claude", "plugin", "marketplace", "add", gateway.ClaudeMarketplaceRepo}},
		{Args: []string{"claude", "plugin", "install", gateway.ClaudePlugin(profile), "--scope", "user"}},
	}
}

// registerClaudePlugin adds the hepos marketplace and installs the
// environment's plugin with Claude Code's own commands, where they are missing.
// Claude Code installs a plugin only from a marketplace it has added (declaring
// it in settings is not enough), and adding one rewrites its settings entry
// without autoUpdate; so this runs before hep plans the settings it writes,
// which then add autoUpdate.
func (r *gatewayRun) registerClaudePlugin(ctx context.Context, t *tool) (claudeRegistration, error) {
	var done claudeRegistration

	// What the person confirmed must still be what hep planned on, even
	// though hep plans again once Claude Code has changed its settings.
	if err := t.plan.Plans[0].Unchanged(); err != nil {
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

	plugin := gateway.ClaudePlugin(r.profile)
	managed := t.models != nil && gateway.ClaudeMarketplaceManaged(t.models)
	moved := false

	// Claude Code writes its own entry for a marketplace it adds: hep's entry
	// steps aside for it.
	if before.Former() || managed && !before.Moved() {
		done.ran = true

		if moved, done.failed, err = r.moveClaudeMarketplace(ctx, t.Path, home, before); err != nil || !moved {
			done.kept = true

			return done, err
		}
	}

	if managed && slices.Contains(before.Installed, plugin) {
		return done, nil
	}

	added := []gateway.Package{
		{Kind: gateway.PackageClaudeMarketplace, Name: gateway.ClaudeMarketplace},
		{Kind: gateway.PackageClaudePlugin, Name: plugin},
	}
	had := []bool{
		before.Marketplace,
		slices.Contains(before.Installed, plugin) || (!managed && slices.Contains(before.Plugins, plugin)),
	}

	for i, command := range claudePluginCommands(r.profile) {
		if (moved || managed) && added[i].Kind == gateway.PackageClaudeMarketplace {
			continue
		}

		done.ran = true

		if failed := r.runSlow(ctx, t.Path, command.Args[1:]...); failed != "" {
			done.failed = exit.New(exit.Failure, "the hepos plugin was not installed: `"+
				strings.Join(command.Args, " ")+"` failed ("+failed+"); run `"+r.setUpCommand(claudeCode, "")+
				"` again")

			break
		}

		if !had[i] {
			added[i].Harness, added[i].Source = claudeCode, gateway.ClaudeMarketplaceRepo
			done.added = append(done.added, added[i])
		}
	}

	return done, nil
}

// runSlow runs a tool with pluginLimit and returns the first line of why it
// failed ("" when it did not).
func (r *gatewayRun) runSlow(ctx context.Context, path string, args ...string) string {
	ctx, cancel := context.WithTimeout(ctx, pluginLimit)
	defer cancel()

	out, err := r.service.Run(ctx, path, args...)
	if err == nil {
		return ""
	}

	return shorten(firstLine(string(out), err.Error()))
}

// moveClaudeMarketplace makes Claude Code take the hepos marketplace from
// ClaudeMarketplaceRepo instead of its former repository, with its own
// commands, and updates the plugins installed from it. They stay installed,
// with their data and sign-ins: removing the marketplace would delete them.
// It reports false and why, and leaves everything as it was, when Claude Code
// cannot add the new one.
func (r *gatewayRun) moveClaudeMarketplace(
	ctx context.Context, claude, home string, before gateway.ClaudeRegistration,
) (moved bool, failed, err error) {
	if before.Former() {
		fmt.Fprintf(r.errOut(), "hep: the hepos plugin is now in %s; moving Claude Code to it…\n",
			gateway.ClaudeMarketplaceRepo)
	}

	move, err := r.service.BeginClaudeMarketplaceMove(home)
	if err != nil {
		return false, nil, err
	}

	add := []string{"plugin", "marketplace", "add", gateway.ClaudeMarketplaceRepo}
	if failed := r.runSlow(ctx, claude, add...); failed != "" {
		// Claude Code can fail, or be stopped, after it added it.
		after, err := gateway.ReadClaudeRegistration(r.service.Source, home)
		if err != nil || !after.Moved() {
			return false, exit.New(exit.Failure, "`claude "+strings.Join(add, " ")+"` failed ("+failed+
				"); Claude Code keeps the plugin it has, without new versions. To try again, run `"+
				r.setUpCommand(claudeCode, "")+"`"), errors.Join(err, move.Undo())
		}
	}

	if err := move.Finish(); err != nil {
		return true, nil, err
	}

	for _, plugin := range before.Installed {
		if failed := r.runSlow(ctx, claude, "plugin", "update", plugin); failed != "" {
			fmt.Fprintf(r.errOut(), "hep: `claude plugin update %s` failed (%s); Claude Code updates it by itself "+
				"later\n", plugin, failed)
		}
	}

	return true, nil, nil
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

// claudeRemoveCommands are the arguments of Claude Code's own commands that
// uninstall the plugin and remove the marketplace hep added with install.
func claudeRemoveCommands(install *gateway.Install) [][]string {
	var commands [][]string

	if install.Harness != claudeCode {
		return nil
	}

	for _, p := range install.Packages {
		if p.Kind == gateway.PackageClaudePlugin {
			commands = append(commands, []string{"plugin", "uninstall", p.Name, "--scope", "user"})
		}
	}

	if slices.ContainsFunc(install.Packages, func(p gateway.Package) bool {
		return p.Kind == gateway.PackageClaudeMarketplace
	}) {
		commands = append(commands, []string{"plugin", "marketplace", "remove", gateway.ClaudeMarketplace})
	}

	return commands
}

// claudeDryRun is claudeRemoveCommands without the removal of a marketplace
// that a plugin which stays uses.
func (r *gatewayRun) claudeDryRun(install *gateway.Install) ([][]string, error) {
	commands := claudeRemoveCommands(install)
	if len(commands) == 0 {
		return nil, nil
	}

	home, err := r.service.Source.Home()
	if err != nil {
		return nil, err
	}

	registered, err := gateway.ReadClaudeRegistration(r.service.Source, home)
	if err != nil {
		return nil, err
	}

	stays := slices.ContainsFunc(registered.Plugins, func(plugin string) bool {
		return !slices.ContainsFunc(commands, func(args []string) bool { return slices.Contains(args, plugin) })
	})

	return slices.DeleteFunc(commands, func(args []string) bool { return stays && args[1] == "marketplace" }), nil
}

// unregisterClaudePlugin undoes registerClaudePlugin for a removed install of
// Claude Code, once hep restored its settings: it uninstalls the plugin hep
// installed, and removes the marketplace hep added while no other hepos plugin
// uses it, with Claude Code's own commands. What was there before hep stays.
func (r *gatewayRun) unregisterClaudePlugin(ctx context.Context, t *removal, install *gateway.Install) error {
	for _, args := range claudeRemoveCommands(install) {
		if !t.Found {
			fmt.Fprintf(r.errOut(), "hep: claude is not on PATH; if you still use it, run `claude %s`\n",
				strings.Join(args, " "))

			continue
		}

		if args[1] == "marketplace" {
			home, err := r.service.Source.Home()
			if err != nil {
				return err
			}

			// Removing a marketplace uninstalls every plugin from it.
			left, err := gateway.ReadClaudeRegistration(r.service.Source, home)
			if err != nil {
				return err
			}

			if len(left.Plugins) > 0 {
				fmt.Fprintf(r.errOut(), "hep: kept the %s marketplace, which %s still use\n", gateway.ClaudeMarketplace,
					strings.Join(left.Plugins, " and "))

				continue
			}
		}

		if failed := r.runSlow(ctx, t.Path, args...); failed != "" {
			fmt.Fprintf(r.errOut(), "hep: `claude %s` failed (%s)\n", strings.Join(args, " "), failed)
		}
	}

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

// ---------------------------------------------------------------- hep gateway refresh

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

func gatewayRefreshCommand(env *Env) *cobra.Command {
	var envName, id string

	command := &cobra.Command{
		Use:   "refresh",
		Short: "Rewrite the models hep wrote for Claude Code or Copilot CLI from the gateway",
		Long: "Rewrites only the models hep wrote for one tool that does not list the Gateway's itself, from " +
			"the gateway's current listing, with that install's credential and scope. It takes at most 3 seconds; " +
			"when the gateway does not answer, nothing changes and it succeeds.",
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return refuseOverrides(env, cmd, "hep gateway refresh writes harness configuration for the compiled "+
				"--env hosts")
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return refreshModels(cmd.Context(), env, cmd, strings.TrimSpace(id), envName)
		},
	}

	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	command.Flags().StringVar(&id, "harness", "", "The tool: claude-code or copilot")

	return command
}

// refreshModels rewrites only the models hep wrote for one harness from the
// gateway's current listing, with the recorded install's credential and
// scope. It is bounded by modelRefreshBudget; when the gateway cannot be
// reached in time it changes nothing and succeeds.
func refreshModels(ctx context.Context, env *Env, cmd *cobra.Command, id, envName string) error {
	harness, _ := gateway.LookupHarness(id)

	only := gateway.ModelValue(harness.ID)
	if only == nil {
		return exit.New(exit.Usage, "hep refreshes the models it wrote for Claude Code or Copilot CLI; name one with "+
			"--harness claude-code or --harness copilot")
	}

	run, err := newGatewayRun(env, cmd, envName)
	if err != nil {
		return err
	}

	run.key.remedy = keyRemedy(run.profile, harness.ID)

	install, err := run.record(gateway.ProductGateway, harness.ID)
	if err != nil {
		return err
	}

	if install == nil {
		return exit.New(exit.NotFound, "hepos Gateway is not set up in "+harness.Name+" for --env "+run.profile.Name+
			"; run `"+run.setUpCommand(harness.ID, "")+"`")
	}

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
			"`"+run.setUpCommand(harness.ID, "")+"` to move it here")
	}

	ctx, cancel := context.WithTimeout(ctx, modelRefreshBudget)
	defer cancel()

	report := &modelsReport{Env: run.profile.Name, Mapped: map[string]string{}}

	list := run.listLoginModels
	if install.Auth == gateway.AuthKey {
		list = run.listKeyModels
	}

	models, err := list(ctx)

	switch {
	case exit.CodeOf(err) == exit.Auth:
		return err
	case exit.CodeOf(err) == exit.Blocked:
		return run.skipRefresh(harness, report, err.Error())
	case err != nil:
		return run.skipRefresh(harness, report, "the gateway did not answer: "+err.Error())
	}

	deadline, _ := ctx.Deadline()

	unlock, err := run.service.LockWithin(time.Until(deadline))
	if exit.CodeOf(err) == exit.Blocked {
		return run.skipRefresh(harness, report, err.Error())
	}

	if err != nil {
		return err
	}

	defer unlock()

	version, _ := gateway.ParseVersion(install.HarnessVersion)

	plan, err := run.service.PlanInstall(ctx, gateway.InstallRequest{
		Product: gateway.ProductGateway, Profile: run.profile, Auth: install.Auth, Scope: install.Scope,
		Harnesses: []gateway.Detected{{Harness: harness, Version: version, Found: true, Known: true}},
		Models:    models, Only: only,
	})
	if changed, ok := errors.AsType[*gateway.ChangedError](err); ok {
		return exit.New(exit.Conflict, changed.What()+"\nrun `"+run.setUpCommand(harness.ID, "")+
			" --force` to overwrite them")
	}

	if err != nil {
		return err
	}

	for _, warning := range plan.Warnings {
		fmt.Fprintln(run.errOut(), "hep: warning: "+warning)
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

// noteClaudeContext says which context window an install set for the models
// Claude Code does not recognise, and whose it is: the others compact at it too.
func (r *gatewayRun) noteClaudeContext(plan *gateway.InstallPlan) {
	model, ok := gateway.ClaudeContext(plan.Request.Models)
	if !ok || !slices.ContainsFunc(plan.Plans, func(p gateway.HarnessPlan) bool { return p.ManagesClaudeContext() }) {
		return
	}

	fmt.Fprintf(r.errOut(), "hep: in Claude Code, non-Claude models get a %d-token context window, the smallest among "+
		"them (%s); to change it, edit CLAUDE_CODE_MAX_CONTEXT_TOKENS and hep keeps your value\n",
		model.ContextLength, model.Name)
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
