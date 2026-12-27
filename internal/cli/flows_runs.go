package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	client "github.com/hepdevorg/hep-cli/pkg/flows"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// flowsPoll is how often a followed Run is read again.
const flowsPoll = time.Second

// readInput reads --input: JSON, @file or @- for stdin.
func (r *flowsRun) readInput(value string) (json.RawMessage, error) {
	if value == "" {
		return nil, nil
	}

	raw := []byte(value)

	if name, ok := strings.CutPrefix(value, "@"); ok {
		var err error

		if name == "-" {
			raw, err = io.ReadAll(io.LimitReader(r.cmd.InOrStdin(), 1<<20))
		} else {
			var path string

			if path, err = r.env.path(name); err == nil {
				raw, err = os.ReadFile(path) //nolint:gosec // G304: the --input file the person named.
			}
		}

		if err != nil {
			return nil, exit.With(exit.Usage, fmt.Errorf("read --input: %w", err))
		}
	}

	if !sonic.Valid(raw) {
		return nil, exit.New(exit.Usage, "--input must be JSON, @file or @- (stdin)")
	}

	return json.RawMessage(raw), nil
}

func finished(status string) bool {
	return status == "succeeded" || status == "failed" || status == "canceled"
}

// follow reads the Run until it finishes, printing each step once as it is
// journaled when steps is set.
func (r *flowsRun) follow(ctx context.Context, id string, steps bool) (client.RunWithSteps, error) {
	printed := 0

	for {
		run, err := r.api.GetRun(ctx, id)
		if err != nil {
			return run, err
		}

		if steps && !r.json() {
			for ; printed < len(run.Steps); printed++ {
				r.print("  %s\n", stepLine(run.Steps[printed]))
			}
		}

		if finished(run.Status) {
			return run, nil
		}

		if err = r.sleep(ctx, flowsPoll); err != nil {
			return run, err
		}
	}
}

func stepMark(status string) string {
	switch status {
	case "succeeded":
		return "✓"
	case "failed":
		return "✕"
	default:
		return "–"
	}
}

// stepLine is one journaled step: mark, task, kind and duration.
func stepLine(s client.RunStep) string {
	name := s.Task
	if name == "" {
		name = s.Path
	}

	line := fmt.Sprintf("%s %-14s %-6s %8s", stepMark(s.Status), terminalText(name), terminalText(s.Kind),
		seconds(s.DurationMs))
	if s.Attempt > 1 {
		line += "  attempt " + strconv.Itoa(s.Attempt)
	}

	return line
}

// outcome is a finished Run's summary line.
func outcome(run client.Run) string {
	switch run.Status {
	case "succeeded":
		return "Succeeded in " + seconds(run.ActiveMs)
	case "canceled":
		return "Canceled after " + seconds(run.ActiveMs)
	default:
		line := "Failed in " + seconds(run.ActiveMs)
		if run.Error != nil {
			if run.Error.Code == budgetExceeded && strings.HasPrefix(run.Error.Title, budgetExceeded) {
				// Flows' title says which budget and how much of it is used.
				return line + ": " + terminalText(run.Error.Title)
			}

			line += ": " + terminalText(run.Error.Code)
			if run.Error.Step != nil && run.Error.Step.Title != "" {
				line += ", " + terminalText(run.Error.Step.Title)
			}
		}

		return line
	}
}

// runFailed is the error a finished Run of w ends the command with, nil when
// it succeeded.
func runFailed(w client.Workflow, run client.Run) error {
	switch {
	case run.Status == "succeeded":
		return nil
	case budgetFailed(run):
		return budgetSpent(w)
	}

	return &apiFailure{code: exit.Failure, problem: "run_" + run.Status, message: "The run " + run.Status + "."}
}

// versionLabel is "v6", or "the draft (revision 23)".
func versionLabel(run client.Run) string {
	if run.VersionNumber != nil {
		return "v" + strconv.Itoa(*run.VersionNumber)
	}

	if run.DraftRevision != nil {
		return "the draft (revision " + strconv.FormatInt(*run.DraftRevision, 10) + ")"
	}

	return "the draft"
}

// flowsTested is test's --json result.
type flowsTested struct {
	Run        string `json:"run"`
	Workflow   string `json:"workflow"`
	Version    *int   `json:"version"`
	Status     string `json:"status"`
	DurationMs int64  `json:"duration_ms"`
	Steps      int    `json:"steps"`
	Promotable bool   `json:"promotable"`
	URL        string `json:"url"`
}

