package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/spf13/cobra"

	accountapi "github.com/hepdevorg/hep-cli/pkg/accounts"
	brainclient "github.com/hepdevorg/hep-cli/pkg/brain"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// subject is the signed-in person's user ID, or "" with a key.
func (r *brainRun) subject() string {
	if r.session == nil {
		return ""
	}

	return r.session.Subject
}

type dreamAmount struct {
	Calls        int64 `json:"calls"`
	OutputTokens int64 `json:"output_tokens"`
}

// dreamHistoryRun reads both shapes of a history item: today's (kind,
// initiator, cap, used, workspace_charge, outcome) and the older one, which
// has only status and the usage in result.
type dreamHistoryRun struct {
	RunID       string `json:"run_id"`
	OperationID string `json:"operation_id"`
	StartedAt   string `json:"started_at"`
	Status      string `json:"status"`
	Outcome     string `json:"outcome"`
	EndedReason string `json:"ended_reason"`
	Kind        string `json:"kind"`
	Initiator   *struct {
		ID string `json:"id"`
	} `json:"initiator"`
	Provider        string          `json:"provider"`
	ConnectionLabel string          `json:"connection_label"`
	GrantID         string          `json:"grant_id"`
	Model           string          `json:"model"`
	Cap             *dreamAmount    `json:"cap"`
	Used            *dreamAmount    `json:"used"`
	WorkspaceCharge json.RawMessage `json:"workspace_charge"`
	Applied         []any           `json:"applied"`
	Result          struct {
		Suggestions []any `json:"suggestions"`
		Usage       struct {
			Calls        int64  `json:"calls"`
			OutputTokens int64  `json:"output_tokens"`
			ChargeMicros *int64 `json:"charge_micros"`
		} `json:"usage"`
	} `json:"result"`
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

var dreamEndedReasons = map[string]string{
	"policy_off":         "dreaming turned off",
	"policy_paused":      "dreaming paused",
	"connection_refused": "connection refused the call",
	"cap_reached":        "cap reached",
	"grant_closed":       "permission withdrawn or lapsed",
}

func (r *dreamHistoryRun) outcomeText() string {
	outcome := r.outcome()
	if outcome == "" {
		return "-"
	}

	text := strings.ToUpper(outcome[:1]) + outcome[1:]
	if reason, ok := dreamEndedReasons[r.EndedReason]; ok {
		text += " (" + reason + ")"
	} else if r.EndedReason != "" {
		text += " (" + r.EndedReason + ")"
	}

	return terminalText(text)
}

func amountText(used, limit int64, capped bool) string {
	if !capped {
		return grouped(used)
	}

	return grouped(used) + " of " + grouped(limit)
}

func (r *dreamHistoryRun) usage() (calls, tokens string) {
	used := dreamAmount{Calls: r.Result.Usage.Calls, OutputTokens: r.Result.Usage.OutputTokens}
	if r.Used != nil {
		used = *r.Used
	}

	var limit dreamAmount
	if r.Cap != nil {
		limit = *r.Cap
	}

	return amountText(used.Calls, limit.Calls, r.Cap != nil), amountText(used.OutputTokens, limit.OutputTokens,
		r.Cap != nil)
}

// charge is the workspace charge. Unknown is never shown as zero.
func (r *dreamHistoryRun) charge() string {
	const unknown = "not yet known"

	if len(r.WorkspaceCharge) == 0 {
		if r.Result.Usage.ChargeMicros == nil {
			return unknown
		}

		return usd(*r.Result.Usage.ChargeMicros)
	}

	var charge *struct {
		AmountMicros int64  `json:"amount_micros"`
		Currency     string `json:"currency"`
	}
	if sonic.Unmarshal(r.WorkspaceCharge, &charge) != nil || charge == nil || charge.Currency != "USD" {
		return unknown
	}

	return usd(charge.AmountMicros)
}

func (r *dreamHistoryRun) initiator(subject string) string {
	switch {
	case r.Initiator == nil || r.Initiator.ID == "":
		return "-"
	case subject != "" && r.Initiator.ID == subject:
		return "you"
	default:
		return terminalText(r.Initiator.ID)
	}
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

func (r *dreamHistoryRun) result() string {
	if r.inProgress() {
		return "-"
	}

	text := strconv.Itoa(len(r.Result.Suggestions)) + " suggestion"
	if len(r.Result.Suggestions) != 1 {
		text += "s"
	}

	if len(r.Applied) == 0 {
		return text + ", nothing published"
	}

	return text + ", " + strconv.Itoa(len(r.Applied)) + " applied"
}

func dreamStarted(at string) string {
	started, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return "-"
	}

	return started.Local().Format("2006-01-02 15:04")
}

func printDreamHistory(cmd *cobra.Command, data []byte, subject string) error {
	var page dreamHistoryPage
	if sonic.Unmarshal(data, &page) != nil {
		return brainclient.ErrResponse
	}

	out := cmd.OutOrStdout()

	if len(page.Runs) == 0 {
		_, err := fmt.Fprintln(out, "No runs yet. Runs appear here when Brain finds changed activity for this scope.")

		return err
	}

	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "RUN ID\tSTARTED\tOUTCOME\tPAID BY\tSTARTED BY\tCONNECTION\tMODEL\tCALLS\tOUTPUT TOKENS\t"+
		"WORKSPACE CHARGE\tRESULT")

	personal := false

	for i := range page.Runs {
		run := &page.Runs[i]
		personal = personal || run.personal()

		paidBy := "workspace"
		if run.personal() {
			paidBy = "initiator"
		}

		model := "-"
		if run.Model != "" {
			model = terminalText(run.Model)
		}

		calls, tokens := run.usage()

		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", terminalText(run.RunID),
			dreamStarted(run.StartedAt), run.outcomeText(), paidBy, run.initiator(subject), run.connection(), model,
			calls, tokens, run.charge(), run.result())
	}

	if err := table.Flush(); err != nil {
		return err
	}

	if personal {
		fmt.Fprintln(out, "Runs paid by their initiator are billed to that person's own provider account; hepos "+
			"can't see that cost. Their workspace charge is only the hepos request fee.")
	}

	if page.Next != "" {
		fmt.Fprintf(out, "Older runs: --before %s\n", terminalText(page.Next))
	}

	return nil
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
// operation ID.
func findDreamRun(cmd *cobra.Command, run *brainRun, scope, id string) (*dreamHistoryRun, error) {
	seen := make(brainCursors)
	query := brainDreamRead{Scope: scope}

	for {
		body, err := sonic.Marshal(query)
		if err != nil {
			return nil, err
		}

		data, err := run.postMemory(cmd, "dream-history", body)
		if err != nil {
			return nil, err
		}

		var page dreamHistoryPage
		if sonic.Unmarshal(data, &page) != nil || page.Runs == nil {
			return nil, brainclient.ErrResponse
		}

		for i := range page.Runs {
			if strings.EqualFold(page.Runs[i].RunID, id) || strings.EqualFold(page.Runs[i].OperationID, id) {
				return &page.Runs[i], nil
			}
		}

		if page.Next == "" {
			return nil, exit.New(exit.NotFound, "no run "+id+" in this scope's dream history")
		}

		if err := seen.record(page.Next); err != nil {
			return nil, err
		}

		query.Before = page.Next
	}
}

