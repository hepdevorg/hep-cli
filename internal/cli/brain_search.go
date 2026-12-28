package cli

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (c *brainCommands) search() *cobra.Command {
	var (
		input              brainclient.SearchRequest
		keyword, allScopes bool
		like               string
	)

	cmd := &cobra.Command{
		Use:   "search [query]",
		Short: "Find effective Brain memory and displaced alternatives, by words or like an item or draft",
		Long: "Find effective Brain memory and displaced alternatives that match a query. With --like instead of a " +
			"query, find alternatives to an item (its ID) or matches for a plain-text draft (- reads up to 4096 bytes " +
			"from stdin, and saves nothing); that also includes other readable states.",
		Args: brainArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := input

			if cmd.Flags().Changed("like") {
				if len(args) != 0 || keyword || allScopes {
					return exit.New(exit.Usage, "use --like without a query, --keyword or --all-scopes")
				}

				if err := c.searchLike(&request, like); err != nil {
					return err
				}

				return c.runSearch(cmd, "/v1/related", &request)
			}

			if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
				return exit.New(
					exit.Usage,
					"provide a nonempty Brain query, or --like with an item UUID or - for a draft",
				)
			}

			request.Query = args[0]

			if keyword {
				request.Match = "keyword"
			}

			if allScopes {
				if request.Project != "" || len(request.Scopes) != 0 {
					return exit.New(exit.Usage, "use --all-scopes without --project or --scope")
				}

				request.Within = "readable"
			}

			return c.runSearch(cmd, "/v1/search", &request)
		},
	}
	brainSearchFlags(cmd, &input)
	cmd.Flags().BoolVar(&keyword, "keyword", false, "Match keywords only, without an embedding or its hepg charge")
	cmd.Flags().BoolVar(&allScopes, "all-scopes", false,
		"Search every scope you can read instead of your resolution chain")
	cmd.Flags().StringVar(&like, "like", "",
		"Instead of a query, find what is like this item `ID`, or like a draft on stdin (-)")

	return cmd
}

func (c *brainCommands) runSearch(cmd *cobra.Command, endpoint string, request *brainclient.SearchRequest) error {
	if err := validateBrainContext(cmd, &request.ContextRequest); err != nil {
		return err
	}

	if err := validateBrainSearch(cmd, request); err != nil {
		return err
	}

	result, err := c.postRetrieval(cmd, endpoint, request)
	if err != nil {
		return err
	}

	page, err := brainclient.ParseSearchResponse(result.Body)
	if err != nil {
		return err
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, result.Body)
	}

	return printBrainSearch(cmd, page)
}

var (
	brainSearchStates = []string{
		"accepted",
		"provisional",
		"contested",
		"suspended",
		"proposed",
		"rejected",
		"deprecated",
		"superseded",
		"retired",
		"overridden",
	}
	brainSearchOrigins      = []string{"human", "agent", "import"}
	brainSearchEnforcements = []string{"mandatory", "default", "advisory"}
)

func brainSearchFlags(cmd *cobra.Command, s *brainclient.SearchRequest) {
	brainContextFlags(cmd, &s.ContextRequest)
	flags := cmd.Flags()
	flags.StringArrayVar(&s.Scopes, "scope", nil, "Limit to a vault scope root, such as /company (repeatable)")
	flags.StringSliceVar(&s.States, "state", nil,
		"Filter by state (repeatable): "+strings.Join(brainSearchStates, ", "))
	flags.StringVar(
		&s.Enforcement,
		"enforcement",
		"",
		"Filter by enforcement: "+strings.Join(brainSearchEnforcements, ", "),
	)
	flags.StringVar(&s.Origin, "origin", "", "Filter by origin: "+strings.Join(brainSearchOrigins, ", "))
	flags.StringVar(&s.Author, "author", "", "Filter by author UUID")
	flags.StringVar(&s.Session, "session", "", "Filter by session")
	flags.StringVar(&s.ChangedSince, "changed-since", "", "Show changes since an RFC3339 instant")
	flags.BoolVar(&s.History, "history", false, "Include earlier revisions")
	flags.IntVar(&s.Limit, "limit", 12, "Maximum items per page (1–50)")
	flags.StringVar(&s.Cursor, "cursor", "", "Continue the same search from this cursor")
}

func validateBrainSearch(cmd *cobra.Command, s *brainclient.SearchRequest) error {
	if s.Project != "" && len(s.Scopes) != 0 {
		return exit.New(exit.Usage, "use either --scope or --project")
	}

	if len(s.Scopes) > 32 || len(s.States) > len(brainSearchStates) || len(s.Cursor) > 1024 || len(s.Session) > 128 {
		return exit.New(exit.Usage, "Brain search exceeds the filter limits")
	}

	flags := cmd.Flags()

	if s.Limit < 1 || s.Limit > 50 {
		return exit.New(exit.Usage, "--limit must be between 1 and 50")
	}

	for _, scope := range s.Scopes {
		if !brainclient.ValidScope(scope) {
			return exit.New(exit.Usage, "--scope must name a Brain scope root, such as /company")
		}
	}

	if flags.Changed("state") && len(s.States) == 0 {
		return exit.New(exit.Usage, "provide a Brain state")
	}

	for _, state := range s.States {
		if !slices.Contains(brainSearchStates, state) {
			return exit.New(exit.Usage, "invalid Brain state; see --help for allowed states")
		}
	}

	if flags.Changed("origin") && !slices.Contains(brainSearchOrigins, s.Origin) {
		return exit.New(exit.Usage, "--origin must be one of: "+strings.Join(brainSearchOrigins, ", "))
	}

	if flags.Changed("enforcement") && !slices.Contains(brainSearchEnforcements, s.Enforcement) {
		return exit.New(exit.Usage, "--enforcement must be one of: "+strings.Join(brainSearchEnforcements, ", "))
	}

	if flags.Changed("author") && !brainclient.ValidID(s.Author) {
		return exit.New(exit.Usage, "--author must be a user UUID")
	}

	if flags.Changed("session") && strings.TrimSpace(s.Session) == "" {
		return exit.New(exit.Usage, "provide a nonempty --session")
	}

	if flags.Changed("changed-since") {
		if _, err := time.Parse(time.RFC3339, s.ChangedSince); err != nil {
			return exit.New(exit.Usage, "--changed-since must be an RFC3339 instant")
		}
	}

	return nil
}

// searchLike makes s look for what is like an item, or like the draft on stdin
// when like is "-".
func (c *brainCommands) searchLike(s *brainclient.SearchRequest, like string) error {
	if like != "-" {
		if !brainclient.ValidID(like) {
			return exit.New(exit.Usage, "--like takes a Brain item UUID, or - to read a draft from stdin")
		}

		s.ItemID = like

		return nil
	}

	if c.env.Terminal != nil && c.env.Terminal(c.env.Stdin) {
		return exit.New(exit.Usage, "--like - needs a pipe or file on stdin")
	}

	const maxDraft = 4096

	data, err := io.ReadAll(io.LimitReader(c.env.input(), maxDraft+1))
	if err != nil || len(data) > maxDraft || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 ||
		len(bytes.TrimSpace(data)) == 0 {
		return exit.New(exit.Usage, "provide a nonempty plain-text draft of at most 4096 UTF-8 bytes")
	}

	s.Draft = string(data)

	return nil
}
