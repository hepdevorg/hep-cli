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
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// registryName is hepos Registry's product name.
const registryName = "hepos Registry"

func newRegistryRun(env *Env, cmd *cobra.Command, envName string) (*gatewayRun, error) {
	return newProductRun(env, cmd, envName, gateway.ProductRegistry, registryName)
}

// toolbox is where hep installs and finds the pinned tools.
func (r *gatewayRun) toolbox() (*registry.Toolbox, error) {
	box, err := registry.NewToolbox(r.env.Source, r.errOut(), "hep/"+versionString())
	if err != nil {
		return nil, err
	}

	if hooks := r.env.Gateway; hooks != nil {
		if hooks.Agnthub != nil {
			box.Pin = *hooks.Agnthub
		}

		if hooks.SkillsTree != "" {
			box.SkillsTree = hooks.SkillsTree
		}

		if hooks.HTTP != nil {
			box.HTTP = hooks.HTTP
		}
	}

	return box, nil
}

// registrySignIn makes sure hep holds a sign-in that can mint the
// Registry's tokens, and returns its ID: one that cannot (none, ended, of
// another issuer, or one the OS credential store cannot answer for) is
// replaced in a terminal, with signIn. One that does not grant the Registry stops the
// install with the way back, before any request.
func (r *gatewayRun) registrySignIn(ctx context.Context, signIn bool) (string, error) {
	minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceRegistry, "", "")

	switch {
	case err == nil:
		return minted.Session.ID, nil
	case gateway.IsNotGranted(err) || errors.Is(err, gateway.ErrSignInChanged) || !signIn || !r.interactive():
		return "", err
	case errors.Is(err, credentials.ErrUnavailable), exit.CodeOf(err) == exit.Auth:
	default:
		return "", err
	}

	signedIn, err := r.signIn(ctx, false)
	if err != nil {
		return "", err
	}

	// Only the sign-in this install just made: another `hep login` may have
	// replaced it already.
	if _, err = r.service.Mint(ctx, r.profile, gateway.AudienceRegistry, signedIn.Session.ID, ""); err != nil {
		return "", registrySignInChanged(err)
	}

	return signedIn.Session.ID, nil
}

// registrySignInChanged is err, said for an install when it is
// gateway.ErrSignInChanged.
func registrySignInChanged(err error) error {
	if !errors.Is(err, gateway.ErrSignInChanged) {
		return err
	}

	return exit.New(exit.Auth, "hep's hepos sign-in changed during the install (account or workspace); "+
		"nothing more was sent to "+registryName+": run the install again")
}

// registryTokens hands out the Registry's (heps-api) access tokens of one
// install, every one from the sign-in signIn. The Registry picks the workspace
// from the bearer, so once hep's stored sign-in changes (another `hep login`,
// perhaps to another workspace) nothing more is minted or sent: the install stops.
// A token is valid for at least 11 minutes and never rejected (the one the
// Registry just refused).
func (r *gatewayRun) registryTokens(signIn string) registry.Credential {
	return func(ctx context.Context, rejected []byte) ([]byte, error) {
		minted, err := r.service.Mint(ctx, r.profile, gateway.AudienceRegistry, signIn, string(rejected))
		if err != nil {
			return nil, registrySignInChanged(err)
		}

		return []byte(minted.Access.Token), nil
	}
}

// planRegistryTools plans agnthub's configuration: its skill installer is
// hep's (registry.SkillInstaller), every field of it. The record keeps the
// install's auth mode: in login mode it runs on hep's sign-in.
func (r *gatewayRun) planRegistryTools(ctx context.Context, box *registry.Toolbox, auth string, force bool) (
	*gateway.InstallPlan, error,
) {
	installer := registry.SkillInstaller(box.Paths(), r.profile.RegistryGit)

	return r.service.PlanInstall(ctx, gateway.InstallRequest{
		Profile: r.profile, Auth: auth, Harnesses: []gateway.Detected{gateway.RegistryTools},
		Force: force, Product: gateway.ProductRegistry,
		Items: func(in gateway.PlanInput, _ gateway.Detected) ([]gateway.Item, error) {
			return gateway.PlanAgnthubSkillInstaller(in, installer)
		},
	})
}

