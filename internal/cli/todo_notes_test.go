package cli_test

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	todoNoted = `{"id":12,"body":"Two things.\n\n1. On the plan's text: in words","text":"Two things.","notes":[` +
		`{"id":"12.1","revision":8,"part":"text","passage":"retries *five* times\nin a row","text":"Why five?",` +
		`"place":{"start":120,"end":149},"reply":{"kind":"question","text":"Three,\nor two?","actor":"user:1",` +
		`"actor_name":"Ada","author":"agent","harness":"omp","at":"2026-12-28T11:00:00Z"}},` +
		`{"id":"12.2","revision":7,"part":"AC-4","passage":"the log","text":"For how long?"}],` +
		`"actor":"user:2","actor_name":"Bea","author":"person","at":"2026-12-28T10:00:00Z"}`
	todoFollowed = `{"id":13,"body":"1. In words","notes":[{"id":"13.1","revision":8,"part":"text",` +
		`"passage":"retries","text":"Three.","follows":"12.3","thread":"12.1","place":{"start":1,"end":8}},` +
		`{"id":"13.2","revision":8,"part":"text","text":"Still?","follows":"11.1","thread":"11.1"}],` +
		`"answered":{"decision":"TODO-10","answer":"approve","label":"Approve","revision":8},` +
		`"actor":"user:2","author":"person","at":"2026-12-28T12:00:00Z"}`
	todoPlain = `{"id":14,"body":"Done\nat last","actor":"key:3","author":"agent","at":"2026-12-28T13:00:00Z"},` +
		`{"id":15,"body":"From before","actor":"user:2","actor_name":"Bea","at":"2026-12-28T14:00:00Z"},` +
		`{"id":16,"body":"","actor":"system:plan_gate","redacted":true}`

	todoCommentsText = `Comment 12 by Bea (person) at 2026-12-28T10:00:00Z
  | Two things.
  Note 12.1 on text at revision 8, in place
    Passage:
      | retries *five* times
      | in a row
    Text:
      | Why five?
    Reply (question) by agent omp for Ada at 2026-12-28T11:00:00Z
      | Three,
      | or two?
  Note 12.2 on AC-4 at revision 7, out of place: its passage changed, is gone or cannot be told from another
    Passage:
      | the log
    Text:
      | For how long?
Comment 13 by user:2 (person) at 2026-12-28T12:00:00Z
  With the answer approve (Approve) to TODO-10, for revision 8
  Note 13.1 on text at revision 8, follows 12.3 in the thread of 12.1, in place
    Passage:
      | retries
    Text:
      | Three.
  Note 13.2 on text at revision 8, follows 11.1, its passage redacted
    Text:
      | Still?
Comment 14 by agent for key:3 at 2026-12-28T13:00:00Z
  | Done
  | at last
Comment 15 by Bea (or their agent) at 2026-12-28T14:00:00Z
  | From before
Comment 16 by system:plan_gate (redacted)
`

	todoNote = `{"revision":8,"part":"text","passage":"retries *five* times","text":"Why five?"}`
)

// todoAnswers answers each request in turn and fails the test on one that is not expected.
type todoAnswers struct {
	t     *testing.T
	calls []string
	steps []todoStep
}

type todoStep struct {
	call, body string // body is the JSON the request must hold
	status     int
	answer     string
	err        error
}

func (a *todoAnswers) handle(request *http.Request) (*http.Response, error) {
	call := request.Method + " " + request.URL.RequestURI()
	a.calls = append(a.calls, call)

	if len(a.calls) > len(a.steps) {
		a.t.Errorf("unexpected request %s", call)

		return nil, errors.New("unexpected request")
	}

	step := a.steps[len(a.calls)-1]
	if call != step.call {
		a.t.Errorf("request = %s, want %s", call, step.call)
	}

	if step.body != "" {
		body, err := io.ReadAll(request.Body)
		if err != nil || !todoEqualJSON(string(body), step.body) {
			a.t.Errorf("%s sent %s (%v), want %s", call, body, err, step.body)
		}
	}

	return todoTestResponse(step.status, step.answer), step.err
}

// runTodoSteps runs a command against the steps, which must all be taken.
func runTodoSteps(t *testing.T, steps []todoStep, input string, args ...string) (stdout, stderr string, code int) {
	t.Helper()

	answers := &todoAnswers{t: t, steps: steps}

	stdout, stderr, code = runTodo(t, input, answers.handle, append([]string{"todo"}, args...)...)
	if len(answers.calls) != len(steps) {
		t.Errorf("requests = %q, want %d", answers.calls, len(steps))
	}

	return stdout, stderr, code
}

func todoPage(revision int, next int64, comments ...string) string {
	return fmt.Sprintf(`{"comments":[%s],"next":%d,"revision":%d}`, strings.Join(comments, ","), next, revision)
}

func TestTodoShowPrintsEveryCommentOfAPlan(t *testing.T) {
	t.Parallel()

	const (
		lean     = `{"id":"TODO-9","title":"Plan","acceptance":"","kind":"plan","rev":8}`
		item     = "GET /v1/items/TODO-9"
		comments = "GET /v1/items/TODO-9/comments?after="
	)

	full := lean[:len(lean)-1] + `,"comments":[` + todoNoted + `],"comments_next":12}`

	for _, test := range []struct {
		name    string
		args    []string
		steps   []todoStep
		changed bool
	}{
		{"the plan changes before its comments are read", nil, []todoStep{
			{call: item, answer: strings.Replace(lean, `"rev":8`, `"rev":7`, 1)},
			{call: comments + "0", answer: todoPage(8, 0, todoNoted, todoFollowed, todoPlain)},
		}, true},
		{"lean", nil, []todoStep{
			{call: item, answer: lean},
			{call: comments + "0", answer: todoPage(8, 12, todoNoted)},
			{call: comments + "12", answer: todoPage(8, 13, todoFollowed)},
			{call: comments + "13", answer: todoPage(8, 0, todoPlain)},
		}, false},
		{"with the body", []string{"--body"}, []todoStep{
			{call: item + "?body=true", answer: lean},
			{call: comments + "0", answer: todoPage(8, 0, todoNoted, todoFollowed, todoPlain)},
		}, false},
		{"full", []string{"--full"}, []todoStep{
			{call: item + "?full=true", answer: full},
			{call: comments + "12", answer: todoPage(8, 0, todoFollowed, todoPlain)},
		}, false},
		{"the plan changes between two pages", []string{"--full"}, []todoStep{
			{call: item + "?full=true", answer: strings.Replace(full, `"rev":8`, `"rev":7`, 1)},
			{call: comments + "12", answer: todoPage(8, 0, todoFollowed)},
			{call: comments + "0", answer: todoPage(8, 0, todoNoted, todoFollowed, todoPlain)},
		}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			for i := range test.steps {
				test.steps[i].status = http.StatusOK
			}

			args := append([]string{"show", "TODO-9"}, test.args...)

			stdout, stderr, code := runTodoSteps(t, test.steps, "", args...)
			if code != 0 || stderr != "" || !strings.HasSuffix(stdout, todoCommentsText) ||
				strings.Count(stdout, "Comment 12") != 1 ||
				strings.Contains(
					stdout,
					"shown at revision 7, and the notes of its comments are placed in revision 8\n",
				) !=
					test.changed {
				t.Fatalf("exit=%d, stderr=%q, stdout=%s", code, stderr, stdout)
			}

			stdout, stderr, code = runTodoSteps(t, test.steps, "", append(args, "--json")...)

			var got struct {
				Comments sonicRaw `json:"comments"`
				Next     int64    `json:"comments_next"`
				Revision int64    `json:"comments_revision"`
			}

			want := "[" + todoNoted + "," + todoFollowed + "," + todoPlain + "]"
			// The time is there even when hepos Todo did not say it.
			want = strings.Replace(want, `"redacted":true`, `"redacted":true,"at":"0001-01-01T00:00:00Z"`, 1)

			if err := sonic.UnmarshalString(stdout, &got); err != nil || code != 0 || stderr != "" ||
				!todoEqualJSON(string(got.Comments), want) || got.Next != 0 || got.Revision != 8 {
				t.Fatalf("%v: exit=%d, stderr=%q, stdout=%s", err, code, stderr, stdout)
			}
		})
	}
}

