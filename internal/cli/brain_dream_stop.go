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
	// SeriesID names the run of several calls this call belongs to; the
	// run goes on after one of its calls ends.
	SeriesID string `json:"series_id"`
	// standIn is a run known only by the person's grant: Brain's history
	// doesn't list it, and Brain may never have received it.
	standIn bool
	// unlisted is a stand-in dream-series doesn't list to its starter:
	// Brain never received it, or the starter can't read its scopes now,
	// which doesn't keep them from stopping it.
	unlisted bool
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

// dreamStop is `hep brain dream-stop`: the initiator stops their own run.
// Brain makes no further call and keeps what the calls already sent were paid
// for; --withdraw instead withdraws the run's permission, which publishes
// nothing more.
func (c *brainCommands) dreamStop() *cobra.Command {
	var (
		scope         string
		yes, withdraw bool
	)

	cmd := &cobra.Command{
		Use:   "dream-stop RUN [--scope SCOPE]",
		Short: "Stop a dream run on your own connection",
		Long: "Stop a run you started on your own connection. Brain makes no further model calls; a call already " +
			"sent is paid for, so it finishes, and its suggestions are published unless something changed " +
			"meanwhile, such as the entries or the scope's settings. With --withdraw, hep withdraws " +
			"your permission for the run at hepos Accounts instead: Brain publishes nothing more from it, though a " +
			"call in progress may still finish and your provider may bill it. Only the person who started the run " +
			"can stop it, with their own sign-in (no scoped key). Asks for confirmation unless --yes. To stop a " +
			"workspace-model run, pause or turn off dreaming for the scope. Leave out --scope for a run over " +
			"several scopes: RUN is then the operation ID dream-run printed.",
		Args: brainArgs(1, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !brainclient.ValidID(args[0]) {
				return exit.New(exit.Usage, "provide the run's UUID, as `hep brain dream-history` shows it")
			}

			if scope != "" && !validDreamScope(scope) {
				return exit.New(exit.Usage, "provide --scope /company or a project scope, such as /projects/checkout, "+
					"or leave it out for a run over several scopes")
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

			return c.stopDream(cmd, run, dreamStopRequest{scope, strings.ToLower(args[0]), yes, withdraw})
		},
	}
	cmd.Flags().StringVar(&scope, "scope", "", "The run's company or project scope, such as /projects/checkout; "+
		"leave it out for a run over several scopes")
	cmd.Flags().BoolVar(&yes, "yes", false, "Stop without asking for confirmation")
	cmd.Flags().BoolVar(&withdraw, "withdraw", false, "Withdraw your permission for the run instead: Brain "+
		"publishes nothing more from it")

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
			standIn: true,
		}

		return item, nil
	}

	return nil, notFound
}

// dreamStopRequest is what `hep brain dream-stop` was asked to do.
type dreamStopRequest struct {
	scope, id     string
	yes, withdraw bool
}

