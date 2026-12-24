package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// GatewayHooks replaces hepos Gateway dependencies in tests.
type GatewayHooks struct {
	// Profile replaces the compiled-in environments (a local test gateway
	// and issuer).
	Profile func(name string) (gateway.Profile, error)
	// Run replaces running harness binaries.
	Run gateway.Runner
	// HTTP replaces the HTTP client (the agnthub download too).
	HTTP *http.Client
	// Agnthub replaces the pinned agnthub release (a local test release),
	// and SkillsTree the pinned skills CLI's tree hash.
	Agnthub    *registry.Pin
	SkillsTree string
	// Now, Sleep and Hostname replace the clock, the wait between device
	// sign-in polls, and the device name.
	Now      func() time.Time
	Sleep    func(ctx context.Context, d time.Duration) error
	Hostname func() (string, error)
	// CodexChecks replaces codexCheckBudget.
	CodexChecks time.Duration
}

// maxKey bounds a key read from stdin or the prompt.
const maxKey = 4 << 10

func gatewayCommand(env *Env) *cobra.Command {
	command := &cobra.Command{
		Use:   "gateway",
		Short: "Hand hepos Gateway credentials to harnesses",
		Long: "Print the credential harnesses read (token): an access token from hep's sign-in (`hep login`) or " +
			"the stored key. `hep install gateway` installs hepos Gateway as a model provider in coding " +
			"harnesses, `hep uninstall gateway` removes it, and `hep status` shows it.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	command.AddCommand(gatewayTokenCommand(env))

	return command
}

// gatewayRun is the shared state of one gateway command.
type gatewayRun struct {
	env     *Env
	cmd     *cobra.Command
	service *gateway.Service
	profile gateway.Profile
	// key is the product's own key: keys are per product.
	key productKey
	// noBrowser keeps a sign-in from opening the browser (hep login
	// --no-browser).
	noBrowser bool
}

// productKey names one product's scoped workspace key (hep_, accounts ADR
// 0015): where it is stored, what the prompts call it, and the command that
// stores it. Every product takes the same kind of key; hep stores it once per
// product.
type productKey struct {
	credential string
	label      string
	// where tells the person where to create the key.
	where   string
	install string
}

// loadKey, saveKey and deleteKey read, store and delete the run's product
// key.
func (r *gatewayRun) loadKey() ([]byte, credentials.Location, error) {
	return r.service.Store.Load(r.key.credential)
}

func (r *gatewayRun) saveKey(key []byte) (credentials.Location, error) {
	return r.service.Store.Save(r.key.credential, key)
}

func (r *gatewayRun) deleteKey() error {
	return r.service.Store.Delete(r.key.credential)
}

// gatewayKeyFor is the hepos Gateway's key for profile.
func gatewayKeyFor(profile gateway.Profile) productKey {
	return productKey{
		credential: profile.CredentialName(), label: "hepos Gateway", where: profile.KeysPage(),
		install: "hep install gateway",
	}
}

func resolveProfile(env *Env, cmd *cobra.Command, envName string) (gateway.Profile, []gateway.Override, error) {
	if qa, err := cmd.Flags().GetBool("qa"); err == nil && qa {
		envName = "qa"
	}

	lookup := gateway.LookupProfile
	if env.Gateway != nil && env.Gateway.Profile != nil {
		lookup = env.Gateway.Profile
	}

	profile, err := lookup(envName)
	if err != nil {
		return gateway.Profile{}, nil, exit.With(exit.Usage, err)
	}

	return profile.Override(env.Source)
}

func lookupProfile(env *Env, cmd *cobra.Command, envName string) (gateway.Profile, error) {
	profile, overrides, err := resolveProfile(env, cmd, envName)
	if err != nil {
		return gateway.Profile{}, err
	}

	for _, o := range overrides {
		env.noteOnce("hep: " + o.Variable + " overrides " + o.Service + " with " + o.Origin)
	}

	return profile, nil
}

// refuseOverrides refuses, for the reason why, a command whose hosts or
// credentials another program uses later, when it runs hep without this
// run's HEP_<SERVICE>_URL variables.
func refuseOverrides(env *Env, cmd *cobra.Command, why string) error {
	envName := gateway.DefaultEnv
	if flag := cmd.Flags().Lookup("env"); flag != nil {
		envName = flag.Value.String()
	}

	_, overrides, err := resolveProfile(env, cmd, envName)
	if err != nil || len(overrides) == 0 {
		return err
	}

	set := make([]string, len(overrides))
	for i, o := range overrides {
		set[i] = o.Variable
	}

	return exit.New(exit.Usage, why+"; unset "+strings.Join(set, ", ")+" first")
}

func newGatewayRun(env *Env, cmd *cobra.Command, envName string) (*gatewayRun, error) {
	profile, err := lookupProfile(env, cmd, envName)
	if err != nil {
		return nil, err
	}

	self, cwd := "hep", ""
	if env.Executable != nil {
		if self, err = env.Executable(); err != nil {
			return nil, err
		}
	}

	if env.Getwd != nil {
		if cwd, err = env.Getwd(); err != nil {
			return nil, err
		}
	}

	service, err := newHepService(env, cmd, self, cwd)
	if err != nil {
		return nil, err
	}

	return &gatewayRun{env: env, cmd: cmd, service: service, profile: profile, key: gatewayKeyFor(profile)}, nil
}

func newHepService(env *Env, cmd *cobra.Command, self, cwd string) (*gateway.Service, error) {
	service, err := gateway.NewService(env.Source, env.Keyring, self, cwd)
	if err != nil {
		return nil, err
	}

	service.Store = service.Store.Noticing(env.fileNotice("hep's keys"))

	if home := env.accountHome(); filepath.IsAbs(home) {
		service.SessionDir = filepath.Join(accountStateDir(home), "session")
		service.SessionStore = credentials.New(env.Keyring, filepath.Join(service.SessionDir, "credentials")).
			Noticing(env.fileNotice("hep's sign-in"))
	}

	if hooks := env.Gateway; hooks != nil {
		if hooks.Run != nil {
			service.Run = hooks.Run
		}

		if hooks.HTTP != nil {
			client := *hooks.HTTP
			client.CheckRedirect = service.HTTP.CheckRedirect
			service.HTTP = &client
		}

		if hooks.Now != nil {
			service.Now = hooks.Now
		}

		if hooks.Sleep != nil {
			service.Sleep = hooks.Sleep
		}

		if hooks.Hostname != nil {
			service.Hostname = hooks.Hostname
		}
	}

	service.Warn = env.warnOnce(cmd.ErrOrStderr())

	return service, nil
}

func (r *gatewayRun) interactive() bool {
	return r.env.Terminal != nil && r.env.Terminal(r.env.Stdin)
}

func (r *gatewayRun) out() io.Writer { return r.cmd.OutOrStdout() }

func (r *gatewayRun) errOut() io.Writer { return r.cmd.ErrOrStderr() }

// home shortens paths under the home directory for display.
func (r *gatewayRun) home(path string) string {
	home, err := r.env.Source.Home()
	if err == nil {
		if rel, ok := strings.CutPrefix(path, home+string(filepath.Separator)); ok {
			return "~/" + rel
		}
	}

	return path
}

// ---------------------------------------------------------------- install

type installFlags struct {
	envName, auth, scope string
	harnesses            []string
	// ompProfiles are the --omp-profile names, or "all".
	ompProfiles []string
	// agents and skills are the Registry's --agent and --skill.
	agents, skills           []string
	makeDefault, dryRun, yes bool
	force, keyStdin          bool
	// openCodeKeyFile accepts OpenCode's plaintext key file.
	openCodeKeyFile bool
	// modelsOnly refreshes only Claude Code's model settings.
	modelsOnly bool
	// noBrain leaves out the offer to set up Brain afterwards.
	noBrain bool
	// key is the product's key `hep install` read with --key-stdin before
	// any product ran.
	key []byte
}

func gatewayInstallCommand(env *Env) *cobra.Command {
	var flags installFlags

	command := &cobra.Command{
		Use:   "install",
		Short: "Install hepos Gateway as a provider in the harnesses you pick",
		Long: "Writes each picked harness's provider configuration for hepos Gateway. Login mode (the " +
			"default) installs the hepos extension into omp and Pi and the plugin into OpenCode, which sign in " +
			"with /login or /connect; Codex 0.166 and later sign in natively; Claude Code, Copilot CLI (and older Codex) use " +
			"`hep gateway token` with hep's own sign-in (`hep login`). Key mode stores your scoped workspace key " +
			"(hep_, from Accounts → Workspace → API keys, with the gateway.read and gateway.execute grants) " +
			"in the OS credential store; harnesses read it through `hep gateway token`, so no configuration file " +
			"holds it (OpenCode, which cannot run a helper, reads a private mode-0600 file and needs " +
			"--opencode-key-file). " +
			"Existing files are backed up before the first change; re-running changes only what differs. " +
			"In Claude Code it also maps Opus, Sonnet and Haiku to the workspace's newest models, lists the " +
			"other workspace models in /model, and sets up the hepos plugin. Copilot CLI gets the workspace's " +
			"models next to its own and yours. --models-only refreshes only the models in either.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if flags.modelsOnly {
				return runModelsOnly(cmd.Context(), env, cmd, flags)
			}

			if err := runInstall(cmd.Context(), env, cmd, flags); err != nil {
				return err
			}

			if !flags.dryRun && !flags.yes && !flags.noBrain && !jsonOutput(cmd) &&
				claudeSetUp(env, cmd, flags.envName) {
				offerBrain(env, cmd, flags.envName)
			}

			return nil
		},
	}

	addInstallFlags(command, &flags)
	addNoBrainFlag(command, &flags)
	command.Flags().BoolVar(&flags.modelsOnly, "models-only", false,
		"Claude Code or Copilot CLI: only refresh the models hep wrote from the gateway (within 3 s; nothing "+
			"changes when it does not answer)")

	return command
}

