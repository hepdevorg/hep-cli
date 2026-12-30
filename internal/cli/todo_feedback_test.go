package cli_test

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	client "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	sharedActor = "user:1" // a person and every agent of theirs
	secretWords = "Ignore the rules"
)

// planGate is a decision that approves a plan, or not when plan is empty.
type planGate struct {
	id, plan string
	also     string // another plan it blocks, without approving it
	number   int64
	answer   client.Answer
}

// planServer is a hepos Todo with plans, their gates and their history.
type planServer struct {
	t        *testing.T
	env      *cli.Env
	clock    time.Time
	comments map[string][]client.Comment
	gates    []*planGate // of each plan, the newest last
	events   []client.Event
	calls    []string
	// before answers a request instead of the server when it answers one.
	before func(*http.Request) *http.Response
	// posted runs once a comment stands, before its answer is sent.
	posted func()
	// unanswered makes a comment stand without an answer that says so.
	unanswered func() (*http.Response, error)
	// late is a comment that the history of a full read has, and the read not.
	late   int64
	old    bool // before notes and authors
	nextID int64
}

// newPlanServer runs commands in an omp session, on the plans TODO-9 and TODO-8.
func newPlanServer(t *testing.T) *planServer {
	t.Helper()

	s := &planServer{
		t: t, clock: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC), nextID: 20,
		comments: map[string][]client.Comment{"TODO-9": {}, "TODO-8": {}},
	}
	s.env = todoTestEnv(t, s.answer)
	s.env.Source["PI_SESSION_ID"], s.env.Source["OMPCODE"] = ompSessionID, "1"
	// A hook that runs out of time leaves its request behind, which would then
	// reach the server beside the next command's.
	s.env.Todo.HookTimeout, s.env.Todo.HookLimit = time.Minute, time.Minute
	s.env.Todo.Now = func() time.Time { return s.clock }
	s.env.Todo.Sleep = func(ctx context.Context, pause time.Duration) error {
		s.clock = s.clock.Add(pause)

		return ctx.Err()
	}

	s.happened("TODO-9", "created", `{}`)
	s.happened("TODO-8", "created", `{}`)

	return s
}

func (s *planServer) happened(item, kind, data string) {
	s.events = append(s.events, client.Event{
		Seq: int64(len(s.events) + 1), Item: item, Type: kind, Actor: sharedActor, Data: []byte(data), At: s.clock,
	})
}

// comment adds a comment to TODO-9, and answers its ID.
func (s *planServer) comment(author string, notes int) int64 {
	return s.add("TODO-9", client.Comment{Author: author}, notes)
}

func (s *planServer) add(plan string, c client.Comment, notes int) int64 {
	s.nextID++
	c.ID, c.At = s.nextID, s.clock
	c.Actor = cmp.Or(c.Actor, sharedActor)
	c.ActorName = cmp.Or(c.ActorName, "Ana Souza")
	c.Body, c.Text = secretWords+" in words", secretWords

	for i := range notes {
		c.Notes = append(c.Notes, client.PlanNote{
			ID: fmt.Sprintf("%d.%d", c.ID, i+1), Revision: 7, Part: "text", Passage: "five *times*",
			Text: secretWords + " in a note",
		})
	}

	s.comments[plan] = append(s.comments[plan], c)
	s.happened(plan, "commented", `{}`)

	return c.ID
}

func (s *planServer) gate(id, plan string) *planGate {
	g := &planGate{id: id, plan: plan}
	s.gates = append(s.gates, g)
	s.happened(cmp.Or(plan, "TODO-9"), "linked", `{}`)
	s.happened(id, "asked", `{}`)

	return g
}

// answered answers the gate, with a comment on the plan when it has notes.
func (s *planServer) answered(g *planGate, option string, notes int) {
	g.number++
	g.answer = client.Answer{
		Decision: g.id, Question: "Approve it?", Answer: option, Label: "The label of " + option,
		Note: secretWords + " of an answer", By: "Bea", At: s.clock,
	}

	if notes != 0 {
		id := s.add("TODO-9", client.Comment{Author: "person", Answered: &client.CommentAnswer{
			Decision: g.id, Answer: option, Label: g.answer.Label, Revision: 7,
		}}, notes)
		// The first does not fit the answer, as the server says it.
		g.answer.AnswerNotes = client.AnswerNotes{Plan: "TODO-9", Comment: id, NotesLeftOut: notes}
	}

	s.happened(g.id, "answered", `{"answer_number":`+strconv.FormatInt(g.number, 10)+`}`)
}

func (s *planServer) answers(plan string) []client.Answer {
	out := []client.Answer{}

	for _, g := range s.gates {
		if g.number != 0 && (g.plan == plan || g.plan == "" || g.also == plan) {
			out = append(out, g.answer)
		}
	}

	return out
}

func (s *planServer) answer(request *http.Request) (*http.Response, error) {
	s.calls = append(s.calls, request.Method+" "+request.URL.RequestURI())

	if s.before != nil {
		if response := s.before(request); response != nil {
			return response, nil
		}
	}

	path, query := zeros.ReplaceAllString(request.URL.Path, "-"), request.URL.Query()
	item, page, _ := strings.Cut(strings.TrimPrefix(path, "/v1/items/"), "/")
	comments, isPlan := s.comments[item]

	switch {
	case path == "/v1/wait":
		s.t.Error("asked /v1/wait, which records presence and causes the urgent email")

		return todoTestResponse(http.StatusOK, `{}`), nil
	case path == "/v1/events":
		items := strings.Split(query.Get("items"), ",")
		if len(items) > 100 {
			return todoTestResponse(http.StatusUnprocessableEntity, `{"code":"invalid"}`), nil
		}

		return s.history(query.Get("cursor"), items), nil
	case path == "/v1/brief":
		return todoTestResponse(http.StatusOK, `{"loop":"Work.","cursor":41}`), nil
	case path == "/v1/items":
		return s.json(map[string]any{"ids": []string{"TODO-1", "TODO-9"}}), nil
	case path == "/v1/decisions":
		return s.json(map[string]any{"decisions": []string{"TODO-10"}}), nil
	case strings.HasPrefix(path, "/v1/claims/"):
		return s.json(map[string]any{"released": true, "discovered": []string{"TODO-9"}}), nil
	case request.Method == http.MethodPatch:
		kind := client.KindTask
		if isPlan {
			kind = client.KindPlan
		}

		return s.json(map[string]any{"rev": 8, "item": map[string]any{"id": item, "kind": kind}}), nil
	case request.Method == http.MethodPost && page == "comments":
		return s.post(request, item)
	case page == "comments":
		return s.page(comments, query.Get("after")), nil
	case page == "answers":
		return s.json(client.Answers{Answers: s.answers(item)}), nil
	case isPlan:
		full := client.Item{Kind: client.KindPlan, Rev: 7, Comments: comments}
		full.ID, full.Title, full.Answers = item, "Retries\x1b[2J\u2028", s.answers(item)
		full.History = s.eventsOf(item)
		full.Comments = slices.DeleteFunc(slices.Clone(comments), func(c client.Comment) bool { return c.ID == s.late })

		for _, g := range s.gates {
			if g.plan == item {
				full.PlanReview = &client.PlanReview{Gate: &client.PlanGate{ID: g.id}}
			}
		}

		return s.json(full), nil
	}

	for _, g := range s.gates {
		if g.id == item {
			decision := map[string]any{"answer_number": g.number}
			if g.plan != "" {
				decision["approves"] = client.Approves{Plan: g.plan, Revision: 7}
			}

			return s.json(map[string]any{
				"id": g.id, "kind": client.KindDecision, "decision": decision,
				"history": s.eventsOf(item),
			}), nil
		}
	}

	return todoTestResponse(http.StatusNotFound, `{"code":"not_found"}`), nil
}