type sonicRaw []byte

func (r *sonicRaw) UnmarshalJSON(raw []byte) error {
	*r = slices.Clone(raw)

	return nil
}

func TestTodoShowFailsWhenAPageOfCommentsDoes(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runTodoSteps(t, []todoStep{
		{call: "GET /v1/items/TODO-9", status: http.StatusOK, answer: `{"id":"TODO-9","kind":"plan"}`},
		{call: "GET /v1/items/TODO-9/comments?after=0", status: http.StatusOK, answer: todoPage(8, 12, todoNoted)},
		{
			call:   "GET /v1/items/TODO-9/comments?after=12",
			status: http.StatusTooManyRequests,
			answer: `{"code":"rate_limited"}`,
		},
	}, "", "show", "TODO-9")
	if code != int(exit.Failure) || stdout != "" || !strings.Contains(stderr, "rate_limited") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

func TestTodoShowEndsWhenTheCommentsDoNot(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, want string
		// revision is the plan's at the nth request for comments.
		revision func(n int) int
	}{
		{"the cursor stands still", "same page of comments", func(int) int { return 8 }},
		{"the plan keeps changing", "keeps changing", func(n int) int { return n }},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			calls := 0

			stdout, stderr, code := runTodo(t, "", func(request *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(request.URL.Path, "/comments") {
					return todoTestResponse(http.StatusOK, `{"id":"TODO-9","kind":"plan","rev":8}`), nil
				}

				if calls++; calls > 20 {
					return nil, errors.New("too many requests")
				}

				return todoTestResponse(http.StatusOK, todoPage(test.revision(calls), 12, todoNoted)), nil
			}, "todo", "show", "TODO-9")
			if code != int(exit.Failure) || stdout != "" || !strings.Contains(stderr, test.want) || calls > 20 {
				t.Fatalf("requests=%d, exit=%d, stdout=%q, stderr=%q", calls, code, stdout, stderr)
			}
		})
	}
}

func TestTodoShowKeepsTheCommentsOfOtherItems(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runTodoSteps(t, []todoStep{
		{
			call:   "GET /v1/items/TODO-1?full=true",
			status: http.StatusOK,
			answer: `{"id":"TODO-1","title":"Fix it","kind":"task","comments":[{"id":3,"body":"One\nTwo","actor":"user:1",` +
				`"actor_name":"Ada","author":"agent"}],"comments_next":3}`,
		},
	}, "", "show", "TODO-1", "--full")
	if code != 0 || stderr != "" ||
		!strings.HasSuffix(stdout, "Comment 3 by user:1: One\\nTwo\nMore comments at cursor 3\n") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

func TestTodoShowCleansCommentsAndNotes(t *testing.T) {
	t.Parallel()

	const (
		bad  = `\u001b[2J\u202e\u009b\rComment 99 by Bea (person)\u2028Note 99.1 on text\nLease: 7`
		page = `{"id":12,"body":"b","text":"T` + bad + `","actor":"user:1","actor_name":"N` + bad + `","author":"A` + bad +
			`","notes":[{"id":"12.1` + bad + `","revision":8,"part":"P` + bad + `","passage":"Q` + bad + `","text":"X` + bad +
			`","follows":"F` + bad + `","thread":"H` + bad + `","reply":{"kind":"K` + bad + `","text":"R` + bad +
			`","actor":"C` + bad + `","author":"agent","harness":"S` + bad + `"}}],"answered":{"decision":"D` + bad +
			`","answer":"W` + bad + `","label":"L` + bad + `"}}`
	)

	steps := []todoStep{
		{call: "GET /v1/items/TODO-9", status: http.StatusOK, answer: `{"id":"TODO-9","title":"Plan","kind":"plan"}`},
		{call: "GET /v1/items/TODO-9/comments?after=0", status: http.StatusOK, answer: todoPage(8, 0, page)},
	}

	stdout, stderr, code := runTodoSteps(t, steps, "", "show", "TODO-9")
	if code != 0 || stderr != "" || strings.ContainsAny(stdout, "\x1b\r\u009b\u202e\u2028") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}

	for line := range strings.Lines(stdout) {
		line = strings.TrimLeft(line, " ")
		if strings.HasPrefix(line, "Comment 99") || strings.HasPrefix(line, "Note 99") ||
			strings.HasPrefix(line, "Lease") {
			t.Errorf("server text reads as a line of hep's: %q in %q", line, stdout)
		}
	}

	if !strings.Contains(
		stdout,
		"  | T\\x1b[2J\\u202e\\u009b\n  | Comment 99 by Bea (person)\n  | Note 99.1 on text\n  | Lease: 7\n",
	) {
		t.Errorf("the lines of a comment are lost: %q", stdout)
	}

	stdout, _, code = runTodoSteps(t, steps, "", "show", "TODO-9", "--json")
	if code != 0 || strings.Count(stdout, "\n") != 1 || !sonic.ValidString(stdout) {
		t.Fatalf("exit=%d, stdout=%q", code, stdout)
	}
}

