package cli_test

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/history"
)

// Regression: a person's no at a terminal deletes anyway.
func TestHistoryNoDeletesNothing(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))
	c.setup()

	for _, args := range [][]string{{"off"}, {"forget", "--session", "s1"}, {"forget", "--project", "/src/shop"}} {
		for _, answer := range []string{"n\n", "\n"} {
			stdout, stderr, code := c.run(answer, args...)
			if code != 0 || stdout != "" || !strings.Contains(stderr, "cancelled; nothing was changed") {
				t.Errorf("history %v answered %q = %q, %q, %d; want it cancelled", args, answer, stdout, stderr, code)
			}
		}
	}

	if s := c.status(); s.Person != 1 || len(s.Excluded.Projects)+len(s.Excluded.Sessions) != 0 ||
		len(c.search("ledger").Hits) != 1 {
		t.Fatalf("after three times no = %+v", s)
	}

	if _, _, code := c.run("y\n", "forget", "--session", "s1"); code != 0 || c.status().Person != 0 {
		t.Fatalf("a yes ended in %d and left %d messages", code, c.status().Person)
	}
}

// Regression: the text an agent reads calls something evidence that is not the
// person's words, mixes up what came before and after, or keeps quiet about what is
// missing or left.
func TestHistoryTextSaysWhoAndWhat(t *testing.T) {
	c := newChat(t)
	c.transcript(
		"s1",
		header("s1", "/src/shop"),
		person("a1", "First, plan the kumquat"),
		answered("a2", "Shall we store the kumquat in one place?"),
		entry(
			"a3",
			`"message":{"role":"user","content":[],"richText":["Yes, one kumquat place",{"type":"paste","content":"LOG kumquat 42"}],`+
				`"attribution":"user"}`,
		),
	)
	c.setup()

	list, _, _ := c.run("", "search", "kumquat")
	for _, line := range []string{
		`(?m)^\d+  [\d-]+ [\d:]+  shop  person  First, plan the kumquat$`,
		`(?m)^\d+  [\d-]+ [\d:]+  shop  assistant  Shall we store the kumquat in one place\?$`,
	} {
		if !regexp.MustCompile(line).MatchString(list) {
			t.Errorf("the list has no line %s:\n%s", line, list)
		}
	}

	pasted, _, _ := c.run("", "search", "LOG 42")
	if !regexp.MustCompile(`(?m)^\d+  [\d-]+ [\d:]+  shop  person \(pasted\)  LOG kumquat 42$`).MatchString(pasted) {
		t.Errorf("the list does not mark a paste:\n%s", pasted)
	}

	stdout, _, _ := c.run("", "show", c.number("store place", "a2"))
	if !regexp.MustCompile(`(?s)In reply to the person \(\d+, [^)]*\):\n  \| First, plan the kumquat\n` +
		`The assistant:\n  \| Shall we.*\nFollowed by the person \(\d+, [^)]*\):\n  \| Yes, one kumquat place\[pasted text\]\n$`).
		MatchString(stdout) {
		t.Errorf("show = %s", stdout)
	}

	log := ""

	for _, h := range c.search("LOG 42").Hits {
		if h.Kind == "pasted" {
			log = strconv.FormatInt(h.Number, 10)
		}
	}

	for _, q := range []struct{ number, quote, verdict string }{
		{c.number("plan", "a1"), "plan the kumquat", "Evidence: the person's own words, "},
		{c.number("store place", "a2"), "one place?", "Pointer, not evidence: the assistant's words, "},
		{log, "kumquat 42", "Pointer, not evidence: the person pasted this, "},
	} {
		stdout, _, code := c.run("", "quote", q.number, q.quote)
		if code != 0 || !strings.HasPrefix(stdout, "Letter for letter in "+q.number+".\n"+q.verdict) ||
			!strings.Contains(stdout, "session s1, turn a") {
			t.Errorf("quote of %q = %q, %d; want %q", q.quote, stdout, code, q.verdict)
		}
	}

	// A fork, and two sessions when there is only time for one.
	c.transcript("s2", header("s2", "/src/shop"), person("a1", "First, plan the kumquat"))
	c.transcript("s3", header("s3", "/src/shop"), person("a8", "more kumquat"))
	c.wait = time.Nanosecond

	if _, stderr, _ := c.run(
		"",
		"search",
		"kumquat",
	); !strings.Contains(
		stderr,
		"hep: 1 session with new messages could not be read in time",
	) {
		t.Errorf("a search out of time says %q", stderr)
	}

	c.wait = time.Minute
	c.search("kumquat")

	stdout, _, code := c.run("", "forget", "--session", "s1", "--yes")
	if code != 0 || !strings.Contains(stdout, "Forgot 1 session with 4 messages.") ||
		!strings.Contains(stdout, "forked from there, which stay: s2\n") {
		t.Errorf("forget = %q, %d; want the fork named", stdout, code)
	}
}

