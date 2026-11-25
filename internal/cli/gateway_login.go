package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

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
		Profile: r.profile, Auth: gateway.AuthLogin, Scope: flags.scope, Harnesses: selected,
		MakeDefault: flags.makeDefault, Force: flags.force, CodexFileStore: noKeyring && flags.allowFile,
	}

	// Validate and confirm first, without the lock: nothing is signed in
	// for a plan that fails or that the person declines.
	plan, err := r.service.PlanInstall(ctx, request)
	if err != nil {
		return err
	}

	for _, warning := range plan.Warnings {
		fmt.Fprintln(r.errOut(), "hep: warning: "+warning)
	}

	if noKeyring && !flags.allowFile {
		fmt.Fprintln(r.errOut(), "hep: warning: Codex keeps its hepos sign-in in the OS credential store, which is "+
			"unavailable; re-run with --allow-file-storage to let it keep the sign-in in a private mode-0600 file "+
			"($CODEX_HOME/secrets/gateway_oauth.json)")
	}

	if flags.dryRun {
		return r.printInstallPlan(plan, true)
	}

	if plan.Changed() && r.interactive() && !flags.yes {
		r.printSummary(plan.Plans)

		ok, err := r.confirm("Write these changes?")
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
		if signedIn, err = r.ensureSignedIn(ctx, flags.allowFile); err != nil {
			return err
		}
	}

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

	r.printKept(plan.Plans)

	if err = r.printInstallPlan(plan, false); err != nil {
		return err
	}

	if usesHep && !signedIn {
		fmt.Fprintln(r.errOut(), "hep: "+strings.Join(r.hepSigned(selected), " and ")+
			" sign in to hepos through hep; run `hep gateway login --env "+r.profile.Name+"`")
	}

	return nil
}