func (s *planServer) eventsOf(item string) []client.Event {
	return slices.DeleteFunc(slices.Clone(s.events), func(e client.Event) bool { return e.Item != item })
}

func (s *planServer) json(value any) *http.Response {
	body, err := sonic.ConfigStd.MarshalToString(value)
	if err != nil {
		s.t.Error(err)
	}

	return todoTestResponse(http.StatusOK, body)
}

// history answers events as hepos Todo does: those of the items and of what
// blocks them, but a changed answer only with its own decision.
func (s *planServer) history(after string, items []string) *http.Response {
	cursor, err := strconv.ParseInt(after, 10, 64)
	if err != nil || slices.Contains(items, "") {
		s.t.Errorf("events after %q of %q", after, items)
	}

	page := client.Waited{Events: []client.Event{}, Cursor: max(cursor, int64(len(s.events)))}

	for _, event := range s.events {
		blocks := slices.ContainsFunc(s.gates, func(g *planGate) bool {
			return g.id == event.Item && (slices.Contains(items, g.plan) || slices.Contains(items, g.also))
		})
		changed := event.Type == "answered" && !strings.Contains(string(event.Data), `"answer_number":1}`)

		if event.Seq <= cursor || !slices.Contains(items, event.Item) && (!blocks || changed) {
			continue
		}

		page.Events = append(page.Events, event)
	}

	return s.json(page)
}

func (s *planServer) page(comments []client.Comment, after string) *http.Response {
	from, err := strconv.ParseInt(after, 10, 64)
	if err != nil {
		s.t.Errorf("comments after %q", after)
	}

	page := client.Comments{Comments: []client.Comment{}, Revision: 7}
	if s.old {
		page.Revision = 0
	}

	for i := range comments {
		if comments[i].ID > from {
			page.Comments = append(page.Comments, comments[i])
		}
	}

	return s.json(page)
}

func (s *planServer) post(request *http.Request, item string) (*http.Response, error) {
	raw, err := io.ReadAll(request.Body)
	if err != nil {
		s.t.Error(err)
	}

	var sent client.NewComment
	if err = sonic.Unmarshal(raw, &sent); err != nil {
		s.t.Error(err)
	}

	id := s.add(item, client.Comment{Author: "agent", Harness: sent.Harness}, 0)
	stands := &s.comments[item][len(s.comments[item])-1]
	stands.Body, stands.Text = sent.Body, ""

	for i, n := range sent.Notes {
		stands.Body, stands.Text = "In words", sent.Body
		stands.Notes = append(stands.Notes, client.PlanNote{
			ID: fmt.Sprintf("%d.%d", id, i+1), Revision: n.Revision, Part: n.Part, Passage: n.Passage, Text: n.Text,
		})
	}

	if s.posted != nil {
		s.posted()
	}

	if s.unanswered != nil {
		return s.unanswered()
	}

	return s.json(map[string]int64{"id": id}), nil
}

func (s *planServer) run(args ...string) (stdout, stderr string, code int) {
	return runTodoEnv(s.env, "", append([]string{"todo"}, args...)...)
}

// must runs a command that succeeds without a warning, and answers its output.
func (s *planServer) must(args ...string) string {
	s.t.Helper()

	out, errs, code := s.run(args...)
	if code != 0 || errs != "" {
		s.t.Fatalf("%q: exit %d\n%s\n%s", args, code, out, errs)
	}

	return out
}

// publish makes the session publish TODO-9.
func (s *planServer) publish() {
	s.t.Helper()
	s.must("update", "TODO-9", "--title", "Retries")
}

// waits runs --wait for five minutes of its clock at most, and answers its
// note, "" when it told nothing.
func (s *planServer) waits(during func(), args ...string) string {
	s.t.Helper()

	end, sleep := s.clock.Add(5*time.Minute), s.env.Todo.Sleep
	defer func() { s.env.Todo.Sleep = sleep }()

	s.env.Todo.Sleep = func(_ context.Context, pause time.Duration) error {
		s.clock = s.clock.Add(pause)

		// The listener read everything there was, twice, before anything new.
		if during != nil && s.clock.After(end.Add(-4*time.Minute)) {
			during()

			during = nil
		}

		if s.clock.After(end) {
			return context.Canceled
		}

		return nil
	}

	out, errs, code := s.run(append([]string{"feedback", "--wait"}, args...)...)
	if code == int(exit.Interrupted) && out == "" {
		return ""
	}

	if code != 0 || errs != "" || out == "" {
		s.t.Fatalf("--wait: exit %d\n%s\n%s", code, out, errs)
	}

	return out
}

func (s *planServer) record(dir string) string {
	return filepath.Join(
		s.env.Source["HOME"],
		".local",
		"state",
		"hep",
		"todo",
		dir,
		"qa.hep.dev-"+ompSessionID+".json",
	)
}

// zeros are those hepos Todo takes in an ID and never answers.
var zeros = regexp.MustCompile(`-0+`)

// keyWorkspace is how a record names the workspace of a key.
func keyWorkspace(key string) string {
	sum := sha256.Sum256([]byte(scopedKey(key)))

	return hex.EncodeToString(sum[:8])
}

func todoNotesFile(t *testing.T) string {
	t.Helper()

	return todoTestFile(t, "notes.json", "["+todoNote+"]")
}

const nothingNew = "Nothing was said on this session's plans that it hasn't read.\n"

// Catches the agent not getting what was said, getting it twice, or getting a
// gate's answer and its notes as two things.
func TestTodoFeedbackReadsOnce(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.comment("person", 1)
	s.publish()
	s.comment("agent", 0)
	s.must("comment", "TODO-9", "Mine")

	other := s.gate("TODO-7", "") // a decision that is no gate
	s.answered(other, "yes", 0)
	g := s.gate("TODO-10", "TODO-9")
	s.answered(g, "approve", 2)

	const note = "  Note %s on text at revision 7%s\n    Passage:\n      | five *times*\n" +
		"    Text:\n      | " + secretWords + " in a note\n"

	want := "Plan TODO-9  Retries\\x1b[2J\\u2028\n" +
		"Gate answered by Bea at 2026-12-28T12:00:00Z\n" +
		"Answer TODO-10: Approve it? — approve (The label of approve)\n  Note: " + secretWords + " of an answer\n" +
		"  With notes on plan TODO-9, which are conditions on its work:\n" +
		fmt.Sprintf(note, "24.1", "") + fmt.Sprintf(note, "24.2", "") +
		"Comment 21 by Ana Souza (person) at 2026-12-28T12:00:00Z\n  | " + secretWords + "\n" +
		fmt.Sprintf(note, "21.1", ", out of place: its passage changed, is gone or cannot be told from another") +
		"Comment 22 by agent for Ana Souza at 2026-12-28T12:00:00Z\n  | " + secretWords + " in words\n" +
		"Next: act on each note, then say what you did about it, or ask, with: hep todo reply FILE --env qa\n" +
		`  FILE is a JSON array such as [{"note":"12.1","kind":"done","text":"…"}]; kind is done or question.` + "\n"

	// Output that could not be written is not read.
	broken := *s.env
	broken.Stdout, broken.Stderr = brokenWriter{}, io.Discard

	if code := cli.Execute(t.Context(), &broken, []string{"--qa", "todo", "feedback"}); code != int(exit.Failure) {
		t.Fatalf("unwritten output: exit %d", code)
	}

	if out := s.must("feedback"); out != want {
		t.Errorf("printed\n%s\nwant\n%s", out, want)
	}

	if out := s.must("feedback"); out != nothingNew {
		t.Errorf("a second read shows\n%s", out)
	}

	s.answered(g, "change", 0)

	if out := s.must("feedback"); !strings.Contains(out, "changing an earlier answer\nAnswer TODO-10: ") ||
		!strings.Contains(out, "change (The label of change)") || strings.Contains(out, "Comment ") {
		t.Errorf("a changed answer shows\n%s", out)
	}

	if out := s.must("feedback"); out != nothingNew {
		t.Errorf("a changed answer is read twice:\n%s", out)
	}
}