func (c *brainCommands) stopDream(cmd *cobra.Command, run *brainRun, scope, id string, yes bool) error {
	item, err := findDreamRun(cmd, run, scope, id)
	if err != nil {
		return err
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
		stopped, err := c.confirmStop(cmd.ErrOrStderr(), scope, item)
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
		return exit.New(exit.Auth, "hepos Accounts didn't accept your sign-in. Sign in again with `hep login --env "+
			run.profile.Name+"`, then stop the run.")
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

func (c *brainCommands) confirmStop(w io.Writer, scope string, item *dreamHistoryRun) (bool, error) {
	provider := "your provider"
	if item.Provider != "" {
		provider = terminalText(item.Provider)
	}

	fmt.Fprintf(w, "Stop this run? %s · started %s on %s\nBrain makes no further model calls on your connection "+
		"and publishes nothing from this run. A call already in progress may still finish, and %s may bill it. "+
		"[y/N] ", scope, dreamStarted(item.StartedAt), item.connection(), provider)

	line, err := c.env.readLine()
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}

	if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
		return false, exit.New(exit.OK, "cancelled; the run keeps going")
	}

	return true, nil
}

func printDreamStop(cmd *cobra.Command, item *dreamHistoryRun, grant uuid.UUID, state, message string) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, struct {
			Stopped bool   `json:"stopped"`
			RunID   string `json:"run_id"`
			GrantID string `json:"grant_id"`
			State   string `json:"state,omitempty"`
		}{state == accountapi.RunGrantRevoked, item.RunID, grant.String(), state})
	}

	_, err := fmt.Fprintln(cmd.OutOrStdout(), message)

	return err
}
