package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const brainAccessName = "hepos Brain reads"

// reads is `hep brain reads`, which lets Claude Code use Brain's read tools and
// read command without asking, or takes that back. The hepos panel runs it; a
// person has `hep install` and `hep uninstall`. It widens a permission, so it
// is a command of its own that nothing else runs.
func (c *brainCommands) reads() *cobra.Command {
	command := &cobra.Command{
		Use:    "reads",
		Short:  "Let Claude Code read Brain without asking, or make it ask again",
		Hidden: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return refuseOverrides(c.env, cmd, "hep brain reads writes permissions for the compiled --env hosts")
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	command.AddCommand(c.allowReads(), c.askReads())

	return command
}

type brainAccessReport struct {
	Env  string `json:"env"`
	File string `json:"file"`
	// Error is why the settings could not be read.
	Error string   `json:"error,omitempty"`
	Drift []string `json:"drift"`
	// Kept are backups hep leaves for the person to compare and remove.
	Kept []gateway.KeptBackup `json:"kept,omitempty"`
	// RemovedFrom are the settings files of an earlier install in another
	// configuration directory, which lose hep's rules.
	RemovedFrom []string            `json:"removed_from,omitempty"`
	Tools       []gateway.BrainTool `json:"tools"`
	Installed   bool                `json:"installed"`
	Changed     bool                `json:"changed,omitempty"`
	DryRun      bool                `json:"dry_run,omitempty"`
}

type brainAccessFlags struct {
	harnesses          []string
	dryRun, yes, force bool
}

func (flags *brainAccessFlags) add(command *cobra.Command, harness, force string) {
	f := command.Flags()
	f.StringSliceVar(&flags.harnesses, "harness", nil, harness)
	f.BoolVar(&flags.dryRun, "dry-run", false, "Print the changes as a diff and write nothing")
	f.BoolVar(&flags.yes, "yes", false, "Do not ask for confirmation")
	f.BoolVar(&flags.force, "force", false, force)
	hide(f, "force")
}

// checkHarnesses refuses every harness but Claude Code.
func (flags *brainAccessFlags) checkHarnesses() error {
	for _, name := range flags.harnesses {
		harness, ok := gateway.LookupHarness(strings.TrimSpace(name))

		switch {
		case !ok:
			return exit.New(exit.Usage, "unknown harness; hep pre-approves Brain reads only in claude-code")
		case harness.ID != claudeCode:
			return exit.New(exit.Blocked, "hep pre-approves Brain reads only in Claude Code; set "+harness.Name+
				"'s own tool permissions instead")
		}
	}

	return nil
}

func (c *brainCommands) allowReads() *cobra.Command {
	var flags brainAccessFlags

	command := &cobra.Command{
		Use:   "allow",
		Short: "Let Claude Code read Brain without asking",
		Long: "Adds one permission rule for each of the hepos plugin's four Brain read tools (brain_recall, " +
			"brain_search, brain_related and brain_get), and one for the command `hep brain recall --env <env>`, " +
			"which agents run without them, to permissions.allow in Claude Code's user settings, so Claude Code uses " +
			"them without asking. Every other tool and command, including the ones that write to Brain, still asks. It " +
			"shows the exact rules first. A rule you already have stays yours, and a deny or ask rule of yours " +
			"wins. `hep brain reads ask` removes only what hep added.",
		RunE: func(cmd *cobra.Command, _ []string) error { return c.installAccess(cmd, flags) },
	}

	flags.add(command, "The harness: claude-code (required)", "Add back rules you removed since hep wrote them")

	return command
}

func (c *brainCommands) installAccess(cmd *cobra.Command, flags brainAccessFlags) error {
	ctx := cmd.Context()

	if err := flags.checkHarnesses(); err != nil {
		return err
	}

	if len(flags.harnesses) == 0 {
		return exit.New(exit.Usage, "name the harness: hep brain reads allow --harness claude-code")
	}

	run, err := newGatewayRun(c.env, cmd, c.envName)
	if err != nil {
		return err
	}

	detected := run.service.Detect(ctx)
	claude := detected[slices.IndexFunc(detected, func(d gateway.Detected) bool { return d.ID == claudeCode })]

	if err = installable(claude, gateway.AuthKey); err != nil {
		return err
	}

	if !flags.dryRun {
		unlock, err := run.service.Lock()
		if err != nil {
			return err
		}

		defer unlock()
	}

	report, err := run.brainAccess()
	if err != nil {
		return err
	}

	plan, err := run.service.PlanInstall(ctx, gateway.InstallRequest{
		Product: gateway.ProductBrain, Profile: run.profile, Scope: gateway.ScopeUser, Force: flags.force,
		Harnesses: []gateway.Detected{claude},
		Items: func(gateway.PlanInput, gateway.Detected) ([]gateway.Item, error) {
			return gateway.PlanBrainAccess(report.File, report.Tools), nil
		},
	})
	if err != nil {
		return err
	}

	report.RemovedFrom = leftFiles(plan.Plans, report.File)
	asks := !flags.dryRun && !flags.yes && plan.Changed() && run.interactive()

	if asks || !jsonOutput(cmd) {
		run.printBrainAccessPlan(report)
	}

	if flags.dryRun {
		return run.printBrainAccessDryRun(report, plan.Plans)
	}

	if !plan.Changed() {
		// The person may have taken a rule over: hep's record follows.
		if report.Installed {
			if err = run.service.Apply(plan); err != nil {
				return err
			}

			run.printKept(plan.Plans)

			if report, err = run.brainAccess(); err != nil {
				return err
			}
		}

		if err = run.service.SetBrainAsks(run.profile, false); err != nil {
			return err
		}

		return run.printBrainAccessDone(report, "Nothing to change.")
	}

	if !flags.yes {
		if !asks {
			return exit.New(exit.Usage, "this changes what Claude Code may do without asking; review the rules with "+
				"--dry-run, and add --yes after the person agreed")
		}

		ok, err := run.confirm(ctx, "Change these permissions?")
		if err != nil {
			return err
		}

		if !ok {
			return exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	if err = run.service.Apply(plan); err != nil {
		return err
	}

	if err = run.service.SetBrainAsks(run.profile, false); err != nil {
		return err
	}

	run.printKept(plan.Plans)

	if report, err = run.brainAccess(); err != nil {
		return err
	}

	report.Changed, report.Kept = true, plan.Plans[0].Kept
	report.RemovedFrom = leftFiles(plan.Plans, report.File)

	home, err := run.service.Source.Home()
	if err != nil {
		return err
	}

	plugin := gateway.ClaudePlugin(run.profile)
	if registration, err := gateway.ReadClaudeRegistration(run.service.Source, home); err == nil &&
		!slices.Contains(registration.Plugins, plugin) {
		fmt.Fprintln(run.errOut(), "hep: Claude Code does not have the "+plugin+" plugin yet, which brings these "+
			"tools; run `"+run.setUpCommand(claudeCode, "")+"`")
	}

	return run.printBrainAccessDone(
		report,
		"Updated "+run.home(report.File)+". Start a new Claude Code session to use it.",
	)
}

// leftFiles are the settings files other than file that the plans take hep's
// rules out of: an earlier install's, in another configuration directory.
func leftFiles(plans []gateway.HarnessPlan, file string) []string {
	var files []string

	for _, plan := range plans {
		for _, change := range plan.Changes {
			if change.Path != file {
				files = append(files, change.Path)
			}
		}
	}

	return files
}

func (r *gatewayRun) brainAccess() (*brainAccessReport, error) {
	install, err := r.record(gateway.ProductBrain, claudeCode)
	if err != nil {
		return nil, err
	}

	report := &brainAccessReport{
		Env: r.profile.Name, Installed: install != nil, Drift: []string{}, Tools: []gateway.BrainTool{},
	}

	if install != nil {
		report.Drift = append(report.Drift, gateway.Drift(install)...)
	}

	file, tools, err := r.service.BrainAccess(r.profile, install)
	report.File, report.Tools = file, append(report.Tools, tools...)

	return report, err
}

// printBrainAccessPlan shows the exact rules and what happens to each.
func (r *gatewayRun) printBrainAccessPlan(report *brainAccessReport) {
	w := r.errOut()
	fmt.Fprintf(w, "Claude Code may use these without asking (permissions.allow in %s):\n", r.home(report.File))

	for _, tool := range report.Tools {
		fmt.Fprintf(w, "  %s: %s\n", tool.Rule, planBrainTool(tool))
	}

	for _, file := range report.RemovedFrom {
		fmt.Fprintf(w, "hep keeps these rules in one Claude Code configuration, so it removes its own from %s\n",
			r.home(file))
	}
}

func planBrainTool(tool gateway.BrainTool) string {
	leftOut := "not added"
	if tool.Managed {
		leftOut = "remove"
	}

	switch {
	case tool.State == gateway.AccessDenied:
		return leftOut + "; your deny rule " + tool.By + " wins"
	case tool.State == gateway.AccessAsks:
		return leftOut + "; your ask rule " + tool.By + " wins"
	case tool.State == gateway.AccessUnset:
		return "add"
	case tool.Managed:
		return "already added by hep"
	default:
		return "already allowed by your rule " + tool.By
	}
}

func (r *gatewayRun) printBrainAccessDryRun(report *brainAccessReport, plans []gateway.HarnessPlan) error {
	report.DryRun = true
	report.Changed = slices.ContainsFunc(plans, func(p gateway.HarnessPlan) bool { return len(p.Changes) > 0 })

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	var err error

	for _, plan := range plans {
		for _, change := range plan.Changes {
			_, writeErr := io.WriteString(r.out(), gateway.Diff(change))
			err = errors.Join(err, writeErr)
		}
	}

	if !report.Changed {
		_, err = fmt.Fprintln(r.out(), "Nothing to change.")
	}

	return err
}

func (r *gatewayRun) printBrainAccessDone(report *brainAccessReport, text string) error {
	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	_, err := fmt.Fprintln(r.out(), text)

	return err
}

func (c *brainCommands) askReads() *cobra.Command {
	var flags brainAccessFlags

	command := &cobra.Command{
		Use:   "ask",
		Short: "Make Claude Code ask again before it reads Brain",
		Long: "Removes the permission rules hep added to Claude Code's user settings, so Claude Code " +
			"asks again before it reads Brain. Rules of your own stay.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := flags.checkHarnesses(); err != nil {
				return err
			}

			run, err := newGatewayRun(c.env, cmd, c.envName)
			if err != nil {
				return err
			}

			return run.uninstallBrainAccess(cmd.Context(), flags)
		},
	}

	flags.add(command, "The harness: claude-code (default)", "Restore the settings file even if it was deleted")

	return command
}

func (r *gatewayRun) uninstallBrainAccess(ctx context.Context, flags brainAccessFlags) error {
	if !flags.dryRun {
		unlock, err := r.service.Lock()
		if err != nil {
			return err
		}

		defer unlock()
	}

	plan, err := r.service.PlanUninstall(gateway.ProductBrain, r.profile, nil, flags.force)
	if err != nil {
		return err
	}

	report, err := r.brainAccess()
	if err != nil {
		return err
	}

	if flags.dryRun {
		return r.printBrainAccessDryRun(report, plan.Plans)
	}

	if len(plan.Plans) == 0 {
		if err = r.service.SetBrainAsks(r.profile, true); err != nil {
			return err
		}

		return r.printBrainAccessDone(report, "hep added no Brain permissions for --env "+r.profile.Name+".")
	}

	if plan.Changed() && r.interactive() && !flags.yes {
		r.printSummary(plan.Plans)

		ok, err := r.confirm(ctx, "Remove hep's Brain permissions?")
		if err != nil {
			return err
		}

		if !ok {
			return exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	if err = r.service.ApplyUninstall(plan); err != nil {
		return err
	}

	if err = r.service.SetBrainAsks(r.profile, true); err != nil {
		return err
	}

	r.printKept(plan.Plans)

	if report, err = r.brainAccess(); err != nil {
		return err
	}

	report.Changed, report.Kept = plan.Changed(), plan.Plans[0].Kept

	return r.printBrainAccessDone(report, "Removed hep's Brain permissions from Claude Code.")
}

// ---------------------------------------------------------------- hep install

// missingBrainRules reports whether Claude Code is among tools, gets the plugin
// and asks before it uses one of Brain's read tools. Rules the person decided on
// (a deny or ask rule, one of hep's they removed, `hep brain reads ask`) are not
// missing.
func (s *setup) missingBrainRules(tools []*tool) (bool, error) {
	if !slices.ContainsFunc(tools, func(t *tool) bool {
		return t.ID == claudeCode && t.plugin != nil && t.err == nil
	}) {
		return false, nil
	}

	if asks, err := s.service.BrainAsks(s.profile); err != nil || asks {
		return false, err
	}

	report, err := s.brainAccess()
	if err != nil {
		return false, err
	}

	missing := false

	for _, rule := range report.Tools {
		if rule.State != gateway.AccessUnset {
			continue
		}

		if rule.Managed {
			return false, nil
		}

		missing = true
	}

	return missing, nil
}

// noteBrainRules says that Claude Code keeps asking: only a person's yes in a
// terminal changes what it may do.
func (s *setup) noteBrainRules(missing bool) {
	if missing {
		fmt.Fprintf(s.errOut(), "hep: Claude Code asks before it reads Brain; to change that, run `hep install --env "+
			"%s` in a terminal\n", s.profile.Name)
	}
}

// allowBrainReads lets Claude Code use Brain's read tools and read command
// without asking. The caller holds the gateway lock and has the person's yes.
func (s *setup) allowBrainReads(ctx context.Context, t *tool) error {
	report, err := s.brainAccess()
	if err != nil {
		return err
	}

	plan, err := s.service.PlanInstall(ctx, gateway.InstallRequest{
		Product: gateway.ProductBrain, Profile: s.profile, Scope: gateway.ScopeUser,
		Harnesses: []gateway.Detected{t.Detected},
		Items: func(gateway.PlanInput, gateway.Detected) ([]gateway.Item, error) {
			return gateway.PlanBrainAccess(report.File, report.Tools), nil
		},
	})
	if err != nil {
		return err
	}

	if err = s.service.Apply(plan); err != nil {
		return err
	}

	t.changed = t.changed || plan.Changed()
	s.keep(t, plan.Plans)

	return nil
}

func brainAccessStatus(_ context.Context, env *Env, cmd *cobra.Command, envName string) (any, func(), error) {
	run, err := newGatewayRun(env, cmd, envName)
	if err != nil {
		return nil, nil, err
	}

	report, err := run.brainAccess()
	if report == nil {
		return nil, nil, err
	}

	// Settings hep cannot read must not hide the other products' status.
	if err != nil {
		report.Error = err.Error()
	}

	asks, asksErr := run.service.BrainAsks(run.profile)
	if asksErr != nil {
		return nil, nil, asksErr
	}

	return report, func() {
		state := "asks before it reads Brain; `hep install --env " + report.Env + "` in a terminal lets it read " +
			"without asking"
		if asks {
			state = "asks before it reads Brain, as you chose; `hep brain reads allow --harness " + claudeCode + " --env " +
				report.Env + "` lets it read without asking"
		}

		switch {
		case report.Error != "":
			state = report.Error
		case len(report.Drift) > 0:
			state = "modified: " + strings.Join(report.Drift, "; ")
		case report.Installed || slices.ContainsFunc(report.Tools, func(t gateway.BrainTool) bool {
			return t.State != gateway.AccessUnset
		}):
			states := make([]string, 0, len(report.Tools))
			for _, tool := range report.Tools {
				states = append(states, tool.Tool+" "+strings.ReplaceAll(string(tool.State), "_", " "))
			}

			state = strings.Join(states, ", ")
		}

		fmt.Fprintf(run.out(), "%s\n  %-12s %s\n", env.styleOf(run.out()).Named(brainAccessName), "Claude Code", state)
	}, nil
}

// doctorBrainAccess is what Claude Code's user settings show of Brain's read
// tools and read command. Project and managed rules can still add to them.
func doctorBrainAccess(r *gatewayRun, harness string) doctorCheck {
	if harness != claudeCode {
		return finding("not_applicable", "no_installer", "cli", "")
	}

	records, err := r.service.Inspect(r.profile, harness)
	if err != nil {
		return finding("unavailable", "manifest_unreadable", "manifest", "review_configuration")
	}

	if i := records.Brain; i != nil {
		switch {
		case i.PendingWrite():
			return finding("pending", "install_incomplete", "manifest", "review_configuration")
		case !r.service.TargetsCurrentConfig(i, r.profile):
			return finding("unavailable", "different_config_root", "manifest", "check_config_root")
		}
	}

	_, tools, err := r.service.BrainAccess(r.profile, records.Brain)
	if err != nil {
		return finding("unavailable", "settings_unreadable", "settings", "review_configuration")
	}

	has := func(match func(gateway.BrainTool) bool) bool { return slices.ContainsFunc(tools, match) }

	switch {
	case has(func(t gateway.BrainTool) bool {
		return t.State == gateway.AccessDenied || t.State == gateway.AccessAsks
	}):
		return finding("skipped", "restricted_by_rule", "settings", "review_permissions")
	case has(func(t gateway.BrainTool) bool { return t.Managed && t.State == gateway.AccessUnset }):
		return finding("failed", "configuration_changed", "settings", "review_configuration")
	case has(func(t gateway.BrainTool) bool { return t.State == gateway.AccessUnset }):
		return finding("skipped", "approval_required", "settings", "approve_brain_reads")
	default:
		return finding("ok", "preapproved", "settings", "")
	}
}
