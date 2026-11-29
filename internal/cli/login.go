package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// hep's sign-in (accounts ADR 0014): `hep login` signs hep in once, as the
// device client hep, for every product whose installs run on it; each mints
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
	Env       string         `json:"env"`
	Subject   string         `json:"subject"`
	Email     string         `json:"email,omitempty"`
	Workspace string         `json:"workspace,omitempty"`
	Storage   string         `json:"storage"`
	Products  []loginProduct `json:"products"`
	// Replaced is whether the sign-in replaced (and signed out) an earlier
	// one.
	Replaced bool `json:"replaced"`
}

func loginCommand(env *Env) *cobra.Command {
	var (
		envName, product, auth string
		allowFile, keyStdin    bool
	)

	command := &cobra.Command{
		Use:   "login",
		Short: "Sign hep in to hepos or one product (device code), or store a product's hep_ key",
		Long: "Runs the device sign-in: open the address shown, confirm the code and pick the workspace; the " +
			"approval page lists the products the sign-in grants. hep keeps one sign-in in the OS credential " +
			"store and mints short-lived access tokens from it for each product that runs on it: hepos Gateway " +
			"for Claude Code and Codex before 0.166 (`hep gateway token`) and hepos MCP Gateway installed with " +
			"--auth login (`hep mcp serve`). Use --product for a separate Todo or Approvals sign-in. Signing in " +
			"again replaces the earlier sign-in and signs it out. With --product and --auth key, hep instead " +
			"stores a scoped workspace key (hep_, from Accounts → Workspace → API keys) for that product, pasted " +
			"at a no-echo " +
			"prompt or piped with --key-stdin; the product's commands send it instead of the product's sign-in, " +
			"until a device sign-in or `hep logout --product` deletes it.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkLoginAuth(cmd, auth, keyStdin); err != nil {
				return err
			}

			if cmd.Flags().Changed("product") {
				single, err := newProductAuth(env, cmd, envName, product)
				if err != nil {
					return err
				}

				if auth == gateway.AuthKey {
					return single.storeKey(env, cmd, keyStdin, allowFile)
				}

				return single.login(cmd, allowFile)
			}

			run, err := newGatewayRun(env, cmd, envName)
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
	command.Flags().StringVar(&product, "product", "", "Sign in to a single product: todo or approvals")
	command.Flags().StringVar(&auth, "auth", gateway.AuthLogin,
		"With --product: login (device sign-in) or key (store a hep_ key)")
	command.Flags().BoolVar(&keyStdin, "key-stdin", false, "With --auth key: read the hep_ key from stdin")
	command.Flags().BoolVar(&allowFile, "allow-file-storage", false,
		"Without an OS credential store, keep the sign-in or key in a private mode-0600 file")

	return command
}

// checkLoginAuth refuses an unknown --auth, a key outside a product's
// login, and --key-stdin outside key mode.
func checkLoginAuth(cmd *cobra.Command, auth string, keyStdin bool) error {
	switch {
	case auth != gateway.AuthKey && auth != gateway.AuthLogin:
		return exit.New(exit.Usage, "--auth must be login or key")
	case auth == gateway.AuthKey && !cmd.Flags().Changed("product"):
		return exit.New(exit.Usage, "--auth key needs --product todo or approvals; store a key for hepos "+
			"Gateway, MCP Gateway or Registry with `hep install <product> --auth key`")
	case keyStdin && auth != gateway.AuthKey:
		return exit.New(exit.Usage, "--key-stdin needs --auth key")
	}

	return nil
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
		Storage: string(signedIn.Location), Replaced: signedIn.Replaced, Products: []loginProduct{},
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
		workspaceSuffix(session.Workspace))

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
// sign-in, outside leaving (the install targets about to go, by product).
func (r *gatewayRun) signInUsers(leaving map[string][]string) ([]string, error) {
	var users []string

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
	var envName, product string

	command := &cobra.Command{
		Use:   "logout",
		Short: "Sign hep out of hepos or one product and delete its stored sign-in",
		Long: "Revokes hep's sign-in at the issuer and deletes it with its cached access tokens. The products " +
			"that run on it ask for a sign-in until you run `hep login` again. When the issuer does not confirm, " +
			"hep keeps the sign-in so a later logout can revoke it. Use --product to sign out of Todo or Approvals only.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("product") {
				auth, err := newProductAuth(env, cmd, envName, product)
				if err != nil {
					return err
				}

				return auth.logout(cmd)
			}

			run, err := newGatewayRun(env, cmd, envName)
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
	command.Flags().StringVar(&product, "product", "",
		"Sign out of a single product and delete its stored key: todo or approvals")

	return command
}

