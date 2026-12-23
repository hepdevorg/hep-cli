package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/spf13/cobra"

	accountapi "github.com/hepdevorg/hep-cli/pkg/accounts"
	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// inExpectedWorkspace refuses a token of another workspace than --workspace
// names, for calls that don't go through Brain's own check (Gateway and
// Accounts).
func (r *brainRun) inExpectedWorkspace(workspace string) error {
	if r.workspace == "" || strings.EqualFold(workspace, r.workspace) {
		return nil
	}

	return r.wrongWorkspace(workspace)
}

// subject is the signed-in person's user ID, or "" with a key.
func (r *brainRun) subject() string {
	if r.session == nil {
		return ""
	}

	return r.session.Subject
}

// dreamHistoryRun is what dream-stop reads of a history item.
type dreamHistoryRun struct {
	RunID       string `json:"run_id"`
	OperationID string `json:"operation_id"`
	StartedAt   string `json:"started_at"`
	Status      string `json:"status"`
	Outcome     string `json:"outcome"`
	Kind        string `json:"kind"`
	Initiator   *struct {
		ID string `json:"id"`
	} `json:"initiator"`
	Provider        string `json:"provider"`
	ConnectionLabel string `json:"connection_label"`
	GrantID         string `json:"grant_id"`
}

type dreamHistoryPage struct {
	Runs []dreamHistoryRun `json:"runs"`
	Next string            `json:"next"`
}

func (r *dreamHistoryRun) outcome() string {
	if r.Outcome != "" {
		return r.Outcome
	}

	return r.Status
}

func (r *dreamHistoryRun) personal() bool { return r.Kind == "personal" }

func (r *dreamHistoryRun) inProgress() bool {
	outcome := r.outcome()

	return outcome == "queued" || outcome == "running"
}

func (r *dreamHistoryRun) connection() string {
	if !r.personal() {
		return "workspace model"
	}

	text := r.Provider
	if r.ConnectionLabel != "" {
		text = r.ConnectionLabel
	}

	if text == "" {
		return "-"
	}

	return terminalText(text)
}

func dreamStarted(at string) string {
	started, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return "-"
	}

	return started.Local().Format("2006-01-02 15:04")
}

// dreamStop is `hep brain dream-stop`: the initiator withdraws the
// permission of their own run, which stops its calls and publication.
func (c *brainCommands) dreamStop() *cobra.Command {
	var (
		scope string
		yes   bool
	)

	cmd := &cobra.Command{
		Use:   "dream-stop RUN --scope SCOPE",
		Short: "Stop a dream run on your own connection by withdrawing its permission",
		Long: "Stop a run you started on your own connection. Brain makes no further model calls on your " +
			"connection and publishes nothing from the run; a call already in progress may still finish, and your " +
			"provider may bill it. Only the person who started the run can stop it, with their own sign-in (no " +
			"scoped key). Asks for confirmation unless --yes. To stop a workspace-model run, pause or turn off " +
			"dreaming for the scope.",
		Args: brainArgs(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !brainclient.ValidID(args[0]) {
				return exit.New(exit.Usage, "provide the run's UUID, as `hep brain dream-history` shows it")
			}

			if !validDreamScope(scope) {
				return exit.New(exit.Usage, "provide --scope /company or a project scope, such as /projects/checkout")
			}

			run, err := c.run(cmd)
			if err != nil {
				return err
			}

			if run.key != "" {
				return errDreamGrantKey
			}

			if !yes && !c.interactive() {
				return exit.New(exit.Usage, "stopping a run needs confirmation: run it in a terminal or pass --yes")
			}

			return c.stopDream(cmd, run, scope, strings.ToLower(args[0]), yes)
		},
	}
	cmd.Flags().StringVar(&scope, "scope", "", "The run's company or project scope, such as /projects/checkout")
	cmd.Flags().BoolVar(&yes, "yes", false, "Stop without asking for confirmation")

	return cmd
}

// findDreamRun pages through the scope's history for the run, by run or
// operation ID. Without a match it returns the personal runs by grant ID, for
// a history whose finished runs lack operation_id.
func findDreamRun(
	cmd *cobra.Command, run *brainRun, scope, id string,
) (*dreamHistoryRun, map[string]*dreamHistoryRun, error) {
	seen := make(brainCursors)
	query := brainDreamRead{Scope: scope}
	byGrant := make(map[string]*dreamHistoryRun)

	for {
		body, err := sonic.Marshal(query)
		if err != nil {
			return nil, nil, err
		}

		data, err := run.postMemory(cmd, "dream-history", body)
		if err != nil {
			return nil, nil, err
		}

		var page dreamHistoryPage
		if sonic.Unmarshal(data, &page) != nil || page.Runs == nil {
			return nil, nil, brainclient.ErrResponse
		}

		for i := range page.Runs {
			item := &page.Runs[i]
			if strings.EqualFold(item.RunID, id) || strings.EqualFold(item.OperationID, id) {
				return item, nil, nil
			}

			if item.personal() && item.GrantID != "" {
				byGrant[strings.ToLower(item.GrantID)] = item
			}
		}

		if page.Next == "" {
			return nil, byGrant, nil
		}

		if err := seen.record(page.Next); err != nil {
			return nil, nil, err
		}

		query.Before = page.Next
	}
}