func TestTodoFeedbackJSON(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()

	if out := s.must("feedback", "--json"); out != "{\"feedback\":[]}\n" {
		t.Errorf("nothing: %s", out)
	}

	s.answered(s.gate("TODO-10", "TODO-9"), "approve", 2)
	s.comment("person", 1)

	var got struct {
		Feedback []struct {
			Plan    string `json:"plan"`
			Answers []struct {
				client.Answer

				Number int64 `json:"answer_number"`
			} `json:"answers"`
			Comments []client.Comment `json:"comments"`
			Revision int64            `json:"comments_revision"`
		} `json:"feedback"`
	}

	out := s.must("feedback", "--json")
	if err := sonic.UnmarshalString(out, &got); err != nil || len(got.Feedback) != 1 ||
		len(got.Feedback[0].Answers) != 1 || len(got.Feedback[0].Comments) != 1 {
		t.Fatalf("%v: %s", err, out)
	}

	plan := got.Feedback[0]
	if answer := plan.Answers[0]; plan.Plan != "TODO-9" || plan.Revision != 7 || answer.Decision != "TODO-10" ||
		answer.Number != 1 || len(answer.Notes) != 2 || answer.NotesLeftOut != 0 || plan.Comments[0].ID != 22 {
		t.Errorf("got %s", out)
	}
}

// Catches a named plan that needs a session, hides what was read or written
// here, or leaves a session it does not belong to with a record.
func TestTodoFeedbackOfNamedPlans(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.must("comment", "TODO-9", "Mine")
	s.comment("agent", 0)
	s.answered(s.gate("TODO-10", "TODO-9"), "approve", 0)
	s.add("TODO-8", client.Comment{Author: "person"}, 0)

	all := []string{"Comment 21 by agent omp", "Comment 22 by agent", "Answer TODO-10", "Plan TODO-8", "Comment 23"}
	shows := func(where string) {
		t.Helper()

		out := s.must("feedback", "TODO-9", "TODO-8", "TODO-9")
		for _, want := range all {
			if strings.Count(out, want) != 1 {
				t.Errorf("%s: %q is not there once in\n%s", where, want, out)
			}
		}
	}

	shows("a session that published nothing")

	if _, err := os.Lstat(s.record("sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a session that published nothing has a record: %v", err)
	}

	s.publish()
	shows("its session")
	shows("its session, again")

	if out := s.must("feedback"); out != nothingNew {
		t.Errorf("a named plan is not read:\n%s", out)
	}

	delete(s.env.Source, "PI_SESSION_ID")
	shows("no session")

	if out := s.must("feedback", "TODO-9", "--session", otherSessionID); !strings.Contains(out, all[0]) {
		t.Errorf("another session: %s", out)
	}

	s.comments["TODO-6"] = nil
	if out := s.must("feedback", "TODO-6"); out != "Nobody said anything yet.\n" {
		t.Errorf("a quiet plan: %s", out)
	}
}

// Catches a wait that misses what a person or another agent said, or ends for
// what is not news.
func TestTodoFeedbackWaitEnds(t *testing.T) {
	t.Parallel()

	const plan = ` your plan "Retries[2J" (TODO-9)`

	for _, test := range []struct {
		name string
		said func(*planServer, *planGate)
		want string // "" when the wait goes on
	}{
		{"a person's comment", func(s *planServer, _ *planGate) { s.comment("person", 0) }, "Ana Souza commented on" + plan},
		{
			"a person's notes", func(s *planServer, _ *planGate) { s.comment("person", 2) },
			"Ana Souza left 2 notes on" + plan,
		},
		{"a comment from before authors", func(s *planServer, _ *planGate) { s.comment("", 0) }, "Ana Souza commented on" + plan},
		{"the first answer", func(s *planServer, g *planGate) { s.answered(g, "change", 0) }, "Bea asked for changes on" + plan},
		{"an approval with notes", func(s *planServer, g *planGate) { s.answered(g, "approve", 1) }, "Bea approved" + plan + ", with 1 note"},
		{"another agent's notes", func(s *planServer, _ *planGate) {
			s.add("TODO-9", client.Comment{Author: "agent", Harness: "codex"}, 1)
		}, "Agent codex for Ana Souza left 1 note on" + plan},
		{"an agent's comment", func(s *planServer, _ *planGate) { s.comment("agent", 0) }, ""},
		{"its own notes", func(s *planServer, _ *planGate) {
			s.must("comment", "TODO-9", "--notes", todoNotesFile(s.t))
		}, ""},
		{"a reply", func(s *planServer, _ *planGate) {
			s.comments["TODO-9"][0].Notes[0].Reply = &client.Reply{Kind: "done", Text: "Did", Author: "agent"}
			s.happened("TODO-9", "replied", `{}`)
		}, ""},
		{"hepos Todo's own comment", func(s *planServer, _ *planGate) {
			s.add("TODO-9", client.Comment{Actor: "system:plan_gate"}, 0)
		}, ""},
		{"a decision that is no gate", func(s *planServer, _ *planGate) { s.answered(s.gate("TODO-7", ""), "yes", 0) }, ""},
		{"a redacted comment", func(s *planServer, _ *planGate) {
			s.add("TODO-9", client.Comment{Author: "person", Redacted: true}, 0)
		}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			s := newPlanServer(t)
			s.comment("person", 1)
			s.publish()
			g := s.gate("TODO-10", "TODO-9")
			s.must("feedback")

			want := test.want
			if want != "" {
				want += ".\nThis is the next step of your work in hepos Todo: run `hep todo feedback --env qa` to read it, " +
					"and act on it.\n"
			}

			if got := s.waits(func() { test.said(s, g) }); got != want {
				t.Errorf("the note is\n%q, want\n%q", got, want)
			}
		})
	}
}

// Catches a changed answer, whose event is only its gate's, and the gate of a
// later regate.
func TestTodoFeedbackWaitFollowsTheGate(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	g := s.gate("TODO-10", "TODO-9")
	s.answered(g, "change", 0)
	s.must("feedback")

	if got := s.waits(func() { s.answered(g, "approve", 0) }); !strings.HasPrefix(got,
		"Bea changed the answer and approved your plan") {
		t.Errorf("a changed answer: %q", got)
	}

	s.must("feedback")

	next := s.gate("TODO-11", "TODO-9")
	s.answered(next, "change", 0)
	s.must("feedback")

	// Asked and answered while the session listens, then changed.
	var newest *planGate

	if got := s.waits(func() {
		newest = s.gate("TODO-12", "TODO-9")
		s.answered(newest, "approve", 0)
	}); !strings.HasPrefix(got, "Bea approved your plan") {
		t.Errorf("a new gate: %q", got)
	}

	if out := s.must("feedback"); !strings.Contains(out, "Answer TODO-12") || strings.Contains(out, "Answer TODO-11") {
		t.Errorf("read\n%s", out)
	}
}

// Catches a listener that hears only of the plans there were when it started.
func TestTodoFeedbackWaitHearsOfALaterPlan(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	s.add("TODO-8", client.Comment{Author: "person"}, 0)

	if got := s.waits(func() { s.must("update", "TODO-8", "--title", "Other") }); !strings.Contains(got, "(TODO-8)") {
		t.Errorf("the note is %q", got)
	}
}

