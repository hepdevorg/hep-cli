package cli

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/url"
	"os"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	client "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (t todoCommands) show() *cobra.Command {
	var (
		body, full bool
		after      int64
		plan       string // the plan shown
		shown      []client.Comment
		answers    []client.Answer
		cmd        *cobra.Command
	)

	cmd = t.operation(
		"show ID",
		"Show an item (lean unless --full is set), and a plan with its comments and notes",
		1,
		1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			if !full {
				read := c.Show
				if body {
					read = c.ShowBody
				}

				item, err := read(ctx, args[0])
				if err != nil {
					return nil, err
				}

				if item.Kind != client.KindPlan {
					return item, todoCommentsAfterValid(after)
				}

				comments, err := todoComments(ctx, c, args[0], after,
					client.Comments{Comments: []client.Comment{}, Next: after})
				plan, shown, answers = item.ID, comments.Comments, item.Answers

				return todoPlan{Lean: item, Comments: comments.Comments, CommentsRevision: comments.Revision}, err
			}

			item, err := c.ShowFull(ctx, args[0])
			if err == nil && item.Kind == client.KindPlan {
				comments := client.Comments{Comments: item.Comments, Next: item.CommentsNext, Revision: item.Rev}
				if after != 0 {
					comments = client.Comments{Comments: []client.Comment{}, Next: after}
				}

				if comments.Next != 0 {
					comments, err = todoComments(ctx, c, args[0], after, comments)
				}

				item.Comments, item.CommentsNext = comments.Comments, 0
				plan, shown, answers = item.ID, comments.Comments, item.Answers

				return todoFullPlan{Item: item, CommentsRevision: comments.Revision}, err
			}

			if err != nil {
				return nil, err
			}

			if err = todoCommentsAfterValid(after); err != nil || item.Kind != client.KindDecision {
				return item, err
			}

			profile, err := lookupProfile(t.env, cmd, *t.envName)
			if err != nil {
				return nil, err
			}

			return todoDecision{
				Item: item, Inbox: profile.TodoConsole + "/inbox?decision=" + url.QueryEscape(item.ID),
			}, nil
		},
	)
	cmd.Flags().BoolVar(&body, "body", false, "Include the body")
	cmd.Flags().BoolVar(&full, "full", false, "Include status, revision, links, comments and history")
	cmd.Flags().Int64Var(&after, "comments-after", 0, "Of a plan's comments, only those after this comment ID")
	// Cobra runs it once the comments are printed.
	cmd.PostRun = func(cmd *cobra.Command, _ []string) {
		if after == 0 && plan != "" {
			t.showed(cmd, shown, answers)
		}
	}
	cmd.PreRunE = func(_ *cobra.Command, _ []string) error {
		if after < 0 {
			return exit.New(exit.Usage, "--comments-after must be nonnegative")
		}

		return nil
	}

	return cmd
}

// todoCommentsAfterValid refuses --comments-after on an item that is no plan, whose comments show does not page.
func todoCommentsAfterValid(after int64) error {
	if after == 0 {
		return nil
	}

	return &apiFailure{code: exit.Usage, message: "--comments-after is only for a plan"}
}

func (t todoCommands) list() *cobra.Command {
	var (
		query       client.RowQuery
		closedSince string
		after       int
	)

	cmd := t.operation("list", "List plans, tasks and sub-tasks whatever their status", 0, 0,
		func(ctx context.Context, c *client.Client, _ []string) (any, error) {
			return c.Rows(ctx, query, after)
		})
	cmd.Long = "List plans, tasks and sub-tasks whatever their status, one row each, last updated first. " +
		"Without --assignee or --mine, only unassigned items and your own are listed; --assignee any lists everyone's."
	flags := cmd.Flags()
	todoFilterFlags(flags, &query.Filter)
	flags.StringVar(&query.Kind, "kind", "", "Only this kind (plan, task or subtask)")
	flags.BoolVar(&query.Mine, "mine", false, "Only the items you hold a live claim on")
	flags.BoolVar(&query.Open, "open", false, "Leave out closed items")
	flags.StringVar(&closedSince, "closed-since", "",
		"Of the closed items, only those closed at or after an RFC3339 timestamp")
	flags.StringSliceVar(&query.With, "with", nil, "What each row adds: refs, resolution (comma-separated or repeated)")
	flags.IntVar(&after, "after", 0, "Offset for the next page")

	cmd.PreRunE = func(cmd *cobra.Command, _ []string) (err error) {
		if after < 0 {
			return exit.New(exit.Usage, "--after must be nonnegative")
		}

		switch query.Kind {
		case "", client.KindPlan, client.KindTask, client.KindSubtask:
		default:
			return exit.New(exit.Usage, "--kind must be plan, task or subtask")
		}

		for _, with := range query.With {
			if with != "refs" && with != "resolution" {
				return exit.New(exit.Usage, "--with takes refs and resolution")
			}
		}

		if cmd.Flags().Changed("closed-since") {
			if query.Open {
				return exit.New(exit.Usage, "--open and --closed-since cannot be combined")
			}

			if query.ClosedSince, err = time.Parse(time.RFC3339, closedSince); err != nil {
				return exit.New(exit.Usage, "--closed-since must be an RFC3339 timestamp")
			}
		}

		return nil
	}

	return cmd
}

