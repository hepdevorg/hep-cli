package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	client "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	// todoState names hepos Todo's directory of local state.
	todoState = "todo"
	// todoKnownDir holds what each session read and wrote, apart from
	// sessionsDir: a record there means that the session published a plan.
	todoKnownDir = "known"
	// maxTodoFollowed bounds the plans a listener follows: hepos Todo answers
	// the events of 100 items at once, a plan and its gate each.
	maxTodoFollowed = 50
	// todoSentAround is how far from the time hep sent a comment hepos Todo can
	// say it was written: the two clocks differ. One sent through hepos MCP can
	// be written much later, as it can wait for a person to approve the call.
	todoSentAround = time.Hour
)

// publishedPlan is a plan the session created, asked the gate of or changed,
// and when it last did. Plans of two workspaces can have the same ID.
type publishedPlan struct {
	At        time.Time `json:"at"`
	ID        string    `json:"id"`
	Workspace string    `json:"workspace"`
}

// todoLog is what one agent session published in one environment, and what
// people and agents said there that it was told of.
type todoLog struct {
	Told  toldAnswers     `json:"told,omitempty"`
	Plans []publishedPlan `json:"plans"`
}

// todoKnown is what one agent session read and wrote in one environment, also
// before it published a plan.
type todoKnown struct {
	// Comments are those it read or wrote, whose IDs no two workspaces share.
	Comments []int64 `json:"comments,omitempty"`
	// Gates has the number of the last answer it read of each gate, and Shown
	// the time of the one a command showed it without the number, by gateKey.
	Gates map[string]int64     `json:"gates,omitempty"`
	Shown map[string]time.Time `json:"shown,omitempty"`
	// Sending are the comments it sent without an answer that says what became
	// of them.
	Sending []sentComment `json:"sending,omitempty"`
}

// sentComment is a comment by its todoDigest, never its text.
type sentComment struct {
	At     time.Time `json:"at"`
	Digest string    `json:"digest"`
	MCP    bool      `json:"mcp,omitempty"`
}

// todoSession is where hep keeps what it knows of an agent session.
type todoSession struct {
	log   sessionFile[todoLog]
	known sessionFile[todoKnown]
	// workspace is that of the sign-in, "" before there is one.
	workspace string
}

func openTodoSession(source config.Source, profile gateway.Profile, session string) (todoSession, error) {
	log, err := openSession[todoLog](source, todoState, sessionsDir, profile, session)
	if err != nil {
		return todoSession{}, err
	}

	known, err := openSession[todoKnown](source, todoState, todoKnownDir, profile, session)

	return todoSession{log: log, known: known}, err
}

// gateKey names a gate apart from those of other workspaces.
func (s todoSession) gateKey(gate string) string { return s.workspace + "/" + gate }

// todoPlanID is the ID hepos Todo gives the plan typed names, which it also
// takes with zeros before the number.
func todoPlanID(typed string) string {
	key, number, _ := strings.Cut(typed, "-")

	return key + "-" + strings.TrimLeft(number, "0")
}

// digest tells a comment on plan from any other by all that hepos Todo keeps
// and answers of it.
func (s todoSession) digest(plan string, comment client.NewComment) (string, error) {
	notes := slices.Clone(comment.Notes)
	for i := range notes {
		notes[i].Before, notes[i].After = "", ""
	}

	if comment.Notes = notes; len(notes) != 0 && strings.TrimSpace(comment.Body) == "" {
		comment.Body = ""
	}

	body, err := sonic.Marshal(comment)
	if err != nil {
		return "", err
	}

	sum := sha256.Sum256([]byte(s.gateKey(plan) + "\n" + string(body)))

	return hex.EncodeToString(sum[:]), nil
}

func todoClock(env *Env) func() time.Time {
	if env.Todo != nil && env.Todo.Now != nil {
		return env.Todo.Now
	}

	return time.Now
}

