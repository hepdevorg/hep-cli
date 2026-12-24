package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// ---------------------------------------------------------------- install

// installLogin installs selected in login mode: no key, the extensions and
// plugin, Codex's own sign-in or hep's, and Claude Code on hep's.
func (r *gatewayRun) installLogin(ctx context.Context, selected []gateway.Detected, flags installFlags) error {
	usesHep := slices.ContainsFunc(selected, func(d gateway.Detected) bool { return d.RunsHep(gateway.AuthLogin) })

	codexNative := slices.ContainsFunc(selected, func(d gateway.Detected) bool {
		return d.ID == "codex" && gateway.LoginSignIn(d.ID, d.Version) == gateway.SignInHarness
	})
	noKeyring := codexNative && !r.service.Store.KeyringAvailable()

	// Codex keeps its own sign-in in the OS keyring, or (0.167 and later)
	// a file: refuse an older one without a keyring before anything else.
	for _, d := range selected {
		if noKeyring && d.ID == "codex" && !gateway.CodexCanStoreInFile(d.Version) {
			return exit.New(exit.Blocked, "Codex "+d.Version.String()+" keeps its hepos sign-in only in the OS "+
				"credential store, which is unavailable; upgrade Codex to 0.167 or later, or install it with --auth key")
		}
	}

	request := gateway.InstallRequest{
		Product: gateway.ProductGateway, Profile: r.profile, Auth: gateway.AuthLogin, Scope: flags.scope,
		Harnesses:   selected,
		MakeDefault: flags.makeDefault, Force: flags.force, CodexFileStore: noKeyring,
	}

	// The models hep writes (gateway.ModelValue) come from the gateway with
	// hep's sign-in, when there is one already; else they are listed once it
	// signs in below, and until then they stay as they are.
	before, err := r.currentSession()
	if err != nil {
		return err
	}

	request.ModelsUnlisted = true
	if before != nil {
		request.Models, request.ModelsUnlisted = r.loginModels(ctx, selected)
	}

	if i := slices.IndexFunc(selected, isCodex); i >= 0 {
		request.CodexCatalog, request.CodexDevice = r.checkCodex(ctx, selected[i], before != nil)
	}

	// Validate and confirm first, without the lock: nothing is signed in
	// for a plan that fails or that the person declines.
	plan, err := r.service.PlanInstall(ctx, request)
	if err != nil {
		return err
	}

	r.printWarnings(plan)

	if noKeyring {
		fmt.Fprintln(r.errOut(), "hep: the OS credential store is unavailable; Codex keeps its hepos sign-in in "+
			"$CODEX_HOME/secrets/gateway_oauth.json (mode 0600)")
	}

	if flags.dryRun {
		return r.printInstallPlan(plan, true)
	}

	if plan.Changed() && r.interactive() && !flags.yes {
		r.printSummary(plan.Plans)

		ok, err := r.confirm(ctx, "Write these changes?")
		if err != nil {
			return err
		}

		if !ok {
			return exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	signedIn := false
	if usesHep {
		// Sign in outside the lock, like a pasted key: a person approving
		// the device code must not hold up other hep commands.
		if signedIn, err = r.ensureSignedIn(ctx, gateway.AudienceGateway); err != nil {
			return err
		}
	}

	// Listed again only under a sign-in made just now (also one renewing a
	// refused one): the same sign-in would fail the same way.
	if request.ModelsUnlisted && signedIn {
		after, err := r.currentSession()
		if err != nil {
			return err
		}

		if after != nil && (before == nil || after.ID != before.ID) {
			request.Models, request.ModelsUnlisted = r.loginModels(ctx, selected)

			if i := slices.IndexFunc(selected, isCodex); i >= 0 {
				request.CodexCatalog = r.codexCatalog(ctx, selected[i].Version)
			}
		}
	}

	// Claude Code's own commands change its settings, before hep plans them
	// under the lock.
	registered, err := r.registerClaudePlugin(ctx, plan)
	if err != nil {
		return err
	}

	request.KeepClaudeMarketplace = registered.kept

	unlock, err := r.service.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	// Plan again under the lock: the files may have changed meanwhile.
	if plan, err = r.service.PlanInstall(ctx, request); err != nil {
		return err
	}

	if err = r.service.Apply(plan); err != nil {
		return err
	}

	if err = r.recordClaudePlugin(registered); err != nil {
		return err
	}

	r.printKept(plan.Plans)

	if err = r.printInstallPlan(plan, false); err != nil {
		return err
	}

	if err = r.finishClaude(plan); err != nil {
		return err
	}

	if usesHep && !signedIn {
		fmt.Fprintln(r.errOut(), "hep: "+strings.Join(r.hepSigned(selected), " and ")+
			" sign in to hepos through hep; run `hep login --env "+r.profile.Name+"`")

		for _, d := range modelHarnesses(selected) {
			fmt.Fprintln(r.errOut(), "hep: then `"+r.refreshCommand(d.ID)+"` sets up "+d.Name+"'s models")
		}
	}

	return nil
}

// hepSigned names the harnesses of selected that hep's session signs in.
func (r *gatewayRun) hepSigned(selected []gateway.Detected) []string {
	var names []string

	for _, d := range selected {
		if d.RunsHep(gateway.AuthLogin) {
			names = append(names, d.Name)
		}
	}

	return names
}

// codexCheckBudget bounds what an install or a status asks about Codex.
const codexCheckBudget = 5 * time.Second

func (r *gatewayRun) codexBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	budget := codexCheckBudget
	if hooks := r.env.Gateway; hooks != nil && hooks.CodexChecks > 0 {
		budget = hooks.CodexChecks
	}

	return context.WithTimeout(ctx, budget)
}

func isCodex(d gateway.Detected) bool { return d.ID == codex }

// checkCodex asks at once, within codexCheckBudget, for the models Codex can
// use (when hep is signed in) and whether it may sign in with a link and a
// code. An install goes on without either answer.
func (r *gatewayRun) checkCodex(ctx context.Context, d gateway.Detected, signedIn bool) (
	catalog gateway.CodexCatalog, device bool,
) {
	ctx, cancel := r.codexBudget(ctx)
	defer cancel()

	type grant struct {
		err     error
		allowed bool
	}

	var answer chan grant

	if gateway.CodexHasDeviceSignIn(d.Version) {
		answer = make(chan grant, 1)

		go func() {
			allowed, err := r.service.CodexDeviceGrant(ctx, r.profile)
			answer <- grant{allowed: allowed, err: err}
		}()
	}

	if signedIn {
		catalog = r.codexCatalog(ctx, d.Version)
	}

	if answer == nil {
		return catalog, false
	}

	got := <-answer
	if got.err != nil {
		return catalog, r.codexHasDevice()
	}

	return catalog, got.allowed
}

// codexCatalog is the list of models Codex at version can use in the
// workspace hep is signed in to; without models when it cannot be read.
func (r *gatewayRun) codexCatalog(ctx context.Context, version gateway.Version) gateway.CodexCatalog {
	ctx, cancel := r.codexBudget(ctx)
	defer cancel()

	minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceGateway, "", "")

	var models []string
	if err == nil {
		models, err = gateway.FetchCodexModels(ctx, r.service.HTTP, r.profile, []byte(minted.Access.Token), version)
	}

	if err != nil {
		fmt.Fprintf(r.errOut(), "hep: warning: hep could not read the models Codex can use: %s\n", err)

		return gateway.CodexCatalog{}
	}

	workspace := minted.Session.Workspace
	if name := minted.Session.WorkspaceName; name != "" {
		workspace = terminalText(name) + " (" + workspace + ")"
	}

	return gateway.CodexCatalog{
		Workspace: "hep's workspace " + workspace, Models: models,
		Shared: gateway.LoginSignIn(codex, version) == gateway.SignInHep,
	}
}