// registryInstall is the Registry's install record for the run's
// environment, or nil.
func (r *gatewayRun) registryInstall() (*gateway.Install, error) {
	installs, err := r.service.Installed(gateway.ProductRegistry, r.profile)
	if err != nil || len(installs) == 0 {
		return nil, err
	}

	return installs[0], nil
}

// ---------------------------------------------------------------- status

type registryStatusReport struct {
	// SignIn is hep's sign-in, when a login-mode install uses it.
	SignIn *productSignIn `json:"sign_in,omitempty"`
	Env    string         `json:"env"`
	API    string         `json:"api"`
	// Auth is the install's: login (hep's sign-in) or key; empty when
	// nothing is installed.
	Auth     string            `json:"auth,omitempty"`
	Key      string            `json:"key"`
	Packages []gateway.Package `json:"packages"`
	// Config is agnthub's configuration file hep manages, and its drift.
	Config []string `json:"config"`
	Drift  []string `json:"drift"`
}

func registryStatus(_ context.Context, env *Env, cmd *cobra.Command, envName string) (any, func(), error) {
	run, err := newRegistryRun(env, cmd, envName)
	if err != nil {
		return nil, nil, err
	}

	install, err := run.registryInstall()
	if err != nil {
		return nil, nil, err
	}

	report := &registryStatusReport{
		Env: run.profile.Name, API: run.profile.Registry, Key: run.keyStatus(), Packages: []gateway.Package{},
		Config: []string{}, Drift: []string{},
	}

	if install != nil {
		report.Auth = install.Auth
		report.Packages = append(report.Packages, install.Packages...)
		report.Drift = append(report.Drift, gateway.Drift(install)...)

		for path := range install.Files {
			report.Config = append(report.Config, path)
		}

		slices.Sort(report.Config)

		if install.SignIn == gateway.SignInHep {
			report.SignIn = run.productSignIn()
		}
	}

	return report, func() { run.printRegistryStatus(report) }, nil
}

func (r *gatewayRun) printRegistryStatus(report *registryStatusReport) {
	w := r.out()
	auth := ""

	if report.Auth != "" {
		auth = ", auth: " + report.Auth
	}

	fmt.Fprintf(w, "%s (%s)%s, key: %s\n", r.env.styleOf(w).Named(registryName), report.API, auth, report.Key)

	if report.SignIn != nil {
		r.printProductSignIn(report.SignIn)
	}

	if len(report.Packages) == 0 && len(report.Config) == 0 {
		fmt.Fprintln(w, commandHints(r.cmd,
			"Nothing installed. `hep skills` adds the skills and subagents your workspace approved."))

		return
	}

	describe := func(p gateway.Package) string {
		text := p.Kind + " " + p.Name + " (" + shortCommit(p.Commit) + ")"

		// A harness can have the skill in several directories of its own.
		if slices.ContainsFunc(report.Packages, func(other gateway.Package) bool {
			return other.Kind == p.Kind && other.Name == p.Name && other.Source == p.Source &&
				other.Harness == p.Harness && other.Path != p.Path
		}) {
			text += " in " + r.home(p.Path)
		}

		if p.Pending {
			text += " [not verified]"
		}

		return text
	}

	var targets []string

	for _, harness := range gateway.Harnesses() {
		for _, p := range report.Packages {
			if p.Harness != "" && gateway.MatchesTarget(harness.ID, p.Harness) && !slices.Contains(targets, p.Harness) {
				targets = append(targets, p.Harness)
			}
		}
	}

	for _, target := range targets {
		var installed []string

		for _, p := range report.Packages {
			if p.Harness == target {
				installed = append(installed, describe(p))
			}
		}

		fmt.Fprintf(w, "  %-12s %s\n", targetLabel(target), strings.Join(installed, ", "))
	}

	var dependencies []string

	for _, p := range report.Packages {
		if p.Kind == gateway.PackageDependency && !slices.Contains(dependencies, p.Name) {
			dependencies = append(dependencies, p.Name)
		}
	}

	if len(dependencies) > 0 {
		fmt.Fprintf(w, "  %-12s %s\n", "dependencies", strings.Join(dependencies, ", "))
	}

	state := "ok"
	if len(report.Drift) > 0 {
		state = "modified: " + strings.Join(report.Drift, "; ")
	}

	for _, file := range report.Config {
		fmt.Fprintf(w, "  %-12s %s: %s\n", gateway.RegistryTools.Name, r.home(file), state)
	}
}
