package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/spf13/cobra"

	client "github.com/hepdevorg/hep-cli/pkg/todo"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// The API's bounds of the notes of one comment and of a reply, in bytes but for the number of notes.
const (
	maxTodoNotes   = 20
	maxTodoNote    = 1000
	maxTodoPassage = 10000
	maxTodoNoted   = 8000
)

// todoApprove is the key of the option that approves the plan of a gate.
const todoApprove = "approve"

// maxTodoRestarts bounds how often a plan that changes meanwhile has its comments read from the first again.
const maxTodoRestarts = 3

const (
	todoNoteRule   = "is 1 to 1000 bytes of text"
	todoAroundRule = "is at most 1000 bytes of text, or left out"
)

var (
	todoNoteID   = regexp.MustCompile(`^([1-9][0-9]{0,18})\.[1-9][0-9]?$`)
	todoNotePart = regexp.MustCompile(`^(text|AC-[1-9][0-9]{0,2})$`)
)

func isTodoNote(id string) bool {
	match := todoNoteID.FindStringSubmatch(id)
	if match == nil {
		return false
	}

	_, err := strconv.ParseInt(match[1], 10, 64)

	return err == nil
}

// todoHarness is the harness hep runs in, as comments and replies name it. When one harness runs inside
// another the environment does not say which of them runs hep, so none is named. Pi's directory is no proof
// of Pi, but of any harness than omp, which sets it too, it makes one uncertain.
func todoHarness(source config.Source) string {
	around := harnessesAround(source)
	if len(around) != 1 || around[0] != "omp" && source.Get("PI_CODING_AGENT_DIR") != "" {
		return ""
	}

	return around[0]
}

// todoPlan is a plan's lean read with its comments. CommentsRevision is the plan's revision that the places
// of their notes are in.
type todoPlan struct {
	client.Lean

	Comments         []client.Comment `json:"comments"`
	CommentsRevision int64            `json:"comments_revision,omitempty"`
}

// todoFullPlan is todoPlan for the full read, which has the comments itself.
type todoFullPlan struct {
	client.Item

	CommentsRevision int64 `json:"comments_revision,omitempty"`
}

// todoComments answers the comments of the plan id: those already read and every page after them.
// Read again from the first, they begin after the comment after.
func todoComments(
	ctx context.Context, c *client.Client, id string, after int64, read client.Comments,
) (client.Comments, error) {
	restarts := 0

	for {
		page, err := c.Comments(ctx, id, read.Next)
		if err != nil {
			return read, err
		}

		// The plan changed between two pages, and with it the places of its notes: read all of them again.
		if read.Next != after && page.Revision != read.Revision {
			if restarts++; restarts > maxTodoRestarts {
				return read, todoReadFailed(
					"the plan keeps changing while its comments are read; try again in a moment",
				)
			}

			read = client.Comments{Comments: []client.Comment{}, Next: after}

			continue
		}

		if page.Next != 0 && page.Next <= read.Next {
			return read, todoReadFailed(
				"hepos Todo answered the same page of comments again, so the rest cannot be read",
			)
		}

		read.Comments = append(read.Comments, page.Comments...)
		read.Next, read.Revision = page.Next, page.Revision

		if read.Next == 0 {
			return read, nil
		}
	}
}

func todoReadFailed(why string) error { return &apiFailure{code: exit.Failure, message: why} }

// todoTakesNotes refuses a plan's notes before they are sent where they would be lost: a hepos Todo from
// before notes stores the comment without them and answers as if all went well.
func todoTakesNotes(ctx context.Context, c *client.Client, id string) error {
	// No comment is after the last possible ID: only the page's revision is asked for.
	page, err := c.Comments(ctx, id, math.MaxInt64)
	if err != nil || page.Revision != 0 {
		return err
	}

	item, err := c.Show(ctx, id)
	if err != nil {
		return err
	}

	if item.Kind != client.KindPlan {
		return todoInvalid("notes", "only a plan takes notes")
	}

	return todoNotesUnsupported()
}

func todoNotesUnsupported() error {
	const next = "leave the notes out, or try again once hepos Todo is updated"

	return &apiFailure{
		code: exit.Blocked, problem: "notes_unsupported", next: next,
		message: "this hepos Todo does not support notes on a plan yet; nothing was sent; " + next,
	}
}

