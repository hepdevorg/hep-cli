package cli

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	client "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/exit"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

// todoFeedback is what was said on one plan. The comment that holds the notes
// of one of Answers is not among Comments: the answer has them.
type todoFeedback struct {
	Plan             string           `json:"plan"`
	Title            string           `json:"title"`
	Answers          []todoGateAnswer `json:"answers"`
	Comments         []client.Comment `json:"comments"`
	CommentsRevision int64            `json:"comments_revision"`

	gate string // the plan's newest gate, "" when it has none
	// seen is the last event of the plan, and of each gate read, that what was
	// said has.
	seen map[string]int64
}

// todoGateAnswer is an answer to a plan's gate. Number counts the answers the
// gate had: from 2 on, this one changed an earlier one.
type todoGateAnswer struct {
	client.Answer

	Number int64 `json:"answer_number"`
}

type todoFeedbacks struct {
	Feedback []todoFeedback `json:"feedback"`

	named bool
}

func (t todoCommands) feedback() *cobra.Command {
	var (
		flags   listenFlags
		sending bool
	)

	command := &cobra.Command{
		Use:   "feedback [PLAN...]",
		Short: "Show what was said on the plans of this agent session",
		Long: "Show the comments, notes and gate answers on the plans this agent session published that it hasn't " +
			"read yet. A session publishes a plan when it creates it, asks its gate or updates it. In omp and " +
			"Claude Code, hep knows the session. Name plans to show everything said on them, in any terminal.\n\n" +
			"--wait keeps asking until a person comments or answers the gate, or another agent leaves notes, " +
			"through lost connections and ended sign-ins. It prints who did what, never what they wrote. The hepos " +
			"plugin runs it while the agent is idle. It exits 3 when the session published no plan in the last 14 " +
			"days, and 6 when another hep already waits for the session.\n\n" +
			"--sending is for a hook that runs before the todo_comment tool of hepos MCP. It reads the call from " +
			"stdin and leaves that comment out as the session's own. It stores no text and prints nothing.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(onlyShaped(args, todoItemID)) != len(args) {
				return exit.New(exit.Usage, "name at most 20 plans by their IDs, such as TODO-9")
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if sending {
				return t.sendingThroughMCP(cmd)
			}

			return t.runFeedback(cmd, args, flags)
		},
	}

	flags.add(command.Flags(), "Wait until there is something to tell the session of")
	command.Flags().BoolVar(&sending, "sending", false,
		"Take the todo_comment call on stdin for this session's own, before a harness makes it")
	command.PreRunE = func(cmd *cobra.Command, args []string) error {
		if sending && (len(args) != 0 || cmd.Flags().Changed("wait") || cmd.Flags().Changed("session") ||
			cmd.Flags().Changed("while")) {
			return exit.New(exit.Usage, "--sending takes no plans and no other flag of feedback")
		}

		return nil
	}

	return command
}

// sendingThroughMCP records the comment that the session is about to send with
// the todo_comment tool of hepos MCP, where hep never sees it or its answer.
func (t todoCommands) sendingThroughMCP(cmd *cobra.Command) error {
	var call struct {
		Input struct {
			client.NewComment

			ID string `json:"id"`
		} `json:"tool_input"`
	}

	if err := readTodoJSON(cmd, "-", &call); err != nil {
		return err
	}

	comment := call.Input.NewComment
	if !todoItemID.MatchString(call.Input.ID) || comment.Body == "" && len(comment.Notes) == 0 {
		return exit.New(exit.Usage, "--sending reads a call of the todo_comment tool")
	}

	auth, err := todoIdentity(t.env, cmd, *t.envName)
	if err != nil {
		return err
	}

	*t.auth = auth
	t.writing(cmd, call.Input.ID, comment, true)

	return nil
}

