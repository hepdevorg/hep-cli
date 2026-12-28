package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

// intoProject reports whether cmd's flags ask for the project preview: one
// skill or subagent of a repository for Claude Code in the working directory.
func intoProject(cmd *cobra.Command) bool {
	return cmd.Flags().Changed("skill") || cmd.Flags().Changed("agent")
}

// addToProject is `hep skills add owner/repo --skill name --agent claude-code`,
// or with --subagent name instead of --skill. It never runs Git or an upstream
// installer, and does not replace an existing install.
func addToProject(
	env *Env, cmd *cobra.Command, flags artifactFlags, skills, subagents, tools, args []string,
) error {
	if len(args) != 1 || !registry.GitHubRepo(args[0]) {
		return exit.New(exit.Usage, "specify one GitHub owner/repo")
	}

	kind, names := registry.KindSkill, skills
	if len(skills) == 0 {
		kind, names = registry.KindAgent, subagents
	}

	if len(skills)+len(subagents) != 1 || !registry.ValidName(names[0]) || len(tools) != 1 ||
		tools[0] != claudeCode && (kind != registry.KindAgent || tools[0] != "claude") {
		return exit.New(exit.Usage, "select one --skill or --subagent, and --agent claude-code")
	}

	for _, name := range []string{"auth", "key-stdin", "dry-run", "force", "omp-profile", "harness"} {
		if cmd.Flags().Changed(name) {
			return exit.New(exit.Usage, "--"+name+" does not work with --"+artifactNoun(kind)+
				" and --agent, which install into this project")
		}
	}

	if kind == registry.KindSkill && registry.OwnSkills("github.com/"+args[0]) {
		return errOwnSkill(names[0])
	}

	return runNativeRegistry(env, cmd, nativeRegistryOptions{
		name: names[0], env: flags.envName, yes: flags.yes,
	}, args[0], kind)
}

type nativeRegistryOptions struct {
	name, env string
	yes       bool
}

func runNativeRegistry(env *Env, cmd *cobra.Command, options nativeRegistryOptions, repo, kind string) error {
	run, err := newRegistryRun(env, cmd, options.env)
	if err != nil {
		return err
	}

	if err = run.service.CheckProjectScope(); err != nil {
		return err
	}

	if !options.yes && !run.interactive() {
		return exit.New(exit.Blocked, "use --yes to install without an interactive terminal")
	}

	twice := ""
	if kind == registry.KindSkill {
		if twice, err = run.forPerson(options.name); err != nil {
			return err
		}
	}

	if twice != "" && options.yes {
		return errTwice([]string{twice})
	}

	ctx := cmd.Context()

	signIn, err := run.registrySignIn(ctx, true)
	if err != nil {
		return err
	}

	client := &registry.Client{
		HTTP:       run.service.HTTP,
		API:        run.profile.Registry,
		UserAgent:  "hep/" + versionString(),
		Credential: run.registryTokens(signIn),
		Remedy:     "check hepos Registry access with `hep workspaces list --env " + run.profile.Name + "`",
	}

	bundle, err := resolveOnceRead(ctx, run, client, repo, kind, options.name)
	if err != nil {
		return err
	}

	if err = showIdentity(
		run.errOut(),
		bundle.Identity(),
		bundle.Advice(),
		"github.com/"+repo,
		kind,
		options.name,
	); err != nil {
		return err
	}

	if twice != "" {
		fmt.Fprintln(run.errOut(), "hep: "+twice)
	}

	if !options.yes {
		ok, confirmErr := run.confirm(ctx, "Install this "+artifactNoun(kind)+" into the working directory?")
		if confirmErr != nil {
			return confirmErr
		}

		if !ok {
			return exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	unlock, err := run.service.Lock()
	if err != nil {
		return err
	}

	defer unlock()

	if err = ctx.Err(); err != nil {
		return err
	}

	path, changed, err := bundle.InstallProject(run.service.Cwd, run.service.Dir)
	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, nativeRegistryResult{
			Kind: kind, Name: options.name, Commit: bundle.Commit(), Path: path, Changed: changed,
			Identity: bundle.Identity(), Advice: bundle.Advice(),
		})
	}

	status := "Installed"
	if !changed {
		status = "Already installed"
	}

	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s at %s\n", status, artifactNoun(kind), options.name, path)

	return err
}

// hep asks readingTries times, readingPause apart, for a new skill the
// Registry's models are still reading, which rarely takes them a minute.
const (
	readingTries = 36
	readingPause = 5 * time.Second
)

// resolveOnceRead is ResolveBundle that waits, saying so, while AI models read
// a new skill for the Registry, instead of failing.
func resolveOnceRead(
	ctx context.Context, run *gatewayRun, client *registry.Client, repo, kind, name string,
) (*registry.Bundle, error) {
	for try := 1; ; try++ {
		bundle, err := client.ResolveBundle(ctx, repo, kind, name)

		refusal, refused := errors.AsType[*registry.Refusal](err)
		if !refused || !refusal.BeingRead() || try == readingTries {
			return bundle, err
		}

		if try == 1 {
			fmt.Fprintf(run.errOut(), "hep: The %s %s is new to hepos Registry, and AI models are reading it. "+
				"This usually takes less than a minute.\n", artifactNoun(kind), name)
		}

		if err = run.service.Sleep(ctx, readingPause); err != nil {
			return nil, err
		}
	}
}

// showIdentity says who published the artifact, what the Registry noticed about
// its source, and what two AI models found that it does, on stderr, before anything is installed: also with --yes,
// where it is all a person or an agent gets to see.
func showIdentity(
	w io.Writer, identity *registry.Identity, advice *registry.Advice, repo, kind, name string,
) error {
	var lines []string

	if identity != nil {
		lines = append([]string{identity.PublishedBy(repo)}, identity.Notices(repo, kind, name)...)
	}

	if advice != nil {
		lines = append(lines, advice.Notices()...)
	}

	if len(lines) == 0 {
		return nil
	}

	_, err := fmt.Fprintln(w, strings.Join(lines, "\n"))

	return err
}

type nativeRegistryResult struct {
	Kind     string             `json:"kind"`
	Name     string             `json:"name"`
	Commit   string             `json:"commit"`
	Path     string             `json:"path"`
	Changed  bool               `json:"changed"`
	Identity *registry.Identity `json:"identity,omitempty"`
	Advice   *registry.Advice   `json:"advice,omitempty"`
}
