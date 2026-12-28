package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (c *brainCommands) proposals() *cobra.Command {
	group := brainGroup("proposals", "Comment on a Brain proposal or withdraw yours; `hep brain waiting` lists them")
	group.Args = noArgs

	for _, operation := range []struct{ name, help string }{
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

// proposalList is every proposed change the caller can see, decided ones too,
// that matches action and kind.
func (r *brainRun) proposalList(ctx context.Context, action, kind string) ([]json.RawMessage, error) {
	path := "/v1/proposals"

	switch action {
	case "":
	case "confirm":
		// Only an entry is confirmed.
		return []json.RawMessage{}, nil
	default:
		path += "?action=" + action
	}

	entries, err := brainPages(ctx, r, path, "proposals")
	if err != nil || kind == "" {
		return entries, err
	}

	// Brain filters proposals by action only.
	return slices.DeleteFunc(entries, func(entry json.RawMessage) bool {
		var proposal struct {
			Kind string `json:"kind"`
		}

		return sonic.Unmarshal(entry, &proposal) == nil && proposal.Kind != kind
	}), nil
}

// showProposal prints a proposal with its evidence and review history, as JSON.
func (c *brainCommands) showProposal(cmd *cobra.Command, id string) error {
	if !brainclient.ValidID(id) {
		return errBrainProposalID
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	response, err := run.jsonRequest(cmd.Context(), http.MethodGet, "/v1/proposals/"+id, nil)
	if exit.CodeOf(err) == exit.NotFound {
		return exit.New(exit.NotFound, "Brain has no proposed change with that ID that you can read; if it is an "+
			"entry, read it with `hep brain show "+id+"`")
	}

	if err != nil {
		return err
	}

	return printJSON(cmd, response.Body)
}

var errBrainProposalID = exit.New(exit.Usage, "provide a Brain proposal UUID")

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
		return errBrainProposalID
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

	response, err := run.jsonRequest(cmd.Context(), http.MethodPost, "/v1/proposals/"+id+":"+operation, body)
	if err != nil {
		return err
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