func (t todoCommands) runFeedback(cmd *cobra.Command, args []string, flags listenFlags) error {
	id, err := flags.of(t.env.Source, len(args) != 0, "name the plans to read",
		"--wait listens to every plan the session published; name no plans")
	if err != nil {
		return err
	}

	profile, err := todoProfile(t.env, cmd, *t.envName)
	if err != nil {
		return err
	}

	var session todoSession

	if id != "" {
		if session, err = openTodoSession(t.env.Source, profile, id); err != nil {
			return err
		}
	}

	switch {
	case flags.wait:
		return t.waitForFeedback(cmd, profile, session, flags.while)
	case len(args) != 0:
		return t.showNamedFeedback(cmd, args, session)
	default:
		return t.showNewFeedback(cmd, session)
	}
}

// showNamedFeedback prints everything said on the plans.
func (t todoCommands) showNamedFeedback(cmd *cobra.Command, plans []string, session todoSession) error {
	c, auth, err := todoClient(t.env, cmd, *t.envName)
	if err != nil {
		return err
	}

	said := make([]todoFeedback, 0, len(plans))

	for i, plan := range plans {
		if slices.Contains(plans[:i], plan) {
			continue
		}

		one, err := readTodoFeedback(cmd.Context(), c, plan, func(string) int64 { return 0 })
		if err != nil {
			return todoError(err, auth)
		}

		said = append(said, one)
	}

	if err = printTodo(cmd, todoFeedbacks{Feedback: said, named: true}); err != nil || session.log.path == "" {
		return err
	}

	session.workspace = auth.workspace()

	return session.read(said)
}

// showNewFeedback prints what the session hasn't read, and then records it as
// read.
func (t todoCommands) showNewFeedback(cmd *cobra.Command, session todoSession) error {
	log, err := session.log.read()
	if err != nil {
		return err
	}

	said := []todoFeedback{}

	if plans := log.listening(todoClock(t.env)()); len(plans) != 0 {
		c, auth, err := todoClient(t.env, cmd, *t.envName)
		if err != nil {
			return err
		}

		session.workspace = auth.workspace()

		here, elsewhere := session.here(plans)
		if len(here) == 0 {
			return errTodoElsewhere()
		}

		for _, plan := range elsewhere {
			t.env.warnOnce(
				cmd.ErrOrStderr(),
			)(
				"plan " + todoText(plan) + " of this session is of another workspace or key",
			)
		}

		known, err := session.known.read()
		if err != nil {
			return err
		}

		news, err := session.news(cmd.Context(), c, known, here)
		if err != nil {
			return todoError(err, auth)
		}

		if err = session.unread(news.said); err != nil {
			return err
		}

		for _, plan := range news.missing {
			t.env.warnOnce(cmd.ErrOrStderr())("plan " + todoText(plan) + " of this session is not in this workspace")
		}

		said = slices.DeleteFunc(news.said, func(f todoFeedback) bool {
			return len(f.Comments) == 0 && len(f.Answers) == 0
		})
	}

	if err = printTodo(cmd, todoFeedbacks{Feedback: said}); err != nil {
		return err
	}

	return session.read(said)
}

func errTodoElsewhere() error {
	return exit.New(exit.NotFound, "this session published its plans in another workspace, or with another key")
}

// todoNews is what was said on the plans of a session.
type todoNews struct {
	said []todoFeedback
	// follow are the items whose events tell of more: the plans and their
	// newest gates. missing are the plans this sign-in does not reach.
	follow, missing []string
	// seen has the last event of each item that said has, and cursor one that
	// all of said was read after.
	seen   map[string]int64
	cursor int64
}

// news reads what was said on the plans, less the answers the session read.
func (s todoSession) news(
	ctx context.Context, c *client.Client, known *todoKnown, plans []string,
) (todoNews, error) {
	news := todoNews{seen: map[string]int64{}}

	var gone error

	for _, plan := range plans {
		said, err := readTodoFeedback(ctx, c, plan, func(gate string) int64 { return known.Gates[s.gateKey(gate)] })
		if client.IsCode(err, "not_found") {
			news.missing, gone = append(news.missing, plan), err

			continue
		}

		if err != nil {
			return news, err
		}

		// Whatever is read later has every event up to the first plan's last one.
		if len(news.said) == 0 {
			news.cursor = said.seen[plan]
		}

		maps.Copy(news.seen, said.seen)

		news.said, news.follow = append(news.said, said), append(news.follow, plan)
		if said.gate != "" {
			news.follow = append(news.follow, said.gate)
		}
	}

	if len(news.said) == 0 {
		return news, gone
	}

	return news, nil
}