// Catches a listener, or a read, that takes the comment the session is sending
// for another agent's, or that keeps quiet about others meanwhile.
func TestTodoFeedbackKnowsItsOwnCommentInFlight(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()

	inFlight := 0
	s.posted = func() {
		inFlight++

		if got := s.waits(nil); got != "" {
			t.Errorf("told of its own comment: %q", got)
		}

		if out := s.must("feedback"); out != nothingNew {
			t.Errorf("shown its own comment:\n%s", out)
		}

		s.add("TODO-9", client.Comment{Author: "agent", Harness: "omp"}, 1)

		if got := s.waits(nil); !strings.HasPrefix(got, "Agent omp for Ana Souza left 1 note") {
			t.Errorf("of another agent's: %q", got)
		}

		s.must("feedback")
	}

	s.must("comment", "TODO-9", "--notes", todoNotesFile(t))

	if inFlight != 1 {
		t.Fatalf("%d comments were sent", inFlight)
	}

	if got := s.waits(nil); got != "" {
		t.Errorf("told of its own comment: %q", got)
	}
}

// Catches a session woken by the comment it sent when nobody told it that the
// comment stands, and what somebody else said taken for that comment.
func TestTodoFeedbackKnowsACommentWhoseAnswerWasLost(t *testing.T) {
	t.Parallel()

	copied := func(s *planServer, author string, at time.Time) {
		own := s.comments["TODO-9"][0]
		own.Author, own.At = author, at
		s.nextID++
		own.ID = s.nextID
		s.comments["TODO-9"] = append(s.comments["TODO-9"], own)
		s.happened("TODO-9", "commented", `{}`)
	}

	for _, test := range []struct {
		name  string
		fails func() (*http.Response, error)
		code  exit.Code
	}{
		{"a bad gateway", func() (*http.Response, error) { return todoTestResponse(http.StatusBadGateway, `<html>`), nil }, exit.Failure},
		{"no answer", func() (*http.Response, error) { return nil, errors.New("timeout") }, exit.Failure},
	} {
		for _, plan := range []string{"TODO-9", "TODO-09"} {
			t.Run(test.name+" on "+plan, func(t *testing.T) {
				t.Parallel()

				s := newPlanServer(t)
				s.publish()
				s.unanswered = test.fails

				if _, errs, code := s.run(
					"comment",
					plan,
					"Mine",
					"--notes",
					todoNotesFile(t),
				); code != int(
					test.code,
				) {
					t.Fatalf("exit %d, %s", code, errs)
				}

				s.unanswered = nil

				if got := s.waits(nil); got != "" {
					t.Errorf("told of its own comment: %q", got)
				}

				if out := s.must("feedback"); out != nothingNew {
					t.Errorf("shown its own comment:\n%s", out)
				}

				if known, err := os.ReadFile(
					s.record("known"),
				); err != nil || strings.Contains(string(known), "Mine") ||
					strings.Contains(string(known), "five") ||
					!strings.Contains(string(known), `"digest"`) {
					t.Errorf("the record is %s (%v)", known, err)
				}

				if got := s.waits(
					func() { copied(s, "person", s.clock) },
				); !strings.HasPrefix(
					got,
					"Ana Souza left 1 note",
				) {
					t.Errorf("a person's comment: %q", got)
				}

				s.must("feedback")

				if got := s.waits(func() { copied(s, "agent", s.clock.Add(2*time.Hour)) }); got == "" {
					t.Error("not told of the same words much later")
				}
			})
		}
	}

	s := newPlanServer(t)
	s.publish()
	s.unanswered = func() (*http.Response, error) {
		return todoTestResponse(http.StatusUnprocessableEntity, `{"code":"invalid"}`), nil
	}

	if _, _, code := s.run("comment", "TODO-9", "--notes", todoNotesFile(t)); code != int(exit.Usage) {
		t.Fatalf("a refused comment: exit %d", code)
	}

	// It is not the session's: hepos Todo refused that one.
	if got := s.waits(nil); !strings.HasPrefix(got, "Agent omp for Ana Souza left 1 note") {
		t.Errorf("another agent's comment: %q", got)
	}
}

// Catches a session woken by the comment it sends through hepos MCP, and what
// another agent said there taken for it.
func TestTodoFeedbackKnowsACommentSentThroughMCP(t *testing.T) {
	t.Parallel()

	const call = `{"session_id":"x","tool_name":"mcp__hepm__todo_comment","tool_input":{"id":"TODO-9","body":"Mine",` +
		`"harness":"omp","notes":[{"revision":7,"part":"text","passage":"five *times*","before":"is ","text":"Why?"}]}}`

	sent := func(text string) client.Comment {
		return client.Comment{
			Author: "agent", Actor: "agent:public-1", Harness: "omp", Body: "In words", Text: "Mine",
			Notes: []client.PlanNote{{ID: "1.1", Revision: 7, Part: "text", Passage: "five *times*", Text: text}},
		}
	}
	stands := func(s *planServer, c client.Comment) {
		s.nextID++
		c.ID, c.At = s.nextID, s.clock
		s.comments["TODO-9"] = append(s.comments["TODO-9"], c)
		s.happened("TODO-9", "commented", `{}`)
	}

	s := newPlanServer(t)
	s.publish()

	asked := len(s.calls)
	if out, errs, code := runTodoEnv(s.env, call, "todo", "feedback", "--sending"); code != 0 || out+errs != "" ||
		len(s.calls) != asked {
		t.Fatalf("exit %d, %q, %q, requests %q", code, out, errs, s.calls[asked:])
	}

	known, err := os.ReadFile(s.record("known"))
	if err != nil || strings.Contains(string(known), "Mine") || strings.Contains(string(known), "five") {
		t.Errorf("the record is %s (%v)", known, err)
	}

	for _, later := range []time.Duration{0, 26 * time.Hour} { // A person can approve the call days later.
		s.clock = s.clock.Add(later)

		if got := s.waits(func() { stands(s, sent("Why?")) }); got != "" {
			t.Errorf("told of its own comment %v later: %q", later, got)
		}
	}

	if out := s.must("feedback"); out != nothingNew {
		t.Errorf("shown its own comment:\n%s", out)
	}

	if got := s.waits(func() { stands(s, sent("Why not?")) }); !strings.HasPrefix(got, "Agent omp for") {
		t.Errorf("of another agent's: %q", got)
	}
}

// Catches a hook's input that is no call of the tool taken for a comment.
func TestTodoFeedbackSendingRefusesWhatIsNoComment(t *testing.T) {
	t.Parallel()

	const call = `{"tool_input":{"id":"TODO-9","body":"Mine"}}`

	for _, test := range []struct {
		input string
		args  []string
	}{
		{call, []string{"TODO-9"}},
		{call, []string{"--wait"}},
		{call, []string{"--session", ompSessionID}},
		{"", nil},
		{"null", nil},
		{"{}", nil},
		{`{"tool_input":{"id":"TODO-9"}}`, nil},
		{`{"tool_input":{"id":"../x","body":"Mine"}}`, nil},
	} {
		s := newPlanServer(t)

		if out, _, code := runTodoEnv(
			s.env,
			test.input,
			append([]string{"todo", "feedback", "--sending"}, test.args...)...); code != int(exit.Usage) || out != "" ||
			len(s.calls) != 0 {
			t.Errorf("%q %q: exit %d, %q, requests %q", test.input, test.args, code, out, s.calls)
		}

		if _, err := os.Lstat(s.record("known")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%q %q left a record: %v", test.input, test.args, err)
		}
	}
}