// grantDreamRun finds the run by the person's own grant for operation id
// (brain.dream:<scope>:<id>): its history row by grant_id, or, when history
// has none, a stand-in run whose state the grant gives.
func grantDreamRun(
	cmd *cobra.Command, run *brainRun, scope, id string, byGrant map[string]*dreamHistoryRun,
) (*dreamHistoryRun, error) {
	notFound := exit.New(exit.NotFound, "no run "+id+" in this scope's dream history")

	scopeID, err := dreamScopeID(cmd, run, scope)
	if err != nil {
		return nil, err
	}

	person, token, err := dreamPerson(cmd.Context(), run, run.session.Workspace)
	if err != nil {
		return nil, err
	}

	operation := "brain.dream:" + scopeID.String() + ":" + id

	grants, err := person.ListRunGrants(cmd.Context(), token, uuid.MustParse(run.session.Workspace),
		accountapi.RunGrantFilter{Operation: operation})
	if refusal, ok := errors.AsType[*accountapi.Error](err); ok && refusal.Status == http.StatusUnauthorized {
		return nil, errDreamStopSignIn(run)
	}

	if err != nil {
		return nil, exit.New(exit.Failure, "no run "+id+" in this scope's dream history, and hep couldn't "+
			"check your permissions at hepos Accounts; try again")
	}

	for _, grant := range grants {
		if grant.Operation != operation {
			continue
		}

		if item, ok := byGrant[grant.ID.String()]; ok {
			return item, nil
		}

		outcome := "complete"
		if grant.State == accountapi.RunGrantOpen {
			outcome = "queued"
		}

		item := &dreamHistoryRun{
			OperationID: id, Outcome: outcome, Kind: "personal", GrantID: grant.ID.String(),
			Initiator: &struct {
				ID string `json:"id"`
			}{grant.UserID.String()},
		}

		return item, nil
	}

	return nil, notFound
}

func (c *brainCommands) stopDream(cmd *cobra.Command, run *brainRun, scope, id string, yes bool) error {
	item, byGrant, err := findDreamRun(cmd, run, scope, id)
	if err != nil {
		return err
	}

	if item == nil {
		if item, err = grantDreamRun(cmd, run, scope, id, byGrant); err != nil {
			return err
		}
	}

	if !item.personal() {
		return exit.New(exit.Blocked, "This run uses the workspace model, so there is no permission of yours to "+
			"withdraw. Pause or turn off dreaming for this scope to stop it from publishing.")
	}

	if item.Initiator == nil || run.subject() == "" || !strings.EqualFold(item.Initiator.ID, run.subject()) {
		return errDreamStopOthers
	}

	grantID, err := uuid.Parse(item.GrantID)
	if err != nil {
		return brainclient.ErrResponse
	}

	if !item.inProgress() {
		return printDreamStop(cmd, item, grantID, "", "This run had already ended. Nothing else to stop.")
	}

	if !yes {
		stopped, err := c.confirmStop(cmd.Context(), cmd.ErrOrStderr(), scope, item)
		if err != nil || !stopped {
			return err
		}
	}

	person, token, err := dreamPerson(cmd.Context(), run, run.session.Workspace)
	if err != nil {
		return err
	}

	grant, err := person.RevokeRunGrant(cmd.Context(), token, uuid.MustParse(run.session.Workspace), grantID)

	refusal, refused := errors.AsType[*accountapi.Error](err)

	switch {
	case err == nil:
	case refused && refusal.Status == http.StatusNotFound:
		return errDreamStopOthers
	case refused && refusal.Status == http.StatusUnauthorized:
		return errDreamStopSignIn(run)
	case errors.Is(err, accountapi.ErrNoAnswer) || refused:
		return exit.New(exit.Failure, "Couldn't stop the run: hepos Accounts didn't answer. Try again; the run "+
			"keeps going until it is stopped or reaches its cap.")
	default:
		return err
	}

	if grant.State != accountapi.RunGrantRevoked {
		return printDreamStop(cmd, item, grantID, grant.State, "This run had already ended. Nothing else to stop.")
	}

	return printDreamStop(cmd, item, grantID, grant.State, "Run stopped. Your permission for it is withdrawn.")
}

var errDreamStopOthers = exit.New(exit.Auth, "Only the person who started this run can stop it. Pausing or "+
	"turning dreaming off for this scope prevents it from publishing.")

func errDreamStopSignIn(run *brainRun) error {
	return exit.New(exit.Auth, "hepos Accounts didn't accept your sign-in. Sign in again with `hep login --env "+
		run.profile.Name+" --replace`, then stop the run.")
}

func (c *brainCommands) confirmStop(
	ctx context.Context, w io.Writer, scope string, item *dreamHistoryRun,
) (bool, error) {
	provider := "your provider"
	if item.Provider != "" {
		provider = terminalText(item.Provider)
	}

	// A run history doesn't list yet is known only by its operation ID.
	about := "operation " + terminalText(item.OperationID)
	if started := dreamStarted(item.StartedAt); started != "-" {
		about = "started " + started + " on " + item.connection()
	}

	fmt.Fprintf(w, "Brain makes no further model calls on your connection and publishes nothing from this run. "+
		"A call already in progress may still finish, and %s may bill it.\n", provider)

	stop, err := c.env.confirm(ctx, w, "Stop this run? "+scope+" · "+about)
	if err != nil {
		return false, err
	}

	if !stop {
		return false, exit.New(exit.OK, "cancelled; the run keeps going")
	}

	return true, nil
}

func printDreamStop(cmd *cobra.Command, item *dreamHistoryRun, grant uuid.UUID, state, message string) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Stopped     bool   `json:"stopped"`
			RunID       string `json:"run_id,omitempty"`
			OperationID string `json:"operation_id,omitempty"`
			GrantID     string `json:"grant_id"`
			State       string `json:"state,omitempty"`
		}{state == accountapi.RunGrantRevoked, item.RunID, item.OperationID, grant.String(), state})
	}

	_, err := fmt.Fprintln(cmd.OutOrStdout(), message)

	return err
}
