package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/mcpbridge"
	"github.com/hepdevorg/hep-cli/internal/version"
)

// mcpProduct is a hepos product harnesses reach as one MCP server.
type mcpProduct struct {
	// endpoint is the server's MCP endpoint for a profile.
	endpoint func(profile gateway.Profile) string
	// console is where the product's keys are made.
	console func(profile gateway.Profile) string
	// id is the product and `hep mcp serve --server` value.
	id, name string
}

// hepm is hepos MCP Gateway: the workspace's third-party MCP servers.
var hepm = mcpProduct{
	id: "hepm", name: "hepos MCP Gateway",
	endpoint: func(profile gateway.Profile) string { return profile.Hepm + "/" },
	console:  func(profile gateway.Profile) string { return profile.HepmConsole },
}

// newRun is a run that stores and reads this product's own key.
func (p mcpProduct) newRun(env *Env, cmd *cobra.Command, envName string) (*gatewayRun, error) {
	return newProductRun(env, cmd, envName, p.id, p.name, p.console)
}

// newProductRun is a run that stores and reads product id's own key
// (`<id>-<env>`): hepos keys are per product. console is where its keys are
// made.
func newProductRun(
	env *Env,
	cmd *cobra.Command,
	envName, id, name string,
	console func(gateway.Profile) string,
) (*gatewayRun, error) {
	run, err := newGatewayRun(env, cmd, envName)
	if err != nil {
		return nil, err
	}

	run.key = productKey{
		credential: id + "-" + run.profile.Name, label: name, where: console(run.profile),
		install: "hep install " + id,
	}

	return run, nil
}

// keyStatus is where the run's key is stored: keyring, file, missing or
// unavailable.
func (r *gatewayRun) keyStatus() string {
	_, location, err := r.service.Store.Load(r.key.credential)

	switch {
	case err == nil:
		return string(location)
	case errors.Is(err, credentials.ErrNotFound):
		return "missing"
	default:
		return "unavailable"
	}
}

// mcpProducts are the --server values.
var mcpProducts = []mcpProduct{hepm}

func lookupMCP(id string) (mcpProduct, error) {
	for _, p := range mcpProducts {
		if p.id == id {
			return p, nil
		}
	}

	return mcpProduct{}, exit.New(exit.Usage, "unknown --server; choose hepm")
}

func (p mcpProduct) product() product {
	return product{
		id:               p.id,
		name:             p.name,
		about:            "your workspace's third-party MCP servers, as one MCP server in every harness",
		install:          p.install,
		status:           p.status,
		installCommand:   p.installCommand,
		uninstallCommand: p.uninstallCommand,
	}
}

// ---------------------------------------------------------------- serve

func mcpCommand(env *Env) *cobra.Command {
	command := &cobra.Command{
		Use:   "mcp",
		Short: "Run hepos MCP servers for coding harnesses",
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	command.AddCommand(mcpServeCommand(env))

	return command
}

func mcpServeCommand(env *Env) *cobra.Command {
	var envName, server string

	command := &cobra.Command{
		Use:   "serve",
		Short: "Serve a hepos MCP server on stdin and stdout (harnesses start this)",
		Long: "Bridges the MCP messages a harness writes on stdin to the hepos server over HTTPS, adding the " +
			"credential from hep's credential store, and writes the answers to stdout. The credential stays in " +
			"this process's memory: no configuration file, argument or log holds it.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := lookupMCP(server)
			if err != nil {
				return err
			}

			run, err := p.newRun(env, cmd, envName)
			if err != nil {
				return err
			}

			return p.serve(cmd.Context(), run)
		},
	}

	f := command.Flags()
	f.StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringVar(&server, "server", "", "The server: hepm")

	return command
}