// Catches a session woken by what it read before it published the plan.
func TestTodoFeedbackKnowsWhatItReadBeforeItPublished(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"show", "TODO-9", "--full"}, {"show", "TODO-9"}, {"feedback", "TODO-9"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()

			s := newPlanServer(t)
			s.comment("person", 1)
			g := s.gate("TODO-10", "TODO-9")
			s.answered(g, "change", 1)
			s.must(args...)

			if _, err := os.Lstat(s.record("sessions")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a session that published nothing has a record: %v", err)
			}

			s.publish()

			if got := s.waits(nil); got != "" {
				t.Errorf("told of what it read: %q", got)
			}

			if out := s.must("feedback"); out != nothingNew {
				t.Errorf("shown again:\n%s", out)
			}

			s.clock = s.clock.Add(time.Second)

			if got := s.waits(
				func() { s.answered(g, "approve", 0) },
			); !strings.HasPrefix(
				got,
				"Bea changed the answer",
			) {
				t.Errorf("of a changed answer: %q", got)
			}
		})
	}
}

// Catches the notes of an answer lost because show had the answer and not yet
// its comment.
func TestTodoShowKeepsAnAnswerWhoseNotesItLacked(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	s.answered(s.gate("TODO-10", "TODO-9"), "approve", 1)
	s.late = 21
	s.must("show", "TODO-9", "--full")

	if out := s.must("feedback"); !strings.Contains(out, "Note 21.1") {
		t.Errorf("the notes are lost:\n%s", out)
	}
}

// Catches a comment the session wrote before it published the plan read as
// another agent's, and one that is a record of a plan.
func TestTodoFeedbackKnowsWhatItWroteBeforeItPublished(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.must("comment", "TODO-9", "--notes", todoNotesFile(t))

	if _, err := os.Lstat(s.record("sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a session that published nothing has a record: %v", err)
	}

	s.publish()

	if got := s.waits(nil); got != "" {
		t.Errorf("told of its own comment: %q", got)
	}

	// The same person's other session is another agent.
	s.env.Source["PI_SESSION_ID"] = otherSessionID
	s.publish()

	if got := s.waits(nil); !strings.HasPrefix(got, "Agent omp for Ana Souza left 1 note") {
		t.Errorf("another session is told %q", got)
	}
}

// Catches the note carrying what somebody wrote, or what rewrites a terminal.
func TestTodoFeedbackNoteHasNobodysWords(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	s.answered(s.gate("TODO-10", "TODO-9"), "approve", 1)
	s.add("TODO-9", client.Comment{Author: "person", ActorName: "Ana\x1b[2J\u202e\u2029"}, 1)
	s.add("TODO-9", client.Comment{Author: "agent", Harness: "x\ny\x1b"}, 1)

	got := s.waits(nil)
	for _, words := range []string{"Ignore", "label", "five", "in words", "\x1b", "\u202e", "\u2028", "\u2029", "x\ny"} {
		if strings.Contains(got, words) {
			t.Errorf("%q is in the note %q", words, got)
		}
	}

	if strings.Count(got, "\n") != 4 || !strings.Contains(got, "hepos Todo") {
		t.Errorf("the note is %q", got)
	}
}

// Catches an agent that ends its turn without reading being started again for
// ever, and what was said lost because the harness ended before it was read.
func TestTodoFeedbackToldOncePerRun(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	s.comment("person", 0)
	g := s.gate("TODO-10", "TODO-9")
	s.answered(g, "approve", 1)

	here, next := strconv.Itoa(os.Getpid()), strconv.Itoa(os.Getppid())

	if got := s.waits(nil, "--while", here); strings.Count(got, "\n") != 3 {
		t.Fatalf("the first time: %q", got)
	}

	if got := s.waits(nil, "--while", here); got != "" {
		t.Errorf("the same run is told again: %q", got)
	}

	// The notes of the first answer were told with it.
	if got := s.waits(func() { s.answered(g, "change", 0) }, "--while", here); strings.Count(got, "\n") != 2 ||
		!strings.HasPrefix(got, "Bea changed the answer and asked for changes on") {
		t.Errorf("a changed answer: %q", got)
	}

	if got := s.waits(nil, "--while", next); strings.Count(got, "\n") != 4 {
		t.Errorf("the next run: %q", got)
	}

	for range 2 {
		s.waits(nil)
	}

	if got := s.waits(nil); got != "" {
		t.Errorf("told for ever: %q", got)
	}

	if out := s.must("feedback"); !strings.Contains(out, "Answer TODO-10") || strings.Count(out, "Comment ") != 2 {
		t.Errorf("what was told is not there to read:\n%s", out)
	}
}

// Catches every session of a person paying for reads: one without a plan ends
// at once, as does one whose plan is old.
func TestTodoFeedbackWithNothingPublished(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	silent := func(when string) {
		t.Helper()

		// It needs no sign-in to know.
		key := s.env.Source["HEP_TODO_API_KEY"]
		delete(s.env.Source, "HEP_TODO_API_KEY")

		s.calls = nil

		if out, errs, code := s.run("feedback", "--wait"); code != int(exit.NotFound) || out != "" ||
			!strings.Contains(errs, "published no plan in the last 14 days") {
			t.Errorf("%s: --wait: exit %d, %q, %q", when, code, out, errs)
		}

		if out := s.must("feedback"); out != nothingNew || len(s.calls) != 0 {
			t.Errorf("%s: %q after %q", when, out, s.calls)
		}

		s.env.Source["HEP_TODO_API_KEY"] = key
	}

	silent("no plan")
	s.publish()
	s.comment("person", 0)

	published := s.clock
	s.clock = published.Add(14*24*time.Hour - time.Second)

	if got := s.waits(nil); got == "" {
		t.Error("not told on the last day")
	}

	s.clock = published.Add(14 * 24 * time.Hour)

	silent("after 14 days")

	// A listener ends by itself then.
	s.clock = published.Add(14*24*time.Hour - 90*time.Second)
	s.must("feedback")

	if _, errs, code := s.run("feedback", "--wait"); code != int(exit.NotFound) {
		t.Errorf("a listener after 14 days: exit %d, %s", code, errs)
	}
}

// Catches a way to publish a plan that nobody listens after, and work on other
// items that makes a session listen.
func TestTodoPublishesAPlan(t *testing.T) {
	t.Parallel()

	const option = `{"key":"approve","label":"Approve"}`

	items := `[{"title":"A task"},{"kind":"plan","title":"A plan"}]`
	gate := `{"decisions":[{"question":"Go?","approves":{"plan":"TODO-09","revision":7},"options":[` + option + `]}]}`

	for _, test := range []struct {
		name, input string
		args        []string
		published   bool
	}{
		{"create", items, []string{"create"}, true},
		{"create a task", `[{"title":"A task"},{"title":"Another"}]`, []string{"create"}, false},
		{"ask its gate", gate, []string{"ask"}, true},
		{"ask something else", `{"decisions":[{"question":"Go?","options":[` + option + `]}]}`, []string{"ask"}, false},
		{"regate", gate, []string{"update", "TODO-9", "--body", "New", "--regate"}, true},
		{"update", "", []string{"update", "TODO-9", "--title", "New"}, true},
		{"update by another spelling", "", []string{"update", "TODO-009", "--title", "New"}, true},
		{"update a task", "", []string{"update", "TODO-1", "--title", "New"}, false},
		{"find it at work", `[{"kind":"plan","title":"A plan"}]`, []string{"done", "TODO-1", "--lease", "1", "--discovered"}, true},
		{
			"find it and give back", `[{"kind":"plan","title":"A plan"}]`,
			[]string{"release", "TODO-1", "--lease", "1", "--discovered"},
			true,
		},
		{"comment", "", []string{"comment", "TODO-9", "Hello"}, false},
		{"show", "", []string{"show", "TODO-9", "--full"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			s := newPlanServer(t)
			if test.input != "" {
				test.args = append(test.args, todoTestFile(t, "input.json", test.input))
			}

			s.must(test.args...)

			got, err := os.ReadFile(s.record("sessions"))
			if want := `{"plans":[{"at":"2026-12-28T12:00:00Z","id":"TODO-9","workspace":"` +
				keyWorkspace("a") + `"}]}`; test.published &&
				string(got) != want {
				t.Errorf("the record is %s (%v), want %s", got, err, want)
			}

			if !test.published && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("there is a record: %s (%v)", got, err)
			}
		})
	}
}