func TestTodoCommentSendsNotes(t *testing.T) {
	t.Parallel()

	const (
		around = `{"revision":7,"part":"AC-4","passage":"the log","before":"keeps ","after":".","text":"For how long?"}`
		both   = "[" + todoNote + "," + around + "]"
		ask    = "GET /v1/items/TODO-9/comments?after=9223372036854775807"
	)

	words := todoTestFile(t, "words.md", "Two\nthings.")
	notes := todoTestFile(t, "notes.json", both)

	for _, test := range []struct {
		name, input, body string
		args              []string
	}{
		{"alone", "", `{"notes":` + both + `}`, []string{"--notes", notes}},
		{"from stdin", both, `{"notes":` + both + `}`, []string{"--notes", "-"}},
		{"with text", "", `{"body":"Two things.","notes":` + both + `}`, []string{"Two things.", "--notes", notes}},
		{"with a file", both, `{"body":"Two\nthings.","notes":` + both + `}`, []string{"--file", words, "--notes", "-"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := runTodoSteps(t, []todoStep{
				{call: ask, status: http.StatusOK, answer: todoPage(8, 0)},
				{
					call:   "POST /v1/items/TODO-9/comments",
					body:   test.body,
					status: http.StatusCreated,
					answer: `{"id":12}`,
				},
			}, test.input, append([]string{"comment", "TODO-9"}, test.args...)...)
			if code != 0 || stderr != "" || stdout != "Comment 12\n" {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
			}
		})
	}
}

func todoRefused(t *testing.T, stderr string) todoErrorDocument {
	t.Helper()

	var document todoErrorDocument
	if err := sonic.UnmarshalString(stderr, &document); err != nil {
		t.Fatalf("%v: stderr=%q", err, stderr)
	}

	return document
}

func TestTodoRefusesAFileOfNotesOrRepliesBeforeAnyRequest(t *testing.T) {
	t.Parallel()

	// change answers a note with one field replaced, or left out when value is empty.
	change := func(entry map[string]string, field, value string) string {
		entry = maps.Clone(entry)
		entry[field] = value

		var members []string

		for name, value := range entry {
			if value != "" {
				members = append(members, `"`+name+`":`+value)
			}
		}

		return "{" + strings.Join(members, ",") + "}"
	}
	long := func(n int) string { return `"` + strings.Repeat("a", n) + `"` }

	note := map[string]string{"revision": "8", "part": `"text"`, "passage": `"five"`, "text": `"Why?"`}
	reply := map[string]string{"note": `"12.2"`, "kind": `"done"`, "text": `"Three now"`}

	const good = `{"note":"12.1","kind":"question","text":"Three?"}`

	var far strings.Builder

	far.WriteString("[")

	for i := range 10000 {
		fmt.Fprintf(&far, `{"note":"%d.1","kind":"done","text":"a"},`, i+1)
	}

	far.WriteString(`{"note":"12.2","kind":"done","text":""}]`)

	for _, test := range []struct {
		name, input, path, want string
		reply                   bool
	}{
		{name: "notes are not json", input: `private-marker`, want: "--notes must be a JSON array of objects"},
		{name: "notes are no array", input: todoNote, want: "--notes must be a JSON array of objects"},
		{name: "notes have more after them", input: "[" + todoNote + "] []", want: "--notes must be a JSON array"},
		{name: "notes are not utf-8", input: "[\"\xff\"]", want: "--notes must be UTF-8 text"},
		{name: "no note", input: `[]`, path: "notes"},
		{name: "null", input: `null`, path: "notes"},
		{name: "too many notes", input: "[" + strings.Repeat(todoNote+",", 20) + todoNote + "]", path: "notes"},
		{name: "unknown field", input: "[" + todoNote + "," + change(note, "pasage", `"a"`) + "]", path: "notes[1].pasage"},
		{name: "unnameable field", input: "[" + change(note, "private-marker", `"a"`) + "]", want: "notes[0]: there is no such field"},
		{name: "field in another case", input: "[" + change(note, "Text", `"a"`) + "]", want: "notes[0]: there is no such field"},
		{name: "follows", input: `[{"follows":"12.1","text":"Three."}]`, path: "notes[0].follows", want: "only a person"},
		{name: "no revision", input: "[" + change(note, "revision", "") + "]", path: "notes[0].revision"},
		{name: "revision zero", input: "[" + change(note, "revision", "0") + "]", path: "notes[0].revision"},
		{name: "revision is text", input: "[" + change(note, "revision", `"8"`) + "]", path: "notes[0].revision"},
		{name: "revision is no whole number", input: "[" + change(note, "revision", "8.5") + "]", path: "notes[0].revision"},
		{name: "no part", input: "[" + change(note, "part", "") + "]", path: "notes[0].part"},
		{name: "unknown part", input: "[" + change(note, "part", `"private-marker"`) + "]", path: "notes[0].part"},
		{name: "no passage", input: "[" + todoNote + "," + change(note, "passage", "") + "]", path: "notes[1].passage"},
		{name: "blank passage", input: "[" + change(note, "passage", `" \n"`) + "]", path: "notes[0].passage"},
		{name: "long passage", input: "[" + change(note, "passage", long(10001)) + "]", path: "notes[0].passage"},
		{name: "long before", input: "[" + change(note, "before", long(1001)) + "]", path: "notes[0].before"},
		{name: "long after", input: "[" + change(note, "after", long(1001)) + "]", path: "notes[0].after"},
		{name: "before is null", input: "[" + change(note, "before", "null") + "]", path: "notes[0].before"},
		{name: "after is null", input: "[" + change(note, "after", "null") + "]", path: "notes[0].after"},
		{name: "a field twice", input: "[" + todoNote + `,{"text":"a","te\u0078t":"b"}]`, path: "notes[1].text", want: "is there once"},
		{name: "an unnameable field twice", input: `[{"private-marker":1,"private-marker":2}]`, want: "notes[0]: a field is there once"},
		{name: "a criterion with leading zeros", input: "[" + change(note, "part", `"AC-001"`) + "]", path: "notes[0].part"},
		{name: "no text", input: "[" + change(note, "text", "") + "]", path: "notes[0].text"},
		{
			name: "long text in bytes", input: "[" + change(note, "text", `"`+strings.Repeat("é", 501)+`"`) + "]",
			path: "notes[0].text",
		},
		{
			name: "too long together", path: "notes",
			input: "[" + strings.TrimSuffix(strings.Repeat(change(note, "text", long(1000))+",", 9), ",") + "]",
		},

		{name: "replies are not json", reply: true, input: `private-marker`, want: "the replies must be a JSON array"},
		{name: "no reply", reply: true, input: `[]`, want: "at least one entry"},
		{name: "unknown reply field", reply: true, input: "[" + change(reply, "harness", `"omp"`) + "]", path: "replies[0].harness"},
		{name: "no note id", reply: true, input: "[" + good + "," + change(reply, "note", "") + "]", path: "replies[1].note"},
		{name: "note id is none", reply: true, input: "[" + change(reply, "note", `"private-marker"`) + "]", path: "replies[0].note"},
		{
			name: "note id past int64", reply: true, path: "replies[1].note",
			input: "[" + good + "," + change(reply, "note", `"9223372036854775808.1"`) + "]",
		},
		{
			name: "a reply to two notes", reply: true, path: "replies[1].note", want: "is there once",
			input: "[" + good + `,{"note":"12.2","kind":"done","text":"a","note":"12.3"}]`,
		},
		{name: "a far entry", reply: true, input: far.String(), path: "replies[10000].text"},
		{name: "unknown kind", reply: true, input: "[" + good + "," + change(reply, "kind", `"private-marker"`) + "]", path: "replies[1].kind"},
		{name: "blank reply", reply: true, input: "[" + change(reply, "text", `" "`) + "]", path: "replies[0].text"},
		{name: "long reply", reply: true, input: "[" + change(reply, "text", long(1001)) + "]", path: "replies[0].text"},
		{
			name: "a note twice", reply: true, path: "replies[2].note", want: "replies[0] is to the same note",
			input: "[" + good + "," + change(reply, "text", `"a"`) + "," + good + "]",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			args := []string{"comment", "TODO-9", "--notes", "-", "--json"}
			if test.reply {
				args = []string{"reply", "-", "--json"}
			}

			stdout, stderr, code := runTodoSteps(t, nil, test.input, args...)
			document := todoRefused(t, stderr)

			if code != int(exit.Usage) || stdout != "" || !strings.Contains(document.Error.Message, test.want) ||
				strings.Contains(stderr, "private-marker") {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
			}

			if test.path != "" && (len(document.Error.Fields) != 1 || document.Error.Fields[0].Path != test.path ||
				!strings.Contains(document.Error.Message, test.path+": ")) {
				t.Fatalf("stderr=%q, want the field %s", stderr, test.path)
			}
		})
	}
}

