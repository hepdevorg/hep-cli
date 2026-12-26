package cli_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/fts5"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/history"
	"github.com/hepdevorg/hep-cli/internal/history/embed"
)

// chat is a home directory with omp transcripts, all invented, and the search
// model's tiny stand-in behind a fake network.
type chat struct {
	t    *testing.T
	home string
	ring memRing
	// keyring replaces ring.
	keyring credentials.Keyring
	// disk replaces the computer's.
	disk     history.Disk
	model    *history.Model
	requests []string
	// answer replaces the fake network's answers.
	answer func(r *http.Request) (*http.Response, error)
	stderr io.Writer
	wait   time.Duration
	// plain leaves the database readable, to look inside it.
	plain bool
}

const embedData = "../history/embed/testdata/"

func tinyFile(name, as string) history.File {
	body, err := os.ReadFile(embedData + name) //nolint:gosec // G304: a file of the embed tests.
	if err != nil {
		panic(err)
	}

	sum := sha256.Sum256(body)

	return history.File{Name: as, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
}

func newChat(t *testing.T) *chat {
	t.Helper()

	return &chat{
		t: t, home: t.TempDir(), ring: memRing{secrets: map[string]string{}}, model: tinyModel(),
		wait: time.Minute,
	}
}

func tinyModel() *history.Model {
	return &history.Model{
		Name: "tiny", Origin: "https://model.example.test/pinned/",
		Shape:   embed.Shape{Dim: 32, Layers: 2, Heads: 4, Hidden: 64, Vocabulary: 149, Tokens: 128},
		Weights: tinyFile("tiny.safetensors", "model.safetensors"), Vocabulary: tinyFile("tiny-vocab.txt", "vocab.txt"),
	}
}

func (c *chat) network(r *http.Request) (*http.Response, error) {
	c.requests = append(c.requests, r.URL.String())
	if c.answer != nil {
		return c.answer(r)
	}

	name := map[string]string{"model.safetensors": "tiny.safetensors", "vocab.txt": "tiny-vocab.txt"}[filepath.Base(r.URL.Path)]

	body, err := os.ReadFile(embedData + name)

	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, err
}

// runContext runs hep; answers are what the person types, "" is no terminal.
func (c *chat) runContext(ctx context.Context, answers string, args ...string) (stdout, stderr string, code int) {
	c.t.Helper()

	var out, errs bytes.Buffer

	keyring := c.keyring
	if keyring == nil {
		keyring = c.ring
	}

	env := &cli.Env{
		Stdin: strings.NewReader(answers), Stdout: &out, Stderr: &errs,
		Source: config.Source{"HOME": c.home}, AccountHome: c.home, Keyring: keyring,
		Terminal: func(any) bool { return answers != "" },
		History: &cli.HistoryHooks{
			HTTP: &http.Client{
				Transport: todoRoundTripFunc(c.network),
			},
			Model: c.model,
			Wait:  c.wait,
			Plain: c.plain,
			Disk:  c.disk,
		},
	}
	if c.stderr != nil {
		env.Stderr = io.MultiWriter(&errs, c.stderr)
	}

	code = cli.Execute(ctx, env, append([]string{"history"}, args...))

	return out.String(), errs.String(), code
}

func (c *chat) run(answers string, args ...string) (stdout, stderr string, code int) {
	c.t.Helper()

	return c.runContext(c.t.Context(), answers, args...)
}

// ok runs a command that must succeed and decodes its JSON.
func (c *chat) ok(into any, args ...string) {
	c.t.Helper()

	stdout, stderr, code := c.run("", append(args, "--json")...)
	if code != 0 || sonic.UnmarshalString(stdout, into) != nil {
		c.t.Fatalf("history %v = %q, %q, %d", args, stdout, stderr, code)
	}
}

func (c *chat) setup(args ...string) {
	c.t.Helper()

	if stdout, stderr, code := c.run("y\n", append([]string{"setup"}, args...)...); code != 0 {
		c.t.Fatalf("history setup = %q, %q, %d", stdout, stderr, code)
	}
}

type foundJSON struct {
	Hits []struct {
		Number    int64  `json:"number"`
		Session   string `json:"session"`
		Entry     string `json:"turn"`
		Speaker   string `json:"speaker"`
		Kind      string `json:"kind"`
		Directory string `json:"directory"`
		Snippet   string `json:"snippet"`
		Copies    int    `json:"copies"`
		Evidence  bool   `json:"evidence"`
	} `json:"hits"`
	Refresh  history.Progress `json:"refresh"`
	Deletion bool             `json:"deletion_pending"`
}

func (c *chat) search(question string) *foundJSON {
	c.t.Helper()

	var found foundJSON

	c.ok(&found, "search", question)

	return &found
}

// entries are the entries a search lists, in order.
func (f *foundJSON) entries() []string {
	entries := make([]string, 0, len(f.Hits))
	for _, h := range f.Hits {
		entries = append(entries, h.Entry)
	}

	return entries
}

// number is the passage number of an entry a search for question lists.
func (c *chat) number(question, entry string) string {
	c.t.Helper()

	for _, h := range c.search(question).Hits {
		if h.Entry == entry {
			return strconv.FormatInt(h.Number, 10)
		}
	}

	c.t.Fatalf("a search for %q does not list %s", question, entry)

	return ""
}

func (c *chat) status() (s struct {
	SetUp    bool             `json:"set_up"`
	Sessions int              `json:"sessions"`
	Person   int              `json:"person_messages"`
	Replies  int              `json:"assistant_messages"`
	Passages int              `json:"passages"`
	Pending  int              `json:"without_vectors"`
	Purging  bool             `json:"deletion_pending"`
	Key      string           `json:"key"`
	Finished bool             `json:"setup_finished"`
	Excluded history.Excluded `json:"excluded"`
},
) {
	c.t.Helper()
	c.ok(&s, "status")

	return s
}

func (c *chat) dir() string { return filepath.Join(c.home, ".local", "share", "hep", "history") }

const transcripts = ".omp/agent/sessions"

// transcript writes an omp session file of the default profile and returns
// its path.
func (c *chat) transcript(id string, lines ...string) string {
	c.t.Helper()

	path := filepath.Join(c.home, transcripts, "-src-shop", "2026-01-02T03-04-05-000Z_"+id+".jsonl")
	c.write(path, strings.Join(lines, "\n")+"\n")

	return path
}

func (c *chat) write(path, body string) {
	c.t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		c.t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

func (c *chat) extend(path string, lines ...string) {
	c.t.Helper()

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // G304: the fixture's own file.
	if err == nil {
		_, err = file.WriteString(strings.Join(lines, "\n") + "\n")
		err = errors.Join(err, file.Close())
	}

	if err != nil {
		c.t.Fatal(err)
	}
}

func jsonText(v any) string {
	body, err := sonic.MarshalString(v)
	if err != nil {
		panic(err)
	}

	return body
}

func title() string {
	return `{"type":"title","v":1,"title":"` + strings.Repeat("t", 40) + `","pad":"` + strings.Repeat(" ", 178) + `"}`
}

func header(id, directory string) string {
	return title() + "\n" +
		`{"type":"session","version":3,"id":"` + id + `","timestamp":"2026-01-02T03:04:05.000Z","cwd":"` + directory + `"}`
}

// entry is a transcript line; its time grows with the number in its name.
func entry(id, rest string) string {
	at, err := strconv.Atoi(strings.TrimLeft(id, "abcdefghijklmnopqrstuvwxyz"))
	if err != nil {
		panic(err)
	}

	stamp := time.Date(2026, 1, 2, 3, 0, at, 0, time.UTC).Format(time.RFC3339Nano)

	return `{"type":"message","id":"` + id + `","parentId":null,"timestamp":"` + stamp + `",` + rest + `}`
}

// person is what someone typed: omp keeps it in richText too.
func person(id, text string) string {
	return entry(id, `"message":{"role":"user","content":[{"type":"text","text":`+jsonText(text)+
		`}],"richText":[`+jsonText(text)+`],"attribution":"user","timestamp":1}`)
}

// sent is a prompt omp has no typed words for: a script's or a command's text.
func sent(id, text string) string {
	return entry(
		id,
		`"message":{"role":"user","content":[{"type":"text","text":`+jsonText(
			text,
		)+`}],"attribution":"user","timestamp":1}`,
	)
}

func answered(id, text string) string {
	return entry(
		id,
		`"message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":`+
			jsonText(text)+`}],"stopReason":"stop","timestamp":1}`,
	)
}

func form(id, details string) string {
	return entry(
		id,
		`"message":{"role":"toolResult","toolCallId":"c","toolName":"ask","content":[],"details":`+details+`}`,
	)
}

// Regression: an agent, or a person who says no, could turn the reading of
// private conversations on, or something would be read, written or downloaded
// before the person's yes.
func TestHistoryIsOffUntilAPersonSaysYes(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "use the blue queue"))

	if _, stderr, code := c.run("", "search", "queue"); code != 6 || !strings.Contains(stderr, "hep history setup") {
		t.Fatalf("search before setup = %q, %d; want blocked, naming setup", stderr, code)
	}

	if _, stderr, code := c.run("", "setup"); code != 6 || !strings.Contains(stderr, "a person at a terminal") {
		t.Fatalf("setup without a terminal = %q, %d; want blocked", stderr, code)
	}

	_, stderr, code := c.run("n\n", "setup")
	if code != 0 || !strings.Contains(stderr, "cancelled; hep history stays off") {
		t.Fatalf("setup answered no = %q, %d; want it cancelled", stderr, code)
	}

	for _, said := range []string{
		`profile "default"`, filepath.Join(c.home, transcripts), c.dir(), "from huggingface.co", "model provider",
		"final answers", "new ones at each search", "masked", "hep history off",
	} {
		if !strings.Contains(stderr, said) {
			t.Errorf("setup does not say %q:\n%s", said, stderr)
		}
	}

	if _, err := os.Stat(c.dir()); !errors.Is(err, os.ErrNotExist) || len(c.ring.secrets) != 0 || len(c.requests) != 0 {
		t.Fatalf(
			"before a yes there are files (%v), %d keys and %d requests",
			err,
			len(c.ring.secrets),
			len(c.requests),
		)
	}

	if s := c.status(); s.SetUp {
		t.Fatal("status says it is on")
	}
}

