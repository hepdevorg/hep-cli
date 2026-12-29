package cli

import (
	"context"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	client "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

func todoCommand(env *Env) *cobra.Command {
	var envName string

	group := &cobra.Command{
		Use:   "todo",
		Short: "Work the hepos Todo queue",
		Long: "Work the hepos Todo queue. Run `hep login` (device sign-in), store a scoped workspace key " +
			"(hep_, from Accounts → Workspace → API keys) with `hep key store todo`, or set " + todoKeyVariable +
			" to one; the variable wins over a stored key, which wins over the sign-in. Notifications require " +
			"the human sign-in.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return exit.New(exit.Usage, "unknown Todo command; run `hep todo --help`")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	group.PersistentFlags().StringVar(&envName, "env", gateway.DefaultEnv, "hepos environment (prod or qa)")

	commands := todoCommands{env: env, envName: &envName, auth: &todoAuth{}}
	group.AddCommand(
		commands.prime(),
		commands.ready(),
		commands.list(),
		commands.claim(),
		commands.heartbeat(),
		commands.done(),
		commands.release(),
		commands.show(),
		commands.create(),
		commands.update(),
		commands.link(),
		commands.comment(),
		commands.reply(),
		commands.feedback(),
		commands.ask(),
		commands.wait(),
		commands.search(),
		commands.notifications(),
	)

	return group
}

type todoCommands struct {
	env     *Env
	envName *string
	auth    *todoAuth // of an operation, once it signed in
}

// operation keeps argument validation, authentication, error mapping and output in one place.
func (t todoCommands) operation(
	use, short string, minArgs, maxArgs int,
	call func(context.Context, *client.Client, []string) (any, error),
) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) < minArgs || len(args) > maxArgs {
				return exit.New(exit.Usage, "usage: hep todo "+use)
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			c, auth, err := todoClient(t.env, cmd, *t.envName)
			if err != nil {
				return err
			}

			*t.auth = auth

			out, err := call(cmd.Context(), c, args)
			if err != nil {
				return todoError(err, auth)
			}

			return printTodo(cmd, out)
		},
	}
}

func todoFilterFlags(flags *pflag.FlagSet, filter *client.Filter) {
	flags.StringVar(
		&filter.Board,
		"board",
		"",
		"Limit work to this board's tasks and their sub-tasks, whatever their plan",
	)
	flags.StringVar(&filter.Under, "plan", "", "Limit work to this plan (or board) and everything below it")
	flags.StringSliceVar(&filter.Labels, "labels", nil, "Required labels (comma-separated or repeated)")
	flags.StringSliceVar(&filter.Skills, "skills", nil, "Your available skills (comma-separated or repeated)")
	flags.StringVar(&filter.Assignee, "assignee", "", "Assignee (any, user:ID or key:ID)")
}

func (t todoCommands) ready() *cobra.Command {
	var (
		filter       client.Filter
		after, limit int
	)

	cmd := t.operation("ready", "List ready work", 0, 0,
		func(ctx context.Context, c *client.Client, _ []string) (any, error) {
			return c.Ready(ctx, filter, after, limit)
		})
	todoFilterFlags(cmd.Flags(), &filter)
	cmd.Flags().IntVar(&after, "after", 0, "Offset for the next page")
	cmd.Flags().IntVar(&limit, "limit", 0, "Page size (server default when omitted, at most 50)")
	cmd.PreRunE = func(_ *cobra.Command, _ []string) error {
		if after < 0 || limit < 0 || limit > 50 {
			return exit.New(exit.Usage, "--after must be nonnegative and --limit must be between 0 and 50")
		}

		return nil
	}

	return cmd
}

func (t todoCommands) claim() *cobra.Command {
	var (
		filter  client.Filter
		options client.ClaimOptions
		next    bool
	)

	cmd := t.operation("claim [ID | --next]", "Claim a ready task by ID or take the next one", 0, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			if len(args) == 0 {
				return c.ClaimNext(ctx, filter, options)
			}

			return c.Claim(ctx, args[0], options)
		})
	todoFilterFlags(cmd.Flags(), &filter)
	cmd.Flags().BoolVar(&next, "next", false, "Claim the next matching task (default without ID)")
	cmd.Flags().BoolVar(&options.Full, "full", false, "Return the full item with the lease")
	cmd.Flags().BoolVar(&options.Body, "body", false, "Return the item's body too")
	cmd.Flags().
		IntVar(&options.LeaseSeconds, "lease-seconds", 0, "Lease length in seconds (server default when omitted)")
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		if len(args) != 0 && (next || todoHasFilter(cmd.Flags())) {
			return exit.New(exit.Usage, "claim by ID cannot be combined with --next or queue filters")
		}

		return todoLeaseValid(0, options.LeaseSeconds, false)
	}

	return cmd
}

func todoHasFilter(flags *pflag.FlagSet) bool {
	return flags.Changed("board") || flags.Changed("plan") || flags.Changed("labels") || flags.Changed("skills") ||
		flags.Changed("assignee")
}

func todoLeaseValid(lease int64, seconds int, required bool) error {
	if required && lease < 1 {
		return exit.New(exit.Usage, "--lease must be the positive fencing token from claim")
	}

	if seconds < 0 {
		return exit.New(exit.Usage, "--lease-seconds must be nonnegative")
	}

	return nil
}

// maxTodoHandoff is the most bytes of a handoff the API takes.
const maxTodoHandoff = 4096

// todoHandoff is the text --handoff or --handoff-file gives the item's next claimant.
type todoHandoff struct{ text, file string }

