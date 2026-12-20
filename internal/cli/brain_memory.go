package cli

import (
	"bufio"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brainSession struct {
	SessionID string `json:"session_id"`
	Harness   string `json:"harness"`
	Model     string `json:"model"`
}

func (s *brainSession) valid() bool {
	return brainclient.ValidID(s.SessionID) && strings.TrimSpace(s.Harness) != "" && len(s.Harness) <= 128 &&
		strings.TrimSpace(s.Model) != "" && len(s.Model) <= 128
}

func (c *brainCommands) memory(name, short string) *cobra.Command {
	var (
		stdin, compare bool
		path           string
	)

	cmd := &cobra.Command{
		Use: name + " --stdin", Short: short, Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, err := c.memoryInput(stdin)
			if err != nil {
				return err
			}

			switch name {
			case "compare":
				return c.compareDraft(cmd, path, body)
			case "capture":
				return c.captureDraft(cmd, body, compare)
			default:
				return c.submitEvidence(cmd, body)
			}
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read one JSON request from a pipe or file (1 MiB maximum)")

	switch name {
	case "compare":
		cmd.Long = short + ". Send path and document as JSON, or use --path with raw Markdown on stdin. " +
			"Use --json to keep the comparison proof for capture."
		cmd.Flags().StringVar(&path, "path", "", "Shared vault item path when stdin contains Markdown instead of JSON")
	case "capture":
		cmd.Long = short + ". Send path, document, operation_id, session_id, harness and model as JSON. " +
			"Include a shareable person_statement for decisions. Without a comparison or --compare, the draft " +
			"stays isolated. On conflict, keep the draft and operation ID and classify any new or changed matches."
		cmd.Flags().BoolVar(&compare, "compare", false, "Compare first without a proof; never guess relationships")
	default:
		cmd.Long = short + ". Send item_id, revision, session_id, harness, model and evidence as JSON. " +
			"Use short evidence references, not secrets or raw logs."
	}

	return cmd
}

func (c *brainCommands) memoryInput(stdin bool) ([]byte, error) {
	if !stdin || (c.env.Terminal != nil && c.env.Terminal(c.env.Stdin)) {
		return nil, exit.New(exit.Usage, "pipe a Brain request using --stdin")
	}

	return c.readBrainJSON()
}

var errBrainComparison = exit.New(exit.Conflict, "Brain refused the capture; compare again with the original draft")

func (r *brainRun) postMemory(cmd *cobra.Command, name string, body []byte) ([]byte, error) {
	if len(body) > brainclient.MaxDocument {
		return nil, exit.New(exit.Usage, "the complete Brain JSON request must fit in 1 MiB")
	}

	result, err := r.jsonExchange(cmd, http.MethodPost, "/v1/"+name, body)
	if problem, ok := errors.AsType[*brainclient.Problem](err); ok {
		switch {
		case problem.Status == http.StatusConflict && problem.Code == "stale_comparison" && name == "capture":
			return nil, errBrainComparison
		case problem.Status == http.StatusBadRequest ||
			(problem.Status == http.StatusUnprocessableEntity && problem.Code != "idempotency_key_reused"):
			return nil, exit.New(exit.Usage, "Brain refused the "+name+" request; check the request fields")
		}
	}

	return result.Body, brainError(err, r.profile.Name)
}

type brainActivity struct {
	Since  string `json:"since,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

func (c *brainCommands) activity() *cobra.Command {
	var (
		input brainActivity
		stdin bool
	)

	cmd := &cobra.Command{
		Use: "activity", Short: "Show one page of changes to Brain entries you authored or evaluated", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			request := input

			if stdin {
				flags := cmd.Flags()
				if flags.Changed("since") || flags.Changed("limit") || flags.Changed("cursor") {
					return exit.New(exit.Usage, "use --stdin or activity filters, not both")
				}

				body, err := c.memoryInput(stdin)
				if err != nil {
					return err
				}

				payload := &request
				if brainStrictJSON.Unmarshal(body, &payload) != nil || payload == nil {
					return exit.New(exit.Usage, "provide an activity object with optional since, cursor and limit")
				}
			}

			return c.readActivity(cmd, request)
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read the activity filters as one JSON object from stdin")
	cmd.Flags().StringVar(&input.Since, "since", "", "Show events since an RFC3339 instant")
	cmd.Flags().StringVar(&input.Cursor, "cursor", "", "Continue the same activity window from this cursor")
	cmd.Flags().IntVar(&input.Limit, "limit", 50, "Maximum events per page (1–100)")

	return cmd
}

func (c *brainCommands) readActivity(cmd *cobra.Command, request brainActivity) error {
	if request.Limit < 1 || request.Limit > 100 {
		return exit.New(exit.Usage, "activity limit must be between 1 and 100")
	}

	if request.Since != "" || cmd.Flags().Changed("since") {
		if _, err := time.Parse(time.RFC3339, request.Since); err != nil {
			return exit.New(exit.Usage, "activity since must be an RFC3339 instant")
		}
	}

	body, err := sonic.Marshal(request)
	if err != nil {
		return err
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	data, err := run.postMemory(cmd, "activity", body)
	if err != nil {
		return err
	}

	var page struct {
		Items []struct {
			ID       string `json:"id"`
			ItemID   string `json:"item_id"`
			Revision int64  `json:"revision"`
			Event    string `json:"event"`
			At       string `json:"at"`
		} `json:"items"`
		Next string `json:"next_cursor,omitempty"`
	}
	if sonic.Unmarshal(data, &page) != nil || page.Items == nil {
		return brainclient.ErrResponse
	}

	for _, item := range page.Items {
		if _, err := time.Parse(time.RFC3339, item.At); err != nil || !brainclient.ValidID(item.ID) ||
			!brainclient.ValidID(item.ItemID) || item.Revision < 1 || item.Event == "" {
			return brainclient.ErrResponse
		}
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, page)
	}

	out := bufio.NewWriter(cmd.OutOrStdout())

	for _, item := range page.Items {
		fmt.Fprintf(out, "%s  %s  %s  revision %d  event %s\n", item.At, terminalText(item.Event),
			item.ItemID, item.Revision, item.ID)
	}

	if page.Next != "" {
		fmt.Fprintf(out, "Next cursor: %s\n", terminalText(page.Next))
	}

	return out.Flush()
}
