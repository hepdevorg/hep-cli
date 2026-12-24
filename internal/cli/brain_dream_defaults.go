package cli

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// dreamDefaults is Brain's answer to dream-defaults (brains#101).
type dreamDefaults struct {
	Level      string `json:"level"`
	Version    *int64 `json:"version"`
	CanChange  bool   `json:"can_change"`
	LastModels []struct {
		ConnectionID string `json:"connection_id"`
		Model        string `json:"model"`
		UsedAt       string `json:"used_at"`
	} `json:"last_models"`
}

// dreamDefaultsCommand is `hep brain dream-defaults`: read or change the
// workspace's usual coverage level, which only preselects one.
func (c *brainCommands) dreamDefaultsCommand() *cobra.Command {
	var level string

	cmd := &cobra.Command{
		Use:   "dream-defaults [--level LEVEL]",
		Short: "Read or change the workspace's usual coverage level for dream runs",
		Long: "Read the workspace's usual coverage level and the model you last used on each of your connections. " +
			"Workspace owners and admins change the level with --level. It only preselects a level: it starts " +
			"nothing, and every run still asks. Needs your own sign-in. --json prints Brain's answer.",
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			change := cmd.Flags().Changed("level")
			if change && !validDreamLevel(level) {
				return exit.New(exit.Usage, "--level must be minimum, low, medium, high or maximum")
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			raw, now, err := postDreamDefaults(cmd, run, []byte(`{}`))
			if err != nil {
				return err
			}

			if !change {
				if jsonOutput(cmd) {
					return printJSON(cmd, raw)
				}

				return printDreamDefaults(cmd, now)
			}

			if !now.CanChange {
				return exit.New(exit.Auth, "Only workspace owners and admins can change the usual coverage level.")
			}

			// The version just read guards against overwriting someone
			// else's change made meanwhile.
			body, err := sonic.Marshal(struct {
				Level           string `json:"level"`
				ExpectedVersion int64  `json:"expected_version"`
			}{level, *now.Version})
			if err != nil {
				return err
			}

			raw, changed, err := postDreamDefaults(cmd, run, body)
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, raw)
			}

			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Usual coverage level: %s, was %s. It only preselects a level; "+
				"it starts nothing.\n", terminalText(changed.Level), terminalText(now.Level))

			return err
		},
	}
	cmd.Flags().StringVar(&level, "level", "", "Change it: minimum, low, medium, high or maximum")

	return cmd
}

func postDreamDefaults(cmd *cobra.Command, run *brainRun, body []byte) ([]byte, *dreamDefaults, error) {
	res, err := run.jsonExchange(cmd.Context(), http.MethodPost, "/v1/dream-defaults", body)

	problem, refused := errors.AsType[*brainclient.Problem](err)

	switch {
	case err == nil:
	case refused && problem.Status == http.StatusNotFound:
		return nil, nil, exit.New(exit.Blocked, "This hepos Brain has no usual coverage level yet.")
	case refused && problem.Code == "pilot_stopped":
		return nil, nil, exit.New(exit.Blocked, "hepos Brain is stopped, so it can't read or change the usual "+
			"coverage level now. Try again later.")
	case refused && problem.Code == "dream_conflict":
		return nil, nil, exit.New(exit.Conflict, "Someone changed the usual coverage level meanwhile, and "+
			"nothing was changed. Read it again with `hep brain dream-defaults`.")
	case refused && problem.Status == http.StatusForbidden && problem.Code != "person_token_required":
		return nil, nil, exit.New(exit.Auth, "Only workspace owners and admins can change the usual coverage "+
			"level.")
	default:
		return nil, nil, dreamReadError(err, run)
	}

	var defaults dreamDefaults
	if sonic.Unmarshal(res.Body, &defaults) != nil || !validDreamLevel(defaults.Level) || defaults.Version == nil ||
		defaults.LastModels == nil {
		return nil, nil, brainclient.ErrResponse
	}

	return res.Body, &defaults, nil
}

func printDreamDefaults(cmd *cobra.Command, defaults *dreamDefaults) error {
	w := cmd.OutOrStdout()

	chosen := "nobody has chosen one yet"
	if *defaults.Version > 0 {
		chosen = fmt.Sprintf("version %d", *defaults.Version)
	}

	fmt.Fprintf(w, "Usual coverage level: %s (%s). It only preselects a level; it starts nothing.\n",
		terminalText(defaults.Level), chosen)

	if defaults.CanChange {
		fmt.Fprintln(w, "You can change it with `"+commandHint(cmd, "hep brain dream-defaults --level LEVEL")+"`.")
	} else {
		fmt.Fprintln(w, "Workspace owners and admins can change it.")
	}

	if len(defaults.LastModels) > 0 {
		fmt.Fprintln(w, "\nThe model you last used on each connection (only you see these):")
	}

	for _, last := range defaults.LastModels {
		fmt.Fprintf(w, "  %s  %s  %s\n", terminalText(last.ConnectionID), terminalText(last.Model),
			dreamStarted(last.UsedAt))
	}

	return nil
}