// codexHasDevice reports whether Codex is configured to sign in with a link
// and a code, which stays so when the issuer does not answer.
func (r *gatewayRun) codexHasDevice() bool {
	installs, err := r.service.Installed(gateway.ProductGateway, r.profile)
	if err != nil {
		return false
	}

	i := slices.IndexFunc(installs, func(install *gateway.Install) bool { return install.Harness == codex })
	if i < 0 {
		return false
	}

	state, err := gateway.InspectCodex(installs[i], r.profile)

	return err == nil && state.Device
}

// codexSignInHow is what Codex does to sign in itself, with a link and a code
// too when device.
func codexSignInHow(device bool) string {
	how := "opens a browser tab to sign in when it starts"
	if device {
		how += ", or shows a link and a code over SSH or without a display"
	}

	return how
}

// signInHow says how harness d signs in to hepos in login mode; codexDevice is
// whether Codex can sign in with a link and a code.
func (r *gatewayRun) signInHow(d gateway.Detected, codexDevice bool) string {
	provider := r.profile.Provider

	if gateway.LoginSignIn(d.ID, d.Version) == gateway.SignInHep {
		if d.ID == "codex" {
			return fmt.Sprintf("Codex %s signs in through hep (hep gateway token; Codex 0.166 and later sign in "+
				"themselves): hep login --env %s", d.Version, r.profile.Name)
		}

		return "signs in through hep: hep login --env " + r.profile.Name
	}

	switch d.ID {
	case "omp":
		return "sign in inside " + ompCommand(d.Profile) + ": /login " + provider
	case "pi":
		return "sign in inside Pi: /login " + provider
	case openCode:
		return "sign in inside OpenCode: /connect, then " + r.profile.Display
	}

	return fmt.Sprintf("Codex %s signs in itself: it %s", d.Version, codexSignInHow(codexDevice))
}

