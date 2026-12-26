package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// Only allowlisted codes enter a report. In particular, never put an error,
// command, path, display claim or product response in a diagnostic.
type doctorReport struct {
	SchemaVersion int           `json:"schema_version"`
	Environment   string        `json:"environment"`
	Harness       string        `json:"harness"`
	Profile       string        `json:"profile,omitempty"`
	Observed      time.Time     `json:"observed_at"`
	Checks        []doctorCheck `json:"checks"`
}

type doctorCheck struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Reason string `json:"reason"`
	Source string `json:"source"`
	Action string `json:"action,omitempty"`
	Age    *int64 `json:"age_seconds,omitempty"`
	// Installed (registry.installs) is how many approved skills and agents hep
	// has a receipt for; hepos's own skills are the plugin's.
	Installed *int   `json:"installed,omitempty"`
	Workspace string `json:"workspace_id,omitempty"`
}

func finding(state, reason, source, action string) doctorCheck {
	return doctorCheck{State: state, Reason: reason, Source: source, Action: action}
}

func (d *doctorReport) add(id string, check doctorCheck) {
	check.ID = id
	d.Checks = append(d.Checks, check)
}

func (d *doctorReport) print(cmd *cobra.Command) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, d)
	}

	var text strings.Builder
	fmt.Fprintf(&text, "hep doctor: %s / %s", d.Harness, d.Environment)

	if d.Profile != "" {
		fmt.Fprintf(&text, " / profile %s", d.Profile)
	}

	fmt.Fprintf(&text, " (%s)\n", d.Observed.Format(time.RFC3339))

	for _, c := range d.Checks {
		fmt.Fprintf(&text, "%-22s %-15s %s [%s", c.ID, strings.ReplaceAll(c.State, "_", " "),
			strings.ReplaceAll(c.Reason, "_", " "), strings.ReplaceAll(c.Source, "_", " "))

		if c.Age != nil {
			fmt.Fprintf(&text, ", %ds ago", *c.Age)
		}

		text.WriteString("]")

		if c.Workspace != "" {
			fmt.Fprintf(&text, " %s", c.Workspace)
		}

		if c.Action != "" {
			fmt.Fprintf(&text, "; next: %s", strings.ReplaceAll(c.Action, "_", " "))
		}

		text.WriteByte('\n')

		if c.Reason == "workspace_mismatch" {
			text.WriteString("  Pause changes. Review the Gateway credential or switch the CLI explicitly. " +
				"A CLI switch affects all terminals in this environment, not independent grants.\n")
		}

		switch c.Reason {
		case "models_later":
			if h, _ := gateway.LookupHarness(d.Harness); c.ID == "gateway.config" {
				fmt.Fprintf(&text, "  This is no fault: %s. It keeps its own.\n", modelsLater(h))
			}
		case "default_without_settings":
			fmt.Fprintf(&text, "  Codex uses hepos by default with its web search on, which hepos refuses on some "+
				"models and plans. `hep status --env %s` names the command that turns it off.\n", d.Environment)
		case "model_not_checked":
			fmt.Fprintf(&text, "  Codex starts on the model set in its config.toml. `hep status --env %s` compares "+
				"it with the workspace hep is signed in to.\n", d.Environment)
		}
	}

	_, err := fmt.Fprint(cmd.OutOrStdout(), text.String())

	return err
}

