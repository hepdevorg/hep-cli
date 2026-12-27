package cli_test

import (
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/config"
)

// said puts a session with one message in a profile of omp's.
func (c *chat) said(profile, id, entry, text string) string {
	c.t.Helper()

	agent := filepath.Join(c.home, ".omp", "profiles", profile, "agent")
	if profile == "default" {
		agent = filepath.Join(c.home, ".omp", "agent")
	}

	path := filepath.Join(agent, "sessions", "-src-shop", id+".jsonl")
	c.write(path, header(id, "/src/shop")+"\n"+person(entry, text)+"\n")

	return path
}

// asker runs history commands in this process, or through a background one.
type asker struct {
	*chat

	hep func(args ...string) (stdout, stderr string, code int)
}

func bothWays(t *testing.T, test func(t *testing.T, a asker)) {
	t.Helper()

	t.Run("here", func(t *testing.T) {
		c := newChat(t)
		test(t, asker{c, func(args ...string) (string, string, int) { return c.run("", args...) }})
	})
	t.Run("background", func(t *testing.T) {
		m := newMachine(t)
		test(t, asker{m.chat, m.hep})
	})
}

func (a asker) lists(question string) []string {
	a.t.Helper()

	stdout, stderr, code := a.hep("search", question)
	if code != 0 {
		a.t.Fatalf("search in %q = %q, %q, %d", a.profile, stdout, stderr, code)
	}

	var found []string

	for line := range strings.Lines(stdout) {
		if number, _, ok := strings.Cut(line, "  "); ok && strings.Contains(line, "kumquat") {
			found = append(found, number)
		}
	}

	return found
}

// Regression: an agent in one profile finds, shows, quotes, counts or forgets what
// was said in another one.
func TestHistoryProfilesAreSeparate(t *testing.T) {
	bothWays(t, func(t *testing.T, a asker) {
		a.said("default", "s1", "a1", "default kumquat")
		a.said("hep", "s2", "a2", "hep kumquat")
		a.said("client", "s3", "a3", "client kumquat")
		// The same message in two profiles, as a copied session has it.
		a.said("client", "s4", "a5", "copied kumquat")
		a.said("hep", "s4", "a5", "copied kumquat")

		a.profile = "client"
		if got := a.lists("client kumquat"); len(got) != 2 {
			t.Fatalf("the client's profile lists %v", got)
		}

		hidden := a.lists("client kumquat")
		_, unknown, _ := a.hep("show", "99999")

		a.profile = "hep"
		if got := a.lists(
			"client kumquat",
		); len(got) != 2 ||
			slices.ContainsFunc(hidden, func(n string) bool { return slices.Contains(got, n) }) {
			t.Fatalf("hep's profile lists %v, the client's are %v", got, hidden)
		}

		for _, n := range hidden {
			for _, args := range [][]string{{"show", n}, {"quote", n, "kumquat"}, {"show", n, "--json"}} {
				if stdout, stderr, code := a.hep(args...); code != 3 || stdout != "" ||
					args[len(args)-1] != "--json" && stderr != unknown {
					t.Errorf(
						"history %v in another profile = %q, %q, %d; want what a number of nothing gets",
						args,
						stdout,
						stderr,
						code,
					)
				}
			}
		}

		if stdout, _, _ := a.hep("search", "copied kumquat"); strings.Contains(stdout, "also in") {
			t.Errorf("it says that another profile has a copy: %q", stdout)
		}

		if stdout, _, _ := a.hep(
			"status",
		); strings.Contains(stdout, "client") ||
			!strings.Contains(stdout, "Holds      2 messages") {
			t.Errorf("status in hep's profile = %s", stdout)
		}

		for _, args := range [][]string{{"--session", "s3"}, {"--project", "/src/shpo"}} {
			_, stderr, code := a.hep(append([]string{"forget", "--yes"}, args...)...)
			if code != 3 || strings.Contains(stderr, "client") {
				t.Errorf("forget %v = %q, %d", args, stderr, code)
			}
		}

		if _, stderr, code := a.hep(
			"search",
			"kumquat",
			"--profile",
			"client",
		); code != 6 ||
			!strings.Contains(stderr, "linked_profiles") {
			t.Errorf("another profile by name = %q, %d", stderr, code)
		}

		// Linked, both see each other; the third stays apart.
		a.configure("linked_profiles:\n  - [omp/hep, omp/default]\n")

		if got := a.lists("client kumquat"); len(got) != 3 {
			t.Errorf("linked to the default profile it lists %v", got)
		}

		a.profile = "default"
		if got := a.lists("client kumquat"); len(got) != 3 {
			t.Errorf("the default profile lists %v", got)
		}

		a.profile = "client"
		if got := a.lists("client kumquat"); !slices.Equal(got, hidden) {
			t.Errorf("the client's profile lists %v; want %v", got, hidden)
		}

		if stdout, _, _ := a.hep(
			"search",
			"kumquat",
			"--profile",
			"omp/client",
		); !strings.Contains(
			stdout,
			"client kumquat",
		) {
			t.Errorf("its own profile by name = %q", stdout)
		}
	})
}