// todoInvalid refuses a field of a file as hepos Todo refuses one of a request.
func todoInvalid(path, rule string) error {
	return todoError(&client.Error{
		Status: http.StatusUnprocessableEntity, Code: "invalid",
		Violations: []client.Violation{{Path: path, Message: rule}},
	}, todoAuth{})
}

// todoField is a field of an entry of a file: where it goes, whether its value may be sent and the rule it
// breaks otherwise.
type todoField struct {
	name  string
	out   any
	valid func() bool
	rule  string
}

// todoInvalidField is todoInvalid for a field a file names itself: a name that is not shaped like a field's
// is not repeated.
func todoInvalidField(entry, name, rule string) error {
	if path := entry + "." + name; todoFieldPath.MatchString(path) {
		return todoInvalid(path, rule)
	}

	return todoInvalid(entry, rule)
}

// readTodoEntries reads a file's JSON array of objects, whose entries refusals call list[0], list[1], …;
// name is what its other errors call it.
func readTodoEntries(cmd *cobra.Command, name, path, list string) ([]map[string]json.RawMessage, error) {
	body, err := readTodoInput(cmd, name, path)
	if err != nil {
		return nil, err
	}

	if !utf8.Valid(body) {
		return nil, exit.New(exit.Usage, name+" must be UTF-8 text")
	}

	// Decoding keeps the last of two fields with one name, and would send what the file does not clearly say.
	_, err = jsontext.NewDecoder(bytes.NewReader(body)).ReadValue()
	if twice, ok := errors.AsType[*jsontext.SyntacticError](err); ok && errors.Is(err, jsontext.ErrDuplicateName) {
		at := slices.Collect(twice.JSONPointer.Tokens())
		if len(at) > 1 {
			return nil, todoInvalidField(list+"["+at[0]+"]", at[1], "a field is there once")
		}
	}

	var entries []map[string]json.RawMessage
	if err != nil || sonic.ConfigStd.Unmarshal(body, &entries) != nil {
		return nil, exit.New(exit.Usage, name+" must be a JSON array of objects")
	}

	return entries, nil
}

// readTodoEntry fills fields from the entry at path and refuses the first thing in it hepos Todo would not
// take.
func readTodoEntry(path string, entry map[string]json.RawMessage, fields []todoField) error {
	for _, name := range slices.Sorted(maps.Keys(entry)) {
		if slices.ContainsFunc(fields, func(f todoField) bool { return f.name == name }) {
			continue
		}

		return todoInvalidField(path, name, "there is no such field")
	}

	for _, field := range fields {
		raw, sent := entry[field.name]
		if sent && (string(raw) == "null" || sonic.ConfigStd.Unmarshal(raw, field.out) != nil) || !field.valid() {
			return todoInvalid(path+"."+field.name, field.rule)
		}
	}

	return nil
}

func todoTextWithin(text *string, limit int) func() bool {
	return func() bool { return strings.TrimSpace(*text) != "" && len(*text) <= limit }
}

// readTodoNotes reads the notes of a comment whose own words are text.
func readTodoNotes(cmd *cobra.Command, path, text string) ([]client.NewPlanNote, error) {
	entries, err := readTodoEntries(cmd, "--notes", path, "notes")
	if err != nil {
		return nil, err
	}

	if len(entries) == 0 || len(entries) > maxTodoNotes {
		return nil, todoInvalid("notes", "a comment has 1 to 20 notes")
	}

	notes, words := make([]client.NewPlanNote, len(entries)), len(strings.TrimSpace(text))

	for i, entry := range entries {
		n, at := &notes[i], fmt.Sprintf("notes[%d]", i)

		if _, follows := entry["follows"]; follows {
			return nil, todoInvalid(at+".follows",
				"only a person continues a note, in the console: answer it with `hep todo reply`")
		}

		if err = readTodoEntry(at, entry, []todoField{
			{"revision", &n.Revision, func() bool { return n.Revision > 0 }, "is the plan's rev when you read it"},
			{
				"part", &n.Part, func() bool { return todoNotePart.MatchString(n.Part) },
				"is text, for the plan's body, or the ID of a criterion, such as AC-4",
			},
			{
				"passage", &n.Passage, todoTextWithin(&n.Passage, maxTodoPassage),
				"is 1 to 10000 bytes of the plan's own text",
			},
			{"before", &n.Before, func() bool { return len(n.Before) <= maxTodoNote }, todoAroundRule},
			{"after", &n.After, func() bool { return len(n.After) <= maxTodoNote }, todoAroundRule},
			{"text", &n.Text, todoTextWithin(&n.Text, maxTodoNote), todoNoteRule},
		}); err != nil {
			return nil, err
		}

		words += len(strings.TrimSpace(n.Text))
	}

	// What hepos Todo counts adds the passages it quotes: it refuses the few comments between the two.
	if words > maxTodoNoted {
		return nil, todoInvalid(
			"notes",
			"the comment and its notes, with the passages they quote, are at most 8000 bytes",
		)
	}

	return notes, nil
}

