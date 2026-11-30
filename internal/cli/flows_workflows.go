package cli

import (
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hepdevorg/hepflows/client"
	"github.com/spf13/cobra"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// flowsListed is one row of `hep flows ls`.
type flowsListed struct {
	client.Workflow
	LastRun *client.Run `json:"last_run"`
	NextRun *time.Time  `json:"next_run"`
	// NextZone is the time zone of the schedule that fires next.
	NextZone string `json:"next_run_timezone,omitempty"`
	Webhook  bool   `json:"webhook"`
}

func (f flowsCommands) list() *cobra.Command {
	var state string

	cmd := f.command("ls", "List workflows with state, active version, last and next run", 0, 0,
		func(r *flowsRun, _ []string) error {
			ctx := r.cmd.Context()

			workflows, err := r.api.ListWorkflows(ctx, state)
			if err != nil {
				return err
			}

			rows := make([]flowsListed, 0, len(workflows))

			for _, w := range workflows {
				row := flowsListed{Workflow: w.Workflow}

				page, err := r.api.ListRuns(ctx, client.RunFilter{WorkflowID: w.ID, Kind: "production", Limit: 1})
				if err != nil {
					return err
				}

				if len(page.Items) != 0 {
					row.LastRun = &page.Items[0]
				}

				triggers, err := r.api.ListTriggers(ctx, w.ID)
				if err != nil {
					return err
				}

				for _, t := range triggers {
					if !t.Enabled {
						continue
					}

					if t.Webhook != nil {
						row.Webhook = true
					}

					if t.Schedule != nil && t.Schedule.NextFireAt != nil &&
						(row.NextRun == nil || t.Schedule.NextFireAt.Before(*row.NextRun)) {
						row.NextRun, row.NextZone = t.Schedule.NextFireAt, t.Schedule.Timezone
					}
				}

				rows = append(rows, row)
			}

			if r.json() {
				return printJSON(r.cmd, map[string]any{"items": rows})
			}

			if len(rows) == 0 {
				r.print("No workflows. Create one in the console: %s\n", r.profile.FlowsConsole)

				return nil
			}

			table := tabwriter.NewWriter(r.cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprint(table, "WORKFLOW\tSTATE\tACTIVE\tLAST RUN\tNEXT RUN\t\n")

			for _, row := range rows {
				active, last, next, note := "—", "never", "—", ""
				if row.ActiveVersionNumber != nil {
					active = "v" + strconv.Itoa(*row.ActiveVersionNumber)
				} else {
					note = "not promoted"
				}

				if row.LastRun != nil {
					last = row.LastRun.Status + " " + ago(r.now(), row.LastRun.CreatedAt)
				}

				switch {
				case row.NextRun != nil && row.Webhook:
					next = when(*row.NextRun, row.NextZone) + ", and on webhook"
				case row.NextRun != nil:
					next = when(*row.NextRun, row.NextZone)
				case row.Webhook:
					next = "on webhook"
				}

				if row.CredentialWarning != nil {
					note = "! " + strings.ReplaceAll(*row.CredentialWarning, "_", " ")
				}

				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", flowsText(row.Slug), row.State, active, last, next, note)
			}

			return table.Flush()
		})
	cmd.Flags().StringVar(&state, "state", "", "Only workflows in this state: active, paused or archived")

	return cmd
}

func (f flowsCommands) get() *cobra.Command {
	return f.command("get ID", "Show a workflow", 1, 1, func(r *flowsRun, args []string) error {
		w, err := r.workflow(r.cmd.Context(), args[0])
		if err != nil {
			return err
		}

		if r.json() {
			return printJSON(r.cmd, w)
		}

		active := "none (not promoted)"
		if w.ActiveVersionNumber != nil {
			active = "v" + strconv.Itoa(*w.ActiveVersionNumber)
		}

		r.print("%s (%s)\nID: %s\nState: %s\nActive version: %s\nOwner: %s\n", flowsText(w.Name),
			flowsText(w.Slug), w.ID, w.State, active, flowsText(w.OwnerUserID))

		if w.PausedReason != nil {
			r.print("Paused: %s\n", strings.ReplaceAll(*w.PausedReason, "_", " "))
		}

		credential := "none"
		if w.Credential != nil {
			credential = flowsText(*w.Credential)
		}

		r.print("Credential: %s\n", credential)

		if w.CredentialWarning != nil {
			r.print("! %s\n", strings.ReplaceAll(*w.CredentialWarning, "_", " "))
		}

		if w.AutoRollback.Enabled {
			r.print("Automatic rollback: after %d failed runs\n", w.AutoRollback.After)
		} else {
			r.print("Automatic rollback: off\n")
		}

		return nil
	})
}

func (f flowsCommands) version() *cobra.Command {
	var message string

	cmd := f.command("version ID -m MESSAGE", "Save the draft as the next immutable version", 1, 1,
		func(r *flowsRun, args []string) error {
			ctx := r.cmd.Context()

			w, err := r.workflow(ctx, args[0])
			if err != nil {
				return err
			}

			v, err := r.api.CreateVersion(ctx, w.ID, message, nil)
			if client.IsCode(err, "draft_invalid") {
				return r.reportProblems(w.Slug, client.DetailsOf(err).Problems, true)
			}

			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, v)
			}

			r.print("Created v%d (%s).\nNothing runs it yet. Test it: hep flows test %s v%d\n", v.Number,
				shortDigest(v.Digest), flowsText(w.Slug), v.Number)

			return nil
		})
	cmd.Flags().StringVarP(&message, "message", "m", "", "What changed (required)")
	cmd.PreRunE = func(*cobra.Command, []string) error {
		if strings.TrimSpace(message) == "" {
			return exit.New(exit.Usage, "a version needs a message: -m \"what changed\"")
		}

		return nil
	}

	return cmd
}

