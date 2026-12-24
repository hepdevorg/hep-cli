package cli

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// hep's sign-in (accounts ADR 0014): `hep login` signs hep in once, as the
// device client hep. Each product mints
// its own short-lived access tokens from it (gateway.Service.Mint).

// heposName is hepos as the environment's sign-in is named.
func heposName(profile gateway.Profile) string {
	if profile.Name == "prod" {
		return "hepos"
	}

	return "hepos (" + strings.ToUpper(profile.Name) + ")"
}

// showSignIn names the approval page's address and code, since the approval
// may happen in a browser elsewhere, then opens the page when this machine
// can show one.
func (r *gatewayRun) showSignIn(ctx context.Context, code gateway.DeviceCode) {
	fmt.Fprintf(r.errOut(), "To sign hep in to %s, open\n  %s\nand confirm the code %s. Waiting…\n",
		r.env.styleOf(r.errOut()).Named(heposName(r.profile)), code.URL, code.UserCode)

	if !r.noBrowser && r.env.openPage(ctx, code.URL) {
		fmt.Fprintln(r.errOut(), "hep opened that page in your browser.")
	}
}

// openPage opens url in the person's browser when this machine can show one,
// and reports whether it did. The caller has shown url already.
func (env *Env) openPage(ctx context.Context, url string) bool {
	return env.OpenURL != nil && localBrowser(env) && env.OpenURL(ctx, url) == nil
}

// localBrowser reports whether a browser opened here reaches the person: not
// over SSH, where it would open on the remote machine's screen (or a text
// browser in this terminal), and on Linux only with a graphical session or in
// WSL, where Windows has the browser.
func localBrowser(env *Env) bool {
	if env.Source.Get("SSH_CONNECTION") != "" || env.Source.Get("SSH_TTY") != "" {
		return false
	}

	return runtime.GOOS != "linux" || env.Source.Get("DISPLAY") != "" || env.Source.Get("WAYLAND_DISPLAY") != "" ||
		env.Source.Get("WSL_DISTRO_NAME") != "" || env.Source.Get("WSL_INTEROP") != ""
}

// ---------------------------------------------------------------- login