// Regression: show lists several answers of a form under one number, and quote
// denies all but the first; or the form's question reads as the person's words.
func TestHistoryQuotesEveryAnswerOfAForm(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"),
		answered("a1", "Two kumquat questions for you."),
		form("a2", `{"answers":[{"name":"q","question":"Which store?","answer":"One database"},`+
			`{"name":"r","question":"Which\nqueue?","answer":"The blue one"}],`+
			`"notes":[{"name":"r","question":"Which queue?","option":"The blue one","text":"for a year"}]}`),
		answered("a3", "Done with the kumquat."))
	c.setup()

	for entry, how := range map[string]string{"a1": "Followed by", "a3": "In reply to"} {
		stdout, _, code := c.run("", "show", c.number("kumquat", entry))

		listed := regexp.MustCompile(how+` the person \((\d+), [^)]*\), to the form's "([^"]*)":\n  \| (.*)\n`).
			FindAllStringSubmatch(stdout, -1)
		if code != 0 || len(listed) != 3 || listed[1][2] != "Which queue?" {
			t.Fatalf("show %s lists %q, %d; want three answers with their questions:\n%s", entry, listed, code, stdout)
		}

		for _, answer := range listed {
			if stdout, stderr, code := c.run("", "quote", answer[1], answer[3]); code != 0 ||
				!strings.Contains(stdout, "Evidence: the person's answer to a form") {
				t.Errorf(
					"quote %s %q = %q, %q, %d; want the answer show listed",
					answer[1],
					answer[3],
					stdout,
					stderr,
					code,
				)
			}
		}
	}
}

// Regression: without omp's conversations, setup asks, keeps a key and downloads
// the model, and only then fails.
func TestHistorySetupWithoutOmp(t *testing.T) {
	c := newChat(t)

	_, stderr, code := c.run("y\n", "setup")
	if code != 6 || !strings.Contains(stderr, "no omp conversations") || strings.Contains(stderr, "Turn it on?") {
		t.Fatalf("setup without omp = %q, %d; want it refused before the question", stderr, code)
	}

	if _, err := os.Stat(c.dir()); !errors.Is(err, os.ErrNotExist) || len(c.ring.secrets)+len(c.requests) != 0 {
		t.Fatalf("it left files (%v), %d keys and made %d requests", err, len(c.ring.secrets), len(c.requests))
	}
}