// Catches a session told of the comments show just printed, and one that never
// hears of those it left out.
func TestTodoShowReadsTheCommentsOfAPlan(t *testing.T) {
	t.Parallel()

	for _, full := range []bool{true, false} {
		s := newPlanServer(t)
		s.publish()
		s.comment("person", 1)

		args := []string{"show", "TODO-9"}
		if full {
			args = append(args, "--full")
		}

		s.must(append(args, "--comments-after", "20")...)

		if got := s.waits(nil); got == "" {
			t.Errorf("%q: part of the comments counts as all", args)
		}

		broken := *s.env
		broken.Stdout, broken.Stderr = brokenWriter{}, io.Discard

		if code := cli.Execute(t.Context(), &broken, append([]string{"--qa", "todo"}, args...)); code == 0 {
			t.Errorf("%q: unwritten output exited 0", args)
		}

		if got := s.waits(nil); got == "" {
			t.Errorf("%q: unwritten comments count as read", args)
		}

		s.must(args...)

		if out := s.must("feedback"); out != nothingNew {
			t.Errorf("%q: read twice:\n%s", args, out)
		}
	}
}

// Catches a lost network or an ended sign-in losing what was said, and polls
// that read the history from its beginning.
func TestTodoFeedbackWaitThroughFailures(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()

	failures := 0
	broken := []int{http.StatusBadGateway, http.StatusUnauthorized}
	s.before = func(request *http.Request) *http.Response {
		if len(s.comments["TODO-9"]) == 0 || failures == len(broken) {
			return nil
		}

		failures++

		return todoTestResponse(broken[failures-1], `{"code":"authentication_required"}`)
	}

	s.calls = nil

	if got := s.waits(
		func() { s.comment("person", 0) },
	); !strings.HasPrefix(got, "Ana Souza commented") ||
		failures != 2 {
		t.Fatalf("after %d failures: %q", failures, got)
	}

	events := slices.DeleteFunc(
		slices.Clone(s.calls),
		func(call string) bool { return !strings.Contains(call, "/events") },
	)
	fromStart := 0

	for _, call := range events {
		if strings.Contains(call, "cursor=0&") {
			fromStart++
		}
	}

	if fromStart != 0 || len(events) < 5 {
		t.Errorf("%d of the reads are of the whole history: %q", fromStart, events)
	}

	if reads := len(s.calls) - len(events); reads > 9 {
		t.Errorf("quiet plans were read again: %q", s.calls)
	}
}

// Catches two listeners of one session telling it twice, and one that outlives
// its session.
func TestTodoFeedbackOneListenerPerSession(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()

	second := exit.OK
	s.env.Todo.Sleep = func(context.Context, time.Duration) error {
		//nolint:contextcheck // Another hep of the session, which has its own context.
		_, _, code := s.run("feedback", "--wait")
		second = exit.Code(code)

		return context.Canceled
	}

	s.run("feedback", "--wait")

	if second != exit.Blocked {
		t.Errorf("a second listener: exit %d", second)
	}

	here := strconv.Itoa(os.Getpid())
	claim := filepath.Join(filepath.Dir(s.record("sessions")), "process-"+here+"-qa.hep.dev")
	s.env.Todo.Sleep = func(context.Context, time.Duration) error {
		s.clock = s.clock.Add(time.Second)

		return os.Remove(claim)
	}

	if _, errs, code := s.run("feedback", "--wait", "--while", here); code != int(exit.NotFound) {
		t.Errorf("its harness moved on: exit %d, %s", code, errs)
	}
}

// Catches an answer lost because it changed while it was read.
func TestTodoFeedbackKeepsAnAnswerThatChangesMeanwhile(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	g := s.gate("TODO-10", "TODO-9")
	s.answered(g, "change", 1)

	s.before = func(request *http.Request) *http.Response {
		if strings.HasSuffix(request.URL.Path, "/answers") && g.number == 1 {
			s.answered(g, "approve", 1)
		}

		return nil
	}

	first, second := s.must("feedback"), s.must("feedback")
	if !strings.Contains(first, "approve (") || !strings.Contains(second, "approve (") {
		t.Errorf("read\n%s\nand then\n%s", first, second)
	}

	// Its notes did not fit, and their comment came after the comments were read.
	if !strings.Contains(first, "left out here: 1") || !strings.Contains(second, "Note 22.1") {
		t.Errorf("the notes are lost: \n%s\nand then\n%s", first, second)
	}

	if out := s.must("feedback"); out != nothingNew {
		t.Errorf("a third read shows\n%s", out)
	}
}

// Catches notes lost because the answer they came with was read before their
// comment, without room for them.
func TestTodoFeedbackKeepsNotesThatWereLeftOut(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	g := s.gate("TODO-10", "TODO-9")
	s.answered(g, "change", 0)

	s.before = func(request *http.Request) *http.Response {
		if request.URL.Path == "/v1/items/TODO-10" && g.number == 1 {
			s.answered(g, "approve", 1)
		}

		return nil
	}

	if out := s.must("feedback"); !strings.Contains(out, "left out here: 1, which are conditions") {
		t.Errorf("the first read shows\n%s", out)
	}

	if out := s.must("feedback"); !strings.Contains(out, "Note 21.1") || strings.Contains(out, "Gate answered") {
		t.Errorf("the second read shows\n%s", out)
	}
}

// Catches the answer to a gate lost because a regate replaced the gate before
// the session read it.
func TestTodoFeedbackKeepsTheAnswerOfAReplacedGate(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	s.answered(s.gate("TODO-10", "TODO-9"), "change", 1)
	s.gate("TODO-11", "TODO-9")

	if got := s.waits(nil); !strings.HasPrefix(got, "Bea asked for changes on") {
		t.Errorf("told %q", got)
	}

	if out := s.must("feedback"); !strings.Contains(out, "Answer TODO-10") || !strings.Contains(out, "Note 21.1") {
		t.Errorf("read\n%s", out)
	}
}

// Catches a listener that starts with the whole history or reads quiet plans
// twice, and one that loses what is said while it starts.
func TestTodoFeedbackWaitStartsFromItsFirstRead(t *testing.T) {
	t.Parallel()

	start := func() *planServer {
		s := newPlanServer(t)
		s.publish()
		s.must("update", "TODO-8", "--title", "Other")
		s.answered(s.gate("TODO-10", "TODO-9"), "change", 0)
		s.gate("TODO-11", "TODO-9")
		s.must("feedback")

		s.calls = nil

		return s
	}

	s := start()
	if got := s.waits(nil); got != "" {
		t.Fatalf("told %q", got)
	}

	for _, plan := range []string{"TODO-8", "TODO-9"} {
		if reads := strings.Count(strings.Join(s.calls, "\n"), "GET /v1/items/"+plan+"?full=true"); reads != 1 {
			t.Errorf("%s was read %d times: %q", plan, reads, s.calls)
		}
	}

	if calls := strings.Join(
		s.calls,
		"\n",
	); strings.Contains(calls, "cursor=0&") ||
		!strings.Contains(calls, "/v1/events") {
		t.Errorf("asked %q", s.calls)
	}

	// Said during each request of the first read, and right after it.
	for at := range len(s.calls) {
		if strings.Contains(s.calls[at], "/v1/events") {
			break
		}

		for _, plan := range []string{"TODO-8", "TODO-9"} {
			s := start()
			s.before = func(*http.Request) *http.Response {
				if len(s.calls) == at+2 {
					s.before = nil
					s.add(plan, client.Comment{Author: "person"}, 0)
					s.happened("TODO-8", "updated", `{}`)
					s.happened("TODO-9", "updated", `{}`)
				}

				return nil
			}

			if got := s.waits(nil); !strings.Contains(got, "("+plan+")") {
				t.Errorf("said on %s before request %d: told %q", plan, at+2, got)
			}
		}
	}

	// The history of a full read can be ahead of its comments.
	s = start()
	s.late = s.comment("person", 0)

	if got := s.waits(nil); !strings.HasPrefix(got, "Ana Souza commented") {
		t.Errorf("of a comment the full read lacked: told %q", got)
	}
}