// todoReply is a reply to a note as the file has it.
type todoReply struct {
	note  string
	reply client.NewReply
}

func readTodoReplies(cmd *cobra.Command, path string) ([]todoReply, error) {
	entries, err := readTodoEntries(cmd, "the replies", path, "replies")
	if err != nil {
		return nil, err
	}

	if len(entries) == 0 {
		return nil, exit.New(exit.Usage, "the replies must have at least one entry")
	}

	replies, seen := make([]todoReply, len(entries)), make(map[string]int, len(entries))

	for i, entry := range entries {
		r, at := &replies[i], fmt.Sprintf("replies[%d]", i)

		if err = readTodoEntry(at, entry, []todoField{
			{
				"note", &r.note, func() bool { return isTodoNote(r.note) },
				"is the ID of a note, such as 12.1",
			},
			{
				"kind", &r.reply.Kind,
				func() bool { return r.reply.Kind == client.ReplyDone || r.reply.Kind == client.ReplyQuestion },
				"is done, with what you did, or question",
			},
			{"text", &r.reply.Text, todoTextWithin(&r.reply.Text, maxTodoNote), todoNoteRule},
		}); err != nil {
			return nil, err
		}

		if first, twice := seen[r.note]; twice {
			return nil, todoInvalid(
				at+".note",
				fmt.Sprintf("replies[%d] is to the same note, which has one reply", first),
			)
		}

		seen[r.note] = i
	}

	return replies, nil
}

// The states of a reply once the command ends. An unknown one may stand: no answer came.
const (
	todoReplyStands  = "replied"
	todoReplyRefused = "refused"
	todoReplyUnknown = "unknown"
	todoReplyNotSent = "not_sent"
)

// todoReplied is what became of the reply to one note.
type todoReplied struct {
	Note    string `json:"note"`
	State   string `json:"state"`
	Problem string `json:"problem,omitempty"`
	Why     string `json:"why,omitempty"`
}

type todoReplies struct {
	Replies []todoReplied `json:"replies"`
}

func (t todoCommands) reply() *cobra.Command {
	const use = "reply FILE"

	var replies []todoReply

	return &cobra.Command{
		Use:   use,
		Short: "Reply to notes on a plan",
		Long: "Reply to notes on a plan from a JSON array of {\"note\", \"kind\", \"text\"}. Use - to read it from " +
			"stdin. The kind is done, with what you did, or question. A note has one reply, which a later one " +
			"replaces.",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 1 {
				return exit.New(exit.Usage, "usage: hep todo "+use)
			}

			return nil
		},
		PreRunE: func(cmd *cobra.Command, args []string) (err error) {
			replies, err = readTodoReplies(cmd, args[0])

			return err
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, auth, err := todoClient(t.env, cmd, *t.envName)
			if err != nil {
				return err
			}

			supported, err := c.TakesReplies(cmd.Context())
			if err != nil {
				return fmt.Errorf("no reply was sent: %w", todoError(err, auth))
			}

			if !supported {
				return todoNotesUnsupported()
			}

			out, failed := sendTodoReplies(cmd.Context(), c, auth, replies, todoHarness(t.env.Source))

			// What stands is worth knowing whether or not all of it does.
			return errors.Join(printTodo(cmd, out), failed)
		},
	}
}