func doctorCommand(env *Env) *cobra.Command {
	var (
		harness, environment string
		profiles             []string
		probe                bool
	)

	cmd := &cobra.Command{
		Use:   "doctor --harness <id> --env <env>",
		Short: "Diagnose one harness offline, without changing settings or signing in",
		RunE: func(cmd *cobra.Command, _ []string) error {
			h, known := gateway.LookupHarness(harness)
			if (!known || h.ID != harness) && !ownModels(harness) {
				return exit.New(exit.Usage, "choose a supported --harness; see `hep doctor --help`")
			}

			profile, err := doctorProfile(env, harness, profiles)
			if err != nil {
				return err
			}

			qa, err := cmd.Flags().GetBool("qa")
			if err != nil || environment == "" && !qa {
				return exit.New(exit.Usage, "choose --env prod or --env qa")
			}

			if err = refuseOverrides(env, cmd, "doctor checks the installed environment"); err != nil {
				return err
			}

			run, err := newGatewayRun(env, cmd, environment)
			if err != nil {
				return exit.New(exit.Failure, "cannot resolve the local configuration")
			}

			d := doctorReport{
				SchemaVersion: 1, Environment: run.profile.Name, Harness: harness, Profile: profile,
				Observed: run.service.Now().UTC(), Checks: make([]doctorCheck, 0, 28),
			}
			d.collect(run, probe)

			if err := cmd.Context().Err(); err != nil {
				return err
			}

			return d.print(cmd)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&harness, "harness", "",
		"One of claude-code, omp, pi, opencode, codex, copilot, grok, cursor, kiro, antigravity, hermes, openclaw")
	flags.StringVar(&environment, "env", "", "Environment: prod or qa")
	addOMPProfileFlag(flags, &profiles, "One omp profile (defaults to the active profile)")
	flags.BoolVar(
		&probe,
		"probe",
		false,
		"Also check Accounts and Gateway with existing hep credentials (3 seconds total)",
	)

	return cmd
}

func doctorProfile(env *Env, harness string, profiles []string) (string, error) {
	if len(profiles) == 0 {
		if harness == ompHarness {
			return gateway.ActiveOMPProfile(env.Source)
		}

		return "", nil
	}

	if harness != ompHarness || len(profiles) != 1 || profiles[0] == allOMPProfiles {
		return "", exit.New(exit.Usage, "--omp-profile selects one profile of --harness omp")
	}

	return profiles[0], gateway.CheckOMPProfile(profiles[0])
}

func (d *doctorReport) collect(r *gatewayRun, probe bool) {
	session, _, err := r.service.LoadSession(r.profile)
	cli := finding("ok", "credential_present", "credential_store", "")

	switch {
	case err != nil && !r.service.NoSignIn(r.profile, err):
		cli = finding("unavailable", "credential_unreadable", "credential_store", "check_credentials")
	case session == nil || session.Issuer != r.profile.Issuer:
		session = nil
		cli = finding("failed", "signed_out", "credential_store", "login")
	}

	d.add("cli.session", cli)

	native := finding("unavailable", "requires_running_harness", "harness", "inspect_in_harness")
	unsupported := finding("not_applicable", "no_installer", "cli", "")
	selection := native
	provider := !ownModels(d.Harness)

	var install *gateway.Install

	switch {
	case pluginProvider(d.Harness):
		d.add("plugin.registration", native)
		d.add("gateway.config", native)
		d.add("hepm.stdio", native)
		d.add("registry.installs", doctorOwnRegistry(r, d.Harness, unsupported))
	case provider:
		target := gateway.Target(d.Harness, d.Profile)

		records, err := r.service.Inspect(r.profile, target)
		if err != nil {
			for _, id := range []string{"plugin.registration", "gateway.config", "hepm.stdio", "registry.installs"} {
				d.add(id, finding("unavailable", "manifest_unreadable", "manifest", "review_configuration"))
			}
		} else {
			config, otherProvider := doctorConfig(r, records.Gateway, true)
			stdio, _ := doctorConfig(r, records.Stdio, false)

			switch {
			case otherProvider:
				selection = finding("unknown", "another_provider_configured", "settings", "inspect_in_harness")
			case d.Harness == codex && config.State == "ok":
				selection = doctorCodex(r, records.Gateway, native)
			}

			d.add("plugin.registration", doctorPlugin(r, records.Gateway, native))
			d.add("gateway.config", config)
			d.add("hepm.stdio", stdio)
			d.add("registry.installs", doctorRegistry(records.Registry, target))

			if config.State == "ok" {
				install = records.Gateway
			}
		}
	default:
		d.add("plugin.registration", native)
		d.add("gateway.config", doctorModels(d.Harness, unsupported))
		d.add("hepm.stdio", unsupported)
		d.add("registry.installs", doctorOwnRegistry(r, d.Harness, unsupported))
	}

	d.add("plugin.loaded", native)

	for _, id := range []string{"hepm.registration", "hepm.session", "hepm.workspace", "hepm.discovery", "hepm.read"} {
		d.add(id, native)
	}

	brain, render := doctorBrain(r.env)
	d.add("brain.config", brain)
	d.add("brain.render", render)
	d.add("brain.access", doctorBrainAccess(r, d.Harness))
	d.add("brain.loaded", native)

	if provider {
		d.add("registry.loaded", native)
		d.add("gateway.provider", native)
		d.add("gateway.selection", selection)
		d.add("gateway.turn", finding("skipped", "no_inference", "cli", ""))
	} else {
		loaded := unsupported
		if registry.Supports(registry.KindSkill, d.Harness) {
			loaded = native
		}

		d.add("registry.loaded", loaded)

		for _, id := range []string{"gateway.provider", "gateway.selection", "gateway.turn"} {
			d.add(id, doctorModels(d.Harness, unsupported))
		}
	}

	d.connections(r, session, install, provider, probe)
}

// doctorModels is what doctor says of the models in a harness hep sets up none for.
func doctorModels(harness string, unsupported doctorCheck) doctorCheck {
	if h, _ := gateway.LookupHarness(harness); h.ModelsLater {
		unsupported.Reason = "models_later"
	}

	return unsupported
}

// ownModels reports a harness that takes the hepos plugin but runs only its
// own models, so hep has no Gateway install for it.
func ownModels(harness string) bool {
	h, ok := gateway.LookupHarness(harness)

	return ok && h.Plan == nil && !h.PluginModels
}

func doctorConfig(r *gatewayRun, i *gateway.Install, provider bool) (doctorCheck, bool) {
	switch {
	case i == nil && provider:
		return finding("failed", "not_installed", "manifest", "review_gateway_setup"), false
	case i == nil:
		return finding("skipped", "not_installed", "manifest", ""), false
	case i.PendingWrite():
		return finding("pending", "install_incomplete", "manifest", "review_configuration"), false
	case !r.service.TargetsCurrentConfig(i, r.profile):
		return finding("unavailable", "different_config_root", "manifest", "check_config_root"), false
	}

	changed, otherProvider := i.ConfigurationChanges()
	switch {
	case changed:
		return finding("failed", "configuration_changed", "settings", "review_configuration"), otherProvider
	case !provider:
		return finding("ok", "stdio_configured", "settings", "check_for_duplicate_server"), false
	default:
		return finding("ok", "configured", "settings", ""), otherProvider
	}
}

// doctorCodex checks what Codex's configuration selects with hepos: its web
// search, and a model hep did not take from a workspace's list. Without
// either only a running Codex can tell (native).
func doctorCodex(r *gatewayRun, i *gateway.Install, native doctorCheck) doctorCheck {
	state, err := gateway.InspectCodex(i, r.profile)

	switch {
	case err != nil:
		return finding("unavailable", "settings_unreadable", "settings", "review_configuration")
	case len(state.WebSearch) > 0:
		return finding("failed", "default_without_settings", "settings", "review_gateway_setup")
	case slices.ContainsFunc(state.Models, func(m gateway.CodexModel) bool { return !m.Written }):
		return finding("unknown", "model_not_checked", "settings", "check_with_status")
	default:
		return native
	}
}

func doctorPlugin(r *gatewayRun, i *gateway.Install, native doctorCheck) doctorCheck {
	if i == nil || i.Harness != claudeCode || i.Scope != gateway.ScopeUser || i.PendingWrite() ||
		!r.service.TargetsCurrentConfig(i, r.profile) {
		return native
	}

	home, err := r.service.Source.Home()
	if err != nil {
		return finding("unavailable", "settings_unreadable", "settings", "review_configuration")
	}

	plugin, err := gateway.ReadClaudeState(i, r.profile, home)
	switch {
	case err != nil:
		return finding("unavailable", "settings_unreadable", "settings", "review_configuration")
	case !plugin.Registered:
		return finding("failed", "not_registered", "settings", "review_plugin")
	case !plugin.Enabled:
		return finding("failed", "disabled", "settings", "review_plugin")
	default:
		return finding("ok", "enabled", "settings", "")
	}
}

// doctorOwnRegistry is the Registry check of a harness without a hep install
// of the Gateway.
func doctorOwnRegistry(r *gatewayRun, harness string, unsupported doctorCheck) doctorCheck {
	if !registry.Supports(registry.KindSkill, harness) {
		return unsupported
	}

	records, err := r.service.Inspect(r.profile, harness)
	if err != nil {
		return finding("unavailable", "manifest_unreadable", "manifest", "review_configuration")
	}

	return doctorRegistry(records.Registry, harness)
}

func doctorRegistry(i *gateway.Install, target string) doctorCheck {
	installed := 0
	result := finding("ok", "empty", "manifest", "")
	result.Installed = &installed

	if i == nil {
		return result
	}

	for _, p := range i.Packages {
		if p.Harness == target {
			if p.Pending {
				return finding("pending", "install_incomplete", "manifest", "review_configuration")
			}

			result.Reason = "installed"

			if !fromPlugin(p) {
				installed++
			}
		}
	}

	return result
}

func doctorBrain(env *Env) (config, render doctorCheck) {
	skipped := finding("skipped", "configuration_unconfirmed", "checkout", "")

	root, err := openBrainCheckout(env)
	if err != nil {
		return finding("unavailable", "no_accessible_checkout", "checkout", ""), skipped
	}

	defer func() {
		if root.root.Close() != nil {
			config, render = finding("unavailable", "checkout_unreadable", "checkout", ""), skipped
		}
	}()

	if _, err = root.root.Lstat(brainConfigName); errors.Is(err, fs.ErrNotExist) {
		return finding("skipped", "not_configured", "checkout", ""), skipped
	}

	cfg, err := brainCommittedConfig(root)
	if errors.Is(err, errBrainOff) {
		return finding("skipped", "turned_off", "checkout", ""), skipped
	}

	if err != nil {
		return finding("failed", "invalid_configuration", "checkout", "review_brain_config"), skipped
	}

	config = finding("ok", "configured", "checkout", "")

	agents, err := root.read(cfg.Outputs.Agents)
	if err != nil {
		return config, finding("unavailable", "output_unreadable", "checkout", "review_brain_config")
	}

	start, _, valid := brainBlockSpan(cfg.Outputs.Agents, agents.bytes, brainAgentsOwner)
	switch {
	case !valid:
		return config, finding("failed", "invalid_managed_block", "checkout", "review_brain_config")
	case start < 0:
		return config, finding("skipped", "no_managed_block", "checkout", "check_brain_sync")
	default:
		return config, finding("ok", "managed_block_present", "checkout", "check_brain_sync")
	}
}