// workspaceSuffix names a sign-in's workspace: its name and ID once a
// product named it, else its ID.
func workspaceSuffix(workspace, name string) string {
	switch {
	case workspace == "":
		return ""
	case name == "":
		return ", workspace " + workspace
	}

	return ", workspace " + terminalText(name) + " (" + workspace + ")"
}

func timestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}

func harnessName(id string) string {
	if harness, ok := gateway.LookupHarness(id); ok {
		return harness.Name
	}

	return id
}

// ompCommand runs omp in profile: `omp`, or `omp --profile <name>`.
func ompCommand(profile string) string {
	if profile == "" || profile == gateway.DefaultOMPProfile {
		return "omp"
	}

	return "omp --profile " + profile
}

// ---------------------------------------------------------------- uninstall --logout

// logoutReport is what uninstall --logout signed out and what it left.
type logoutReport struct {
	// Session is hep's sign-in: "signed_out", "kept" (KeptFor still use it),
	// "revoke_failed" (kept, to sign out later), "unreachable" (the OS
	// credential store is) or "none".
	Session   string          `json:"session"`
	KeptFor   []string        `json:"kept_for,omitempty"`
	Harnesses []harnessLogout `json:"harnesses,omitempty"`
	// KeyDeleted is whether the Gateway's key was deleted; the other
	// products report their key beside this report.
	KeyDeleted *bool `json:"key_deleted,omitempty"`
	// PendingRevoke: earlier, replaced sign-ins the issuer did not confirm
	// revoking; hep keeps them and tries again.
	PendingRevoke bool `json:"pending_revoke,omitempty"`
}

// harnessLogout is one harness's own stored sign-in: signed out by hep, or
// left with the command that removes it.
type harnessLogout struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Profile is an omp install's profile.
	Profile string `json:"profile,omitempty"`
	Result  string `json:"result"`
	Command string `json:"command,omitempty"`
	Note    string `json:"note,omitempty"`
}

// Results of a harness logout.
const (
	// logoutDone: revoked at hepos and removed from the harness.
	logoutDone = "signed_out"
	// logoutLocal: removed from the harness only.
	logoutLocal   = "removed_locally"
	logoutNothing = "not_signed_in"
	logoutLeft    = "left"
)