// Regression: who asks is not told apart by the environment harnesses give.
func TestHistoryWhoAsks(t *testing.T) {
	c := newChat(t)
	c.said("default", "s1", "a1", "default kumquat")
	c.said("hep", "s2", "a2", "hep kumquat")
	c.setup()

	agent := filepath.Join(c.home, ".omp", "profiles", "hep", "agent")

	for name, who := range map[string]struct {
		env    config.Source
		person bool
		want   []string
		code   int
	}{
		"omp's own directory":        {config.Source{"OMPCODE": "1", "CLAUDECODE": "1", "PI_CODING_AGENT_DIR": agent}, false, []string{"a2"}, 0},
		"omp's default profile":      {config.Source{"OMPCODE": "1"}, false, []string{"a1"}, 0},
		"an unknown agent directory": {config.Source{"OMPCODE": "1", "PI_CODING_AGENT_DIR": "/elsewhere"}, false, nil, 6},
		"Claude Code":                {config.Source{"CLAUDECODE": "1"}, true, nil, 6},
		"Claude Code inside omp":     {config.Source{"OMPCODE": "1", "CLAUDE_CODE_SESSION_ID": "x"}, false, nil, 6},
		"Pi":                         {config.Source{"PI_CODING_AGENT_DIR": "/home/x/.pi/agent"}, false, nil, 6},
		"a person's terminal":        {config.Source{}, true, []string{"a1", "a2"}, 0},
		"a script":                   {config.Source{}, false, nil, 2},
	} {
		who.env["HOME"] = c.home
		c.env = who.env

		answers := ""
		if who.person {
			answers = "y\n"
		}

		stdout, stderr, code := c.run(answers, "search", "kumquat")

		var got []string

		for _, entry := range []string{"default", "hep"} {
			if strings.Contains(stdout, entry+" kumquat") {
				got = append(got, map[string]string{"default": "a1", "hep": "a2"}[entry])
			}
		}

		if code != who.code || !slices.Equal(got, who.want) {
			t.Errorf("%s = %v, %q, %d; want %v, %d", name, got, stderr, code, who.want, who.code)
		}

		if len(who.want) == 2 && !strings.Contains(stdout, "(omp/hep)") {
			t.Errorf("%s: the list does not say whose each is: %q", name, stdout)
		}
	}

	c.env = config.Source{"HOME": c.home}

	if stdout, _, code := c.run(
		"",
		"search",
		"kumquat",
		"--profile",
		"hep",
	); code != 0 ||
		strings.Contains(stdout, "default kumquat") {
		t.Errorf("a script that names a profile = %q, %d", stdout, code)
	}

	if _, stderr, code := c.run("", "search", "kumquat", "--profile", "nobody"); code != 3 {
		t.Errorf("an unknown profile = %q, %d", stderr, code)
	}
}