// ensureSignedIn makes sure hep holds a working sign-in: a stored one the
// issuer still accepts (one it ended is deleted), else a new one in a
// terminal. signedIn is false without a terminal to sign in from.
func (r *gatewayRun) ensureSignedIn(ctx context.Context, allowFile bool) (signedIn bool, err error) {
	session, err := r.currentSession()
	if err != nil {
		return false, err
	}

	if session != nil {
		_, err = r.service.AccessToken(ctx, r.profile)
		if exit.CodeOf(err) != exit.Auth {
			// Any other failure is transient: keep the sign-in.
			return true, nil
		}
	}

	if !r.interactive() {
		return false, nil
	}

	if _, err = r.signIn(ctx, allowFile); err != nil {
		return false, err
	}

	return true, nil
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

// signInHow says how harness d signs in to hepos in login mode.
func (r *gatewayRun) signInHow(d gateway.Detected) string {
	provider := r.profile.Provider

	switch d.ID {
	case "omp":
		return "sign in inside omp: /login " + provider
	case "pi":
		return "sign in inside Pi: /login " + provider
	case openCode:
		return "sign in inside OpenCode: /connect, then " + r.profile.Display
	case "claude-code":
		return "signs in through hep: hep gateway login --env " + r.profile.Name
	}

	if gateway.LoginSignIn(d.ID, d.Version) == gateway.SignInHep {
		return fmt.Sprintf("Codex %s signs in through hep (hep gateway token; Codex 0.166 and later sign in "+
			"themselves): hep gateway login --env %s", d.Version, r.profile.Name)
	}

	return fmt.Sprintf("Codex %s signs in itself in the browser when it starts", d.Version)
}

// currentSession is hep's stored session, nil when there is none or the
// credential store cannot be read.
func (r *gatewayRun) currentSession() (*gateway.Session, error) {
	session, _, err := r.service.LoadSession(r.profile)

	switch {
	case err == nil:
		return session, nil
	case errors.Is(err, credentials.ErrUnavailable), exit.CodeOf(err) == exit.Auth:
		return nil, nil
	default:
		return nil, err
	}
}

// signIn runs hep's device sign-in, showing the code on stderr.
func (r *gatewayRun) signIn(ctx context.Context, allowFile bool) (*gateway.SignedIn, error) {
	signedIn, err := r.service.SignIn(ctx, r.profile, allowFile, func(code gateway.DeviceCode) {
		fmt.Fprintf(r.errOut(), "To sign hep in to %s, open\n  %s\nand confirm the code %s. Waiting…\n",
			r.profile.Display, code.URL, code.UserCode)
	})
	if err != nil {
		return nil, err
	}

	if signedIn.Location == credentials.InFile {
		fmt.Fprintln(r.errOut(), "hep: the sign-in is in a private mode-0600 file (no OS credential store).")
	}

	// The replaced sign-in would linger in the account's list of signed-in
	// devices until it expires.
	if signedIn.Replaced != nil {
		if err = r.service.SignOutSession(ctx, r.profile, signedIn.Replaced); err != nil {
			fmt.Fprintln(r.errOut(), "hep: warning: could not sign out the earlier sign-in, which ends after 7 days "+
				"unused: "+err.Error())
		}
	}

	return signedIn, nil
}

// ---------------------------------------------------------------- login

type loginReport struct {
	Env             string `json:"env"`
	Subject         string `json:"subject"`
	Email           string `json:"email,omitempty"`
	Workspace       string `json:"workspace,omitempty"`
	AccessExpiresAt string `json:"access_expires_at"`
	Storage         string `json:"storage"`
}

func gatewayLoginCommand(env *Env) *cobra.Command {
	var (
		envName   string
		allowFile bool
	)

	command := &cobra.Command{
		Use:   "login",
		Short: "Sign hep in to hepos Gateway for Claude Code (and Codex before 0.166)",
		Long: "Runs the device sign-in: open the address shown, confirm the code and pick the workspace. hep keeps " +
			"the sign-in in the OS credential store and hands short-lived access tokens to the harnesses that " +
			"run `hep gateway token`. omp, Pi, OpenCode and Codex 0.166 and later sign in themselves.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := newGatewayRun(env, cmd, envName)
			if err != nil {
				return err
			}

			signedIn, err := run.signIn(cmd.Context(), allowFile)
			if err != nil {
				return err
			}

			session, location := signedIn.Session, signedIn.Location

			report := loginReport{
				Env: run.profile.Name, Subject: session.Subject, Email: session.Email, Workspace: session.Workspace,
				AccessExpiresAt: timestamp(session.AccessExpiresAt), Storage: string(location),
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, report)
			}

			fmt.Fprintf(run.out(), "Signed in to %s as %s%s.\n", run.profile.Display, session.Who(),
				workspaceSuffix(session.Workspace))

			return nil
		},
	}

	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	command.Flags().BoolVar(&allowFile, "allow-file-storage", false,
		"Without an OS credential store, keep the sign-in in a private mode-0600 file")

	return command
}

func workspaceSuffix(workspace string) string {
	if workspace == "" {
		return ""
	}

	return ", workspace " + workspace
}

func timestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}

	return t.UTC().Format(time.RFC3339)
}

// ---------------------------------------------------------------- logout

func gatewayLogoutCommand(env *Env) *cobra.Command {
	var envName string

	command := &cobra.Command{
		Use:   "logout",
		Short: "Sign hep out of hepos Gateway and delete its stored sign-in",
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := newGatewayRun(env, cmd, envName)
			if err != nil {
				return err
			}

			signedIn, err := run.service.SignOut(cmd.Context(), run.profile)
			if err != nil {
				return err
			}

			users, err := run.hepSessionUsers(nil)
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, map[string]any{"env": run.profile.Name, "signed_out": signedIn, "used_by": users})
			}

			if !signedIn {
				fmt.Fprintf(run.out(), "Not signed in to %s.\n", run.profile.Display)

				return nil
			}

			fmt.Fprintf(run.out(), "Signed out of %s.\n", run.profile.Display)

			if len(users) > 0 {
				fmt.Fprintf(run.out(), "%s will ask for a sign-in until you run `hep gateway login --env %s`.\n",
					strings.Join(users, " and "), run.profile.Name)
			}

			return nil
		},
	}

	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")

	return command
}