// stillValid is what a sign-in removed only inside a harness still is.
const stillValid = "it stays valid at hepos until it expires or you sign it out in the account console"

// signOutHarnesses ends the harnesses' own sign-ins of removed (installs
// about to be uninstalled) where hep can, while their extensions are still
// installed (OpenCode signs out only through its loaded plugin), and lists
// the rest with the way out. keep names the harnesses to leave installed so
// the same command can retry their sign-out.
func (r *gatewayRun) signOutHarnesses(
	ctx context.Context,
	removed []*gateway.Install,
	report *logoutReport,
) (keep []string, _ error) {
	var errs []error

	for _, install := range removed {
		if install.Auth != gateway.AuthLogin || install.SignIn != gateway.SignInHarness {
			continue
		}

		entry, err := r.signOutHarness(ctx, install)
		report.Harnesses = append(report.Harnesses, entry)

		if err != nil {
			keep = append(keep, install.Target())
			errs = append(errs, err)
		}
	}

	return keep, errors.Join(errs...)
}

// signOutHep signs hep's own sign-in out once no install of any product
// outside removed uses it. When the issuer does not confirm, the sign-in
// stays for `hep logout`.
func (r *gatewayRun) signOutHep(ctx context.Context, removed []*gateway.Install, report *logoutReport) error {
	leaving := make(map[string][]string, 1)
	for _, install := range removed {
		leaving[install.Product] = append(leaving[install.Product], install.Target())
	}

	users, err := r.signInUsers(leaving)
	if err != nil {
		return err
	}

	if len(users) > 0 {
		report.Session, report.KeptFor = "kept", users

		return nil
	}

	signedIn, err := r.service.SignOut(ctx, r.profile)

	switch {
	case errors.Is(err, gateway.ErrPendingRevoke):
		// The sign-in is revoked and deleted; only earlier ones are left.
		report.PendingRevoke = true

		if signedIn {
			report.Session = "signed_out"
		}
	case errors.Is(err, credentials.ErrUnavailable):
		// No sign-in in hep's file; one in the keyring cannot be reached.
		report.Session = "unreachable"
	case errors.Is(err, gateway.ErrRevokeFailed):
		report.Session = "revoke_failed"

		return exit.New(exit.Failure, "the issuer did not confirm hep's sign-out; hep kept its sign-in: run "+
			"`hep logout --env "+r.profile.Name+"` later")
	case err != nil:
		return err
	case signedIn:
		report.Session = "signed_out"
	}

	return nil
}

// logoutProduct is uninstall --logout of a product hep reaches with its own
// key or hep's sign-in (hepm, the Registry), once removed
// went: the key is deleted when there is one, or when a key-mode install
// went (its key may sit in an unreachable keyring), unless keepKey (a
// key-mode install of the product is still recorded: then the store is not
// touched), and whether it was is returned. Its
// failure does not keep hep's sign-in, which goes once no remaining install
// of any product uses it.
func (r *gatewayRun) logoutProduct(ctx context.Context, removed []*gateway.Install, keepKey bool) (
	bool, *logoutReport, error,
) {
	var keyErr error

	deleted := false

	if !keepKey {
		_, _, loadErr := r.loadKey()
		keyInstall := slices.ContainsFunc(removed, func(i *gateway.Install) bool { return i.Auth == gateway.AuthKey })

		if loadErr == nil || keyInstall {
			keyErr = r.deleteKey()
			deleted = loadErr == nil && keyErr == nil
		}
	}

	report := &logoutReport{Session: "none"}
	signOutErr := r.signOutHep(ctx, removed, report)

	return deleted, report, errors.Join(keyErr, signOutErr)
}