// Regression: a mistake in history.yaml reads everything; or a change waits for
// the next start, or leaves what it leaves out in the index.
func TestHistoryConfiguration(t *testing.T) {
	bothWays(t, func(t *testing.T, a asker) {
		a.said("default", "s1", "a1", "default kumquat")
		client := filepath.Join(a.home, "src", "client")
		a.transcript("s2", header("s2", filepath.Join(client, "app")), person("a2", "client kumquat"))

		for name, text := range map[string]string{
			"an unknown key":       "exclude_project: [/src/client]\n",
			"no YAML":              "exclude_projects: [\n",
			"another type":         "exclude_projects: /src/client\n",
			"two documents":        "enabled: true\n---\nenabled: false\n",
			"an unknown harness":   "harnesses:\n  exclude: [clod]\n",
			"a bare profile":       "linked_profiles: [[hep, hep-qa]]\n",
			"a relative path":      "exclude_projects: [src/client]\n",
			"it is turned off":     "enabled: false\n",
			"an unknown sub-key":   "harnesses:\n  excluded: [omp]\n",
			"a group of one":       "linked_profiles: [[omp/hep]]\n",
			"a key written twice":  "enabled: true\nenabled: false\n",
			"a misspelled project": "exclude_projects: [~/src/clinet]\n",
			"a pattern":            "exclude_projects: [~/src/cl*]\n",
			"home as a null":       "exclude_projects:\n  - ~\n",
			"no value":             "enabled:\n",
			"an empty file":        "\n",
			"an empty list":        "exclude_projects:\n#  - ~/src/client\n",
		} {
			a.configure(text)

			if stdout, stderr, code := a.hep(
				"search",
				"kumquat",
			); code != 6 || stdout != "" ||
				!strings.Contains(stderr, "history.yaml") {
				t.Errorf("%s: search = %q, %q, %d; want nothing read", name, stdout, stderr, code)
			}

			if stdout, _, code := a.hep("status"); code != 0 || !strings.Contains(stdout, "history.yaml") {
				t.Errorf("%s: status = %q, %d", name, stdout, code)
			}
		}

		if _, err := os.Stat(a.dir()); !os.IsNotExist(err) {
			t.Fatalf("a wrong configuration left files: %v", err)
		}

		a.configure("# nothing yet\n")

		numbers := a.lists("client kumquat")
		if len(numbers) != 2 {
			t.Fatalf("a search lists %v", numbers)
		}

		mine := ""

		for _, n := range numbers {
			if stdout, _, _ := a.hep("show", n); strings.Contains(stdout, "client kumquat") {
				mine = n
			}
		}

		// A mistake stops what runs already.
		a.configure("exclude_projets: []\n")

		if stdout, _, code := a.hep("show", mine); code != 6 || stdout != "" {
			t.Errorf("show with a wrong configuration = %q, %d", stdout, code)
		}

		// The very next answer has the change, whichever it is, and the text is gone.
		a.configure("exclude_projects:\n  - ~/src/client\n")

		if stdout, stderr, code := a.hep("show", mine); code != 3 || stdout != "" {
			t.Errorf("show of what was just left out = %q, %q, %d", stdout, stderr, code)
		}

		if a.plain && strings.Contains(a.inside(), "client kumquat") {
			t.Error("what was left out is still in the files")
		}

		if got := a.lists("client kumquat"); len(got) != 1 {
			t.Errorf("a search lists %v", got)
		}

		if s := a.status(); !slices.Equal(s.Excluded.Projects, []string{client}) {
			t.Errorf("status lists %v as left out", s.Excluded.Projects)
		}

		a.configure("")

		if got := a.lists("client kumquat"); len(got) != 2 {
			t.Errorf("no longer left out, a search lists %v", got)
		}

		a.configure("harnesses:\n  exclude: [omp]\n")

		if _, _, code := a.hep("show", mine); code == 0 || a.plain && strings.Contains(a.inside(), "umquat") {
			t.Errorf("with omp left out show ended in %d", code)
		}
	})
}