// Regression: a misspelled exclusion is accepted, and a client's project the
// person wanted to leave out is read.
func TestHistorySetupStopsAtAnUnknownExclusion(t *testing.T) {
	c := newChat(t)
	c.transcript("0190-one", header("0190-one", "/src/client-a/app"), person("a1", "client kumquat"))
	c.transcript("0190-two", header("0190-two", "/src/shop"), person("a2", "shop kumquat"))

	for _, wrong := range []struct{ flag, value, closest string }{
		{"--exclude-project", "/src/client-a/ap", "/src/client-a/app, /src/shop"},
		{"--exclude-project", "/src/client", "the closest known: "},
		{"--exclude-session", "0190-tow", "0190-"},
	} {
		_, stderr, code := c.run("y\n", "setup", "--exclude-project", "/src/shop", wrong.flag, wrong.value)
		if code != 3 || !strings.Contains(stderr, wrong.closest) || !strings.Contains(stderr, "Nothing was set up") ||
			strings.Contains(
				stderr,
				wrong.value+" ",
			) || strings.Contains(stderr, wrong.value+";") || strings.Contains(stderr, "Turn it on?") {
			t.Errorf("setup %s %s = %q, %d; want it stopped, naming the closest", wrong.flag, wrong.value, stderr, code)
		}
	}

	if c.status().SetUp || len(c.requests) != 0 {
		t.Fatal("a stopped setup left something behind")
	}

	c.setup("--exclude-project", "/src/client-a")

	stdout, stderr, code := c.run("", "forget", "--project", "/src/shpo", "--yes")
	if code != 3 || stdout != "" || !strings.Contains(stderr, "nothing was forgotten") ||
		!strings.Contains(stderr, "the closest known: /src/shop") {
		t.Errorf("forget of a misspelled project = %q, %q, %d; want it refused, with the closest", stdout, stderr, code)
	}
}

// Regression: a client's project can't be left out before its first
// conversation, which a search then reads; or leaving it out says that something
// was deleted.
func TestHistoryLeavesOutAProjectBeforeItsFirstConversation(t *testing.T) {
	c := newChat(t)
	early, later, link := filepath.Join(c.home, "early"), filepath.Join(c.home, "later"), filepath.Join(c.home, "link")

	if err := errors.Join(os.Mkdir(early, 0o700), os.Mkdir(later, 0o700), os.Symlink(later, link)); err != nil {
		t.Fatal(err)
	}

	c.transcript("s1", header("s1", "/src/shop"), person("a1", "shop kumquat"))

	_, stderr, code := c.run("y\n", "setup", "--exclude-project", early)
	if code != 0 || !strings.Contains(stderr, "early: no conversations yet; will never be read") {
		t.Fatalf("setup without a project that has no conversations = %q, %d", stderr, code)
	}

	if _, stderr, code = c.run("", "forget", "--project", link); code != 6 || strings.Contains(stderr, "delete") {
		t.Errorf("leaving out without a terminal or --yes = %q, %d; want it blocked", stderr, code)
	}

	stdout, _, code := c.run("", "forget", "--project", link, "--yes")
	if code != 0 ||
		!strings.Contains(stdout, "so nothing was deleted. hep history will never read it") {
		t.Errorf("leaving out a project = %q, %d", stdout, code)
	}

	if stdout, _, code = c.run("", "forget", "--project", filepath.Join(later, "app"), "--yes"); code != 0 ||
		!strings.Contains(stdout, "Already left out") {
		t.Errorf("leaving out a directory below it = %q, %d", stdout, code)
	}

	if got := c.status().Excluded.Projects; !slices.Equal(got, []string{early, later, link}) {
		t.Errorf("status lists %v as left out", got)
	}

	// omp has it, and it is in a project that is left out.
	c.transcript("s8", header("s8", later), person("a8", "session kumquat"))

	if stdout, _, code = c.run(
		"",
		"forget",
		"--session",
		"s8",
		"--yes",
	); code != 0 ||
		!strings.Contains(stdout, "Already left out") {
		t.Errorf("forgetting a session of a project left out = %q, %d", stdout, code)
	}

	// While forget asks, a conversation starts there and a search reads it.
	racing := filepath.Join(c.home, "racing")
	if err := os.Mkdir(racing, 0o700); err != nil {
		t.Fatal(err)
	}

	raced := false
	c.stderr = writerFunc(func(p []byte) (int, error) {
		if !raced && strings.Contains(string(p), "Never read one from there?") {
			raced = true

			c.transcript("s9", header("s9", racing), person("a9", "racing kumquat"))

			c.stderr = nil
			c.search("racing kumquat")
		}

		return len(p), nil
	})

	stdout, _, code = c.run("y\n", "forget", "--project", racing)
	if !raced || code != 0 || !strings.Contains(stdout, "Forgot 1 session with 1 message.") || c.status().Purging {
		t.Errorf("leaving out a project that a search just read = %t, %q, %d", raced, stdout, code)
	}

	c.stderr = nil

	c.transcript("s2", header("s2", filepath.Join(early, "app")), person("a2", "early kumquat"))
	c.transcript("s3", header("s3", filepath.Join(link, "app")), person("a3", "linked kumquat"))
	c.transcript("s4", alsoIn("s4", "/src/shop", later), person("a4", "added kumquat"))

	if got := c.search("kumquat").entries(); !slices.Equal(got, []string{"a1"}) {
		t.Fatalf("a search lists %v; want the projects left out never read", got)
	}

	if inside := c.status(); inside.Sessions != 1 {
		t.Errorf("the history holds %d sessions; want 1", inside.Sessions)
	}
}

