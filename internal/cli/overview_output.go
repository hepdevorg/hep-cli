package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

const (
	// overviewWidth is the most columns of a text line, unless one part of it
	// is longer.
	overviewWidth  = 60
	overviewIndent = "           "
)

// overviewPeriods are the Gateway's budget periods, as text says them.
var overviewPeriods = map[string]string{
	"day": "daily ", "week": "weekly ", "month": "monthly ", "lifetime": "lifetime ",
}

func printOverview(cmd *cobra.Command, report *overviewReport) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, report)
	}

	var b strings.Builder

	signIn := "sign in: hep login --env " + report.Env

	switch workspace := report.Workspace; {
	case report.noWorkspace:
		signIn = "pick a workspace: hep workspaces list --env " + report.Env

		fmt.Fprintf(&b, "No workspace selected · %s\n", report.Env)
	case workspace != nil:
		// The sign-in is there, so a refusal is about one product.
		signIn = "no access with this sign-in"

		fmt.Fprintf(&b, "%s · %s\n", first(workspace.Name, workspace.ID), report.Env)
	default:
		fmt.Fprintf(&b, "hepos · %s\n", report.Env)
	}

	section := func(name, state, link string, parts []string) {
		switch state {
		case overviewOK:
		case overviewSignedOut:
			parts = []string{signIn}
		case overviewUnsupported:
			parts = []string{"not offered by the service yet"}
		default:
			parts = []string{"no answer; try again later"}
		}

		writeOverviewSection(&b, name, parts, link)
	}

	section("Spending", report.Spending.State, report.Spending.URL, report.Spending.text())
	section("Approvals", report.Approvals.State, report.Approvals.URL, report.Approvals.text())
	section("Brain", report.Brain.State, report.Brain.URL, report.Brain.text())
	section("Todo", report.Todo.State, report.Todo.URL, report.Todo.text())

	_, err := io.WriteString(cmd.OutOrStdout(), b.String())

	return err
}

// writeOverviewSection writes one section: its parts on one line, wrapped only
// past overviewWidth, then its link.
func writeOverviewSection(b *strings.Builder, name string, parts []string, link string) {
	const separator = " · "

	fmt.Fprintf(b, "%-*s", len(overviewIndent), name)

	column := len(overviewIndent)

	for i, part := range parts {
		width := utf8.RuneCountInString(part)

		switch {
		case i == 0:
		case column+utf8.RuneCountInString(separator)+width > overviewWidth:
			b.WriteString("\n" + overviewIndent)

			column = len(overviewIndent)
		default:
			b.WriteString(separator)

			column += utf8.RuneCountInString(separator)
		}

		b.WriteString(part)

		column += width
	}

	b.WriteString("\n" + overviewIndent + link + "\n")
}

func (s *overviewSpending) text() []string {
	var parts []string

	if s.Today != "" {
		parts = append(parts, shortUSD(s.Today)+" today")
	}

	if s.Month != "" {
		parts = append(parts, shortUSD(s.Month)+" this month")
	} else {
		parts = append(parts, "this month's charges are not known yet")
	}

	if s.Unpriced > 0 {
		parts = append(parts, counted(s.Unpriced, "request", "requests")+" without a known charge")
	}

	for _, kind := range [...]struct{ id, text string }{{"own", "your"}, {"shared", "the shared"}} {
		// Only the budget that runs out first.
		var top *overviewBudget

		for i := range s.Budgets {
			budget := &s.Budgets[i]
			if budget.Kind == kind.id && budget.UsedPercent != nil &&
				(top == nil || *budget.UsedPercent > *top.UsedPercent) {
				top = budget
			}
		}

		if top != nil {
			part := fmt.Sprintf("%d%% of %s %sbudget", *top.UsedPercent, kind.text, overviewPeriods[top.Period])
			if top.Unpriced > 0 {
				part = "at least " + part
			}

			parts = append(parts, part)
		}
	}

	return parts
}

func (a *overviewApprovals) text() []string {
	switch {
	case a.Waiting == nil:
		return nil
	case *a.Waiting == 0:
		return []string{"none waiting for you"}
	default:
		return []string{grouped(int64(*a.Waiting)) + " waiting for you"}
	}
}

func (o *overviewBrain) text() []string {
	var parts []string

	if o.Entries != nil {
		parts = append(parts, counted(*o.Entries, "entry", "entries"))
	}

	if o.NeedsAttention != nil && *o.NeedsAttention != 0 {
		parts = append(parts, grouped(*o.NeedsAttention)+" need attention")
	}

	if o.Changed != nil {
		parts = append(parts, atLeast(*o.Changed, o.ChangedMore)+" changed in 7d")
	}

	if project := o.Project; project != nil && project.Exists != nil {
		if *project.Exists {
			parts = append(parts, "has project "+project.Slug)
		} else {
			parts = append(parts, "no project "+project.Slug+" you can read")
		}
	}

	if len(parts) == 0 {
		parts = append(parts, "no counts in its answer")
	}

	return parts
}

func (t *overviewTodo) text() []string {
	switch {
	case t.Decisions == nil:
		return nil
	case *t.Decisions == 0:
		return []string{"no open decisions in the workspace"}
	case *t.Decisions == 1 && !*t.More:
		return []string{"1 open decision in the workspace"}
	default:
		return []string{atLeast(*t.Decisions, t.More) + " open decisions in the workspace"}
	}
}

// counted is count with the noun that fits it.
func counted(count int64, one, many string) string {
	if count == 1 {
		return "1 " + one
	}

	return grouped(count) + " " + many
}

// atLeast is count, with a + when there may be more.
func atLeast(count int, more *bool) string {
	text := strconv.Itoa(count)
	if more != nil && *more {
		text += "+"
	}

	return text
}

// shortUSD is a report's amount to the cent.
func shortUSD(amount string) string {
	value, err := strconv.ParseFloat(amount, 64)

	switch {
	case err != nil:
		return "$" + amount
	case value > 0 && value < 0.01:
		return "under $0.01"
	default:
		return fmt.Sprintf("$%.2f", value)
	}
}
