package cli

import (
	"strconv"

	"github.com/spf13/cobra"

	client "github.com/hepdevorg/hep-cli/pkg/flows"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// budgetExceeded is the API's code for a spent token budget, as a refusal
// and as a failed Run's error.
const budgetExceeded = "budget_exceeded"

func (f flowsCommands) budgets() *cobra.Command {
	group := f.command("budgets ID", "Show a workflow's token budgets, per run and per UTC day; set, clear", 1, 1,
		func(r *flowsRun, args []string) error {
			w, err := r.workflow(r.cmd.Context(), args[0])
			if err != nil {
				return err
			}

			return r.printBudgets(w, "")
		})
	group.AddCommand(f.budgetsSet(), f.budgetsClear())

	return group
}

func (f flowsCommands) budgetsSet() *cobra.Command {
	var (
		perRun, perDay string
		update         client.TokenBudgetsUpdate
	)

	cmd := f.command("set ID", "Set the token budgets you name; the other stays as it is", 1, 1,
		func(r *flowsRun, args []string) error { return r.updateBudgets(args[0], update) })
	// Text, not Int64Var: pflag would read 01000 as octal.
	cmd.Flags().StringVar(&perRun, "per-run", "", "How many `tokens` one run may use across its model steps")
	cmd.Flags().StringVar(&perDay, "per-day", "", "How many `tokens` the workflow's runs may use per UTC day")

	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		for _, budget := range []struct {
			flag, value string
			set         **client.Budget
		}{{"per-run", perRun, &update.PerRun}, {"per-day", perDay, &update.PerDay}} {
			if !cmd.Flags().Changed(budget.flag) {
				continue
			}

			tokens, err := strconv.ParseInt(budget.value, 10, 64)
			if err != nil || tokens < 1 {
				return exit.New(exit.Usage, "--"+budget.flag+" must be a whole number of at least 1; "+
					"remove the limit with `hep flows budgets clear ID --"+budget.flag+"`")
			}

			*budget.set = &client.Budget{Tokens: &tokens}
		}

		if update.PerRun == nil && update.PerDay == nil {
			return exit.New(exit.Usage, "name the token budget to set: --per-run N, --per-day N or both")
		}

		return nil
	}

	return cmd
}

func (f flowsCommands) budgetsClear() *cobra.Command {
	var perRun, perDay bool

	cmd := f.command("clear ID", "Remove the token budgets you name; the other stays as it is", 1, 1,
		func(r *flowsRun, args []string) error {
			var update client.TokenBudgetsUpdate

			if perRun {
				update.PerRun = &client.Budget{}
			}

			if perDay {
				update.PerDay = &client.Budget{}
			}

			return r.updateBudgets(args[0], update)
		})
	cmd.Flags().BoolVar(&perRun, "per-run", false, "Remove the limit per run")
	cmd.Flags().BoolVar(&perDay, "per-day", false, "Remove the limit per UTC day")

	cmd.PreRunE = func(*cobra.Command, []string) error {
		if !perRun && !perDay {
			return exit.New(exit.Usage, "name the token budget to remove: --per-run, --per-day or both")
		}

		return nil
	}

	return cmd
}

func (r *flowsRun) updateBudgets(ref string, update client.TokenBudgetsUpdate) error {
	w, err := r.workflow(r.cmd.Context(), ref)
	if err != nil {
		return err
	}

	if w.TokenBudgets == nil {
		return errNoBudgets()
	}

	w, err = r.api.UpdateWorkflow(r.cmd.Context(), w.ID, client.WorkflowUpdate{TokenBudgets: &update})
	if err != nil {
		return err
	}

	return r.printBudgets(w, "Saved. ")
}

// printBudgets prints w's token budgets, after done in text.
func (r *flowsRun) printBudgets(w client.Workflow, done string) error {
	if w.TokenBudgets == nil {
		return errNoBudgets()
	}

	if r.json() {
		return printJSON(r.cmd, struct {
			Workflow     string               `json:"workflow"`
			TokenBudgets *client.TokenBudgets `json:"token_budgets"`
		}{w.Slug, w.TokenBudgets})
	}

	r.print("%sToken budgets of %s: %s.\n", done, terminalText(w.Slug), budgetsText(w.TokenBudgets))

	return nil
}

// errNoBudgets refuses a server whose Workflows have no token_budgets:
// showing "no limit" would be a guess.
func errNoBudgets() error {
	return exit.New(exit.Blocked, "this hepos Flows server does not have token budgets yet")
}

// budgetsText is "200,000 per run, no limit per day (UTC)".
func budgetsText(b *client.TokenBudgets) string {
	limit := func(tokens *int64) string {
		if tokens == nil {
			return "no limit"
		}

		return grouped(*tokens)
	}

	return limit(b.PerRun) + " per run, " + limit(b.PerDay) + " per day (UTC)"
}

// budgetFailed reports whether run failed because a token budget is spent.
func budgetFailed(run client.Run) bool {
	return run.Status == "failed" && run.Error != nil && run.Error.Code == budgetExceeded
}

// budgetSpent is a Run of w refused or failed because a token budget is
// spent. The limits are left out: w was read before, and they may have
// changed since.
func budgetSpent(w client.Workflow) error {
	if w.TokenBudgets == nil {
		// A server from before workflow budgets counts per workspace.
		return &apiFailure{
			code: exit.Blocked, problem: budgetExceeded, message: "The workspace's token budget is spent.",
		}
	}

	slug := terminalText(w.Slug)

	show := slug
	if slug == "set" || slug == "clear" {
		// `budgets set` is the subcommand; the ID always names the workflow.
		show = w.ID
	}

	return &apiFailure{
		code: exit.Blocked, problem: budgetExceeded, next: "hep flows budgets " + show,
		message: "A token budget of the workflow " + slug + " is spent. See its budgets with `hep flows budgets " +
			show + "`. Change one with `hep flows budgets set " + slug + " --per-run N` or `--per-day N`, or remove " +
			"one with `hep flows budgets clear " + slug + " --per-run` or `--per-day`. The daily one starts again " +
			"at 00:00 UTC.",
	}
}
