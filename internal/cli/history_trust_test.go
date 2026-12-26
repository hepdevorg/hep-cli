package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/history"
)

// alsoIn is a header of a session that works in more directories.
func alsoIn(id, directory string, more ...string) string {
	return strings.TrimSuffix(header(id, directory), "}") + `,"additionalDirectories":` + jsonText(more) + `}`
}

// Regression: forgetting a project says it is done while a session that worked
// there by an additional directory, or by the directory's other name, stays.
func TestHistoryForgetsEveryNameOfAProject(t *testing.T) {
	c := newChat(t)
	client, link := filepath.Join(c.home, "client"), filepath.Join(c.home, "link")

	if err := errors.Join(os.MkdirAll(filepath.Join(client, "app"), 0o700), os.Symlink(client, link)); err != nil {
		t.Fatal(err)
	}

	c.transcript("s1", alsoIn("s1", "/src/shop", filepath.Join(client, "app")), person("a1", "added kumquat"))
	c.transcript("s2", header("s2", filepath.Join(link, "app")), person("a2", "linked kumquat"))
	c.transcript("s3", header("s3", "/src/shop"), person("a3", "shop kumquat"))
	c.setup()

	// Not read yet, and nothing that search has seen.
	c.transcript("s4", header("s4", link), person("a4", "unread kumquat"))

	var done history.Forgotten

	c.ok(&done, "forget", "--project", client, "--yes")

	if done.Sessions != 2 || done.Unread != 1 {
		t.Errorf("forget = %+v; want two sessions and one unread", done)
	}

	if got := c.search("kumquat").entries(); !slices.Equal(got, []string{"a3"}) {
		t.Fatalf("after forgetting the project a search lists %v", got)
	}

	// The third session comes into the project that is left out: what it said goes.
	c.transcript("s3", alsoIn("s3", "/src/shop", link), person("a3", "shop kumquat"), person("a5", "client kumquat"))

	if found := c.search("kumquat"); len(found.Hits) != 0 || found.Refresh.Forgotten != 1 {
		t.Fatalf("a session that came into a project left out = %+v, %v", found.Refresh, found.entries())
	}

	stdout, _, code := c.run("", "forget", "--project", client, "--yes")
	if code != 0 || !strings.Contains(stdout, "Already left out") {
		t.Errorf("forget again = %q, %d", stdout, code)
	}
}

// Regression: a session the person forgets before any search read it is refused
// as unknown, and the next search reads it.
func TestHistoryForgetsAnUnreadSession(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "old kumquat"))
	c.setup()
	c.transcript("s2", header("s2", "/src/shop"), person("a2", "new kumquat"))

	stdout, stderr, code := c.run("", "forget", "--session", "s2", "--yes")
	if code != 0 || !strings.Contains(stdout, "1 session had not been read yet") {
		t.Fatalf("forget of an unread session = %q, %q, %d", stdout, stderr, code)
	}

	if got := c.search("kumquat").entries(); !slices.Equal(got, []string{"a1"}) {
		t.Fatalf("a search lists %v", got)
	}

	if _, stderr, code = c.run(
		"",
		"forget",
		"--session",
		"s9",
		"--yes",
	); code != 3 ||
		!strings.Contains(stderr, "nothing was forgotten") {
		t.Errorf("forget of no session = %q, %d; want not_found", stderr, code)
	}
}

// Regression: setup writes the exclusions after the history exists; interrupted
// between them, the next setup reads what the person left out.
func TestHistoryExclusionsComeWithTheYes(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/client"), person("a1", "client kumquat"))
	c.transcript("s2", header("s2", "/src/shop"), person("a2", "shop kumquat"))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	c.stderr = &interrupter{cancel, "Downloading the search model…"}
	if _, _, code := c.runContext(ctx, "y\n", "setup", "--exclude-project", "/src/client"); code != 130 {
		t.Fatalf("the setup ended in %d", code)
	}

	c.stderr = nil

	if s := c.status(); !slices.Equal(s.Excluded.Projects, []string{"/src/client"}) {
		t.Fatalf("after the interruption = %+v", s.Excluded)
	}

	if _, stderr, code := c.run("", "setup"); code != 0 {
		t.Fatalf("setup again = %q, %d", stderr, code)
	}

	if got := c.search("kumquat").entries(); !slices.Equal(got, []string{"a2"}) {
		t.Fatalf("a search lists %v", got)
	}
}

