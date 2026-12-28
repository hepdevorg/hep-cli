package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"golang.org/x/mod/semver"

	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// product is one section of `hep status`: what is installed for the
// environment, as its JSON report and as text.
type product struct {
	status   func(ctx context.Context, env *Env, cmd *cobra.Command, envName string) (report any, show func(), err error)
	id, name string
}

func products() []product {
	return []product{
		{id: gateway.ProductGateway, name: "hepos Gateway", status: gatewayStatus},
		{id: gateway.ProductPlugin, name: "hepos plugin", status: pluginStatus},
		{id: hepm.id, name: hepm.name, status: hepm.status},
		{id: gateway.ProductRegistry, name: registryName, status: registryStatus},
		{id: gateway.ProductBrain, name: brainAccessName, status: brainAccessStatus},
	}
}

func statusCommand(env *Env) *cobra.Command {
	var envName string

	command := &cobra.Command{
		Use:   "status",
		Short: "Show what hep set up, per tool",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return showStatus(cmd.Context(), env, cmd, envName)
		},
	}

	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")

	return command
}

// showStatus prints every product's status: text, or with --json one document
// keyed by product ID.
func showStatus(ctx context.Context, env *Env, cmd *cobra.Command, envName string) error {
	var errs []error

	reports := map[string]any{}

	for _, p := range products() {
		report, show, err := p.status(ctx, env, cmd, envName)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.name, err))

			continue
		}

		reports[p.id] = report

		if !jsonOutput(cmd) {
			show()
		}
	}

	if err := errors.Join(errs...); err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, reports)
	}

	return nil
}

func gatewayStatus(ctx context.Context, env *Env, cmd *cobra.Command, envName string) (any, func(), error) {
	run, err := newGatewayRun(env, cmd, envName)
	if err != nil {
		return nil, nil, err
	}

	report, err := run.collectStatus(ctx)
	if err != nil {
		return nil, nil, err
	}

	return report, func() { run.printStatus(report) }, nil
}

// pluginStatusEntry is the hepos plugin in one tool.
type pluginStatusEntry struct {
	Harness string `json:"harness"`
	Name    string `json:"name"`
	// Profile is omp's profile.
	Profile string `json:"profile,omitempty"`
	Version string `json:"version,omitempty"`
	// Known is false when hep could not read the tool's plugins; the other
	// fields then say nothing.
	Known     bool `json:"known"`
	Installed bool `json:"installed"`
	// Current is whether hep install has nothing to do for it, and Outdated
	// whether it would update it.
	Current  bool `json:"current"`
	Outdated bool `json:"outdated,omitempty"`
	// Pin is the tag or commit the person keeps it at.
	Pin string `json:"pin,omitempty"`
	// Mismatched is whether Claude Code does not load it, for its marketplace's entry.
	Mismatched bool `json:"mismatched,omitempty"`
	// leave: it is missing, and Claude Code's marketplace is the person's own.
	leave bool
	// Twice names a second copy of the plugin.
	Twice string `json:"twice,omitempty"`
	// ModelsLater: the tool gets no hepos models yet, which is no fault.
	ModelsLater bool `json:"models_later,omitempty"`
}

type pluginStatusReport struct {
	Env     string              `json:"env"`
	ID      string              `json:"id"`
	Plugins []pluginStatusEntry `json:"plugins"`
}

// pluginStatus lists the tools found that have the plugin, or hep's models
// without it.
func pluginStatus(ctx context.Context, env *Env, cmd *cobra.Command, envName string) (any, func(), error) {
	run, err := newGatewayRun(env, cmd, envName)
	if err != nil {
		return nil, nil, err
	}

	home, err := run.service.Source.Home()
	if err != nil {
		return nil, nil, err
	}

	profiles, _, err := run.ompProfiles(nil)
	if err != nil {
		return nil, nil, err
	}

	report := &pluginStatusReport{
		Env: run.profile.Name, ID: gateway.ClaudePlugin(run.profile), Plugins: []pluginStatusEntry{},
	}

	for _, d := range run.service.Detect(ctx) {
		targets := []gateway.Detected{d}

		if d.ID == ompHarness {
			targets = nil
			for _, profile := range profiles {
				targets = append(targets, d.WithProfile(profile))
			}
		}

		for _, d := range targets {
			plugin, ok := gateway.PluginFor(run.service.Source, home, run.profile, d)
			if !ok || !d.Found {
				continue
			}

			models, err := run.record(gateway.ProductGateway, d.Target())
			if err != nil {
				return nil, nil, err
			}

			// Status looks nothing up; an earlier install may have.
			known := knownPlugin(run.env)
			plugin.Want(known, semver.Compare(known, gateway.MinPlugin) >= 0)

			status := plugin.Status()
			if !status.Installed && models == nil {
				continue
			}

			report.Plugins = append(report.Plugins, pluginStatusEntry{
				Harness:   d.ID,
				Name:      d.Name,
				Profile:   d.Profile,
				Version:   shorten(status.Version),
				Known:     status.Known,
				Installed: status.Installed,
				Current:   status.Current,
				Outdated:  status.Outdated, Pin: shorten(status.Pin), leave: status.Leave && !status.Installed,
				Mismatched: status.Mismatched,
				Twice:      shorten(status.Twice), ModelsLater: d.ModelsLater,
			})
		}
	}

	return report, func() { run.printPluginStatus(report) }, nil
}

func (r *gatewayRun) printPluginStatus(report *pluginStatusReport) {
	w := r.out()
	fmt.Fprintf(w, "%s (%s)\n", r.env.styleOf(w).Named("hepos plugin"), report.ID)

	for _, entry := range report.Plugins {
		state := "ok"

		switch {
		case !entry.Known:
			state = "hep could not read the tool's plugins"
		case entry.leave:
			state = ownMarketplace(report.ID)
		case !entry.Installed:
			state = "not installed; run `hep install`"
		case entry.Mismatched:
			state = "not loaded: Claude Code's settings name another source for its marketplace than it was added " +
				"from; run `hep install`"
		case entry.Outdated:
			state = "outdated; run `hep install`"
		case !entry.Current:
			state = "from its former repository; run `hep install`"
		case entry.Pin != "":
			state = "stays at " + entry.Pin + ", as you set it"
		case entry.Twice != "":
			state = "there twice: " + entry.Twice + "; remove one of them"
		}

		if entry.ModelsLater {
			state += "; hepos models are not in " + entry.Name + " yet"
		}

		fmt.Fprintf(w, "  %-12s %-8s %s\n", gateway.Label(entry.Name, entry.Profile), entry.Version,
			commandHints(r.cmd, state))
	}
}
