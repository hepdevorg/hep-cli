package cli

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/url"
	"os"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	client "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

func (t todoCommands) show() *cobra.Command {
	var (
		full bool
		cmd  *cobra.Command
	)

	cmd = t.operation("show ID", "Show a task (lean unless --full is set)", 1, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			if !full {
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
	cmd.Flags().BoolVar(&full, "full", false, "Include status, revision, links, comments and history")

	return cmd
}

func (t todoCommands) create() *cobra.Command {
	var items []client.NewItem

	cmd := t.operation("create FILE", "Create a batch of items and their links atomically", 1, 1,
		func(ctx context.Context, c *client.Client, _ []string) (any, error) {
			ids, err := c.Create(ctx, items)

			return todoCreated{IDs: ids}, err
		})
	cmd.Long = "Create a batch from a JSON array of items. Use - to read the array from stdin."
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		return readTodoJSON(cmd, args[0], &items)
	}

	return cmd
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

		title, body, acceptance, status, assignee, parent, deferUntil string
	)

	cmd := t.operation("update ID", "Update task fields (optionally require a matching revision)", 1, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			updated, err := c.UpdateGated(ctx, args[0], patch)

			return todoUpdated{Rev: updated.Rev, Gate: updated.Gate}, err
		})
	flags := cmd.Flags()
	flags.Int64Var(&rev, "if-rev", 0, "Only update the item at this revision")
	flags.StringVar(&title, "title", "", "Replace the title")
	flags.StringVar(&body, "body", "", "Replace the body")
	flags.StringVar(&acceptance, "acceptance", "", "Replace the acceptance criteria")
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
	flags.StringVar(&parent, "parent", "", "Set the parent (empty clears)")
	flags.StringVar(&deferUntil, "defer-until", "", "Defer until an RFC3339 timestamp")
	flags.BoolVar(&patch.ClearDefer, "clear-defer", false, "Clear the defer timestamp")

	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		flags := cmd.Flags()

		if flags.Changed("defer-until") && patch.ClearDefer {
			return exit.New(exit.Usage, "--defer-until and --clear-defer cannot be combined")
		}

		patch.IfRev = todoFlagValue(flags, "if-rev", &rev)
		patch.Title = todoFlagValue(flags, "title", &title)
		patch.Body = todoFlagValue(flags, "body", &body)
		patch.Acceptance = todoFlagValue(flags, "acceptance", &acceptance)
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

		patch.Parent = todoFlagValue(flags, "parent", &parent)
		if patch.Parent != nil && *patch.Parent == "" {
			parent = "-"
		}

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
	return t.operation("comment ID TEXT", "Post a comment on an item", 2, 2,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			id, err := c.Comment(ctx, args[0], args[1])

			return todoCommented{ID: id}, err
		})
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

func (t todoCommands) search() *cobra.Command {
	var (
		filter client.Filter
		after  int
	)

	cmd := t.operation("search [QUERY]", "Search Todo items", 0, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			var query string
			if len(args) != 0 {
				query = args[0]
			}

			return c.Search(ctx, query, filter, after)
		})
	todoFilterFlags(cmd.Flags(), &filter)
	cmd.Flags().IntVar(&after, "after", 0, "Offset for the next page")
	cmd.PreRunE = func(_ *cobra.Command, _ []string) error {
		if after < 0 {
			return exit.New(exit.Usage, "--after must be nonnegative")
		}

		return nil
	}

	return cmd
}

func readTodoJSON(cmd *cobra.Command, path string, out any) (err error) {
	const maxBytes = 16 << 20

	input := cmd.InOrStdin()

	if path != "-" {
		file, err := os.Open(path) // #nosec G304 -- explicitly selected local input, never executed.
		if err != nil {
			return exit.New(exit.Usage, "cannot open Todo JSON input")
		}

		defer func() {
			if closeErr := file.Close(); closeErr != nil && err == nil {
				err = exit.New(exit.Usage, "cannot close Todo JSON input")
			}
		}()

		input = file
	}

	body, err := io.ReadAll(io.LimitReader(input, maxBytes+1))
	if err != nil {
		return exit.New(exit.Usage, "cannot read Todo JSON input")
	}

	if len(body) > maxBytes {
		return exit.New(exit.Usage, "Todo JSON input exceeds 16 MiB")
	}

	if err := sonic.Unmarshal(body, out); err != nil || bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		return exit.New(exit.Usage, "invalid Todo JSON input")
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
	IDs []string `json:"ids"`
}

type todoUpdated struct {
	Rev  int64  `json:"rev"`
	Gate string `json:"gate,omitempty"`
}

type todoCommented struct {
	ID int64 `json:"id"`
}