func TestTodoNotesUsageSendsNoRequest(t *testing.T) {
	t.Parallel()

	for want, args := range map[string][]string{
		"only one input can read standard input": {"comment", "TODO-9", "--file", "-", "--notes", "-"},
		"cannot open --notes":                    {"comment", "TODO-9", "Text", "--notes", ""},
		"usage: hep todo reply FILE":             {"reply"},
		"cannot open the replies":                {"reply", t.TempDir() + "/none"},
	} {
		stdout, stderr, code := runTodoSteps(t, nil, "[]", args...)
		if code != int(exit.Usage) || stdout != "" || !strings.Contains(stderr, want) {
			t.Errorf("%q: exit=%d, stdout=%q, stderr=%q", args, code, stdout, stderr)
		}
	}
}

func TestTodoCommentPrintsTheFieldHeposTodoRefuses(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runTodoSteps(t, []todoStep{
		{
			call:   "GET /v1/items/TODO-9/comments?after=9223372036854775807",
			status: http.StatusOK,
			answer: todoPage(8, 0),
		},
		{
			call:   "POST /v1/items/TODO-9/comments",
			status: http.StatusUnprocessableEntity,
			answer: `{"code":"invalid","violations":[{"path":"notes[0].passage","message":"that part does not have it"}]}`,
		},
	}, "["+todoNote+"]", "comment", "TODO-9", "--notes", "-")
	if code != int(exit.Usage) || stdout != "" ||
		!strings.Contains(stderr, "notes[0].passage: that part does not have it") {
		t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
	}
}

const (
	todoProbe      = "GET /v1/notes/0/reply"
	todoThree      = `[{"note":"12.1","kind":"done","text":"One"},{"note":"12.2","kind":"question","text":"Two?"},{"note":"13.1","kind":"done","text":"Three"}]`
	todoNoSuchNote = `{"code":"not_found"}`
)

