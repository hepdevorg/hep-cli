package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/brainclient"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (c *brainCommands) proposals() *cobra.Command {
	group := brainGroup("proposals", "Inspect and review Brain proposals")
	group.AddCommand(&cobra.Command{
		Use: "list", Short: "List visible proposals", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			entries, err := brainPages(cmd, run, "/v1/proposals", "proposals")
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, map[string][]json.RawMessage{"proposals": entries})
			}

			for _, entry := range entries {
				if err := printBrainProposal(cmd.OutOrStdout(), entry); err != nil {
					return err
				}
			}

			return nil
		},
	})

	for _, operation := range []struct{ name, help string }{
		{"show", "Show the proposal and its evidence"},
		{"approve", "Approve a proposal with a fresh person sign-in"},
		{"reject", "Reject a proposal with a fresh person sign-in"},
		{"withdraw", "Withdraw your proposal with a fresh person sign-in"},
	} {
		group.AddCommand(&cobra.Command{
			Use: operation.name + " <id>", Short: operation.help, Args: brainArgs(1, 1),
			RunE: func(cmd *cobra.Command, args []string) error {
				return c.proposal(cmd, operation.name, args[0])
			},
		})
	}

	return group
}

func (c *brainCommands) proposal(cmd *cobra.Command, operation, id string) error {
	if !brainclient.ValidID(id) {
		return exit.New(exit.Usage, "provide a Brain proposal UUID")
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	method, path := http.MethodGet, "/v1/proposals/"+id
	if operation != "show" {
		method, path = http.MethodPost, path+":"+operation
	}

	response, err := run.jsonRequest(cmd, method, path, nil)
	if err != nil {
		return err
	}

	if jsonOutput(cmd) || operation == "show" {
		return printJSON(cmd, response.Body)
	}

	return printBrainProposal(cmd.OutOrStdout(), response.Body)
}

func printBrainProposal(out io.Writer, data json.RawMessage) error {
	var proposal struct {
		ID        string `json:"id"`
		Action    string `json:"action"`
		State     string `json:"state"`
		Approvals int    `json:"approvals"`
		Required  int    `json:"required"`
	}
	if sonic.Unmarshal(data, &proposal) != nil || !brainclient.ValidID(proposal.ID) || proposal.State == "" {
		return brainclient.ErrResponse
	}

	_, err := fmt.Fprintf(out, "%s  %s  %s (%d/%d approvals)\n", proposal.ID, terminalText(proposal.Action),
		terminalText(proposal.State), proposal.Approvals, proposal.Required)

	return err
}

type brainPolicyRow struct {
	Level  string `json:"level"`
	Create int    `json:"create"`
	Update int    `json:"update"`
	Delete int    `json:"delete"`
}

func (r *brainRun) policyRows(cmd *cobra.Command) ([]brainPolicyRow, error) {
	result, err := r.jsonRequest(cmd, http.MethodGet, "/v1/approval-policy", nil)
	if err != nil {
		return nil, err
	}

	var rows []brainPolicyRow
	if sonic.Unmarshal(result.Body, &rows) != nil || rows == nil {
		return nil, brainclient.ErrResponse
	}

	return rows, nil
}

func (c *brainCommands) policy() *cobra.Command {
	group := brainGroup("policy", "Inspect and configure Brain approval counts")
	group.AddCommand(
		&cobra.Command{
			Use: "show", Short: "Show workspace approval counts", Args: noArgs,
			RunE: c.showPolicy,
		},
		&cobra.Command{
			Use:   "set <level> <action> <count>",
			Short: "Set a workspace approval count or replace a scope's overrides",
			Long: "Set a workspace approval count with `hep brain policy set <level> <action> <count>`.\n" +
				"Replace all scope overrides with `hep brain policy set <scope-path> <create> <update> <delete>`. " +
				"Use 'inherit' for a scope count that should follow the workspace level.",
			Args: brainArgs(3, 4), RunE: c.setPolicy,
		},
	)

	return group
}

func (c *brainCommands) showPolicy(cmd *cobra.Command, _ []string) error {
	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	rows, err := run.policyRows(cmd)
	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, rows)
	}

	for _, row := range rows {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s  create=%d  update=%d  delete=%d\n",
			terminalText(row.Level), row.Create, row.Update, row.Delete); err != nil {
			return err
		}
	}

	return nil
}

func (c *brainCommands) setPolicy(cmd *cobra.Command, args []string) error {
	var (
		body []byte
		err  error
		run  *brainRun
	)

	if len(args) == 4 {
		body, err = brainScopePolicy(args)
	} else {
		run, body, err = c.brainLevelPolicy(cmd, args)
	}

	if err != nil {
		return err
	}

	if run == nil {
		run, err = c.run(cmd)
		if err != nil {
			return err
		}
	}

	if _, err := run.jsonRequest(cmd, http.MethodPut, "/v1/approval-policy", body); err != nil {
		return err
	}

	return printBrainChange(cmd, true, "Brain approval policy saved.", "")
}

func brainScopePolicy(args []string) ([]byte, error) {
	if !brainclient.ValidScope(args[0]) || args[0] == "/me" || strings.HasPrefix(args[0], "/people/") {
		return nil, exit.New(exit.Usage, "provide a shared Brain scope path for approval overrides")
	}

	var input struct {
		Scope  string `json:"scope"`
		Create *int   `json:"create"`
		Update *int   `json:"update"`
		Delete *int   `json:"delete"`
	}

	input.Scope = args[0]
	for i, field := range []**int{&input.Create, &input.Update, &input.Delete} {
		if args[i+1] == "inherit" {
			continue
		}

		count, err := brainPolicyCount(args[i+1])
		if err != nil {
			return nil, err
		}

		*field = &count
	}

	return sonic.Marshal(input)
}

func brainPolicyCount(value string) (int, error) {
	count, err := strconv.Atoi(value)
	if err != nil || count < 0 {
		return 0, exit.New(exit.Usage, "approval counts must be nonnegative integers")
	}

	return count, nil
}

func (c *brainCommands) brainLevelPolicy(cmd *cobra.Command, args []string) (*brainRun, []byte, error) {
	level, action := args[0], args[1]
	switch level {
	case "company", "division", "team", "project", "repository", "person":
	default:
		return nil, nil, exit.New(
			exit.Usage,
			"provide a Brain scope level: company, division, team, project, repository or person",
		)
	}

	if action != "create" && action != "update" && action != "delete" {
		return nil, nil, exit.New(exit.Usage, "approval action must be create, update or delete")
	}

	count, err := brainPolicyCount(args[2])
	if err != nil {
		return nil, nil, err
	}

	run, err := c.run(cmd)
	if err != nil {
		return nil, nil, err
	}

	rows, err := run.policyRows(cmd)
	if err != nil {
		return nil, nil, err
	}

	for _, row := range rows {
		if row.Level != level {
			continue
		}

		switch action {
		case "create":
			row.Create = count
		case "update":
			row.Update = count
		case "delete":
			row.Delete = count
		}

		body, err := sonic.Marshal(row)

		return run, body, err
	}

	return nil, nil, brainclient.ErrResponse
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

			if endpoint.NeedsBody() != stdin {
				return exit.New(exit.Usage, "use --stdin only for operations requiring a JSON request body")
			}

			var body []byte

			if stdin {
				var err error

				body, err = io.ReadAll(io.LimitReader(c.env.input(), brainclient.MaxDocument+1))
				if err != nil || len(body) > brainclient.MaxDocument {
					return exit.New(exit.Usage, "provide a readable Brain JSON request of at most 1 MiB")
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
