package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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

	session, err := r.currentSession()
	if err != nil {
		return err
	}

	// Sign in before the lock, like a pasted key: a person approving the
	// device code must not hold up other hep commands.
	if usesHep && session == nil && !flags.dryRun && r.interactive() {
		signedIn, err := r.signIn(ctx, flags.allowFile)
		if err != nil {
			return err
		}

		session = signedIn.Session
	}

	codexNative := slices.ContainsFunc(selected, func(d gateway.Detected) bool {
		return d.ID == "codex" && gateway.LoginSignIn(d.ID, d.Version) == gateway.SignInHarness
	})
	noKeyring := codexNative && !r.service.Store.KeyringAvailable()

	if !flags.dryRun {
		unlock, err := r.service.Lock()
		if err != nil {
			return err
		}

		defer unlock()
	}

	plan, err := r.service.PlanInstall(ctx, gateway.InstallRequest{
		Profile: r.profile, Auth: gateway.AuthLogin, Scope: flags.scope, Harnesses: selected,
		MakeDefault: flags.makeDefault, Force: flags.force, CodexFileStore: noKeyring && flags.allowFile,
	})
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

	if err = r.service.Apply(plan); err != nil {
		return err
	}

	r.printKept(plan.Plans)

	if err = r.printInstallPlan(plan, false); err != nil {
		return err
	}

	if usesHep && session == nil {
		fmt.Fprintln(r.errOut(), "hep: "+strings.Join(r.hepSigned(selected), " and ")+
			" sign in to hepos through hep; run `hep gateway login --env "+r.profile.Name+"`")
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
	// "unreachable" (the OS credential store is) or "none".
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
	logoutDone    = "signed_out"
	logoutNothing = "not_signed_in"
	logoutLeft    = "left"
)

// signOutHarnesses ends what removed (login-mode installs just uninstalled)
// left signed in: hep's session once no remaining install uses it, and each
// harness's own sign-in where its command works for the extension's
// provider; the rest is listed with the command to run.
func (r *gatewayRun) signOutHarnesses(ctx context.Context, removed []*gateway.Install) (*logoutReport, error) {
	report := &logoutReport{Session: "none"}

	leaving := make([]string, 0, len(removed))
	for _, install := range removed {
		leaving = append(leaving, install.Harness)
	}

	users, err := r.hepSessionUsers(leaving)
	if err != nil {
		return nil, err
	}

	if len(users) > 0 {
		report.Session, report.KeptFor = "kept", users
	} else {
		signedIn, err := r.service.SignOut(ctx, r.profile)

		switch {
		case errors.Is(err, credentials.ErrUnavailable):
			// No sign-in in hep's file; one in the keyring cannot be reached.
			report.Session = "unreachable"
		case err != nil:
			return nil, err
		case signedIn:
			report.Session = "signed_out"
		}
	}

	for _, install := range removed {
		if install.Auth != gateway.AuthLogin || install.SignIn != gateway.SignInHarness {
			continue
		}

		report.Harnesses = append(report.Harnesses, r.signOutHarness(ctx, install.Harness))
	}

	return report, nil
}

// signOutHarness signs harness out of its own store, or says how.
func (r *gatewayRun) signOutHarness(ctx context.Context, harness string) harnessLogout {
	provider := r.profile.Provider
	entry := harnessLogout{ID: harness, Name: harnessName(harness), Result: logoutLeft}

	switch harness {
	case "pi":
		// Pi 1.5.2's `pi auth logout <provider>` removes a provider's stored
		// credentials without loading extensions (checked with the real
		// binary); it fails for a provider with none stored.
		entry.Command = "pi auth logout " + provider

		path, ok := gateway.LookPath(r.service.Source, "pi")
		if !ok {
			entry.Note = "Pi is not on PATH"

			return entry
		}

		output, err := r.service.Run(ctx, path, "auth", "logout", provider)

		switch {
		case err == nil:
			entry.Result = logoutDone
		case strings.Contains(string(output), "Unknown provider"):
			entry.Result = logoutNothing
		default:
			entry.Note = "`pi auth logout` failed"
		}
	case "omp":
		entry.Command = "/logout " + provider
		entry.Note = "inside omp; omp has no command line sign-out"
	case openCode:
		entry.Command = "opencode auth logout " + provider
	case "codex":
		entry.Note = "Codex keeps its hepos sign-in in its own store (encrypted with a key in the OS credential " +
			"store, or $CODEX_HOME/secrets/gateway_oauth.json) and has no command that removes it; the sign-in " +
			"ends after 7 days unused, or end it in your hepos account's list of signed-in devices"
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
			fmt.Fprintf(w, "  %-12s signed out (%s)\n", entry.Name, entry.Command)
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

	report, err := gateway.ReadExtensionStatus(r.service.Dir, r.profile, install.Harness)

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