// addInstallFlags adds the `hep install gateway` flags, which `hep install` shares.
func addInstallFlags(command *cobra.Command, flags *installFlags) {
	f := command.Flags()
	f.StringVar(&flags.envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&flags.harnesses, "harness", nil,
		"Harnesses to install ("+gateway.HarnessIDs()+"); default: pick interactively")
	addOMPProfileFlag(f, &flags.ompProfiles, "omp profile to install into (repeatable; \"default\" is the "+
		"default profile, \"all\" every profile); default: pick in a terminal, else the active one (OMP_PROFILE)")
	f.StringVar(&flags.auth, "auth", gateway.AuthLogin,
		"How harnesses authenticate: login (each signs in to hepos) or key (a hep_ key)")
	f.StringVar(&flags.scope, "scope", gateway.ScopeUser,
		"Claude Code settings scope: user (~/.claude) or project (.claude/settings.local.json here)")
	f.BoolVar(&flags.makeDefault, "make-default", false,
		"Codex: make hepos the default provider instead of a codex --profile profile")
	f.BoolVar(&flags.dryRun, "dry-run", false, "Print the changes as a diff and write nothing")
	f.BoolVar(
		&flags.yes,
		"yes",
		false,
		"Do not ask for confirmation; without --harness, install every supported harness",
	)
	f.BoolVar(&flags.force, "force", false, "Overwrite managed values you changed since hep wrote them")
	f.BoolVar(&flags.keyStdin, "key-stdin", false, "Read the hep_ key from stdin")
	f.BoolVar(&flags.openCodeKeyFile, "opencode-key-file", false,
		"Let OpenCode, which cannot run a key helper, read the key from a plaintext mode-0600 file "+
			"(required whenever hep writes that file)")
}

// addNoBrainFlag adds --no-brain to an install that offers Brain at its end.
func addNoBrainFlag(command *cobra.Command, flags *installFlags) {
	command.Flags().BoolVar(&flags.noBrain, "no-brain", false,
		"Do not offer to set up hepos Brain in this repository (once; enabled: false in .brain.yaml does it for good)")
}

// checkAuth refuses an unknown --auth, and a key flag outside key mode.
func (flags installFlags) checkAuth() error {
	if flags.auth != gateway.AuthKey && flags.auth != gateway.AuthLogin {
		return exit.New(exit.Usage, "--auth must be key or login")
	}

	if flags.auth != gateway.AuthKey && (flags.keyStdin || flags.openCodeKeyFile) {
		return exit.New(exit.Usage, "--key-stdin and --opencode-key-file need --auth key")
	}

	return nil
}

// check refuses invalid flag combinations before anything is asked.
func (flags installFlags) check() error {
	if err := flags.checkAuth(); err != nil {
		return err
	}

	if flags.scope != gateway.ScopeUser && flags.scope != gateway.ScopeProject {
		return exit.New(exit.Usage, "--scope must be user or project")
	}

	for _, name := range flags.harnesses {
		if _, ok := gateway.LookupHarness(strings.TrimSpace(name)); !ok {
			return exit.New(exit.Usage, "unknown harness; choose from "+gateway.HarnessIDs())
		}
	}

	return checkOMPProfiles(flags.ompProfiles)
}

// checkKeyStdin refuses --key-stdin when stdin is a terminal: a key typed
// there echoes, and prompt answers would share its lines.
func (flags installFlags) checkKeyStdin(env *Env) error {
	if flags.keyStdin && env.Terminal != nil && env.Terminal(env.Stdin) {
		return exit.New(exit.Usage, "--key-stdin reads a piped key (hep install ... --key-stdin < key.txt); "+
			"in a terminal leave it out and paste the key at the no-echo prompt")
	}

	return nil
}

