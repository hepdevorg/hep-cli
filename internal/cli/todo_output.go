package cli

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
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
	case client.RowPage:
		if len(value.Items) == 0 {
			text.WriteString("No matching items.\n")
		}

		for i := range value.Items {
			writeTodoRow(&text, &value.Items[i])
		}

		if value.Next != 0 {
			fmt.Fprintf(&text, "Next page: --after %d\n", value.Next)
		}
	case client.Lean:
		writeTodoLean(cmd, &text, &value)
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

		writeTodoURL(&text, value.Item)
		writeTodoIDs(&text, "Discovered", value.Discovered)

		if value.Next != nil {
			text.WriteString("Next claim:\n")
			writeTodoLean(cmd, &text, value.Next)
		}
	case todoPlan:
		writeTodoPlacesRevision(&text, value.Rev, value.CommentsRevision)
		writeTodoLean(cmd, &text, &value.Lean)
		writeTodoPlanComments(&text, value.Comments)
	case client.Item:
		writeTodoItem(cmd, &text, &value)
	case todoFullPlan:
		writeTodoPlacesRevision(&text, value.Rev, value.CommentsRevision)
		writeTodoItem(cmd, &text, &value.Item)
	case todoDecision:
		writeTodoItem(cmd, &text, &value.Item)
		fmt.Fprintf(&text, "Answer in the console: %s\n", todoText(value.Inbox))
	case todoCreated:
		for i, id := range value.IDs {
			fmt.Fprintf(&text, "Created: %s", todoText(id))

			if i < len(value.Items) && value.Items[i].URL != "" {
				fmt.Fprintf(&text, "  %s", todoText(value.Items[i].URL))
			}

			text.WriteByte('\n')
		}
	case client.Updated:
		fmt.Fprintf(&text, "Updated to revision %d\n", value.Rev)
		writeTodoURL(&text, value.Item)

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
	case todoFeedbacks:
		writeTodoFeedback(cmd, &text, &value)
	case todoReplies:
		writeTodoReplies(&text, value.Replies)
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

// writeTodoBrief prints a brief. Laid out as text its notes can outgrow the bytes hepos Todo fitted them in, so
// those past the limit are left out as it leaves them out: whole, the last first, of the oldest answer first.
// The line that counts them stays even past the limit: an agent that does not know of conditions is worse than
// some bytes more.
func writeTodoBrief(cmd *cobra.Command, text *strings.Builder, brief *todoBrief) {
	for {
		writeTodoBriefText(cmd, text, brief)

		oldest := slices.IndexFunc(brief.Answered, func(a client.Answer) bool { return len(a.Notes) != 0 })
		if oldest < 0 || text.Len() <= brief.limit {
			return
		}

		answer := &brief.Answered[oldest]
		answer.Notes = answer.Notes[:len(answer.Notes)-1]
		answer.NotesLeftOut++

		text.Reset()
	}
}

