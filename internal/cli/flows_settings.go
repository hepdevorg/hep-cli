package cli

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/hepdevorg/hepflows/client"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (f flowsCommands) triggers() *cobra.Command {
	group := f.command("triggers ID", "List a workflow's schedules and webhooks; add, rm, pause, resume", 1, 1,
		func(r *flowsRun, args []string) error {
			w, err := r.workflow(r.cmd.Context(), args[0])
			if err != nil {
				return err
			}

			triggers, err := r.api.ListTriggers(r.cmd.Context(), w.ID)
			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, map[string]any{"items": triggers})
			}

			table := tabwriter.NewWriter(r.cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprint(table, "KIND\tID\tWHEN\tSTATE\tNEXT\n")

			for _, t := range triggers {
				state, next, at := "on", "—", "—"
				if !t.Enabled {
					state = "paused"
				}

				switch {
				case t.Schedule != nil:
					at = flowsText(t.Schedule.Cron) + " " + flowsText(t.Schedule.Timezone)
					if t.Schedule.NextFireAt != nil {
						next = when(*t.Schedule.NextFireAt, t.Schedule.Timezone)
					}
				case t.Webhook != nil:
					at = flowsText(t.Webhook.Path)
				}

				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", t.Kind, flowsText(t.ID), at, state, next)
			}

			fmt.Fprint(table, "manual\t—\tconsole, CLI, MCP, API\ton\t—\n")

			return table.Flush()
		})
	group.AddCommand(f.triggerAdd(), f.triggerRemove(), f.triggerEnable("pause", false),
		f.triggerEnable("resume", true))

	return group
}

func (f flowsCommands) triggerAdd() *cobra.Command {
	var (
		cron, zone, input string
		webhook, paused   bool
	)

	cmd := f.command("add ID (--cron EXPR --tz ZONE | --webhook)", "Add a schedule or a webhook", 1, 1,
		func(r *flowsRun, args []string) error {
			in := client.TriggerCreate{Kind: "webhook"}

			if paused {
				enabled := false
				in.Enabled = &enabled
			}

			if !webhook {
				in.Kind, in.Schedule = "schedule", &client.ScheduleWrite{Cron: &cron, Timezone: &zone}

				raw, err := r.readInput(input)
				if err != nil {
					return err
				}

				if raw != nil {
					in.Input = raw
				}
			} else if r.env.Terminal != nil && r.env.Terminal(r.env.Stdout) {
				// Its signing secret is answered once, and hep never prints a
				// secret to a terminal.
				return exit.New(exit.Blocked, "a webhook's signing secret is shown only once, and hep never "+
					"prints a secret to a terminal: send the output to your secret store or a private file, "+
					"for example hep flows triggers add ID --webhook --json > webhook.json")
			}

			w, err := r.workflow(r.cmd.Context(), args[0])
			if err != nil {
				return err
			}

			t, err := r.api.CreateTrigger(r.cmd.Context(), w.ID, in)
			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, t)
			}

			if t.Webhook != nil {
				r.print("Added webhook %s: POST %s\nSigning secret: %s\n", flowsText(t.ID), flowsText(t.Webhook.Path),
					t.Webhook.Secret)

				return nil
			}

			r.print("Added schedule %s: %s %s.\n", flowsText(t.ID), cron, zone)

			if t.Schedule != nil && len(t.Schedule.NextFireTimes) != 0 {
				next := make([]string, 0, 3)
				for _, at := range t.Schedule.NextFireTimes[:min(3, len(t.Schedule.NextFireTimes))] {
					next = append(next, when(at, zone))
				}

				r.print("Next: %s\n", strings.Join(next, ", "))
			}

			return nil
		})
	flags := cmd.Flags()
	flags.StringVar(&cron, "cron", "", "Cron expression of a schedule (5 fields)")
	flags.StringVar(&zone, "tz", "UTC", "IANA time zone of the schedule")
	flags.StringVar(&input, "input", "", "Input of each scheduled run: JSON, @file or @- (stdin)")
	flags.BoolVar(&webhook, "webhook", false, "Add a webhook instead of a schedule")
	flags.BoolVar(&paused, "paused", false, "Add it paused")

	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if webhook == (cron != "") || (webhook && (cmd.Flags().Changed("tz") || input != "")) {
			return exit.New(exit.Usage, "add either --cron (with --tz, --input) or --webhook")
		}

		return nil
	}

	return cmd
}

func (f flowsCommands) triggerRemove() *cobra.Command {
	return f.command("rm ID TRIGGER", "Delete a trigger and its history", 2, 2,
		func(r *flowsRun, args []string) error {
			w, err := r.workflow(r.cmd.Context(), args[0])
			if err != nil {
				return err
			}

			if err = r.api.DeleteTrigger(r.cmd.Context(), w.ID, args[1]); err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, map[string]any{"deleted": args[1]})
			}

			r.print("Deleted trigger %s.\n", flowsText(args[1]))

			return nil
		})
}

func (f flowsCommands) triggerEnable(verb string, enabled bool) *cobra.Command {
	short := "Pause a trigger"
	if enabled {
		short = "Resume a paused trigger"
	}

	return f.command(verb+" ID TRIGGER", short, 2, 2, func(r *flowsRun, args []string) error {
		w, err := r.workflow(r.cmd.Context(), args[0])
		if err != nil {
			return err
		}

		t, err := r.api.UpdateTrigger(r.cmd.Context(), w.ID, args[1], client.TriggerUpdate{Enabled: &enabled})
		if err != nil {
			return err
		}

		if r.json() {
			return printJSON(r.cmd, t)
		}

		if !enabled {
			r.print("Paused %s %s.\n", t.Kind, flowsText(t.ID))

			return nil
		}

		r.print("Resumed %s %s.", t.Kind, flowsText(t.ID))

		if t.Schedule != nil && t.Schedule.NextFireAt != nil {
			r.print(" Next: %s", when(*t.Schedule.NextFireAt, t.Schedule.Timezone))
		}

		r.print("\n")

		return nil
	})
}