// signOutHarness signs install's harness out of its own store, or says how.
func (r *gatewayRun) signOutHarness(ctx context.Context, install *gateway.Install) (harnessLogout, error) {
	provider := r.profile.Provider
	entry := harnessLogout{
		ID: install.Harness, Name: gateway.Label(harnessName(install.Harness), install.HarnessProfile),
		Profile: install.HarnessProfile, Result: logoutLeft,
	}

	switch install.Harness {
	case "pi":
		return r.signOutPi(ctx, install, entry)
	case openCode:
		return r.signOutOpenCode(ctx, install, entry), nil
	case "omp":
		entry.Command = "/logout " + provider
		entry.Note = "inside " + ompCommand(install.HarnessProfile) + ", which has no command line sign-out; " +
			"that removes the local sign-in, and " + stillValid
	case "codex":
		entry.Note = "Codex keeps its hepos sign-in in its own store (encrypted with a key in the OS credential " +
			"store, or $CODEX_HOME/secrets/gateway_oauth.json) and has no command that removes it; " + stillValid
	}

	return entry, nil
}

// signOutPi revokes Pi's hepos refresh token at the issuer (as hepg-pi,
// read from the auth.json of the agent directory the install used), then
// removes it with `pi auth logout <provider>`, which Pi 1.5.2 runs for an
// extension provider without loading extensions (checked with the real
// binary). A token the issuer did not confirm revoking stays in Pi.
func (r *gatewayRun) signOutPi(
	ctx context.Context,
	install *gateway.Install,
	entry harnessLogout,
) (harnessLogout, error) {
	provider := r.profile.Provider
	entry.Command = "pi auth logout " + provider

	dir := gateway.InstalledExtensionDir(install, r.profile)
	if dir == "" {
		// A damaged record: never guess Pi's directory.
		entry.Note = "hep's record no longer names Pi's agent directory; run the command with " +
			"PI_CODING_AGENT_DIR set to it, and " + stillValid

		return entry, nil
	}

	agentDir := filepath.Dir(filepath.Dir(dir))

	refresh, err := gateway.PiRefreshToken(agentDir, provider)
	if err != nil {
		entry.Note = err.Error() + "; " + r.retryPi()

		return entry, err
	}

	if refresh != "" {
		if err = r.service.RevokeFor(ctx, r.profile, gateway.ExtensionClient("pi"), refresh); err != nil {
			entry.Note = "the issuer did not confirm the sign-out; " + r.retryPi()

			return entry, exit.New(exit.Failure, "Pi's hepos sign-in: "+err.Error())
		}
	}

	path, ok := gateway.LookPath(r.service.Source, "pi")
	if !ok {
		entry.Note = "Pi is not on PATH; run the command with PI_CODING_AGENT_DIR=" + agentDir

		return entry, nil
	}

	// The agent directory the install used, whatever the environment says now.
	output, err := r.service.Run(ctx, "/usr/bin/env", "PI_CODING_AGENT_DIR="+agentDir, path, "auth", "logout",
		provider)

	switch {
	case err == nil && refresh != "":
		entry.Result = logoutDone
	case err == nil:
		entry.Result, entry.Note = logoutLocal, stillValid
	case strings.Contains(string(output), "Unknown provider"):
		entry.Result = logoutNothing
	default:
		entry.Note = "`pi auth logout` failed"
	}

	return entry, nil
}

// retryPi is the way out when Pi's sign-out failed: hep keeps Pi installed.
func (r *gatewayRun) retryPi() string {
	return "Pi stays installed with its sign-in; retry with `hep uninstall gateway --logout --harness pi --env " +
		r.profile.Name + "`, or end the sign-in in the account console"
}

// openCodeAccount is one stored account of `opencode auth list --format json`.
type openCodeAccount struct {
	ID          string `json:"id"`
	Connections []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	} `json:"connections"`
}

