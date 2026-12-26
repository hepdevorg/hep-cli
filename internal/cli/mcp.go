package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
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
	// audience of hep's sign-in its tokens are minted for in login mode.
	id, name, audience string
}

// hepm is hepos MCP Gateway: the workspace's third-party MCP servers.
var hepm = mcpProduct{
	id: "hepm", name: "hepos MCP Gateway", audience: gateway.AudienceHepm,
	endpoint: func(profile gateway.Profile) string { return profile.Hepm + "/" },
}

// newRun is a run that stores and reads this product's own key.
func (p mcpProduct) newRun(env *Env, cmd *cobra.Command, envName string) (*gatewayRun, error) {
	run, err := newProductRun(env, cmd, envName, p.id, p.name)
	if err != nil {
		return nil, err
	}

	run.key.remedy = "store one with `hep key store " + p.id + " --env " + run.profile.Name + "`, or run `hep install " +
		"--env " + run.profile.Name + "`: the hepos plugin serves " + p.name + " with the tool's own sign-in"

	return run, nil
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
var mcpProducts = []mcpProduct{hepm}

func lookupMCP(id string) (mcpProduct, error) {
	for _, p := range mcpProducts {
		if p.id == id {
			return p, nil
		}
	}

	return mcpProduct{}, exit.New(exit.Usage, "unknown --server; choose hepm")
}

// ---------------------------------------------------------------- serve

func mcpCommand(env *Env) *cobra.Command {
	command := &cobra.Command{
		Use:   "mcp",
		Short: "Find your workspace's MCP servers, and serve them to coding harnesses",
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	command.AddCommand(mcpListCommand(env), mcpServeCommand(env))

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

			if err := refuseOverrides(env, cmd, "hep mcp serve runs for a harness, which hep configured with the "+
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
	f.StringVar(&server, "server", "", "The server: hepm")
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
		if auth == gateway.AuthLogin && current != nil {
			session, _, err := run.service.LoadSession(run.profile)
			if err != nil {
				return mcpbridge.Credential{}, err
			}

			if session == nil || session.ID != current.Principal {
				return mcpbridge.Credential{}, mcpbridge.ErrCredentialChanged
			}
		}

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

			signIn := ""
			if current != nil {
				signIn = current.Principal
			}

			minted, err := run.service.Mint(ctx, run.profile, p.audience, signIn, refused)
			if errors.Is(err, gateway.ErrSignInChanged) {
				return mcpbridge.Credential{}, mcpbridge.ErrCredentialChanged
			}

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
					run.profile.Name+"; "+run.key.remedy)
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
// hepos Registry) use it. Offline status cannot assert access.
type productSignIn struct {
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
	// Key is where the product's key is stored.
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
			Harness: install.Harness, Name: d.Name, Profile: install.HarnessProfile, Auth: install.Auth,
			HepVersion: install.HepVersion,
			Files:      []string{}, Drift: gateway.Drift(install), Found: d.Found,
			// hep install replaces the server by the hepos plugin.
			Outdated:    true,
			InstalledAt: install.InstalledAt.UTC().Format("2006-01-02T15:04:05Z"),
		}

		for path := range install.Files {
			entry.Files = append(entry.Files, path)
		}

		slices.Sort(entry.Files)
		report.Installs = append(report.Installs, entry)

		if install.SignIn == gateway.SignInHep && report.SignIn == nil {
			report.SignIn = run.productSignIn()
		}
	}

	return report, func() { p.printStatus(run, report) }, nil
}

// productSignIn reports the shared identity, not live product permissions.
func (r *gatewayRun) productSignIn() *productSignIn {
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
	}

	return status
}

func (r *gatewayRun) printProductSignIn(signIn *productSignIn) {
	line := "hep's sign-in: "

	switch {
	case signIn.Error != "":
		line += signIn.Error
	case !signIn.SignedIn:
		line += "not signed in; run `" + signIn.How + "`"
	default:
		line += first(signIn.Email, signIn.Subject) + workspaceSuffix(signIn.Workspace, signIn.WorkspaceName)
	}

	fmt.Fprintln(r.out(), line)
}

func (p mcpProduct) printStatus(run *gatewayRun, report *mcpStatusReport) {
	w := run.out()

	fmt.Fprintf(
		w,
		"%s (MCP server %s, %s), key: %s\n",
		run.env.styleOf(w).Named(p.name),
		report.Server,
		report.Endpoint,
		report.Key,
	)

	if report.SignIn != nil {
		run.printProductSignIn(report.SignIn)
	}

	if len(report.Installs) == 0 {
		fmt.Fprintln(w, "hep runs no server of its own; the hepos plugin brings it.")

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
			state = "`hep install` replaces it by the hepos plugin"
		}

		name := entry.Name
		if name == "" {
			name = entry.Harness
		}

		fmt.Fprintf(
			w,
			"  %-12s %-5s %s\n",
			gateway.Label(name, entry.Profile),
			entry.Auth,
			commandHints(run.cmd, state),
		)
	}
}
