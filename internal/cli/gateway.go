package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	// CodexChecks replaces codexCheckBudget, PluginLimit pluginLimit, and
	// KeyLimit keyLimit.
	CodexChecks time.Duration
	PluginLimit time.Duration
	KeyLimit    time.Duration
}

// maxKey bounds a key read from stdin or the prompt.
const maxKey = 4 << 10

func gatewayCommand(env *Env) *cobra.Command {
	command := &cobra.Command{
		Use:   "gateway",
		Short: "Hand hepos Gateway credentials and models to harnesses",
		Long: "Print the credential harnesses read (token): an access token from hep's sign-in (`hep login`) or " +
			"the stored key. refresh rewrites the models hep wrote for Claude Code or Copilot CLI. requests shows what the " +
			"workspace stored. `hep install` sets the harnesses up, `hep uninstall` puts them back, and `hep status` shows them.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	command.AddCommand(gatewayTokenCommand(env), gatewayRefreshCommand(env), gatewayRequestsCommand(env))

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
	// unattended: nobody answers prompts, even in a terminal (--json).
	unattended bool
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
	// where tells the person where to create the key, and remedy what to run
	// with it.
	where  string
	remedy string
}

// loadKey, saveKey and deleteKey read, store and delete the run's product
// key.
func (r *gatewayRun) loadKey() ([]byte, credentials.Location, error) {
	return r.service.Store.Load(r.key.credential)
}

func (r *gatewayRun) saveKey(key []byte) (credentials.Location, error) {
	return r.service.Store.Save(r.key.credential, key)
}

// gatewayKeyFor is the hepos Gateway's key for profile.
func gatewayKeyFor(profile gateway.Profile) productKey {
	return productKey{
		credential: profile.CredentialName(), label: "hepos Gateway", where: profile.KeysPage(),
		remedy: keyRemedy(profile, "TOOL"),
	}
}

// keyRemedy stores a new key for the harnesses, which use one already.
func keyRemedy(profile gateway.Profile, harnesses string) string {
	return "run `hep install --harness " + harnesses + " --key-stdin --env " + profile.Name + " < key.txt`"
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
	return !r.unattended && r.env.Terminal != nil && r.env.Terminal(r.env.Stdin)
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

// openCode, copilot and codex are OpenCode's, GitHub Copilot CLI's and Codex's
// harness IDs.
const (
	openCode = "opencode"
	copilot  = "copilot"
	codex    = "codex"
)

func (r *gatewayRun) credentialsDir() string { return credentialsDir(r.service) }

func credentialsDir(service *gateway.Service) string {
	return filepath.Join(service.Dir, "credentials")
}

// errOpenCodeOptIn refuses OpenCode without --opencode-key-file.
var errOpenCodeOptIn = exit.New(exit.Usage, "OpenCode cannot run a key helper, so hep keeps its key in a "+
	"plaintext mode-0600 file; pass --opencode-key-file to accept that, or leave OpenCode out")

func (r *gatewayRun) confirm(ctx context.Context, question string) (bool, error) {
	return r.env.confirm(ctx, r.errOut(), question)
}

// gatewayKey returns the key to install with and whether it is already
// stored: one line of stdin with --key-stdin, else the stored one, else a
// no-echo prompt. It never echoes the key.
func (r *gatewayRun) gatewayKey(keyStdin bool) ([]byte, bool, error) {
	if keyStdin {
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
		return nil, exit.New(exit.Usage, "--key-stdin read no "+label+" key; pipe one hep_ key")
	}

	return validKey(bytes.Clone(line), label)
}

// retiredKey refuses a stored key without a scoped workspace key's shape: a
// hep-v1- key from before scoped keys, which no product takes any more.
func (r *gatewayRun) retiredKey() error {
	return exit.New(exit.Auth, "the stored "+r.key.label+" key for --env "+r.profile.Name+" is not a hep_ key "+
		"(hep-v1- keys are retired); create a hep_ key in "+r.key.where+", then "+r.key.remedy)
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
			r.profile.Name+" meanwhile; re-run hep install")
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

// printSummary lists the file changes of plans.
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

// printKept names the backups an applied plan left in place, and what else it
// left.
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

		for _, note := range plan.Notes {
			fmt.Fprintln(r.errOut(), "hep: "+note)
		}
	}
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

// formerCommand takes out the models an earlier build of hep wrote in d, also
// where hep does not install into this version, or the person changed one.
func (r *gatewayRun) formerCommand(d gateway.Detected, drift []string) string {
	command := r.setUpCommand(d.ID, "")
	if installable(d, "") != nil {
		command = "hep uninstall " + gateway.TargetArgs(d.ID, "") + " --env " + r.profile.Name
	}

	if len(drift) > 0 {
		command += " --force"
	}

	return command
}

// collectStatus is the hepos Gateway's part of `hep status`.
func (r *gatewayRun) collectStatus(ctx context.Context) (*statusReport, error) {
	installs, err := r.service.Installed(gateway.ProductGateway, r.profile)
	if err != nil {
		return nil, err
	}

	report := &statusReport{Env: r.profile.Name, Provider: r.profile.Provider, Installs: []statusEntry{}}

	// The harnesses that use hep's sign-in, and those that use the key.
	var signedIn, keyed []string

	for _, install := range installs {
		switch {
		case install.Auth == gateway.AuthKey:
			keyed = append(keyed, install.Harness)
		case install.SignIn == gateway.SignInHep && !r.profile.Overridden():
			signedIn = append(signedIn, install.Harness)
		}
	}

	report.Session = r.sessionStatus(ctx, signedIn)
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
			InstalledAt:     install.InstalledAt.UTC().Format("2006-01-02T15:04:05Z"),
			SignIn:          r.signInOf(install, report.Session),
		}

		if d.Known {
			entry.Version = d.Version.String()
		}

		if later := modelsLater(d.Harness); later != "" {
			entry.Notes = []string{
				later + "; `" + r.formerCommand(d, entry.Drift) + "` takes out those an earlier hep wrote",
			}
		}

		for path := range install.Files {
			entry.Files = append(entry.Files, path)
		}

		report.Installs = append(report.Installs, entry)
	}

	key, location, err := r.service.Store.Load(r.profile.CredentialName())

	// keyModels is the listing with the stored key, nil when not read.
	var keyModels modelLists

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

		// Codex's status needs hep's own list, whatever it signs in with.
		keyModels, err = r.listModels(ctx, key, append([]string{codex}, keyed...)...)
		if err != nil {
			report.ModelsError = err.Error()
		} else {
			report.Models = len(keyModels.of(codex))
		}
	case errors.Is(err, credentials.ErrNotFound):
		report.Key = "missing"
	default:
		report.Key = "unavailable"
	}

	for i, install := range installs {
		served := report.Session.models.of(install.Harness)
		if install.Auth == gateway.AuthKey {
			served = keyModels.of(install.Harness)
		}

		report.Installs[i].Outdated = r.outdated(ctx, install, detected[install.Harness], served, key)

		if install.Harness == codex {
			r.codexStatus(ctx, &report.Installs[i], install, report.Session, keyModels.of(codex))
		}

		if install.Harness != claudeCode {
			continue
		}

		r.claudeStatus(&report.Installs[i], install, served)
	}

	return report, nil
}