// signOutOpenCode removes every stored account of the integration from
// the OpenCode configuration the install used (its plugin must still be
// installed: OpenCode resolves the integration through it). OpenCode
// labels are not unique, so they go by ID. The plugin ends each sign-in at
// hepos as OpenCode stops, but nothing tells hep whether hepos confirmed it.
func (r *gatewayRun) signOutOpenCode(ctx context.Context, install *gateway.Install, entry harnessLogout) harnessLogout {
	provider := r.profile.Provider
	entry.Command = "opencode auth logout --standalone " + provider

	dir := gateway.InstalledExtensionDir(install, r.profile)
	path, found := gateway.LookPath(r.service.Source, "opencode")

	switch {
	case dir == "":
		entry.Note = "hep's record no longer names OpenCode's configuration directory; " + stillValid

		return entry
	case !found:
		entry.Note = "OpenCode is not on PATH; " + stillValid

		return entry
	}

	// The configuration and credential database the install used, whatever
	// the environment says now.
	pinned := gateway.OpenCodeEnvArgs(install, "OPENCODE_CONFIG_DIR="+filepath.Dir(filepath.Dir(dir)))

	opencode := func(args ...string) ([]byte, error) {
		return r.service.Run(ctx, "/usr/bin/env", slices.Concat(pinned, []string{path}, args)...)
	}

	output, err := opencode("auth", "list", "--standalone", "--format", "json")

	var accounts []openCodeAccount
	if err != nil || sonic.Unmarshal(output, &accounts) != nil {
		entry.Note = "could not list OpenCode's accounts; " + stillValid

		return entry
	}

	var removed, left int

	for _, account := range accounts {
		if account.ID != provider {
			continue
		}

		for _, connection := range account.Connections {
			if _, err = opencode("auth", "logout", "--standalone", provider, connection.ID); err != nil {
				left++

				continue
			}

			removed++
		}
	}

	switch {
	case left > 0:
		entry.Note = fmt.Sprintf("%d of OpenCode's %d accounts could not be removed; %s", left, left+removed,
			stillValid)
	case removed == 0:
		entry.Result = logoutNothing
	default:
		entry.Result = logoutLocal
		entry.Note = "the plugin asks hepos to end the sign-in too; if that failed, " + stillValid
	}

	return entry
}

// printLogout prints what uninstall --logout signed out and what it left.
func (r *gatewayRun) printLogout(report *logoutReport) {
	w := r.out()

	switch report.Session {
	case "signed_out":
		fmt.Fprintf(w, "Signed hep out of %s.\n", r.env.styleOf(w).Named(heposName(r.profile)))
	case "kept":
		fmt.Fprintf(w, "Kept hep's sign-in: %s still use it.\n", strings.Join(report.KeptFor, " and "))
	case "revoke_failed":
		fmt.Fprintf(w, "The issuer did not confirm hep's sign-out; hep kept its sign-in. Run `hep logout "+
			"--env %s` later.\n", r.profile.Name)
	case "unreachable":
		fmt.Fprintf(w, "Could not reach the OS credential store to sign hep out; run `hep logout --env %s` "+
			"once it is available.\n", r.profile.Name)
	}

	if report.PendingRevoke {
		fmt.Fprintf(w, "The issuer did not confirm signing out earlier hep sign-ins; hep keeps them and tries "+
			"again at the next `hep login` or `hep logout --env %s`.\n", r.profile.Name)
	}

	if report.KeyDeleted != nil && *report.KeyDeleted {
		fmt.Fprintln(w, "Deleted the stored key.")
	}

	for _, entry := range report.Harnesses {
		switch entry.Result {
		case logoutDone:
			fmt.Fprintf(w, "  %-12s signed out at hepos and in the harness (%s)\n", entry.Name, entry.Command)
		case logoutLocal:
			fmt.Fprintf(w, "  %-12s local sign-in removed in the harness (%s); %s\n", entry.Name, entry.Command,
				entry.Note)
		case logoutNothing:
			fmt.Fprintf(w, "  %-12s was not signed in\n", entry.Name)
		default:
			line := "still signed in"
			if entry.Command != "" {
				line += "; run `" + entry.Command + "`"
			}

			if entry.Note != "" {
				line += " (" + entry.Note + ")"
			}

			fmt.Fprintf(w, "  %-12s %s\n", entry.Name, line)
		}
	}
}

// ---------------------------------------------------------------- status

