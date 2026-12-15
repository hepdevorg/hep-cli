package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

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
	// id is the product and `hep mcp serve --server` value; audience is the
	// audience of hep's sign-in its tokens are minted for in login mode;
	// about is the picker's line.
	id, name, audience, about string
	// loginOnly: the product takes only a person's access token, so it runs
	// on hep's sign-in alone: no key mode, no key.
	loginOnly bool
}

// hepm is hepos MCP Gateway: the workspace's third-party MCP servers.
var hepm = mcpProduct{
	id: "hepm", name: "hepos MCP Gateway", audience: gateway.AudienceHepm,
	about:    "your workspace's third-party MCP servers, as one MCP server in every harness",
	endpoint: func(profile gateway.Profile) string { return profile.Hepm + "/" },
}

// suite is the hepos Suite MCP router: the workspace's hepos products'
// tools. Its origin is also its audience (accounts ADR 0011), and it takes
// only a person's access token.
var suite = mcpProduct{
	id: "suite", name: "hepos Suite MCP", audience: gateway.AudienceSuite, loginOnly: true,
	about:    "your workspace's hepos products' tools, as one MCP server in every harness (on hep's sign-in)",
	endpoint: func(profile gateway.Profile) string { return profile.Suite + "/" },
}

// newRun is a run that stores and reads this product's own key; a
// login-only product's run has none, and its key helpers (loadKey, saveKey,
// deleteKey) refuse rather than touch the store.
func (p mcpProduct) newRun(env *Env, cmd *cobra.Command, envName string) (*gatewayRun, error) {
	if p.loginOnly {
		run, err := newGatewayRun(env, cmd, envName)
		if err != nil {
			return nil, err
		}

		run.key = productKey{label: p.name, install: "hep install " + p.id}

		return run, nil
	}

	return newProductRun(env, cmd, envName, p.id, p.name)
}

// newProductRun is a run that stores and reads product id's own copy of a
// scoped workspace key (`<id>-<env>`, StoreName), made in Accounts.
func newProductRun(env *Env, cmd *cobra.Command, envName, id, name string) (*gatewayRun, error) {
	run, err := newGatewayRun(env, cmd, envName)
	if err != nil {
		return nil, err
	}

	run.key = productKey{
		credential: id + "-" + run.profile.StoreName(), label: name, where: run.profile.KeysPage(),
		install: "hep install " + id,
	}

	return run, nil
}

// keyRetired is the status of a stored key without a scoped workspace key's
// shape (a hep-v1- key), which hep never sends.
const keyRetired = "retired"

// keyStatus is where the run's key is stored: keyring, file, missing,
// retired or unavailable.
func (r *gatewayRun) keyStatus() string {
	key, location, err := r.loadKey()

	switch {
	case err == nil && !gateway.ScopedKeyShape(key):
		return keyRetired
	case err == nil:
		return string(location)
	case errors.Is(err, credentials.ErrNotFound):
		return "missing"
	default:
		return "unavailable"
	}
}

// mcpProducts are the --server values.
var mcpProducts = []mcpProduct{hepm, suite}

func lookupMCP(id string) (mcpProduct, error) {
	for _, p := range mcpProducts {
		if p.id == id {
			return p, nil
		}
	}

	return mcpProduct{}, exit.New(exit.Usage, "unknown --server; choose hepm or suite")
}