// productAuth is one environment's separate Todo or Approvals sign-in.
type productAuth struct {
	profile gateway.Profile
	service *gateway.Service
	id      string
	name    string
}

func newProductAuth(env *Env, cmd *cobra.Command, envName, product string) (productAuth, error) {
	var (
		lookup     func(*Env, string) (gateway.Profile, error)
		newService func(*Env, *cobra.Command) (*gateway.Service, error)
		name       string
	)

	switch product {
	case gateway.AudienceTodo:
		lookup, newService, name = todoProfile, todoSessionService, "Todo"
	case gateway.AudienceApprovals:
		lookup, newService, name = approvalsProfile, approvalsSessionService, "Approvals"
	default:
		return productAuth{}, exit.New(exit.Usage, "unknown --product; choose todo or approvals")
	}

	profile, err := lookup(env, envName)
	if err != nil {
		return productAuth{}, err
	}

	service, err := newService(env, cmd)
	if err != nil {
		return productAuth{}, err
	}

	return productAuth{profile: profile, service: service, id: product, name: name}, nil
}

// keyName is the credential store name of the product's stored key.
func (a productAuth) keyName() string { return a.id + "-" + a.profile.Name }

// envAPIKey is the scoped workspace key in variable; found is false when it
// is unset. A set variable is explicit: anything but a hep_ key, blank
// included, is refused unsent and never falls back to another credential.
func envAPIKey(env *Env, variable string, profile gateway.Profile) (key []byte, found bool, err error) {
	value, set := env.Source[variable]
	if !set {
		return nil, false, nil
	}

	value = strings.TrimSpace(value)

	if !gateway.ScopedKeyShape([]byte(value)) {
		return nil, false, exit.New(exit.Auth, variable+" is not a hep_ key (hep-v1- keys are retired); create "+
			"one in "+profile.KeysPage())
	}

	return []byte(value), true, nil
}

// storedAPIKey is the key `hep login --product <product> --auth key` stored
// for the environment; found is false when none is stored or the OS
// credential store is unreachable (the product's sign-in then reports it).
func storedAPIKey(service *gateway.Service, profile gateway.Profile, product string) ([]byte, bool, error) {
	key, _, err := service.Store.Load(product + "-" + profile.Name)

	switch {
	case errors.Is(err, credentials.ErrNotFound) || errors.Is(err, credentials.ErrUnavailable):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	case !gateway.ScopedKeyShape(key):
		return nil, false, exit.New(exit.Auth, "the stored "+product+" key for --env "+profile.Name+" is not a "+
			"hep_ key; store a new one with `hep login --product "+product+" --auth key --env "+profile.Name+"`")
	}

	return key, true, nil
}

// storeKey stores a scoped workspace key for the product: one line of piped
// stdin with keyStdin, else what is pasted at a no-echo prompt. The key is
// checked by shape only and never echoed.
func (a productAuth) storeKey(env *Env, cmd *cobra.Command, keyStdin, allowFile bool) error {
	terminal := env.Terminal != nil && env.Terminal(env.Stdin)
	label := "hepos " + a.name

	var (
		key []byte
		err error
	)

	switch {
	case keyStdin && terminal:
		return exit.New(exit.Usage, "--key-stdin reads a piped key (hep login --product "+a.id+" --auth key "+
			"--key-stdin < key.txt); in a terminal leave it out and paste the key at the no-echo prompt")
	case keyStdin:
		key, err = readKeyLine(env, label)
	case terminal && env.ReadSecret != nil:
		var body []byte
		if body, err = env.ReadSecret("Paste your " + label + " hep_ key from " + a.profile.KeysPage() +
			": "); err == nil {
			key, err = validKey(body, label)
		}
	default:
		return exit.New(exit.Blocked, "no terminal for the key prompt; pipe the key: hep login --product "+a.id+
			" --auth key --key-stdin < key.txt")
	}

	if err != nil {
		return err
	}

	location, err := a.service.Store.Save(a.keyName(), key, allowFile)
	if err != nil {
		return err
	}

	if location == credentials.InFile {
		fmt.Fprintf(cmd.ErrOrStderr(), "hep: the %s key is in a private mode-0600 file (no OS credential store).\n",
			a.name)
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Env     string               `json:"env"`
			Product string               `json:"product"`
			Auth    string               `json:"auth"`
			Storage credentials.Location `json:"storage"`
		}{Env: a.profile.Name, Product: a.id, Auth: gateway.AuthKey, Storage: location})
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Stored the %s key (%s); `hep %s` commands send it instead of the %s sign-in.\n",
		a.name, a.profile.Name, a.id, a.name)

	return nil
}

