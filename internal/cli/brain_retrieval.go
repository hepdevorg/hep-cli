package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

type brainRetrieval struct {
	brainSearch
	Project   string   `json:"project,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	Languages []string `json:"languages,omitempty"`
	Query     string   `json:"query,omitempty"`
	Kinds     []string `json:"kinds,omitempty"`
	AsOf      string   `json:"as_of,omitempty"`
	Budget    int      `json:"budget_tokens"`
}

func (c *brainCommands) retrieve(name, short, endpoint string) *cobra.Command {
	var (
		input brainRetrieval
		stdin bool
	)

	cmd := &cobra.Command{Use: name, Short: short, Args: noArgs}
	switch name {
	case "recall":
		cmd.Use, cmd.Args = "recall [query]", brainArgs(0, 1)
	case "search":
		cmd.Use, cmd.Args = "search <query>", brainArgs(1, 1)
		input.flags(cmd)
	case "related":
		cmd.Use, cmd.Args = "related [item-id | --stdin]", brainArgs(0, 1)
		cmd.Flags().BoolVar(&stdin, "stdin", false, "Read a plain-text draft from stdin (up to 4096 bytes)")
		input.flags(cmd)
	default:
		cmd.Flags().StringVar(&input.Query, "query", "", "Include memory relevant to this query")
	}

	cmd.Flags().StringVar(&input.Project, "project", "", "Brain project slug, for example accounts")
	cmd.Flags().StringArrayVar(&input.Paths, "path", nil, "Checkout-relative path (repeatable)")
	cmd.Flags().StringSliceVar(&input.Languages, "language", nil, "Filter by language (comma-separated or repeatable)")
	cmd.Flags().StringSliceVar(&input.Kinds, "kind", nil, "Filter by decision, learning, or preference")
	cmd.Flags().StringVar(&input.AsOf, "as-of", "", "Read at a YYYY-MM-DD UTC date or an RFC3339 instant")
	cmd.Flags().IntVar(&input.Budget, "budget", 2000, "Estimated token budget (0–8000)")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		request := input
		if name == "related" {
			if err := c.relatedSeed(&request.brainSearch, args, stdin); err != nil {
				return err
			}
		} else if len(args) != 0 {
			request.Query = args[0]
			if strings.TrimSpace(request.Query) == "" {
				return exit.New(exit.Usage, "provide a nonempty Brain query")
			}
		}

		if name == "search" || name == "related" {
			if err := request.validate(cmd); err != nil {
				return err
			}
		}

		return c.runRetrieval(cmd, endpoint, request)
	}

	return cmd
}

func (c *brainCommands) runRetrieval(cmd *cobra.Command, endpoint string, input brainRetrieval) error {
	if input.Project != "" && len(input.Scopes) != 0 {
		return exit.New(exit.Usage, "use either --scope or --project")
	}

	if len(input.Scopes) > 32 || len(input.States) > 10 || len(input.Cursor) > 1024 || len(input.Session) > 128 ||
		input.Budget < 0 || input.Budget > 8000 || len(input.Query) > 4096 || len(input.Paths) > 32 ||
		len(input.Languages) > 16 ||
		len(input.Kinds) > 3 {
		return exit.New(exit.Usage, "Brain retrieval exceeds the budget or filter limits")
	}

	for _, kind := range input.Kinds {
		if kind != "learning" && kind != "decision" && kind != "preference" {
			return exit.New(exit.Usage, "--kind must be learning, decision, or preference")
		}
	}

	if input.AsOf != "" {
		instant, err := time.Parse(time.RFC3339, input.AsOf)
		if err != nil {
			instant, err = time.Parse(time.DateOnly, input.AsOf)
			if err != nil {
				return exit.New(exit.Usage, "--as-of must be a YYYY-MM-DD UTC date or an RFC3339 instant")
			}
		}

		input.AsOf = instant.UTC().Format(time.RFC3339Nano)
	}

	if cmd.Flags().Changed("project") && !brainclient.ValidProjectSlug(input.Project) {
		return errBrainProject
	}

	body, err := sonic.Marshal(input)
	if err != nil {
		return err
	}

	run, err := c.run(cmd)
	if err != nil {
		return err
	}

	result, err := run.jsonRequest(cmd, http.MethodPost, endpoint, body)
	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, result.Body)
	}

	if input.Limit != 0 {
		return printBrainSearch(cmd, result)
	}

	var answer struct {
		Text *string `json:"text"`
	}
	if sonic.Unmarshal(result.Body, &answer) != nil || answer.Text == nil {
		return brainclient.ErrResponse
	}

	_, err = fmt.Fprint(cmd.OutOrStdout(), *answer.Text)

	return err
}

var brainHealthFilters = []string{"never_used", "stale", "pending_retirement", "mandatory_flagged", "quarantined"}

func (c *brainCommands) health() *cobra.Command {
	var (
		filter, cursor string
		limit          int
	)

	cmd := &cobra.Command{
		Use: "health", Short: "Show visible vault health counts and items", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("filter") && !slices.Contains(brainHealthFilters, filter) {
				return exit.New(
					exit.Usage,
					"--filter must be never_used, stale, pending_retirement, mandatory_flagged, or quarantined",
				)
			}

			if limit < 1 || limit > 100 {
				return exit.New(exit.Usage, "--limit must be between 1 and 100")
			}

			query := url.Values{"limit": {strconv.Itoa(limit)}}
			if filter != "" {
				query.Set("filter", filter)
			}

			if cursor != "" {
				query.Set("cursor", cursor)
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			result, err := run.jsonRequest(cmd, http.MethodGet, "/v1/health?"+query.Encode(), nil)
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, result.Body)
			}

			return printBrainHealth(cmd, result)
		},
	}
	cmd.Flags().StringVar(&filter, "filter", "", "Show only items in this health category")
	cmd.Flags().StringVar(&cursor, "cursor", "", "Show the next page starting at this cursor")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum items per page (1–100)")

	return cmd
}

func printBrainHealth(cmd *cobra.Command, result brainclient.JSONResult) error {
	var health struct {
		Counts map[string]int `json:"counts"`
		Items  []struct {
			ID       string `json:"id"`
			Kind     string `json:"kind"`
			Revision int64  `json:"revision"`
		} `json:"items"`
		Next string `json:"next_cursor"`
	}
	if sonic.Unmarshal(result.Body, &health) != nil || health.Counts == nil {
		return brainclient.ErrResponse
	}

	out := cmd.OutOrStdout()

	for _, category := range brainHealthFilters {
		count, ok := health.Counts[category]
		if !ok || count < 0 {
			return brainclient.ErrResponse
		}

		if _, err := fmt.Fprintf(out, "%s: %d\n", category, count); err != nil {
			return err
		}
	}

	for _, item := range health.Items {
		if !brainclient.ValidID(item.ID) || item.Revision < 1 {
			return brainclient.ErrResponse
		}

		if _, err := fmt.Fprintf(
			out,
			"%s  %s  revision %d\n",
			item.ID,
			terminalText(item.Kind),
			item.Revision,
		); err != nil {
			return err
		}
	}

	if health.Next != "" {
		_, err := fmt.Fprintf(out, "Next cursor: %s\n", terminalText(health.Next))
		return err
	}

	return nil
}