// sendTodoReplies sends replies in order. One refused for what it says or names leaves the next to be sent;
// after any other failure the rest would fail as well.
func sendTodoReplies(
	ctx context.Context, c *client.Client, auth todoAuth, replies []todoReply, harness string,
) (todoReplies, error) {
	var (
		first   error
		stopped bool
		changed bool
		missing []string

		out     = todoReplies{Replies: make([]todoReplied, len(replies))}
		failure = &apiFailure{
			next: "send again only the entries without a reply, once you fixed what was refused; an unknown one may " +
				"have it, so read the plan's comments first",
		}
	)

	for i := range replies {
		r, done := &replies[i], &out.Replies[i]
		done.Note, done.State = r.note, todoReplyNotSent

		if stopped {
			missing = append(missing, r.note)

			continue
		}

		r.reply.Harness = harness

		err := c.Reply(ctx, r.note, r.reply)
		if err == nil {
			done.State, changed = todoReplyStands, true

			continue
		}

		missing = append(missing, r.note)
		done.State, stopped = todoReplyUnknown, true

		if problem, ok := errors.AsType[*client.Error](err); ok && problem.Status < http.StatusInternalServerError {
			done.State = todoReplyRefused
			stopped = problem.Status != http.StatusNotFound && problem.Status != http.StatusUnprocessableEntity

			for j := range problem.Violations {
				problem.Violations[j].Path = fmt.Sprintf("replies[%d].%s", i, problem.Violations[j].Path)
			}
		}

		changed = changed || done.State == todoReplyUnknown
		err = todoError(err, auth)
		done.Why = err.Error()

		if refused, ok := errors.AsType[*apiFailure](err); ok {
			done.Problem = refused.problem
			failure.fields = append(failure.fields, refused.fields...)
		}

		if first == nil {
			first, failure.problem = err, done.Problem
		}
	}

	if first == nil {
		return out, nil
	}

	failure.code = exit.CodeOf(first)
	if changed {
		failure.code = exit.Failure // usage promises that nothing changed (ADR 0001)
	}

	failure.message = fmt.Sprintf("%d of %d notes have their reply, not %s; the first failure: %s; %s",
		len(replies)-len(missing), len(replies), strings.Join(missing, ", "), first, failure.next)

	return out, failure
}

func writeTodoReplies(text *strings.Builder, replies []todoReplied) {
	for _, reply := range replies {
		fmt.Fprintf(text, "Note %s: %s", reply.Note, strings.ReplaceAll(reply.State, "_", " "))

		if reply.Why != "" {
			text.WriteString(": " + reply.Why)
		}

		text.WriteByte('\n')
	}
}

// writeTodoPlacesRevision says when the plan changed between its own read, at rev, and that of its comments.
func writeTodoPlacesRevision(text *strings.Builder, rev, places int64) {
	if places != 0 && places != rev {
		fmt.Fprintf(
			text,
			"The plan changed while it was read: it is shown at revision %d, and the notes of its comments "+
				"are placed in revision %d\n",
			rev,
			places,
		)
	}
}

// writeTodoPlanComments prints a plan's comments with their notes and the replies to them.
func writeTodoPlanComments(text *strings.Builder, comments []client.Comment) {
	for i := range comments {
		comment := &comments[i]

		fmt.Fprintf(text, "Comment %d by %s", comment.ID,
			todoWriter(comment.Actor, comment.ActorName, comment.Author, comment.Harness))
		writeTodoAt(text, comment.At)

		if comment.Redacted {
			text.WriteString(" (redacted)")
		}

		text.WriteByte('\n')

		if with := comment.Answered; with != nil {
			fmt.Fprintf(text, "  With the answer %s (%s) to %s, for revision %d\n", todoText(with.Answer),
				todoText(with.Label), todoText(with.Decision), with.Revision)
		}

		words := comment.Body
		if len(comment.Notes) != 0 {
			words = comment.Text // the body has the notes in words too
		}

		writeTodoQuote(text, "  ", words)

		for j := range comment.Notes {
			writeTodoNote(text, &comment.Notes[j], true)
		}
	}
}