func (f flowsCommands) test() *cobra.Command {
	var input string

	cmd := f.command("test ID [VERSION|draft]",
		"Start a test run and stream its steps (exit 1 if it fails, 6 if a budget is spent)", 1, 2,
		func(r *flowsRun, args []string) error {
			ctx := r.cmd.Context()

			in := client.TestRunStart{}

			if len(args) == 2 && args[1] != "draft" {
				number, err := parseVersion(args[1])
				if err != nil {
					return err
				}

				in.Version = number
			}

			raw, err := r.readInput(input)
			if err != nil {
				return err
			}

			if raw != nil {
				in.Input = raw
			}

			w, err := r.workflow(ctx, args[0])
			if err != nil {
				return err
			}

			started, err := r.api.StartTestRun(ctx, w.ID, in)
			if client.IsCode(err, "draft_invalid") {
				return r.reportProblems(w.Slug, client.DetailsOf(err).Problems, false)
			}

			if client.IsCode(err, budgetExceeded) {
				return budgetSpent(w)
			}

			if err != nil {
				return err
			}

			if !r.json() {
				r.print("Test run %s of %s\n", started.ID, versionLabel(started))
			}

			run, err := r.follow(ctx, started.ID, true)
			if err != nil {
				return err
			}

			if r.json() {
				err = printJSON(r.cmd, flowsTested{
					Run: run.ID, Workflow: w.Slug, Version: run.VersionNumber, Status: run.Status,
					DurationMs: run.ActiveMs, Steps: run.StepCount, URL: r.runURL(run.ID),
					Promotable: run.Status == "succeeded" && run.VersionNumber != nil,
				})
			} else {
				r.print("%s\n%s\n", strings.Replace(outcome(run.Run), "Succeeded", "Passed", 1), r.runURL(run.ID))
			}

			if err != nil {
				return err
			}

			return runFailed(w, run.Run)
		})
	cmd.Flags().StringVar(&input, "input", "", "Run input: JSON, @file or @- (stdin)")

	return cmd
}

func (f flowsCommands) run() *cobra.Command {
	var (
		input, dedupe string
		wait          bool
	)

	cmd := f.command("run ID", "Start a production run of the active version", 1, 1,
		func(r *flowsRun, args []string) error {
			ctx := r.cmd.Context()

			raw, err := r.readInput(input)
			if err != nil {
				return err
			}

			in := client.RunStart{DedupeKey: dedupe}
			if raw != nil {
				in.Input = raw
			}

			w, err := r.workflow(ctx, args[0])
			if err != nil {
				return err
			}

			started, err := r.api.StartRun(ctx, w.ID, in)
			if client.IsCode(err, budgetExceeded) {
				return budgetSpent(w)
			}

			if err != nil {
				return err
			}

			if budgetFailed(started) {
				// A reused dedupe key answered the run it started before.
				if r.json() {
					err = printJSON(r.cmd, started)
				} else {
					r.print("%s of %s had already finished.\n%s\n", started.ID, versionLabel(started), outcome(started))
				}

				if err != nil {
					return err
				}

				return runFailed(w, started)
			}

			if !wait {
				if r.json() {
					return printJSON(r.cmd, started)
				}

				r.print("Started %s of %s (%s).\n%s\n", started.ID, versionLabel(started), started.Trigger,
					r.runURL(started.ID))

				return nil
			}

			if !r.json() {
				r.print("Started %s of %s (%s).\n", started.ID, versionLabel(started), started.Trigger)
			}

			run, err := r.follow(ctx, started.ID, false)
			if err != nil {
				return err
			}

			if r.json() {
				err = printJSON(r.cmd, run.Run)
			} else {
				r.print("%s\n", outcome(run.Run))
			}

			if err != nil {
				return err
			}

			return runFailed(w, run.Run)
		})
	cmd.Flags().StringVar(&input, "input", "", "Run input: JSON, @file or @- (stdin)")
	cmd.Flags().StringVar(&dedupe, "dedupe-key", "", "Answer the run this key started within 24 hours instead")
	cmd.Flags().BoolVar(&wait, "wait", false, "Wait for the run to finish (exit 1 if it fails, 6 if a budget is spent)")

	return cmd
}