// signInStatus is one install's hepos sign-in.
type signInStatus struct {
	Models *modelsStatus `json:"models,omitempty"`
	// By is who holds the sign-in: hep, the extension, or Codex itself.
	By                 string `json:"by"`
	Subject            string `json:"subject,omitempty"`
	Email              string `json:"email,omitempty"`
	Workspace          string `json:"workspace,omitempty"`
	WorkspaceName      string `json:"workspace_name,omitempty"`
	AccessExpiresAt    string `json:"access_expires_at,omitempty"`
	SessionExpiresHint string `json:"session_expires_hint,omitempty"`
	// LastReportedAt is when the extension last wrote its status file: its
	// report, not current truth (omp and Pi have no logout hook, so a
	// sign-out inside the harness does not reach it).
	LastReportedAt string `json:"last_reported_at,omitempty"`
	// How is what to do to sign in, when not signed in.
	How      string `json:"how,omitempty"`
	Error    string `json:"error,omitempty"`
	SignedIn bool   `json:"signed_in"`
}

// modelsStatus is a /v1/models check: live with hep's session, or the
// extension's last one.
type modelsStatus struct {
	Error     string `json:"error,omitempty"`
	CheckedAt string `json:"checked_at,omitempty"`
	Count     int    `json:"count"`
	OK        bool   `json:"ok"`
	Live      bool   `json:"live"`
}

// sessionStatus is hep's own sign-in.
type sessionStatus struct {
	Models *modelsStatus `json:"models,omitempty"`
	// models is the listing read with it, nil when not read.
	models          []gateway.Model
	Subject         string `json:"subject,omitempty"`
	Email           string `json:"email,omitempty"`
	Workspace       string `json:"workspace,omitempty"`
	WorkspaceName   string `json:"workspace_name,omitempty"`
	AccessExpiresAt string `json:"access_expires_at,omitempty"`
	SignedInAt      string `json:"signed_in_at,omitempty"`
	Storage         string `json:"storage,omitempty"`
	Error           string `json:"error,omitempty"`
	SignedIn        bool   `json:"signed_in"`
}

// sessionStatus reads hep's sign-in and, when installs use it (check),
// lists the models with a hepos Gateway token from it.
func (r *gatewayRun) sessionStatus(ctx context.Context, check bool) *sessionStatus {
	status := &sessionStatus{}

	session, location, err := r.service.LoadSession(r.profile)
	// An unreachable keyring matters only when an install uses hep's
	// sign-in; a sign-in in hep's private file is read without it.
	if err != nil && (check || !errors.Is(err, credentials.ErrUnavailable)) {
		status.Error = err.Error()

		return status
	}

	if err != nil {
		return status
	}

	if session == nil {
		return status
	}

	if check {
		status.Models = &modelsStatus{Live: true, CheckedAt: timestamp(r.service.Now())}

		minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceGateway, session.ID, "")
		if exit.CodeOf(err) == exit.Auth && !gateway.IsNotGranted(err) {
			// Ended, from another issuer, or about
			// to end: not signed in for the Gateway.
			return &sessionStatus{Error: err.Error()}
		}

		if err == nil {
			session = minted.Session
			status.AccessExpiresAt = timestamp(minted.Access.ExpiresAt)

			var models []gateway.Model

			models, _, err = gateway.FetchModels(ctx, r.service.HTTP, r.profile, []byte(minted.Access.Token), "hep-cli")
			if exit.CodeOf(err) == exit.Auth {
				err = errors.New(
					"hepos Gateway refused access; check `hep workspaces list --env " + r.profile.Name + "`",
				)
			}

			status.Models.OK, status.Models.Count = err == nil, len(models)
			if err == nil {
				status.models = models
			}
		}

		if err != nil {
			status.Models.Error = err.Error()
		}
	}

	status.SignedIn, status.Storage = true, string(location)
	status.Subject, status.Email, status.Workspace = session.Subject, session.Email, session.Workspace
	status.WorkspaceName = session.WorkspaceName
	status.SignedInAt = timestamp(session.SignedInAt)

	return status
}

