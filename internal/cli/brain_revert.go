package cli

import (
	"encoding/json"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brainRevertSelector struct {
	SessionID  string `json:"session_id,omitempty"`
	Person     string `json:"person,omitempty"`
	DreamRunID string `json:"dream_run_id,omitempty"`
	Since      string `json:"since,omitempty"`
	Until      string `json:"until,omitempty"`
}

func (selector *brainRevertSelector) valid() bool {
	selected := 0

	for _, id := range []string{selector.SessionID, selector.Person, selector.DreamRunID} {
		if id == "" {
			continue
		}

		if !brainclient.ValidID(id) {
			return false
		}

		selected++
	}

	if selector.Since != "" || selector.Until != "" {
		start, startErr := time.Parse(time.RFC3339, selector.Since)
		end, endErr := time.Parse(time.RFC3339, selector.Until)

		return selected == 0 && startErr == nil && endErr == nil && start.Before(end)
	}

	return selected == 1
}

func (c *brainCommands) revertPreview() *cobra.Command {
	var (
		input brainRevertSelector
		stdin bool
	)

	cmd := &cobra.Command{
		Use: "revert-preview", Short: "Inspect a possible Brain revert without applying it", Args: noArgs,
		Long: "Use a live maintainer sign-in. Choose one selector to inspect changes, dependencies, exports, " +
			"attestations, findings and conflicts as JSON. Only the Brain console can confirm a revert.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			request := input

			if stdin {
				for _, flag := range []string{"session-id", "person", "dream-run-id", "since", "until"} {
					if cmd.Flags().Changed(flag) {
						return exit.New(exit.Usage, "use --stdin or revert selectors, not both")
					}
				}

				body, err := c.memoryInput(stdin)
				if err != nil {
					return err
				}

				if brainStrictJSON.Unmarshal(body, &request) != nil {
					return exit.New(exit.Usage, "provide a JSON object with one revert selector")
				}
			}

			if !request.valid() {
				return exit.New(exit.Usage, "choose one session, person or dream run UUID, or an RFC3339 range")
			}

			body, err := sonic.Marshal(request)
			if err != nil {
				return err
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			data, err := run.postMemory(cmd, "revert-preview", body)
			if err != nil {
				return err
			}

			var preview struct {
				ID string `json:"preview_id"`
			}
			if sonic.Unmarshal(data, &preview) != nil || preview.ID == "" {
				return brainclient.ErrResponse
			}

			return printJSON(cmd, json.RawMessage(data))
		},
	}
	flags := cmd.Flags()
	flags.BoolVar(&stdin, "stdin", false, "Read the selector as one JSON object from stdin")
	flags.StringVar(&input.SessionID, "session-id", "", "Declared session UUID")
	flags.StringVar(&input.Person, "person", "", "Person UUID")
	flags.StringVar(&input.DreamRunID, "dream-run-id", "", "Dream run UUID")
	flags.StringVar(&input.Since, "since", "", "Start of the time range (RFC3339)")
	flags.StringVar(&input.Until, "until", "", "End of the time range (RFC3339)")

	return cmd
}
