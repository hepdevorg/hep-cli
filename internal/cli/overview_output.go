package cli

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/gateway"
	"github.com/hepdevorg/hep-cli/internal/style"
)

const (
	// overviewWidth is the most columns of a text line, unless one part of it
	// is longer.
	overviewWidth  = 60
	overviewIndent = "           "
	// overviewNearLimit is the used share of a budget, in percent, from which
	// it is worth a warning.
	overviewNearLimit = 90
)

// overviewPeriods are the Gateway's budget periods, as text says them.
var overviewPeriods = map[string]string{
	"day": "daily ", "week": "weekly ", "month": "monthly ", "lifetime": "lifetime ",
}

func (env *Env) printOverview(cmd *cobra.Command, report *overviewReport) error {
	if jsonOutput(cmd) {
		return printJSON(cmd, report)
	}

	var (
		b  strings.Builder
		st = env.styleOf(cmd.OutOrStdout())
	)

	signIn := "sign in: hep login --env " + report.Env

	switch workspace := report.Workspace; {
	case report.noWorkspace:
		signIn = "pick a workspace: hep workspaces list --env " + report.Env

		fmt.Fprintf(&b, "%s · %s\n", st.Warn("No workspace selected"), report.Env)
	case workspace != nil:
		// The sign-in is there, so a refusal is about one product.
		signIn = "no access with this sign-in"

		fmt.Fprintf(&b, "%s · %s\n", first(workspace.Name, workspace.ID), report.Env)
	default:
		fmt.Fprintf(&b, "%s · %s\n", st.Hepos(), report.Env)
	}

	section := func(name, state, link string, lines ...[]string) {
		switch state {
		case overviewOK:
		case overviewSignedOut:
			lines = [][]string{{st.Warn(signIn)}}
		case overviewUnsupported:
			lines = [][]string{{st.Note("not offered by the service yet")}}
		default:
			lines = [][]string{{st.Warn("no answer; try again later")}}
		}

		writeOverviewSection(&b, name, lines, link, style.Width(st.Label("💰", overviewIndent)))
	}

	section(st.Label("💰", "Spending"), report.Spending.State, report.Spending.URL,
		report.Spending.text(report.CheckedAt, st)...)
	section(st.Label("✅", "Approvals"), report.Approvals.State, report.Approvals.URL, report.Approvals.text())
	section(st.Label("🧠", "Brain"), report.Brain.State, report.Brain.URL, report.Brain.text(st))
	section(st.Label("📋", "Todo"), report.Todo.State, report.Todo.URL, report.Todo.text())
	section(st.Label("🧩", "Registry"), report.Registry.State, report.Registry.URL, report.Registry.text())
	section(st.Label("🔌", "MCP"), report.MCP.State, report.MCP.URL, report.MCP.text(st))

	_, err := io.WriteString(cmd.OutOrStdout(), b.String())

	return err
}

// writeOverviewSection writes one section: each of lines, its parts wrapped
// only past overviewWidth, then its link. Everything but name starts at the
// column margin.
func writeOverviewSection(b *strings.Builder, name string, lines [][]string, link string, margin int) {
	const separator = " · "

	indent := strings.Repeat(" ", margin)

	b.WriteString(name + indent[style.Width(name):])

	for number, parts := range lines {
		if number > 0 {
			b.WriteString("\n" + indent)
		}

		column := margin

		for i, part := range parts {
			width := style.Width(part)

			switch {
			case i == 0:
			case column+style.Width(separator)+width > overviewWidth:
				b.WriteString("\n" + indent)

				column = margin
			default:
				b.WriteString(separator)

				column += style.Width(separator)
			}

			b.WriteString(part)

			column += width
		}
	}

	b.WriteString("\n" + indent + link + "\n")
}

