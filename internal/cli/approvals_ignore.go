package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

func approvalsIgnoreCommand(env *Env, envName *string) *cobra.Command {
	var undo bool

	command := &cobra.Command{
		Use:   "ignore ID",
		Short: "Keep a proposal out of your own review queue",
		Long: "Keep a proposal out of your own queue and of Next pending in the hepos Approvals console, also when " +
			"it gets a new revision. Only you are affected: it stays pending for everyone else, and you can still " +
			"decide on it. Deciding, or --undo, brings it back. It needs a person's sign-in (`hep login`); a " +
			"workspace key is refused.",
		Example: "  hep approvals ignore checkout-redesign\n  hep approvals ignore checkout-redesign --undo",
		Args:    proposalArg,
		RunE: func(cmd *cobra.Command, args []string) error {
			run, err := newApprovalsRun(env, cmd, *envName)
			if err != nil {
				return err
			}

			if err = run.client.SetIgnored(cmd.Context(), args[0], !undo); err != nil {
				return apiError(err)
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, map[string]any{"proposal_id": args[0], "ignored": !undo})
			}

			text := "Ignoring %s. It won't come up in your review queue.\n"
			if undo {
				text = "%s is back in your review queue while it waits for you.\n"
			}

			_, err = fmt.Fprintf(run.out(), text, args[0])

			return err
		},
	}

	command.Flags().BoolVar(&undo, "undo", false, "Stop ignoring the proposal")

	return command
}