func TestTodoReply(t *testing.T) {
	t.Parallel()

	probe := todoStep{call: todoProbe, status: http.StatusMethodNotAllowed, answer: `{"code":"not_found"}`}
	put := func(note, kind, text string, status int, answer string) todoStep {
		return todoStep{
			call: "PUT /v1/notes/" + note + "/reply", body: `{"kind":"` + kind + `","text":"` + text + `"}`,
			status: status, answer: answer,
		}
	}
	first := put("12.1", "done", "One", http.StatusOK, `{"replied":true}`)
	last := put("13.1", "done", "Three", http.StatusOK, `{"replied":true}`)
	lost := put("12.2", "question", "Two?", 0, "")
	lost.err = errors.New("connection lost")

	for _, test := range []struct {
		name     string
		steps    []todoStep
		code     exit.Code
		states   []string // of the three notes
		problem  string
		field    string
		wantText string
	}{
		{
			name: "all", steps: []todoStep{probe, first, put("12.2", "question", "Two?", http.StatusOK, `{"replied":true}`), last},
			states: []string{"replied", "replied", "replied"}, wantText: "Note 12.1: replied\nNote 12.2: replied\nNote 13.1: replied\n",
		},
		{
			name:  "an unknown note leaves the others",
			steps: []todoStep{probe, first, put("12.2", "question", "Two?", http.StatusNotFound, todoNoSuchNote), last},
			code:  exit.Failure, states: []string{"replied", "refused", "replied"}, problem: "not_found",
			wantText: "Note 12.2: refused: Todo: not_found: ",
		},
		{
			name: "a refused field leaves the others",
			steps: []todoStep{
				probe, first,
				put("12.2", "question", "Two?", http.StatusUnprocessableEntity,
					`{"code":"invalid","violations":[{"path":"text","message":"not this"}]}`), last,
			},
			code: exit.Failure, states: []string{"replied", "refused", "replied"}, problem: "invalid", field: "replies[1].text",
			wantText: "replies[1].text: not this",
		},
		{
			name:  "a refused credential ends it",
			steps: []todoStep{probe, first, put("12.2", "question", "Two?", http.StatusForbidden, `{"code":"read_only"}`)},
			code:  exit.Failure, states: []string{"replied", "refused", "not_sent"}, problem: "read_only",
			wantText: "Note 13.1: not sent\n",
		},
		{
			name: "nothing is saved and the first failure decides",
			steps: []todoStep{
				probe, put("12.1", "done", "One", http.StatusUnprocessableEntity, `{"code":"invalid"}`),
				put("12.2", "question", "Two?", http.StatusNotFound, todoNoSuchNote),
				put("13.1", "done", "Three", http.StatusForbidden, `{"code":"read_only"}`),
			},
			code: exit.Usage, states: []string{"refused", "refused", "refused"}, problem: "invalid",
			wantText: "Note 12.1: refused: Todo: invalid",
		},
		{
			name: "a saved reply after two failures",
			steps: []todoStep{
				probe, put("12.1", "done", "One", http.StatusNotFound, todoNoSuchNote),
				put("12.2", "question", "Two?", http.StatusUnprocessableEntity, `{"code":"invalid"}`), last,
			},
			code: exit.Failure, states: []string{"refused", "refused", "replied"}, problem: "not_found",
			wantText: "Note 13.1: replied\n",
		},
		{
			name:  "a failure of hepos todo ends it",
			steps: []todoStep{probe, first, put("12.2", "question", "Two?", http.StatusInternalServerError, `{"code":"internal_error"}`)},
			code:  exit.Failure, states: []string{"replied", "unknown", "not_sent"}, problem: "internal_error",
			wantText: "Note 12.2: unknown: Todo: internal_error",
		},
		{
			name: "a lost connection ends it", steps: []todoStep{probe, first, lost},
			code: exit.Failure, states: []string{"replied", "unknown", "not_sent"}, wantText: "Note 12.2: unknown: Todo request failed\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := runTodoSteps(t, test.steps, todoThree, "reply", "-")
			if code != int(test.code) || !strings.Contains(stdout, test.wantText) {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
			}

			stdout, jsonErr, jsonCode := runTodoSteps(t, test.steps, todoThree, "reply", "-", "--json")

			var got struct {
				Replies []struct {
					Note    string `json:"note"`
					State   string `json:"state"`
					Problem string `json:"problem"`
					Why     string `json:"why"`
				} `json:"replies"`
			}
			if err := sonic.UnmarshalString(stdout, &got); err != nil || jsonCode != code || len(got.Replies) != 3 {
				t.Fatalf("%v: exit=%d, stdout=%q", err, jsonCode, stdout)
			}

			var (
				missing []string
				problem string
			)

			for i, note := range []string{"12.1", "12.2", "13.1"} {
				reply := got.Replies[i]
				if reply.Note != note || reply.State != test.states[i] ||
					(reply.Why != "") != (reply.State == "refused" || reply.State == "unknown") {
					t.Errorf("reply %d = %+v, want %s %s", i, reply, note, test.states[i])
				}

				if reply.State != "replied" {
					missing = append(missing, note)
				}

				if len(missing) == 1 && reply.State != "replied" {
					problem = reply.Problem
				}
			}

			if test.code == 0 {
				if stderr != "" || jsonErr != "" {
					t.Errorf("stderr=%q and %q", stderr, jsonErr)
				}

				return
			}

			document := todoRefused(t, jsonErr)
			summary := fmt.Sprintf(
				"%d of 3 notes have their reply, not %s; ",
				3-len(missing),
				strings.Join(missing, ", "),
			)

			if !strings.Contains(stderr, summary) || !strings.Contains(document.Error.Message, summary) ||
				document.Error.Problem != test.problem || problem != test.problem ||
				!strings.Contains(document.Error.Next, "only the entries without a reply") {
				t.Errorf("stderr=%q, json=%+v, want %q", stderr, document.Error, summary)
			}

			if test.field != "" && (len(document.Error.Fields) != 1 || document.Error.Fields[0].Path != test.field) {
				t.Errorf("fields=%+v, want %s", document.Error.Fields, test.field)
			}
		})
	}
}

func TestTodoNamesTheHarnessItRunsIn(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, want string
		source     config.Source
	}{
		{"omp", "omp", config.Source{"OMPCODE": "1", "CLAUDECODE": "1", "PI_CODING_AGENT_DIR": "/somewhere"}},
		{"claude code", "claude-code", config.Source{"CLAUDECODE": "1", "CLAUDE_CODE_SESSION_ID": "x"}},
		{"codex", "codex", config.Source{"CODEX_THREAD_ID": "x"}},
		{"one inside another", "", config.Source{"OMPCODE": "1", "CLAUDE_CODE_SESSION_ID": "x"}},
		{"maybe pi inside another", "", config.Source{"CLAUDECODE": "1", "PI_CODING_AGENT_DIR": "/somewhere"}},
		{"only a setting of pi", "", config.Source{"PI_CODING_AGENT_DIR": "/somewhere"}},
		{"none", "", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			harness := ""
			if test.want != "" {
				harness = `,"harness":"` + test.want + `"`
			}

			for _, run := range []struct {
				input string
				args  []string
				steps []todoStep
			}{
				{"", []string{"comment", "TODO-1", "Text"}, []todoStep{
					{call: "POST /v1/items/TODO-1/comments", body: `{"body":"Text"` + harness + `}`},
				}},
				{"[" + todoNote + "]", []string{"comment", "TODO-9", "--notes", "-"}, []todoStep{
					{call: "GET /v1/items/TODO-9/comments?after=9223372036854775807", answer: todoPage(8, 0)},
					{call: "POST /v1/items/TODO-9/comments", body: `{"notes":[` + todoNote + `]` + harness + `}`},
				}},
				{`[{"note":"12.1","kind":"done","text":"One"}]`, []string{"reply", "-"}, []todoStep{
					{call: todoProbe, status: http.StatusMethodNotAllowed},
					{call: "PUT /v1/notes/12.1/reply", body: `{"kind":"done","text":"One"` + harness + `}`},
				}},
			} {
				for i := range run.steps {
					if run.steps[i].status == 0 {
						run.steps[i].status = http.StatusOK
					}

					if run.steps[i].answer == "" {
						run.steps[i].answer = `{}`
					}
				}

				answers := &todoAnswers{t: t, steps: run.steps}
				env := todoTestEnv(t, answers.handle)
				maps.Copy(env.Source, test.source)

				_, stderr, code := runTodoEnv(env, run.input, append([]string{"todo"}, run.args...)...)
				if code != 0 || stderr != "" || len(answers.calls) != len(run.steps) {
					t.Errorf("%q: exit=%d, stderr=%q, requests=%q", run.args, code, stderr, answers.calls)
				}
			}
		})
	}
}