// text is what hepos charged today and this month, beside what the person's
// requests on their own and the workspace's keys cost by estimate: two bills,
// never one sum.
func (s *overviewSpending) text(now time.Time, st style.Style) [][]string {
	var (
		lines              [][]string
		today, month       *gateway.UsageTotals
		estimated, partial bool
	)

	if s.month == nil {
		return nil
	}

	if s.Usage != nil {
		today, month = s.Usage.Today, s.Usage.Month
	}

	// cost is an amount as people read it: at least so much when some requests
	// have no known one.
	cost := func(mark string, micros, unknown int64, usage *gateway.UsageTotals) string {
		if micros == 0 && unknown > 0 {
			if usage != nil && unknown >= *usage.Requests {
				return st.Warn("cost not known")
			}

			// The others can be free, or paid for in another way.
			return st.Warn("cost not known for " + counted(unknown, "request", "requests"))
		}

		amount := shortUSD(overviewDollars(micros))

		if unknown > 0 {
			partial = true

			if micros < usdCent {
				// "At least less than a cent" would say nothing.
				amount = usd(micros)
			}

			amount += "+"
		}

		// "About less than a cent" would say nothing.
		if strings.HasPrefix(amount, "<") {
			mark = ""
		}

		estimated = estimated || mark != ""

		return st.Amount(mark + amount)
	}

	line := func(when string, charged, unpriced int64, usage *gateway.UsageTotals) []string {
		parts := []string{when + ": " + st.Hepos() + " " + cost("", charged, unpriced, usage)}

		if micros, unknown := byokEstimate(usage); micros > 0 || unknown > 0 {
			parts = append(parts, "BYOK "+cost("~", micros, unknown, usage))
		}

		return parts
	}

	if s.today != nil {
		lines = append(lines, line("today", *s.today.Micros, *s.today.Unknown, today))
	}

	// The usage can start later than what hepos charged.
	since := ""
	if s.Usage != nil && s.Usage.Since.After(monthStart(now)) {
		since = "since " + s.Usage.Since.UTC().Format("Jan 2")
	}

	parts := line("month", *s.month.Micros, *s.month.Unknown, month)
	if len(parts) > 1 && since != "" {
		parts, since = append(parts, st.Note(since)), ""
	}

	lines = append(lines, parts)

	if month != nil && *month.Requests > 0 {
		used := []string{counted(*month.Requests, "request", "requests")}
		if since != "" {
			used = append(used, st.Note(since))
		}

		tokens, unknown := *month.Input.Count+*month.Output.Count, *month.Input.Unknown+*month.Output.Unknown

		switch {
		case tokens == 0 && unknown > 0:
			used = append(used, "tokens not known")
		case unknown > 0:
			partial = true

			used = append(used, shortCount(tokens)+"+ tokens")
		default:
			used = append(used, shortCount(tokens)+" tokens")
		}

		if len(s.Usage.Models) > 0 && s.Usage.Models[0].Model != "" {
			used = append(used, "top "+s.Usage.Models[0].Model)
		}

		lines = append(lines, used)
	}

	if budgets := s.budgetText(st); len(budgets) > 0 {
		lines = append(lines, budgets)
	}

	var marks []string
	if estimated {
		marks = append(marks, st.Note("~ estimate at list price"))
	}

	if partial {
		marks = append(marks, st.Note("+ at least this much"))
	}

	if len(marks) > 0 {
		lines = append(lines, marks)
	}

	return lines
}

// usdCent is one cent in micros.
const usdCent = 10_000

// byokEstimate is the estimated cost of the requests on the person's own and
// the workspace's keys, and how many of them have no estimate.
func byokEstimate(usage *gateway.UsageTotals) (micros, unknown int64) {
	if usage == nil {
		return 0, 0
	}

	own, workspace := usage.OwnConnectionEstimate, usage.WorkspaceKeyEstimate

	return *own.Micros + *workspace.Micros, *own.Unknown + *workspace.Unknown
}

func monthStart(now time.Time) time.Time {
	now = now.UTC()

	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// shortCount is n in thousands, millions or billions, to one decimal.
func shortCount(n int64) string {
	for _, unit := range [...]struct {
		size int64
		name string
	}{{1_000_000_000, "B"}, {1_000_000, "M"}, {1_000, "k"}} {
		// From here the number below rounds to 1.0 or more.
		if n >= unit.size-unit.size/2000 {
			return strconv.FormatFloat(float64(n)/float64(unit.size), 'f', 1, 64) + unit.name
		}
	}

	return strconv.FormatInt(n, 10)
}

func (s *overviewSpending) budgetText(st style.Style) []string {
	var parts []string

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

			if *top.UsedPercent >= overviewNearLimit {
				part = st.Warn(part)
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

func (o *overviewBrain) text(st style.Style) []string {
	var parts []string

	if o.Entries != nil {
		parts = append(parts, counted(*o.Entries, "entry", "entries"))
	}

	if o.NeedsAttention != nil && *o.NeedsAttention != 0 {
		parts = append(parts, st.Warn(grouped(*o.NeedsAttention)+" need attention"))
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

func (r *overviewRegistry) text() []string {
	if r.Skills == nil || r.Subagents == nil {
		return nil
	}

	if *r.Skills == 0 && *r.Subagents == 0 && !*r.More {
		return []string{"no approved skills or subagents"}
	}

	text := counted(int64(*r.Skills), "skill", "skills") + " and " +
		counted(int64(*r.Subagents), "subagent", "subagents") + " approved"
	if *r.More {
		text = "at least " + text
	}

	return []string{text}
}

func (m *overviewMCP) text(st style.Style) []string {
	if m.Connected == nil || m.NeedsYou == nil {
		return nil
	}

	parts := []string{atLeast(*m.Connected, m.More) + " connected"}
	if *m.NeedsYou > 0 {
		parts = append(parts, st.Warn(atLeast(*m.NeedsYou, m.More)+" waiting for you"))
	}

	return parts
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
		return "<$0.01"
	default:
		return fmt.Sprintf("$%.2f", value)
	}
}