// Regression: someone who chose one profile with `hep history setup`, which
// promised to read no other, has all of them read after the update; or what they
// left out is read, or a number they noted down names another passage.
func TestHistoryOfTheFirstVersion(t *testing.T) {
	old := func(t *testing.T) *chat {
		t.Helper()

		c := newChat(t)
		c.plain = true
		c.profile = "hep"
		c.said("hep", "s2", "a2", "hep kumquat")
		c.write(filepath.Join(c.home, ".omp/profiles/hep/agent/sessions/-src-client/s1.jsonl"),
			header("s1", "/src/client")+"\n"+person("a1", "client kumquat")+"\n")
		c.said("hep", "s3", "a3", "private kumquat")
		c.said("default", "s4", "a4", "default kumquat")
		c.install()
		c.firstVersion()

		return c
	}

	t.Run("the choice and the exclusions stay", func(t *testing.T) {
		c := old(t)

		stdout, stderr, code := c.run("", "search", "kumquat")
		if code != 0 || !strings.Contains(stdout, "hep kumquat") || strings.Count(stdout, "kumquat") != 1 {
			t.Fatalf("a search = %q, %q, %d; want the chosen profile without what was left out", stdout, stderr, code)
		}

		if !strings.Contains(stderr, "omp/hep only, as you chose") || !strings.Contains(stderr, "under profiles") {
			t.Errorf("it does not say what it reads and how to widen that: %q", stderr)
		}

		if _, stderr, _ = c.run("", "search", "kumquat"); strings.Contains(stderr, "as you chose") {
			t.Errorf("it says so again: %q", stderr)
		}

		inside := c.inside()
		for _, word := range []string{"an old durian", "default kumquat", "client kumquat", "private kumquat"} {
			if strings.Contains(inside, word) {
				t.Errorf("%q is in the files", word)
			}
		}

		if number := c.search("kumquat").Hits[0].Number; number <= 2 {
			t.Errorf("a passage has the old number %d", number)
		}

		if s := c.status(); !slices.Equal(s.Excluded.Projects, []string{"/src/client"}) ||
			!slices.Equal(s.Excluded.Sessions, []string{"s3"}) {
			t.Errorf("status lists %+v", s.Excluded)
		}

		if stdout, _, _ = c.run("", "status"); !strings.Contains(stdout, "only omp/hep, as chosen") {
			t.Errorf("status does not say the limit: %q", stdout)
		}

		// The person widens it.
		c.profile = "default"
		if _, _, code = c.run("", "search", "kumquat"); code != 6 {
			t.Errorf("another profile's search ended in %d; want it refused", code)
		}

		c.configure("profiles: [all]\n")

		if found := c.search("kumquat"); !slices.Equal(found.entries(), []string{"a4"}) {
			t.Errorf("widened, the default profile lists %v", found.entries())
		}
	})

	t.Run("off and on keep the choice", func(t *testing.T) {
		c := old(t)

		if _, stderr, code := c.run("", "off", "--yes"); code != 0 {
			t.Fatalf("off = %q, %d", stderr, code)
		}

		if _, stderr, code := c.run("y\n", "on"); code != 0 {
			t.Fatalf("on = %q, %d", stderr, code)
		}

		if found := c.search(
			"kumquat",
		); !slices.Equal(found.entries(), []string{"a2"}) ||
			strings.Contains(c.inside(), "default kumquat") {
			t.Errorf("after off and on a search lists %v", found.entries())
		}
	})

	t.Run("a choice that is lost reads nothing", func(t *testing.T) {
		c := old(t)
		c.sql("UPDATE setting SET value='/elsewhere/sessions' WHERE name='sessions'")

		for range 2 {
			if stdout, stderr, code := c.run(
				"",
				"search",
				"kumquat",
			); code != 6 || stdout != "" ||
				!strings.Contains(stderr, "which omp profile you chose") {
				t.Fatalf("a search = %q, %q, %d; want nothing read, and why", stdout, stderr, code)
			}
		}

		c.run("", "off", "--yes")
		c.run("y\n", "on")

		if _, stderr, code := c.run(
			"",
			"search",
			"kumquat",
		); code != 6 ||
			!strings.Contains(stderr, "which omp profile you chose") {
			t.Errorf("after off and on a search = %q, %d", stderr, code)
		}

		c.configure("profiles: [omp/hep]\n")

		if found := c.search("kumquat"); !slices.Equal(found.entries(), []string{"a2"}) {
			t.Errorf("with a profile named a search lists %v", found.entries())
		}
	})

	t.Run("a history begun later knows the choice", func(t *testing.T) {
		for name, lose := range map[string]func(c *chat){
			"deleted": func(c *chat) {
				if err := os.Remove(c.dir() + "-settings.json"); err != nil {
					t.Fatal(err)
				}
			},
			"damaged, off and on": func(c *chat) {
				c.write(c.dir()+"-settings.json", "{")
				c.run("", "off", "--yes")
				c.run("y\n", "on")
			},
		} {
			c := old(t)
			c.run("", "off", "--yes")
			c.run("y\n", "on")
			c.search("kumquat")
			lose(c)

			c.profile = "default"
			if stdout, stderr, code := c.run(
				"",
				"search",
				"kumquat",
			); code != 6 || stdout != "" {
				t.Errorf("%s: another profile's search = %q, %q, %d", name, stdout, stderr, code)
			}

			c.profile = "hep"
			if found := c.search(
				"kumquat",
			); !slices.Equal(found.entries(), []string{"a2"}) ||
				strings.Contains(c.inside(), "default kumquat") {
				t.Errorf("%s: the chosen profile lists %v", name, found.entries())
			}
		}
	})

	t.Run("someone deletes what the history goes by", func(t *testing.T) {
		c := old(t)
		c.run("", "off", "--yes")

		if err := os.Remove(c.dir() + "-settings.json"); err != nil {
			t.Fatal(err)
		}

		c.run("y\n", "on")

		if stdout, stderr, code := c.run("", "search", "kumquat"); code != 6 || stdout != "" {
			t.Errorf("a search = %q, %q, %d; want nothing read", stdout, stderr, code)
		}
	})

	t.Run("a choice that is lost stays unknown", func(t *testing.T) {
		c := old(t)
		c.sql("UPDATE setting SET value='/elsewhere/sessions' WHERE name='sessions'")
		c.configure("profiles: [omp/hep]\n")
		c.search("kumquat")
		c.configure("")

		if stdout, stderr, code := c.run(
			"",
			"search",
			"kumquat",
		); code != 6 ||
			strings.Contains(c.inside(), "default kumquat") {
			t.Errorf("without the profile named a search = %q, %q, %d", stdout, stderr, code)
		}
	})
}

