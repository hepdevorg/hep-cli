package cli

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const maxRecordedPage = 100

var recordedRequestID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func gatewayRequestsCommand(env *Env) *cobra.Command {
	var (
		environment string
		query       gateway.RecordedRequestsQuery
	)

	command := &cobra.Command{
		Use:   "requests [REQUEST_ID]",
		Short: "List the requests your workspace stored, or print one",
		Long: "List the requests that hepos Gateway stored because the workspace chose to store its requests " +
			"(Settings, Stored requests), newest first. With a request ID, print the JSON of " +
			"that request, ready to send again; it can contain code and personal data, and hepos records " +
			"that you read it. Only owners and admins may do either.",
		Example: "  hep gateway requests --env qa\n" +
			"  hep gateway requests --session SESSION_ID --json\n" +
			"  hep gateway requests REQUEST_ID > request.json",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) > 1 || len(args) == 1 && !recordedRequestID.MatchString(args[0]) {
				return exit.New(exit.Usage, "give at most one request ID, as `hep gateway requests` lists it")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if query.Limit < 1 || query.Limit > maxRecordedPage {
				return exit.New(exit.Usage, "--limit must be from 1 to 100")
			}

			if len(args) != 0 && (query.SessionID != "" || query.Cursor != "" || cmd.Flags().Changed("limit")) {
				return exit.New(exit.Usage, "--session, --limit and --cursor only apply to the list")
			}

			run, err := newGatewayRun(env, cmd, environment)
			if err != nil {
				return err
			}

			grant, err := run.service.Mint(cmd.Context(), run.profile, gateway.AudienceBYOK, "", "")
			if err != nil {
				return err
			}

			workspace, token := grant.Session.Workspace, grant.Access.Token
			if len(args) != 0 {
				request, readErr := run.service.RecordedRequest(cmd.Context(), run.profile, workspace, token, args[0])
				if readErr != nil {
					return recordedError(run.profile, readErr)
				}

				if jsonOutput(cmd) {
					return printJSON(cmd, request)
				}

				if request.Changed {
					fmt.Fprintln(cmd.ErrOrStderr(), "hep: hepos changed this request before storing it (a masked "+
						"secret, or shortened context), so don't compare it with what was first sent")
				}

				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\n", request.Body)

				return err
			}

			page, err := run.service.RecordedRequests(cmd.Context(), run.profile, workspace, token, query)
			if err != nil {
				return recordedError(run.profile, err)
			}

			if jsonOutput(cmd) {
				return printJSON(cmd, page)
			}

			return writeRecorded(cmd, page)
		},
	}

	flags := command.Flags()
	flags.StringVar(&environment, "env", gateway.DefaultEnv, "hepos environment: qa or prod")
	flags.StringVar(&query.SessionID, "session", "", "Only the requests of this session ID")
	flags.IntVar(&query.Limit, "limit", 20, "Requests to list, from 1 to 100")
	flags.StringVar(&query.Cursor, "cursor", "", "Continue a list where the last one ended")

	return command
}

func writeRecorded(cmd *cobra.Command, page gateway.RecordedRequests) error {
	out := cmd.OutOrStdout()
	if len(page.Data) == 0 {
		fmt.Fprintln(out, "No stored requests.")

		return nil
	}

	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "REQUEST\tTIME\tMODEL\tBYTES\tCHANGED\tSESSION")

	for i := range page.Data {
		request := &page.Data[i]
		changed := "no"

		if request.Changed {
			changed = "yes"
		}

		// The client chose its model name and session ID.
		fmt.Fprintf(table, "%s\t%s\t%s\t%d\t%s\t%s\n", terminalText(request.ID),
			request.CreatedAt.UTC().Format(time.RFC3339), terminalText(request.RequestedModel), request.BodyBytes,
			changed, terminalText(request.SessionID))
	}

	if err := table.Flush(); err != nil {
		return err
	}

	if page.NextCursor != "" {
		fmt.Fprintf(
			out,
			"\nMore: repeat the command with the same flags and --cursor %s\n",
			terminalText(page.NextCursor),
		)
	}

	return nil
}

func recordedError(profile gateway.Profile, err error) error {
	refused, ok := errors.AsType[*gateway.RecordedRefused](err)
	if !ok {
		return err
	}

	switch refused.Status {
	case http.StatusBadRequest:
		return exit.New(exit.Usage, "hepos did not accept these flags; a cursor needs the same --session as its list")
	case http.StatusUnauthorized:
		return exit.New(
			exit.Auth,
			"hepos did not accept your sign-in; run `hep login --env "+profile.Name+" --replace`",
		)
	case http.StatusForbidden:
		return exit.New(exit.Blocked, "only owners and admins of the workspace can read its stored requests")
	case http.StatusNotFound:
		return exit.New(exit.NotFound, "hepos has no such stored request; it keeps them for 7 days")
	default:
		return err
	}
}