// hepSessionUsers names the installs of the environment, outside the
// harness IDs in leaving, that run on hep's session.
func (r *gatewayRun) hepSessionUsers(leaving []string) ([]string, error) {
	installs, err := r.service.Installed(r.profile)
	if err != nil {
		return nil, err
	}

	var users []string

	for _, install := range installs {
		if install.SignIn == gateway.SignInHep && !slices.Contains(leaving, install.Harness) {
			users = append(users, harnessName(install.Harness))
		}
	}

	return users, nil
}

func harnessName(id string) string {
	if harness, ok := gateway.LookupHarness(id); ok {
		return harness.Name
	}

	return id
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
	// KeyDeleted is whether the key-mode key was deleted.
	KeyDeleted bool `json:"key_deleted"`
}

// harnessLogout is one harness's own stored sign-in: signed out by hep, or
// left with the command that removes it.
type harnessLogout struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Result  string `json:"result"`
	Command string `json:"command,omitempty"`
	Note    string `json:"note,omitempty"`
}

// Results of a harness logout.
const (
	// logoutDone: revoked at hepaccount and removed from the harness.
	logoutDone = "signed_out"
	// logoutLocal: removed from the harness only.
	logoutLocal   = "removed_locally"
	logoutNothing = "not_signed_in"
	logoutLeft    = "left"
)

// stillValid is what a sign-in removed only inside a harness still is.
const stillValid = "it stays valid at hepaccount until it expires or you sign it out in the account console"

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
			keep = append(keep, install.Harness)
			errs = append(errs, err)
		}
	}

	return keep, errors.Join(errs...)
}

// signOutHep signs hep's own sign-in out once no install outside removed
// uses it. When the issuer does not confirm, the sign-in stays for
// `hep gateway logout`.
func (r *gatewayRun) signOutHep(ctx context.Context, removed []*gateway.Install, report *logoutReport) error {
	leaving := make([]string, 0, len(removed))
	for _, install := range removed {
		leaving = append(leaving, install.Harness)
	}

	users, err := r.hepSessionUsers(leaving)
	if err != nil {
		return err
	}

	if len(users) > 0 {
		report.Session, report.KeptFor = "kept", users

		return nil
	}

	signedIn, err := r.service.SignOut(ctx, r.profile)

	switch {
	case errors.Is(err, credentials.ErrUnavailable):
		// No sign-in in hep's file; one in the keyring cannot be reached.
		report.Session = "unreachable"
	case errors.Is(err, gateway.ErrRevokeFailed):
		report.Session = "revoke_failed"

		return exit.New(exit.Failure, "the issuer did not confirm hep's sign-out; hep kept its sign-in: run "+
			"`hep gateway logout --env "+r.profile.Name+"` later")
	case err != nil:
		return err
	case signedIn:
		report.Session = "signed_out"
	}

	return nil
}

// signOutHarness signs install's harness out of its own store, or says how.
func (r *gatewayRun) signOutHarness(ctx context.Context, install *gateway.Install) (harnessLogout, error) {
	provider := r.profile.Provider
	entry := harnessLogout{ID: install.Harness, Name: harnessName(install.Harness), Result: logoutLeft}

	switch install.Harness {
	case "pi":
		return r.signOutPi(ctx, install, entry)
	case openCode:
		return r.signOutOpenCode(ctx, install, entry), nil
	case "omp":
		entry.Command = "/logout " + provider
		entry.Note = "inside omp, which has no command line sign-out; that removes the local sign-in, and " + stillValid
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
	return "Pi stays installed with its sign-in; retry with `hep gateway uninstall --logout --harness pi --env " +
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
// 2.1.3 labels repeat sign-ins "<name> 2", ..., so they go by ID. The
// tokens stay valid at hepaccount until they expire.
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
	pinned := []string{"OPENCODE_CONFIG_DIR=" + filepath.Dir(filepath.Dir(dir))}
	for _, name := range slices.Sorted(maps.Keys(install.StoreEnv)) {
		pinned = append(pinned, name+"="+install.StoreEnv[name])
	}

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
		entry.Result, entry.Note = logoutLocal, stillValid
	}

	return entry
}