// writeTodoAnswerNotes prints the notes that came with an answer to a plan's gate.
func writeTodoAnswerNotes(cmd *cobra.Command, text *strings.Builder, answer string, with *client.AnswerNotes) {
	if len(with.Notes) != 0 {
		fmt.Fprintf(text, "  With notes on plan %s", todoText(with.Plan))

		if answer == todoApprove {
			text.WriteString(", which are conditions on its work")
		}

		text.WriteString(":\n")
	}

	for i := range with.Notes {
		note := &with.Notes[i]
		writeTodoNote(text, &client.PlanNote{
			ID: note.ID, Revision: note.Revision, Part: note.Part, Passage: note.Passage, Text: note.Text,
			Follows: note.Follows,
		}, false)
	}

	if with.NotesLeftOut == 0 {
		return
	}

	fmt.Fprintf(text, "  Notes left out here: %d", with.NotesLeftOut)

	if answer == todoApprove {
		text.WriteString(", which are conditions on the plan's work")
	}

	// The command is there to be pasted into a shell: nothing but an ID of the server's goes into it.
	if todoItemID.MatchString(with.Plan) && with.Comment > 0 {
		fmt.Fprintf(text, ". Read all of them with: %s", commandHint(cmd,
			fmt.Sprintf("hep todo show %s --comments-after %d", with.Plan, with.Comment-1)))
	}

	text.WriteByte('\n')
}

// writeTodoNote prints a note, and with placed whether its passage is still in the plan: an answer's notes
// do not say it.
func writeTodoNote(text *strings.Builder, note *client.PlanNote, placed bool) {
	fmt.Fprintf(text, "  Note %s on %s at revision %d", todoText(note.ID), todoText(note.Part), note.Revision)

	if note.Follows != "" {
		fmt.Fprintf(text, ", follows %s", todoText(note.Follows))
	}

	if note.Thread != "" && note.Thread != note.Follows {
		fmt.Fprintf(text, " in the thread of %s", todoText(note.Thread))
	}

	switch {
	case note.Passage == "":
		text.WriteString(", its passage redacted\n")
	case !placed:
		text.WriteByte('\n')
	case note.Place == nil:
		text.WriteString(", out of place: its passage changed, is gone or cannot be told from another\n")
	default:
		text.WriteString(", in place\n")
	}

	if note.Passage != "" {
		text.WriteString("    Passage:\n")
		writeTodoQuote(text, "      ", note.Passage)
	}

	text.WriteString("    Text:\n")
	writeTodoQuote(text, "      ", note.Text)

	if reply := note.Reply; reply != nil {
		fmt.Fprintf(text, "    Reply (%s) by %s", todoText(reply.Kind),
			todoWriter(reply.Actor, reply.ActorName, reply.Author, reply.Harness))
		writeTodoAt(text, reply.At)
		text.WriteByte('\n')
		writeTodoQuote(text, "      ", reply.Text)
	}
}

func writeTodoAt(text *strings.Builder, at time.Time) {
	if !at.IsZero() {
		fmt.Fprintf(text, " at %s", at.Format(time.RFC3339))
	}
}

// todoWriter says who wrote something: a person, an agent with its harness and who it acts for, or neither
// when hepos Todo does not know.
func todoWriter(actor, name, author, harness string) string {
	who := name
	if who == "" {
		who = actor
	}

	switch {
	case who == "":
		who = "somebody unknown"
	case author == client.AuthorAgent:
		who = strings.TrimSpace("agent "+harness) + " for " + who
	case author != "":
		who += " (" + author + ")"
	case strings.HasPrefix(actor, "user:"):
		who += " (or their agent)"
	}

	return todoText(who)
}

// todoLineBreaks are every character some terminal or reader breaks a line at.
var todoLineBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n",
	"\u2028", "\n", "\u2029", "\n")

// writeTodoQuote prints server text with its lines, each marked, so that none reads as a line of hep's.
func writeTodoQuote(text *strings.Builder, indent, value string) {
	if value == "" {
		return
	}

	for line := range strings.SplitSeq(todoLineBreaks.Replace(value), "\n") {
		text.WriteString(strings.TrimRight(indent+"| "+terminalText(line), " ") + "\n")
	}
}