// todoLastEvent is the position of an item's last event in its full read.
func todoLastEvent(item *client.Item) int64 {
	var last int64
	for i := range item.History {
		last = max(last, item.History[i].Seq)
	}

	return last
}

// readTodoFeedback reads what was said on the plan id. read answers the number
// of the last answer read of a gate, and only later ones are answered.
func readTodoFeedback(
	ctx context.Context, c *client.Client, id string, read func(gate string) int64,
) (todoFeedback, error) {
	item, err := c.ShowFull(ctx, id)
	if err != nil {
		return todoFeedback{}, err
	}

	if item.Kind != client.KindPlan {
		return todoFeedback{}, &apiFailure{code: exit.Usage, message: todoText(id) + " is not a plan"}
	}

	// The full read has both, but reads them before its history: an event there may be of a comment or an answer
	// that is not. Read after it, they have all that the history tells.
	comments, err := todoComments(ctx, c, id, 0, client.Comments{Comments: []client.Comment{}})
	if err != nil {
		return todoFeedback{}, err
	}

	if comments.Revision == 0 {
		return todoFeedback{}, todoFeedbackUnsupported()
	}

	said := todoFeedback{
		Plan: item.ID, Title: item.Title, Answers: []todoGateAnswer{}, Comments: comments.Comments,
		CommentsRevision: comments.Revision, seen: map[string]int64{item.ID: todoLastEvent(&item)},
	}

	if item.PlanReview != nil && item.PlanReview.Gate != nil {
		said.gate = item.PlanReview.Gate.ID
	}

	answers, err := todoAnswersOf(ctx, c, id)
	if err != nil {
		return todoFeedback{}, err
	}

	numbers := map[string]int64{}

	for i := range answers {
		gate := answers[i].Decision
		if gate != said.gate && read(gate) != 0 {
			continue // only the newest gate's answer can change
		}

		number, last, err := todoGateNumber(ctx, c, gate, item.ID)
		if err != nil {
			return todoFeedback{}, err
		}

		// Another plan's gate can block this one too: only the read of its plan tells what it answered.
		if number != 0 {
			said.seen[gate] = last
		}

		if number > read(gate) {
			numbers[gate] = number
		}
	}

	if len(numbers) == 0 {
		return said, nil
	}

	// Read after the numbers: an answer that changes in between is shown twice, and never missed.
	if answers, err = todoAnswersOf(ctx, c, id); err != nil {
		return todoFeedback{}, err
	}

	for i := range answers {
		if number := numbers[answers[i].Decision]; number != 0 {
			said.add(todoGateAnswer{Answer: answers[i], Number: number})
		}
	}

	return said, nil
}

func todoFeedbackUnsupported() error {
	const next = "read the plan with `hep todo show`, or try again once hepos Todo is updated"

	return &apiFailure{
		code: exit.Blocked, problem: "notes_unsupported", next: next,
		message: "this hepos Todo does not say yet who comments on a plan, nor has notes; " + next,
	}
}

// todoAnswersOf answers every answer the item id waits on.
func todoAnswersOf(ctx context.Context, c *client.Client, id string) ([]client.Answer, error) {
	var answers []client.Answer

	for after := int64(0); ; {
		page, err := c.Answers(ctx, id, after)
		if err != nil {
			return nil, err
		}

		answers = append(answers, page.Answers...)

		if page.Next == 0 {
			return answers, nil
		}

		if page.Next <= after {
			return nil, todoReadFailed("hepos Todo answered the same page of answers again, so the rest cannot be read")
		}

		after = page.Next
	}
}