func (f flowsCommands) secrets() *cobra.Command {
	group := f.command("secrets", "List the workspace's secrets (names only); set, rm", 0, 0,
		func(r *flowsRun, _ []string) error {
			secrets, err := r.api.ListSecrets(r.cmd.Context())
			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, map[string]any{"items": secrets})
			}

			if len(secrets) == 0 {
				r.print("No secrets. Add one: hep flows secrets set NAME\n")

				return nil
			}

			table := tabwriter.NewWriter(r.cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprint(table, "NAME\tUPDATED\n")

			for _, s := range secrets {
				fmt.Fprintf(table, "%s\t%s\n", flowsText(s.Name), ago(r.now(), s.UpdatedAt))
			}

			return table.Flush()
		})
	group.AddCommand(f.secretSet(), f.secretRemove())

	return group
}

func (f flowsCommands) secretSet() *cobra.Command {
	return f.command("set NAME", "Set a secret, read from a no-echo prompt or stdin", 1, 1,
		func(r *flowsRun, args []string) error {
			value, err := r.readSecretValue(args[0])
			if err != nil {
				return err
			}

			s, err := r.api.PutSecret(r.cmd.Context(), args[0], value)
			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, s)
			}

			r.print("Saved secret %s.\n", flowsText(s.Name))

			return nil
		})
}

// readSecretValue reads a secret's value without echo on a terminal, or
// its first line from piped stdin. It is never taken from argv.
func (r *flowsRun) readSecretValue(name string) (string, error) {
	var (
		raw []byte
		err error
	)

	if r.env.Terminal != nil && r.env.Terminal(r.env.Stdin) {
		if r.env.ReadSecret == nil {
			return "", exit.New(exit.Blocked, "no terminal prompt is available; pipe the value on stdin")
		}

		raw, err = r.env.ReadSecret("Value of " + flowsText(name) + ": ")
	} else {
		line, readErr := bufio.NewReader(io.LimitReader(r.cmd.InOrStdin(), 64<<10)).ReadString('\n')
		if readErr != nil && readErr != io.EOF {
			err = readErr
		}

		raw = []byte(strings.TrimRight(line, "\r\n"))
	}

	if err != nil {
		return "", err
	}

	if len(raw) == 0 {
		return "", exit.New(exit.Usage, "the secret's value is empty")
	}

	return string(raw), nil
}

func (f flowsCommands) secretRemove() *cobra.Command {
	return f.command("rm NAME", "Delete a secret", 1, 1, func(r *flowsRun, args []string) error {
		if err := r.api.DeleteSecret(r.cmd.Context(), args[0]); err != nil {
			return err
		}

		if r.json() {
			return printJSON(r.cmd, map[string]any{"deleted": args[0]})
		}

		r.print("Deleted secret %s.\n", flowsText(args[0]))

		return nil
	})
}

func (f flowsCommands) usage() *cobra.Command {
	var (
		filter   client.UsageFilter
		workflow string
	)

	cmd := f.command("usage", "Metered usage per workflow and day (UTC)", 0, 0, func(r *flowsRun, _ []string) error {
		ctx := r.cmd.Context()

		if workflow != "" {
			w, err := r.workflow(ctx, workflow)
			if err != nil {
				return err
			}

			filter.WorkflowID = w.ID
		}

		u, err := r.api.GetUsage(ctx, filter)
		if err != nil {
			return err
		}

		if r.json() {
			return printJSON(r.cmd, u)
		}

		names := map[string]string{}

		if len(u.Items) != 0 {
			workflows, err := r.api.ListWorkflows(ctx, "")
			if err != nil {
				return err
			}

			for _, w := range workflows {
				names[w.ID] = w.Slug
			}
		}

		r.print("Usage %s to %s (UTC)\n", u.From, u.To)

		table := tabwriter.NewWriter(r.cmd.OutOrStdout(), 0, 0, 2, ' ', tabwriter.AlignRight)
		fmt.Fprint(table, "DAY\tWORKFLOW\tRUNS\tTEST RUNS\tSTEPS\tMODEL TOKENS\tCHARGE\t\n")

		for _, d := range u.Items {
			name := names[d.WorkflowID]
			if name == "" {
				name = d.WorkflowID
			}

			fmt.Fprintf(table, "%s\t%s\t%s\n", d.Day, flowsText(name), usageCells(d.UsageTotals))
		}

		fmt.Fprintf(table, "Total\t\t%s\n", usageCells(u.Totals))

		return table.Flush()
	})
	flags := cmd.Flags()
	flags.StringVar(&filter.From, "from", "", "First UTC day, YYYY-MM-DD (default: 30 days ago)")
	flags.StringVar(&filter.To, "to", "", "Last UTC day, YYYY-MM-DD (default: today)")
	flags.StringVar(&workflow, "workflow", "", "Only this workflow (ID or slug)")

	return cmd
}

func usageCells(t client.UsageTotals) string {
	return strconv.FormatInt(t.Runs, 10) + "\t" + strconv.FormatInt(t.TestRuns, 10) + "\t" +
		strconv.FormatInt(t.Steps, 10) + "\t" + strconv.FormatInt(t.LLMTokens, 10) + "\t" +
		charge(t.ChargeMicros) + "\t"
}

// charge is micro-dollars as "$0.00".
func charge(micros int64) string {
	return "$" + strconv.FormatFloat(float64(micros)/1e6, 'f', 2, 64)
}
