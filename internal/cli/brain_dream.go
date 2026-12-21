package cli

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brainDreamRead struct {
	Scope  string `json:"scope"`
	Before string `json:"before,omitempty"`
	Limit  *int   `json:"limit,omitempty"`
}

func (c *brainCommands) dream(name, short string) *cobra.Command {
	var (
		input brainDreamRead
		stdin bool
		limit int
	)

	cmd := &cobra.Command{
		Use: name, Short: short, Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags := cmd.Flags()
			read := flags.Changed("scope") || flags.Changed("before") || flags.Changed("limit")

			if stdin == read {
				return exit.New(exit.Usage, "provide --stdin for JSON, or use --scope for a read")
			}

			if stdin {
				body, err := c.memoryInput(stdin)
				if err != nil {
					return err
				}

				return c.runDream(cmd, body)
			}

			query := input

			if flags.Changed("limit") {
				query.Limit = &limit
			}

			body, err := sonic.Marshal(query)
			if err != nil {
				return err
			}

			return c.runDream(cmd, body)
		},
	}
	flags := cmd.Flags()
	flags.BoolVar(&stdin, "stdin", false, "Read a single JSON request from stdin")

	if name == "dream-policy" || name == "dream-history" {
		flags.StringVar(&input.Scope, "scope", "", "Read a company or project scope, such as /projects/accounts")
	}

	switch name {
	case "dream-policy":
		cmd.Long = short + ". Read with --scope. To change policy, pipe JSON with scope and expected_version " +
			"(0 for a new policy) using --stdin. Use a live sign-in."
	case "dream-history":
		cmd.Long = short + ", newest first after any queued or running run. Shows who started each run, who " +
			"paid (workspace model or the initiator's own connection), the model, cap and use, the workspace " +
			"charge and the outcome. Use --json for the full answer, including suggestions and citations."

		flags.StringVar(&input.Before, "before", "", "Continue from the previous page's next run UUID")
		flags.IntVar(&limit, "limit", 0, "Maximum runs to return (1–50)")
	case "dream-review":
		cmd.Long = short + ". As owner, pipe scope, run_id, zero-based suggestion, verdict and optional rehearsed " +
			"as JSON using --stdin."
	}

	return cmd
}

func validDreamScope(scope string) bool {
	return scope == "/company" || (strings.HasPrefix(scope, "/projects/") && brainclient.ValidScope(scope))
}

func validateDreamRequest(name string, body []byte) error {
	switch name {
	case "dream-policy":
		var request struct {
			Scope           string   `json:"scope"`
			ExpectedVersion *int64   `json:"expected_version"`
			Enabled         *bool    `json:"enabled"`
			Paused          *bool    `json:"paused"`
			Model           *string  `json:"model"`
			Roots           []string `json:"roots"`
			Actions         []string `json:"actions"`
			Schedule        *struct {
				Frequency string `json:"frequency"`
				Zone      string `json:"zone"`
				Time      string `json:"time"`
				Weekday   int    `json:"weekday"`
				Day       int    `json:"day"`
			} `json:"schedule"`
			Limits *struct {
				BudgetMicros int64 `json:"budget_micros"`
				Pages        int   `json:"pages"`
				Depth        int   `json:"depth"`
				Bytes        int   `json:"bytes"`
				Seconds      int   `json:"seconds"`
				Calls        int   `json:"calls"`
				Changes      int   `json:"changes"`
			} `json:"limits"`
		}
		if brainStrictJSON.Unmarshal(body, &request) != nil || !validDreamScope(request.Scope) {
			return exit.New(exit.Usage, "provide a dream policy for /company or a project scope")
		}

		write := request.Enabled != nil || request.Paused != nil || request.Model != nil || request.Roots != nil ||
			request.Actions != nil || request.Schedule != nil || request.Limits != nil
		if write != (request.ExpectedVersion != nil) ||
			(request.ExpectedVersion != nil && *request.ExpectedVersion < 0) {
			return exit.New(exit.Usage, "set expected_version only for a policy change; use 0 for a new policy")
		}

		for _, root := range request.Roots {
			link, err := url.Parse(root)
			if err != nil || link.Scheme != "https" || link.Hostname() == "" || link.User != nil {
				return exit.New(exit.Usage, "provide HTTPS documentation roots without credentials")
			}
		}
	case "dream-history":
		var query brainDreamRead
		if brainStrictJSON.Unmarshal(body, &query) != nil || !validDreamScope(query.Scope) ||
			(query.Before != "" && !brainclient.ValidID(query.Before)) ||
			(query.Limit != nil && (*query.Limit < 1 || *query.Limit > 50)) {
			return exit.New(exit.Usage, "provide a company or project scope, optional before UUID and limit of 1–50")
		}
	case "dream-run":
		var request struct {
			Scope       string `json:"scope"`
			OperationID string `json:"operation_id"`
		}
		if brainStrictJSON.Unmarshal(body, &request) != nil || !validDreamScope(request.Scope) ||
			!brainclient.ValidID(request.OperationID) {
			return exit.New(exit.Usage, "provide a company or project scope and an operation_id UUID")
		}
	case "dream-review":
		var request struct {
			Scope      string `json:"scope"`
			RunID      string `json:"run_id"`
			Suggestion *int   `json:"suggestion"`
			Verdict    string `json:"verdict"`
			Rehearsed  bool   `json:"rehearsed"`
		}
		if brainStrictJSON.Unmarshal(body, &request) != nil || !validDreamScope(request.Scope) ||
			!brainclient.ValidID(request.RunID) || request.Suggestion == nil || *request.Suggestion < 0 {
			return exit.New(exit.Usage, "provide scope, run_id UUID and a zero-based suggestion number")
		}

		switch request.Verdict {
		case "appropriate", "inappropriate", "unsafe":
		default:
			return exit.New(exit.Usage, "set verdict to appropriate, inappropriate or unsafe")
		}
	}

	return nil
}

func (c *brainCommands) runDream(cmd *cobra.Command, body []byte) error {
	name := cmd.Name()
	if err := validateDreamRequest(name, body); err != nil {
		return err
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	if name != "dream-history" && run.key != "" {
		return exit.New(exit.Auth, "dream management needs a live sign-in without a scoped key")
	}

	data, err := run.postMemory(cmd, name, body)
	if err != nil {
		return err
	}

	// History includes nullable charges and per-action review results. Keep
	// the authorized JSON intact, including a false queued or enabled flag.
	var result struct {
		Queued  *bool           `json:"queued"`
		Runs    json.RawMessage `json:"runs"`
		Scope   string          `json:"scope"`
		Version *int64          `json:"version"`
	}
	if sonic.Unmarshal(data, &result) != nil {
		return brainclient.ErrResponse
	}

	switch name {
	case "dream-run":
		if result.Queued == nil {
			return brainclient.ErrResponse
		}
	case "dream-history":
		if len(result.Runs) == 0 || result.Runs[0] != '[' {
			return brainclient.ErrResponse
		}

		if !jsonOutput(cmd) {
			return printDreamHistory(cmd, data, run.subject())
		}
	default:
		if !validDreamScope(result.Scope) || result.Version == nil || *result.Version < 0 {
			return brainclient.ErrResponse
		}
	}

	return printJSON(cmd, json.RawMessage(data))
}