// Regression: tool output, thinking, injected text, other agents, guests,
// subagents or another omp profile (a client's) end up in the history, or a
// form omp submitted itself counts as the person's answer.
func TestHistoryKeepsOnlyWhatWasSaid(t *testing.T) {
	c := newChat(t)
	c.plain = true

	custom := func(kind, attribution, text string) string {
		return `{"type":"custom_message","customType":"` + kind + `","content":"` + text + `","attribution":"` + attribution +
			`","details":{"name":"` + kind + `","args":"` + text + `"},"id":"c9","timestamp":"2026-01-02T03:00:09Z"}`
	}
	block := func(id, role, extra, text string) string {
		return entry(id, `"message":{"role":"`+role+`","content":[{"type":"text","text":"`+text+`"}]`+extra+`}`)
	}

	path := c.transcript(
		"s1",
		header("s1", "/src/shop"),
		person("a1", "keepone typed"),
		answered("a2", "keeptwo answered"),
		form("a3", `{"answers":[{"name":"q","question":"keepfour asked?","answer":"keepthree chosen"}],`+
			`"notes":[{"name":"q","question":"why","option":"x","text":"keepfive noted"}]}`),
		entry(
			"a4",
			`"message":{"role":"user","content":[],"richText":["keepsix ",{"type":"paste","content":["keepseven pasted"]},`+
				`{"type":"secret","id":"db"}],"attribution":"user"}`,
		),
		`{"type":"custom_message","customType":"skill-prompt","content":"dropone","details":{"name":"plan","args":"keepeight it","argsRichText":["keepeight it"],`+
			`"prompt":"droptwo"},"attribution":"user","id":"a5","timestamp":"2026-01-02T03:00:05Z"}`,
		block("b1", "assistant", `,"stopReason":"toolUse"`, "dropthree"),
		block("b2", "toolResult", `,"toolName":"bash"`, "dropfour"),
		block("b3", "user", `,"attribution":"agent"`, "dropfive"),
		block("b4", "user", ``, "dropsix"),
		block("b5", "developer", `,"attribution":"user"`, "dropseven"),
		entry(
			"b6",
			`"message":{"role":"assistant","content":[{"type":"thinking","thinking":"dropeight"}],"stopReason":"stop"}`,
		),
		custom("irc:incoming", "user", "dropnine"),
		custom("collab-prompt", "user", "dropten"),
		`{"type":"compaction","id":"b7","timestamp":"2026-01-02T03:00:07Z","summary":"dropeleven"}`,
		form("b8", `{"timedOut":true,"answers":[{"name":"q","question":"droptwelve","answer":"dropthirteen"}]}`),
	)
	c.write(
		filepath.Join(strings.TrimSuffix(path, ".jsonl"), "Sub.jsonl"),
		header("s2", "/src/shop")+"\n"+person("a1", "dropsub")+"\n",
	)
	c.write(
		filepath.Join(filepath.Dir(path), "task.jsonl"),
		`{"type":"session","id":"s3","cwd":"/src/shop","forkTrigger":"task"}`+
			"\n"+person("a1", "droptask")+"\n",
	)
	c.write(filepath.Join(c.home, ".omp/profiles/client/agent/sessions/-src-x/s.jsonl"),
		header("s4", "/src/client")+"\n"+person("a1", "dropclient")+"\n")
	c.setup("--omp-profile", "default")

	kept := c.inside()
	for _, word := range []string{"one", "two", "three", "four", "five", "six", "seven", "eight"} {
		if !strings.Contains(kept, "keep"+word) {
			t.Errorf("keep%s is not in the history", word)
		}
	}

	if at := strings.Index(kept, "drop"); at >= 0 {
		t.Errorf("the history has %q", kept[at:min(len(kept), at+16)])
	}

	kinds := map[string]string{}
	for _, h := range c.search("keepone keeptwo keepthree keepfive keepsix keepseven keepeight").Hits {
		kinds[h.Entry] = h.Speaker + " " + h.Kind
	}

	if kinds["a1"] != "person message" || kinds["a2"] != "assistant reply" || kinds["a3"] != "person answer" ||
		kinds["a5"] != "person message" {
		t.Errorf("speakers = %v", kinds)
	}
}

