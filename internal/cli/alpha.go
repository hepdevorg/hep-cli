package cli

import "github.com/spf13/cobra"

// alphaCommand holds the commands hep makes no promise about yet. One that is
// ready moves to the root and stops working here.
func alphaCommand(env *Env) *cobra.Command {
	group := &cobra.Command{
		Use:   "alpha",
		Short: "Try commands that are not finished",
		Long: "These commands are for trying things out. Any release may change or remove them without notice, " +
			"so do not build scripts on them. A command that is ready loses the word alpha.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.AddCommand(arenaCommand(env))

	return group
}
