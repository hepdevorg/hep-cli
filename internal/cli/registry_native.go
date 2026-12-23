package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

func nativeSkillCommand(env *Env) *cobra.Command {
	return nativeRegistryCommand(env, "skills", registry.KindSkill, "skill", "agent")
}

func nativeSubagentCommand(env *Env) *cobra.Command {
	return nativeRegistryCommand(env, "subagent", registry.KindAgent, "agent", "harness")
}

func nativeRegistryCommand(env *Env, group, kind, nameFlag, targetFlag string) *cobra.Command {
	article := "a "
	if kind == registry.KindAgent {
		article = "an "
	}

	root := &cobra.Command{
		Use:   group,
		Short: "Install " + article + kind + " from hepos Registry (project preview)",
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	var (
		options        nativeRegistryOptions
		names, targets []string
	)

	add := &cobra.Command{
		Use:   "add <owner/repo>",
		Short: "Install one approved " + kind + " into this project's Claude Code configuration",
		Long: "Preview: resolves a GitHub owner/repo through hepos Registry and installs just one " + kind +
			" into Claude Code in the working directory. It never runs Git or an upstream installer, " +
			"and will not replace an existing install.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 1 || !registry.GitHubRepo(args[0]) {
				return exit.New(exit.Usage, "specify one GitHub owner/repo")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(names) != 1 || !registry.ValidName(names[0]) || len(targets) != 1 ||
				targets[0] != "claude-code" && (kind != registry.KindAgent || targets[0] != "claude") {
				return exit.New(exit.Usage, "select one --"+nameFlag+" and --"+targetFlag+" claude-code")
			}

			options.name = names[0]

			return runNativeRegistry(env, cmd, options, args[0], kind)
		},
	}
	flags := add.Flags()
	flags.StringArrayVar(&names, nameFlag, nil, "Name of the "+kind+" to install (required)")
	flags.StringArrayVar(&targets, targetFlag, nil, "Target harness: claude-code (required)")
	flags.StringVar(&options.env, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	flags.BoolVarP(&options.yes, "yes", "y", false, "Install without confirmation")
	root.AddCommand(add)

	return root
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

	if !options.yes {
		if !run.interactive() {
			return exit.New(exit.Blocked, "use --yes to install without an interactive terminal")
		}

		ok, err := run.confirm(cmd.Context(), "Install this "+kind+" into the working directory?")
		if err != nil {
			return err
		}

		if !ok {
			return exit.New(exit.OK, "cancelled; nothing was changed")
		}
	}

	ctx := cmd.Context()

	signIn, err := run.registrySignIn(ctx)
	if err != nil {
		return err
	}

	client := &registry.Client{
		HTTP:       run.service.HTTP,
		API:        run.profile.Registry,
		UserAgent:  "hep/" + versionString(),
		Credential: run.registryTokens(signIn, false),
		Remedy:     "check hepos Registry access with `hep workspaces list --env " + run.profile.Name + "`",
	}

	bundle, err := client.ResolveBundle(ctx, repo, kind, options.name)
	if err != nil {
		return err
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
		})
	}

	status := "Installed"
	if !changed {
		status = "Already installed"
	}

	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s at %s\n", status, kind, options.name, path)

	return err
}

type nativeRegistryResult struct {
	Kind    string `json:"kind"`
	Name    string `json:"name"`
	Commit  string `json:"commit"`
	Path    string `json:"path"`
	Changed bool   `json:"changed"`
}