// firstVersion puts the database there that hep v0.1.39 made of a profile hep, with
// /src/client and the session s3 left out. testdata has it as that version wrote it.
func (c *chat) firstVersion() {
	c.t.Helper()

	file, err := os.Open(filepath.Join("testdata", "history-v0.1.39.db.gz"))
	if err != nil {
		c.t.Fatal(err)
	}

	defer file.Close() //nolint:errcheck // Only read.

	packed, err := gzip.NewReader(file)
	if err != nil {
		c.t.Fatal(err)
	}

	body, err := io.ReadAll(packed)
	if err != nil {
		c.t.Fatal(err)
	}

	c.write(filepath.Join(c.dir(), "history.db"), string(body))
	c.sql(
		"UPDATE setting SET value='" + filepath.Join(
			c.home,
			".omp/profiles/hep/agent/sessions",
		) + "' WHERE name='sessions'",
	)
}

// Regression: a profile that is not to be read is, or a misspelled one is taken for
// none.
func TestHistoryReadsTheProfilesNamed(t *testing.T) {
	c := newChat(t)
	c.plain = true
	c.said("default", "s1", "a1", "default kumquat")
	c.said("hep", "s2", "a2", "hep kumquat")
	c.setup()

	for _, text := range []string{"profiles: []\n", "profiles: [omp/hpe]\n", "profiles: [hep]\n", "profiles: [all, omp/hep]\n", "profiles: all\n"} {
		c.configure(text)

		if stdout, stderr, code := c.run("", "search", "kumquat"); code != 6 || stdout != "" {
			t.Errorf("%q: a search = %q, %q, %d; want nothing read", text, stdout, stderr, code)
		}
	}

	c.configure("profiles: [omp/hep]\n")

	if _, _, code := c.run("", "search", "kumquat"); code != 6 || strings.Contains(c.inside(), "default kumquat") {
		t.Errorf("a profile no longer read: a search ended in %d, or its text is still there", code)
	}

	c.profile = "hep"
	if found := c.search("kumquat"); !slices.Equal(found.entries(), []string{"a2"}) {
		t.Errorf("the profile that is read lists %v", found.entries())
	}
}