// todoGateNumber is the number of the decision's last answer, 0 when it is not
// a gate of the plan, and the last event that number has.
func todoGateNumber(ctx context.Context, c *client.Client, id, plan string) (number, last int64, err error) {
	item, err := c.ShowFull(ctx, id)
	if err != nil {
		return 0, 0, err
	}

	var decision struct {
		AnswerNumber int64            `json:"answer_number"`
		Approves     *client.Approves `json:"approves"`
	}

	if sonic.Unmarshal(item.Decision, &decision) != nil {
		return 0, 0, todoReadFailed("hepos Todo answered a decision hep cannot read")
	}

	if decision.Approves == nil || decision.Approves.Plan != plan {
		return 0, todoLastEvent(&item), nil
	}

	return decision.AnswerNumber, todoLastEvent(&item), nil
}

// add adds an answer with all its notes, which its comment has.
func (f *todoFeedback) add(answer todoGateAnswer) {
	at := slices.IndexFunc(f.Comments, func(c client.Comment) bool { return c.ID == answer.Comment })
	if at >= 0 {
		answer.Notes, answer.NotesLeftOut = make([]client.AnswerNote, len(f.Comments[at].Notes)), 0

		for i := range f.Comments[at].Notes {
			note := &f.Comments[at].Notes[i]
			answer.Notes[i] = client.AnswerNote{
				ID: note.ID, Revision: note.Revision, Part: note.Part, Passage: note.Passage, Text: note.Text,
				Follows: note.Follows,
			}
		}

		f.Comments = slices.Delete(f.Comments, at, at+1)
	}

	f.Answers = append(f.Answers, answer)
}

// writeTodoFeedback prints what was said on each plan.
func writeTodoFeedback(cmd *cobra.Command, text *strings.Builder, said *todoFeedbacks) {
	noted, empty := false, true

	for i := range said.Feedback {
		f := &said.Feedback[i]
		if len(f.Answers) == 0 && len(f.Comments) == 0 {
			continue
		}

		empty = false

		fmt.Fprintf(text, "Plan %s  %s\n", todoText(f.Plan), todoText(f.Title))

		for j := range f.Answers {
			answer := &f.Answers[j]
			noted = noted || len(answer.Notes) != 0

			fmt.Fprintf(text, "Gate answered by %s", todoText(cmp.Or(answer.By, "somebody unknown")))
			writeTodoAt(text, answer.At)

			if answer.Number > 1 {
				text.WriteString(", changing an earlier answer")
			}

			text.WriteByte('\n')
			writeTodoAnswer(cmd, text, &answer.Answer)
		}

		writeTodoPlanComments(text, f.Comments)

		noted = noted || slices.ContainsFunc(f.Comments, func(c client.Comment) bool { return len(c.Notes) != 0 })
	}

	switch {
	case empty && said.named:
		text.WriteString("Nobody said anything yet.\n")
	case empty:
		text.WriteString("Nothing was said on this session's plans that it hasn't read.\n")
	}

	if noted {
		text.WriteString("Next: act on each note, then say what you did about it, or ask, with: " +
			commandHint(cmd, "hep todo reply FILE") + "\n" +
			`  FILE is a JSON array such as [{"note":"12.1","kind":"done","text":"…"}]; kind is done or question.` + "\n")
	}
}