// inSessions records something in each agent session hep runs in. What it is
// about is done by now, so a failure is a warning that says the loss.
func (t todoCommands) inSessions(cmd *cobra.Command, loss string, record func(todoSession) error) {
	for _, id := range agentSessions(t.env.Source) {
		profile, err := todoProfile(t.env, cmd, *t.envName)
		if err == nil {
			var session todoSession
			if session, err = openTodoSession(t.env.Source, profile, id); err == nil {
				session.workspace = t.auth.workspace()
				err = record(session)
			}
		}

		if err != nil {
			t.env.warnOnce(cmd.ErrOrStderr())(loss + ": " + err.Error())
		}

		forgetOldFiles(t.env.Source, todoState, todoClock(t.env)(), sessionsDir, todoKnownDir)
	}
}

// published records that the session published the plan, so it hears what is
// said on it.
func (t todoCommands) published(cmd *cobra.Command, plan string) {
	now := todoClock(t.env)().UTC()

	t.inSessions(cmd, "this session won't hear what is said on "+todoText(plan)+" by itself",
		func(session todoSession) error {
			return session.log.update(func(log *todoLog) {
				log.Plans = slices.DeleteFunc(log.Plans, func(p publishedPlan) bool {
					return p.ID == plan && p.Workspace == session.workspace
				})
				log.Plans = append(log.Plans, publishedPlan{ID: plan, Workspace: session.workspace, At: now})
			})
		})
}

// created records the plans among the items just created as ids.
func (t todoCommands) created(cmd *cobra.Command, items []client.NewItem, ids []string) {
	for i, id := range ids {
		if i < len(items) && items[i].Kind == client.KindPlan {
			t.published(cmd, id)
		}
	}
}

// writing records that the session sends a comment on plan, before it does:
// another session of the same person has the same actor, and a listener can
// read the comment before its ID is known here. The function it answers records
// what became of it. One that hepos Todo did not clearly refuse may stand, so it
// stays known by its digest.
func (t todoCommands) writing(
	cmd *cobra.Command, plan string, comment client.NewComment, mcp bool,
) func(int64, error) {
	const loss = "this session may be told of its own comment"

	at := todoClock(t.env)().UTC()

	t.inSessions(cmd, loss, func(session todoSession) error {
		digest, err := session.digest(todoPlanID(plan), comment)
		if err != nil {
			return err
		}

		return session.known.update(func(known *todoKnown) {
			known.Sending = append(known.Sending, sentComment{At: at, Digest: digest, MCP: mcp})
		})
	})

	return func(id int64, err error) {
		problem, refused := errors.AsType[*client.Error](err)
		if err != nil && (!refused || problem.Status >= http.StatusInternalServerError) {
			return
		}

		t.inSessions(cmd, loss, func(session todoSession) error {
			digest, err := session.digest(todoPlanID(plan), comment)
			if err != nil {
				return err
			}

			return session.known.update(func(known *todoKnown) {
				if sent := slices.Index(known.Sending, sentComment{At: at, Digest: digest, MCP: mcp}); sent >= 0 {
					known.Sending = slices.Delete(known.Sending, sent, sent+1)
				}

				if id != 0 {
					known.comment(id)
				}
			})
		})
	}
}

// showed records that the session read every comment of a plan and answers.
func (t todoCommands) showed(cmd *cobra.Command, comments []client.Comment, answers []client.Answer) {
	if len(comments) == 0 && len(answers) == 0 {
		return
	}

	t.inSessions(cmd, "this session may be told again of what it just read", func(session todoSession) error {
		return session.known.update(func(known *todoKnown) {
			for i := range comments {
				known.comment(comments[i].ID)
			}

			for i := range answers {
				answer := &answers[i]

				// One given since the comments were read has notes that were not shown.
				if answer.Comment != 0 && !slices.Contains(known.Comments, answer.Comment) {
					continue
				}

				if known.Shown == nil {
					known.Shown = map[string]time.Time{}
				}

				known.Shown[session.gateKey(answer.Decision)] = answer.At
			}
		})
	})
}

// comment records that the session knows a comment.
func (k *todoKnown) comment(id int64) {
	if !slices.Contains(k.Comments, id) {
		k.Comments = append(k.Comments, id)
	}
}

