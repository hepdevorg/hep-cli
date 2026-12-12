package cli

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/brainclient"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brainLifecycle struct {
	action, target, match, to string
	keepLocal                 bool
}

func (c *brainCommands) lifecycle(action, short string) *cobra.Command {
	options := brainLifecycle{action: action}

	use := action + " <path-or-id>"
	switch action {
	case "retire":
		use = "retire <path>"
	case "restore":
		use = "restore <id>"
	}

	cmd := &cobra.Command{
		Use: use, Short: short, Args: brainArgs(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := options
			request.target = args[0]

			return c.runLifecycle(cmd, request)
		},
	}
	cmd.Flags().
		StringVar(&options.match, "if-match", "", `Require this quoted ETag (for example '"3"'); defaults to the current revision`)

	if action == "promote" {
		cmd.Flags().StringVar(&options.to, "to", "", "Destination Brain scope root")
		cmd.Flags().BoolVar(&options.keepLocal, "keep-local", false, "Keep the source after the promotion is approved")
	}

	if action == "restore" {
		cmd.Long = "Restore a retired item by stable ID and revision. Retired paths are no longer readable; use the ID from the retire receipt or proposal."
	}

	return cmd
}

func (c *brainCommands) runLifecycle(cmd *cobra.Command, request brainLifecycle) error {
	if cmd.Flags().Changed("if-match") && !brainRevision.MatchString(request.match) {
		return exit.New(exit.Usage, `--if-match must be a quoted Brain revision ETag, such as '"3"'`)
	}

	if request.action == "promote" && !brainclient.ValidScope(request.to) {
		return exit.New(exit.Usage, "--to must name a Brain scope root, such as /teams/payments")
	}

	byID := brainclient.ValidID(request.target)
	if request.action == "restore" && !byID {
		return exit.New(exit.Usage, "provide the retired item's stable ID, not its vault path")
	}

	if request.action == "retire" || !byID {
		if !brainclient.ValidPath(request.target) {
			return exit.New(exit.Usage, "provide an absolute Brain vault path")
		}
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	if request.match == "" || (!byID && request.action != "retire") {
		path := "/v1/vault" + request.target
		if byID {
			path = "/v1/items/" + request.target
		}

		current, err := run.jsonRequest(cmd, http.MethodGet, path, nil)
		if err != nil {
			return err
		}

		var item struct {
			ID string `json:"id"`
		}
		if sonic.Unmarshal(current.Body, &item) != nil || !brainclient.ValidID(item.ID) ||
			!brainRevision.MatchString(current.ETag) || (byID && !strings.EqualFold(request.target, item.ID)) {
			return brainclient.ErrResponse
		}

		if request.match == "" {
			request.match = current.ETag
		} else if current.ETag != request.match {
			return exit.New(exit.Conflict, "the Brain revision changed; reopen the current revision")
		}

		if request.action != "retire" {
			request.target = item.ID
		}
	}

	ctx := cmd.Context()
	receipt, err := brainRequest(ctx, run, func(token string) (brainclient.Receipt, error) {
		return run.client.Revise(
			ctx,
			token,
			request.action,
			request.target,
			request.match,
			request.to,
			request.keepLocal,
		)
	})

	var pending *brainclient.PendingWrite
	if errors.As(err, &pending) {
		if jsonOutput(cmd) {
			err = printJSON(cmd, pending)
		} else {
			_, err = fmt.Fprintf(
				cmd.OutOrStdout(),
				"Brain proposal %s (%s); no live revision written by this request.\n",
				pending.ID,
				pending.State,
			)
		}

		if err != nil {
			return err
		}

		return exit.New(exit.Waiting, "Brain returned a proposal rather than a live write")
	}

	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, receipt)
	}

	if request.action == "confirm" {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Confirmed Brain item %s at revision %s.\n", receipt.ID, receipt.ETag)
	} else {
		_, err = fmt.Fprintf(
			cmd.OutOrStdout(),
			"Brain item %s is %s at revision %d.\n",
			receipt.ID,
			terminalText(receipt.State),
			receipt.Revision,
		)
	}

	return err
}