// waitForFeedback asks until there is something to tell the session, says who
// did what, and records that it did.
func (t todoCommands) waitForFeedback(
	cmd *cobra.Command, profile gateway.Profile, session todoSession, while int,
) error {
	now := todoClock(t.env)

	// Most sessions never publish a plan: say so before anything else.
	log, err := session.log.read()
	if err != nil {
		return err
	}

	nothing := exit.New(exit.NotFound, "this session published no plan in the last 14 days")
	if len(log.listening(now())) == 0 {
		return nothing
	}

	listener := newListener(session.log.path, profile, while, now)
	if t.env.Todo != nil && t.env.Todo.Sleep != nil {
		listener.sleep = t.env.Todo.Sleep
	}

	var (
		c    *client.Client
		auth todoAuth
		// cursor is the last event looked at, and read what the plans had last.
		// An event read does not have says that there may be news, and the plans
		// are read again: stale.
		cursor int64
		read   todoNews
		heard  []string // the plans read last
		stale  = true
	)

	connect := func() (err error) {
		c, auth, err = todoClient(t.env, cmd, *t.envName)
		session.workspace = auth.workspace()

		return err
	}
	lost := func(err error) asked {
		// The next connection can be to another workspace, whose events count apart.
		c, stale, cursor = nil, true, 0

		return asked{lost: err}
	}

	return listener.listen(cmd.Context(), func(ctx context.Context) (asked, error) {
		log, err := session.log.read()
		if err != nil {
			return asked{}, err
		}

		known, err := session.known.read()
		if err != nil {
			return asked{}, err
		}

		published := log.listening(now())
		if len(published) == 0 {
			return asked{}, nothing
		}

		if c == nil {
			if err = connect(); err != nil {
				return lost(err), nil
			}
		}

		plans, _ := session.here(published)
		if len(plans) == 0 {
			return lost(errTodoElsewhere()), nil
		}

		plans = plans[:min(len(plans), maxTodoFollowed)]

		stale = stale || !slices.Equal(plans, heard)
		if !stale {
			stale, err = read.happened(ctx, c, &cursor)
		}

		if err == nil && stale {
			read, err = session.news(ctx, c, known, plans)
		}

		if err != nil {
			return lost(todoError(err, auth)), nil
		}

		if stale {
			heard, stale = plans, false
			cursor = cmp.Or(cursor, read.cursor)

			if err = session.unread(read.said); err != nil {
				return asked{}, err
			}

			if told := session.untold(log, read.said, while); len(told) != 0 {
				return asked{told: true}, tellTodo(cmd, profile, session, while, told)
			}
		}

		return asked{pause: listenPause(now().Sub(log.last()))}, nil
	})
}

// happened reports whether anything happened after cursor that n does not have,
// and moves cursor past all that did. Of a gate only answers count: that there
// is a new one is an event of its plan too.
func (n *todoNews) happened(ctx context.Context, c *client.Client, cursor *int64) (bool, error) {
	for happened := false; ; {
		page, err := c.Events(ctx, *cursor, n.follow)
		if err != nil {
			return happened, err
		}

		happened = happened || slices.ContainsFunc(page.Events, func(e client.Event) bool {
			return e.Seq > n.seen[e.Item] && (e.Type == "answered" ||
				slices.ContainsFunc(n.said, func(f todoFeedback) bool { return f.Plan == e.Item }))
		})

		moved := page.Cursor > *cursor
		*cursor = max(*cursor, page.Cursor)

		if len(page.Events) == 0 || !moved {
			return happened, nil
		}
	}
}

// todoTold is something to tell a session of, and its names in todoLog.Told.
type todoTold struct {
	line string
	keys []string
}

// untold is what of said ends the wait of a session that listens for process.
func (s todoSession) untold(log *todoLog, said []todoFeedback, process int) []todoTold {
	var told []todoTold

	add := func(line string, keys ...string) {
		if log.Told.due(keys[0], process) {
			told = append(told, todoTold{line, keys})
		}
	}

	for i := range said {
		f := &said[i]
		plan := fmt.Sprintf(`your plan "%s" (%s)`, gateway.Clean(f.Title, 120), gateway.Clean(f.Plan, 40))

		for j := range f.Answers {
			answer := &f.Answers[j]

			did := "asked for changes on"
			if answer.Answer.Answer == todoApprove {
				did = "approved"
			}

			if answer.Number > 1 {
				did = "changed the answer and " + did
			}

			with := ""
			if notes := len(answer.Notes) + answer.NotesLeftOut; notes != 0 {
				with = ", with " + todoCount(notes)
			}

			keys := []string{s.toldAnswer(answer.Decision, answer.Number)}
			if answer.Comment != 0 {
				keys = append(keys, toldComment(answer.Comment))
			}

			add(fmt.Sprintf("%s %s %s%s.", cmp.Or(gateway.Clean(answer.By, 80), "Someone"), did, plan, with), keys...)
		}

		for j := range f.Comments {
			comment := &f.Comments[j]
			if !todoWakes(comment) {
				continue
			}

			did := "commented on"
			if notes := len(comment.Notes); notes != 0 {
				did = "left " + todoCount(notes) + " on"
			}

			add(fmt.Sprintf("%s %s %s.", todoCommenter(comment), did, plan), toldComment(comment.ID))
		}
	}

	return told
}

