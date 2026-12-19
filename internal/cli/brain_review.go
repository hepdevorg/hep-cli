package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (c *brainCommands) proposals() *cobra.Command {
	var action string

	group := brainGroup("proposals", "Inspect Brain proposal history, comment or withdraw; review in the console")
	group.Args = noArgs
	list := &cobra.Command{
		Use: "list", Short: "List visible proposals", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := "/v1/proposals"

			switch action {
			case "":
			case "create", "update", "delete":
				path += "?action=" + action
			default:
				return exit.New(exit.Usage, "use --action create, update or delete")
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			entries, err := brainPages(cmd, run, path, "proposals")
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, map[string][]json.RawMessage{"proposals": entries})
			}

			for _, entry := range entries {
				if err := printBrainProposal(cmd, entry); err != nil {
					return err
				}
			}

			return nil
		},
	}
	list.Flags().StringVar(&action, "action", "", "Filter by create, update or delete")
	group.AddCommand(list)

	for _, operation := range []struct{ name, help string }{
		{"show", "Show the proposal, evidence and review history"},
		{"comment", "Comment on a pending proposal using --stdin"},
		{"withdraw", "Withdraw your proposal"},
	} {
		var stdin bool

		command := &cobra.Command{
			Use: operation.name + " <id>", Short: operation.help, Args: brainArgs(1, 1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return c.proposal(cmd, operation.name, args[0], stdin)
			},
		}
		if operation.name == "comment" {
			command.Flags().BoolVar(&stdin, "stdin", false, "Read a plain-text comment from stdin (8192 UTF-8 bytes)")
		}

		group.AddCommand(command)
	}

	return group
}

var brainGroupJSON = sonic.Config{DisallowUnknownFields: true, ValidateString: true}.Froze()
	if brainGroupJSON.Unmarshal(body, &group) != nil || strings.TrimSpace(group.Title) == "" ||
func (c *brainCommands) proposalComment() (string, error) {
	const maxComment = 8192

	if c.env.Terminal != nil && c.env.Terminal(c.env.Stdin) {
		return "", exit.New(exit.Usage, "pipe a Brain comment or redirect a file to stdin")
	}

	data, err := io.ReadAll(io.LimitReader(c.env.input(), maxComment+3))
	if err != nil || len(data) > maxComment+2 || !utf8.Valid(data) {
		return "", exit.New(exit.Usage, "provide a readable Brain comment of at most 8192 UTF-8 bytes")
	}

	comment := strings.TrimSpace(string(data))
	if comment == "" || len(comment) > maxComment {
		return "", exit.New(exit.Usage, "provide a non-empty Brain comment of at most 8192 UTF-8 bytes")
	}

	return comment, nil
}

func (c *brainCommands) proposal(cmd *cobra.Command, operation, id string, stdin bool) error {
	if !brainclient.ValidID(id) {
		return exit.New(exit.Usage, "provide a Brain proposal UUID")
	}

	var body []byte

	if operation == "comment" {
		if !stdin {
			return exit.New(exit.Usage, "provide a Brain comment using --stdin")
		}

		comment, err := c.proposalComment()
		if err != nil {
			return err
		}

		body, err = sonic.Marshal(struct {
			Comment string `json:"comment"`
		}{comment})
		if err != nil {
			return err
		}
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	method, path := http.MethodGet, "/v1/proposals/"+id
	if operation != "show" {
		method, path = http.MethodPost, path+":"+operation
	}

	response, err := run.jsonRequest(cmd, method, path, body)
	if err != nil {
		return err
	}

	if operation == "show" {
		return printJSON(cmd, response.Body)
	}

	return printBrainProposal(cmd, response.Body)
}

type brainProposalSummary struct {
	ID               string `json:"id"`
	ScopeID          string `json:"scope_id,omitempty"`
	Title            string `json:"title,omitempty"`
	Path             string `json:"path,omitempty"`
	Action           string `json:"action"`
	GroupSize        int    `json:"group_size,omitempty"`
	State            string `json:"state"`
	ChangesRequested int    `json:"changes_requested"`
}

func printBrainProposal(cmd *cobra.Command, data json.RawMessage) error {
	var proposal brainProposalSummary
	if sonic.Unmarshal(data, &proposal) != nil || !brainclient.ValidID(proposal.ID) || proposal.State == "" {
		return brainclient.ErrResponse
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, proposal)
	}

	action := terminalText(proposal.Action)
	if proposal.GroupSize >= 2 {
		action = fmt.Sprintf("group (%d changes)", proposal.GroupSize)
	}

	label := "changes requested"
	if proposal.ChangesRequested == 1 {
		label = "change requested"
	}

	_, err := fmt.Fprintf(
		cmd.OutOrStdout(),
		"%s  %s  %s  %s (%d %s)\n",
		proposal.ID,
		action,
		terminalText(first(strings.TrimSpace(proposal.Title), proposal.Path)),
		terminalText(proposal.State),
		proposal.ChangesRequested,
		label,
	)

	return err
}

var brainStrictJSON = sonic.Config{DisallowUnknownFields: true, ValidateString: true}.Froze()

func (c *brainCommands) readBrainJSON() ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(c.env.input(), brainclient.MaxDocument+1))
	if err != nil || len(body) > brainclient.MaxDocument || !utf8.Valid(body) {
		return nil, exit.New(exit.Usage, "provide a readable UTF-8 Brain JSON request of at most 1 MiB")
	}

	return body, nil
}

func (c *brainCommands) api() *cobra.Command {
	var stdin bool

	cmd := &cobra.Command{
		Use: "api <method> </v1/path>", Short: "Call a known Brain JSON endpoint using the current Brain credential",
		Args: brainArgs(2, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			method, path := strings.ToUpper(args[0]), args[1]

			endpoint, ok := brainclient.ParseEndpoint(method, path)
			if !ok {
				return exit.New(exit.Usage, "provide a supported Brain API method and /v1 path")
			}

			if endpoint.NeedsBody() && !stdin {
				return exit.New(exit.Usage, "provide a JSON request body using --stdin")
			}

			if stdin && !endpoint.NeedsBody() {
				return exit.New(exit.Usage, "this operation does not accept a JSON request body")
			}

			var body []byte

			if stdin {
				var err error

				body, err = c.readBrainJSON()
				if err != nil {
					return err
				}

				object, err := brainObject(body)
				if err != nil {
					return exit.New(exit.Usage, "provide a JSON object on stdin")
				}

				for field := range object {
					switch strings.ToLower(field) {
					case "workspace", "workspace_id", "workspaceid":
						return exit.New(exit.Usage, "Brain determines the workspace from the credential")
					}
				}
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			ctx := cmd.Context()

			result, err := brainRequest(ctx, run, func(token string) (brainclient.JSONResult, error) {
				return run.client.JSON(ctx, token, endpoint, body)
			})
			if err != nil {
				return err
			}

			if len(result.Body) == 0 {
				if !jsonOutput(cmd) {
					return nil
				}

				return printJSON(cmd, struct {
					Status int `json:"status"`
				}{http.StatusNoContent})
			}

			return printJSON(cmd, result.Body)
		},
	}
	cmd.Flags().BoolVar(&stdin, "stdin", false, "Read a JSON request object from stdin")

	return cmd
}