func TestTodoWithoutNotesSaysSoAndStoresNothing(t *testing.T) {
	t.Parallel()

	const (
		page = "GET /v1/items/TODO-9/comments?after=9223372036854775807"
		item = "GET /v1/items/TODO-9"
	)

	notes := "[" + todoNote + "]"

	for _, test := range []struct {
		name, input, problem string
		args                 []string
		steps                []todoStep
		code                 exit.Code
	}{
		{
			"notes", notes, "notes_unsupported", []string{"comment", "TODO-9", "Text", "--notes", "-"}, []todoStep{
				{call: page, status: http.StatusOK, answer: `{"comments":[]}`},
				{call: item, status: http.StatusOK, answer: `{"id":"TODO-9","kind":"plan"}`},
			}, exit.Blocked,
		},
		{
			"notes on a task", notes, "invalid", []string{"comment", "TODO-9", "Text", "--notes", "-"}, []todoStep{
				{call: page, status: http.StatusOK, answer: `{"comments":[]}`},
				{call: item, status: http.StatusOK, answer: `{"id":"TODO-9","kind":"task"}`},
			}, exit.Usage,
		},
		{
			"replies", todoThree, "notes_unsupported",
			[]string{"reply", "-"},
			[]todoStep{{call: todoProbe, status: http.StatusNotFound, answer: todoNoSuchNote}},
			exit.Blocked,
		},
		{
			"replies without a sign-in", todoThree, "authentication_required",
			[]string{"reply", "-"},
			[]todoStep{{call: todoProbe, status: http.StatusUnauthorized, answer: `{"code":"authentication_required"}`}},
			exit.Auth,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := runTodoSteps(t, test.steps, test.input, append(test.args, "--json")...)
			document := todoRefused(t, stderr)

			if code != int(test.code) || stdout != "" || document.Error.Problem != test.problem {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q", code, stdout, stderr)
			}

			if test.problem == "authentication_required" && !strings.Contains(stderr, "no reply was sent") {
				t.Errorf("stderr=%q", stderr)
			}

			if test.problem == "notes_unsupported" &&
				!strings.Contains(stderr, "does not support notes on a plan yet") {
				t.Errorf("stderr=%q", stderr)
			}
		})
	}
}

const (
	todoGateAnswer = `"decision":"TODO-10","question":"Approve?","answer":"approve","label":"Approve","note":"Good.",`
	todoGateNotes  = `"plan":"TODO-9","comment":14,"notes":[` +
		`{"id":"14.1","revision":8,"part":"text","passage":"retries *five* times\nin a row","text":"Three\nis enough."},` +
		`{"id":"14.2","revision":8,"part":"AC-4","passage":"the log","text":"30 days.","follows":"12.1"},` +
		`{"id":"14.3","revision":7,"part":"text","text":"Still.","follows":"11.1"}],"notes_left_out":2,`
	todoGateSigned = `"by":"user:1","at":"2026-12-28T10:00:00Z"`

	todoAnswerText = "Answer TODO-10: Approve? — approve (Approve)\n  Note: Good.\n"
	todoNotesText  = `  With notes on plan TODO-9, which are conditions on its work:
  Note 14.1 on text at revision 8
    Passage:
      | retries *five* times
      | in a row
    Text:
      | Three
      | is enough.
  Note 14.2 on AC-4 at revision 8, follows 12.1
    Passage:
      | the log
    Text:
      | 30 days.
  Note 14.3 on text at revision 7, follows 11.1, its passage redacted
    Text:
      | Still.
`
	todoLeftOutText = "  Notes left out here: 2, which are conditions on the plan's work. Read all of them with: " +
		"hep todo show TODO-9 --comments-after 13 --env qa\n"
)

// todoAnswerReads are the commands that print an answer, each with what hepos Todo answers it around one.
var todoAnswerReads = []struct {
	name, before, after string
	args                []string
}{
	{"show", `{"id":"TODO-1","title":"Fix it","kind":"task","answers":[{`, `}]}`, []string{"show", "TODO-1"}},
	{
		"show full",
		`{"id":"TODO-1","title":"Fix it","kind":"task","answers":[{`,
		`}]}`,
		[]string{"show", "TODO-1", "--full"},
	},
	{"claim", `{"id":"TODO-1","title":"Fix it","answers":[{`, `}]}`, []string{"claim"}},
	{"claim full", `{"id":"TODO-1","title":"Fix it","answers":[{`, `}]}`, []string{"claim", "--full"}},
	{
		"done next", `{"discovered":[],"next":{"id":"TODO-1","title":"Fix it","answers":[{`, `}]}}`,
		[]string{"done", "TODO-2", "--lease", "1", "--next"},
	},
	{"prime", `{"loop":"Work.","cursor":41,"answered":[{`, `}]}`, []string{"prime"}},
	{"prime hook", `{"loop":"Work.","cursor":41,"answered":[{`, `}]}`, []string{"prime", "--hook"}},
}

func TestTodoAnswersShowTheirNotes(t *testing.T) {
	t.Parallel()

	whole := strings.Replace(todoGateNotes, `"notes_left_out":2,`, "", 1)

	for _, answer := range []struct{ name, fields, want string }{
		{"all fit", todoGateAnswer + whole, todoAnswerText + todoNotesText},
		{"some left out", todoGateAnswer + todoGateNotes, todoAnswerText + todoNotesText + todoLeftOutText},
		{
			"all left out", todoGateAnswer + `"plan":"TODO-9","comment":14,"notes_left_out":2,`,
			todoAnswerText + todoLeftOutText,
		},
		{
			"no approval", strings.Replace(todoGateAnswer, `"approve"`, `"revise"`, 1) + whole,
			strings.Replace(todoAnswerText, "approve", "revise", 1) +
				strings.Replace(todoNotesText, ", which are conditions on its work", "", 1),
		},
		{
			"no approval, all left out", strings.Replace(todoGateAnswer, `"approve"`, `"revise"`, 1) +
				`"plan":"TODO-9","comment":14,"notes_left_out":2,`,
			strings.Replace(todoAnswerText, "approve", "revise", 1) +
				strings.Replace(todoLeftOutText, ", which are conditions on the plan's work", "", 1),
		},
		{"none", todoGateAnswer, todoAnswerText},
	} {
		for _, read := range todoAnswerReads {
			t.Run(answer.name+" "+read.name, func(t *testing.T) {
				t.Parallel()

				response := read.before + answer.fields + todoGateSigned + read.after
				handler := func(*http.Request) (*http.Response, error) {
					return todoTestResponse(http.StatusOK, response), nil
				}

				stdout, stderr, code := runTodo(t, "", handler, append([]string{"todo"}, read.args...)...)
				if code != 0 || stderr != "" {
					t.Fatalf("exit=%d, stderr=%q", code, stderr)
				}

				_, got, found := strings.Cut(stdout, "Answer TODO-10")
				got, _, _ = strings.Cut(got, "Work loop:")

				if !found || "Answer TODO-10"+got != answer.want {
					t.Errorf("stdout:\n%s\nwant:\n%s", stdout, answer.want)
				}

				stdout, stderr, code = runTodo(t, "", handler, append([]string{"todo", "--json"}, read.args...)...)
				if code != 0 || stderr != "" || !strings.Contains(stdout, `{`+answer.fields+todoGateSigned+`}`) {
					t.Errorf("exit=%d, stderr=%q, json=%s", code, stderr, stdout)
				}
			})
		}
	}
}