func (p mcpProduct) product() product {
	pr := product{
		id:               p.id,
		name:             p.name,
		about:            p.about,
		install:          p.install,
		status:           p.status,
		installCommand:   p.installCommand,
		uninstallCommand: p.uninstallCommand,
	}

	// In key mode a login-only product is skipped, and reads no key line.
	if p.loginOnly {
		pr.cannotPick = func(_ *Env, flags installFlags) bool { return flags.auth != gateway.AuthLogin }
	}

	return pr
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
	var envName, server, auth string

	command := &cobra.Command{
		Use:   "serve",
		Short: "Serve a hepos MCP server on stdin and stdout (harnesses start this)",
		Long: "Bridges the MCP messages a harness writes on stdin to the hepos server over HTTPS, adding the " +
			"credential the configuration names (--auth): an access token minted from hep's sign-in " +
			"(`hep login`), or the stored key. It writes the answers to stdout. The credential stays in this " +
			"process's memory: no configuration file, argument or log holds it.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := lookupMCP(server)
			if err != nil {
				return err
			}

			if auth != gateway.AuthKey && auth != gateway.AuthLogin {
				return exit.New(exit.Usage, "--auth must be key or login")
			}

			if p.loginOnly && auth != gateway.AuthLogin {
				return exit.New(exit.Usage, p.name+" runs only on hep's sign-in: --auth login")
			}

			if err := refuseOverrides(env, "hep mcp serve runs for a harness, which hep configured with the "+
				"compiled --env hosts and starts it with its own environment"); err != nil {
				return err
			}

			run, err := p.newRun(env, cmd, envName)
			if err != nil {
				return err
			}

			return p.serve(cmd.Context(), run, auth)
		},
	}

	f := command.Flags()
	f.StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringVar(&server, "server", "", "The server: hepm or suite")
	f.StringVar(&auth, "auth", gateway.AuthKey,
		"The credential the harness's configuration names: login (hep's sign-in) or key")

	return command
}

// heldCredential is the credential the bridge sends and when it stops being
// usable (zero: a key, until the server refuses it).
type heldCredential struct {
	expires time.Time
	mcpbridge.Credential
}

// tokenReuse is how long a minted access token must still be valid for the
// bridge to send it again rather than ask hep's sign-in for a new one.
const tokenReuse = time.Minute

func (p mcpProduct) serve(ctx context.Context, run *gatewayRun, auth string) error {
	// Streams stay open as long as the harness runs: no overall timeout,
	// and no redirect (it would carry the credential elsewhere).
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if hooks := run.env.Gateway; hooks != nil && hooks.HTTP != nil {
		client = hooks.HTTP
	}

	// The credential hep hands the bridge, with its generation: a new one each
	// time the credential turns out to have changed, so what the bridge learnt
	// with the old one is not used with the new one. Its principal is the
	// sign-in that minted it (or a digest of the key): the bridge never takes
	// another sign-in's token (perhaps of another workspace) into its session.
	var cached atomic.Pointer[heldCredential]

	publish := func(token, principal string, expires time.Time) mcpbridge.Credential {
		for {
			current := cached.Load()
			next := &heldCredential{expires: expires, Credential: mcpbridge.Credential{
				Token: token, Principal: principal, Generation: 1,
			}}

			if current != nil {
				if current.Token == token {
					return current.Credential
				}

				next.Generation = current.Generation + 1
			}

			if cached.CompareAndSwap(current, next) {
				return next.Credential
			}
		}
	}

	token := func(ctx context.Context, rejected uint64) (mcpbridge.Credential, error) {
		current := cached.Load()

		switch {
		case current == nil:
		case rejected != 0 && current.Generation > rejected:
			// Another request already replaced the refused credential.
			return current.Credential, nil
		case rejected == 0 && (current.expires.IsZero() || current.expires.Sub(run.service.Now()) > tokenReuse):
			return current.Credential, nil
		}

		if auth == gateway.AuthLogin {
			// A token the server refused is never handed out again.
			refused := ""
			if rejected != 0 && current != nil {
				refused = current.Token
			}

			minted, err := run.service.Mint(ctx, run.profile, p.audience, "", refused)
			if gateway.IsNotGranted(err) {
				// Its message names the product and the way back, nothing secret.
				return mcpbridge.Credential{}, &mcpbridge.Refusal{Err: err}
			}

			if err != nil {
				return mcpbridge.Credential{}, err
			}

			return publish(minted.Access.Token, minted.Session.ID, minted.Access.ExpiresAt), nil
		}

		key, _, err := run.loadKey()
		if err != nil {
			if errors.Is(err, credentials.ErrNotFound) {
				return mcpbridge.Credential{}, exit.New(exit.Auth, "no hep_ key stored for --env "+
					run.profile.Name+"; run `hep install "+p.id+" --auth key --env "+run.profile.Name+"`")
			}

			return mcpbridge.Credential{}, err
		}

		// A retired hep-v1- key would only be refused by the server.
		if !gateway.ScopedKeyShape(key) {
			return mcpbridge.Credential{}, run.retiredKey()
		}

		digest := sha256.Sum256(key)

		return publish(string(key), "key:"+hex.EncodeToString(digest[:]), time.Time{}), nil
	}

	// Fail before the harness's first message when there is no credential.
	if _, err := token(ctx, 0); err != nil {
		return err
	}

	err := mcpbridge.Serve(ctx, mcpbridge.Config{
		Endpoint:  p.endpoint(run.profile),
		HTTP:      client,
		Token:     token,
		UserAgent: "hep/" + version.Current().Version,
		Log:       run.errOut(),
	}, run.env.input(), run.out())
	if errors.Is(err, mcpbridge.ErrCredentialChanged) {
		return exit.With(exit.Auth, errors.New("hep's hepos sign-in changed while the MCP server ran; the "+
			"harness starts it again with the new one"))
	}

	return err
}

