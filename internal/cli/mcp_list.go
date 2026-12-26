package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/style"
)

const (
	mcpListSchema = "hep.mcp.list/v1"
	// mcpListLimit is how long hepos may take; hep ends within 5 seconds.
	mcpListLimit   = 4500 * time.Millisecond
	mcpListServers = 20
	mcpListMax     = 50
	// mcpSearchMax is the most bytes of a search the service takes.
	mcpSearchMax = 200
	// mcpDescription is the most bytes of a description.
	mcpDescription = 800
)

// The states and next steps hep itself acts on; the service has more.
const (
	mcpConnected       = "connected"
	mcpNeedsConnecting = "needs_connecting"
	mcpNeedsSetup      = "needs_setup"
	mcpSetUp           = "set_up"
)

// mcpNeedsYou reports whether the server waits for this person: to connect
// their account, or to finish its setup.
func mcpNeedsYou(server *gateway.ServerSummary) bool {
	return server.State == mcpNeedsConnecting || server.State == mcpNeedsSetup && server.Next == mcpSetUp
}

func mcpConsolePage(profile gateway.Profile, workspace string) string {
	page := profile.HepmConsole + "/connections"
	if workspace != "" {
		page += "?workspace=" + url.QueryEscape(workspace)
	}

	return page
}

// mcpListReport is what `hep mcp list --json` prints.
type mcpListReport struct {
	Schema     string                  `json:"schema"`
	Env        string                  `json:"env"`
	Workspace  overviewWorkspace       `json:"workspace"`
	Servers    []gateway.ServerSummary `json:"servers"`
	NextCursor *string                 `json:"next_cursor"`
	More       bool                    `json:"more"`
	URL        string                  `json:"url"`
}

func mcpListCommand(env *Env) *cobra.Command {
	var (
		envName string
		search  gateway.ServerSearch
	)

	command := &cobra.Command{
		Use:   "list [search]...",
		Short: "List or search the MCP servers of your workspace and the catalog",
		Long: "Lists the MCP servers of your workspace first, then the rest of the catalog, each with what it is for " +
			"you now and the page where you connect it or ask for it. With search words it lists the servers that " +
			"have them all in their name or description. It changes nothing, never starts a sign-in and ends within " +
			"5 seconds. It uses hep's sign-in (`hep login`) only, never a key.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			search.Query = strings.Join(strings.Fields(strings.Join(args, " ")), " ")

			switch {
			case len(search.Query) > mcpSearchMax:
				return exit.New(exit.Usage, "the search is too long: at most 200 characters")
			case search.Limit < 1 || search.Limit > mcpListMax:
				return exit.New(exit.Usage, "--limit must be from 1 to 50")
			case strings.HasPrefix(search.Cursor, gateway.ScopedKeyPrefix) ||
				slices.ContainsFunc(strings.Fields(search.Query), func(word string) bool {
					return strings.HasPrefix(word, gateway.ScopedKeyPrefix)
				}):
				// It would go into an address, and never into a message.
				return exit.New(exit.Usage, "a hep_ key is no search word, and was not sent; search for a server by "+
					"its name or description")
			case cmd.Flags().Changed("cursor") && !gateway.ValidServerCursor(search.Cursor):
				return exit.New(exit.Usage, "--cursor must be the next_cursor of the page before")
			}

			return runMCPList(cmd.Context(), env, cmd, envName, search)
		},
	}

	f := command.Flags()
	f.StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	f.IntVar(&search.Limit, "limit", mcpListServers, "How many servers to list, at most 50")
	f.StringVar(&search.Cursor, "cursor", "", "Go on after the page before: its next_cursor, with the same search")

	return command
}

type mcpListAnswer struct {
	err     error
	session *gateway.Session
	page    gateway.ServerPage
}