// Regression: a blocked deletion hides which forks keep the messages, and
// repeating it says the session is unknown.
func TestHistoryBlockedForgetNamesTheForks(t *testing.T) {
	c := newChat(t)
	c.plain = true
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))
	c.transcript("s2", header("s2", "/src/shop"), person("a1", "the kumquat ledger"))
	c.setup()

	reader := c.connect()

	stmt, _, err := reader.Prepare("SELECT text FROM passage")
	if err != nil || !stmt.Step() {
		t.Fatalf("read: %v", err)
	}

	for attempt := range 2 {
		_, stderr, code := c.run("", "forget", "--session", "s1", "--yes")
		if code != 6 || !strings.Contains(stderr, "not finished") {
			t.Fatalf("forget beside a reader = %q, %d", stderr, code)
		}

		if attempt == 0 && !strings.Contains(stderr, "forked from there, which stay: s2") {
			t.Errorf("the fork is not named: %q", stderr)
		}
	}

	if err = errors.Join(stmt.Close(), reader.Close()); err != nil {
		t.Fatal(err)
	}

	// Any command ends it, show too.
	n := c.sql("SELECT CAST(id AS TEXT) FROM passage")[0]
	if _, stderr, code := c.run("", "show", n); code != 0 || c.status().Purging {
		t.Fatalf("show after the reader = %q, %d; want the deletion finished", stderr, code)
	}

	if stdout, _, code := c.run(
		"",
		"forget",
		"--session",
		"s1",
		"--yes",
	); code != 0 ||
		!strings.Contains(stdout, "Already left out") {
		t.Errorf("forget again = %q, %d", stdout, code)
	}
}

// lockedRing is a keychain that can be locked.
type lockedRing struct {
	memRing

	locked *bool
}

func (r lockedRing) Delete(service, user string) error {
	if *r.locked {
		return errors.New("locked")
	}

	return r.memRing.Delete(service, user)
}

// Regression: off with a locked keychain leaves the key for good, because the
// next off finds nothing to turn off.
func TestHistoryOffAlwaysTakesTheKey(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))

	locked := false
	c.keyring = lockedRing{c.ring, &locked}
	c.setup()

	locked = true

	if _, stderr, code := c.run(
		"",
		"off",
		"--yes",
	); code != 6 ||
		!strings.Contains(stderr, "run `hep history off` again") {
		t.Fatalf("off with a locked keychain = %q, %d", stderr, code)
	}

	if files, err := filepath.Glob(
		filepath.Join(c.dir(), "history.db*"),
	); err != nil || len(files) != 0 ||
		c.status().SetUp {
		t.Fatalf("the history is still there: %v, %v", files, err)
	}

	locked = false

	if _, stderr, code := c.run("", "off", "--yes"); code != 0 || len(c.ring.secrets) != 0 {
		t.Fatalf("off again = %q, %d, %d keys left", stderr, code, len(c.ring.secrets))
	}

	// A directory someone removed by hand leaves the key to off as well.
	c.setup()

	if err := os.RemoveAll(c.dir()); err != nil {
		t.Fatal(err)
	}

	if _, _, code := c.run("", "off", "--yes"); code != 0 || len(c.ring.secrets) != 0 {
		t.Fatalf("off without the directory ended in %d and left %d keys", code, len(c.ring.secrets))
	}
}