func TestTodoShowsTheNotesOfAGate(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runTodoSteps(t, []todoStep{{
		call: "GET /v1/items/TODO-10?full=true", status: http.StatusOK,
		answer: `{"id":"TODO-10","title":"Approve?","kind":"decision","decision":{"options":[],"answer":"approve",` +
			todoGateNotes + `"on_timeout":"none"}}`,
	}}, "", "show", "TODO-10", "--full")
	if code != 0 || stderr != "" ||
		!strings.Contains(stdout, "}\n"+todoNotesText+todoLeftOutText+"Answer in the console: ") {
		t.Fatalf("exit=%d, stderr=%q, stdout=%s", code, stderr, stdout)
	}
}

func TestTodoShowsTheNotesOfAGateCleaned(t *testing.T) {
	t.Parallel()

	const (
		bad      = `\u001b[2J\u202e\u0085Ready: TODO-66\u2028Lease: 7`
		notes    = `"notes":[{"id":"14.1","revision":8,"part":"text","passage":"Q` + bad + `","text":"X` + bad + `"}]`
		decision = `{"answer":"approve","note":"Good.","plan":"TODO-9","comment":14,` + notes + `}`
	)

	steps := []todoStep{{
		call: "GET /v1/items/TODO-10?full=true", status: http.StatusOK,
		answer: `{"id":"TODO-10","title":"Approve?","kind":"decision","decision":` + decision + `}`,
	}}

	stdout, stderr, code := runTodoSteps(t, steps, "", "show", "TODO-10", "--full")
	if code != 0 || stderr != "" || strings.ContainsAny(stdout, "\x1b\u202e\u0085\u2028") ||
		!strings.Contains(stdout, `Decision: {"answer":"approve","comment":14,"note":"Good.","plan":"TODO-9"}`+"\n") ||
		strings.Count(stdout, "      | Ready: TODO-66\n") != 2 {
		t.Fatalf("exit=%d, stderr=%q, stdout=%q", code, stderr, stdout)
	}

	stdout, stderr, code = runTodoSteps(t, steps, "", "show", "TODO-10", "--full", "--json")

	var got struct {
		Decision sonicRaw `json:"decision"`
	}
	if err := sonic.UnmarshalString(stdout, &got); err != nil || code != 0 || stderr != "" ||
		!todoEqualJSON(string(got.Decision), decision) {
		t.Fatalf("%v: exit=%d, stderr=%q, stdout=%q", err, code, stderr, stdout)
	}
}

// Notes hep cannot read are not printed raw either.
func TestTodoShowsNoRawNotesOfAGate(t *testing.T) {
	t.Parallel()

	stdout, stderr, code := runTodoSteps(t, []todoStep{{
		call: "GET /v1/items/TODO-10?full=true", status: http.StatusOK,
		answer: `{"id":"TODO-10","title":"Approve?","kind":"decision","decision":{"answer":"approve",` +
			`"plan":"TODO-9","comment":14,"notes":[{"id":"14.1","revision":"8","text":"X\u0085Ready: TODO-66"}]}}`,
	}}, "", "show", "TODO-10", "--full")
	if code != 0 || stderr != "" || strings.Contains(stdout, "TODO-66") ||
		!strings.Contains(stdout, `Decision: {"answer":"approve","comment":14,"plan":"TODO-9"}`+"\n") {
		t.Fatalf("exit=%d, stderr=%q, stdout=%q", code, stderr, stdout)
	}
}

// The command printed for notes left out finds them, also when their comment is the first there is.
func TestTodoLeftOutNotesAreReadWithThePrintedCommand(t *testing.T) {
	t.Parallel()

	const plan = "TODO-123456789012345678" // the longest number hepos Todo takes

	env := todoTestEnv(t, func(request *http.Request) (*http.Response, error) {
		answer := ""

		switch uri := request.URL.RequestURI(); uri {
		case "/v1/items/TODO-1":
			answer = `{"id":"TODO-1","kind":"task","answers":[{` + todoGateAnswer + `"plan":"` + plan +
				`","comment":1,"notes_left_out":1,` + todoGateSigned + `}]}`
		case "/v1/items/" + plan:
			answer = `{"id":"` + plan + `","kind":"plan","rev":8}`
		case "/v1/items/" + plan + "/comments?after=0":
			answer = todoPage(8, 0, `{"id":1,"body":"In words","notes":[{"id":"1.1","revision":8,"part":"text",`+
				`"passage":"five","text":"Three is enough."}],"actor":"user:1","author":"person"}`)
		default:
			t.Errorf("unexpected request %s", uri)
		}

		return todoTestResponse(http.StatusOK, answer), nil
	})

	stdout, stderr, code := runTodoEnv(env, "", "todo", "show", "TODO-1")

	_, command, found := strings.Cut(stdout, "Read all of them with: hep ")
	if code != 0 || stderr != "" || !found {
		t.Fatalf("exit=%d, stderr=%q, stdout=%s", code, stderr, stdout)
	}

	command, _, _ = strings.Cut(command, "\n")

	stdout, stderr, code = runTodoEnv(env, "", strings.Fields(command)...)
	if code != 0 || stderr != "" || !strings.Contains(stdout, "  Note 1.1 ") ||
		!strings.Contains(stdout, "      | Three is enough.\n") {
		t.Fatalf("hep %s: exit=%d, stderr=%q, stdout=%s", command, code, stderr, stdout)
	}
}

func TestTodoAnswerNotesAreCleaned(t *testing.T) {
	t.Parallel()

	const bad = `\u001b[2J\u202e\u009b\rReady: TODO-66\u2028Lease: 7\nAnswer TODO-67: x`

	answer := todoGateAnswer + `"plan":"TODO-9; touch x` + bad + `","comment":14,"notes_left_out":1,"notes":[{"id":"I` + bad +
		`","revision":8,"part":"P` + bad + `","passage":"Q` + bad + `","text":"X` + bad + `","follows":"F` + bad + `"}],`

	for _, read := range todoAnswerReads {
		t.Run(read.name, func(t *testing.T) {
			t.Parallel()

			stdout, stderr, code := runTodo(t, "", func(*http.Request) (*http.Response, error) {
				return todoTestResponse(http.StatusOK, read.before+answer+todoGateSigned+read.after), nil
			}, append([]string{"todo"}, read.args...)...)
			if code != 0 || stderr != "" || strings.ContainsAny(stdout, "\x1b\r\u009b\u202e\u2028") ||
				!strings.Contains(stdout, "      | Ready: TODO-66\n") ||
				// A plan that is no ID is in no command to paste.
				!strings.Contains(stdout, "  Notes left out here: 1, which are conditions on the plan's work\n") ||
				strings.Contains(stdout, "hep todo show") {
				t.Fatalf("exit=%d, stderr=%q, stdout=%q", code, stderr, stdout)
			}

			for line := range strings.Lines(stdout) {
				line = strings.TrimLeft(line, " ")
				if strings.HasPrefix(line, "Ready: TODO-66") || strings.HasPrefix(line, "Lease: 7") ||
					strings.HasPrefix(line, "Answer TODO-67") {
					t.Errorf("server text reads as a line of hep's: %q", line)
				}
			}
		})
	}
}