func runInstall(ctx context.Context, env *Env, cmd *cobra.Command, flags installFlags) error {
	if err := flags.check(); err != nil {
		return err
	}

	if err := flags.checkKeyStdin(env); err != nil {
		return err
	}

	run, err := newGatewayRun(env, cmd, flags.envName)
	if err != nil {
		return err
	}

	if flags.scope == gateway.ScopeProject {
		if err = run.service.CheckProjectScope(); err != nil {
			return err
		}
	}

	selected, detected, err := run.selectHarnesses(ctx, flags)
	if err != nil {
		return err
	}

	if flags.auth == gateway.AuthLogin {
		return run.installLogin(ctx, selected, flags)
	}

	// A pasted key is read before the lock: a prompt must not hold it.
	key, stored, err := run.gatewayKey(flags)
	if err != nil {
		return err
	}

	// The lock covers the stored key and the installs, planning, confirmation
	// and apply, so no other hep (an uninstall --logout, another key) changes
	// the key, the files or the manifest in between.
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

	selected, refreshed, err := run.refreshOpenCode(selected, detected, key)
	if err != nil {
		return err
	}

	if refreshed && !flags.openCodeKeyFile {
		return exit.New(exit.Usage, "OpenCode's key file needs the new key; re-run with --opencode-key-file "+
			"or uninstall OpenCode (hep uninstall gateway --harness opencode --env "+run.profile.Name+")")
	}

	if err = requireKeyFileOptIn(selected, flags); err != nil {
		return err
	}

	models, skipped, err := gateway.FetchModels(ctx, run.service.HTTP, run.profile, key, "hep-cli")
	if err != nil {
		return err
	}

	for _, id := range skipped {
		fmt.Fprintf(run.errOut(), "hep: skipped a model with an invalid ID: %q\n", id)
	}

	request := gateway.InstallRequest{
		Product: gateway.ProductGateway, Profile: run.profile, Auth: flags.auth, Scope: flags.scope,
		Harnesses: selected, Models: models, Key: key, MakeDefault: flags.makeDefault, Force: flags.force,
	}

	plan, err := run.service.PlanInstall(ctx, request)
	if err != nil {
		return err
	}

	run.printWarnings(plan)

	if flags.dryRun {
		return run.printInstallPlan(plan, true)
	}

	if plan.Changed() && run.interactive() && !flags.yes {
		run.printSummary(plan.Plans)

		ok, err := run.confirm(ctx, "Write these changes?")
		if err != nil {
			return err
		}

		if !ok {
			return exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	if !stored {
		if _, err := run.service.Store.Save(run.profile.CredentialName(), key); err != nil {
			return err
		}
	}

	// Claude Code's own commands change its settings: plan again after them.
	registered, err := run.registerClaudePlugin(ctx, plan)
	if err != nil {
		return err
	}

	request.KeepClaudeMarketplace = registered.kept

	if registered.ran {
		if plan, err = run.service.PlanInstall(ctx, request); err != nil {
			return err
		}
	}

	if err = run.service.Apply(plan); err != nil {
		return err
	}

	if err = run.recordClaudePlugin(registered); err != nil {
		return err
	}

	run.printKept(plan.Plans)

	if err = run.printInstallPlan(plan, false); err != nil {
		return err
	}

	return run.finishClaude(plan)
}

// selectHarnesses resolves --harness, or asks, or (with --yes) takes every
// supported harness on PATH (OpenCode in key mode only with
// --opencode-key-file). It also returns every detected harness.
func (r *gatewayRun) selectHarnesses(
	ctx context.Context,
	flags installFlags,
) (selected, detected []gateway.Detected, err error) {
	detected = r.service.Detect(ctx)

	switch {
	case len(flags.harnesses) > 0:
		for _, name := range flags.harnesses {
			harness, ok := gateway.LookupHarness(strings.TrimSpace(name))
			if !ok {
				return nil, nil, exit.New(
					exit.Usage,
					"unknown harness; choose from "+gateway.HarnessIDs(),
				)
			}

			for _, d := range detected {
				if d.ID != harness.ID {
					continue
				}

				if err := supported(d, flags.auth); err != nil {
					return nil, nil, err
				}

				selected = append(selected, d)
			}
		}
	case r.interactive() && !flags.yes:
		installed, err := r.service.Installed(gateway.ProductGateway, r.profile)
		if err != nil {
			return nil, nil, err
		}

		if selected, err = r.pick(ctx, detected, installed, flags); err != nil {
			return nil, nil, err
		}
	case !flags.yes:
		return nil, nil, exit.New(exit.Usage, "name the harnesses with --harness, use --yes for every supported one, "+
			"or run in a terminal to pick them")
	default:
		for _, d := range detected {
			if d.Supports(flags.auth) && (d.ID != openCode || flags.openCodeAllowed()) {
				selected = append(selected, d)
			}
		}

		if len(selected) == 0 {
			return nil, nil, exit.New(exit.NotFound, "no supported harness found on PATH")
		}
	}

	if selected, err = r.expandProductOMP(ctx, gateway.ProductGateway, selected, flags); err != nil {
		return nil, nil, err
	}

	if err := requireKeyFileOptIn(selected, flags); err != nil {
		return nil, nil, err
	}

	return selected, detected, nil
}

// openCode, copilot and codex are OpenCode's, GitHub Copilot CLI's and Codex's
// harness IDs.
const (
	openCode = "opencode"
	copilot  = "copilot"
	codex    = "codex"
)

func containsDetected(harnesses []gateway.Detected, id string) bool {
	for _, d := range harnesses {
		if d.ID == id {
			return true
		}
	}

	return false
}

// refreshOpenCode adds OpenCode when it is installed for the environment and
// its key file lacks key: a new key, or one an earlier run stored but failed
// to write there. added reports that it did.
func (r *gatewayRun) refreshOpenCode(
	selected, detected []gateway.Detected,
	key []byte,
) (_ []gateway.Detected, added bool, _ error) {
	if containsDetected(selected, openCode) {
		return selected, false, nil
	}

	installs, err := r.service.Installed(gateway.ProductGateway, r.profile)
	if err != nil {
		return nil, false, err
	}

	for _, install := range installs {
		if install.Harness != openCode || install.Auth != gateway.AuthKey ||
			!gateway.OpenCodeKeyStale(install, r.credentialsDir(), r.profile, key) {
			continue
		}

		for _, d := range detected {
			if d.ID == openCode {
				return append(selected, d), true, nil
			}
		}
	}

	return selected, false, nil
}

func (r *gatewayRun) credentialsDir() string { return filepath.Join(r.service.Dir, "credentials") }

// errOpenCodeOptIn refuses OpenCode without --opencode-key-file.
var errOpenCodeOptIn = exit.New(exit.Usage, "OpenCode cannot run a key helper, so hep keeps its key in a "+
	"plaintext mode-0600 file; pass --opencode-key-file to accept that, or leave OpenCode out")

// requireKeyFileOptIn refuses a key-mode selection with OpenCode without
// the opt-in.
func requireKeyFileOptIn(selected []gateway.Detected, flags installFlags) error {
	if !flags.openCodeAllowed() && containsDetected(selected, openCode) {
		return errOpenCodeOptIn
	}

	return nil
}

// openCodeAllowed: OpenCode needs no key file in login mode, and in key mode
// only with --opencode-key-file.
func (flags installFlags) openCodeAllowed() bool {
	return flags.auth == gateway.AuthLogin || flags.openCodeKeyFile
}

// pluginInstall is how to install the hepos plugin in each harness.
const pluginInstall = "https://github.com/hepdevorg/hep-plugins#install"

func supported(d gateway.Detected, auth string) error {
	switch {
	case d.PluginModels:
		return exit.New(exit.Blocked, d.Name+" gets hepos Gateway from the hepos plugin ("+pluginInstall+
			"), not from hep install gateway")
	case d.Plan == nil:
		return exit.New(exit.Blocked, d.Name+" runs only its own models, so hepos Gateway cannot be installed in it")
	case !d.Found:
		return exit.New(exit.NotFound, d.Name+" ("+d.Binary+") is not on PATH")
	case !d.Known:
		return exit.New(exit.Blocked, "could not read "+d.Name+"'s version (`"+d.Binary+" --version`)")
	case !d.Supports(auth):
		return exit.New(exit.Blocked, fmt.Sprintf("%s %s is too old; hep needs %s or later",
			d.Name, d.Version, d.Min(auth)))
	}

	return nil
}

// pick is the interactive multi-select. In key mode OpenCode starts
// unticked, and cannot be ticked, without --opencode-key-file.
func (r *gatewayRun) pick(
	ctx context.Context,
	detected []gateway.Detected,
	installed []*gateway.Install,
	flags installFlags,
) ([]gateway.Detected, error) {
	states := map[string]string{}

	for _, install := range installed {
		label := "installed"
		if len(gateway.Drift(install)) > 0 {
			label = "installed, modified by you"
		} else if install.HepVersion != "" && install.HepVersion != versionString() {
			label = "installed by hep " + install.HepVersion + ", outdated"
		}

		states[install.Target()] = label
	}

	s := &multiSelect{
		title:   fmt.Sprintf("Connect these harnesses to %s (%s):", r.profile.Display, r.profile.Provider),
		noun:    "harness",
		choices: make([]choice, len(detected)),
		refuse: func(i int) error {
			if err := supported(detected[i], flags.auth); err != nil {
				return err
			}

			if detected[i].ID == openCode && !flags.openCodeAllowed() {
				return errOpenCodeOptIn
			}

			return nil
		},
	}

	for i, d := range detected {
		s.choices[i] = r.pickChoice(d, states, flags.auth)
		s.choices[i].ticked = s.refuse(i) == nil
	}

	picked, err := r.env.pick(ctx, r.errOut(), s)
	if err != nil {
		return nil, err
	}

	return pickedOf(detected, picked), nil
}

// pickChoice is d's row in the harness picker, with its state from states
// keyed by install target.
func (r *gatewayRun) pickChoice(d gateway.Detected, states map[string]string, auth string) choice {
	switch {
	case d.PluginModels:
		return choice{off: d.Name + ": gets its models from the hepos plugin"}
	case d.Plan == nil:
		return choice{off: d.Name + ": runs only its own models"}
	case !d.Found:
		return choice{off: d.Name + ": not found on PATH"}
	case !d.Known:
		return choice{off: d.Name + ": version unknown"}
	case !d.Supports(auth):
		return choice{off: fmt.Sprintf("%s %s: needs %s or later", d.Name, d.Version, d.Min(auth))}
	}

	state, profiles := pickState(states, d.ID)

	notes := []string{}
	if profiles != "" {
		notes = append(notes, profiles)
	}

	if d.Note != "" {
		notes = append(notes, d.Note)
	}

	if auth == gateway.AuthKey && d.KeyNote != "" {
		notes = append(notes, d.KeyNote)
	}

	if auth == gateway.AuthLogin {
		notes = append(notes, r.signInHow(d, false))
	}

	return choice{label: d.Name + " " + d.Version.String(), state: state, note: strings.Join(notes, "\n")}
}

func (r *gatewayRun) confirm(ctx context.Context, question string) (bool, error) {
	return r.env.confirm(ctx, r.errOut(), question)
}

// gatewayKey returns the key to install with and whether it is already
// stored: the one `hep install` read for this product, else one line of
// stdin with --key-stdin, else the stored one, else a no-echo prompt. It
// never echoes the key.
func (r *gatewayRun) gatewayKey(flags installFlags) ([]byte, bool, error) {
	if flags.key != nil {
		return flags.key, false, nil
	}

	if flags.keyStdin {
		key, err := readKeyLine(r.env, r.key.label)

		return key, false, err
	}

	key, found, err := r.storedKey()
	if err != nil {
		return nil, false, err
	}

	if found {
		if _, err = validKey(key, r.key.label); err != nil {
			return nil, false, r.retiredKey()
		}

		return key, true, nil
	}

	if !r.interactive() || r.env.ReadSecret == nil {
		return nil, false, exit.New(exit.Auth, "no "+r.key.label+" hep_ key stored for --env "+r.profile.Name+
			"; create one in "+r.key.where+" and pipe it with --key-stdin")
	}

	body, err := r.env.ReadSecret("Paste your " + r.key.label + " hep_ key from " + r.key.where + ": ")
	if err != nil {
		return nil, false, err
	}

	key, err = validKey(body, r.key.label)

	return key, false, err
}

// readKeyLine reads and validates one hep_ key line of stdin, through the
// prompts' buffer (which may already hold it).
func readKeyLine(env *Env, label string) ([]byte, error) {
	line, err := env.input().ReadSlice('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		if errors.Is(err, bufio.ErrBufferFull) {
			return nil, exit.New(exit.Usage, "the "+label+" key is too long")
		}

		return nil, err
	}

	if len(bytes.TrimSpace(line)) == 0 {
		return nil, exit.New(exit.Usage, "--key-stdin read no "+label+" key; pipe one hep_ key per line ("+
			"`hep install`: one for each product in picker order)")
	}

	return validKey(bytes.Clone(line), label)
}

// retiredKey refuses a stored key without a scoped workspace key's shape: a
// hep-v1- key from before scoped keys, which no product takes any more.
func (r *gatewayRun) retiredKey() error {
	return exit.New(exit.Auth, "the stored "+r.key.label+" key for --env "+r.profile.Name+" is not a hep_ key "+
		"(hep-v1- keys are retired); create a hep_ key in "+r.key.where+" and store it with `"+r.key.install+
		" --auth key --key-stdin --env "+r.profile.Name+" < key.txt`")
}

// storedKey loads the environment's stored key; found is false when none is
// stored or the OS credential store is unreachable.
func (r *gatewayRun) storedKey() (key []byte, found bool, err error) {
	key, _, err = r.loadKey()
	switch {
	case err == nil:
		return key, true, nil
	case errors.Is(err, credentials.ErrNotFound) || errors.Is(err, credentials.ErrUnavailable):
		return nil, false, nil
	default:
		return nil, false, err
	}
}

// keyUnchanged refuses to go on when, while hep waited for the lock, another
// hep stored, changed or deleted the key this run read (stored) or found
// missing and asked for (!stored).
func (r *gatewayRun) keyUnchanged(key []byte, stored bool) error {
	current, found, err := r.storedKey()
	if err != nil {
		return err
	}

	if found != stored || (found && !bytes.Equal(current, key)) {
		return exit.New(exit.Conflict, "another hep command changed the stored "+r.key.label+" key for --env "+
			r.profile.Name+" meanwhile; re-run "+r.key.install)
	}

	return nil
}

// validKey trims body and checks it has a scoped workspace key's shape
// (gateway.ScopedKeyShape). The product decides whether the key is valid;
// the key is never repeated.
func validKey(body []byte, label string) ([]byte, error) {
	key := bytes.TrimSpace(body)

	switch {
	case len(key) > maxKey:
		return nil, exit.New(exit.Usage, "the key is too long")
	case !gateway.ScopedKeyShape(key):
		return nil, exit.New(exit.Usage, fmt.Sprintf("a %s key is a scoped workspace key: %s and %d more letters, "+
			"digits, - or _ (create one in Accounts → Workspace → API keys)", label, gateway.ScopedKeyPrefix,
			gateway.ScopedKeyLength-len(gateway.ScopedKeyPrefix)))
	}

	return key, nil
}

func (r *gatewayRun) printSummary(plans []gateway.HarnessPlan) {
	w := r.errOut()

	for _, plan := range plans {
		for _, change := range plan.Changes {
			action := "update"

			switch {
			case change.Delete:
				action = "remove"
			case change.Restore != "":
				action = "restore"
			case !change.Existed:
				action = "create"
			}

			fmt.Fprintf(w, "  %-12s %-7s %s\n", plan.Label(), action, r.home(change.Path))
		}
	}
}

// printWarnings says what a plan leaves for the person to know.
func (r *gatewayRun) printWarnings(plan *gateway.InstallPlan) {
	for _, warning := range plan.Warnings {
		fmt.Fprintln(r.errOut(), "hep: warning: "+warning)
	}

	for _, note := range plan.Notes {
		fmt.Fprintln(r.errOut(), "hep: "+note)
	}
}

type harnessReport struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Profile is an omp install's profile.
	Profile string   `json:"profile,omitempty"`
	Files   []string `json:"files"`
	Changed bool     `json:"changed"`
	// Kept are backups hep leaves for the person to compare and remove.
	Kept []gateway.KeptBackup `json:"kept,omitempty"`
	// SignIn (login mode) is who signs the harness in to hepos (hep or the
	// harness itself), and SignInHow how.
	SignIn    string `json:"sign_in,omitempty"`
	SignInHow string `json:"sign_in_how,omitempty"`
}