// printLogout prints what uninstall --logout signed out and what it left.
func (r *gatewayRun) printLogout(report *logoutReport) {
	w := r.out()

	switch report.Session {
	case "signed_out":
		fmt.Fprintf(w, "Signed hep out of %s.\n", r.profile.Display)
	case "kept":
		fmt.Fprintf(w, "Kept hep's sign-in: %s still use it.\n", strings.Join(report.KeptFor, " and "))
	case "revoke_failed":
		fmt.Fprintf(w, "The issuer did not confirm hep's sign-out; hep kept its sign-in. Run `hep gateway logout "+
			"--env %s` later.\n", r.profile.Name)
	case "unreachable":
		fmt.Fprintf(w, "Could not reach the OS credential store to sign hep out; run `hep gateway logout --env %s` "+
			"once it is available.\n", r.profile.Name)
	}

	if report.KeyDeleted {
		fmt.Fprintln(w, "Deleted the stored key.")
	}

	for _, entry := range report.Harnesses {
		switch entry.Result {
		case logoutDone:
			fmt.Fprintf(w, "  %-12s signed out at hepaccount and in the harness (%s)\n", entry.Name, entry.Command)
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
	Models          *modelsStatus `json:"models,omitempty"`
	Subject         string        `json:"subject,omitempty"`
	Email           string        `json:"email,omitempty"`
	Workspace       string        `json:"workspace,omitempty"`
	AccessExpiresAt string        `json:"access_expires_at,omitempty"`
	SignedInAt      string        `json:"signed_in_at,omitempty"`
	Storage         string        `json:"storage,omitempty"`
	Error           string        `json:"error,omitempty"`
	SignedIn        bool          `json:"signed_in"`
}

// sessionStatus reads hep's session and, when installs use it (check),
// lists the models with it.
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

		fresh, err := r.service.AccessToken(ctx, r.profile)
		if exit.CodeOf(err) == exit.Auth {
			// Ended, from another issuer, or about to end: not signed in.
			return &sessionStatus{Error: err.Error()}
		}

		if err == nil {
			session = fresh

			var models []gateway.Model

			models, _, err = gateway.FetchModels(ctx, r.service.HTTP, r.profile, []byte(session.AccessToken), "hep-cli")
			if exit.CodeOf(err) == exit.Auth {
				err = errors.New(r.profile.Gateway + " refused hep's sign-in; run `hep gateway login --env " +
					r.profile.Name + "`")
			}

			status.Models.OK, status.Models.Count = err == nil, len(models)
		}

		if err != nil {
			status.Models.Error = err.Error()
		}
	}

	status.SignedIn, status.Storage = true, string(location)
	status.Subject, status.Email, status.Workspace = session.Subject, session.Email, session.Workspace
	status.AccessExpiresAt, status.SignedInAt = timestamp(session.AccessExpiresAt), timestamp(session.SignedInAt)

	return status
}

// signInOf is the sign-in of a login-mode install.
func (r *gatewayRun) signInOf(install *gateway.Install, session *sessionStatus) *signInStatus {
	if install.Auth != gateway.AuthLogin {
		return nil
	}

	if install.SignIn == gateway.SignInHep {
		status := &signInStatus{
			By: gateway.SignInHep, SignedIn: session.SignedIn, Subject: session.Subject, Email: session.Email,
			Workspace: session.Workspace, AccessExpiresAt: session.AccessExpiresAt, Models: session.Models,
			Error: session.Error,
		}
		if !session.SignedIn {
			status.How = "hep gateway login --env " + r.profile.Name
		}

		return status
	}

	if install.Harness == "codex" {
		return &signInStatus{By: "codex", How: "Codex signs in itself in the browser when it starts"}
	}

	status := &signInStatus{By: "extension"}

	how := "/login " + r.profile.Provider + " inside " + harnessName(install.Harness)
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

		parts = append(parts, who+workspaceSuffix(status.Workspace))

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

// loginToken writes a fresh access token from hep's session.
func (r *gatewayRun) loginToken(ctx context.Context) error {
	session, err := r.service.AccessToken(ctx, r.profile)
	if err != nil {
		return err
	}

	_, err = r.out().Write([]byte(session.AccessToken))

	return err
}