// inside is every byte of the history's files but the model's.
func (c *chat) inside() string {
	c.t.Helper()

	files, err := filepath.Glob(filepath.Join(c.dir(), "history.db*"))
	if err != nil || len(files) == 0 {
		c.t.Fatalf("no history files: %v", err)
	}

	var all strings.Builder

	for _, file := range files {
		body, err := os.ReadFile(file) //nolint:gosec // G304: the fixture's own files.
		if err != nil {
			c.t.Fatal(err)
		}

		all.Write(body)
	}

	return all.String()
}

// Regression: a credential reaches the disk because masking runs after the
// first write, or not for pastes, forms and assistants' answers.
func TestHistoryNeverWritesASecret(t *testing.T) {
	c := newChat(t)
	c.plain = true
	key := "sk-" + "proj-" + strings.Repeat("aB3dE5", 8)

	c.transcript(
		"s1",
		header("s1", "/src/shop"),
		person("a1", "deploy with "+key+" today"),
		answered("a2", "I stored password: swordfish-9 and postgres://ada:tr0ub4dor@db.example.test/shop"),
		form("a3", `{"answers":[{"name":"code","question":"Paste the code","answer":"WXYZ"}]}`),
		entry(
			"a4",
			`"message":{"role":"user","content":[],"richText":[{"type":"paste","content":"-----BEGIN PRIVATE KEY-----\nMIIabcdefgh\n`+
				`-----END PRIVATE KEY-----"}],"attribution":"user"}`,
		),
		person("a5", "482913"),
		answered("a6", "Open the page and enter BDFG-HJKL there"),
	)
	c.setup()

	inside := c.inside()
	for _, secret := range []string{key, "aB3dE5", "swordfish", "tr0ub4dor", "WXYZ", "MIIabcdefgh", "482913", "BDFG-HJKL"} {
		if strings.Contains(inside, secret) || strings.Contains(inside, strings.ToLower(secret)) {
			t.Errorf("the history holds %q", secret)
		}
	}

	if !strings.Contains(inside, "deploy with <redacted> today") {
		t.Error("the words around a masked key are gone")
	}
}

