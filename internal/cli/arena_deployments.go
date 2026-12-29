package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/arena"
	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

func arenaDeploymentCommand(env *Env) *cobra.Command {
	a := &arenaRooms{env: env}

	var (
		deployment arena.Deployment
		waitingFor string
	)

	start := &cobra.Command{
		Use:   "start --title NAME --to ENVIRONMENT --version VERSION",
		Short: "Post a card for a deployment that starts, and print its ID",
		Long: "Post a card for a deployment to a room and print the card's ID. `update` changes the card with it while " +
			"the deployment runs, so that nobody gets a message for each step. With --waiting-for, the card says that " +
			"the deployment waits, until the first `update --step`.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("waiting-for") {
				waitingFor = strings.TrimSpace(waitingFor)
				if waitingFor == "" {
					return exit.New(exit.Usage, "--waiting-for takes the name of the other deployment")
				}

				if deployment.Step != "" {
					return exit.New(
						exit.Usage,
						"use --waiting-for or --step: a deployment that waits has no first step yet",
					)
				}

				deployment.State, deployment.Step = "waiting", "Waiting for "+waitingFor
			}

			return a.startDeployment(cmd, deployment)
		},
	}
	flags := start.Flags()
	flags.StringVar(&deployment.Room, "room", "", "Room to post to (default: the workspace's #all)")
	flags.StringVar(&deployment.Title, "title", "", "What is deployed, such as a product's name")
	flags.StringVar(&deployment.Environment, "to", "", "Where it goes, such as QA")
	flags.StringVar(&deployment.Version, "version", "", "The version or commit")
	flags.StringVar(&deployment.URL, "url", "", "Where people can try it once it is live (https)")
	flags.StringVar(&deployment.ChangesURL, "changes", "", "What is in it, such as the pull request's URL (https)")
	flags.StringVar(&deployment.Step, "step", "", "The first step")
	flags.StringVar(&waitingFor, "waiting-for", "", "The deployment that has to end first, such as a product's name")

	var change arena.DeploymentChange

	update := &cobra.Command{
		Use:   "update ID [--step TEXT] [--state STATE]",
		Short: "Change the card of a deployment you started",
		Long: "Add a step to a deployment's card, or say how the deployment ended. A new step means that the one before " +
			"it is done, and starts a deployment that waits. With --state failed, --step says what failed. With " +
			"--state rolled-back, it says what runs now. A deployment that ended can only still be rolled back.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
				return exit.New(exit.Usage, cmd.CommandPath()+" takes the ID that `start` printed")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return a.updateDeployment(cmd, args[0], change) },
	}
	flags = update.Flags()
	flags.StringVar(&change.State, "state", "", "How it ended: live, failed or rolled-back")
	flags.StringVar(&change.Step, "step", "", "The step that starts now")
	flags.StringVar(&change.URL, "url", "", "Where people can try it once it is live (https)")

	return a.group("deployment", "Show a deployment in a room while it runs", start, update)
}

func (a *arenaRooms) startDeployment(cmd *cobra.Command, deployment arena.Deployment) error {
	for _, required := range []struct{ flag, value string }{
		{"title", deployment.Title}, {"to", deployment.Environment}, {"version", deployment.Version},
	} {
		if strings.TrimSpace(required.value) == "" {
			return exit.New(exit.Usage, "--"+required.flag+" is required")
		}
	}

	var started arena.StartedDeployment

	if err := a.call(cmd, func(client arena.Client, minted *gateway.Minted) (err error) {
		started, err = client.StartDeployment(cmd.Context(), minted.Access.Token, deployment)

		return err
	}); err != nil {
		return err
	}

	if a.json {
		return printJSON(cmd, started)
	}

	// The ID alone, so that a script can keep it.
	_, err := fmt.Fprintln(cmd.OutOrStdout(), gateway.Clean(started.ID, maxText))

	return err
}

func (a *arenaRooms) updateDeployment(cmd *cobra.Command, id string, change arena.DeploymentChange) error {
	switch change.State {
	case "", "live", "failed":
	case "rolled-back":
		change.State = "rolled_back"
	default:
		return exit.New(exit.Usage, "--state must be live, failed or rolled-back")
	}

	if change == (arena.DeploymentChange{}) {
		return exit.New(exit.Usage, "say what changed, with --step, --state or --url")
	}

	if err := a.call(cmd, func(client arena.Client, minted *gateway.Minted) error {
		return client.ChangeDeployment(cmd.Context(), minted.Access.Token, id, change)
	}); err != nil {
		return err
	}

	if a.json {
		return printJSON(cmd, map[string]bool{"ok": true})
	}

	_, err := fmt.Fprintln(cmd.OutOrStdout(), "The card is up to date.")

	return err
}