// deleteKey deletes the product's stored key; deleted is whether there was
// one. A key in an unreachable OS credential store is not used either, so it
// is left alone.
func (a productAuth) deleteKey() (deleted bool, err error) {
	_, _, err = a.service.Store.Load(a.keyName())
	if errors.Is(err, credentials.ErrNotFound) || errors.Is(err, credentials.ErrUnavailable) {
		return false, nil
	}

	if err = a.service.Store.Delete(a.keyName()); err != nil {
		return false, err
	}

	return true, nil
}

func productSessionService(
	env *Env, cmd *cobra.Command, httpClient *http.Client, now func() time.Time,
	sleep func(context.Context, time.Duration) error,
) (*gateway.Service, error) {
	if env.Keyring == nil {
		return nil, credentials.ErrUnavailable
	}

	service, err := gateway.NewService(env.Source, env.Keyring, "", "")
	if err != nil {
		return nil, err
	}

	if httpClient != nil {
		client := *httpClient
		// Match the default issuer client's redirect behavior without
		// exposing an untrusted Location in a transport error.
		client.CheckRedirect = service.HTTP.CheckRedirect
		service.HTTP = &client
	}

	service.Warn = env.warnOnce(cmd.ErrOrStderr())

	if now != nil {
		service.Now = now
	}

	if sleep != nil {
		service.Sleep = sleep
	}

	return service, nil
}

func (a productAuth) login(cmd *cobra.Command, allowFile bool) error {
	signedIn, err := a.service.SignIn(cmd.Context(), a.profile, allowFile, func(code gateway.DeviceCode) {
		fmt.Fprintf(cmd.ErrOrStderr(), "To sign hep in to %s (%s), open\n  %s\nand confirm the code %s. Waiting…\n",
			a.name, a.profile.Name, code.URL, code.UserCode)
	})
	if err != nil {
		return err
	}

	if signedIn.Location == credentials.InFile {
		fmt.Fprintf(cmd.ErrOrStderr(), "hep: the %s sign-in is in a private mode-0600 file (no OS credential store).\n",
			a.name)
	}

	if signedIn.RevokeErr != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "hep: the issuer did not confirm signing out the earlier %s sign-in; "+
			"hep keeps it and tries again at the next %s login or logout.\n", a.name, a.name)
	}

	// The newest choice wins: a stored key would take precedence over this
	// sign-in.
	keyDeleted, err := a.deleteKey()
	if err != nil {
		return err
	}

	if keyDeleted {
		fmt.Fprintf(cmd.ErrOrStderr(), "hep: deleted the stored %s key; %s commands use this sign-in.\n",
			a.name, a.name)
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Env      string               `json:"env"`
			Product  string               `json:"product"`
			Storage  credentials.Location `json:"storage"`
			SignedIn bool                 `json:"signed_in"`
		}{Env: a.profile.Name, Product: a.id, Storage: signedIn.Location, SignedIn: true})
	}

	fmt.Fprintf(cmd.OutOrStdout(), "Signed hep in to %s (%s).\n", a.name, a.profile.Name)

	return nil
}

func (a productAuth) logout(cmd *cobra.Command) error {
	keyDeleted, err := a.deleteKey()
	if err != nil {
		return err
	}

	signedOut, err := a.service.SignOut(cmd.Context(), a.profile)
	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Env        string `json:"env"`
			Product    string `json:"product"`
			SignedOut  bool   `json:"signed_out"`
			KeyDeleted bool   `json:"key_deleted"`
		}{Env: a.profile.Name, Product: a.id, SignedOut: signedOut, KeyDeleted: keyDeleted})
	}

	if keyDeleted {
		fmt.Fprintf(cmd.OutOrStdout(), "Deleted the stored %s key (%s); it stays valid until you revoke it in %s.\n",
			a.name, a.profile.Name, a.profile.KeysPage())
	}

	if signedOut {
		fmt.Fprintf(cmd.OutOrStdout(), "Signed hep out of %s (%s).\n", a.name, a.profile.Name)
	} else if !keyDeleted {
		fmt.Fprintf(cmd.OutOrStdout(), "hep was not signed in to %s (%s).\n", a.name, a.profile.Name)
	}

	return nil
}