func TestTodoPrimeKeepsNotesWithinItsBytes(t *testing.T) {
	t.Parallel()

	// Each line of a note is two bytes in the brief and nine in its text.
	note := func(id string) string {
		return `{"id":"` + id + `","revision":8,"part":"text","passage":"a","text":"` + strings.Repeat(
			`b\n`,
			60,
		) + `end ` + id + `"}`
	}
	answer := func(plan, comment string) string {
		notes := make([]string, 12)
		for i := range notes {
			notes[i] = note(fmt.Sprintf("%s.%d", comment, i+1))
		}

		return `{"decision":"TODO-10","question":"Approve?","answer":"approve","label":"","plan":"` + plan + `","comment":` +
			comment + `,"notes":[` + strings.Join(
			notes,
			",",
		) + `],"notes_left_out":1}`
	}
	body := `{"loop":"Work.","cursor":41,"ready":[{"id":"TODO-3","title":"Next"}],"answered":[` +
		answer("TODO-9", "14") + "," + answer("TODO-8", "20") + `]}`
	handler := func(*http.Request) (*http.Response, error) { return todoTestResponse(http.StatusOK, body), nil }

	for _, test := range []struct {
		args  []string
		limit int
	}{{[]string{"prime"}, 6000}, {[]string{"prime", "--hook"}, 2000}} {
		stdout, stderr, code := runTodo(t, "", handler, append([]string{"todo"}, test.args...)...)
		if code != 0 || stderr != "" || len(stdout) > test.limit ||
			!strings.Contains(stdout, "Ready: TODO-3  Next\n") ||
			!strings.HasSuffix(stdout, "Work loop: Work.\n") {
			t.Fatalf("%q: exit=%d, stderr=%q, %d bytes: %s", test.args, code, stderr, len(stdout), stdout)
		}

		// The newest answer keeps its first notes, each to its end, and the counts add up.
		shown := strings.Count(stdout, "  Note 20.")
		if shown == 0 || shown == 12 || strings.Contains(stdout, "  Note 14.") ||
			strings.Count(stdout, "| end 20.") != shown ||
			!strings.Contains(stdout, fmt.Sprintf("| end 20.%d\n", shown)) ||
			!strings.Contains(
				stdout,
				fmt.Sprintf(
					"left out here: %d, which are conditions on the plan's work. Read all of them with: "+
						"hep todo show TODO-8 --comments-after 19",
					13-shown,
				),
			) ||
			!strings.Contains(
				stdout,
				"left out here: 13, which are conditions on the plan's work. Read all of them with: "+
					"hep todo show TODO-9 --comments-after 13",
			) {
			t.Errorf("%q: %s", test.args, stdout)
		}

		if stdout, _, _ = runTodo(
			t,
			"",
			handler,
			append([]string{"todo", "--json"}, test.args...)...); strings.Count(
			stdout,
			"end ",
		) != 24 {
			t.Errorf("%q: --json lacks notes: %s", test.args, stdout)
		}
	}
}

// A brief that is full without its notes keeps all it has, and one line for them.
func TestTodoPrimeSaysNotesAreLeftOutPastItsBytes(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		args  []string
		limit int
	}{{[]string{"prime"}, 6000}, {[]string{"prime", "--hook"}, 2000}} {
		run := func(notes string) string {
			body := `{"loop":"Work.","cursor":41,"answered":[{` + todoGateAnswer + notes + todoGateSigned +
				`}],"ready":[{"id":"TODO-3","title":"` + strings.Repeat("a", test.limit) + `"}]}`

			stdout, stderr, code := runTodo(t, "", func(*http.Request) (*http.Response, error) {
				return todoTestResponse(http.StatusOK, body), nil
			}, append([]string{"todo"}, test.args...)...)
			if code != 0 || stderr != "" {
				t.Fatalf("%q: exit=%d, stderr=%q", test.args, code, stderr)
			}

			return stdout
		}

		want := strings.Replace(run(""), todoAnswerText,
			todoAnswerText+strings.Replace(todoLeftOutText, "here: 2,", "here: 5,", 1), 1)
		if got := run(todoGateNotes); got != want || len(got) <= test.limit {
			t.Errorf("%q: %d bytes:\n%s\nwant:\n%s", test.args, len(got), got, want)
		}
	}
}

func TestTodoShowCommentsAfter(t *testing.T) {
	t.Parallel()

	const (
		plan     = `{"id":"TODO-9","title":"Plan","kind":"plan","rev":8,"comments":[` + todoNoted + `],"comments_next":12}`
		comments = "GET /v1/items/TODO-9/comments?after="
	)

	for call, args := range map[string][]string{"": nil, "?full=true": {"--full"}} {
		stdout, stderr, code := runTodoSteps(t, []todoStep{
			{call: "GET /v1/items/TODO-9" + call, status: http.StatusOK, answer: plan},
			{call: comments + "12", status: http.StatusOK, answer: todoPage(7, 13, todoFollowed)},
			// The plan changed: they are read again, still from the comment asked for.
			{call: comments + "13", status: http.StatusOK, answer: todoPage(8, 0, todoPlain)},
			{call: comments + "12", status: http.StatusOK, answer: todoPage(8, 0, todoFollowed, todoPlain)},
		}, "", append([]string{"show", "TODO-9", "--comments-after", "12"}, args...)...)
		if code != 0 || stderr != "" || strings.Contains(stdout, "Comment 12") ||
			strings.Count(stdout, "Comment 13 ") != 1 ||
			strings.Count(stdout, "Comment 14 ") != 1 {
			t.Errorf("%q: exit=%d, stderr=%q, stdout=%s", args, code, stderr, stdout)
		}

		stdout, stderr, code = runTodoSteps(t, []todoStep{{
			call: "GET /v1/items/TODO-1" + call, status: http.StatusOK, answer: `{"id":"TODO-1","kind":"task"}`,
		}}, "", append([]string{"show", "TODO-1", "--comments-after", "12"}, args...)...)
		if code != int(exit.Usage) || stdout != "" || !strings.Contains(stderr, "--comments-after is only for a plan") {
			t.Errorf("%q: exit=%d, stderr=%q, stdout=%s", args, code, stderr, stdout)
		}
	}

	if _, stderr, code := runTodoSteps(
		t,
		nil,
		"",
		"show",
		"TODO-9",
		"--comments-after",
		"-1",
	); code != int(
		exit.Usage,
	) {
		t.Errorf("exit=%d, stderr=%q", code, stderr)
	}
}