func writeTodoBriefText(cmd *cobra.Command, text *strings.Builder, brief *todoBrief) {
	fmt.Fprintf(text, "hepos Todo workspace: %s (%s)\n", todoText(brief.Workspace.Key), todoText(brief.Workspace.ID))
	fmt.Fprintf(text, "You are: %s (%s)\n", todoText(brief.Actor.Principal), todoText(brief.Actor.Credential))
	writeTodoFields(text, [][2]string{
		{"Role", brief.Actor.Role},
		{"Grants", strings.Join(brief.Actor.Grants, ", ")},
	})

	for _, held := range brief.Claims {
		fmt.Fprintf(text, "You hold: %s  %s (lease expires %s)\n", todoText(held.ID), todoText(held.Title),
			held.ExpiresAt.Format(time.RFC3339))
	}

	for _, lost := range brief.Lost {
		fmt.Fprintf(text, "You lost: %s  %s (%s at %s)\n", todoText(lost.ID), todoText(lost.Title),
			todoText(lost.Reason), lost.At.Format(time.RFC3339))
	}

	for i := range brief.Answered {
		writeTodoAnswer(cmd, text, &brief.Answered[i])
	}

	for _, ready := range brief.Ready {
		fmt.Fprintf(text, "Ready: %s  %s\n", todoText(ready.ID), todoText(ready.Title))
	}

	statuses := make([]string, len(brief.Statuses))
	for i, status := range brief.Statuses {
		statuses[i] = status.Name + " (" + status.Category + ")"
	}

	writeTodoFields(text, [][2]string{
		{"Statuses", strings.Join(statuses, ", ")},
		{"Labels", strings.Join(brief.Labels, ", ")},
	})

	for _, what := range slices.Sorted(maps.Keys(brief.Omitted)) {
		fmt.Fprintf(text, "Left out: %d more %s\n", brief.Omitted[what], todoText(what))
	}

	writeTodoFields(text, [][2]string{{"Work loop", brief.Loop}})

	if brief.More {
		fmt.Fprintf(text, "There is more news: run `hep todo prime --env %s` again.\n", brief.env)
	}
}

// writeTodoRow prints an item on one line.
func writeTodoRow(text *strings.Builder, row *client.Row) {
	fmt.Fprintf(text, "%s  %s  (%s, %s, %s)", todoText(row.ID), todoText(row.Title), todoText(row.Kind),
		todoText(row.Status), todoPriorityName(row.Priority))

	if row.Board != "" {
		fmt.Fprintf(text, "  Board: %s", todoText(row.Board))
	}

	if row.ClaimedBy != "" {
		fmt.Fprintf(text, "  Claimed by: %s", todoText(row.ClaimedBy))
	}

	if row.URL != "" {
		fmt.Fprintf(text, "  %s", todoText(row.URL))
	}

	if row.Resolution != "" {
		fmt.Fprintf(text, "  Resolution: %s", todoText(row.Resolution))
	}

	for i, ref := range row.Refs {
		separator := ", "
		if i == 0 {
			separator = "  Refs: "
		}

		text.WriteString(separator + todoText(ref.URL))
	}

	text.WriteByte('\n')
}

func writeTodoLean(cmd *cobra.Command, text *strings.Builder, item *client.Lean) {
	fmt.Fprintf(text, "%s  %s\n", todoText(item.ID), todoText(item.Title))
	writeTodoLeanDetails(cmd, text, item)
}

func writeTodoURL(text *strings.Builder, item *client.Summary) {
	if item != nil && item.URL != "" {
		fmt.Fprintf(text, "URL: %s\n", todoText(item.URL))
	}
}

// writeTodoOrientation prints where an item sits. A full item's own fields shadow these but for the URL.
func writeTodoOrientation(text *strings.Builder, at *client.Orientation) {
	if at.Kind != "" {
		fmt.Fprintf(text, "Kind: %s", todoText(at.Kind))

		if at.Priority != nil {
			fmt.Fprintf(text, "  Priority: %s", todoPriorityName(*at.Priority))
		}

		fmt.Fprintf(text, "  Revision: %d\n", at.Rev)
	}

	writeTodoFields(text, [][2]string{
		{"Board", at.Board},
		{"Parent", at.Parent},
		{"Labels", strings.Join(at.Labels, ", ")},
		{"URL", at.URL},
	})
	writeTodoRefs(text, at.Refs)
}

func writeTodoFields(text *strings.Builder, fields [][2]string) {
	for _, field := range fields {
		if field[1] != "" {
			fmt.Fprintf(text, "%s: %s\n", field[0], todoText(field[1]))
		}
	}
}

func writeTodoRefs(text *strings.Builder, refs []client.Ref) {
	for _, ref := range refs {
		fmt.Fprintf(text, "Ref: %s", todoText(ref.URL))

		if ref.Title != "" {
			fmt.Fprintf(text, " (%s)", todoText(ref.Title))
		}

		fmt.Fprintf(text, " added by %s at %s\n", todoText(ref.AddedBy), ref.AddedAt.Format(time.RFC3339))
	}
}