// Regression: a project that was left out and then deleted, with its
// conversations, is taken for a misspelled one, and nothing is read any more.
func TestHistoryRemembersAProjectThatIsGone(t *testing.T) {
	c := newChat(t)
	client := filepath.Join(c.home, "client")

	if err := os.Mkdir(client, 0o700); err != nil {
		t.Fatal(err)
	}

	c.transcript("s1", header("s1", "/src/shop"), person("a1", "a kumquat"))
	c.configure("exclude_projects: [~/client]\n")
	c.setup()

	if err := os.Remove(client); err != nil {
		t.Fatal(err)
	}

	if found := c.search("kumquat"); len(found.Hits) != 1 {
		t.Errorf("a search = %+v", found)
	}
}

// Regression: a command with other variables has another history.yaml, and reads
// what the person's leaves out; or a person can't move the file.
func TestHistoryGoesByOneConfiguration(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/client"), person("a1", "client kumquat"))
	c.transcript("s2", header("s2", "/src/shop"), person("a2", "shop kumquat"))
	c.configure("exclude_projects: [/src/client]\n")
	c.setup()

	c.env = config.Source{"HOME": c.home, "OMPCODE": "1", "XDG_CONFIG_HOME": filepath.Join(c.home, "elsewhere")}

	for _, args := range [][]string{{"search", "kumquat"}, {"forget", "--project", "/src/shop", "--yes"}, {"on"}} {
		if stdout, stderr, code := c.run("", args...); code != 6 || stdout != "" {
			t.Errorf("history %v with another configuration = %q, %q, %d", args, stdout, stderr, code)
		}
	}

	if stdout, _, code := c.run("", "status"); code != 0 || !strings.Contains(stdout, "XDG_CONFIG_HOME") {
		t.Errorf("status = %q, %d", stdout, code)
	}

	if _, stderr, code := c.run("y\n", "on"); code != 0 {
		t.Fatalf("on at a terminal = %q, %d", stderr, code)
	}

	if stdout, stderr, code := c.run(
		"",
		"search",
		"kumquat",
	); code != 0 ||
		!strings.Contains(stdout, "client kumquat") {
		t.Errorf("after the person moved it a search = %q, %q, %d", stdout, stderr, code)
	}
}