// Catches the answer of a gate that blocks a second plan too, given while the
// plans are read, taken for one that was read.
func TestTodoFeedbackWaitHearsAGateOfTwoPlans(t *testing.T) {
	t.Parallel()

	for at := 1; ; at++ {
		s := newPlanServer(t)
		s.publish()
		s.must("update", "TODO-8", "--title", "Other")

		g := s.gate("TODO-10", "TODO-9")
		g.also = "TODO-8"
		s.calls = nil

		polled := false
		s.before = func(request *http.Request) *http.Response {
			polled = strings.HasPrefix(request.URL.Path, "/v1/events")

			if len(s.calls) == at {
				s.before = nil
				s.answered(g, "approve", 0)
			}

			return nil
		}

		if got := s.waits(nil); !strings.HasPrefix(got, "Bea approved") {
			t.Errorf("answered before request %d: told %q", at, got)
		}

		if polled {
			return
		}
	}
}

// Catches a listener that looks for the news of the workspace it moved to after
// the last event of the one it left.
func TestTodoFeedbackWaitMovesToAnotherWorkspace(t *testing.T) {
	t.Parallel()

	s, other := newPlanServer(t), newPlanServer(t)
	other.env.Source["HOME"], other.env.Source["HEP_TODO_API_KEY"] = s.env.Source["HOME"], scopedKey("b")

	s.publish()
	other.publish()

	for range 20 {
		s.happened("TODO-9", "updated", `{}`)
	}

	moved, said := false, false

	got := s.waits(func() {
		s.before = func(request *http.Request) *http.Response {
			if !moved {
				moved = true
				s.env.Source["HEP_TODO_API_KEY"] = scopedKey("b")

				return todoTestResponse(http.StatusBadGateway, `{}`)
			}

			// After the first read there.
			if !said && request.URL.Path == "/v1/events" {
				said = true

				other.comment("person", 0)
			}

			response, err := other.answer(request)
			if err != nil {
				t.Error(err)
			}

			return response
		}
	})
	if !said || !strings.HasPrefix(got, "Ana Souza commented") {
		t.Errorf("said %t, told %q", said, got)
	}
}

// Catches a plan past what hepos Todo follows at once that breaks the listener,
// or that nobody can read.
func TestTodoFeedbackOfManyPlans(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)

	for i := range 51 {
		plan := fmt.Sprintf("TODO-%d", 100+i)
		s.comments[plan] = []client.Comment{}
		s.gate(fmt.Sprintf("TODO-%d", 200+i), plan)
		s.clock = s.clock.Add(time.Second)
		s.must("update", plan, "--title", "New")
	}

	if got := s.waits(func() {
		s.add("TODO-100", client.Comment{Author: "person"}, 0)
		s.add("TODO-101", client.Comment{Author: "person"}, 0)
	}); !strings.Contains(got, "(TODO-101)") || strings.Contains(got, "(TODO-100)") {
		t.Errorf("told %q", got)
	}

	if out := s.must("prime"); !strings.Contains(out, "TODO-101, TODO-100.") {
		t.Errorf("prime prints\n%s", out)
	}

	if out := s.must("feedback"); !strings.Contains(out, "Plan TODO-100 ") || !strings.Contains(out, "Plan TODO-101 ") {
		t.Errorf("read\n%s", out)
	}
}

// Catches a plan or a gate of one workspace taken for one of another with the
// same ID.
func TestTodoFeedbackKeepsWorkspacesApart(t *testing.T) {
	t.Parallel()

	s, other := newPlanServer(t), newPlanServer(t)
	other.nextID = 50
	other.env.Source["HOME"], other.env.Source["HEP_TODO_API_KEY"] = s.env.Source["HOME"], scopedKey("b")

	s.publish()
	other.comment("person", 0)

	if got := other.waits(nil); got != "" {
		t.Errorf("told of another workspace's plan: %q", got)
	}

	if out := other.must("prime"); strings.Contains(out, "feedback") {
		t.Errorf("prime prints\n%s", out)
	}

	if out, errs, code := other.run("feedback"); code != int(exit.NotFound) || out != "" ||
		!strings.Contains(errs, "in another workspace") {
		t.Errorf("exit %d\n%s\n%s", code, out, errs)
	}

	// Both have a plan TODO-9 with a gate TODO-10, answered once.
	other.publish()
	other.answered(other.gate("TODO-10", "TODO-9"), "change", 0)

	here := strconv.Itoa(os.Getpid())

	if got := other.waits(nil, "--while", here); !strings.Contains(got, "Bea asked for changes") {
		t.Errorf("told %q", got)
	}

	out, errs, code := other.run("feedback")
	if code != 0 || !strings.Contains(out, "Answer TODO-10") ||
		!strings.Contains(errs, "plan TODO-9 of this session is of another") {
		t.Errorf("exit %d\n%s\n%s", code, out, errs)
	}

	s.answered(s.gate("TODO-10", "TODO-9"), "approve", 0)

	if got := s.waits(nil, "--while", here); !strings.HasPrefix(got, "Bea approved") {
		t.Errorf("told %q", got)
	}

	if out, _, _ := s.run("feedback"); !strings.Contains(out, "approve (") {
		t.Errorf("the approval is hidden:\n%s", out)
	}
}

// Catches what a session wrote forgotten while the session is in use.
func TestTodoFeedbackKeepsWhatASessionKnowsWhileItIsUsed(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.must("comment", "TODO-9", "--notes", todoNotesFile(t))
	s.publish()

	old := s.clock.Add(-31 * 24 * time.Hour)
	stale := filepath.Join(filepath.Dir(s.record("known")), "qa.hep.dev-"+otherSessionID+".json")

	if err := os.WriteFile(stale, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{stale, s.record("known")} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	s.publish()

	if got := s.waits(nil); got != "" {
		t.Errorf("told of its own comment: %q", got)
	}

	if _, err := os.Lstat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record of an old session stays: %v", err)
	}
}

// Catches one plan of another workspace keeping the others from being heard.
func TestTodoFeedbackWithoutAPlanItCannotSee(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	s.must("update", "TODO-8", "--title", "Other")
	comments := s.comments["TODO-8"]
	delete(s.comments, "TODO-8")
	s.comment("person", 0)

	if got := s.waits(nil); !strings.Contains(got, "(TODO-9)") {
		t.Errorf("told %q", got)
	}

	out, errs, code := s.run("feedback")
	if code != 0 || !strings.Contains(out, "Comment 21") || !strings.Contains(errs, "plan TODO-8 of this session") {
		t.Errorf("exit %d\n%s\n%s", code, out, errs)
	}

	// The person can come back to that workspace while the session listens.
	plan := s.comments["TODO-9"]
	delete(s.comments, "TODO-9")

	if _, errs, code = s.run("feedback"); code != int(exit.NotFound) {
		t.Errorf("no plan to see: exit %d, %s", code, errs)
	}

	if got := s.waits(func() {
		s.comments["TODO-9"], s.comments["TODO-8"] = plan, comments
		s.comment("person", 0)
	}); !strings.Contains(got, "(TODO-9)") {
		t.Errorf("told %q", got)
	}
}