func writeTodoHandoff(text *strings.Builder, handoff *client.Handoff) {
	if handoff != nil {
		fmt.Fprintf(text, "Handoff by %s at %s: %s\n", todoText(handoff.By), handoff.At.Format(time.RFC3339),
			todoText(handoff.Text))
	}
}

// writeTodoAnswer prints the option chosen with its label; a free-text answer
// is "other" with the text as its label.
func writeTodoAnswer(cmd *cobra.Command, text *strings.Builder, answer *client.Answer) {
	fmt.Fprintf(text, "Answer %s: %s — %s", todoText(answer.Decision), todoText(answer.Question),
		todoText(answer.Answer))

	if answer.Label != "" {
		fmt.Fprintf(text, " (%s)", todoText(answer.Label))
	}

	text.WriteByte('\n')

	if answer.Note != "" {
		fmt.Fprintf(text, "  Note: %s\n", todoText(answer.Note))
	}

	writeTodoAnswerNotes(cmd, text, answer.Answer, &answer.AnswerNotes)
}

func writeTodoLeanDetails(cmd *cobra.Command, text *strings.Builder, item *client.Lean) {
	writeTodoOrientation(text, &item.Orientation)
	writeTodoFields(text, [][2]string{{"Acceptance", item.Acceptance}, {"Body", item.Body}})

	writeTodoPlan(text, item.Plan)

	if item.Lease != nil {
		fmt.Fprintf(text, "Lease: %d (expires %s)\n", item.Lease.Token, item.Lease.ExpiresAt.Format(time.RFC3339))
	}

	for i := range item.Answers {
		writeTodoAnswer(cmd, text, &item.Answers[i])
	}

	if item.AnswersNext != 0 {
		fmt.Fprintf(text, "More answers at cursor %d\n", item.AnswersNext)
	}

	if previous := item.Previous; previous != nil {
		fmt.Fprintf(text, "Previous: %s, held by %s, at %s", todoText(previous.Outcome), todoText(previous.By),
			previous.At.Format(time.RFC3339))

		if previous.Reason != "" {
			fmt.Fprintf(text, ": %s", todoText(previous.Reason))
		}

		text.WriteByte('\n')
		writeTodoHandoff(text, previous.Handoff)
	}
}