// signInOf is the sign-in of a login-mode install. hep's sign-in for overridden
// hosts is none of an install's, which are made for the compiled ones.
func (r *gatewayRun) signInOf(install *gateway.Install, session *sessionStatus) *signInStatus {
	if install.Auth != gateway.AuthLogin || install.SignIn == gateway.SignInHep && r.profile.Overridden() {
		return nil
	}

	if install.SignIn == gateway.SignInHep {
		status := &signInStatus{
			By: gateway.SignInHep, SignedIn: session.SignedIn, Subject: session.Subject, Email: session.Email,
			Workspace: session.Workspace, WorkspaceName: session.WorkspaceName,
			AccessExpiresAt: session.AccessExpiresAt, Models: session.Models,
			Error: session.Error,
		}
		if !session.SignedIn {
			status.How = "hep login --env " + r.profile.Name
		}

		return status
	}

	if install.Harness == codex {
		state, err := gateway.InspectCodex(install, r.profile)

		return &signInStatus{By: codex, How: "Codex " + codexSignInHow(err == nil && state.Device)}
	}

	status := &signInStatus{By: "extension"}

	how := "/login " + r.profile.Provider + " inside " + harnessName(install.Harness)
	if install.Harness == ompHarness {
		how = "/login " + r.profile.Provider + " inside " + ompCommand(install.HarnessProfile)
	}

	if install.Harness == openCode {
		how = "/connect inside OpenCode, then " + r.profile.Display
	}

	report, err := gateway.ReadExtensionStatus(r.service.Dir, r.profile, install)

	switch {
	case err != nil:
		status.Error = err.Error()
	case report != nil:
		status.SignedIn, status.Subject, status.Workspace = report.SignedIn, report.Subject, report.Workspace
		status.AccessExpiresAt, status.LastReportedAt = report.AccessExpiresAt, report.UpdatedAt

		if report.SessionExpiresHint != nil {
			status.SessionExpiresHint = *report.SessionExpiresHint
		}

		if report.Models != nil {
			status.Models = &modelsStatus{
				OK: report.Models.OK, Count: report.Models.Count, CheckedAt: report.Models.CheckedAt,
				Error: shorten(report.Models.Error),
			}
		}
	}

	if !status.SignedIn {
		status.How = how
	}

	return status
}

// shorten bounds text another program wrote before hep prints it.
func shorten(text string) string {
	const limit = 200

	if len(text) <= limit {
		return text
	}

	return strings.ToValidUTF8(text[:limit], "") + "…"
}

// describeSignIn is one line about a sign-in.
func describeSignIn(status *signInStatus) string {
	if status.By == "codex" {
		return "managed by Codex (" + status.How + ")"
	}

	var parts []string

	switch {
	case status.Error != "":
		parts = append(parts, status.Error)
	case !status.SignedIn:
		parts = append(parts, "not signed in; "+status.How)
	default:
		who := first(status.Email, status.Subject)
		if status.By == gateway.SignInHep {
			who = "hep's, " + who
		}

		if status.LastReportedAt != "" {
			who = "last reported by the extension at " + status.LastReportedAt + ": " + who
		}

		parts = append(parts, who+workspaceSuffix(status.Workspace, status.WorkspaceName))

		if status.AccessExpiresAt != "" {
			parts = append(parts, "access token until "+status.AccessExpiresAt)
		}
	}

	if models := status.Models; models != nil {
		parts = append(parts, describeModels(models))
	}

	return strings.Join(parts, ", ")
}

func describeModels(models *modelsStatus) string {
	text := "/v1/models: "

	if models.OK {
		text += fmt.Sprintf("%d models", models.Count)
	} else {
		text += first(models.Error, "failed")
	}

	if !models.Live && models.CheckedAt != "" {
		text += " (checked " + models.CheckedAt + ")"
	}

	return text
}

func first(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}

// ---------------------------------------------------------------- token

// loginToken writes a fresh hepos Gateway access token from hep's sign-in.
func (r *gatewayRun) loginToken(ctx context.Context) error {
	minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceGateway, "", "")
	if err != nil {
		return err
	}

	_, err = r.out().Write([]byte(minted.Access.Token))

	return err
}