// outdated reports whether hep would now write something else for install than
// what is there: never by hep's version alone, and not when it cannot tell.
// served is the listing with the install's credential, nil when not read.
func (r *gatewayRun) outdated(
	ctx context.Context, install *gateway.Install, d gateway.Detected, served []gateway.Model, key []byte,
) bool {
	if !d.Supports(install.Auth) || len(install.RecoveryPending()) > 0 ||
		!r.service.TargetsCurrentConfig(install, r.profile) || install.Auth == gateway.AuthKey && served == nil {
		return false
	}

	request := gateway.InstallRequest{
		Product: gateway.ProductGateway, Profile: r.profile, Auth: install.Auth, Scope: install.Scope,
		Harnesses: []gateway.Detected{d.WithProfile(install.HarnessProfile)}, Models: served, Key: key,
		ModelsUnlisted: served == nil, KeepClaudeMarketplace: true,
	}

	if install.Harness == codex {
		state, err := gateway.InspectCodex(install, r.profile)
		if err != nil {
			return false
		}

		request.MakeDefault, request.CodexDevice = state.MadeDefault, state.Device
		request.CodexFileStore = !r.service.Store.KeyringAvailable()
	}

	plan, err := r.service.PlanInstall(ctx, request)

	return err == nil && plan.Changed()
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

	command := "run `" + r.setUpCommand(codex, "") + "`"

	for _, file := range state.WebSearch {
		entry.Problems = append(entry.Problems, "Codex uses hepos by default through "+file+" with its web search "+
			"on, which hepos refuses on some models and plans; "+command)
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
			"`hep install --harness opencode --auth key --opencode-key-file --force --env %s`.\n", r.profile.Name)
	}

	if len(report.Installs) == 0 {
		fmt.Fprintln(w, commandHints(r.cmd, "Nothing installed. Run `hep install`."))

		return
	}

	for _, entry := range report.Installs {
		state := "ok"

		switch {
		case len(entry.RecoveryPending) > 0:
			state = "recovery pending: " + strings.Join(entry.RecoveryPending, "; ") +
				"; fix that and re-run `hep install`"
		case !entry.Found:
			state = "harness not found on PATH"
		case len(entry.Drift) > 0:
			state = "modified: " + strings.Join(entry.Drift, "; ")
		case entry.Outdated:
			state = "update available; run `hep install`"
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

			if !ok || id.PluginOnly {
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

				return exit.New(exit.Blocked, "the Gateway hosts changed; run `"+
					run.setUpCommand(id.ID, "")+"` again to update the harness")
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

			run.key.remedy = keyRemedy(run.profile, id.ID)

			key, _, err := run.service.Store.Load(run.profile.CredentialName())
			if err != nil {
				if errors.Is(err, credentials.ErrNotFound) {
					return exit.New(exit.Auth, "no hepos Gateway key stored for --env "+run.profile.Name+
						"; "+run.key.remedy)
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