// Regression: a script's prompt, the text a command stands for, or a mark hep
// itself put into a message passes as the person's own words; or a quote that
// leaves the "not" out passes without a word.
func TestHistoryQuoteProvesWhoSaidIt(t *testing.T) {
	c := newChat(t)
	c.transcript(
		"s1",
		header("s1", "/src/shop"),
		sent("a1", "The script wants the kumquat."),
		entry(
			"a2",
			`"message":{"role":"user","content":[],"richText":["We do not\nkeep the kumquat in Redis. Mr. X agrees. ",`+
				`{"type":"paste","content":"LOG 42"}," - keep the kumquat here"],"attribution":"user"}`,
		),
		person("a3", "Ship it. Keep the kumquat whole. Done"),
		person("a4", "look at "+strings.Repeat("a line of a log\n", 10)+"the long kumquat"),
		person("a5", strings.Repeat("words ", 170)+"the wide kumquat"),
		person("a6", strings.Repeat("a line I typed\n", 9)+"the short kumquat"),
	)
	c.setup()

	type quoted struct {
		Evidence bool   `json:"evidence"`
		Kind     string `json:"kind"`
		Sentence string `json:"sentence"`
		Part     bool   `json:"part_of_sentence"`
	}

	numbers := map[string]string{}

	for _, h := range c.search("kumquat").Hits {
		if h.Kind != "pasted" {
			numbers[h.Entry] = strconv.FormatInt(h.Number, 10)
		}
	}

	for _, q := range []struct {
		entry, quote string
		want         quoted
	}{
		{"a1", "The script wants the kumquat.", quoted{false, "unproven", "The script wants the kumquat.", false}},
		{"a2", "keep the kumquat in Redis", quoted{true, "message", "We do not\nkeep the kumquat in Redis.", true}},
		{"a2", "We do not\nkeep the kumquat in Redis.", quoted{true, "message", "We do not\nkeep the kumquat in Redis.", false}},
		{"a3", "Keep the kumquat whole", quoted{true, "message", "Keep the kumquat whole.", false}},
		{"a4", "a log\nthe long kumquat", quoted{false, "unproven", "", true}},
		{"a5", "the wide kumquat", quoted{false, "unproven", "", true}},
		{"a6", "the short kumquat", quoted{true, "message", "", true}},
		{"a3", "it. Keep the kumquat whole.", quoted{true, "message", "Ship it. Keep the kumquat whole.", true}},
	} {
		var got quoted
		c.ok(&got, "quote", numbers[q.entry], q.quote)

		if q.want.Sentence == "" {
			got.Sentence = ""
		}

		if got != q.want {
			t.Errorf("quote %q = %+v; want %+v", q.quote, got, q.want)
		}
	}

	stdout, _, _ := c.run("", "quote", numbers["a2"], "keep the kumquat in Redis")
	if !strings.Contains(
		stdout,
		"Only a part of a sentence. All of it:\n  | We do not\n  | keep the kumquat in Redis.",
	) {
		t.Errorf("the text does not show the whole sentence: %q", stdout)
	}

	if stdout, _, _ = c.run(
		"",
		"search",
		"the script wants the kumquat",
	); !strings.Contains(
		stdout,
		"person (unproven)",
	) {
		t.Errorf("a search does not say that a script's prompt is unproven: %q", stdout)
	}

	stdout, _, _ = c.run("", "quote", numbers["a1"], "wants the kumquat")
	if !strings.Contains(stdout, "Pointer, not evidence: omp doesn't show that the person typed this") {
		t.Errorf("a script's prompt = %q", stdout)
	}

	if _, _, code := c.run("", "quote", numbers["a2"], "[pasted text]"); code != 3 {
		t.Errorf("hep's own mark as a quote ended in %d; want not_found", code)
	}
}

// Regression: a paste, or all but one answer of a form, hides behind another
// part of the same message; long messages and forks use up the list; or show does
// not say what a paste came with.
func TestHistoryListsEveryPartAndFillsTheList(t *testing.T) {
	c := newChat(t)
	c.transcript(
		"s0",
		header("s0", "/src/shop"),
		entry(
			"a1",
			`"message":{"role":"user","content":[],"richText":["We keep the kumquat queue ",{"type":"paste","content":"why the kumquat queue"}],`+
				`"attribution":"user"}`,
		),
		form(
			"a2",
			`{"answers":[{"name":"q","question":"Which?","answer":"kumquat one"},{"name":"r","question":"What?","answer":"kumquat two"},`+
				`{"name":"s","question":"Who?","answer":"kumquat three"}]}`,
		),
	)
	c.setup()

	found := c.search("kumquat queue")
	if len(found.Hits) != 5 {
		t.Fatalf("a search lists %v; want all five parts", found.entries())
	}

	for _, h := range found.Hits {
		if h.Kind == "pasted" {
			if stdout, _, _ := c.run(
				"",
				"show",
				strconv.FormatInt(h.Number, 10),
			); !strings.Contains(
				stdout,
				"Pasted into what was said by the person",
			) ||
				!strings.Contains(stdout, "We keep the kumquat queue [pasted text]") {
				t.Errorf("show of a paste = %s", stdout)
			}
		}
	}

	// One message with more passages than any ranking would take, and forks.
	c.transcript(
		"s1",
		header("s1", "/src/shop"),
		person("a10", strings.Repeat("kumquat queue and nothing else here. ", 12000)),
	)

	lines := []string{header("s2", "/src/shop")}
	for i := range 40 {
		lines = append(lines, person(fmt.Sprintf("b%d", 20+i), fmt.Sprintf("kumquat queue number %d", i)))
	}

	c.transcript("s2", lines...)

	for i := range 9 {
		id := fmt.Sprintf("s3%d", i)
		lines[0] = header(id, "/src/shop")
		c.transcript(id, lines[:11]...)
	}

	found = c.search("kumquat queue")

	seen := map[string]bool{}
	copies := 0

	for _, h := range found.Hits {
		seen[h.Entry+h.Snippet] = true

		if h.Copies > 0 {
			copies++

			if h.Copies != 9 || h.Session != "s2" {
				t.Errorf(
					"%s is from %s with %d copies; want the original session and nine",
					h.Entry,
					h.Session,
					h.Copies,
				)
			}
		}
	}

	if len(found.Hits) != 30 || len(seen) != 30 || copies == 0 {
		t.Fatalf(
			"a search lists %d messages, %d different, %d with copies; want 30",
			len(found.Hits),
			len(seen),
			copies,
		)
	}
}