func (p mcpProduct) serve(ctx context.Context, run *gatewayRun) error {
	// Streams stay open as long as the harness runs: no overall timeout,
	// and no redirect (it would carry the credential elsewhere).
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if hooks := run.env.Gateway; hooks != nil && hooks.HTTP != nil {
		client = hooks.HTTP
	}

	// The key hep hands the bridge, with its generation: a new one each time the
	// stored key turns out to have changed, so what the bridge learnt with the old
	// key is not used with the new one.
	var cached atomic.Pointer[mcpbridge.Credential]

	token := func(_ context.Context, renew bool) (mcpbridge.Credential, error) {
		if current := cached.Load(); current != nil && !renew {
			return *current, nil
		}

		key, _, err := run.service.Store.Load(run.key.credential)
		if err != nil {
			if errors.Is(err, credentials.ErrNotFound) {
				return mcpbridge.Credential{}, exit.New(exit.Auth, "no hep-v1- key stored for --env "+
					run.profile.Name+"; run `hep install "+p.id+" --env "+run.profile.Name+"`")
			}

			return mcpbridge.Credential{}, err
		}

		for {
			current := cached.Load()
			next := &mcpbridge.Credential{Token: string(key), Generation: 1}

			if current != nil {
				if current.Token == next.Token {
					return *current, nil
				}

				next.Generation = current.Generation + 1
			}

			if cached.CompareAndSwap(current, next) {
				return *next, nil
			}
		}
	}

	// Fail before the harness's first message when there is no key.
	if _, err := token(ctx, false); err != nil {
		return err
	}

	return mcpbridge.Serve(ctx, mcpbridge.Config{
		Endpoint:  p.endpoint(run.profile),
		HTTP:      client,
		Token:     token,
		UserAgent: "hep/" + version.Current().Version,
		Log:       run.errOut(),
	}, run.env.input(), run.out())
}

// ---------------------------------------------------------------- install

func (p mcpProduct) installCommand(env *Env) *cobra.Command {
	var flags installFlags

	command := &cobra.Command{
		Use:   p.id,
		Short: "Add " + p.name + " to the harnesses you pick",
		Long: "Adds " + p.name + " as one MCP server to each picked harness (omp, Claude Code, Codex, OpenCode, " +
			"Pi). The harness starts `hep mcp serve`, which adds your hep-v1- key from the OS " +
			"credential store, so no configuration file holds it. Existing files are backed up before the first " +
			"change; re-running changes only what differs.",
		RunE: func(cmd *cobra.Command, _ []string) error { return p.install(cmd.Context(), env, cmd, flags) },
	}

	f := command.Flags()
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&flags.harnesses, "harness", nil,
		"Harnesses to install (omp, claude-code, codex, opencode, pi); default: pick interactively")
	f.BoolVar(&flags.dryRun, "dry-run", false, "Print the changes as a diff and write nothing")
	f.BoolVar(&flags.yes, "yes", false,
		"Do not ask for confirmation; without --harness, install every supported harness")
	f.BoolVar(&flags.force, "force", false, "Overwrite managed values you changed since hep wrote them")
	f.BoolVar(&flags.keyStdin, "key-stdin", false, "Read the hep-v1- key from stdin")
	f.BoolVar(&flags.allowFile, "allow-file-storage", false,
		"Without an OS credential store, keep the key in a private mode-0600 file")

	return command
}

