package cli

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	client "github.com/hepdevorg/hep-cli/pkg/todo"
)

type todoNoClaim struct {
	Ready     string            `json:"ready"`
	Decisions []client.Blocking `json:"decisions"`
}

type todoCompletion struct {
	client.Completion
	canceled bool
}

func printTodo(cmd *cobra.Command, result any) error {
	// The SDK's Claimed is a discriminated Go result, not the CLI's wire shape.
	if claim, ok := result.(client.Claimed); ok {
		switch {
		case claim.None:
			blocking := claim.Blocking
			if blocking == nil {
				blocking = []client.Blocking{}
			}

			result = todoNoClaim{Ready: "none", Decisions: blocking}
		case claim.Item != nil:
			result = *claim.Item
		case claim.Task != nil:
			result = *claim.Task
		}
	}

	if jsonOutput(cmd) {
		return printJSON(cmd, result)
	}

	var text strings.Builder

	switch value := result.(type) {
	case client.Leans:
		if len(value.Items) == 0 {
			text.WriteString("No matching items.\n")
		}

		for _, item := range value.Items {
			fmt.Fprintf(&text, "%s  %s\n", todoText(item.ID), todoText(item.Title))
		}

		if value.Next != 0 {
			fmt.Fprintf(&text, "Next page: --after %d\n", value.Next)
		}
	case client.Lean:
		writeTodoLean(&text, &value)
	case todoNoClaim:
		text.WriteString("No ready task.\n")

		for _, blocker := range value.Decisions {
			fmt.Fprintf(&text, "%s  %s (%s, unblocks %d)\n", todoText(blocker.ID), todoText(blocker.Title),
				todoText(blocker.Kind), blocker.Unblocks)
		}
	case todoHeartbeat:
		fmt.Fprintf(&text, "Lease expires: %s\n", value.ExpiresAt.Format(time.RFC3339))
	case todoReleased:
		fmt.Fprintf(&text, "Released %s\n", todoText(value.ID))
		writeTodoIDs(&text, "Discovered", value.Discovered)
	case todoCompletion:
		if value.canceled {
			text.WriteString("Canceled.\n")
		} else {
			text.WriteString("Completed.\n")
		}

		writeTodoIDs(&text, "Discovered", value.Discovered)

		if value.Next != nil {
			text.WriteString("Next claim:\n")
			writeTodoLean(&text, value.Next)
		}
	case todoCreated:
		writeTodoIDs(&text, "Created", value.IDs)
	case todoUpdated:
		fmt.Fprintf(&text, "Updated to revision %d\n", value.Rev)

		if value.Gate != "" {
			fmt.Fprintf(&text, "Gate: %s\n", todoText(value.Gate))
		}
	case todoLinked:
		if value.Removed {
			text.WriteString("Removed link: ")
		}

		fmt.Fprintf(&text, "%s %s %s\n", todoText(value.From), todoText(value.Type), todoText(value.To))
	case todoCommented:
		fmt.Fprintf(&text, "Comment %d\n", value.ID)
	case client.Asked:
		writeTodoIDs(&text, "Decision", value.Decisions)

		if value.Inbox != "" {
			fmt.Fprintf(&text, "Answer in the console: %s\n", todoText(value.Inbox))
		}
	default:
		// Full items and event payloads include nested data. Preserve it without
		// interpreting it, and let the encoder escape terminal control bytes.
		body, err := sonic.ConfigStd.MarshalIndent(result, "", "  ")
		if err != nil {
			return err
		}

		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(body))

		return err
	}

	_, err := fmt.Fprint(cmd.OutOrStdout(), text.String())

	return err
}

func writeTodoIDs(text *strings.Builder, label string, ids []string) {
	for _, id := range ids {
		fmt.Fprintf(text, "%s: %s\n", label, todoText(id))
	}
}

func writeTodoLean(text *strings.Builder, item *client.Lean) {
	fmt.Fprintf(text, "%s  %s\n", todoText(item.ID), todoText(item.Title))

	if item.Acceptance != "" {
		fmt.Fprintf(text, "Acceptance: %s\n", todoText(item.Acceptance))
	}

	writeTodoPlan(text, item.Plan)

	if item.Lease != nil {
		fmt.Fprintf(text, "Lease: %d (expires %s)\n", item.Lease.Token, item.Lease.ExpiresAt.Format(time.RFC3339))
	}

	for _, answer := range item.Answers {
		fmt.Fprintf(text, "Answer %s: %s — %s\n", todoText(answer.Decision), todoText(answer.Question),
			todoText(answer.Answer))
	}

	if item.AnswersNext != 0 {
		fmt.Fprintf(text, "More answers at cursor %d\n", item.AnswersNext)
	}
}

func writeTodoPlan(text *strings.Builder, plan *client.Plan) {
	if plan == nil {
		return
	}

	fmt.Fprintf(text, "Plan: %s revision %d\n", todoText(plan.Epic), plan.Revision)

	for _, criterion := range plan.Criteria {
		fmt.Fprintf(text, "  %s: %s\n", todoText(criterion.ID), todoText(criterion.Text))

		for _, task := range criterion.Tasks {
			fmt.Fprintf(text, "    covered by %s (%s, %s)\n", todoText(task.ID), todoText(task.Status),
				todoText(task.Outcome))
		}

		if criterion.Evidence != "" {
			fmt.Fprintf(text, "    evidence: %s\n", todoText(criterion.Evidence))
		}
	}

	if plan.TasksOmitted != 0 {
		fmt.Fprintf(text, "  %d more covering tasks omitted\n", plan.TasksOmitted)
	}
}

func todoText(value string) string {
	escaped := strconv.QuoteToGraphic(value)

	return escaped[1 : len(escaped)-1]
}