func todoCount(notes int) string {
	if notes == 1 {
		return "1 note"
	}

	return fmt.Sprintf("%d notes", notes)
}

// todoWakes reports a comment that starts a session again: a person's, or an
// agent's with notes. A user's comment from before hepos Todo recorded who
// writes counts as the person's, as it may be.
func todoWakes(comment *client.Comment) bool {
	switch comment.Author {
	case client.AuthorPerson:
		return true
	case client.AuthorAgent:
		return len(comment.Notes) != 0
	default:
		return comment.Author == "" && strings.HasPrefix(comment.Actor, "user:")
	}
}

func todoCommenter(comment *client.Comment) string {
	name := cmp.Or(gateway.Clean(cmp.Or(comment.ActorName, comment.Actor), 80), "someone")
	if comment.Author != client.AuthorAgent {
		return name
	}

	return strings.TrimSpace("Agent "+gateway.Clean(comment.Harness, 40)) + " for " + name
}

// tellTodo prints the note that starts the session again. It leaves what
// people and agents wrote to `hep todo feedback`, which the agent reads as an
// answer of a command it ran.
func tellTodo(
	cmd *cobra.Command, profile gateway.Profile, session todoSession, process int, told []todoTold,
) error {
	lines := make([]string, 0, len(told)+1)

	for _, one := range told {
		if !slices.Contains(lines, one.line) {
			lines = append(lines, one.line)
		}
	}

	lines = append(lines, "This is the next step of your work in hepos Todo: run `hep todo feedback"+
		envFlag(profile.Name)+"` to read it, and act on it.")

	if err := session.log.update(func(log *todoLog) {
		for _, one := range told {
			for _, key := range one.keys {
				log.Told.add(key, process)
			}
		}
	}); err != nil {
		return err
	}

	return printNote(cmd, lines)
}

// unreadPlans names the plans of the session with comments it hasn't read.
func (t todoCommands) unreadPlans(
	ctx context.Context, cmd *cobra.Command, c *client.Client, auth todoAuth,
) ([]string, error) {
	sessions := agentSessions(t.env.Source)
	if len(sessions) == 0 {
		return nil, nil
	}

	profile, err := todoProfile(t.env, cmd, *t.envName)
	if err != nil {
		return nil, err
	}

	session, err := openTodoSession(t.env.Source, profile, sessions[0])
	if err != nil {
		return nil, err
	}

	log, err := session.log.read()
	if err != nil {
		return nil, err
	}

	session.workspace = auth.workspace()

	here, _ := session.here(log.listening(todoClock(t.env)()))

	var unread []string

	for _, plan := range here {
		comments, err := todoComments(ctx, c, plan, 0, client.Comments{})
		if client.IsCode(err, "not_found") {
			continue
		}

		if err != nil {
			return unread, todoError(err, auth)
		}

		if comments.Revision == 0 {
			return unread, todoFeedbackUnsupported()
		}

		said := []todoFeedback{{Plan: plan, Comments: comments.Comments}}
		if err = session.unread(said); err != nil {
			return unread, err
		}

		if len(said[0].Comments) != 0 {
			unread = append(unread, plan)
		}
	}

	return unread, nil
}