func (t todoCommands) create() *cobra.Command {
	var (
		items                            []client.NewItem
		bodyFile, acceptanceFile, status string
		cmd                              *cobra.Command
	)

	cmd = t.operation("create FILE", "Create a batch of items and their links atomically", 1, 1,
		func(ctx context.Context, c *client.Client, _ []string) (any, error) {
			created, err := c.Create(ctx, items)
			t.created(cmd, items, created.IDs)

			return todoCreated(created), err
		})
	cmd.Long = "Create a batch from a JSON array of items. Use - to read the array from stdin. " +
		"With one item in the array, --body-file and --acceptance-file give its long text. " +
		"A task names its board in \"board\" and, apart from it, its plan in \"parent\"; a plan and a board take neither, " +
		"and a sub-task only its task as \"parent\"."
	cmd.Flags().StringVar(&bodyFile, "body-file", "", "Read the single item's body from a text file (- for stdin)")
	cmd.Flags().StringVar(&acceptanceFile, "acceptance-file", "",
		"Read the single item's acceptance criteria from a text file (- for stdin)")
	cmd.Flags().StringVar(&status, "status", "",
		"Start every item in this status (a blocked one keeps it out of the queue; plans take none)")
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		if err := todoOneStdin(args[0], bodyFile, acceptanceFile); err != nil {
			return err
		}

		if err := readTodoJSON(cmd, args[0], &items); err != nil {
			return err
		}

		if cmd.Flags().Changed("status") {
			if err := todoStartIn(items, status); err != nil {
				return err
			}
		}

		if !cmd.Flags().Changed("body-file") && !cmd.Flags().Changed("acceptance-file") {
			return nil
		}

		if len(items) != 1 {
			return exit.New(exit.Usage, "--body-file and --acceptance-file need an array of exactly one item")
		}

		if err := todoItemText(cmd, "body-file", bodyFile, &items[0].Body); err != nil {
			return err
		}

		return todoItemText(cmd, "acceptance-file", acceptanceFile, &items[0].Acceptance)
	}

	return cmd
}

// todoStartIn sets the status every new item starts in.
func todoStartIn(items []client.NewItem, status string) error {
	if status == "" {
		return exit.New(exit.Usage, "--status must name a status")
	}

	for i := range items {
		if items[i].Status != "" {
			return exit.New(exit.Usage, "--status cannot be combined with a status in an item's JSON")
		}

		items[i].Status = status
	}

	return nil
}