func (c *brainCommands) stopDream(cmd *cobra.Command, run *brainRun, request dreamStopRequest) error {
	scope, id := request.scope, request.id

	var (
		item *dreamHistoryRun
		err  error
	)

	if scope == "" {
		// A run over several scopes, found by its starter's operation ID.
		if item, err = seriesDreamRun(cmd, run, id); err != nil {
			return err
		}
	} else {
		var byGrant map[string]*dreamHistoryRun
		if item, byGrant, err = findDreamRun(cmd, run, scope, id); err != nil {
			return err
		}

		if item == nil {
			if item, err = grantDreamRun(cmd, run, scope, id, byGrant); err != nil {
				return err
			}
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

	// A call of a run of several calls may have ended while the run goes
	// on: Brain answers for the run.
	if !item.inProgress() && item.SeriesID == "" {
		return printDreamStop(cmd, item, grantID, "", "This run had already ended. Nothing else to stop.")
	}

	if !request.withdraw {
		return c.endDream(cmd, run, request, item, grantID)
	}

	if !request.yes {
		stopped, err := c.confirmStop(cmd.Context(), cmd.ErrOrStderr(), scope, item, withdrawEffect(item))
		if err != nil || !stopped {
			return err
		}
	}

	return c.withdrawDream(cmd, run, item, grantID)
}

// dreamStopEffect is what stopping does; withdrawEffect what withdrawing does.
const dreamStopEffect = "Brain makes no further model calls on your connection. A call already sent is paid " +
	"for: it finishes, and its suggestions are published unless something changed meanwhile, such as the " +
	"entries or the scope's settings."

func withdrawEffect(item *dreamHistoryRun) string {
	provider := "your provider"
	if item.Provider != "" {
		provider = terminalText(item.Provider)
	}

	return "Brain makes no further model calls on your connection and publishes nothing more from this run. A " +
		"call already in progress may still finish, and " + provider + " may bill it."
}

// endDream asks Brain to make no further call in the run, keeping what its
// calls already sent were paid for. A Brain without that is said so, and
// withdrawing is offered, never done unasked.
func (c *brainCommands) endDream(
	cmd *cobra.Command, run *brainRun, request dreamStopRequest, item *dreamHistoryRun, grantID uuid.UUID,
) error {
	switch {
	case item.standIn && !item.unlisted && !brainHasSeries(cmd, run, item.OperationID):
		// A run of several calls is in history only once a call starts;
		// dream-series knows it from the start.
		return c.offerWithdraw(cmd, run, request, item, grantID, "Brain's history doesn't list this run, and "+
			"Brain may never have received it, so hep can't ask Brain to stop it. Nothing was stopped.")
	case !brainclient.ValidID(item.OperationID):
		return c.offerWithdraw(cmd, run, request, item, grantID, "Brain didn't name this run's operation, so "+
			"hep can't ask it to stop the run. Nothing was stopped.")
	}

	if !request.yes {
		stopped, err := c.confirmStop(cmd.Context(), cmd.ErrOrStderr(), request.scope, item, dreamStopEffect)
		if err != nil || !stopped {
			return err
		}
	}

	body, err := sonic.Marshal(struct {
		OperationID string `json:"operation_id"`
	}{strings.ToLower(item.OperationID)})
	if err != nil {
		return err
	}

	result, err := run.jsonExchange(cmd.Context(), http.MethodPost, "/v1/dream-stop", body)

	problem, refused := errors.AsType[*brainclient.Problem](err)

	switch {
	case err == nil:
	case refused && problem.Status == http.StatusNotFound && item.unlisted:
		// dream-series exists, so dream-stop does: Brain doesn't know the
		// run.
		return c.offerWithdraw(cmd, run, request, item, grantID, "Brain doesn't know this run and may never "+
			"have received it, so nothing was stopped.")
	case refused && problem.Status == http.StatusNotFound:
		// The run is the caller's and in progress, so a Brain that knows
		// dream-stop answers its state; a 404 is a Brain from before it.
		return c.offerWithdraw(cmd, run, request, item, grantID, "This Brain can't stop a run and keep what was "+
			"already paid for yet, and nothing was stopped.")
	case refused && problem.Code == "person_token_required":
		return errDreamGrantKey
	case refused && problem.Code == "pilot_stopped":
		return c.offerWithdraw(cmd, run, request, item, grantID, "hepos Brain is stopped, so it can't stop the "+
			"run, and nothing was stopped.")
	default:
		return brainError(err, run.profile.Name)
	}

	var answer struct {
		State string `json:"state"`
	}
	if sonic.Unmarshal(result.Body, &answer) != nil {
		return brainclient.ErrResponse
	}

	message := map[string]string{
		"stopped": "Run stopped. Brain makes no further calls; what its calls published stays.",
		"stopping": "Stopping. Brain makes no further calls; the call in flight is already paid for, and its " +
			"suggestions are published when it finishes, unless something changed meanwhile, such as the " +
			"entries or the scope's settings.",
		"ended": "This run had already ended. Nothing else to stop.",
	}[answer.State]
	if message == "" {
		return brainclient.ErrResponse
	}

	return printDreamStop(cmd, item, grantID, answer.State, message)
}

// seriesDreamRun reads the run of several calls its starter began with
// operation id: dream-series answers it to the starter only, so a 404 is a
// run that isn't theirs, or none.
func seriesDreamRun(cmd *cobra.Command, run *brainRun, id string) (*dreamHistoryRun, error) {
	body, err := sonic.Marshal(dreamSeriesQuery{OperationID: id})
	if err != nil {
		return nil, err
	}

	res, err := run.jsonExchange(cmd.Context(), http.MethodPost, "/v1/dream-series", body)
	if problem, ok := errors.AsType[*brainclient.Problem](err); ok && problem.Status == http.StatusNotFound {
		// Brain may never have received the run, or lists it no longer
		// because the starter can't read its scopes: their grant still
		// finds it.
		return unlistedDreamRun(cmd, run, id)
	}

	if err != nil {
		return nil, dreamReadError(err, run)
	}

	var page dreamSeriesPage
	if sonic.Unmarshal(res.Body, &page) != nil || len(page.Series) != 1 {
		return nil, brainclient.ErrResponse
	}

	series := &page.Series[0]

	return &dreamHistoryRun{
		OperationID: id, StartedAt: series.StartedAt, Outcome: series.Outcome, Kind: series.Kind,
		Initiator: &struct {
			ID string `json:"id"`
		}{series.Initiator.ID},
		Provider: series.Provider, ConnectionLabel: series.ConnectionLabel, GrantID: series.GrantID,
		SeriesID: series.SeriesID,
	}, nil
}

// unlistedDreamRun finds the run by the person's grant for operation id,
// over one scope (brain.dream:<scope id>:id) or several
// (brain.dream:workspace:id), among their newest 100.
func unlistedDreamRun(cmd *cobra.Command, run *brainRun, id string) (*dreamHistoryRun, error) {
	person, token, err := dreamPerson(cmd.Context(), run, run.session.Workspace)
	if err != nil {
		return nil, err
	}

	grants, err := person.ListRunGrants(cmd.Context(), token, uuid.MustParse(run.session.Workspace),
		accountapi.RunGrantFilter{})
	if refusal, ok := errors.AsType[*accountapi.Error](err); ok && refusal.Status == http.StatusUnauthorized {
		return nil, errDreamStopSignIn(run)
	}

	if err != nil {
		return nil, exit.New(exit.Failure, "Brain doesn't list run "+id+" for you, and hep couldn't check your "+
			"permissions at hepos Accounts; try again")
	}

	suffix := ":" + strings.ToLower(id)

	for _, grant := range grants {
		if !strings.HasPrefix(grant.Operation, "brain.dream:") || !strings.HasSuffix(grant.Operation, suffix) {
			continue
		}

		outcome := "complete"
		if grant.State == accountapi.RunGrantOpen {
			outcome = "queued"
		}

		return &dreamHistoryRun{
			OperationID: id, Outcome: outcome, Kind: "personal", GrantID: grant.ID.String(),
			Initiator: &struct {
				ID string `json:"id"`
			}{grant.UserID.String()},
			standIn: true, unlisted: true,
		}, nil
	}

	return nil, exit.New(exit.NotFound, "no run "+id+" that you started: Brain doesn't list it to you, and "+
		"none of your latest permissions at hepos Accounts is for it")
}

// brainHasSeries reports whether Brain holds a run of several calls started
// with operation id. Any failure, a Brain without dream-series included, is
// no.
func brainHasSeries(cmd *cobra.Command, run *brainRun, id string) bool {
	body, err := sonic.Marshal(dreamSeriesQuery{OperationID: strings.ToLower(id)})
	if err != nil {
		return false
	}

	res, err := run.jsonExchange(cmd.Context(), http.MethodPost, "/v1/dream-series", body)
	if err != nil {
		return false
	}

	var page dreamSeriesPage

	return sonic.Unmarshal(res.Body, &page) == nil && len(page.Series) == 1
}

// offerWithdraw says why the run wasn't stopped and offers withdrawing its
// permission instead: in a terminal it asks, otherwise it names the command.
func (c *brainCommands) offerWithdraw(
	cmd *cobra.Command, run *brainRun, request dreamStopRequest, item *dreamHistoryRun, grantID uuid.UUID,
	why string,
) error {
	command := "hep brain dream-stop " + request.id + " --withdraw --env " + run.profile.Name
	if request.scope != "" {
		command = "hep brain dream-stop " + request.id + " --scope " + request.scope + " --withdraw --env " +
			run.profile.Name
	}

	if !c.interactive() {
		return exit.New(exit.Blocked, why+" To stop it anyway, withdraw your permission for it: "+
			withdrawEffect(item)+" Run `"+command+"`.")
	}

	w := cmd.ErrOrStderr()
	fmt.Fprintln(w, why)
	fmt.Fprintln(w, withdrawEffect(item))

	withdraw, err := c.env.confirm(cmd.Context(), w, "Withdraw your permission for this run instead?")
	if err != nil {
		return err
	}

	if !withdraw {
		return exit.New(exit.OK, "cancelled; the run keeps going")
	}

	return c.withdrawDream(cmd, run, item, grantID)
}

// withdrawDream withdraws the run's permission at hepos Accounts: no further
// call, and nothing more published.
func (c *brainCommands) withdrawDream(
	cmd *cobra.Command,
	run *brainRun,
	item *dreamHistoryRun,
	grantID uuid.UUID,
) error {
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
	ctx context.Context, w io.Writer, scope string, item *dreamHistoryRun, effect string,
) (bool, error) {
	// A run history doesn't list yet is known only by its operation ID.
	about := "operation " + terminalText(item.OperationID)
	if started := dreamStarted(item.StartedAt); started != "-" {
		about = "started " + started + " on " + item.connection()
	}

	fmt.Fprintln(w, effect)

	if scope == "" {
		scope = "all its scopes"
	}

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
		}{
			state == accountapi.RunGrantRevoked || state == "stopped", item.RunID, item.OperationID, grant.String(),
			state,
		})
	}

	_, err := fmt.Fprintln(cmd.OutOrStdout(), message)

	return err
}