// shortDigest is "sha256:" and the digest's first 12 hex digits.
func shortDigest(digest string) string {
	hex := strings.TrimPrefix(digest, "sha256:")
	if len(hex) > 12 {
		hex = hex[:12]
	}

	return "sha256:" + hex
}

func (f flowsCommands) promote() *cobra.Command {
	var reason string

	cmd := f.command("promote ID VERSION", "Make a tested version active", 2, 2,
		func(r *flowsRun, args []string) error {
			ctx := r.cmd.Context()

			number, err := parseVersion(args[1])
			if err != nil {
				return err
			}

			w, err := r.workflow(ctx, args[0])
			if err != nil {
				return err
			}

			in := client.PromotionRequest{Version: number}
			if reason != "" {
				in.OverrideReason = &reason
			}

			p, err := r.api.Promote(ctx, w.ID, in)
			if client.IsCode(err, "test_required") {
				test := "hep flows test " + flowsText(w.Slug) + " v" + strconv.Itoa(number)

				return &flowsFailure{
					code: exit.Blocked, problem: "test_required", next: test,
					message: "v" + strconv.Itoa(number) + " has no passing test run. Test it first: " + test +
						"\n(Owners and admins can promote without one: --override-reason \"…\")",
				}
			}

			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, p)
			}

			r.print("Promoted v%d%s.", p.ToVersion, was(p.FromVersion))

			if p.Kind == client.PromotionOverride {
				r.print(" Promoted without a passing test run; the reason is recorded.")
			}

			r.print(" You're recorded as accountable.\n")

			if err = r.triggersOn(ctx, w); err != nil {
				return err
			}

			if p.AutoRollback != nil && p.FromVersion != nil {
				r.print("Automatic rollback to v%d after %d failed runs.\n", *p.FromVersion, p.AutoRollback.After)
			}

			return nil
		})
	cmd.Flags().StringVar(&reason, "override-reason", "",
		"Promote without a passing test run (owners and admins; 10 to 2000 characters, recorded)")
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if n := len([]rune(reason)); cmd.Flags().Changed("override-reason") && (n < 10 || n > 2000) {
			return exit.New(exit.Usage, "--override-reason takes 10 to 2000 characters")
		}

		return nil
	}

	return cmd
}

// was is " (was v4)", or nothing without a previous version.
func was(from *int) string {
	if from == nil {
		return ""
	}

	return " (was v" + strconv.Itoa(*from) + ")"
}

func (f flowsCommands) rollback() *cobra.Command {
	return f.command("rollback ID", "Promote the previous active version again", 1, 1,
		func(r *flowsRun, args []string) error {
			ctx := r.cmd.Context()

			w, err := r.workflow(ctx, args[0])
			if err != nil {
				return err
			}

			p, err := r.api.Rollback(ctx, w.ID)
			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, p)
			}

			r.print("Rolled back to v%d%s. No test needed: v%d ran in production before.\n", p.ToVersion,
				was(p.FromVersion), p.ToVersion)

			if err = r.triggersOn(ctx, w); err != nil {
				return err
			}

			if p.FromVersion != nil {
				r.print("Runs in progress finish on v%d.\n", *p.FromVersion)
			}

			return nil
		})
}