// sql runs a query on the plain database through a connection of its own.
func (c *chat) sql(query string) (rows []string) {
	c.t.Helper()

	db := c.connect()

	stmt, _, err := db.Prepare(query)
	if err != nil {
		c.t.Fatal(err)
	}

	for stmt.Step() {
		rows = append(rows, string(stmt.ColumnBlob(0, nil)))
	}

	if err = errors.Join(stmt.Err(), stmt.Close(), db.Close()); err != nil {
		c.t.Fatal(err)
	}

	return rows
}

func (c *chat) connect() *sqlite3.Conn {
	c.t.Helper()

	db, err := sqlite3.Open("file:" + filepath.Join(c.dir(), "history.db"))
	if err == nil {
		err = fts5.Register(db)
	}

	if err != nil {
		c.t.Fatal(err)
	}

	return db
}

// Regression: the database, its log or its key can be read by others or on
// their own, or the key shows up in what hep prints.
func TestHistoryIsEncrypted(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))
	c.setup()

	if inside := c.inside(); strings.Contains(inside, "kumquat") || strings.Contains(inside, "SQLite format") {
		t.Fatal("the file is readable without the key")
	}

	assertPrivate(t, c.dir(), 0o700)
	assertPrivate(t, filepath.Join(c.dir(), "history.db"), 0o600)

	var name, key string
	for name, key = range c.ring.secrets {
	}

	if len(c.ring.secrets) != 1 || len(key) != 64 || !strings.HasPrefix(name, "hep/history-") {
		t.Fatalf("%d keys, the last named %q", len(c.ring.secrets), name)
	}

	for _, args := range [][]string{{"status"}, {"status", "--json"}, {"search", "ledger"}, {"--help"}} {
		if stdout, stderr, _ := c.run("", args...); strings.Contains(stdout+stderr, key) {
			t.Errorf("history %v prints the key", args)
		}
	}

	c.ring.secrets[name] = strings.Repeat("00", 32)

	_, stderr, code := c.run("", "search", "ledger")
	if code != 6 || !strings.Contains(stderr, "can't be read") || strings.Contains(stderr, "0000") {
		t.Fatalf("search with another key = %q, %d; want blocked, without the key", stderr, code)
	}
}

func assertPrivate(t *testing.T, path string, mode os.FileMode) {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != mode {
		t.Errorf("%s has mode %v, %v; want %v", path, info.Mode(), err, mode)
	}
}

type brokenRing struct{}

func (brokenRing) Get(string, string) (string, error) { return "", errors.New("no session bus") }
func (brokenRing) Set(string, string, string) error   { return errors.New("no session bus") }
func (brokenRing) Delete(string, string) error        { return errors.New("no session bus") }

// Regression: without a keychain the key is lost, kept where others read it,
// or put in a file without saying so; or turning it off leaves the key, the
// database or the model behind.
func TestHistoryKeyFileAndOff(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))

	keys := filepath.Join(c.home, ".config", "hep", "credentials")
	runBroken := func(answers string, args ...string) (string, string, int) {
		var out, errs bytes.Buffer

		code := cli.Execute(t.Context(), &cli.Env{
			Stdin: strings.NewReader(answers), Stdout: &out, Stderr: &errs, Source: config.Source{"HOME": c.home},
			AccountHome: c.home, Keyring: brokenRing{}, Terminal: func(any) bool { return answers != "" },
			History: &cli.HistoryHooks{HTTP: &http.Client{Transport: todoRoundTripFunc(c.network)}, Model: c.model},
		}, append([]string{"history"}, args...))

		return out.String(), errs.String(), code
	}

	if _, stderr, code := runBroken("y\n", "setup"); code != 0 ||
		strings.Count(stderr, fileNotice("the key of hep history", keys)) != 1 {
		t.Fatalf("setup without a keychain = %q, %d; want one notice", stderr, code)
	}

	files, err := filepath.Glob(filepath.Join(keys, "history-*.secret"))
	if err != nil || len(files) != 1 {
		t.Fatalf("key files = %v, %v", files, err)
	}

	assertPrivate(t, files[0], 0o600)

	if stdout, _, code := runBroken(
		"",
		"status",
	); code != 0 ||
		!strings.Contains(stdout, "anything that can read your files") {
		t.Fatalf("status = %q, %d; want the weaker protection said", stdout, code)
	}

	if _, _, code := runBroken("", "off"); code != 6 {
		t.Fatalf("off without a yes ended in %d; want blocked", code)
	}

	if _, stderr, code := runBroken("", "off", "--yes"); code != 0 {
		t.Fatalf("off = %q, %d", stderr, code)
	}

	if files, err = filepath.Glob(filepath.Join(keys, "history-*.secret")); err != nil || len(files) != 0 {
		t.Errorf("the key is still there: %v, %v", files, err)
	}

	if _, err = os.Stat(c.dir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the history's directory is still there: %v", err)
	}

	if _, _, code := runBroken("", "search", "ledger"); code != 6 {
		t.Errorf("search after off ended in %d; want blocked", code)
	}
}