func (f flowsCommands) runs() *cobra.Command {
	var (
		filter  client.RunFilter
		version string
	)

	cmd := f.command("runs [ID]", "List runs, newest first", 0, 1, func(r *flowsRun, args []string) error {
		ctx := r.cmd.Context()

		if len(args) == 1 {
			w, err := r.workflow(ctx, args[0])
			if err != nil {
				return err
			}

			filter.WorkflowID = w.ID

			if version != "" {
				number, err := parseVersion(version)
				if err != nil {
					return err
				}

				v, err := r.api.GetVersion(ctx, w.ID, number)
				if err != nil {
					return err
				}

				filter.VersionID = v.ID
			}
		} else if version != "" {
			return exit.New(exit.Usage, "--version needs a workflow: hep flows runs ID --version v6")
		}

		page, err := r.api.ListRuns(ctx, filter)
		if err != nil {
			return err
		}

		if r.json() {
			return printJSON(r.cmd, page)
		}

		if len(page.Items) == 0 {
			r.print("No runs.\n")

			return nil
		}

		table := tabwriter.NewWriter(r.cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		fmt.Fprint(table, "RUN\tSTARTED\tTRIGGER\tVERSION\tSTATUS\t\n")

		for _, run := range page.Items {
			version, detail := "draft", ""
			if run.VersionNumber != nil {
				version = "v" + strconv.Itoa(*run.VersionNumber)
			}

			if run.Error != nil {
				detail = terminalText(run.Error.Code)
				if run.Error.Step != nil && run.Error.Step.Title != "" {
					detail += ", " + terminalText(run.Error.Step.Title)
				}
			}

			fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\n", run.ID, run.CreatedAt.UTC().Format("Mon 2 Jan 15:04"),
				run.Trigger, version, run.Status, detail)
		}

		if err = table.Flush(); err != nil {
			return err
		}

		if page.NextCursor != "" {
			r.print("More: --cursor %s\n", page.NextCursor)
		}

		return nil
	})
	flags := cmd.Flags()
	flags.StringVar(&filter.Status, "status", "", "Only runs with this status (queued, running, waiting, "+
		"succeeded, failed, canceled)")
	flags.StringVar(&filter.Kind, "kind", "", "Only test or production runs")
	flags.StringVar(&filter.Trigger, "trigger", "", "Only runs of this trigger (manual, schedule, webhook, test)")
	flags.StringVar(&version, "version", "", "Only runs of this version (needs ID)")
	flags.IntVar(&filter.Limit, "limit", 0, "Page size (server default when omitted)")
	flags.StringVar(&filter.Cursor, "cursor", "", "The page after this cursor")

	cmd.PreRunE = func(*cobra.Command, []string) error {
		if filter.Limit < 0 {
			return exit.New(exit.Usage, "--limit must be positive")
		}

		return nil
	}

	return cmd
}

func (f flowsCommands) logs() *cobra.Command {
	return f.command("logs RUN", "A run's step journal", 1, 1, func(r *flowsRun, args []string) error {
		run, err := r.api.GetRun(r.cmd.Context(), args[0])
		if err != nil {
			return err
		}

		if r.json() {
			return printJSON(r.cmd, run)
		}

		r.print("%s  %s  %s  %s\n", run.ID, versionLabel(run.Run), run.Trigger, run.Status)

		for _, s := range run.Steps {
			r.print("%s  %s\n", s.StartedAt.UTC().Format("15:04:05.000"), stepLine(s))

			if s.ModelUsage != nil {
				r.print("              Paid by: %s\n", paidBy(s.ModelUsage.CredentialSource))
			}

			if s.Error != nil {
				r.print("              %s\n", stepError(s.Error))
			}
		}

		if finished(run.Status) {
			r.print("%s\n", outcome(run.Run))
		} else {
			r.print("Still %s.\n", run.Status)
		}

		return nil
	})
}

func (f flowsCommands) cancel() *cobra.Command {
	return f.command("cancel RUN", "Cancel a run (a running one stops at its next step)", 1, 1,
		func(r *flowsRun, args []string) error {
			run, err := r.api.CancelRun(r.cmd.Context(), args[0])
			if err != nil {
				return err
			}

			if r.json() {
				return printJSON(r.cmd, run)
			}

			if run.Status == "canceled" {
				r.print("Canceled %s.\n", run.ID)
			} else {
				r.print("Cancel requested: %s stops at its next step.\n", run.ID)
			}

			return nil
		})
}

// paidBy says who paid for a model step, from the credential source hepos
// Gateway named: one hep does not know is shown as it is.
func paidBy(source *string) string {
	if source == nil || *source == "" {
		return "not reported"
	}

	switch *source {
	case "workspace":
		return "a workspace provider connection"
	case "platform":
		return "hepos credits"
	case "user":
		return "a person's own subscription"
	default:
		return terminalText(*source)
	}
}

// stepError is a step error's title and detail as one line: the title ends
// its sentence with a period only when it has no closing punctuation yet.
func stepError(e *client.StepError) string {
	title := terminalText(e.Title)
	if e.Detail == "" {
		return title
	}

	if title != "" && !strings.ContainsAny(title[len(title)-1:], ".!?:;") {
		title += "."
	}

	return title + " " + terminalText(e.Detail)
}