func (t todoCommands) update() *cobra.Command {
	var (
		patch          client.Patch
		rev            int64
		priority       string
		labels, skills []string
		covers         []string
		regate         string
		prs, removePRs []string

		title, body, acceptance, status, assignee, parent, board, deferUntil string

		bodyFile, acceptanceFile string

		handoff todoHandoff
		cmd     *cobra.Command
	)

	cmd = t.operation("update ID", "Update task fields (optionally require a matching revision)", 1, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			updated, err := c.UpdateGated(ctx, args[0], patch)
			if err == nil && updated.Item != nil && updated.Item.Kind == client.KindPlan {
				t.published(cmd, updated.Item.ID)
			}

			return updated, err
		})
	flags := cmd.Flags()
	flags.Int64Var(&rev, "if-rev", 0, "Only update the item at this revision")
	flags.StringVar(&title, "title", "", "Replace the title")
	flags.StringVar(&body, "body", "", "Replace the body")
	flags.StringVar(&bodyFile, "body-file", "", "Replace the body with a text file (- for stdin)")
	flags.StringVar(&acceptance, "acceptance", "", "Replace the acceptance criteria")
	flags.StringVar(&acceptanceFile, "acceptance-file", "",
		"Replace the acceptance criteria with a text file (- for stdin)")
	flags.StringVar(&status, "status", "", "Set the status")
	flags.StringVar(&priority, "priority", "",
		"Set the priority: 0 to 4 or Urgent, High, Medium, Low, Backlog (0 is first in the queue)")
	flags.StringSliceVar(&labels, "labels", nil, "Replace labels (empty clears)")
	flags.StringSliceVar(&skills, "skills", nil, "Replace skills (empty clears)")
	flags.StringSliceVar(&covers, "covers", nil, "Replace the criteria the task covers (AC-1,AC-2; empty clears)")
	flags.StringVar(&regate, "regate", "", "JSON ask (one question) gating a change to a plan (file or -)")
	flags.StringArrayVar(&prs, "pr", nil, "Pull request URL to link to the item (https; repeatable)")
	flags.StringArrayVar(&removePRs, "remove-pr", nil, "Pull request URL to unlink from the item (repeatable)")
	flags.StringVar(&assignee, "assignee", "", "Set the assignee (empty unassigns)")
	flags.StringVar(&parent, "parent", "", "Move a task to this plan, or a sub-task to this task (- clears)")
	flags.StringVar(&board, "board", "", "Move a task to this board, leaving its plan alone (- clears)")
	flags.StringVar(&deferUntil, "defer-until", "", "Defer until an RFC3339 timestamp")
	flags.BoolVar(&patch.ClearDefer, "clear-defer", false, "Clear the defer timestamp")
	flags.Int64Var(&patch.Lease, "lease", 0, "Fencing token from claim (required with a handoff, and only then)")
	handoff.flags(flags)

	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		flags := cmd.Flags()

		if flags.Changed("defer-until") && patch.ClearDefer {
			return exit.New(exit.Usage, "--defer-until and --clear-defer cannot be combined")
		}

		if err := todoOneStdin(bodyFile, acceptanceFile, regate, handoff.file); err != nil {
			return err
		}

		handsOff := flags.Changed("handoff") || flags.Changed("handoff-file")
		if flags.Changed("lease") && !handsOff {
			return exit.New(exit.Usage, "--lease on update requires --handoff or --handoff-file")
		}

		if err := todoLeaseValid(patch.Lease, 0, handsOff); err != nil {
			return err
		}

		if err := handoff.read(cmd, &patch.Handoff); err != nil {
			return err
		}

		if err := todoFlagText(cmd, "body", bodyFile, &body, &patch.Body); err != nil {
			return err
		}

		if err := todoFlagText(cmd, "acceptance", acceptanceFile, &acceptance, &patch.Acceptance); err != nil {
			return err
		}

		patch.IfRev = todoFlagValue(flags, "if-rev", &rev)
		patch.Title = todoFlagValue(flags, "title", &title)
		patch.Status = todoFlagValue(flags, "status", &status)

		if flags.Changed("priority") {
			number, err := parseTodoPriority(priority)
			if err != nil {
				return err
			}

			patch.Priority = &number
		}

		refs, err := todoPullRequests("--pr", prs)
		if err != nil {
			return err
		}

		patch.AddRefs = refs

		for _, raw := range removePRs {
			if err := todoCheckHTTPS("--remove-pr", raw); err != nil {
				return err
			}
		}

		patch.RemoveRefs = removePRs

		patch.Labels = todoFlagValue(flags, "labels", &labels)
		patch.Skills = todoFlagValue(flags, "skills", &skills)
		patch.Covers = todoFlagValue(flags, "covers", &covers)

		if flags.Changed("regate") {
			var gate client.Ask

			if err := readTodoJSON(cmd, regate, &gate); err != nil {
				return err
			}

			patch.Regate = &gate
		}

		patch.Assignee = todoFlagValue(flags, "assignee", &assignee)

		patch.Parent = todoFlagPlace(flags, "parent", &parent)
		patch.Board = todoFlagPlace(flags, "board", &board)

		if flags.Changed("defer-until") {
			until, err := time.Parse(time.RFC3339, deferUntil)
			if err != nil {
				return exit.New(exit.Usage, "--defer-until must be an RFC3339 timestamp")
			}

			patch.DeferUntil = &until
		}

		return nil
	}

	return cmd
}

// An explicitly supplied zero or empty value is meaningful in an item patch.
func todoFlagValue[T any](flags *pflag.FlagSet, name string, value *T) *T {
	if flags.Changed(name) {
		return value
	}

	return nil
}