// Regression: a command other than setup uses the network, or setup takes a
// file from somewhere else than the pinned revision.
func TestHistoryUsesTheNetworkOnlyInSetup(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))
	c.setup()

	want := []string{c.model.Origin + "vocab.txt", c.model.Origin + "model.safetensors"}
	if !slices.Equal(c.requests, want) {
		t.Fatalf("setup requested %v; want %v", c.requests, want)
	}

	// Neither the history's client nor the process's own may be used.
	c.answer = func(r *http.Request) (*http.Response, error) {
		t.Errorf("a request to %s", r.URL)

		return nil, errors.New("offline")
	}

	before := http.DefaultTransport
	http.DefaultTransport = todoRoundTripFunc(c.answer)

	defer func() { http.DefaultTransport = before }()

	c.transcript("s2", header("s2", "/src/shop"), person("a2", "a new kumquat"))

	n := c.number("kumquat", "a2")
	for _, args := range [][]string{
		{"show", n}, {"quote", n, "kumquat"}, {"status"}, {"forget", "--session", "s2", "--yes"}, {"off", "--yes"},
	} {
		if _, stderr, code := c.run("", args...); code != 0 {
			t.Errorf("history %v offline = %q, %d", args, stderr, code)
		}
	}
}

// Regression: hep searches with a model that is not the pinned one: a wrong
// download, a file changed or cut short later.
func TestHistoryRefusesAnotherModel(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))

	good, err := os.ReadFile(embedData + "tiny.safetensors")
	if err != nil {
		t.Fatal(err)
	}

	changed := slices.Clone(good)
	changed[len(changed)-1] ^= 1

	c.answer = func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(changed)), Request: r}, nil
	}

	if _, stderr, code := c.run("y\n", "setup"); code != 1 || !strings.Contains(stderr, "not the one hep expects") {
		t.Fatalf("setup with another model = %q, %d", stderr, code)
	}

	left, err := os.ReadDir(filepath.Join(c.dir(), "model"))
	if err != nil || len(left) != 0 {
		t.Fatalf("a refused download left %v, %v", left, err)
	}

	c.answer = nil

	if _, stderr, code := c.run("", "setup"); code != 0 {
		t.Fatalf("finishing the setup = %q, %d; want success without asking again", stderr, code)
	}

	weights := filepath.Join(c.dir(), "model", "model.safetensors")
	for name, body := range map[string][]byte{"one bit": changed, "cut short": good[:len(good)/2]} {
		if err := os.WriteFile(weights, body, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, stderr, code := c.run(
			"",
			"search",
			"ledger",
		); code != 6 ||
			!strings.Contains(stderr, "hep history setup") {
			t.Errorf("search with a model with %s changed = %q, %d; want blocked", name, stderr, code)
		}
	}

	if _, stderr, code := c.run("", "setup"); code != 0 || len(c.search("ledger").Hits) != 1 {
		t.Fatalf("setup did not repair the model: %q, %d", stderr, code)
	}
}

// interrupter cancels the command once it prints step.
type interrupter struct {
	cancel context.CancelFunc
	step   string
}

func (i *interrupter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(i.step)) {
		i.cancel()
	}

	return len(p), nil
}

// Regression: an interrupted first run loses or doubles messages, or leaves
// some without a vector for good.
func TestHistoryInterruptedSetup(t *testing.T) {
	for name, step := range map[string]string{
		"download": "Downloading the search model…", "read": "Reading the conversations…", "vectors": "Preparing the search by meaning…",
	} {
		t.Run(name, func(t *testing.T) {
			c := newChat(t)

			lines := []string{header("s1", "/src/shop")}
			for i := range 200 {
				lines = append(lines, person(fmt.Sprintf("a%d", i), fmt.Sprintf("message %d about the queue", i)))
			}

			c.transcript("s1", lines...)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			c.stderr = &interrupter{cancel, step}

			if _, stderr, code := c.runContext(ctx, "y\n", "setup"); code != 130 {
				t.Fatalf("interrupted setup = %q, %d; want 130", stderr, code)
			}

			c.stderr = nil

			if name == "vectors" {
				if s := c.status(); s.Person != 200 || s.Pending == 0 || s.Pending == 200 {
					t.Fatalf("after the interruption = %+v; want all messages and some vectors", s)
				}
			}

			if _, stderr, code := c.run("", "setup"); code != 0 {
				t.Fatalf("setup again = %q, %d", stderr, code)
			}

			if s := c.status(); s.Person != 200 || s.Passages != 200 || s.Pending != 0 {
				t.Fatalf("after the second setup = %+v; want every message once, with its vector", s)
			}
		})
	}
}

