package cli

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	client "github.com/hepdevorg/hep-cli/pkg/flows"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// Triggers are start nodes of the workflow definition (hepflows ADR 0003):
// the CLI adds or changes them only through the YAML, and operates the
// Active version's triggers by name.

func (f flowsCommands) triggers() *cobra.Command {
	group := f.command("triggers ID",
		"The active version's triggers with their state and next fire; add or change triggers in the definition",
		1, 1, func(r *flowsRun, args []string) error {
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
			fmt.Fprint(table, "NAME\tKIND\tVERIFY\tWHEN\tSTATE\tNEXT\n")

			for _, t := range triggers {
				verify, at, next := "—", "—", "—"

				switch {
				case t.Schedule != nil:
					at = terminalText(t.Schedule.Cron) + " " + terminalText(t.Schedule.Timezone)
					if t.Schedule.NextFireAt != nil {
						next = when(*t.Schedule.NextFireAt, t.Schedule.Timezone)
					}
				case t.Webhook != nil:
					verify, at = terminalText(t.Webhook.Verify), "POST "+terminalText(t.Webhook.Path)
				}

				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", terminalText(t.Name), terminalText(t.Kind), verify, at,
					triggerState(t), next)
			}

			fmt.Fprint(table, "manual\t—\t—\tconsole, CLI, MCP, API\ton\t—\n")

			return table.Flush()
		})
	group.AddCommand(triggerInDefinition("add"), triggerInDefinition("rm"), f.triggerPause(), f.triggerResume(),
		f.triggerRotate(), f.triggerDeliveries(), f.triggerFires())

	return group
}

// triggerState is "on", "paused", "off", or "no secret" for a webhook on
// that refuses deliveries until its secret is generated.
func triggerState(t client.Trigger) string {
	if t.State == "on" && t.Webhook != nil && t.Webhook.SecretStatus == "none" {
		return "no secret"
	}

	return terminalText(t.State)
}

// triggerInDefinition answers the removed `triggers add` and `triggers rm`:
// triggers are changed in the definition.
func triggerInDefinition(verb string) *cobra.Command {
	change := "add one under triggers in the YAML"
	if verb == "rm" {
		change = "remove it from triggers in the YAML"
	}

	return &cobra.Command{
		Use:                verb,
		Hidden:             true,
		FParseErrWhitelist: cobra.FParseErrWhitelist{UnknownFlags: true},
		Args:               cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, args []string) error {
			workflow := "ID"
			if len(args) != 0 && !strings.HasPrefix(args[0], "-") {
				workflow = terminalText(args[0])
			}

			return exit.New(exit.Usage, "triggers are part of the workflow definition: "+change+
				" (hep flows pull "+workflow+"), then version, test and promote it.")
		},
	}
}

func (f flowsCommands) triggerPause() *cobra.Command {
	return f.command("pause ID NAME", "Pause a trigger; it stays paused across promotions", 2, 2,
		func(r *flowsRun, args []string) error {
			w, err := r.workflow(r.cmd.Context(), args[0])
			if err != nil {
				return err
			}

			t, err := r.api.PauseTrigger(r.cmd.Context(), w.ID, args[1])
			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, t)
			}

			if t.Webhook != nil {
				r.print("Paused %s. Its deliveries start no run until you resume it.\n", terminalText(t.Name))

				return nil
			}

			r.print("Paused %s. Its fire times pass without a run until you resume it.\n", terminalText(t.Name))

			return nil
		})
}

func (f flowsCommands) triggerResume() *cobra.Command {
	return f.command("resume ID NAME", "Resume a paused trigger", 2, 2, func(r *flowsRun, args []string) error {
		w, err := r.workflow(r.cmd.Context(), args[0])
		if err != nil {
			return err
		}

		t, err := r.api.ResumeTrigger(r.cmd.Context(), w.ID, args[1])
		if err != nil {
			return err
		}

		if r.json() {
			return printJSON(r.cmd, t)
		}

		r.print("Resumed %s.", terminalText(t.Name))

		if t.Schedule != nil && t.Schedule.NextFireAt != nil {
			r.print(" Next: %s", when(*t.Schedule.NextFireAt, t.Schedule.Timezone))
		}

		r.print("\n")

		return nil
	})
}

func (f flowsCommands) triggerRotate() *cobra.Command {
	return f.command("rotate ID NAME",
		"Generate a webhook trigger's signing secret, shown once (only with --json, not to a terminal)", 2, 2,
		func(r *flowsRun, args []string) error {
			// The secret is answered once, and hep never prints a secret to a
			// terminal.
			if !r.json() || (r.env.Terminal != nil && r.env.Terminal(r.env.Stdout)) {
				return exit.New(exit.Blocked, "a webhook's signing secret is shown only once, and hep never "+
					"prints a secret to a terminal: send the output to your secret store or a private file, "+
					"for example hep flows triggers rotate WORKFLOW NAME --json > secret.json")
			}

			w, err := r.workflow(r.cmd.Context(), args[0])
			if err != nil {
				return err
			}

			t, err := r.api.RotateTriggerSecret(r.cmd.Context(), w.ID, args[1])
			if err != nil {
				return err
			}

			// The full delivery URL beside the secret: GitHub's Payload URL.
			out := struct {
				client.Trigger

				URL string `json:"url,omitempty"`
			}{Trigger: t}
			if t.Webhook != nil {
				out.URL = r.profile.FlowsHooks + t.Webhook.Path
			}

			return printJSON(r.cmd, out)
		})
}