// Regression: one transcript with an entry twice, or a changed block of the
// database, breaks every command without saying what to do.
func TestHistoryDamage(t *testing.T) {
	c := newChat(t)
	c.plain = true
	path := c.transcript(
		"s1",
		header("s1", "/src/shop"),
		person("a1", "first kumquat"),
		person("a1", "second kumquat"),
		person("a2", "third kumquat"),
	)
	c.setup()

	if found := c.search("kumquat"); len(found.Hits) != 2 {
		t.Fatalf("with an entry twice a search lists %v", found.entries())
	}

	c.extend(path, person("a2", "fourth kumquat"), person("a3", "fifth kumquat"))

	if found := c.search("kumquat"); len(found.Hits) != 3 || found.Refresh.Damaged != 1 {
		t.Fatalf("with an entry twice later = %+v, %v", found.Refresh, found.entries())
	}

	// Every page but the first gets other bytes.
	body, err := os.ReadFile(filepath.Join(c.dir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}

	copy(body[4096:], bytes.Repeat([]byte{0xA5}, len(body)-4096))

	//nolint:gosec // G703: the test's own temporary file.
	if err = os.WriteFile(filepath.Join(c.dir(), "history.db"), body, 0o600); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"search", "kumquat"}, {"show", "1"}, {"status"}} {
		if _, stderr, code := c.run("", args...); code != 6 || !strings.Contains(stderr, "its file is damaged") {
			t.Errorf("history %v on a damaged file = %q, %d; want it explained", args, stderr, code)
		}
	}
}

// Regression: characters nobody sees reach the terminal or an agent as they are,
// or a credential in a directory's name is shown.
func TestHistoryHiddenCharactersAndNames(t *testing.T) {
	c := newChat(t)
	token := "ghp_" + strings.Repeat("aB3dE5", 6)

	c.transcript(
		"s1",
		header("s1", "/src/"+token+"/app"),
		person("a1", "kumquat\u200b \u202eledger \U000E0041 👩\u200d💻 \u009b31m"),
	)
	c.setup()

	n := c.number("kumquat", "a1")

	for _, args := range [][]string{{"show", n}, {"show", n, "--json"}, {"search", "kumquat"}, {"search", "kumquat", "--json"}, {"status"}, {"status", "--json"}} {
		stdout, _, _ := c.run("", args...)
		if strings.ContainsAny(stdout, "\u200b\u202e\U000E0041\u009b") {
			t.Errorf("history %v prints hidden characters: %q", args, stdout)
		}

		if strings.Contains(stdout, token) {
			t.Errorf("history %v prints a token in a directory's name", args)
		}
	}

	if stdout, _, _ := c.run(
		"",
		"show",
		n,
	); !strings.Contains(stdout, `kumquat\u200b \u202eledger`) ||
		!strings.Contains(stdout, "👩\u200d💻") {
		t.Errorf("show = %q", stdout)
	}
}

// Regression: a long session written since the last search holds the search
// until all of it is read; or what is left of it is lost.
func TestHistoryStopsWithinASession(t *testing.T) {
	c := newChat(t)
	path := c.transcript("s1", header("s1", "/src/shop"), person("a0", "kumquat"))
	c.setup()

	var lines []string
	for i := range 50 {
		lines = append(lines, person(fmt.Sprintf("a%d", i+1), fmt.Sprintf("kumquat %d", i+1)))
	}

	c.extend(path, lines...)
	c.wait = time.Nanosecond

	if found := c.search("kumquat"); found.Refresh.Added != 1 || found.Refresh.Unread != 1 {
		t.Fatalf("out of time = %+v; want one message and the rest counted", found.Refresh)
	}

	c.wait = time.Minute

	if found := c.search("kumquat"); found.Refresh.Added != 49 || found.Refresh.Unread != 0 || c.status().Person != 51 {
		t.Fatalf("with time = %+v; want the rest, each once", found.Refresh)
	}
}