// Regression: a transcript that can't be read ends every profile's search, and
// tells whose it is; or what is stored of it goes.
func TestHistoryUnreadableTranscript(t *testing.T) {
	bothWays(t, func(t *testing.T, a asker) {
		if os.Getuid() == 0 {
			t.Skip("root reads everything")
		}

		first := a.said("client", "s1", "a1", "client kumquat")
		a.said("hep", "s2", "a2", "hep kumquat")

		a.profile = "client"
		if got := a.lists("kumquat"); len(got) != 1 {
			t.Fatalf("the client's profile lists %v", got)
		}

		// The background process may read just now: what comes there is shut already.
		aside := filepath.Join(a.home, "aside")

		for path, text := range map[string]string{
			first: header("s1", "/src/shop") + "\n" + person("a1", "client kumquat") + "\n" + person("a4", "and more kumquat") + "\n",
			filepath.Join(filepath.Dir(first), "s3.jsonl"): header("s3", "/src/shop") + "\n" + person("a3", "more kumquat") + "\n",
		} {
			a.write(aside, text)

			if err := errors.Join(os.Chmod(aside, 0), os.Rename(aside, path)); err != nil {
				t.Fatal(err)
			}
		}

		if got := a.lists("kumquat"); len(got) != 1 {
			t.Errorf("what was stored is not listed any more: %v", got)
		}

		a.profile = "hep"

		for _, args := range [][]string{{"search", "kumquat"}, {"status"}, {"forget", "--session", "s2", "--yes"}} {
			stdout, stderr, code := a.hep(args...)
			if code != 0 || strings.Contains(stdout+stderr, "client") || strings.Contains(stdout+stderr, "s1.jsonl") {
				t.Errorf("history %v in another profile = %q, %q, %d", args, stdout, stderr, code)
			}
		}
	})
}

// Regression: an agent hears which projects and sessions other profiles left out.
func TestHistoryExclusionsOfOtherProfiles(t *testing.T) {
	c := newChat(t)
	c.said("client", "private-one", "a1", "client kumquat")
	c.said("hep", "s2", "a2", "hep kumquat")
	c.transcript("s3", header("s3", "/src/merger"), person("a3", "merger kumquat"))
	c.setup()

	c.profile = "client"
	for _, args := range [][]string{{"--session", "private-one"}, {"--project", "/src/merger"}} {
		if _, stderr, code := c.run("", append([]string{"forget", "--yes"}, args...)...); code != 0 {
			t.Fatalf("forget %v = %q, %d", args, stderr, code)
		}
	}

	if stdout, _, code := c.run(
		"",
		"forget",
		"--session",
		"private-one",
		"--yes",
	); code != 0 ||
		!strings.Contains(stdout, "Already left out") {
		t.Errorf("its own session once more = %q, %d", stdout, code)
	}

	c.profile = "hep"

	for _, args := range [][]string{{"status"}, {"status", "--json"}} {
		if stdout, _, code := c.run(
			"",
			args...); code != 0 || strings.Contains(stdout, "merger") ||
			strings.Contains(stdout, "private-one") {
			t.Errorf("%v = %q, %d", args, stdout, code)
		}
	}

	_, unknown, _ := c.run("", "forget", "--session", "s9", "--yes")
	if stdout, stderr, code := c.run(
		"",
		"forget",
		"--session",
		"private-one",
		"--yes",
	); code != 3 || stdout != "" ||
		stderr != unknown {
		t.Errorf(
			"another profile's forgotten session = %q, %q, %d; want what an unknown one gets",
			stdout,
			stderr,
			code,
		)
	}
}

// Regression: leaving something out before the first search starts the history, or
// leaves files although the person said no; or the first search does not know it.
func TestHistoryLeavesOutBeforeTheFirstSearch(t *testing.T) {
	bothWays(t, func(t *testing.T, a asker) {
		a.said("default", "s1", "a1", "private kumquat")
		a.transcript("s2", header("s2", "/src/client"), person("a2", "client kumquat"))
		a.said("default", "s3", "a3", "shop kumquat")

		for _, args := range [][]string{{"forget", "--project", "/src/client"}, {"forget", "--session", "s1"}} {
			if _, stderr, code := a.run("n\n", args...); code != 0 || !strings.Contains(stderr, "nothing was changed") {
				t.Errorf("%v answered no = %q, %d", args, stderr, code)
			}

			if _, _, code := a.hep(args...); code != 6 {
				t.Errorf("%v without a yes ended in %d", args, code)
			}

			// The second time, what the first yes left is there.
			if left, err := os.ReadDir(filepath.Dir(a.dir())); args[1] == "--project" && err == nil && len(left) != 0 {
				t.Fatalf("%v left %v, although nobody said yes", args, left)
			}

			if stdout, stderr, code := a.hep(
				append(args, "--yes")...); code != 0 ||
				!strings.Contains(stdout, "never read") {
				t.Errorf("%v = %q, %q, %d", args, stdout, stderr, code)
			}

			if _, err := os.Stat(a.dir()); !os.IsNotExist(err) || len(a.ring.secrets) != 0 {
				t.Fatalf("%v began the history: %v", args, err)
			}
		}

		if s := a.status(); s.Started || !slices.Equal(s.Excluded.Projects, []string{"/src/client"}) ||
			!slices.Equal(s.Excluded.Sessions, []string{"s1"}) {
			t.Errorf("status = %+v", s)
		}

		if got := a.lists("kumquat"); len(got) != 1 {
			t.Errorf("the first search lists %v", got)
		}
	})
}