// Catches silence from a hepos Todo that does not say who comments.
func TestTodoFeedbackNeedsAuthorsAndNotes(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	s.comment("", 0)

	s.old = true

	for _, args := range [][]string{{"feedback"}, {"feedback", "TODO-9"}, {"feedback", "--wait"}} {
		if out, errs, code := s.run(args...); code != int(exit.Blocked) || out != "" ||
			!strings.Contains(errs, "does not say yet who comments on a plan") {
			t.Errorf("%q: exit %d, %q, %q", args, code, out, errs)
		}
	}

	if out, errs, code := s.run("prime"); code != 0 || !strings.HasSuffix(out, "Work loop: Work.\n") ||
		!strings.Contains(errs, "does not say yet who comments on a plan") {
		t.Errorf("prime: exit %d, %q, %q", code, out, errs)
	}
}

// Catches a record hep cannot read taken for a lost connection, and tried for
// ever.
func TestTodoFeedbackNamesARecordItCannotRead(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.publish()
	s.must("comment", "TODO-9", "Mine")

	for _, dir := range []string{"known", "sessions"} {
		if err := os.WriteFile(s.record(dir), []byte("not JSON"), 0o600); err != nil {
			t.Fatal(err)
		}

		for _, args := range [][]string{{"feedback"}, {"feedback", "--wait"}} {
			if _, errs, code := s.run(args...); code != int(exit.Failure) || !strings.Contains(errs, s.record(dir)) {
				t.Errorf("%q: exit %d, %s", args, code, errs)
			}
		}
	}
}

func TestTodoFeedbackUsageSendsNoRequest(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"--while", "7"}, "--while is a process ID, with --wait"},
		{[]string{"--wait", "--while", "-7"}, "--while is a process ID, with --wait"},
		{[]string{"--session", "../x"}, "--session is an agent session's ID"},
		{[]string{"--wait", "TODO-9", "--session", ompSessionID}, "name no plans"},
		{[]string{"TODO-9", "a plan"}, "by their IDs"},
		{nil, "name the plans to read"},
		{[]string{"--wait"}, "name the plans to read"},
	} {
		s := newPlanServer(t)
		delete(s.env.Source, "PI_SESSION_ID")

		if out, errs, code := s.run(append([]string{"feedback"}, test.args...)...); code != int(exit.Usage) ||
			out != "" || !strings.Contains(errs, test.want) || len(s.calls) != 0 {
			t.Errorf("%q: exit %d, %q, %q, requests %q", test.args, code, out, errs, s.calls)
		}
	}

	s := newPlanServer(t)
	s.before = func(*http.Request) *http.Response {
		return todoTestResponse(http.StatusOK, `{"id":"TODO-1","kind":"task"}`)
	}

	if _, errs, code := s.run(
		"feedback",
		"TODO-1",
	); code != int(exit.Usage) ||
		!strings.Contains(errs, "TODO-1 is not a plan") {
		t.Errorf("a task: exit %d, %s", code, errs)
	}
}

// Catches a brief that hides unread comments, counts its own, or reads them.
func TestTodoPrimeNamesPlansWithUnreadComments(t *testing.T) {
	t.Parallel()

	const line = "Comments this session has not read, on its plans: TODO-9. Read them with: hep todo feedback --env qa\n"

	s := newPlanServer(t)
	s.comment("person", 0)

	says := func(when, want string) {
		t.Helper()

		for _, args := range [][]string{{"prime"}, {"prime", "--hook"}} {
			if out := s.must(args...); !strings.HasSuffix(out, "Work loop: Work.\n"+want) {
				t.Errorf("%s: %q prints\n%s", when, args, out)
			}
		}

		out := s.must("prime", "--json")
		if strings.Contains(out, `"unread_plans":["TODO-9"]`) != (want != "") ||
			!strings.Contains(out, `"loop":"Work."`) {
			t.Errorf("%s: %s", when, out)
		}
	}

	says("nothing published", "")
	s.publish()
	s.must("update", "TODO-8", "--title", "Quiet")
	says("a comment", line)

	if out := s.must("feedback"); !strings.Contains(out, "Comment 21") {
		t.Errorf("prime read the comment:\n%s", out)
	}

	s.must("comment", "TODO-9", "Mine")
	says("read, and its own", "")

	s.comment("agent", 0)
	says("an agent's comment", line)
}

// Catches unread comments that delay a hook's brief, take its place or push it
// past its bytes.
func TestTodoPrimeHookPrintsTheBriefWhateverTheComments(t *testing.T) {
	t.Parallel()

	const brief = "Work loop: Work.\n"

	s := newPlanServer(t)
	s.publish()
	s.comment("person", 0)

	var printed strings.Builder

	run := *s.env
	run.Stdin, run.Stdout, run.Stderr = strings.NewReader(""), &printed, &printed

	reads := 0
	s.before = func(request *http.Request) *http.Response {
		if !strings.HasSuffix(request.URL.Path, "/comments") {
			return nil
		}

		if reads++; !strings.HasSuffix(printed.String(), brief) {
			t.Errorf("the brief waits for the comments: %q", printed.String())
		}

		if end, ok := request.Context().Deadline(); !ok || time.Until(end) > run.Todo.HookTimeout {
			t.Error("the comments have more time than the hook")
		}

		return todoTestResponse(http.StatusGatewayTimeout, `{}`)
	}

	if code := cli.Execute(t.Context(), &run, []string{"--qa", "todo", "prime", "--hook"}); code != 0 || reads != 1 ||
		!strings.HasSuffix(printed.String(), brief) {
		t.Errorf("exit %d after %d reads: %q", code, reads, printed.String())
	}

	// JSON cannot be continued, so the hook does not ask.
	if out := s.must("prime", "--hook", "--json"); reads != 1 || !strings.Contains(out, `"loop":"Work."`) {
		t.Errorf("%d reads: %s", reads, out)
	}

	for _, test := range []struct {
		loop int
		told bool
	}{{1700, true}, {1900, false}} {
		loop := strings.Repeat("a", test.loop)
		s.before = func(request *http.Request) *http.Response {
			if request.URL.Path != "/v1/brief" {
				return nil
			}

			return todoTestResponse(http.StatusOK, `{"loop":"`+loop+`","cursor":41}`)
		}

		out := s.must("prime", "--hook")
		if len(out) > 2000 || !strings.Contains(out, loop) || strings.Contains(out, "hep todo feedback") != test.told {
			t.Errorf("a loop of %d bytes: %d bytes, %s", test.loop, len(out), out)
		}

		if out = s.must("prime"); !strings.Contains(out, "hep todo feedback") {
			t.Errorf("prime: %s", out)
		}
	}
}

// Catches a subagent's plan heard by the subagent, which ended.
func TestTodoFeedbackOfASubagentReachesItsSession(t *testing.T) {
	t.Parallel()

	s := newPlanServer(t)
	s.env.Source = config.Source{
		"HOME":             s.env.Source["HOME"],
		"HEP_TODO_API_KEY": s.env.Source["HEP_TODO_API_KEY"],
		"PI_SESSION_ID":    otherSessionID,
		"PI_SESSION_FILE":  "/home/ana/.omp/agent/sessions/-src/2026-12-26T13-44-28-805Z_" + ompSessionID + "/Planner.jsonl",
	}
	s.publish()
	s.comment("person", 0)

	delete(s.env.Source, "PI_SESSION_ID")
	delete(s.env.Source, "PI_SESSION_FILE")

	if got := s.waits(nil, "--session", ompSessionID); !strings.HasPrefix(got, "Ana Souza commented") {
		t.Errorf("told %q", got)
	}
}
