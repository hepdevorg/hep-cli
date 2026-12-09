package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// hep's sign-in (accounts ADR 0014): `hep login` signs hep in once, as the
// device client hep, for every product the approved workspace grants; each mints
// its own short-lived access tokens from it (gateway.Service.Mint).

// heposName is hepos as the environment's sign-in is named.
func heposName(profile gateway.Profile) string {
	if profile.Name == "prod" {
		return "hepos"
	}

	return "hepos (" + strings.ToUpper(profile.Name) + ")"
}

// ---------------------------------------------------------------- login

type loginProduct struct {
	// Granted is whether the sign-in grants the product; null when hep has
	// not learnt it yet (it is learnt when a token is minted).
	Granted *bool  `json:"granted"`
	ID      string `json:"id"`
	Name    string `json:"name"`
}

type loginReport struct {
	Env       string `json:"env"`
	Subject   string `json:"subject"`
	Email     string `json:"email,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	// WorkspaceName is known when the sign-in kept the previous one's
	// workspace; products name it later (`hep workspaces list`).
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
		allowFile bool
	)

	command := &cobra.Command{
		Use:   "login",
		Short: "Sign hep in to one hepos environment with a device code",
		Long: "Open the address shown, confirm the device code and pick the workspace. The approval page " +
			"lists the products the workspace grants. hep keeps one sign-in per environment in the OS credential " +
			"store and mints a separate short-lived access token when a product needs it. Signing in again " +
			"replaces the earlier sign-in and signs it out. Use `hep key` to manage scoped workspace keys separately.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := newSignInRun(env, cmd, envName)
			if err != nil {
				return err
			}

			signedIn, err := run.signIn(cmd.Context(), allowFile)
			if err != nil {
				return err
			}

			return run.printLogin(signedIn)
		},
	}

	command.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	command.Flags().BoolVar(&allowFile, "allow-file-storage", false,
		"Without an OS credential store, keep the sign-in in a private mode-0600 file")

	return command
}

func newSignInRun(env *Env, cmd *cobra.Command, envName string) (*gatewayRun, error) {
	profile, err := lookupProfile(env, envName)
	if err != nil {
		return nil, err
	}

	service, err := newHepService(env, cmd, "", "")
	if err != nil {
		return nil, err
	}

	return &gatewayRun{env: env, cmd: cmd, service: service, profile: profile}, nil
}

// signIn runs hep's device sign-in, showing the code on stderr.
func (r *gatewayRun) signIn(ctx context.Context, allowFile bool) (*gateway.SignedIn, error) {
	signedIn, err := r.service.SignIn(ctx, r.profile, allowFile, func(code gateway.DeviceCode) {
		fmt.Fprintf(r.errOut(), "To sign hep in to %s, open\n  %s\nand confirm the code %s. Waiting…\n",
			heposName(r.profile), code.URL, code.UserCode)
	})
	if err != nil {
		return nil, err
	}

	if signedIn.Location == credentials.InFile {
		fmt.Fprintln(r.errOut(), "hep: the sign-in is in a private mode-0600 file (no OS credential store).")
	}

	// The replaced sign-in stays recorded and is revoked again later.
	if signedIn.RevokeErr != nil {
		fmt.Fprintln(r.errOut(), "hep: warning: the issuer did not confirm signing out the earlier sign-in; hep "+
			"keeps it and tries again at the next token, `hep login` or `hep logout`: "+signedIn.RevokeErr.Error())
	}

	return signedIn, nil
}

// printLogin reports a finished sign-in and the products it grants.
func (r *gatewayRun) printLogin(signedIn *gateway.SignedIn) error {
	session := signedIn.Session
	report := loginReport{
		Env: r.profile.Name, Subject: session.Subject, Email: session.Email, Workspace: session.Workspace,
		WorkspaceName: session.WorkspaceName,
		Storage:       string(signedIn.Location), Replaced: signedIn.Replaced, Products: []loginProduct{},
	}

	for _, audience := range r.profile.Audiences() {
		entry := loginProduct{ID: audience.ID, Name: audience.Name}
		if granted, asked := session.Granted[audience.ID]; asked {
			entry.Granted = &granted
		}

		report.Products = append(report.Products, entry)
	}

	if jsonOutput(r.cmd) {
		return printJSON(r.cmd, report)
	}

	w := r.out()
	fmt.Fprintf(w, "Signed in to %s as %s%s.\n", heposName(r.profile), session.Who(),
		workspaceSuffix(session.Workspace, session.WorkspaceName))

	for _, entry := range report.Products {
		state := "not checked yet"

		switch {
		case entry.Granted == nil:
		case *entry.Granted:
			state = "granted"
		default:
			state = "not granted: not turned on in that workspace; once it is, run `hep login --env " +
				r.profile.Name + "` again"
		}

		fmt.Fprintf(w, "  %-18s %s\n", entry.Name, state)
	}

	return nil
}

// ensureSignedIn makes sure hep holds a working sign-in for the audience
// id: a stored one the issuer still accepts (one it ended is deleted), else
// a new one in a terminal. signedIn is false without a terminal to sign in
// from. A sign-in that does not grant the audience is kept, with a warning:
// only turning the product on, then a new sign-in, adds it.
func (r *gatewayRun) ensureSignedIn(ctx context.Context, allowFile bool, id string) (signedIn bool, err error) {
	session, err := r.currentSession()
	if err != nil {
		return false, err
	}

	if session != nil {
		_, err = r.service.Mint(ctx, r.profile, id, "", "")

		switch {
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

	if _, err = r.signIn(ctx, allowFile); err != nil {
		return false, err
	}

	if _, err = r.service.Mint(ctx, r.profile, id, "", ""); gateway.IsNotGranted(err) {
		fmt.Fprintln(r.errOut(), "hep: warning: "+err.Error())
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

			if !signedIn {
				fmt.Fprintf(run.out(), "hep was not signed in to %s.\n", heposName(run.profile))

				return nil
			}

			fmt.Fprintf(run.out(), "Signed hep out of %s.\n", heposName(run.profile))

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