// writeTodoItem prints the full read for a person: priority by name, the
// references with who added them, and the nested parts as escaped JSON.
func writeTodoItem(cmd *cobra.Command, text *strings.Builder, item *client.Item) {
	fmt.Fprintf(text, "%s  %s\n", todoText(item.ID), todoText(item.Title))
	fmt.Fprintf(text, "Kind: %s  Status: %s  Priority: %s  Revision: %d\n", todoText(item.Kind), todoText(item.Status),
		todoPriorityName(item.Priority), item.Rev)

	writeTodoFields(text, [][2]string{
		{"Board", item.Board},
		{"Plan", item.PlanID},
		{"Parent", item.Parent},
		{"Assignee", item.Assignee},
		{"Labels", strings.Join(item.Labels, ", ")},
		{"Skills", strings.Join(item.Skills, ", ")},
		{"Covers", strings.Join(item.Covers, ", ")},
		{"Claimed by", item.ClaimedBy},
		{"External state", item.ExternalState},
		{"External URL", item.ExternalURL},
	})

	if item.DeferUntil != nil {
		fmt.Fprintf(text, "Deferred until: %s\n", item.DeferUntil.Format(time.RFC3339))
	}

	if item.Body != "" {
		fmt.Fprintf(text, "Body: %s\n", todoText(item.Body))
	}

	writeTodoLeanDetails(cmd, text, &item.Lean)

	// A claim's previous hold already carries the item's handoff.
	if item.Previous == nil {
		writeTodoHandoff(text, item.Handoff)
	}

	writeTodoRefs(text, item.Refs)

	for _, link := range item.Links {
		fmt.Fprintf(text, "Link: %s %s %s\n", todoText(link.From), todoText(link.Type), todoText(link.To))
	}

	if item.LinksNext != 0 {
		fmt.Fprintf(text, "More links at offset %d\n", item.LinksNext)
	}

	if item.Kind == client.KindPlan {
		writeTodoPlanComments(text, item.Comments)
	} else {
		for i := range item.Comments {
			comment := &item.Comments[i]
			fmt.Fprintf(text, "Comment %d by %s: %s\n", comment.ID, todoText(comment.Actor), todoText(comment.Body))
		}
	}

	if item.CommentsNext != 0 {
		fmt.Fprintf(text, "More comments at cursor %d\n", item.CommentsNext)
	}

	for _, event := range item.History {
		fmt.Fprintf(text, "History %d %s by %s: %s\n", event.Seq, todoText(event.Type), todoText(event.Actor),
			todoJSON(event.Data))
	}

	if item.PlanReview != nil {
		fmt.Fprintf(text, "Plan review: %s\n", todoJSON(item.PlanReview))
	}

	if len(item.Decision) != 0 {
		writeTodoChoices(text, item.Decision)

		var (
			line  map[string]any
			given struct {
				Answer string `json:"answer"`
				client.AnswerNotes
			}
		)

		if sonic.Unmarshal(item.Decision, &line) != nil {
			fmt.Fprintf(text, "Decision: %s\n", todoJSON(item.Decision))

			return
		}

		// The notes are printed after it, cleaned.
		delete(line, "notes")
		fmt.Fprintf(text, "Decision: %s\n", todoJSON(line))

		if sonic.Unmarshal(item.Decision, &given) == nil {
			writeTodoAnswerNotes(cmd, text, given.Answer, &given.AnswerNotes)
		}
	}
}

// writeTodoChoices prints what each answer of a gate does, in the server's
// words, and who may answer a decision.
func writeTodoChoices(text *strings.Builder, decision json.RawMessage) {
	var view struct {
		Options []struct {
			Key    string `json:"key"`
			Label  string `json:"label"`
			Effect string `json:"effect"`
		} `json:"options"`
		OtherEffect string `json:"other_effect"`
		Answerers   string `json:"answerers"`
		People      []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"people"`
	}

	if sonic.Unmarshal(decision, &view) != nil {
		return // the raw decision printed after says it is unreadable
	}

	for _, option := range view.Options {
		if option.Effect != "" {
			fmt.Fprintf(text, "Option %s (%s): %s\n", todoText(option.Key), todoText(option.Label),
				todoText(option.Effect))
		}
	}

	if view.OtherEffect != "" {
		fmt.Fprintf(text, "Any other answer: %s\n", todoText(view.OtherEffect))
	}

	if view.Answerers == "" {
		return
	}

	fmt.Fprintf(text, "May answer: %s", todoText(view.Answerers))

	for i, person := range view.People {
		separator := ", "
		if i == 0 {
			separator = ": "
		}

		name := person.Name
		if name == "" {
			name = person.ID
		}

		text.WriteString(separator + todoText(name))
	}

	text.WriteByte('\n')
}

// todoJSON prints nested data as one line of JSON; the encoder escapes
// terminal control bytes.
func todoJSON(value any) string {
	if raw, ok := value.(json.RawMessage); ok {
		var decoded any
		if err := sonic.Unmarshal(raw, &decoded); err != nil {
			return "(unreadable)"
		}

		value = decoded
	}

	out, err := sonic.ConfigStd.MarshalToString(value)
	if err != nil {
		return "(unreadable)"
	}

	return out
}

func writeTodoPlan(text *strings.Builder, plan *client.Plan) {
	if plan == nil {
		return
	}

	fmt.Fprintf(text, "Plan: %s revision %d\n", todoText(plan.ID), plan.Revision)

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