// todoFlagPlace is todoFlagValue for a parent or a board: the API ignores an
// empty one, so it clears like "-".
func todoFlagPlace(flags *pflag.FlagSet, name string, value *string) *string {
	if flags.Changed(name) && *value == "" {
		*value = "-"
	}

	return todoFlagValue(flags, name, value)
}

func (t todoCommands) link() *cobra.Command {
	var remove bool

	cmd := t.operation("link FROM TYPE TO", "Link or unlink two items", 3, 3,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			link := client.Link{From: args[0], Type: args[1], To: args[2]}
			result := todoLinked{Link: link, Removed: remove}

			if remove {
				return result, c.Unlink(ctx, link.From, link.To, link.Type)
			}

			return result, c.Link(ctx, link.From, link.To, link.Type)
		})
	cmd.Flags().BoolVar(&remove, "remove", false, "Remove the link instead of creating it")

	return cmd
}

func (t todoCommands) comment() *cobra.Command {
	const use = "comment ID [TEXT | --file FILE] [--notes FILE]"

	var (
		text, file, notesFile string
		notes                 []client.NewPlanNote
		cmd                   *cobra.Command
	)

	cmd = t.operation(use, "Post a comment on an item, with notes when it is a plan", 1, 2,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			if len(notes) != 0 {
				if err := todoTakesNotes(ctx, c, args[0]); err != nil {
					return nil, err
				}
			}

			comment := client.NewComment{Body: text, Harness: todoHarness(t.env.Source), Notes: notes}
			wrote := t.writing(cmd, args[0], comment, false)
			id, err := c.Comment(ctx, args[0], comment)
			wrote(id, err)

			return todoCommented{ID: id}, err
		})
	cmd.Flags().StringVar(&file, "file", "", "Read the comment from a text file (- for stdin)")
	cmd.Flags().StringVar(&notesFile, "notes", "",
		"JSON array of {revision, part, passage, before, after, text}, notes on passages of a plan (file or -)")
	cmd.PreRunE = func(cmd *cobra.Command, args []string) (err error) {
		fromFile, inline, noted := cmd.Flags().Changed("file"), len(args) == 2, cmd.Flags().Changed("notes")
		if fromFile && inline || !fromFile && !inline && !noted {
			return exit.New(exit.Usage, "usage: hep todo "+use)
		}

		if err = todoOneStdin(file, notesFile); err != nil {
			return err
		}

		if inline {
			text = args[1]
		}

		if fromFile {
			if text, err = readTodoText(cmd, "file", file); err != nil {
				return err
			}
		}

		if noted {
			notes, err = readTodoNotes(cmd, notesFile, text)
		}

		return err
	}

	return cmd
}

func (t todoCommands) ask() *cobra.Command {
	var (
		ask client.Ask
		cmd *cobra.Command
	)

	cmd = t.operation("ask FILE", "Ask a person to decide; return decision IDs and the inbox link", 1, 1,
		func(ctx context.Context, c *client.Client, _ []string) (any, error) {
			asked, err := c.Ask(ctx, ask)
			if err == nil {
				for i := range ask.Decisions {
					if gate := ask.Decisions[i].Approves; gate != nil {
						t.published(cmd, todoPlanID(gate.Plan))
					}
				}
			}

			return asked, err
		})
	cmd.Long = "Ask from a JSON object containing a decision set. Use - to read it from stdin."
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		return readTodoJSON(cmd, args[0], &ask)
	}

	return cmd
}

func (t todoCommands) wait() *cobra.Command {
	var (
		cursor  int64
		timeout time.Duration
	)

	cmd := t.operation("wait [ID...]", "Wait for Todo events, optionally for particular items", 0, math.MaxInt,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			return c.Wait(ctx, cursor, args, timeout)
		})
	cmd.Flags().Int64Var(&cursor, "cursor", -1, "Read after this cursor (-1 starts from now)")
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "Maximum wait (1s to 60s, in whole seconds)")
	cmd.PreRunE = func(_ *cobra.Command, _ []string) error {
		if cursor < -1 || timeout < time.Second || timeout > time.Minute || timeout%time.Second != 0 {
			return exit.New(
				exit.Usage,
				"--cursor must be -1 or greater and --timeout must be 1s to 60s in whole seconds",
			)
		}

		return nil
	}

	return cmd
}