func (p mcpProduct) install(ctx context.Context, env *Env, cmd *cobra.Command, flags installFlags) error {
	if err := flags.checkKeyStdin(env); err != nil {
		return err
	}

	run, err := p.newRun(env, cmd, flags.envName)
	if err != nil {
		return err
	}

	selected, err := p.selectHarnesses(ctx, run, flags)
	if err != nil {
		return err
	}

	// A pasted key is read before the lock, as for the Gateway.
	key, stored, err := run.gatewayKey(flags)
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

	server := gateway.ServerFor(run.profile, p.id)

	plan, err := run.service.PlanInstall(ctx, gateway.InstallRequest{
		Profile: run.profile, Auth: gateway.AuthKey, Harnesses: selected, Force: flags.force, Product: p.id,
		Items: func(in gateway.PlanInput, d gateway.Detected) ([]gateway.Item, error) {
			return gateway.PlanMCPServer(in, d.ID, server)
		},
	})
	if err != nil {
		return err
	}

	for _, warning := range plan.Warnings {
		fmt.Fprintln(run.errOut(), "hep: warning: "+warning)
	}

	if flags.dryRun {
		return p.printPlan(run, plan, server, true)
	}

	if plan.Changed() && run.interactive() && !flags.yes {
		run.printSummary(plan.Plans)

		ok, err := run.confirm("Write these changes?")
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

	if err = run.service.Apply(plan); err != nil {
		return err
	}

	run.printKept(plan.Plans)

	return p.printPlan(run, plan, server, false)
}

// selectHarnesses resolves --harness, or asks, or (with --yes) takes every
// harness on PATH with an MCP client.
func (p mcpProduct) selectHarnesses(
	ctx context.Context,
	run *gatewayRun,
	flags installFlags,
) ([]gateway.Detected, error) {
	detected := run.service.Detect(ctx)

	switch {
	case len(flags.harnesses) > 0:
		var selected []gateway.Detected

		for _, name := range flags.harnesses {
			harness, ok := gateway.LookupHarness(strings.TrimSpace(name))
			if !ok {
				return nil, exit.New(exit.Usage, "unknown harness; choose from omp, claude-code, codex, opencode, pi")
			}

			for _, d := range detected {
				if d.ID != harness.ID {
					continue
				}

				if err := mcpSupported(d); err != nil {
					return nil, err
				}

				selected = append(selected, d)
			}
		}

		return selected, nil
	case run.interactive() && !flags.yes:
		installed, err := run.service.Installed(p.id, run.profile)
		if err != nil {
			return nil, err
		}

		return pickHarnesses(run, "Add "+p.name+" to these harnesses:", detected, installed, mcpSupported)
	case !flags.yes:
		return nil, exit.New(exit.Usage, "name the harnesses with --harness, use --yes for every supported one, "+
			"or run in a terminal to pick them")
	}

	var selected []gateway.Detected

	for _, d := range detected {
		if mcpSupported(d) == nil {
			selected = append(selected, d)
		}
	}

	if len(selected) == 0 {
		return nil, exit.New(exit.NotFound, "no supported harness found on PATH")
	}

	return selected, nil
}

// mcpSupported: every harness hep supports has an MCP client at the
// versions hep supports (Pi from 1.5.2).
func mcpSupported(d gateway.Detected) error { return supported(d, gateway.AuthKey) }

// pickHarnesses is the interactive multi-select of harnesses supported
// reports usable; they start ticked.
func pickHarnesses(
	run *gatewayRun,
	title string,
	detected []gateway.Detected,
	installed []*gateway.Install,
	supported func(gateway.Detected) error,
) ([]gateway.Detected, error) {
	ticked := make([]bool, len(detected))
	for i, d := range detected {
		ticked[i] = supported(d) == nil
	}

	state := map[string]string{}
	for _, install := range installed {
		state[install.Harness] = "installed"
		if len(gateway.Drift(install)) > 0 {
			state[install.Harness] = "installed, modified by you"
		}
	}

	w := run.errOut()

	for {
		fmt.Fprintln(w, title)

		for i, d := range detected {
			line := "[ ] " + d.Name
			if ticked[i] {
				line = "[x] " + d.Name
			}

			if err := supported(d); err != nil {
				line = " -  " + err.Error()
			} else if state[d.ID] != "" {
				line += " (" + state[d.ID] + ")"
			}

			fmt.Fprintf(w, "  %d. %s\n", i+1, line)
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
			var selected []gateway.Detected

			for i, d := range detected {
				if ticked[i] {
					selected = append(selected, d)
				}
			}

			if len(selected) > 0 {
				return selected, nil
			}

			fmt.Fprintln(w, "Tick at least one harness, or q to cancel.")

			continue
		}

		for field := range strings.FieldsSeq(strings.ReplaceAll(answer, ",", " ")) {
			n, convErr := strconv.Atoi(field)
			if convErr != nil || n < 1 || n > len(detected) {
				fmt.Fprintln(w, "Numbers between 1 and", len(detected), "only.")

				continue
			}

			if err := supported(detected[n-1]); err != nil {
				fmt.Fprintln(w, err)

				continue
			}

			ticked[n-1] = !ticked[n-1]
		}
	}
}

type mcpInstallReport struct {
	// KeyDeleted is set by uninstall --logout: whether a stored key was
	// deleted.
	KeyDeleted *bool           `json:"key_deleted,omitempty"`
	Env        string          `json:"env"`
	Product    string          `json:"product"`
	Server     string          `json:"server"`
	Harnesses  []harnessReport `json:"harnesses"`
	DryRun     bool            `json:"dry_run"`
}

func (p mcpProduct) printPlan(run *gatewayRun, plan *gateway.InstallPlan, server gateway.MCPServer, dryRun bool) error {
	report := mcpInstallReport{
		Env: run.profile.Name, Product: p.id, Server: server.Name, DryRun: dryRun,
		Harnesses: []harnessReport{},
	}

	for _, harness := range plan.Plans {
		report.Harnesses = append(report.Harnesses, harnessReport{
			ID: harness.ID, Name: harness.Name, Files: harness.Files, Changed: len(harness.Changes) > 0,
			Kept: harness.Kept,
		})
	}

	if jsonOutput(run.cmd) {
		return printJSON(run.cmd, report)
	}

	w := run.out()

	if dryRun {
		for _, harness := range plan.Plans {
			for _, change := range harness.Changes {
				fmt.Fprint(w, gateway.Diff(change))
			}
		}

		if !plan.Changed() {
			fmt.Fprintln(w, "Nothing to change.")
		}

		return nil
	}

	fmt.Fprintf(w, "%s (MCP server %s):\n", p.name, server.Name)

	for _, harness := range plan.Plans {
		status := "up to date"
		if len(harness.Changes) > 0 {
			status = "configured"
		}

		files := make([]string, 0, len(harness.Files))
		for _, file := range harness.Files {
			files = append(files, run.home(file))
		}

		fmt.Fprintf(w, "  %-12s %s: %s\n", harness.Name, status, strings.Join(files, ", "))
	}

	fmt.Fprintf(w, "Start a new session in each harness; its tools are listed under the server %s.\n", server.Name)

	return nil
}

// ---------------------------------------------------------------- uninstall

func (p mcpProduct) uninstallCommand(env *Env) *cobra.Command {
	var (
		envName                    string
		harnesses                  []string
		dryRun, yes, force, logout bool
	)

	command := &cobra.Command{
		Use:   p.id,
		Short: "Remove " + p.name + " from harnesses and restore what was there before",
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := p.newRun(env, cmd, envName)
			if err != nil {
				return err
			}

			names := make([]string, 0, len(harnesses))

			for _, name := range harnesses {
				harness, ok := gateway.LookupHarness(strings.TrimSpace(name))
				if !ok {
					return exit.New(exit.Usage, "unknown harness; choose from omp, claude-code, codex, opencode")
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

			plan, err := run.service.PlanUninstall(p.id, run.profile, names, force)
			if err != nil {
				return err
			}

			// The key is the product's, shared by every harness it is in.
			if logout && len(names) > 0 {
				if err = run.refuseLogoutWhileInstalled(p.id, names); err != nil {
					return err
				}
			}

			if dryRun {
				return p.printUninstall(run, plan, true, nil)
			}

			if plan.Changed() && run.interactive() && !yes {
				run.printSummary(plan.Plans)

				ok, err := run.confirm("Remove " + p.name + " from these files?")
				if err != nil {
					return err
				}

				if !ok {
					return exit.New(exit.OK, "cancelled; nothing was changed")
				}
			}

			if err = run.service.ApplyUninstall(plan); err != nil {
				return err
			}

			run.printKept(plan.Plans)

			var keyDeleted *bool

			if logout {
				_, _, loadErr := run.service.Store.Load(run.key.credential)
				if err = run.service.Store.Delete(run.key.credential); err != nil {
					return err
				}

				deleted := loadErr == nil
				keyDeleted = &deleted
			}

			return p.printUninstall(run, plan, false, keyDeleted)
		},
	}

	f := command.Flags()
	f.StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&harnesses, "harness", nil, "Harnesses to remove it from (default: every installed one)")
	f.BoolVar(&dryRun, "dry-run", false, "Print the changes as a diff and write nothing")
	f.BoolVar(&yes, "yes", false, "Do not ask for confirmation")
	f.BoolVar(&force, "force", false, "Restore managed values even if you changed them since hep wrote them")
	f.BoolVar(&logout, "logout", false, "Also delete the stored "+p.name+" key (refused while other harnesses "+
		"still use it)")

	return command
}

// printUninstall reports what uninstall removed; keyDeleted is set by
// --logout.
func (p mcpProduct) printUninstall(
	run *gatewayRun,
	plan *gateway.UninstallPlan,
	dryRun bool,
	keyDeleted *bool,
) error {
	report := mcpInstallReport{
		Env: run.profile.Name, Product: p.id, Server: gateway.ServerFor(run.profile, p.id).Name, DryRun: dryRun,
		Harnesses: []harnessReport{}, KeyDeleted: keyDeleted,
	}

	for _, harness := range plan.Plans {
		report.Harnesses = append(report.Harnesses, harnessReport{
			ID: harness.ID, Name: harness.Name, Files: harness.Files, Changed: len(harness.Changes) > 0,
			Kept: harness.Kept,
		})
	}

	if jsonOutput(run.cmd) {
		return printJSON(run.cmd, report)
	}

	w := run.out()

	if dryRun {
		for _, harness := range plan.Plans {
			for _, change := range harness.Changes {
				fmt.Fprint(w, gateway.Diff(change))
			}
		}
	}

	if len(plan.Plans) == 0 {
		fmt.Fprintln(w, p.name+" is not installed for --env "+run.profile.Name+".")
	}

	if !dryRun {
		for _, harness := range plan.Plans {
			fmt.Fprintf(w, "  %-12s removed\n", harness.Name)
		}
	}

	switch {
	case keyDeleted == nil:
	case *keyDeleted:
		fmt.Fprintln(w, "Deleted the stored "+p.name+" key for --env "+run.profile.Name+".")
	default:
		fmt.Fprintln(w, "No "+p.name+" key was stored for --env "+run.profile.Name+".")
	}

	return nil
}

// ---------------------------------------------------------------- status

type mcpStatusEntry struct {
	Harness     string   `json:"harness"`
	Name        string   `json:"name"`
	HepVersion  string   `json:"hep_version"`
	InstalledAt string   `json:"installed_at"`
	Files       []string `json:"files"`
	Drift       []string `json:"drift"`
	Found       bool     `json:"found"`
	Outdated    bool     `json:"outdated"`
}

type mcpStatusReport struct {
	Env      string           `json:"env"`
	Server   string           `json:"server"`
	Endpoint string           `json:"endpoint"`
	Key      string           `json:"key"`
	Installs []mcpStatusEntry `json:"installs"`
}

func (p mcpProduct) status(ctx context.Context, env *Env, cmd *cobra.Command, envName string) (any, func(), error) {
	run, err := p.newRun(env, cmd, envName)
	if err != nil {
		return nil, nil, err
	}

	installs, err := run.service.Installed(p.id, run.profile)
	if err != nil {
		return nil, nil, err
	}

	report := &mcpStatusReport{
		Env: run.profile.Name, Server: gateway.ServerFor(run.profile, p.id).Name, Endpoint: p.endpoint(run.profile),
		Installs: []mcpStatusEntry{}, Key: run.keyStatus(),
	}

	found := map[string]gateway.Detected{}
	for _, d := range run.service.Detect(ctx) {
		found[d.ID] = d
	}

	for _, install := range installs {
		d := found[install.Harness]
		entry := mcpStatusEntry{
			Harness: install.Harness, Name: d.Name, HepVersion: install.HepVersion, Files: []string{},
			Drift: gateway.Drift(install), Found: d.Found, Outdated: install.HepVersion != versionString(),
			InstalledAt: install.InstalledAt.UTC().Format("2006-01-02T15:04:05Z"),
		}

		for path := range install.Files {
			entry.Files = append(entry.Files, path)
		}

		slices.Sort(entry.Files)
		report.Installs = append(report.Installs, entry)
	}

	return report, func() { p.printStatus(run, report) }, nil
}

func (p mcpProduct) printStatus(run *gatewayRun, report *mcpStatusReport) {
	w := run.out()
	fmt.Fprintf(w, "%s (MCP server %s, %s), key: %s\n", p.name, report.Server, report.Endpoint, report.Key)

	if len(report.Installs) == 0 {
		fmt.Fprintf(w, "Nothing installed. Run `hep install %s`.\n", p.id)

		return
	}

	for _, entry := range report.Installs {
		state := "ok"

		switch {
		case !entry.Found:
			state = "harness not found on PATH"
		case len(entry.Drift) > 0:
			state = "modified: " + strings.Join(entry.Drift, "; ")
		case entry.Outdated:
			state = "installed by hep " + entry.HepVersion + "; re-run `hep install " + p.id + "`"
		}

		name := entry.Name
		if name == "" {
			name = entry.Harness
		}

		fmt.Fprintf(w, "  %-12s %s\n", name, state)
	}
}
