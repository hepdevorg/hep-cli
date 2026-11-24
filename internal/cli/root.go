// Package cli is the hep command tree. Every command reads its environment,
// streams and credential store from an Env, so tests run the real commands
// against fixture home directories.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/version"
)

// Env is everything a command may touch outside its own arguments.
type Env struct {
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Source is the process environment.
	Source config.Source
	// Keyring is the OS credential store.
	Keyring credentials.Keyring
	// Terminal reports whether a stream is an interactive terminal.
	Terminal func(stream any) bool
}

// New builds the hep command tree for env.
func New(env *Env) *cobra.Command {
	root := &cobra.Command{
		Use:           "hep",
		Short:         "The hepos command-line client",
		Version:       version.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          noArgs,
		RunE:          func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	root.SetIn(env.Stdin)
	root.SetOut(env.Stdout)
	root.SetErr(env.Stderr)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return exit.With(exit.Usage, err) })
	root.PersistentFlags().Bool("json", false, "Print machine-readable JSON instead of text")
	root.CompletionOptions.DisableDefaultCmd = true

	root.AddCommand(versionCommand())

	return root
}

// Execute runs the command line args and returns the process exit code. An
// error is printed once, to stderr: as text, or as a JSON object with
// --json.
func Execute(ctx context.Context, env *Env, args []string) int {
	root := New(env)
	root.SetArgs(args)

	err := root.ExecuteContext(ctx)
	if err == nil {
		return int(exit.OK)
	}

	if strings.HasPrefix(err.Error(), "unknown command ") || strings.HasPrefix(err.Error(), "unknown flag") {
		err = exit.With(exit.Usage, err)
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		err = exit.With(exit.Interrupted, errors.Join(errors.New("interrupted"), err))
	}

	code := exit.CodeOf(err)

	if jsonRequested(args) {
		body, marshalErr := sonic.Marshal(map[string]any{
			"error": map[string]string{"code": code.Name(), "message": err.Error()},
		})
		if marshalErr == nil {
			fmt.Fprintln(env.Stderr, string(body))

			return int(code)
		}
	}

	fmt.Fprintln(env.Stderr, "hep:", err)

	return int(code)
}

// jsonRequested reports --json anywhere before a "--" terminator, so even a
// command that failed to parse reports its error as JSON.
func jsonRequested(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}

		if arg == "--json" || arg == "--json=true" {
			return true
		}
	}

	return false
}

// noArgs refuses positional arguments as a usage error.
func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		return exit.New(exit.Usage, fmt.Sprintf("%s takes no arguments, got %q", cmd.CommandPath(), args[0]))
	}

	return nil
}

// jsonOutput reports whether the command was asked for --json.
func jsonOutput(cmd *cobra.Command) bool {
	value, err := cmd.Flags().GetBool("json")

	return err == nil && value
}

// printJSON writes value as one line of JSON to the command's stdout.
func printJSON(cmd *cobra.Command, value any) error {
	body, err := sonic.Marshal(value)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(body))

	return err
}