func (t todoCommands) search() *cobra.Command {
	var (
		query client.SearchQuery
		after int
	)

	cmd := t.operation("search [QUERY]", "Search Todo items", 0, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			if len(args) != 0 {
				query.Query = args[0]
			}

			return c.Search(ctx, query, after)
		})
	todoFilterFlags(cmd.Flags(), &query.Filter)
	cmd.Flags().StringVar(&query.Kind, "kind", "",
		"Only this kind (board, plan, task, subtask, decision or external)")
	cmd.Flags().StringVar(&query.Status, "status", "",
		"Only this status, by name or category (open, in_progress, blocked or closed)")
	cmd.Flags().IntVar(&after, "after", 0, "Offset for the next page")
	cmd.PreRunE = func(_ *cobra.Command, _ []string) error {
		if after < 0 {
			return exit.New(exit.Usage, "--after must be nonnegative")
		}

		switch query.Kind {
		case "", client.KindBoard, client.KindPlan, client.KindTask, client.KindSubtask, client.KindDecision,
			client.KindExternal:
			return nil
		}

		return exit.New(exit.Usage, "--kind must be board, plan, task, subtask, decision or external")
	}

	return cmd
}

// readTodoInput reads a named file, or standard input for "-"; name is what its errors call it.
func readTodoInput(cmd *cobra.Command, name, path string) (body []byte, err error) {
	const maxBytes = 16 << 20

	input := cmd.InOrStdin()

	if path != "-" {
		file, err := os.Open(path) // #nosec G304 -- explicitly selected local input, never executed.
		if err != nil {
			return nil, exit.New(exit.Usage, "cannot open "+name)
		}

		defer func() {
			if closeErr := file.Close(); closeErr != nil && err == nil {
				err = exit.New(exit.Usage, "cannot close "+name)
			}
		}()

		input = file
	}

	body, err = io.ReadAll(io.LimitReader(input, maxBytes+1))
	if err != nil {
		return nil, exit.New(exit.Usage, "cannot read "+name)
	}

	if len(body) > maxBytes {
		return nil, exit.New(exit.Usage, name+" exceeds 16 MiB")
	}

	return body, nil
}

func readTodoJSON(cmd *cobra.Command, path string, out any) error {
	body, err := readTodoInput(cmd, "Todo JSON input", path)
	if err != nil {
		return err
	}

	if err := sonic.Unmarshal(body, out); err != nil || bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		return exit.New(exit.Usage, "invalid Todo JSON input")
	}

	return nil
}

// readTodoText reads a file flag's exact text. JSON cannot carry invalid UTF-8 unchanged, so it is refused.
func readTodoText(cmd *cobra.Command, flag, path string) (string, error) {
	body, err := readTodoInput(cmd, "--"+flag, path)
	if err != nil {
		return "", err
	}

	if !utf8.Valid(body) {
		return "", exit.New(exit.Usage, "--"+flag+" must be UTF-8 text")
	}

	return string(body), nil
}

// todoFlagText sets out from the inline flag name or its name-file twin, whichever was given.
func todoFlagText(cmd *cobra.Command, name, path string, inline *string, out **string) error {
	fileFlag := name + "-file"
	*out = todoFlagValue(cmd.Flags(), name, inline)

	if !cmd.Flags().Changed(fileFlag) {
		return nil
	}

	if *out != nil {
		return exit.New(exit.Usage, "--"+fileFlag+" cannot be combined with --"+name)
	}

	text, err := readTodoText(cmd, fileFlag, path)
	*out = &text

	return err
}

// todoItemText fills a new item's field from a file flag, when given.
func todoItemText(cmd *cobra.Command, flag, path string, field *string) error {
	if !cmd.Flags().Changed(flag) {
		return nil
	}

	if *field != "" {
		return exit.New(exit.Usage, "--"+flag+" cannot be combined with the same field in the item's JSON")
	}

	text, err := readTodoText(cmd, flag, path)
	*field = text

	return err
}

func todoOneStdin(paths ...string) error {
	seen := false

	for _, path := range paths {
		if path == "-" && seen {
			return exit.New(exit.Usage, "only one input can read standard input (-)")
		}

		seen = seen || path == "-"
	}

	return nil
}

type todoLinked struct {
	client.Link

	Removed bool `json:"removed,omitempty"`
}

// todoDecision is a decision item with the console link where a person answers it.
type todoDecision struct {
	client.Item

	Inbox string `json:"inbox"`
}

type todoCreated struct {
	IDs   []string         `json:"ids"`
	Items []client.Summary `json:"items,omitempty"`
}

type todoCommented struct {
	ID int64 `json:"id"`
}