// Regression: a password given in reply to an assistant that asked for it is
// kept, because nothing in the reply names it; also when the reply comes after
// the last search.
func TestHistoryMasksWhatAnswersARequest(t *testing.T) {
	c := newChat(t)
	c.plain = true
	path := c.transcript("s1", header("s1", "/src/shop"), answered("a1", "I need the database. What is the password?"),
		person("a0", "one moment"), person("a2", "durian ledger"), answered("a3", "It works. Please paste the code:"))
	c.setup()
	c.extend(path, person("a31", "one moment"))
	c.search("anything")
	c.extend(
		path,
		person("a4", "papaya"),
		person("a5", "papayas are fine"),
		answered("a6", "Now paste the token."),
		entry(
			"a7",
			`"message":{"role":"user","content":[],"richText":[{"type":"paste","content":"tamarind"}],"attribution":"user"}`,
		),
	)
	c.search("anything")

	// Answered, and read; what comes next is no answer.
	c.extend(path, person("a8", "the blue one"))
	c.search("anything")

	if len(c.sql("SELECT text FROM passage WHERE text='the blue one'")) != 1 {
		t.Error("a message after the answer is masked too")
	}

	if inside := c.inside(); strings.Contains(inside, "durian") || strings.Contains(inside, "tamarind") ||
		len(c.sql("SELECT text FROM passage WHERE text='<redacted>'")) != 3 {
		t.Errorf("the history has the replies: %q", c.sql("SELECT text FROM passage"))
	}
}

// Regression: a question's last words of the alphabet are dropped, or signs
// that the index has are not looked for.
func TestHistoryLongAndOddQuestions(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "zebra crossing"), person("a2", "x² and ½ more"),
		person("a3", "Жираф"), person("a4", "Ёлка"))
	c.setup()

	var question strings.Builder

	question.WriteString("zebra ")

	for i := range 80 {
		fmt.Fprintf(&question, "a%c%c ", 'a'+i%26, 'a'+i/26)
	}

	for asked, want := range map[string]string{question.String(): "zebra crossing", "½": "x² and ½ more"} {
		if found := c.search(asked); len(found.Hits) == 0 || !strings.Contains(found.Hits[0].Snippet, want) {
			t.Errorf("a search for %.20q starts with %+v", asked, found.Hits)
		}
	}
}

// Regression: vectors computed from a model file that changed during a long run
// are stored for good, and nothing ever computes them again.
func TestHistoryKeepsNoVectorOfAnotherModel(t *testing.T) {
	c := newChat(t)
	c.plain = true

	lines := []string{header("s1", "/src/shop")}
	for i := range 400 {
		lines = append(lines, person(fmt.Sprintf("a%d", i), fmt.Sprintf("kumquat %d", i)))
	}

	c.transcript("s1", lines...)

	weights := filepath.Join(c.dir(), "model", "model.safetensors")

	good, err := os.ReadFile(embedData + "tiny.safetensors")
	if err != nil {
		t.Fatal(err)
	}

	changed := false
	c.stderr = writerFunc(func(p []byte) (int, error) {
		if !changed && bytes.Contains(p, []byte("Preparing the search by meaning…")) {
			changed = true

			file, err := os.OpenFile(weights, os.O_WRONLY, 0) //nolint:gosec // G304: the fixture's own file.
			if err == nil {
				_, err = file.WriteAt(bytes.Repeat([]byte{0x3f}, len(good)/2), int64(len(good)/2))
				err = errors.Join(err, file.Close())
			}

			if err != nil {
				t.Error(err)
			}
		}

		return len(p), nil
	})

	_, stderr, code := c.run("y\n", "setup")
	if !changed || code != 6 || !strings.Contains(stderr, "missing or was changed") {
		t.Fatalf("setup with a model changed meanwhile = %q, %d", stderr, code)
	}

	c.stderr = nil

	if _, stderr, code = c.run("", "setup"); code != 0 {
		t.Fatalf("setup again = %q, %d", stderr, code)
	}

	mixed := c.sql("SELECT value FROM vector ORDER BY passage")

	fresh := newChat(t)
	fresh.plain = true
	fresh.transcript("s1", lines...)
	fresh.setup()

	if want := fresh.sql("SELECT value FROM vector ORDER BY passage"); !slices.Equal(mixed, want) || len(want) != 400 {
		t.Fatalf("%d vectors differ from the model's", len(mixed))
	}
}