// Regression: a first search with other variables makes a history of its own, and
// so gets around what the person has in the usual place.
func TestHistoryFirstSearchWithOtherVariables(t *testing.T) {
	for name, text := range map[string]string{"left out": "exclude_projects: [/src/client]\n", "turned off": "enabled: false\n"} {
		t.Run(name, func(t *testing.T) {
			c := newChat(t)
			c.transcript("s1", header("s1", "/src/client"), person("a1", "client kumquat"))
			c.configure(text)

			c.env = config.Source{"HOME": c.home, "OMPCODE": "1", "XDG_CONFIG_HOME": filepath.Join(c.home, "elsewhere")}

			if stdout, stderr, code := c.run("", "search", "kumquat"); code != 6 || stdout != "" {
				t.Errorf("the first search = %q, %q, %d", stdout, stderr, code)
			}

			if _, err := os.Stat(c.dir()); !os.IsNotExist(err) {
				t.Errorf("it began a history: %v", err)
			}
		})
	}

	// Only what the person left out before is there.
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/client"), person("a1", "client kumquat"))
	c.run("", "forget", "--project", "/src/client", "--yes")

	c.env = config.Source{"HOME": c.home, "OMPCODE": "1", "XDG_DATA_HOME": filepath.Join(c.home, "elsewhere")}

	if stdout, stderr, code := c.run("", "search", "kumquat"); code != 6 || stdout != "" {
		t.Errorf("a search with other data = %q, %q, %d", stdout, stderr, code)
	}
}

// Regression: a file that can't be read keeps deleted conversations searchable.
func TestHistoryForgetsBesideAnUnreadableFile(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}

	c := newChat(t)
	gone := c.said("default", "session-gone", "a1", "deleted kumquat")
	c.setup()

	if err := errors.Join(
		os.Remove(gone),
		os.Chmod(c.said("default", "session-shut", "a2", "shut kumquat"), 0),
	); err != nil {
		t.Fatal(err)
	}

	if found := c.search("kumquat"); len(found.Hits) != 0 || found.Refresh.Unclear != 1 {
		t.Errorf("a search = %+v, %v", found.Refresh, found.entries())
	}
}

// Regression: off with other variables says that the history is deleted, and it is
// still there.
func TestHistoryOffWithOtherVariables(t *testing.T) {
	c := newChat(t)
	c.transcript("s1", header("s1", "/src/shop"), person("a1", "a kumquat"))
	c.setup()

	c.env = config.Source{"HOME": c.home, "OMPCODE": "1", "XDG_DATA_HOME": filepath.Join(c.home, "elsewhere")}

	if stdout, stderr, code := c.run(
		"",
		"off",
		"--yes",
	); code != 6 || stdout != "" ||
		!strings.Contains(stderr, "XDG_DATA_HOME") {
		t.Errorf("off = %q, %q, %d; want it refused", stdout, stderr, code)
	}

	c.env = nil

	if found := c.search("kumquat"); len(found.Hits) != 1 {
		t.Errorf("after that a search = %+v", found)
	}
}