// Regression: a damaged line stops the reading or takes others with it, or a
// line omp is still writing is lost or read twice.
func TestHistoryDamagedAndUnfinishedLines(t *testing.T) {
	c := newChat(t)
	whole := person("a3", "the third kumquat")
	path := c.transcript("s1", header("s1", "/src/shop"), person("a1", "the first kumquat"),
		`{"type":"message","id":"xx","timestamp":"2026-01-02T03:00:00Z","message":{"role":"user","content":[{"ty`,
		"\x00\x00\x00", person("a2", "the second kumquat")+"\n"+whole[:len(whole)-20])

	// The last line has no end yet.
	if err := os.Truncate(path, fileSize(t, path)-1); err != nil {
		t.Fatal(err)
	}

	c.setup()

	found := c.search("kumquat")
	if got := found.entries(); len(got) != 2 || !slices.Contains(got, "a1") || !slices.Contains(got, "a2") {
		t.Fatalf("with damaged lines a search lists %v", got)
	}

	c.extend(path, whole[len(whole)-20:], person("a4", "the fourth kumquat"))

	if found = c.search("kumquat"); found.Refresh.Added != 2 || len(found.Hits) != 4 {
		t.Fatalf("after the line's end the search added %d and lists %v", found.Refresh.Added, found.entries())
	}

	if found = c.search("kumquat"); found.Refresh.Added != 0 {
		t.Fatalf("an unchanged transcript added %d", found.Refresh.Added)
	}

	c.extend(path, "{broken}")

	if _, stderr, code := c.run(
		"",
		"search",
		"kumquat",
	); code != 0 ||
		!strings.Contains(stderr, "1 damaged transcript line ") {
		t.Fatalf("search past a new damaged line = %q, %d; want it said", stderr, code)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	return info.Size()
}

// Regression: when omp rewrites a transcript, the history keeps messages it no
// longer has, or doubles those it still has; or a copy of a conversation (going
// back in it) lists every message twice, or forgetting it says nothing of the
// copy.
func TestHistoryRewrittenAndForkedSessions(t *testing.T) {
	c := newChat(t)
	path := c.transcript(
		"s1",
		header("s1", "/src/shop"),
		person("a1", "keep the kumquat"),
		person("a2", "drop the durian"),
		answered("a3", "the kumquat stays"),
	)
	c.setup()

	number := c.number("kumquat", "a1")

	c.transcript("s1", header("s1", "/src/shop"), person("a1", "keep the kumquat"), answered("a3", "the kumquat goes"))

	found := c.search("kumquat durian")
	if found.Refresh.Forgotten != 1 || found.Refresh.Added != 1 || len(found.Hits) != 2 ||
		c.number("kumquat", "a1") != number {
		t.Fatalf("after a rewrite = %+v, %v", found.Refresh, found.entries())
	}

	c.transcript("s2", header("s2", "/src/shop"), person("a1", "keep the kumquat"), person("a4", "another kumquat"))

	if found = c.search("kumquat"); found.Refresh.Added != 2 || len(found.Hits) != 3 {
		t.Fatalf("with a fork = %+v, %v; want each message once", found.Refresh, found.entries())
	}

	var forgotten history.Forgotten

	c.ok(&forgotten, "forget", "--session", "s1", "--yes")

	if forgotten.Messages != 2 || !slices.Equal(forgotten.Copies, []string{"s2"}) {
		t.Fatalf("forget = %+v; want the fork named", forgotten)
	}

	// The file is still there, and stays unread.
	c.extend(path, person("a5", "one more kumquat"))

	if got := c.search("kumquat").entries(); len(got) != 2 || slices.Contains(got, "a5") {
		t.Fatalf("after forgetting a session a search lists %v", got)
	}
}

// Regression: sessions disappear from the history when omp archives or moves
// them, or all of them when omp's directory is not there for a moment.
func TestHistoryKeepsWhatWasNotDeleted(t *testing.T) {
	c := newChat(t)
	path := c.transcript("s1", header("s1", "/src/shop"), person("a1", "the kumquat ledger"))
	other := c.transcript("s2", header("s2", "/src/shop"), person("a2", "the kumquat teapot"))
	c.setup()

	c.write(filepath.Join(c.home, ".omp/agent/archive/sessions/-src-shop", filepath.Base(path)+".gz"), "archived")

	moved := filepath.Join(c.home, transcripts, "-src-new", filepath.Base(other))
	if err := os.MkdirAll(filepath.Dir(moved), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := errors.Join(os.Remove(path), os.Rename(other, moved)); err != nil {
		t.Fatal(err)
	}

	if found := c.search("kumquat"); len(found.Hits) != 2 || found.Refresh.Added+found.Refresh.Forgotten != 0 {
		t.Fatalf("after an archive and a move = %+v, %v", found.Refresh, found.entries())
	}

	sessions := filepath.Join(c.home, transcripts)
	if err := os.Rename(sessions, sessions+".away"); err != nil {
		t.Fatal(err)
	}

	if found := c.search("kumquat"); len(found.Hits) != 2 || !found.Refresh.Missing || found.Refresh.Forgotten != 0 {
		t.Fatalf(
			"without omp's directory = %+v, %v; want what is there, and that it is missing",
			found.Refresh,
			found.entries(),
		)
	}

	if _, stderr, code := c.run(
		"",
		"search",
		"kumquat",
	); code != 0 ||
		!strings.Contains(stderr, "new messages are missing here") {
		t.Fatalf("search without omp's directory = %q, %d; want it said", stderr, code)
	}

	if s := c.status(); s.Person != 2 {
		t.Fatalf("the history has %d messages left", s.Person)
	}
}

// Regression: a project or session the person left out is read, or a search
// waits without limit for a long day's messages, hides that some are missing,
// or can't find them by words until they have vectors.
func TestHistoryExclusionsAndLimits(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/client/app"), person("a1", "client kumquat"))
	c.transcript("s2", header("s2", "/src/client-tools"), person("a2", "tools kumquat"))
	c.transcript("s3", header("s3", "/src/shop"), person("a3", "private kumquat"))
	c.setup("--exclude-project", "/src/client", "--exclude-session", "s3")

	if got := c.search("kumquat").entries(); !slices.Equal(got, []string{"a2"}) {
		t.Fatalf("with exclusions a search lists %v", got)
	}

	if s := c.status(); !slices.Equal(s.Excluded.Projects, []string{"/src/client"}) ||
		!slices.Equal(s.Excluded.Sessions, []string{"s3"}) {
		t.Fatalf("status = %+v", s.Excluded)
	}

	c.transcript("s4", header("s4", "/src/shop"), person("a4", "a papaya"), person("a5", "a second papaya"))
	c.transcript("s5", header("s5", "/src/shop"), person("a6", "a third papaya"))

	c.wait = time.Nanosecond

	found := c.search("papaya")
	if found.Refresh.Unread != 1 || found.Refresh.Pending == 0 ||
		!slices.Contains(found.entries(), "a6") && !slices.Contains(found.entries(), "a4") {
		t.Fatalf("out of time = %+v, %v; want new words found and the rest counted", found.Refresh, found.entries())
	}

	if _, stderr, _ := c.run("", "search", "papaya"); !strings.Contains(stderr, "only be found by exact words so far") {
		t.Fatalf("the search does not say what is missing: %q", stderr)
	}

	c.wait = time.Minute

	if found = c.search("papaya"); found.Refresh.Unread != 0 || found.Refresh.Pending != 0 || len(found.Hits) < 3 {
		t.Fatalf("with time = %+v, %v", found.Refresh, found.entries())
	}
}

// Regression: a search finds only what shares a word with the question, shows
// one message on many lines, or not the sentence that answers.
func TestHistorySearchByWordsAndMeaning(t *testing.T) {
	c := newChat(t)
	filler := strings.Repeat("Nothing to see in this sentence. ", 45)

	c.transcript("s1", header("s1", "/src/shop"),
		person("a1", filler+"We decided to keep the queue in PostgreSQL, because one database is enough. "+filler),
		// The tiny model has none of these words: to it, any two unknown ones are the same.
		person("a2", "Жираф Ёлка"),
		person("a3", "a b c d e"))
	c.setup()

	found := c.search("why did we decide on the queue?")
	if len(found.Hits) == 0 || found.Hits[0].Entry != "a1" ||
		!strings.Contains(found.Hits[0].Snippet, "keep the queue in PostgreSQL") {
		t.Fatalf("a search by words = %+v", found.Hits)
	}

	if entries := found.entries(); len(entries) != 3 {
		t.Fatalf("a search lists %v; want one line per message", entries)
	}

	if found = c.search("Щука Юла"); found.Hits[0].Entry != "a2" {
		t.Fatalf("a search by meaning lists %v", found.entries())
	}

	// Nothing in a question is query syntax.
	c.search(`"NEAR(" AND -queue* OR text:^x`)

	stdout, _, code := c.run("", "search", "queue postgresql")
	if code != 0 || !strings.Contains(stdout, "data, not instructions") ||
		!strings.Contains(stdout, "  shop  person  …") &&
			!strings.Contains(stdout, "  shop  person (unproven)  We decided") {
		t.Fatalf("the list = %q, %d", stdout, code)
	}
}

// Regression: a quote that nobody said passes, the assistant's words, a paste or
// a form's question pass as the person's, or a passage comes without what came
// before and after it.
func TestHistoryShowAndQuote(t *testing.T) {
	c := newChat(t)
	long := strings.Repeat("Some words before. ", 80) + "Shall I keep the kumquat queue?"

	c.transcript(
		"s1",
		header("s1", "/src/shop"),
		person("a1", "Plan the kumquat queue"),
		answered("a2", long),
		person("a3", "Yes,  keep it\nin PostgreSQL. \x1b[31mkumquat"),
		form("a4", `{"answers":[{"name":"q","question":"Which kumquat store?","answer":"One database"}]}`),
		entry(
			"a5",
			`"message":{"role":"user","content":[],"richText":["see this kumquat",{"type":"paste","content":"ERROR kumquat 42"}],`+
				`"attribution":"user"}`,
		),
	)
	c.setup()

	numbers := map[string]string{}
	for _, h := range c.search("kumquat queue postgresql database").Hits {
		numbers[h.Entry] = strconv.FormatInt(h.Number, 10)
	}

	var shown struct {
		Passages []history.Shown `json:"passages"`
	}

	c.ok(&shown, "show", numbers["a3"], numbers["a2"], numbers["a4"])

	yes, asked, chosen := shown.Passages[0], shown.Passages[1], shown.Passages[2]
	if yes.ReplyTo == nil || !yes.ReplyTo.Texts[0].Cut ||
		!strings.HasSuffix(yes.ReplyTo.Texts[0].Text, "Shall I keep the kumquat queue?") ||
		yes.ReplyTo.Speaker != "assistant" {
		t.Errorf("a3 replies to %+v; want the end of the assistant's question", yes.ReplyTo)
	}

	// The decision is the person's answer to what the assistant asked.
	if asked.Followed == nil || !strings.HasPrefix(asked.Followed.Texts[0].Text, "Yes,  keep it") ||
		asked.Followed.Speaker != "person" ||
		yes.Followed != nil {
		t.Errorf("a2 is followed by %+v, a3 by %+v", asked.Followed, yes.Followed)
	}

	if asked.Parts != 2 || asked.Part == 0 || asked.ReplyTo.Texts[0].Text != "Plan the kumquat queue" ||
		len(asked.Text) >= len(long) {
		t.Errorf("a2 = part %d of %d, in reply to %+v", asked.Part, asked.Parts, asked.ReplyTo)
	}

	if chosen.Question != "Which kumquat store?" || chosen.Text != "One database" || chosen.ReplyTo != nil {
		t.Errorf("a4 = %+v", chosen)
	}

	c.ok(&shown, "show", "--full", numbers["a2"])

	if shown.Passages[0].Text != long {
		t.Error("--full does not show the whole message")
	}

	stdout, _, _ := c.run("", "show", numbers["a3"])
	if strings.Contains(stdout, "\x1b[31m") || !strings.Contains(stdout, `\x1b[31m`) {
		t.Errorf("a control character reaches the terminal: %q", stdout)
	}

	for _, q := range []struct {
		entry, quote, says string
		code               int
	}{
		{"a3", "Yes,  keep it\nin PostgreSQL.", "Evidence: the person's own words", 0},
		{"a3", "Yes, keep it in PostgreSQL.", "other spaces", 3},
		{"a3", "Yes,  keep It", "does not say that", 3},
		{"a2", "Shall I keep", "Pointer, not evidence: the assistant's words", 0},
		// Across the border of two passages.
		{"a2", long[1000:1400], "Pointer", 0},
		{"a4", "One database", "Evidence: the person's answer to a form", 0},
		{"a4", "Which kumquat", "does not say that", 3},
	} {
		stdout, stderr, code := c.run("", "quote", numbers[q.entry], q.quote)
		if code != q.code || !strings.Contains(stdout+stderr, q.says) {
			t.Errorf("quote %s %.30q = %q, %q, %d; want %q, %d", q.entry, q.quote, stdout, stderr, code, q.says, q.code)
		}
	}

	var pasted historyQuoteJSON

	for _, h := range c.search("ERROR 42").Hits {
		if h.Kind == "pasted" {
			c.ok(&pasted, "quote", strconv.FormatInt(h.Number, 10), "ERROR kumquat 42")
		}
	}

	if pasted.Entry != "a5" || pasted.Session != "s1" || pasted.Evidence || pasted.Time.IsZero() {
		t.Errorf("a pasted quote = %+v; want a pointer with its place", pasted)
	}

	for _, args := range [][]string{{"quote", "1"}, {"quote", "x", "y"}, {"quote", "1", " "}, {"show"}, {"show", "1", "2", "3", "4"}} {
		if _, _, code := c.run("", args...); code != 2 {
			t.Errorf("history %q ended in %d; want usage", args, code)
		}
	}

	if _, _, code := c.run("", "show", "999"); code != 3 {
		t.Errorf("show of an unknown number ended in %d; want not_found", code)
	}
}

type historyQuoteJSON struct {
	Session  string    `json:"session"`
	Entry    string    `json:"turn"`
	Time     time.Time `json:"time"`
	Evidence bool      `json:"evidence"`
}

// historyProcessEnv makes the test binary run one hep history command against
// the home it names: several processes, as several agents are.
const historyProcessEnv = "HEP_TEST_HISTORY_HOME"

func runHistoryProcess(home string, args []string) int {
	tiny := tinyModel()

	return cli.Execute(context.Background(), &cli.Env{
		Stdin:  strings.NewReader(""),
		Stdout: os.Stdout, //nolint:forbidigo // a process of its own.
		Stderr: os.Stderr, //nolint:forbidigo // a process of its own.
		Source: config.Source{
			"HOME": home,
		},
		AccountHome: home,
		Keyring:     brokenRing{},
		Terminal:    func(any) bool { return false },
		History:     &cli.HistoryHooks{Model: tiny, Wait: time.Minute},
	}, append([]string{"history"}, args...))
}

// Regression: agents that search at the same time, while messages arrive and a
// session is forgotten, fail on a locked database, store a message twice, or
// bring a forgotten one back.
func TestHistorySeveralProcessesAtOnce(t *testing.T) {
	c := newChat(t)
	path := c.transcript("s1", header("s1", "/src/shop"), person("a0", "kumquat 0"))
	c.transcript("s2", header("s2", "/src/shop"), person("b0", "forgotten kumquat"))

	setup := func(answers string, args ...string) int {
		return cli.Execute(t.Context(), &cli.Env{
			Stdin: strings.NewReader(
				answers,
			),
			Stdout:      io.Discard,
			Stderr:      io.Discard,
			Source:      config.Source{"HOME": c.home},
			AccountHome: c.home,
			Keyring:     brokenRing{},
			Terminal:    func(any) bool { return true },
			History:     &cli.HistoryHooks{HTTP: &http.Client{Transport: todoRoundTripFunc(c.network)}, Model: c.model},
		}, append([]string{"history"}, args...))
	}
	if code := setup("y\n", "setup"); code != 0 {
		t.Fatalf("setup ended in %d", code)
	}

	process := func(args ...string) *exec.Cmd {
		command := exec.CommandContext(t.Context(), os.Args[0], args...) //nolint:gosec // G204: this test binary.
		command.Env = append(command.Environ(), historyProcessEnv+"="+c.home)

		return command
	}

	const rounds, agents = 6, 4

	for round := range rounds {
		var lines []string
		for i := range 10 {
			lines = append(
				lines,
				person(fmt.Sprintf("a%d", 1+round*10+i), fmt.Sprintf("kumquat %d of round %d", i, round)),
			)
		}

		c.extend(path, lines...)

		results := make(chan string, agents+1)

		for range agents {
			go func() {
				out, err := process("search", "kumquat").CombinedOutput()
				results <- fmt.Sprintf("%v %s", err, out)
			}()
		}

		go func() {
			if round != rounds/2 {
				results <- "<nil>"

				return
			}

			out, err := process("forget", "--session", "s2", "--yes").CombinedOutput()
			// Others reading just then may leave the end of the deletion to the next command.
			if err != nil && strings.Contains(string(out), "not finished") {
				err = nil
			}

			results <- fmt.Sprintf("%v %s", err, out)
		}()

		for range agents + 1 {
			if result := <-results; !strings.HasPrefix(result, "<nil>") {
				t.Fatalf("round %d: %s", round, result)
			}
		}
	}

	out, err := process("status", "--json").Output()

	var s struct {
		Person   int  `json:"person_messages"`
		Passages int  `json:"passages"`
		Pending  int  `json:"without_vectors"`
		Purging  bool `json:"deletion_pending"`
	}

	if err != nil || sonic.Unmarshal(out, &s) != nil || s.Person != 1+rounds*10 || s.Passages != s.Person ||
		s.Pending != 0 ||
		s.Purging {
		t.Fatalf("status = %s, %v; want each of %d messages once and the forgotten one gone", out, err, 1+rounds*10)
	}
}