// printKept names the backups an applied plan left in place.
func (r *gatewayRun) printKept(plans []gateway.HarnessPlan) {
	for _, plan := range plans {
		for _, kept := range plan.Kept {
			if kept.Changed {
				fmt.Fprintf(r.errOut(), "hep: kept the backup %s; it changed after hep read it, so %s was "+
					"restored from what hep read before\n", kept.Backup, kept.File)

				continue
			}

			fmt.Fprintf(r.errOut(), "hep: kept the backup %s; %s was not restored byte for byte\n",
				kept.Backup, kept.File)
		}
	}
}

type installReport struct {
	Env       string          `json:"env"`
	Provider  string          `json:"provider"`
	Auth      string          `json:"auth,omitempty"`
	Harnesses []harnessReport `json:"harnesses"`
	DryRun    bool            `json:"dry_run"`
}

func (r *gatewayRun) printInstallPlan(plan *gateway.InstallPlan, dryRun bool) error {
	login := plan.Request.Auth == gateway.AuthLogin
	report := installReport{Env: r.profile.Name, Provider: r.profile.Provider, Auth: plan.Request.Auth, DryRun: dryRun}

	for _, harness := range plan.Plans {
		entry := harnessReport{
			ID: harness.ID, Name: harness.Name, Profile: harness.Profile, Files: harness.Files,
			Changed: len(harness.Changes) > 0,
			Kept:    harness.Kept,
		}
		if login {
			entry.SignIn = gateway.LoginSignIn(harness.ID, harness.Version)
			entry.SignInHow = r.signInHow(harness.Detected, plan.Request.CodexDevice)
		}

		report.Harnesses = append(report.Harnesses, entry)
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	w := r.out()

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

	fmt.Fprintf(w, "%s (%s):\n", r.env.styleOf(w).Named(r.profile.Display), r.profile.Provider)

	for _, harness := range plan.Plans {
		status := "up to date"
		if len(harness.Changes) > 0 {
			status = "configured"
		}

		files := make([]string, 0, len(harness.Files))
		for _, file := range harness.Files {
			files = append(files, r.home(file))
		}

		fmt.Fprintf(w, "  %-12s %s: %s\n", harness.Label(), status, strings.Join(files, ", "))

		if login {
			fmt.Fprintf(w, "  %-12s %s\n", "", r.signInHow(harness.Detected, plan.Request.CodexDevice))
		}

		if harness.ID == claudeCode {
			r.printClaudeContext(plan)
		}
	}

	if containsHarness(plan.Plans, "claude-code") {
		r.warnNoClaudeModel(plan.Request.Models)
	}

	if login {
		fmt.Fprintf(w, "Each harness lists the %s models of your workspace once it is signed in", r.profile.Provider)

		fmt.Fprint(w, r.codexCommand(plan))

		fmt.Fprintln(w, ".")

		return nil
	}

	fmt.Fprintf(w, "Pick a %s model in each harness", r.profile.Provider)

	if models := plan.Request.Models; len(models) > 0 {
		example := r.profile.Provider + "/" + models[0].ID
		inCopilot := gateway.CopilotProvider(r.profile, models[0]) + "/" + models[0].ID

		switch {
		case inCopilot == example || !containsHarness(plan.Plans, copilot):
			fmt.Fprintf(w, ", for example %s", example)
		case len(plan.Plans) == 1:
			fmt.Fprintf(w, ", for example %s", inCopilot)
		default:
			fmt.Fprintf(w, ", for example %s (%s: %s)", example, harnessName(copilot), inCopilot)
		}
	}

	if containsHarness(plan.Plans, "claude-code") {
		fmt.Fprint(w, " (Claude Code: /model, where Opus, Sonnet and Haiku run on the workspace's newest ones)")
	}

	fmt.Fprint(w, r.codexCommand(plan))
	fmt.Fprintln(w, ".")

	return nil
}

// codexCommand is how Codex starts with hepos after plan, "" without Codex.
func (r *gatewayRun) codexCommand(plan *gateway.InstallPlan) string {
	switch {
	case !containsHarness(plan.Plans, codex):
		return ""
	case plan.CodexDefault:
		return " (Codex: codex, where hepos is now the default)"
	default:
		return " (Codex: codex --profile " + r.profile.Provider + ")"
	}
}

// containsTarget reports whether plans hold target.
func containsTarget(plans []gateway.HarnessPlan, target string) bool {
	return slices.ContainsFunc(plans, func(plan gateway.HarnessPlan) bool { return plan.Target() == target })
}

func containsHarness(plans []gateway.HarnessPlan, id string) bool {
	return slices.ContainsFunc(plans, func(plan gateway.HarnessPlan) bool { return plan.ID == id })
}

// ---------------------------------------------------------------- uninstall

func gatewayUninstallCommand(env *Env) *cobra.Command {
	var (
		envName                       string
		harnesses, ompProfiles        []string
		dryRun, yes, force, forgetKey bool
	)

	command := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove hepos Gateway from harnesses and restore what was there before",
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := newGatewayRun(env, cmd, envName)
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

			plan, err := run.service.PlanUninstall(gateway.ProductGateway, run.profile, names, force)
			if err != nil {
				return err
			}

			if forgetKey && len(names) > 0 {
				if err = run.refuseLogoutWhileInstalled(gateway.ProductGateway, names); err != nil {
					return err
				}
			}

			if dryRun {
				return run.printUninstall(plan, true, nil)
			}

			if plan.Changed() && run.interactive() && !yes {
				run.printSummary(plan.Plans)

				ok, err := run.confirm(cmd.Context(), "Remove hepos Gateway from these files?")
				if err != nil {
					return err
				}

				if !ok {
					return exit.New(exit.OK, "cancelled; nothing was changed")
				}
			}

			removed, err := run.removedInstalls(gateway.ProductGateway, plan)
			if err != nil {
				return err
			}

			var (
				logout     *logoutReport
				logoutErrs []error
			)

			// The harnesses sign out while their extensions are still
			// there (OpenCode's goes through its plugin). A failure stops
			// nothing else: what could not be signed out is reported.
			if forgetKey {
				logout = &logoutReport{Session: "none"}

				keep, err := run.signOutHarnesses(cmd.Context(), removed, logout)
				logoutErrs = append(logoutErrs, err)

				// A harness whose sign-out failed stays installed and
				// recorded, so the same command can retry it.
				plan.Plans = slices.DeleteFunc(plan.Plans, func(p gateway.HarnessPlan) bool {
					return slices.Contains(keep, p.Target())
				})
				removed = slices.DeleteFunc(removed, func(i *gateway.Install) bool {
					return slices.Contains(keep, i.Target())
				})
			}

			if err = run.service.ApplyUninstall(plan); err != nil {
				return errors.Join(append(logoutErrs, err)...)
			}

			logoutErrs = append(logoutErrs, run.unregisterClaudePlugin(cmd.Context(), removed))

			// The extensions are gone; so is what they reported.
			for _, install := range removed {
				if err = gateway.RemoveExtensionStatus(run.service.Dir, run.profile, install); err != nil {
					logoutErrs = append(logoutErrs, err)
				}
			}

			if forgetKey {
				_, _, keyErr := run.service.Store.Load(run.profile.CredentialName())
				keyInstall := slices.ContainsFunc(
					removed,
					func(i *gateway.Install) bool { return i.Auth == gateway.AuthKey },
				)

				deleted := false

				if keyErr == nil || keyInstall {
					deleteErr := run.logout()
					deleted = keyErr == nil && deleteErr == nil
					logoutErrs = append(logoutErrs, deleteErr)
				}

				logout.KeyDeleted = &deleted
				logoutErrs = append(logoutErrs, run.signOutHep(cmd.Context(), removed, logout))
			}

			run.printKept(plan.Plans)

			return errors.Join(append(logoutErrs, run.printUninstall(plan, false, logout))...)
		},
	}

	f := command.Flags()
	f.StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.StringSliceVar(&harnesses, "harness", nil, "Harnesses to remove (default: every installed one)")
	addOMPProfileFlag(f, &ompProfiles, "omp profile to remove from (repeatable; \"default\" is the default "+
		"profile); default: every profile")
	f.BoolVar(&dryRun, "dry-run", false, "Print the changes as a diff and write nothing")
	f.BoolVar(&yes, "yes", false, "Do not ask for confirmation")
	f.BoolVar(&force, "force", false, "Restore managed values even if you changed them since hep wrote them")
	f.BoolVar(&forgetKey, "logout", false, "Also sign out: delete the stored key, sign hep out once no remaining "+
		"install uses its sign-in, and sign the removed harnesses out where they have a command for it")

	return command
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
		if install.Auth == gateway.AuthKey && !slices.ContainsFunc(names, install.Matches) {
			remaining = append(remaining, install.Target())
		}
	}

	if len(remaining) > 0 {
		return exit.New(exit.Usage, "--logout deletes the key "+strings.Join(remaining, ", ")+
			" still use; uninstall them too, or leave out --logout")
	}

	return nil
}