func (f flowsCommands) triggerDeliveries() *cobra.Command {
	return f.command("deliveries ID NAME", "A webhook trigger's last deliveries", 2, 2,
		func(r *flowsRun, args []string) error {
			w, err := r.workflow(r.cmd.Context(), args[0])
			if err != nil {
				return err
			}

			page, err := r.api.ListDeliveries(r.cmd.Context(), w.ID, args[1], "", 0)
			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, page)
			}

			table := tabwriter.NewWriter(r.cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprint(table, "RECEIVED\tEVENT\tOUTCOME\tDELIVERY\tRUN\n")

			for _, d := range page.Items {
				event := "—"
				if d.Event != nil {
					event = terminalText(*d.Event)
				}

				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", d.ReceivedAt.UTC().Format("Mon 2 Jan 15:04"), event,
					triggerOutcome(d.Outcome, d.Reason), terminalText(d.Delivery), runOrDash(d.RunID))
			}

			return table.Flush()
		})
}

func (f flowsCommands) triggerFires() *cobra.Command {
	return f.command("fires ID NAME", "A schedule trigger's last fires", 2, 2, func(r *flowsRun, args []string) error {
		ctx := r.cmd.Context()

		w, err := r.workflow(ctx, args[0])
		if err != nil {
			return err
		}

		page, err := r.api.ListFires(ctx, w.ID, args[1], "", 0)
		if err != nil {
			return err
		}

		if r.json() {
			return printJSON(r.cmd, page)
		}

		// Fire times read in the schedule's own time zone.
		t, err := r.api.GetTrigger(ctx, w.ID, args[1])
		if err != nil {
			return err
		}

		zone := ""
		if t.Schedule != nil {
			zone = t.Schedule.Timezone
		}

		table := tabwriter.NewWriter(r.cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		fmt.Fprint(table, "FIRE TIME\tOUTCOME\tRUN\n")

		for _, fire := range page.Items {
			fmt.Fprintf(table, "%s\t%s\t%s\n", when(fire.FireAt, zone), triggerOutcome(fire.Outcome, fire.Reason),
				runOrDash(fire.RunID))
		}

		return table.Flush()
	})
}

// triggerOutcome is "admitted", or "skipped: ping" with its reason.
func triggerOutcome(what string, reason *string) string {
	if reason == nil || *reason == "" {
		return terminalText(what)
	}

	return terminalText(what) + ": " + terminalText(*reason)
}

func runOrDash(id *string) string {
	if id == nil {
		return "—"
	}

	return terminalText(*id)
}

// triggersOn prints, after a promotion or rollback, what the Active
// version's triggers do now: "Triggers on: weekdayMorning (schedule), …",
// the paused ones and how to generate a missing webhook secret. It is
// best-effort: the API already accepted the change, so a failed listing
// is only a note on stderr.
func (r *flowsRun) triggersOn(ctx context.Context, w client.Workflow) {
	triggers, err := r.api.ListTriggers(ctx, w.ID)
	if err != nil {
		fmt.Fprintf(r.cmd.ErrOrStderr(), "hep: could not list its triggers now; see them with hep flows triggers %s\n",
			terminalText(w.Slug))

		return
	}

	on, paused := make([]string, 0, len(triggers)), make([]string, 0, len(triggers))

	for _, t := range triggers {
		name := terminalText(t.Name)

		switch {
		case t.State == "paused":
			paused = append(paused, name)
		case t.State != "on":
		case t.Webhook != nil && t.Webhook.Verify == "github":
			on = append(on, name+" (GitHub webhook)")
		default:
			on = append(on, name+" ("+terminalText(t.Kind)+")")
		}
	}

	if len(on) != 0 {
		r.print("Triggers on: %s.\n", strings.Join(on, ", "))
	}

	if len(paused) != 0 {
		r.print("Still paused: %s.\n", strings.Join(paused, ", "))
	}

	for _, t := range triggers {
		if t.State == "on" && t.Webhook != nil && t.Webhook.SecretStatus == "none" {
			name := terminalText(t.Name)
			r.print(
				"webhook %s: no secret yet, generate one: hep flows triggers rotate %s %s --json > %s-secret.json\n",
				name,
				terminalText(w.Slug),
				name,
				kebab(name),
			)
		}
	}
}

// kebab is "issueOpened" as "issue-opened".
func kebab(name string) string {
	var b strings.Builder

	for i, c := range name {
		if c >= 'A' && c <= 'Z' {
			if i != 0 {
				b.WriteByte('-')
			}

			c += 'a' - 'A'
		}

		b.WriteRune(c)
	}

	return b.String()
}