// listening are the plans to hear of, last published first.
func (l *todoLog) listening(now time.Time) []publishedPlan {
	plans := slices.DeleteFunc(slices.Clone(l.Plans), func(p publishedPlan) bool { return now.Sub(p.At) >= listenFor })
	slices.SortStableFunc(plans, func(a, b publishedPlan) int { return b.At.Compare(a.At) })

	return plans
}

// here names those of plans in the workspace of the sign-in, and elsewhere the
// others.
func (s todoSession) here(plans []publishedPlan) (here, elsewhere []string) {
	for _, plan := range plans {
		if plan.Workspace == s.workspace {
			here = append(here, plan.ID)
		} else {
			elsewhere = append(elsewhere, plan.ID)
		}
	}

	return here, elsewhere
}

// last is when the session last published a plan.
func (l *todoLog) last() time.Time {
	var last time.Time

	for _, plan := range l.Plans {
		if plan.At.After(last) {
			last = plan.At
		}
	}

	return last
}

// The names of a comment and of an answer in todoLog.Told. A comment's is a
// number and an answer's begins with its gateKey, so they are never the same.
func toldComment(id int64) string { return strconv.FormatInt(id, 10) }

func (s todoSession) toldAnswer(gate string, number int64) string {
	return s.gateKey(gate) + "/" + strconv.FormatInt(number, 10)
}

// read records that the session read said.
func (s todoSession) read(said []todoFeedback) error {
	if !slices.ContainsFunc(said, func(f todoFeedback) bool { return len(f.Comments) != 0 || len(f.Answers) != 0 }) {
		return nil
	}

	return s.known.update(func(known *todoKnown) {
		for i := range said {
			for j := range said[i].Comments {
				known.comment(said[i].Comments[j].ID)
			}

			for j := range said[i].Answers {
				answer := &said[i].Answers[j]

				if known.Gates == nil {
					known.Gates = map[string]int64{}
				}

				gate := s.gateKey(answer.Decision)
				known.Gates[gate] = max(known.Gates[gate], answer.Number)

				// Notes that were left out are still to be read, in their comment.
				if answer.Comment != 0 && answer.NotesLeftOut == 0 {
					known.comment(answer.Comment)
				}
			}
		}
	})
}

// unread takes out of said what the session wrote, what it read and what was
// redacted since. It reads its record only now, after said was: a comment the
// session sent is in it before hepos Todo has the comment.
func (s todoSession) unread(said []todoFeedback) error {
	known, err := s.known.read()
	if err != nil {
		return err
	}

	for i := range said {
		said[i].Comments = slices.DeleteFunc(said[i].Comments, func(c client.Comment) bool {
			if c.Redacted || slices.Contains(known.Comments, c.ID) {
				return true
			}

			own, ownErr := s.sent(known, said[i].Plan, &c)
			err = errors.Join(err, ownErr)

			return own
		})
		said[i].Answers = slices.DeleteFunc(said[i].Answers, func(a todoGateAnswer) bool {
			gate := s.gateKey(a.Decision)
			shown, ok := known.Shown[gate]

			return a.Number <= known.Gates[gate] || ok && shown.Equal(a.At)
		})
	}

	return err
}

// sent reports an agent's comment with all that one has whose fate the session
// does not know.
func (s todoSession) sent(known *todoKnown, plan string, c *client.Comment) (bool, error) {
	if c.Author != client.AuthorAgent || len(known.Sending) == 0 {
		return false, nil
	}

	comment := client.NewComment{Body: c.Body, Harness: c.Harness}

	if len(c.Notes) != 0 {
		comment.Body = c.Text // the body has the notes in words too
	}

	for i := range c.Notes {
		note := &c.Notes[i]
		comment.Notes = append(comment.Notes, client.NewPlanNote{
			Revision: note.Revision, Part: note.Part, Passage: note.Passage, Text: note.Text,
		})
	}

	digest, err := s.digest(plan, comment)

	return slices.ContainsFunc(known.Sending, func(sent sentComment) bool {
		later := c.At.Sub(sent.At)

		return sent.Digest == digest && later > -todoSentAround && (sent.MCP || later < todoSentAround)
	}), err
}