func (h *todoHandoff) flags(flags *pflag.FlagSet) {
	flags.StringVar(&h.text, "handoff", "", "What the next claimant needs to continue (at most 4,096 bytes)")
	flags.StringVar(&h.file, "handoff-file", "", "Read the handoff from a text file (- for stdin)")
}

// read sets out to the handoff given, if any. An empty one is refused: the API would keep the old text.
func (h *todoHandoff) read(cmd *cobra.Command, out *string) error {
	var text *string
	if err := todoFlagText(cmd, "handoff", h.file, &h.text, &text); err != nil || text == nil {
		return err
	}

	if *text == "" || len(*text) > maxTodoHandoff {
		return exit.New(exit.Usage, "the handoff must be 1 to 4,096 bytes")
	}

	*out = *text

	return nil
}

func (t todoCommands) heartbeat() *cobra.Command {
	var (
		beat    client.Heartbeat
		handoff todoHandoff
	)

	cmd := t.operation("heartbeat ID", "Extend a claim's lease", 1, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			expires, err := c.Heartbeat(ctx, args[0], beat)

			return todoHeartbeat{ExpiresAt: expires}, err
		})
	cmd.Flags().Int64Var(&beat.Lease, "lease", 0, "Fencing token from claim (required)")
	cmd.Flags().
		IntVar(&beat.LeaseSeconds, "lease-seconds", 0, "Lease length in seconds (server default when omitted)")
	handoff.flags(cmd.Flags())
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if err := todoLeaseValid(beat.Lease, beat.LeaseSeconds, true); err != nil {
			return err
		}

		return handoff.read(cmd, &beat.Handoff)
	}

	return cmd
}

func (t todoCommands) done() *cobra.Command {
	var (
		complete client.Complete
		filter   client.Filter
		next     bool
		file     string
		evidence string
		prs      []string
		handoff  todoHandoff
		cmd      *cobra.Command
	)

	cmd = t.operation("done ID", "Complete a claim and optionally file discovered work and claim again", 1, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			result, err := c.Complete(ctx, args[0], complete)
			t.created(cmd, complete.Discovered, result.Discovered)

			return todoCompletion{Completion: result, canceled: complete.Outcome == "canceled"}, err
		})
	flags := cmd.Flags()
	flags.Int64Var(&complete.Lease, "lease", 0, "Fencing token from claim (required)")
	flags.StringVar(&complete.Outcome, "outcome", "", "Completion outcome (done or canceled; default done)")
	flags.StringVar(&complete.Note, "note", "", "Completion note")
	flags.StringVar(&file, "discovered", "", "JSON array of new items (file or - for stdin)")
	flags.StringVar(&evidence, "evidence", "", "JSON array of {criterion, proof} for a plan (file or -)")
	flags.StringArrayVar(&prs, "pr", nil, "Pull request URL to link to the item (https; repeatable)")
	handoff.flags(flags)
	flags.BoolVar(&next, "next", false, "Claim the next matching task in the same operation")
	todoFilterFlags(flags, &filter)

	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if err := todoLeaseValid(complete.Lease, 0, true); err != nil {
			return err
		}

		if !next && todoHasFilter(cmd.Flags()) {
			return exit.New(exit.Usage, "queue filters on done require --next")
		}

		if next {
			complete.ClaimNext = &filter
		}

		if err := todoOneStdin(file, evidence, handoff.file); err != nil {
			return err
		}

		if err := handoff.read(cmd, &complete.Handoff); err != nil {
			return err
		}

		refs, err := todoPullRequests("--pr", prs)
		if err != nil {
			return err
		}

		complete.Refs = refs

		if cmd.Flags().Changed("evidence") {
			if err := readTodoJSON(cmd, evidence, &complete.Evidence); err != nil {
				return err
			}
		}

		if cmd.Flags().Changed("discovered") {
			return readTodoJSON(cmd, file, &complete.Discovered)
		}

		return nil
	}

	return cmd
}

func (t todoCommands) release() *cobra.Command {
	var (
		release    client.Release
		discovered string
		prs        []string
		handoff    todoHandoff
		cmd        *cobra.Command
	)

	cmd = t.operation("release ID", "Give a claimed task back to the queue", 1, 1,
		func(ctx context.Context, c *client.Client, args []string) (any, error) {
			released, err := c.Release(ctx, args[0], release)
			t.created(cmd, release.Discovered, released.Discovered)

			return todoReleased{ID: args[0], Discovered: released.Discovered}, err
		})
	cmd.Flags().Int64Var(&release.Lease, "lease", 0, "Fencing token from claim (required)")
	cmd.Flags().StringVar(&release.Reason, "reason", "", "Reason for giving back the claim")
	handoff.flags(cmd.Flags())
	cmd.Flags().StringVar(&discovered, "discovered", "", "JSON array of new items found meanwhile (file or -)")
	cmd.Flags().StringArrayVar(&prs, "pr", nil, "Pull request URL to link to the item (https; repeatable)")
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		if err := todoLeaseValid(release.Lease, 0, true); err != nil {
			return err
		}

		if err := todoOneStdin(discovered, handoff.file); err != nil {
			return err
		}

		if err := handoff.read(cmd, &release.Handoff); err != nil {
			return err
		}

		refs, err := todoPullRequests("--pr", prs)
		if err != nil {
			return err
		}

		release.Refs = refs

		if cmd.Flags().Changed("discovered") {
			return readTodoJSON(cmd, discovered, &release.Discovered)
		}

		return nil
	}

	return cmd
}

type todoHeartbeat struct {
	ExpiresAt time.Time `json:"expires_at"`
}

type todoReleased struct {
	ID         string   `json:"id"`
	Discovered []string `json:"discovered,omitempty"`
}
