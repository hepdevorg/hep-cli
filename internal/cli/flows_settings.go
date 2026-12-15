package cli

import (
	"bufio"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	client "github.com/hepdevorg/hep-cli/pkg/flows"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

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
				fmt.Fprintf(table, "%s\t%s\n", terminalText(s.Name), ago(r.now(), s.UpdatedAt))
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

			r.print("Saved secret %s.\n", terminalText(s.Name))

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

		raw, err = r.env.ReadSecret("Value of " + terminalText(name) + ": ")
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

		r.print("Deleted secret %s.\n", terminalText(args[0]))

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

			fmt.Fprintf(table, "%s\t%s\t%s\n", d.Day, terminalText(name), usageCells(d.UsageTotals))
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