func runMCPList(ctx context.Context, env *Env, cmd *cobra.Command, envName string, search gateway.ServerSearch) error {
	profile, err := lookupProfile(env, cmd, envName)
	if err != nil {
		return err
	}

	service, err := newHepService(env, cmd, "", "")
	if err != nil {
		return err
	}

	limit := mcpListLimit
	if hooks := env.Overview; hooks != nil && hooks.Limit > 0 {
		limit = hooks.Limit
	}

	// The OS credential store can take any time, and does not know of the limit.
	grace := limit / 18
	late := time.NewTimer(limit + grace)

	defer late.Stop()

	reading, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	var reader sync.WaitGroup
	defer settle(&reader, grace)

	answers := make(chan mcpListAnswer, 1)

	reader.Go(func() { answers <- readMCPServers(reading, service, profile, search) })

	var answer mcpListAnswer

	select {
	case answer = <-answers:
	case <-late.C:
		answer.err = context.DeadlineExceeded
	case <-ctx.Done():
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	if answer.err != nil {
		if reading.Err() != nil {
			answer.err = context.DeadlineExceeded
		}

		return mcpListFailure(cmd, &answer)
	}

	report := newMCPListReport(profile, answer.session, &answer.page)
	if jsonOutput(cmd) {
		return printJSON(cmd, report)
	}

	return printMCPList(cmd, env.styleOf(cmd.OutOrStdout()), report)
}

func readMCPServers(
	ctx context.Context, service *gateway.Service, profile gateway.Profile, search gateway.ServerSearch,
) mcpListAnswer {
	session, err := service.CurrentSession(profile)
	if err != nil {
		return mcpListAnswer{err: err}
	}

	run := &overviewRun{service: service, session: session, profile: profile}

	page, err := overviewRead(ctx, run, gateway.AudienceHepm, func(token string) (gateway.ServerPage, error) {
		return service.Servers(ctx, profile, session, token, search)
	})

	return mcpListAnswer{session: session, page: page, err: err}
}

func newMCPListReport(profile gateway.Profile, session *gateway.Session, page *gateway.ServerPage) *mcpListReport {
	report := &mcpListReport{
		Schema: mcpListSchema, Env: profile.Name, Servers: page.Servers, More: page.NextCursor != "", URL: page.URL,
		Workspace: overviewWorkspace{ID: session.Workspace, Name: overviewText(session.WorkspaceName)},
	}
	if report.More {
		report.NextCursor = &page.NextCursor
	}

	for i := range report.Servers {
		server := &report.Servers[i]
		server.ID, server.Name = overviewText(server.ID), overviewText(server.Name)
		server.State, server.Next = overviewText(server.State), overviewText(server.Next)
		server.Description = clippedLine(server.Description, mcpDescription)
	}

	return report
}

// mcpListFailure says what a person can do about a failed list. Its problem is
// what a program can tell apart.
func mcpListFailure(cmd *cobra.Command, answer *mcpListAnswer) error {
	refused, ok := errors.AsType[*gateway.ServersRefused](answer.err)
	_, unreached := errors.AsType[*url.Error](answer.err)
	unavailable := &apiFailure{
		code: exit.Failure, problem: "unavailable", message: "hepos MCP cannot answer now; try again later",
	}

	switch {
	case errors.Is(answer.err, context.DeadlineExceeded):
		return &apiFailure{
			code: exit.Failure, problem: "timeout", message: "hepos MCP did not answer in 5 seconds; try again",
		}
	case errors.Is(answer.err, gateway.ErrSignInChanged):
		return exit.New(exit.Auth, "hep's sign-in or workspace changed in another terminal; try again")
	case unreached || errors.Is(answer.err, gateway.ErrServersUnreached):
		// The error itself holds the address, and that the search.
		return unavailable
	case !ok && exit.CodeOf(answer.err) != exit.Auth:
		return answer.err
	case !ok && answer.session != nil && answer.session.Workspace == "":
		return mcpListRefusal(cmd, "no_workspace", "no hepos workspace is selected", "hep workspaces list")
	case !ok && !gateway.IsNotGranted(answer.err):
		return mcpListRefusal(cmd, "signed_out", "hep is not signed in to hepos", "hep login")
	case !ok || refused.Status == http.StatusForbidden:
		return mcpListRefusal(
			cmd,
			"access_denied",
			"you cannot use hepos MCP in this workspace: ask an owner or admin "+
				"to turn it on, or pick another workspace",
			"hep workspaces list",
		)
	case unsupportedRoute(refused.Status):
		return &apiFailure{
			code: exit.Blocked, problem: "unsupported", message: "this hepos MCP cannot list servers for hep yet",
		}
	case refused.Status == http.StatusUnauthorized:
		return mcpListRefusal(cmd, "signed_out", "hepos MCP did not accept hep's sign-in", "hep login")
	case refused.Code == "cursor_invalid":
		return &apiFailure{
			code: exit.Usage, problem: "cursor_invalid",
			message: "--cursor belongs to another search; start again without it",
		}
	case refused.Status == http.StatusBadRequest:
		return &apiFailure{code: exit.Usage, problem: "request_invalid", message: "hepos MCP does not take this search"}
	default:
		return unavailable
	}
}

// mcpListRefusal is a list that needs next first. A program gets that command
// beside the sentence, not in it: it shows the sentence where nobody can type.
func mcpListRefusal(cmd *cobra.Command, problem, message, next string) error {
	if !jsonOutput(cmd) {
		message += "; run `" + next + "`"
	}

	return &apiFailure{code: exit.Auth, problem: problem, message: message, next: next}
}

// mcpWords say what a server is for the person and what they can do, by its
// state and next step.
var mcpWords = map[[2]string]string{
	{mcpConnected, "none"}:            "connected",
	{mcpNeedsConnecting, "connect"}:   "needs your account",
	{mcpNeedsConnecting, "reconnect"}: "needs connecting again",
	{mcpNeedsSetup, mcpSetUp}:         "needs your setup",
	{mcpNeedsSetup, "turn_on"}:        "not on; you can turn it on",
	{mcpNeedsSetup, "ask"}:            "needs an admin's setup; you can ask",
	{mcpNeedsSetup, "wait"}:           "waiting for an admin's setup",
	{"can_request", "request"}:        "not on; you can ask for it",
	{"requested", "wait"}:             "you asked; waiting for an admin",
	{"not_allowed", "ask"}:            "not allowed here; you can ask",
	{"not_allowed", "review_rules"}:   "not allowed by the workspace's rules",
	{"unavailable", "try_again"}:      "not responding; you can try again",
	{"unavailable", "none"}:           "not available",
}

func printMCPList(cmd *cobra.Command, st style.Style, report *mcpListReport) error {
	var b strings.Builder

	fmt.Fprintf(&b, "%s · %s\n", first(report.Workspace.Name, report.Workspace.ID), report.Env)

	if len(report.Servers) == 0 {
		b.WriteString("\nNo MCP servers found.\n")
	}

	for i := range report.Servers {
		server := &report.Servers[i]

		words := mcpWords[[2]string{server.State, server.Next}]
		if words == "" {
			// A newer service has a state this hep does not know.
			words = strings.ReplaceAll(server.State, "_", " ")
		}

		if mcpNeedsYou(server) {
			words = st.Warn(words)
		}

		if server.State == mcpConnected && server.Tools != nil {
			words += " · " + counted(int64(*server.Tools), "tool", "tools")
		}

		fmt.Fprintf(&b, "\n%s · %s\n", st.Amount(server.Name), words)

		if server.Description != "" {
			b.WriteString("  " + server.Description + "\n")
		}

		b.WriteString("  " + st.Note(server.URL) + "\n")
	}

	if report.More {
		b.WriteString("\nThere are more: add search words, or --cursor " + *report.NextCursor + "\n")
	}

	_, err := fmt.Fprint(cmd.OutOrStdout(), b.String())

	return err
}
