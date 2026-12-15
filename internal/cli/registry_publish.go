package cli

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/registry"
)

func registryCommand(env *Env) *cobra.Command {
	group := &cobra.Command{
		Use:   "registry",
		Short: "Work with hepos Registry",
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(registryPublishCommand(env))

	return group
}

func registryPublishCommand(env *Env) *cobra.Command {
	var envName, path string

	cmd := &cobra.Command{
		Use:   "publish --file PATH",
		Short: "Publish an explicit JSON snapshot to your workspace's Registry",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return registryPublish(cmd.Context(), env, cmd, envName, path)
		},
	}
	cmd.Flags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	cmd.Flags().StringVar(&path, "file", "", "JSON snapshot file (use - for piped or redirected stdin)")

	return cmd
}

func registryPublish(ctx context.Context, env *Env, cmd *cobra.Command, envName, path string) error {
	snapshot, err := readRegistrySnapshot(env, cmd.InOrStdin(), path)
	if err != nil {
		return err
	}

	run, err := newGatewayRun(env, cmd, envName)
	if err != nil {
		return err
	}

	minted, err := run.service.Mint(ctx, run.profile, gateway.AudienceRegistry, "", "")
	if err != nil {
		return err
	}

	client := registry.Client{
		HTTP: run.service.HTTP, API: run.profile.Registry, UserAgent: "hep/" + versionString(),
		Remedy: "check `hep workspaces list --env " + run.profile.Name + "` before publishing again",
	}

	receipt, err := client.Publish(ctx, snapshot, minted.Access.Token)
	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, receipt)
	}

	var commit struct {
		State string `json:"state"`
	}
	if err = sonic.Unmarshal(receipt.Commit, &commit); err != nil || commit.State == "" {
		return exit.New(exit.Failure, "invalid Registry publication receipt: missing commit state")
	}

	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Recorded Registry version %s (state: %s)\nGit: %s\n",
		registry.Printable(receipt.Version), registry.Printable(commit.State), registry.Printable(receipt.GitURL))

	return err
}

func readRegistrySnapshot(env *Env, input io.Reader, path string) ([]byte, error) {
	switch path {
	case "":
		return nil, exit.New(exit.Usage, "registry publish requires --file PATH (or --file - for stdin)")
	case "-":
		if env.Terminal != nil && env.Terminal(env.Stdin) {
			return nil, exit.New(exit.Usage, "--file - requires piped or redirected stdin, not a terminal")
		}
	default:
		file, err := os.Open(path) // #nosec G304 -- explicitly selected local input, never executed.
		if err != nil {
			return nil, exit.New(exit.Usage, "cannot open Registry snapshot file")
		}
		defer file.Close() //nolint:errcheck // read-only local input.

		input = file
	}

	body, err := io.ReadAll(io.LimitReader(input, registry.MaxPublicationBytes+1))
	if err != nil {
		return nil, exit.New(exit.Usage, "cannot read Registry snapshot input")
	}

	if len(body) > registry.MaxPublicationBytes {
		return nil, exit.New(exit.Usage, "Registry snapshot input exceeds 1 MiB")
	}

	return body, nil
}