type loginProduct struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type loginReport struct {
	Env       string `json:"env"`
	Subject   string `json:"subject"`
	Email     string `json:"email,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	// WorkspaceName is empty when Accounts could not name the workspace.
	WorkspaceName string         `json:"workspace_name,omitempty"`
	Storage       string         `json:"storage"`
	Products      []loginProduct `json:"products"`
	// Replaced is whether the sign-in replaced (and signed out) an earlier
	// one.
	Replaced bool `json:"replaced"`
}

func loginCommand(env *Env) *cobra.Command {
	var (
		envName   string
		replace   bool
		noBrowser bool
	)

	command := &cobra.Command{
		Use:   "login",
		Short: "Reuse your hepos sign-in or sign in with a device code",
		Long: "All terminals for this OS account share one sign-in per environment. If needed, hep opens " +
			"the approval page in your browser (or shows its address, for a browser elsewhere): confirm the " +
			"code and choose an initial workspace if available. Use " +
			"`hep workspaces use <name-or-id>` to switch. Each product gets its own token based on current " +
			"access. Use --replace to change accounts or satisfy a fresh sign-in requirement for all terminals.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := newSignInRun(env, cmd, envName)
			if err != nil {
				return err
			}

			run.noBrowser = noBrowser

			signedIn, err := run.signIn(cmd.Context(), replace)
			if err != nil {
				return err
			}

			return run.printLogin(signedIn)
		},
	}

	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	command.Flags().BoolVar(&replace, "replace", false, "Replace the sign-in for all terminals in this environment")
	command.Flags().BoolVar(&noBrowser, "no-browser", false, "Show the approval address without opening a browser")

	return command
}

func newSignInRun(env *Env, cmd *cobra.Command, envName string) (*gatewayRun, error) {
	profile, err := lookupProfile(env, cmd, envName)
	if err != nil {
		return nil, err
	}

	service, err := newHepService(env, cmd, "", "")
	if err != nil {
		return nil, err
	}

	return &gatewayRun{env: env, cmd: cmd, service: service, profile: profile}, nil
}

func (r *gatewayRun) signIn(ctx context.Context, replace bool) (*gateway.SignedIn, error) {
	signedIn, err := r.service.SignIn(ctx, r.profile, replace, func(code gateway.DeviceCode) {
		r.showSignIn(ctx, code)
	})
	if err != nil {
		return nil, err
	}

	// The replaced sign-in stays recorded and is revoked again later.
	if signedIn.RevokeErr != nil {
		fmt.Fprintln(r.errOut(), "hep: warning: the issuer did not confirm signing out the earlier sign-in; hep "+
			"keeps it and tries again at the next token, `hep login` or `hep logout`: "+signedIn.RevokeErr.Error())
	}

	return signedIn, nil
}

// workspaceNameWait bounds the Accounts read that names the workspace: the
// sign-in has already succeeded and must not wait on it for long.
const workspaceNameWait = 5 * time.Second

// printLogin reports the identity without asserting workspace permissions.
func (r *gatewayRun) printLogin(signedIn *gateway.SignedIn) error {
	session := signedIn.Session
	if session.Workspace != "" && session.WorkspaceName == "" {
		session.WorkspaceName = r.workspaceName(session.Workspace)
	}

	report := loginReport{
		Env: r.profile.Name, Subject: session.Subject, Email: session.Email, Workspace: session.Workspace,
		WorkspaceName: session.WorkspaceName,
		Storage:       string(signedIn.Location), Replaced: signedIn.Replaced, Products: []loginProduct{},
	}

	for _, audience := range r.profile.Audiences() {
		report.Products = append(report.Products, loginProduct{ID: audience.ID, Name: audience.Name})
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	w := r.out()
	fmt.Fprintf(w, "Signed in to %s as %s%s.\n", r.env.styleOf(w).Named(heposName(r.profile)), session.Who(),
		workspaceSuffix(session.Workspace, session.WorkspaceName))

	if session.Workspace == "" {
		fmt.Fprintln(w, "No workspace selected. Run `hep workspaces list --env "+r.profile.Name+"`.")
	}

	fmt.Fprintln(
		w,
		"Product access is checked on demand. To switch, run `hep workspaces use <name-or-id> --env "+r.profile.Name+"`.",
	)

	return nil
}

// workspaceName is the name Accounts gives workspace, which tokens do not
// carry, remembered for later commands; "" when Accounts does not answer.
func (r *gatewayRun) workspaceName(workspace string) string {
	directory, err := newWorkspaceDirectory(r.env, r.service, r.profile)
	if err != nil {
		return ""
	}

	directory.once = true

	ctx, cancel := context.WithTimeout(r.cmd.Context(), workspaceNameWait)
	defer cancel()

	entries, err := directory.list(ctx)
	if err != nil {
		return ""
	}

	for _, entry := range entries {
		if entry.ID == workspace {
			return entry.Name
		}
	}

	return ""
}

// ensureSignedIn makes sure hep holds a working sign-in for the audience
// id: a stored one the issuer still accepts (one it ended is deleted), else
// a new one in a terminal. signedIn is false without a terminal to sign in
// from. A sign-in that does not grant the audience is kept, with a warning:
// the next request checks access again.
func (r *gatewayRun) ensureSignedIn(ctx context.Context, id string) (signedIn bool, err error) {
	session, err := r.currentSession()
	if err != nil {
		return false, err
	}

	if session != nil {
		_, err = r.service.Mint(ctx, r.profile, id, session.ID, "")

		switch {
		case errors.Is(err, gateway.ErrSignInChanged):
			return false, err
		case gateway.IsNotGranted(err):
			fmt.Fprintln(r.errOut(), "hep: warning: "+err.Error())

			return true, nil
		case exit.CodeOf(err) != exit.Auth:
			// Any other failure is transient: keep the sign-in.
			return true, nil
		}
	}

	if !r.interactive() {
		return false, nil
	}

	login, err := r.signIn(ctx, false)
	if err != nil {
		return false, err
	}

	if _, err = r.service.Mint(ctx, r.profile, id, login.Session.ID, ""); gateway.IsNotGranted(err) {
		fmt.Fprintln(r.errOut(), "hep: warning: "+err.Error())
	} else if err != nil {
		return false, err
	}

	return true, nil
}

// currentSession is hep's stored sign-in, nil when there is none or the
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

// signInUsers names the installs of the environment that run on hep's
// sign-in, outside leaving (the install targets about to go, by product). Installs
// are made for the compiled hosts: none uses a sign-in for overridden ones.
func (r *gatewayRun) signInUsers(leaving map[string][]string) ([]string, error) {
	var users []string

	if r.profile.Overridden() {
		return users, nil
	}

	for _, p := range products() {
		installs, err := r.service.Installed(p.id, r.profile)
		if err != nil {
			return nil, err
		}

		for _, install := range installs {
			if install.SignIn == gateway.SignInHep && !slices.Contains(leaving[p.id], install.Target()) {
				users = append(users, gateway.Label(harnessName(install.Harness), install.HarnessProfile)+
					" ("+p.name+")")
			}
		}
	}

	return users, nil
}

// ---------------------------------------------------------------- logout

type logoutCommandReport struct {
	Env       string   `json:"env"`
	UsedBy    []string `json:"used_by"`
	SignedOut bool     `json:"signed_out"`
}

func logoutCommand(env *Env) *cobra.Command {
	var envName string

	command := &cobra.Command{
		Use:   "logout",
		Short: "Revoke hep's human sign-in for one hepos environment",
		Long: "Revokes hep's sign-in at the issuer and deletes it with its cached access tokens. Commands " +
			"that rely on the sign-in need `hep login` again. When the issuer does not confirm, hep keeps " +
			"the sign-in so a later logout can revoke it. Scoped workspace keys and Chat devices are unaffected.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := newSignInRun(env, cmd, envName)
			if err != nil {
				return err
			}

			signedIn, err := run.service.SignOut(cmd.Context(), run.profile)
			if err != nil {
				return err
			}

			users, err := run.signInUsers(nil)
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, logoutCommandReport{
					Env: run.profile.Name, SignedOut: signedIn, UsedBy: append([]string{}, users...),
				})
			}

			name := env.styleOf(run.out()).Named(heposName(run.profile))

			if !signedIn {
				fmt.Fprintf(run.out(), "hep was not signed in to %s.\n", name)

				return nil
			}

			fmt.Fprintf(run.out(), "Signed hep out of %s.\n", name)

			if len(users) > 0 {
				fmt.Fprintf(run.out(), "%s will ask for a sign-in until you run `hep login --env %s`.\n",
					strings.Join(users, " and "), run.profile.Name)
			}

			return nil
		},
	}

	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")

	return command
}