// ---------------------------------------------------------------- install

func (p mcpProduct) installCommand(env *Env) *cobra.Command {
	if p.loginOnly {
		return p.loginInstallCommand(env)
	}

	var flags installFlags

	command := &cobra.Command{
		Use:   p.id,
		Short: "Add " + p.name + " to the harnesses you pick",
		Long: "Adds " + p.name + " as one MCP server to each picked harness (omp, Codex, OpenCode, Pi; Claude " +
			"Code gets it from the hepos plugin, which `hep install gateway --harness claude-code` sets up). The " +
			"harness starts `hep mcp serve`, which adds an access token from hep's sign-in (`hep login`; " +
			"--auth login, the default) or your hep_ key from the OS credential store (--auth key), so no " +
			"configuration file holds either. Existing files are backed up before the first change; re-running " +
			"changes only what differs.",
		RunE: func(cmd *cobra.Command, _ []string) error { return p.install(cmd.Context(), env, cmd, flags) },
	}

	f := command.Flags()
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&flags.harnesses, "harness", nil,
		"Harnesses to install (omp, claude-code, codex, opencode, pi); default: pick interactively")
	addOMPProfileFlag(f, &flags.ompProfiles, "omp profile to install into (repeatable; \"default\" is the "+
		"default profile, \"all\" every profile); default: pick in a terminal, else the active one (OMP_PROFILE)")
	f.StringVar(&flags.auth, "auth", gateway.AuthLogin,
		"How the server authenticates: login (hep's sign-in) or key (a hep_ key)")
	f.BoolVar(&flags.dryRun, "dry-run", false, "Print the changes as a diff and write nothing")
	f.BoolVar(&flags.yes, "yes", false,
		"Do not ask for confirmation; without --harness, install every supported harness")
	f.BoolVar(&flags.force, "force", false, "Overwrite managed values you changed since hep wrote them")
	f.BoolVar(&flags.keyStdin, "key-stdin", false, "Read the hep_ key from stdin")

	return command
}

// loginInstallCommand is `hep install <id>` of a login-only product: no
// --auth, no key.
func (p mcpProduct) loginInstallCommand(env *Env) *cobra.Command {
	flags := installFlags{auth: gateway.AuthLogin}

	command := &cobra.Command{
		Use:   p.id,
		Short: "Add " + p.name + " to the harnesses you pick",
		Long: "Adds " + p.name + " as one MCP server to each picked harness (omp, Claude Code, Codex, OpenCode, " +
			"Pi). The harness starts `hep mcp serve`, which adds an access token minted from hep's sign-in " +
			"(`hep login`), so no configuration file holds one. " + p.name + " takes only a person's sign-in: " +
			"it has no key mode. Existing files are backed up before the first change; re-running changes only " +
			"what differs.",
		RunE: func(cmd *cobra.Command, _ []string) error { return p.install(cmd.Context(), env, cmd, flags) },
	}

	f := command.Flags()
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&flags.harnesses, "harness", nil,
		"Harnesses to install (omp, claude-code, codex, opencode, pi); default: pick interactively")
	addOMPProfileFlag(f, &flags.ompProfiles, "omp profile to install into (repeatable; \"default\" is the "+
		"default profile, \"all\" every profile); default: pick in a terminal, else the active one (OMP_PROFILE)")
	f.BoolVar(&flags.dryRun, "dry-run", false, "Print the changes as a diff and write nothing")
	f.BoolVar(&flags.yes, "yes", false,
		"Do not ask for confirmation; without --harness, install every supported harness")
	f.BoolVar(&flags.force, "force", false, "Overwrite managed values you changed since hep wrote them")

	return command
}