// Regression: when the download fails, a person sees Go's error alone, not that
// their choices are kept and how to go on, and status says it is on; or a server
// that stops sending holds the setup for good.
func TestHistoryUnfinishedSetup(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))
	c.model.Stall = 50 * time.Millisecond

	for name, answer := range map[string]func(r *http.Request) (*http.Response, error){
		"offline": func(*http.Request) (*http.Response, error) { return nil, errors.New("no such host") },
		"the server stopped sending": func(r *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: silent{r}, Request: r}, nil
		},
	} {
		c.answer = answer

		answers := ""
		if !c.status().SetUp {
			answers = "y\n"
		}

		_, stderr, code := c.run(answers, "setup")
		if code != 1 || !strings.Contains(stderr, "Your choices are kept; run `hep history setup` again") ||
			strings.Contains(stderr, "https://") || name != "offline" && !strings.Contains(stderr, name) {
			t.Errorf("%s: setup = %q, %d; want what to do next", name, stderr, code)
		}

		if stdout, _, _ := c.run(
			"",
			"status",
		); c.status().Finished ||
			!strings.Contains(stdout, "is not finished: run `hep history setup` again") ||
			strings.Contains(stdout, "is on") {
			t.Errorf("%s: status = %q; want the setup unfinished", name, stdout)
		}
	}

	c.answer = nil

	if _, stderr, code := c.run("", "setup"); code != 0 {
		t.Fatalf("finishing the setup = %q, %d", stderr, code)
	}

	if stdout, _, _ := c.run("", "status"); !c.status().Finished || !strings.HasPrefix(stdout, "hep history is on") {
		t.Fatalf("status after the setup = %q", stdout)
	}
}

// silent is a body that sends nothing until its request is given up.
type silent struct{ request *http.Request }

func (s silent) Read([]byte) (int, error) {
	<-s.request.Context().Done()

	return 0, s.request.Context().Err()
}

func (silent) Close() error { return nil }

// Regression: the text a person says yes to wraps on a usual terminal, but for
// the paths in it.
func TestHistoryConsentFitsTheTerminal(t *testing.T) {
	c := newChat(t)
	c.model = history.BGESmall()

	if err := os.MkdirAll(filepath.Join(c.home, transcripts), 0o700); err != nil {
		t.Fatal(err)
	}

	_, stderr, _ := c.run("n\n", "setup")
	if !strings.Contains(stderr, "(134 MB)") {
		t.Errorf("the consent has another size than status:\n%s", stderr)
	}

	text, _, _ := strings.Cut(stderr, "Turn it on?")
	for line := range strings.Lines(text) {
		if len(line) > 81 && !strings.Contains(line, c.home) {
			t.Errorf("%d columns: %s", len(line)-1, line)
		}
	}
}