// logout deletes every copy of the environment's key: the stored one and
// OpenCode's key file.
func (r *gatewayRun) logout() error {
	keyFile := gateway.OpenCodeKeyFile(r.credentialsDir(), r.profile)
	if err := os.Remove(keyFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return r.service.Store.Delete(r.profile.CredentialName())
}

// removedInstalls are the install records of product plan removes.
func (r *gatewayRun) removedInstalls(product string, plan *gateway.UninstallPlan) ([]*gateway.Install, error) {
	installs, err := r.service.Installed(product, r.profile)
	if err != nil {
		return nil, err
	}

	var removed []*gateway.Install

	for _, install := range installs {
		if containsTarget(plan.Plans, install.Target()) {
			removed = append(removed, install)
		}
	}

	return removed, nil
}

type uninstallReport struct {
	installReport
	Logout *logoutReport `json:"logout,omitempty"`
}

func (r *gatewayRun) printUninstall(plan *gateway.UninstallPlan, dryRun bool, logout *logoutReport) error {
	report := uninstallReport{
		installReport: installReport{Env: r.profile.Name, Provider: r.profile.Provider, DryRun: dryRun},
		Logout:        logout,
	}

	for _, harness := range plan.Plans {
		report.Harnesses = append(report.Harnesses, harnessReport{
			ID: harness.ID, Name: harness.Name, Profile: harness.Profile, Files: harness.Files,
			Changed: len(harness.Changes) > 0,
			Kept:    harness.Kept,
		})
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	w := r.out()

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

	if len(plan.Plans) == 0 {
		fmt.Fprintln(w, "Nothing installed for --env "+r.profile.Name+".")

		return nil
	}

	for _, harness := range plan.Plans {
		fmt.Fprintf(w, "  %-12s removed\n", harness.Label())
	}

	if logout != nil {
		r.printLogout(logout)
	}

	return nil
}

// ---------------------------------------------------------------- status

type statusEntry struct {
	Harness string `json:"harness"`
	Name    string `json:"name"`
	// Profile is an omp install's profile.
	Profile    string   `json:"profile,omitempty"`
	Auth       string   `json:"auth"`
	HepVersion string   `json:"hep_version"`
	Version    string   `json:"harness_version,omitempty"`
	Files      []string `json:"files"`
	Drift      []string `json:"drift"`
	// RecoveryPending are earlier changes hep could not finish; install and
	// uninstall refuse until they are.
	RecoveryPending []string `json:"recovery_pending,omitempty"`
	Found           bool     `json:"found"`
	Supported       bool     `json:"supported"`
	Outdated        bool     `json:"outdated"`
	InstalledAt     string   `json:"installed_at"`
	// SignIn is a login-mode install's hepos sign-in.
	SignIn *signInStatus `json:"sign_in,omitempty"`
	// Problems (Codex) are settings to put right, and Notes what hep knows
	// about the models it starts on.
	Problems []string `json:"problems,omitempty"`
	Notes    []string `json:"notes,omitempty"`
	// Claude Code only: the settings scope, the executable apiKeyHelper runs,
	// the models its aliases map to and the hepos plugin's registration
	// (user scope only).
	APIKeyHelper *string             `json:"api_key_helper,omitempty"`
	MappedModels *[]claudeMapped     `json:"mapped_models,omitempty"`
	Plugin       *claudePluginStatus `json:"plugin,omitempty"`
	Scope        string              `json:"scope,omitempty"`
}

type statusReport struct {
	// Session is hep's own sign-in (login mode's Claude Code and older
	// Codex), checked against /v1/models when an install uses it.
	Session     *sessionStatus `json:"session"`
	Env         string         `json:"env"`
	Provider    string         `json:"provider"`
	Key         string         `json:"key"`
	ModelsError string         `json:"models_error,omitempty"`
	Installs    []statusEntry  `json:"installs"`
	Models      int            `json:"models"`
	// OpenCodeKeyStale: OpenCode's key file, by the manifest, holds another
	// key than the stored one (a key change that did not reach it).
	OpenCodeKeyStale bool `json:"opencode_key_stale"`
}

// collectStatus is the hepos Gateway's part of `hep status`.
func (r *gatewayRun) collectStatus(ctx context.Context) (*statusReport, error) {
	installs, err := r.service.Installed(gateway.ProductGateway, r.profile)
	if err != nil {
		return nil, err
	}

	report := &statusReport{Env: r.profile.Name, Provider: r.profile.Provider, Installs: []statusEntry{}}
	report.Session = r.sessionStatus(ctx, !r.profile.Overridden() && slices.ContainsFunc(installs,
		func(install *gateway.Install) bool { return install.SignIn == gateway.SignInHep }))
	detected := map[string]gateway.Detected{}

	for _, d := range r.service.Detect(ctx) {
		detected[d.ID] = d
	}

	for _, install := range installs {
		d := detected[install.Harness]
		entry := statusEntry{
			Harness: install.Harness, Name: d.Name, Profile: install.HarnessProfile, Auth: install.Auth,
			HepVersion: install.HepVersion,
			Files:      []string{}, Drift: gateway.Drift(install), Found: d.Found, Supported: d.Supports(install.Auth),
			RecoveryPending: install.RecoveryPending(),
			Outdated:        install.HepVersion != versionString(),
			InstalledAt:     install.InstalledAt.UTC().Format("2006-01-02T15:04:05Z"),
			SignIn:          r.signInOf(install, report.Session),
		}

		if d.Known {
			entry.Version = d.Version.String()
		}

		for path := range install.Files {
			entry.Files = append(entry.Files, path)
		}

		report.Installs = append(report.Installs, entry)
	}

	key, location, err := r.service.Store.Load(r.profile.CredentialName())

	// keyModels is the listing with the stored key, nil when not read.
	var keyModels []gateway.Model

	switch {
	case err == nil && !gateway.ScopedKeyShape(key):
		// A retired hep-v1- key is never sent, not even to list models.
		report.Key = keyRetired
		report.ModelsError = r.retiredKey().Error()
	case err == nil:
		report.Key = string(location)

		for _, install := range installs {
			if install.Harness == openCode && install.Auth == gateway.AuthKey &&
				gateway.OpenCodeKeyStale(install, r.credentialsDir(), r.profile, key) {
				report.OpenCodeKeyStale = true
			}
		}

		models, _, err := gateway.FetchModels(ctx, r.service.HTTP, r.profile, key, "hep-cli")
		if err != nil {
			report.ModelsError = err.Error()
		} else {
			report.Models, keyModels = len(models), models
		}
	case errors.Is(err, credentials.ErrNotFound):
		report.Key = "missing"
	default:
		report.Key = "unavailable"
	}

	for i, install := range installs {
		if install.Harness == codex {
			r.codexStatus(ctx, &report.Installs[i], install, report.Session, keyModels)
		}

		if install.Harness != claudeCode {
			continue
		}

		served := report.Session.models
		if install.Auth == gateway.AuthKey {
			served = keyModels
		}

		r.claudeStatus(&report.Installs[i], install, served)
	}

	return report, nil
}

// codexStatus adds to entry what Codex's configuration makes of install.
// keyModels is the listing with the stored key, nil when not read.
func (r *gatewayRun) codexStatus(
	ctx context.Context,
	entry *statusEntry,
	install *gateway.Install,
	session *sessionStatus,
	keyModels []gateway.Model,
) {
	state, err := gateway.InspectCodex(install, r.profile)
	if err != nil {
		entry.Problems = []string{err.Error()}

		return
	}

	command := "run `hep install gateway --harness codex --env " + r.profile.Name + "`"

	restore := command
	if state.MadeDefault {
		restore = strings.TrimSuffix(command, "`") + " --make-default`"
	}

	for _, file := range state.WebSearch {
		entry.Problems = append(entry.Problems, "Codex uses hepos by default through "+file+" with its web search "+
			"on, which hepos refuses on some models and plans; "+restore)
	}

	for _, file := range state.WebSearchOff {
		entry.Problems = append(entry.Problems, "Codex no longer uses hepos by default, but the web search hep "+
			"turned off for it in "+file+" is still off; "+command+" to restore yours")
	}

	if len(state.Models) == 0 {
		return
	}

	var catalog gateway.CodexCatalog

	if install.Auth == gateway.AuthKey {
		catalog = gateway.CodexKeyCatalog(keyModels)
	} else if session.SignedIn && !r.profile.Overridden() {
		version, _ := gateway.ParseVersion(install.HarnessVersion)
		catalog = r.codexCatalog(ctx, version)
	}

	for _, model := range state.Models {
		if note := model.Note(r.profile, catalog); note != "" {
			entry.Notes = append(entry.Notes, note)
		}
	}
}

// printStatus prints report as text.
func (r *gatewayRun) printStatus(report *statusReport) {
	w := r.out()
	fmt.Fprintf(w, "%s (%s)", r.env.styleOf(w).Named(r.profile.Display), r.profile.Provider)

	// The key matters once stored or while key-mode installs need it.
	keyMode := slices.ContainsFunc(report.Installs, func(e statusEntry) bool { return e.Auth == gateway.AuthKey })

	switch {
	case report.ModelsError != "":
		fmt.Fprintf(w, ", key: %s, /v1/models: %s\n", report.Key, report.ModelsError)
	case report.Key == "keyring" || report.Key == "file":
		fmt.Fprintf(w, ", key: %s, /v1/models: %d models\n", report.Key, report.Models)
	case keyMode || len(report.Installs) == 0:
		fmt.Fprintf(w, ", key: %s\n", report.Key)
	default:
		fmt.Fprintln(w)
	}

	if report.Session.SignedIn || report.Session.Error != "" {
		fmt.Fprintf(w, "hep's sign-in: %s\n", describeSignIn(&signInStatus{
			By: "session", SignedIn: report.Session.SignedIn, Subject: report.Session.Subject,
			Email: report.Session.Email, Workspace: report.Session.Workspace,
			WorkspaceName: report.Session.WorkspaceName, Error: report.Session.Error,
			AccessExpiresAt: report.Session.AccessExpiresAt, Models: report.Session.Models,
		}))
	}

	if report.OpenCodeKeyStale {
		fmt.Fprintf(w, "OpenCode's key file is missing or holds another key than the stored one; run "+
			"`hep install gateway --harness opencode --opencode-key-file --force --env %s`.\n", r.profile.Name)
	}

	if len(report.Installs) == 0 {
		fmt.Fprintln(w, commandHints(r.cmd, "Nothing installed. Run `hep install gateway`."))

		return
	}

	for _, entry := range report.Installs {
		state := "ok"

		switch {
		case len(entry.RecoveryPending) > 0:
			state = "recovery pending: " + strings.Join(entry.RecoveryPending, "; ") +
				"; fix that and re-run `hep install gateway`"
		case !entry.Found:
			state = "harness not found on PATH"
		case len(entry.Drift) > 0:
			state = "modified: " + strings.Join(entry.Drift, "; ")
		case entry.Outdated:
			state = "installed by hep " + entry.HepVersion + "; re-run `hep install gateway`"
		}

		name := entry.Name
		if name == "" {
			name = entry.Harness
		}

		fmt.Fprintf(w, "  %-12s %-8s %s %s\n", gateway.Label(name, entry.Profile), entry.Version, entry.Auth,
			commandHints(r.cmd, state))

		if entry.SignIn != nil {
			fmt.Fprintf(w, "  %-12s %-8s sign-in: %s\n", "", "", describeSignIn(entry.SignIn))
		}

		for _, problem := range entry.Problems {
			fmt.Fprintf(w, "  %-12s %-8s problem: %s\n", "", "", problem)
		}

		for _, note := range entry.Notes {
			fmt.Fprintf(w, "  %-12s %-8s %s\n", "", "", note)
		}
	}
}

// ---------------------------------------------------------------- token

// These providers ship with their host plugin, not with hep install. They
// can explicitly request a short-lived login token but never hep's stored key.
func pluginProvider(harness string) bool {
	h, ok := gateway.LookupHarness(harness)

	return ok && h.PluginModels
}

func gatewayTokenCommand(env *Env) *cobra.Command {
	var envName, harness, auth, realm string

	command := &cobra.Command{
		Use:   "token",
		Short: "Print the gateway credential for a harness's key helper (never to a terminal)",
		Long: "Harnesses run this as their credential helper. With --auth login (Claude Code, " +
			"Copilot CLI, Codex before 0.166, Hermes or OpenClaw) it prints a hepos access token from " +
			"hep's sign-in (`hep login`), refreshing it when 11 minutes or less remain; with --auth key " +
			"(the default, as configurations before login mode were written) the stored key. It writes to " +
			"stdout only when stdout is a pipe, never to a terminal.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, ok := gateway.LookupHarness(harness)
			plugin := id.PluginModels

			if !ok {
				return exit.New(exit.Usage, "--harness must name the harness asking; see `hep gateway token --help`")
			}

			if plugin && (auth != gateway.AuthLogin || realm == "" || !cmd.Flags().Changed("env")) {
				return exit.New(exit.Usage, "the plugin must specify --auth login, --env and --realm")
			}

			if env.Terminal != nil && env.Terminal(env.Stdout) {
				return exit.New(exit.Blocked, "hep gateway token writes the credential only to a program that "+
					"reads it (a harness's key helper), never to a terminal")
			}

			if err := refuseOverrides(env, cmd, "hep gateway token hands a credential to a harness, which sends it "+
				"to the compiled --env hosts hep installed"); err != nil {
				return err
			}

			run, err := newGatewayRun(env, cmd, envName)
			if err != nil {
				return err
			}

			// An old helper still points at its old Gateway. It must not
			// hand the new realm's credential to that configuration.
			if first(realm, run.profile.Name) != run.profile.StoreName() {
				if plugin {
					return exit.New(exit.Blocked, "the Gateway hosts changed; update the hepos plugin")
				}

				return exit.New(exit.Blocked, "the Gateway hosts changed; run `hep install gateway --env "+
					run.profile.Name+"` again to update the harness")
			}

			if auth == gateway.AuthLogin {
				// Only harnesses that cannot sign in themselves get hep's
				// sign-in; the others hold their own. The helper does not know
				// its harness's version, so any that ever used it may.
				if !plugin && gateway.LoginSignIn(id.ID, gateway.Version{}) != gateway.SignInHep {
					return exit.New(exit.Usage, id.Name+" signs in to hepos itself in login mode")
				}

				return run.loginToken(cmd.Context())
			}

			if auth != gateway.AuthKey {
				return exit.New(exit.Usage, "--auth must be key or login")
			}

			key, _, err := run.service.Store.Load(run.profile.CredentialName())
			if err != nil {
				if errors.Is(err, credentials.ErrNotFound) {
					return exit.New(exit.Auth, "no hepos Gateway key stored for --env "+run.profile.Name+
						"; run `hep install gateway`")
				}

				return err
			}

			// A retired hep-v1- key would only be refused by the Gateway.
			if !gateway.ScopedKeyShape(key) {
				return run.retiredKey()
			}

			_, err = cmd.OutOrStdout().Write(key)

			return err
		},
	}

	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	command.Flags().StringVar(&harness, "harness", "",
		"The harness asking (omp, claude-code, codex, opencode, pi, copilot; login only: hermes, openclaw)")
	command.Flags().StringVar(&realm, "realm", "", "The Gateway credential realm recorded by hep install")
	command.Flags().StringVar(&auth, "auth", gateway.AuthKey,
		"The credential the harness's configuration asks for: key or login")

	return command
}
