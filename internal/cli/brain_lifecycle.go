package cli

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brainLifecycle struct {
	action, target, match string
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
	cmd.Flags().StringVar(&options.match, "if-match", "", "The ETag or head of the revision you were shown "+
		"(from hep brain show); required without a terminal, where hep otherwise shows the revision and asks")

	switch action {
	case "retire":
		cmd.Long = short + ". Use the Brain console to withdraw or restore shared guidance."
	case "restore":
		cmd.Long = short + ". A restore that needs approval returns its proposal ID and exits 7. " +
			"Use the Brain console to withdraw or restore shared guidance."
	}

	return cmd
}

func (c *brainCommands) runLifecycle(cmd *cobra.Command, request brainLifecycle) error {
	stated := cmd.Flags().Changed("if-match")
	if stated {
		tag, ok := brainclient.QuotedETag(request.match)
		if !ok {
			return errBrainIfMatch
		}

		request.match = tag
	}

	if request.action == "retire" && !strings.HasPrefix(request.target, "/me/") &&
		!strings.HasPrefix(request.target, "/people/") {
		return exit.New(exit.Usage, "retire takes a personal path; use the Brain console to withdraw shared guidance")
	}

	byID := brainclient.ValidID(request.target)
	if request.action == "restore" && !byID {
		return exit.New(exit.Usage, "provide the retired item's stable ID, not its vault path")
	}

	if request.action == "retire" || !byID {
		if !brainclient.ValidPath(request.target) {
			return exit.New(exit.Usage, "provide an absolute Brain vault path")
		}

		if !brainclient.ValidVaultPath(request.target) {
			return errBrainVaultPath
		}
	}

	// Never act on whatever is current: a script states the revision, and a
	// person is shown it first.
	if !stated && !c.interactive() {
		return exit.New(exit.Usage, request.action+" changes exactly the revision you were shown; pass --if-match "+
			"with the ETag from `hep brain show "+request.target+"`")
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	shown := request.target

	if !stated || (!byID && request.action != "retire") {
		current, err := run.readLifecycleTarget(cmd, request.target, byID)
		if err != nil {
			return err
		}

		switch {
		case stated && current.etag != request.match:
			return errBrainTagDiffers(request.target)
		case request.action == "restore" && current.State != "retired" && current.State != "suspended":
			// Brain restores only these; asking would only lead to a refusal.
			return exit.New(exit.Conflict, request.target+" is "+terminalText(current.State)+": restore brings "+
				"back a retired entry or a suspended rule. Nothing changed.")
		case !stated:
			if err := c.confirmLifecycle(cmd, request.action, current); err != nil {
				return err
			}

			request.match = current.etag
		}

		if request.action != "retire" {
			request.target = current.ID
		}
	}

	ctx := cmd.Context()

	receipt, err := brainBearerRequest(ctx, run, func(token string) (brainclient.Receipt, error) {
		return run.client.Revise(ctx, token, request.action, request.target, request.match)
	})
	if proposal, ok := errors.AsType[*brainclient.ProposalReceipt](err); ok {
		return printBrainProposalReceipt(cmd, proposal)
	}

	if err != nil {
		return brainChangeError(err, run.profile.Name, brainChange{action: request.action, target: shown, tagged: true})
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, receipt)
	}

	if request.action == "confirm" {
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Confirmed Brain item %s at revision %s.\n", receipt.ID,
			receipt.ETag)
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

// brainLifecycleTarget is the entry a lifecycle change was shown.
type brainLifecycleTarget struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Path     string `json:"path"`
	State    string `json:"state"`
	Revision int64  `json:"revision"`
	Head     string `json:"head"`
	Body     string `json:"rendered_body"`
	etag     string
}

// brainPromptLines is how much of an entry's text a lifecycle prompt shows.
const brainPromptLines = 8

func (r *brainRun) readLifecycleTarget(cmd *cobra.Command, target string, byID bool) (brainLifecycleTarget, error) {
	var item brainLifecycleTarget

	path := "/v1/vault" + target
	if byID {
		path = "/v1/items/" + target
	}

	current, err := r.jsonRequest(cmd.Context(), http.MethodGet, path, nil)
	if err != nil {
		return item, err
	}

	if sonic.Unmarshal(current.Body, &item) != nil || !brainclient.ValidID(item.ID) ||
		!brainclient.SameETag(current.ETag, item.Head) || (byID && !strings.EqualFold(target, item.ID)) {
		return item, brainclient.ErrResponse
	}

	item.etag = current.ETag

	return item, nil
}

var brainLifecycleEffects = map[string]string{
	"retire":  "Retiring takes it out of your personal memory; `hep brain restore` brings it back by ID.",
	"confirm": "Confirming records that this revision is still true.",
	"restore": "Restoring brings this retired item back; a restore that needs approval becomes a proposal.",
}

// brainRestoreSuspended is what restoring a suspended rule does.
const brainRestoreSuspended = "Restoring asks a maintainer to put this suspended rule back in force; it " +
	"becomes a proposal until they do."

// confirmLifecycle shows the person the revision the change will name and
// asks; no is the default.
func (c *brainCommands) confirmLifecycle(cmd *cobra.Command, action string, item brainLifecycleTarget) error {
	w := cmd.ErrOrStderr()

	title := item.Title
	if title == "" {
		title = item.Path
	}

	revision := ""
	if item.Revision > 0 {
		revision = fmt.Sprintf(" · revision %d", item.Revision)
	}

	fmt.Fprintf(w, "%s\n  %s\n  ID %s · %s%s · ETag %s\n\n", terminalText(title), terminalText(item.Path), item.ID,
		terminalText(item.State), revision, item.etag)

	// The text the change is about: a confirmation records it is still true.
	lines := strings.Split(strings.TrimSpace(item.Body), "\n")
	for _, line := range lines[:min(len(lines), brainPromptLines)] {
		fmt.Fprintf(w, "    %s\n", terminalText(line))
	}

	more := ""
	if len(lines) > brainPromptLines {
		more = fmt.Sprintf("%d more lines; ", len(lines)-brainPromptLines)
	}

	effect := brainLifecycleEffects[action]
	if action == "restore" && item.State == "suspended" {
		effect = brainRestoreSuspended
	}

	fmt.Fprintf(w, "\n  (%sfull text: %s)\n%s\n", more, commandHint(cmd, "hep brain show "+item.ID), effect)

	yes, err := c.env.confirm(cmd.Context(), w, strings.ToUpper(action[:1])+action[1:]+" this revision?")
	if err != nil {
		return err
	}

	if !yes {
		return exit.New(exit.OK, "cancelled; nothing changed")
	}

	return nil
}
