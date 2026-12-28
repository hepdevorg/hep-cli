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
		cmd        *cobra.Command
	)

	cmd = t.operation("show ID", "Show a task (lean unless --full is set)", 1, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			if !full {
				if body {
					return c.ShowBody(ctx, args[0])
				}

				return c.Show(ctx, args[0])
			}

			item, err := c.ShowFull(ctx, args[0])
			if err != nil || item.Kind != client.KindDecision {
				return item, err
			}

			profile, err := lookupProfile(t.env, cmd, *t.envName)
			if err != nil {
				return nil, err
			}

			return todoDecision{
				Item: item, Inbox: profile.TodoConsole + "/inbox?decision=" + url.QueryEscape(item.ID),
			}, nil
		})
	cmd.Flags().BoolVar(&body, "body", false, "Include the body")
	cmd.Flags().BoolVar(&full, "full", false, "Include status, revision, links, comments and history")

	return cmd
}

// todoListing is what `hep todo list` was asked for. It has three answers:
// rows, the ready queue with --ready, and a search with words, a status or a
// kind that has no rows.
type todoListing struct {
	rows          client.RowQuery
	status        string
	closedSince   string
	after, limit  int
	ready, search bool
}

func (t todoCommands) list() *cobra.Command {
	var l todoListing

	cmd := t.operation("list [WORDS]", "List plans, tasks and sub-tasks, ready work, or what matches your words", 0, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			switch {
			case l.ready:
				return c.Ready(ctx, l.rows.Filter, l.after, l.limit)
			case l.search:
				query := client.SearchQuery{Kind: l.rows.Kind, Status: l.status, Filter: l.rows.Filter}
				if len(args) != 0 {
					query.Query = args[0]
				}

				return c.Search(ctx, query, l.after)
			default:
				return c.Rows(ctx, l.rows, l.after)
			}
		})
	cmd.Long = "List plans, tasks and sub-tasks whatever their status, one row each, last updated first.\n\n" +
		"--ready lists the ready queue instead, in claim order: what can be claimed now, so nothing closed.\n\n" +
		"WORDS, --status, or a --kind of board, decision or external search instead: items whose title or body has " +
		"the words, last updated first, each with its ID and title. Without --kind, a search covers every kind, " +
		"boards, decisions and external items too; '' as WORDS matches them all.\n\n" +
		"Closed items are listed too, but for --ready: leave them out with --open, or in a search pick a --status. " +
		"Without --assignee, all three list only unassigned items and your own (with --mine, every item you hold); " +
		"--assignee any lists everyone's."
	flags := cmd.Flags()
	todoFilterFlags(flags, &l.rows.Filter)
	flags.BoolVar(&l.ready, "ready", false, "List the ready queue, without claiming anything")
	flags.StringVar(&l.rows.Kind, "kind", "",
		"Only this kind: plan, task or subtask; board, decision and external search")
	flags.StringVar(&l.status, "status", "",
		"Search only this status, by name or category (open, in_progress, blocked or closed)")
	flags.BoolVar(&l.rows.Mine, "mine", false, "Only the items you hold a live claim on")
	flags.BoolVar(&l.rows.Open, "open", false, "Leave out closed items")
	flags.StringVar(&l.closedSince, "closed-since", "",
		"Of the closed items, only those closed at or after an RFC3339 timestamp")
	flags.StringSliceVar(
		&l.rows.With,
		"with",
		nil,
		"What each row adds: refs, resolution (comma-separated or repeated)",
	)
	flags.IntVar(&l.after, "after", 0, "Offset for the next page")
	flags.IntVar(&l.limit, "limit", 0, "With --ready: page size (server default when omitted, at most 50)")

	cmd.PreRunE = func(cmd *cobra.Command, args []string) error { return l.check(cmd.Flags(), args) }

	return cmd
}

// check settles which answer the flags and words ask for, and refuses the ones
// it does not take.
func (l *todoListing) check(flags *pflag.FlagSet, args []string) error {
	if l.after < 0 || l.limit < 0 || l.limit > 50 {
		return exit.New(exit.Usage, "--after must be nonnegative and --limit must be between 0 and 50")
	}

	l.search = len(args) != 0 || flags.Changed("status")

	switch l.rows.Kind {
	case "", client.KindPlan, client.KindTask, client.KindSubtask:
	case client.KindBoard, client.KindDecision, client.KindExternal:
		l.search = true
	default:
		return exit.New(exit.Usage, "--kind must be board, plan, task, subtask, decision or external")
	}

	rowsOnly := flags.Changed("mine") || flags.Changed("open") || flags.Changed("closed-since") || flags.Changed("with")

	switch {
	case l.ready && (l.search || rowsOnly || flags.Changed("kind")):
		return exit.New(exit.Usage, "--ready takes the queue filters, --after and --limit only")
	case !l.ready && flags.Changed("limit"):
		return exit.New(exit.Usage, "--limit goes with --ready")
	case l.search && rowsOnly:
		return exit.New(exit.Usage, "--mine, --open, --closed-since and --with do not go with words, --status or a "+
			"--kind of board, decision or external; pick a --status instead")
	}

	for _, with := range l.rows.With {
		if with != "refs" && with != "resolution" {
			return exit.New(exit.Usage, "--with takes refs and resolution")
		}
	}

	if flags.Changed("closed-since") {
		if l.rows.Open {
			return exit.New(exit.Usage, "--open and --closed-since cannot be combined")
		}

		var err error
		if l.rows.ClosedSince, err = time.Parse(time.RFC3339, l.closedSince); err != nil {
			return exit.New(exit.Usage, "--closed-since must be an RFC3339 timestamp")
		}
	}

	return nil
}

func (t todoCommands) create() *cobra.Command {
	var (
		items                            []client.NewItem
		bodyFile, acceptanceFile, status string
	)

	cmd := t.operation("create FILE", "Create a batch of items and their links atomically", 1, 1,
		func(ctx context.Context, c *client.Client, _ []string) (any, error) {
			created, err := c.Create(ctx, items)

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
	)

	cmd := t.operation("update ID", "Update task fields (optionally require a matching revision)", 1, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			return c.UpdateGated(ctx, args[0], patch)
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
	const use = "comment ID (TEXT | --file FILE)"

	var text, file string

	cmd := t.operation(use, "Post a comment on an item", 1, 2,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			id, err := c.Comment(ctx, args[0], text)

			return todoCommented{ID: id}, err
		})
	cmd.Flags().StringVar(&file, "file", "", "Read the comment from a text file (- for stdin)")
	cmd.PreRunE = func(cmd *cobra.Command, args []string) (err error) {
		fromFile := cmd.Flags().Changed("file")
		if fromFile == (len(args) == 2) {
			return exit.New(exit.Usage, "usage: hep todo "+use)
		}

		if fromFile {
			text, err = readTodoText(cmd, "file", file)

			return err
		}

		text = args[1]

		return nil
	}

	return cmd
}

func (t todoCommands) ask() *cobra.Command {
	var ask client.Ask

	cmd := t.operation("ask FILE", "Ask a person to decide; return decision IDs and the inbox link", 1, 1,
		func(ctx context.Context, c *client.Client, _ []string) (any, error) {
			return c.Ask(ctx, ask)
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
