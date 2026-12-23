package cli

import (
	"bufio"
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

func (c *brainCommands) retrieve(name, short string) *cobra.Command {
	var input brainclient.ContextRequest

	cmd := &cobra.Command{Use: name, Short: short, Args: noArgs}
	if name == "recall" {
		cmd.Use, cmd.Args = "recall [query]", brainArgs(0, 1)
	} else {
		cmd.Flags().StringVar(&input.Query, "query", "", "Include memory relevant to this query")
	}

	brainContextFlags(cmd, &input)

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		request := input
		if len(args) != 0 {
			request.Query = args[0]
			if strings.TrimSpace(request.Query) == "" {
				return exit.New(exit.Usage, "provide a nonempty Brain query")
			}
		}

		if err := validateBrainContext(cmd, &request); err != nil {
			return err
		}

		result, err := c.postRetrieval(cmd, "/v1/context:assemble", &request)
		if err != nil {
			return err
		}

		if jsonOutput(cmd) {
			return printJSON(cmd, result.Body)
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

	return cmd
}

func brainContextFlags(cmd *cobra.Command, input *brainclient.ContextRequest) {
	cmd.Flags().StringVar(&input.Project, "project", "", "Brain project slug, for example accounts")
	cmd.Flags().StringArrayVar(&input.Paths, "path", nil, "Checkout-relative path (repeatable)")
	cmd.Flags().StringSliceVar(&input.Languages, "language", nil, "Filter by language (comma-separated or repeatable)")
	cmd.Flags().StringSliceVar(&input.Kinds, "kind", nil, "Filter by decision, learning, or preference")
	cmd.Flags().StringVar(&input.AsOf, "as-of", "", "Read at a YYYY-MM-DD UTC date or an RFC3339 instant")
	cmd.Flags().IntVar(&input.Budget, "budget", 2000, "Estimated token budget (0–8000)")
}

func validateBrainContext(cmd *cobra.Command, input *brainclient.ContextRequest) error {
	if input.Budget < 0 || input.Budget > 8000 || len(input.Query) > 4096 || len(input.Paths) > 32 ||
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

	return nil
}

func (c *brainCommands) postRetrieval(cmd *cobra.Command, endpoint string, input any) (brainclient.JSONResult, error) {
	body, err := sonic.Marshal(input)
	if err != nil {
		return brainclient.JSONResult{}, err
	}

	run, err := c.run(cmd)
	if err != nil {
		return brainclient.JSONResult{}, err
	}

	return run.jsonRequest(cmd.Context(), http.MethodPost, endpoint, body)
}

var brainHealthFilters = []string{
	"never_used",
	"stale",
	"pending_retirement",
	"mandatory_flagged",
	"quarantined",
	"suspended",
	"contested",
	"provisional",
}

func (c *brainCommands) health() *cobra.Command {
	var (
		filter, cursor string
		limit          int
	)

	cmd := &cobra.Command{
		Use: "health", Short: "Show visible vault health counts, composition and items", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("filter") && !slices.Contains(brainHealthFilters, filter) {
				return exit.New(exit.Usage, "--filter must be one of: "+strings.Join(brainHealthFilters, ", "))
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

			result, err := run.jsonRequest(cmd.Context(), http.MethodGet, "/v1/health?"+query.Encode(), nil)
			if err != nil {
				return err
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, result.Body)
			}

			return printBrainHealth(cmd, result)
		},
	}
	cmd.Flags().StringVar(&filter, "filter", "",
		"Show only items in this category: "+strings.Join(brainHealthFilters, ", "))
	cmd.Flags().StringVar(&cursor, "cursor", "", "Show the next page starting at this cursor")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum items per page (1–100)")

	return cmd
}

func printBrainHealth(cmd *cobra.Command, result brainclient.JSONResult) error {
	var health struct {
		Counts      map[string]int `json:"counts"`
		Composition []struct {
			Level       string `json:"level"`
			Kind        string `json:"kind"`
			Enforcement string `json:"enforcement"`
			State       string `json:"state"`
			Count       int    `json:"count"`
		} `json:"composition"`
		Items []struct {
			ID       string `json:"id"`
			Kind     string `json:"kind"`
			Revision int64  `json:"revision"`
			State    string `json:"state"`
			Title    string `json:"title"`
		} `json:"items"`
		Next string `json:"next_cursor"`
	}
	if sonic.Unmarshal(result.Body, &health) != nil || health.Counts == nil {
		return brainclient.ErrResponse
	}

	out := bufio.NewWriter(cmd.OutOrStdout())

	for _, category := range brainHealthFilters {
		count, ok := health.Counts[category]
		if !ok || count < 0 {
			return brainclient.ErrResponse
		}

		fmt.Fprintf(out, "%s: %d\n", category, count)
	}

	if len(health.Composition) != 0 {
		fmt.Fprintln(out, "Composition (current shared entries you can read):")
	}

	for _, row := range health.Composition {
		if row.Count < 1 {
			return brainclient.ErrResponse
		}

		fmt.Fprintf(out, "  %s  %s  ", terminalText(row.Level), terminalText(row.Kind))

		if row.Enforcement != "" {
			fmt.Fprintf(out, "%s  ", terminalText(row.Enforcement))
		}

		fmt.Fprintf(out, "%s: %d\n", brainStateWord(row.State), row.Count)
	}

	for _, item := range health.Items {
		if !brainclient.ValidID(item.ID) || item.Revision < 1 {
			return brainclient.ErrResponse
		}

		fmt.Fprintf(out, "%s  %s  revision %d", item.ID, terminalText(item.Kind), item.Revision)

		if item.State != "" {
			fmt.Fprintf(out, "  %s", brainStateLabel(item.State))
		}

		fmt.Fprintln(out)
		writeBrainTitle(out, item.Title)
	}

	if health.Next != "" {
		fmt.Fprintf(out, "Next cursor: %s\n", terminalText(health.Next))
	}

	return out.Flush()
}