func (p mcpProduct) install(ctx context.Context, env *Env, cmd *cobra.Command, flags installFlags) error {
	if err := flags.checkAuth(); err != nil {
		return err
	}

	// From `hep install --auth key`: the product has no key mode.
	if p.loginOnly && flags.auth != gateway.AuthLogin {
		return exit.New(exit.OK, "skipped: "+p.name+" runs only on hep's sign-in (hep install "+p.id+")")
	}

	if err := checkOMPProfiles(flags.ompProfiles); err != nil {
		return err
	}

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

	server := gateway.ServerFor(run.profile, p.id)
	request := gateway.InstallRequest{
		Profile: run.profile, Auth: flags.auth, Harnesses: selected, Force: flags.force, Product: p.id,
		Items: func(in gateway.PlanInput, d gateway.Detected) ([]gateway.Item, error) {
			return gateway.PlanMCPServer(in, d.ID, server)
		},
	}

	if flags.auth == gateway.AuthLogin {
		return p.installLogin(ctx, run, request, server, flags)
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

	plan, err := p.planAndConfirm(ctx, run, request, server, flags)
	if err != nil || plan == nil {
		return err
	}

	if !stored {
		if _, err := run.saveKey(key); err != nil {
			return err
		}
	}

	if err = run.service.Apply(plan); err != nil {
		return err
	}

	run.printKept(plan.Plans)

	return p.printPlan(run, plan, server, false)
}

// installLogin installs request in login mode: the harnesses' servers run
// on hep's sign-in, signed in (in a terminal) after the person confirms the
// plan and outside the lock, as for the Gateway.
func (p mcpProduct) installLogin(
	ctx context.Context,
	run *gatewayRun,
	request gateway.InstallRequest,
	server gateway.MCPServer,
	flags installFlags,
) error {
	plan, err := p.planAndConfirm(ctx, run, request, server, flags)
	if err != nil || plan == nil || flags.dryRun {
		return err
	}

	signedIn, err := run.ensureSignedIn(ctx, p.audience)
	if err != nil {
		return err
	}

	unlock, err := run.service.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	// Plan again under the lock: the files may have changed meanwhile.
	if plan, err = run.service.PlanInstall(ctx, request); err != nil {
		return err
	}

	if err = run.service.Apply(plan); err != nil {
		return err
	}

	run.printKept(plan.Plans)

	if err = p.printPlan(run, plan, server, false); err != nil {
		return err
	}

	if !signedIn {
		fmt.Fprintln(run.errOut(), "hep: "+p.name+" runs on hep's sign-in; run `hep login --env "+
			run.profile.Name+"`")
	}

	return nil
}

// planAndConfirm plans request, prints its warnings, and asks the person to
// confirm the changes in a terminal. A dry run prints the plan instead; it
// and a declined plan return none.
func (p mcpProduct) planAndConfirm(
	ctx context.Context,
	run *gatewayRun,
	request gateway.InstallRequest,
	server gateway.MCPServer,
	flags installFlags,
) (*gateway.InstallPlan, error) {
	plan, err := run.service.PlanInstall(ctx, request)
	if err != nil {
		return nil, err
	}

	for _, warning := range plan.Warnings {
		fmt.Fprintln(run.errOut(), "hep: warning: "+warning)
	}

	if flags.dryRun {
		return nil, p.printPlan(run, plan, server, true)
	}

	if plan.Changed() && run.interactive() && !flags.yes {
		run.printSummary(plan.Plans)

		ok, err := run.confirm("Write these changes?")
		if err != nil {
			return nil, err
		}

		if !ok {
			return nil, exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	return plan, nil
}

// selectHarnesses resolves --harness, or asks, or (with --yes) takes every
// harness on PATH with an MCP client.
func (p mcpProduct) selectHarnesses(
	ctx context.Context,
	run *gatewayRun,
	flags installFlags,
) ([]gateway.Detected, error) {
	selected, err := p.selectDetected(ctx, run, flags)
	if err != nil {
		return nil, err
	}

	return run.expandProductOMP(p.id, selected, flags)
}

// selectDetected is selectHarnesses before omp's profiles are chosen.
func (p mcpProduct) selectDetected(
	ctx context.Context,
	run *gatewayRun,
	flags installFlags,
) ([]gateway.Detected, error) {
	detected := run.service.Detect(ctx)

	switch {
	case len(flags.harnesses) > 0:
		var (
			selected []gateway.Detected
			skipped  bool
		)

		for _, name := range flags.harnesses {
			harness, ok := gateway.LookupHarness(strings.TrimSpace(name))
			if !ok {
				return nil, exit.New(exit.Usage, "unknown harness; choose from omp, claude-code, codex, opencode, pi")
			}

			if p.pluginServed(harness.ID) {
				fmt.Fprintln(run.errOut(), "hep: "+p.pluginNote())

				skipped = true

				continue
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

		if skipped && len(selected) == 0 {
			return nil, exit.New(exit.OK, "skipped: no harness left to add "+p.name+" to")
		}

		return selected, nil
	case run.interactive() && !flags.yes:
		installed, err := run.service.Installed(p.id, run.profile)
		if err != nil {
			return nil, err
		}

		return pickHarnesses(run, "Add "+p.name+" to these harnesses:", detected, installed, p.offered)
	case !flags.yes:
		return nil, exit.New(exit.Usage, "name the harnesses with --harness, use --yes for every supported one, "+
			"or run in a terminal to pick them")
	}

	var (
		selected []gateway.Detected
		skipped  bool
	)

	for _, d := range detected {
		switch {
		case p.offered(d) == nil:
			selected = append(selected, d)
		case d.Found && p.pluginServed(d.ID):
			skipped = true
		}
	}

	if skipped && len(selected) == 0 {
		return nil, exit.New(exit.OK, "skipped: "+p.pluginNote())
	}

	if len(selected) == 0 {
		return nil, exit.New(exit.NotFound, "no supported harness found on PATH")
	}

	return selected, nil
}

// mcpSupported: every harness hep supports has an MCP client at the
// versions hep supports (Pi from 1.5.2).
func mcpSupported(d gateway.Detected) error { return supported(d, gateway.AuthKey) }

// pluginServed reports whether harness id gets the product from the hepos
// plugin instead: Claude Code reaches hepos MCP Gateway over HTTP with its
// own sign-in, from the plugin that `hep install gateway` sets up.
func (p mcpProduct) pluginServed(id string) bool { return p.id == hepm.id && id == claudeCode }

func (p mcpProduct) pluginNote() string {
	return "Claude Code gets " + p.name + " from the hepos plugin (hep install gateway --harness claude-code), " +
		"not from hep install " + p.id
}

// offered is mcpSupported for the harnesses hep adds the product to.
func (p mcpProduct) offered(d gateway.Detected) error {
	if p.pluginServed(d.ID) {
		return exit.New(exit.Blocked, d.Name+": "+p.pluginNote())
	}

	return mcpSupported(d)
}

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
		state[install.Target()] = "installed"
		if len(gateway.Drift(install)) > 0 {
			state[install.Target()] = "installed, modified by you"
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
			} else if pickState(state, d.ID) != "" {
				line += " (" + pickState(state, d.ID) + ")"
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
	KeyDeleted *bool `json:"key_deleted,omitempty"`
	// Logout is what uninstall --logout did to hep's sign-in.
	Logout    *logoutReport   `json:"logout,omitempty"`
	Env       string          `json:"env"`
	Product   string          `json:"product"`
	Server    string          `json:"server"`
	Harnesses []harnessReport `json:"harnesses"`
	DryRun    bool            `json:"dry_run"`
}

func (p mcpProduct) printPlan(run *gatewayRun, plan *gateway.InstallPlan, server gateway.MCPServer, dryRun bool) error {
	report := mcpInstallReport{
		Env: run.profile.Name, Product: p.id, Server: server.Name, DryRun: dryRun,
		Harnesses: []harnessReport{},
	}

	for _, harness := range plan.Plans {
		report.Harnesses = append(report.Harnesses, harnessReport{
			ID: harness.ID, Name: harness.Name, Profile: harness.Profile, Files: harness.Files,
			Changed: len(harness.Changes) > 0,
			Kept:    harness.Kept,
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

		fmt.Fprintf(w, "  %-12s %s: %s\n", harness.Label(), status, strings.Join(files, ", "))
	}

	fmt.Fprintf(w, "Start a new session in each harness; its tools are listed under the server %s.\n", server.Name)

	return nil
}

// ---------------------------------------------------------------- uninstall

func (p mcpProduct) uninstallCommand(env *Env) *cobra.Command {
	var (
		envName                    string
		harnesses, ompProfiles     []string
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

			plan, err := run.service.PlanUninstall(p.id, run.profile, names, force)
			if err != nil {
				return err
			}

			// The key is the product's, shared by every harness it is in.
			if logout && len(names) > 0 && !p.loginOnly {
				if err = run.refuseLogoutWhileInstalled(p.id, names); err != nil {
					return err
				}
			}

			if dryRun {
				return p.printUninstall(run, plan, true, nil, nil)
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

			removed, err := run.removedInstalls(p.id, plan)
			if err != nil {
				return err
			}

			if err = run.service.ApplyUninstall(plan); err != nil {
				return err
			}

			run.printKept(plan.Plans)

			if !logout {
				return p.printUninstall(run, plan, false, nil, nil)
			}

			deleted, report, err := run.logoutProduct(cmd.Context(), removed, p.loginOnly)

			keyDeleted := &deleted
			if p.loginOnly {
				keyDeleted = nil
			}

			return errors.Join(err, p.printUninstall(run, plan, false, keyDeleted, report))
		},
	}

	f := command.Flags()
	f.StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&harnesses, "harness", nil, "Harnesses to remove it from (default: every installed one)")
	addOMPProfileFlag(f, &ompProfiles, "omp profile to remove it from (repeatable; \"default\" is the default "+
		"profile); default: every profile")
	f.BoolVar(&dryRun, "dry-run", false, "Print the changes as a diff and write nothing")
	f.BoolVar(&yes, "yes", false, "Do not ask for confirmation")
	f.BoolVar(&force, "force", false, "Restore managed values even if you changed them since hep wrote them")

	logoutHelp := "Also delete the stored " + p.name + " key (refused while other harnesses still use it) and " +
		"sign hep out once no remaining install uses its sign-in"
	if p.loginOnly {
		logoutHelp = "Also sign hep out once no remaining install of any product uses its sign-in"
	}

	f.BoolVar(&logout, "logout", false, logoutHelp)

	return command
}

// printUninstall reports what uninstall removed; keyDeleted and logout are
// set by --logout.
func (p mcpProduct) printUninstall(
	run *gatewayRun,
	plan *gateway.UninstallPlan,
	dryRun bool,
	keyDeleted *bool,
	logout *logoutReport,
) error {
	report := mcpInstallReport{
		Env: run.profile.Name, Product: p.id, Server: gateway.ServerFor(run.profile, p.id).Name, DryRun: dryRun,
		Harnesses: []harnessReport{}, KeyDeleted: keyDeleted, Logout: logout,
	}

	for _, harness := range plan.Plans {
		report.Harnesses = append(report.Harnesses, harnessReport{
			ID: harness.ID, Name: harness.Name, Profile: harness.Profile, Files: harness.Files,
			Changed: len(harness.Changes) > 0,
			Kept:    harness.Kept,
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
			fmt.Fprintf(w, "  %-12s removed\n", harness.Label())
		}
	}

	switch {
	case keyDeleted == nil:
	case *keyDeleted:
		fmt.Fprintln(w, "Deleted the stored "+p.name+" key for --env "+run.profile.Name+".")
	default:
		fmt.Fprintln(w, "No "+p.name+" key was stored for --env "+run.profile.Name+".")
	}

	if logout != nil {
		run.printLogout(logout)
	}

	return nil
}

// ---------------------------------------------------------------- status

type mcpStatusEntry struct {
	Harness string `json:"harness"`
	Name    string `json:"name"`
	// Profile is an omp install's profile.
	Profile     string   `json:"profile,omitempty"`
	Auth        string   `json:"auth"`
	HepVersion  string   `json:"hep_version"`
	InstalledAt string   `json:"installed_at"`
	Files       []string `json:"files"`
	Drift       []string `json:"drift"`
	Found       bool     `json:"found"`
	Outdated    bool     `json:"outdated"`
}

// productSignIn is hep's sign-in as a product's login-mode installs (hepm,
// the Suite MCP, the Registry) use it: who is signed in, and whether the sign-in grants
// the product (null: not learnt yet).
type productSignIn struct {
	Granted       *bool  `json:"granted"`
	Subject       string `json:"subject,omitempty"`
	Email         string `json:"email,omitempty"`
	Workspace     string `json:"workspace,omitempty"`
	WorkspaceName string `json:"workspace_name,omitempty"`
	// How is what to do, when the product cannot use the sign-in.
	How      string `json:"how,omitempty"`
	Error    string `json:"error,omitempty"`
	SignedIn bool   `json:"signed_in"`
}

type mcpStatusReport struct {
	// SignIn is hep's sign-in, when a login-mode install uses it.
	SignIn   *productSignIn `json:"sign_in,omitempty"`
	Env      string         `json:"env"`
	Server   string         `json:"server"`
	Endpoint string         `json:"endpoint"`
	// Key is where the product's key is stored; a login-only product has
	// none.
	Key      string           `json:"key,omitempty"`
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
		Installs: []mcpStatusEntry{},
	}

	if !p.loginOnly {
		report.Key = run.keyStatus()
	}

	found := map[string]gateway.Detected{}
	for _, d := range run.service.Detect(ctx) {
		found[d.ID] = d
	}

	for _, install := range installs {
		d := found[install.Harness]
		entry := mcpStatusEntry{
			Harness: install.Harness, Name: d.Name, Profile: install.HarnessProfile, Auth: install.Auth,
			HepVersion: install.HepVersion,
			Files:      []string{}, Drift: gateway.Drift(install), Found: d.Found,
			Outdated:    install.HepVersion != versionString(),
			InstalledAt: install.InstalledAt.UTC().Format("2006-01-02T15:04:05Z"),
		}

		for path := range install.Files {
			entry.Files = append(entry.Files, path)
		}

		slices.Sort(entry.Files)
		report.Installs = append(report.Installs, entry)

		if install.SignIn == gateway.SignInHep && report.SignIn == nil {
			report.SignIn = run.productSignIn(p.audience, p.name)
		}
	}

	return report, func() { p.printStatus(run, report) }, nil
}

// productSignIn reads hep's sign-in for the login-mode installs of the
// product name, whose audience is audience, from what the sign-in recorded
// (no request to the issuer).
func (r *gatewayRun) productSignIn(audience, name string) *productSignIn {
	status := &productSignIn{}

	session, _, err := r.service.LoadSession(r.profile)

	switch {
	case err != nil:
		status.Error = err.Error()
	case session == nil:
		status.How = "hep login --env " + r.profile.Name
	default:
		status.SignedIn = true
		status.Subject, status.Email, status.Workspace = session.Subject, session.Email, session.Workspace
		status.WorkspaceName = session.WorkspaceName

		if granted, asked := session.Granted[audience]; asked {
			status.Granted = &granted

			if !granted {
				status.How = "turn " + name + " on in the workspace, then run `hep login --env " +
					r.profile.Name + "`"
			}
		}
	}

	return status
}

// printProductSignIn prints signIn, the sign-in of the product name's
// login-mode installs.
func (r *gatewayRun) printProductSignIn(signIn *productSignIn, name string) {
	line := "hep's sign-in: "

	switch {
	case signIn.Error != "":
		line += signIn.Error
	case !signIn.SignedIn:
		line += "not signed in; run `" + signIn.How + "`"
	default:
		line += first(signIn.Email, signIn.Subject) + workspaceSuffix(signIn.Workspace, signIn.WorkspaceName)

		if signIn.Granted != nil && !*signIn.Granted {
			line += "; it does not grant " + name + ": " + signIn.How
		}
	}

	fmt.Fprintln(r.out(), line)
}

func (p mcpProduct) printStatus(run *gatewayRun, report *mcpStatusReport) {
	w := run.out()

	key := ""
	if !p.loginOnly {
		key = ", key: " + report.Key
	}

	fmt.Fprintf(w, "%s (MCP server %s, %s)%s\n", p.name, report.Server, report.Endpoint, key)

	if report.SignIn != nil {
		run.printProductSignIn(report.SignIn, p.name)
	}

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

		fmt.Fprintf(w, "  %-12s %-5s %s\n", gateway.Label(name, entry.Profile), entry.Auth, state)
	}
}
