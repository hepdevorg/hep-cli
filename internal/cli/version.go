package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/version"
)

func versionCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the hep version, commit and platform",
		Args:  noArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return printVersion(cmd) },
	}
}

// printVersion serves `hep version` and `hep --version`.
func printVersion(cmd *cobra.Command) error {
	info := version.Current()
	if jsonOutput(cmd) {
		return printJSON(cmd, info)
	}

	commit := info.Commit
	if commit == "" {
		commit = "unknown"
	} else if info.Modified {
		commit += "-modified"
	}

	_, err := fmt.Fprintf(cmd.OutOrStdout(), "hep %s (commit %s, %s, %s)\n",
		info.Version, commit, info.Go, info.Platform)

	return err
}

// versionString is this build's version, as recorded in install manifests.
func versionString() string { return version.Current().Version }
