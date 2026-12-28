package cli_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/charmbracelet/x/ansi"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	brainAsksScopes = "Include these Brain scopes"
	brainConsole    = "https://app.brain.qa.hep.dev/brain/org"
	keyUp           = "\x1b[A"
)

// brainSetupFixture is signed in to Acme QA, in the checkout hep-cli without
// .brain.yaml, with a Brain of these projects.
type brainSetupFixture struct {
	*fixture
	projects []string
	// hang makes Brain keep the scopes request open; scopes, when set, is
	// how it refuses one, and render how it refuses a sync.
	hang           bool
	scopes, render int
	// files are the documents of a sync, as JSON.
	files string
	// onResolve, when set, runs before Brain answers a project's scopes.
	onResolve func()
	opened    atomic.Pointer[[]string]
}

func newBrainSetup(t *testing.T, projects ...string) *brainSetupFixture {
	t.Helper()

	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal("the Brain checkout commands need git: ", err)
	}

	f := &brainSetupFixture{fixture: newFixture(t), projects: projects}

	if err = os.Symlink(git, f.path("bin/git")); err != nil {
		t.Fatal(err)
	}

	brain := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(brain.Close)

	f.brainURL, f.cwd = brain.URL, "hep-cli"
	f.env = map[string]string{"DISPLAY": ":0"}
	f.openURL = func(_ context.Context, url string) error {
		appendTo(&f.opened, url)

		return nil
	}

	f.write("hep-cli/.git/HEAD", "ref: refs/heads/main\n")
	f.write("hep-cli/.git/config", "")

	for _, dir := range []string{"objects", "refs"} {
		if err = os.Mkdir(f.path("hep-cli/.git/"+dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	return f
}

func (f *brainSetupFixture) serve(w http.ResponseWriter, r *http.Request) {
	if !f.issuer.validAccess(r.Header.Get("Authorization"), brainAudience) {
		f.t.Errorf("%s has no valid credential", r.URL.Path)
	}

	w.Header().Set("Content-Type", "application/json")

	switch r.URL.Path {
	case "/v1/scopes":
		if f.hang {
			<-r.Context().Done()

			return
		}

		if f.scopes != 0 {
			w.WriteHeader(f.scopes)

			return
		}

		paths := []map[string]string{{"id": "c", "path": "/company", "kind": "company"}}
		for i, slug := range f.projects {
			paths = append(paths, map[string]string{
				"id": fmt.Sprint("p", i), "path": "/projects/" + slug, "kind": "project",
			})
		}

		body, err := sonic.Marshal(map[string]any{"scopes": paths})
		if err != nil {
			f.t.Error(err)
		}

		if _, err = w.Write(body); err != nil {
			f.t.Error(err)
		}
	case "/v1/resolve":
		if f.onResolve != nil {
			f.onResolve()
		}

		at := slices.Index(f.projects, r.URL.Query().Get("project"))
		if at < 0 {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		fmt.Fprintf(w, `{"chain":["/company","/projects/%s","/teams/payments"],"resolution_etag":"abc"}`,
			f.projects[at])
	case "/v1/render":
		if f.render != 0 {
			w.WriteHeader(f.render)

			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			f.t.Error(err)
		}

		if strings.Contains(string(body), `"mode":"personal"`) {
			fmt.Fprint(w, `{"resolution_etag":"p","agents_md":"","files":[],"rules":[]}`)

			return
		}

		fmt.Fprint(w, `{"resolution_etag":"c","agents_md":"shared","files":[`+f.files+`],"rules":[]}`)
	default:
		f.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	}
}

// asks is the project question, which names the checkout.
func (f *brainSetupFixture) asks() string {
	return "Which Brain project is " + f.path("hep-cli") + "? (workspace Acme QA, qa)"
}

// end waits for the command to exit with want and returns what it showed.
func (s *screen) end(done <-chan int, want exit.Code) string {
	s.t.Helper()

	if code := s.exit(done); code != int(want) {
		s.t.Fatalf("exit %d, want %d:\n%s", code, want, ansi.Strip(s.seen))
	}

	return ansi.Strip(s.seen)
}

// untouched requires that the checkout has only what the test put there.
func (f *brainSetupFixture) untouched(why string) {
	f.t.Helper()

	entries, err := os.ReadDir(f.path("hep-cli"))
	if err != nil {
		f.t.Fatal(err)
	}

	if len(entries) != 1 {
		f.t.Errorf("%s wrote %v", why, entries)
	}
}

func (f *brainSetupFixture) selected(project string) {
	f.t.Helper()

	if got := f.read("hep-cli/.brain.yaml"); !strings.Contains(got, "project: "+project+"\n") {
		f.t.Errorf(".brain.yaml = %s, want project %s", got, project)
	}

	if !strings.Contains(f.read("hep-cli/AGENTS.md"), "shared") {
		f.t.Error("the setup did not sync")
	}
}

// TestBrainInitPicksTheMatchingProject: the project named like the checkout,
// or its origin, comes first and ticked, saying why; another one can be picked.
func TestBrainInitPicksTheMatchingProject(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct{ origin, keys, shows, want string }{
		"checkout": {"", keyEnter, "◉ hep-cli  the name of this checkout", "hep-cli"},
		"origin": {
			"git@forge.example:hep/Registry.git", keyEnter, "◉ registry  the name of its origin", "registry",
		},
		"another": {"", keyDown + keyDown + keyEnter, "◉ hep-cli  the name of this checkout", "todo"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newBrainSetup(t, "todo", "registry", "accounts")
			if c.origin == "" {
				f.projects = []string{"todo", "hep-cli", "accounts"}
			} else {
				f.write("hep-cli/.git/config", "[remote \"origin\"]\n\turl = "+c.origin+"\n")
			}

			f.login()
			term := f.openTTY()
			done := term.start(f.fixture, "brain", "init")
			term.expect("Reading the Brain projects you can use…")
			term.expect(f.asks())
			term.expect(c.shows)
			term.expect("○ accounts")
			term.expect("Create a project in the console")
			term.expect("Skip for now")
			f.untouched("a question")
			term.keys(c.keys)
			term.expect("✓ " + f.asks() + " " + c.want)
			term.expect(brainAsksScopes)
			f.untouched("the scope question")
			term.keys(keyEnter)
			term.end(done, exit.OK)
			f.selected(c.want)

			if got := f.read("hep-cli/.brain.local.yaml"); !strings.Contains(got, "/teams/payments") {
				t.Errorf(".brain.local.yaml = %s", got)
			}
		})
	}
}

// TestBrainInitWithoutAMatchSuggestsNothing: no project is ticked, and Enter
// alone picks none.
func TestBrainInitWithoutAMatchSuggestsNothing(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "todo", "registry", "hep")
	f.login()

	term := f.openTTY()
	done := term.start(f.fixture, "brain", "init")
	term.expect(f.asks())
	term.expect("↑/↓ choose · enter confirm · q cancel")

	if strings.Contains(term.seen, "◉") || strings.Contains(term.seen, "the name of") {
		t.Errorf("hep suggested a project:\n%s", ansi.Strip(term.seen))
	}

	term.keys(keyEnter)
	term.expect("Choose a project, or q to cancel.")
	term.keys("2")
	term.expect("◉ registry")
	term.keys(keyEnter)
	term.expect(brainAsksScopes)
	term.keys(keyEnter)
	term.end(done, exit.OK)
	f.selected("registry")
}

// TestBrainInitWithoutAPick: skip, the console link and a cancel at either
// question write nothing.
func TestBrainInitWithoutAPick(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		keys, scopeKeys, shows string
		code                   exit.Code
		opens, remote          bool
	}{
		"skip": {keys: keyUp + keyEnter, shows: "hep: skipped; to set up Brain here later, run `hep brain init --env qa`"},
		"console": {
			keys: keyUp + keyUp + keyEnter, opens: true,
			shows: "To create a Brain project, open " + brainConsole + " and choose New scope",
		},
		"console over SSH": {
			keys: keyUp + keyUp + keyEnter, remote: true,
			shows: "To create a Brain project, open " + brainConsole + " and choose New scope",
		},
		"cancel":           {keys: "q", shows: "hep: cancelled; Brain was not set up here"},
		"interrupt":        {keys: "\x03", shows: "hep: interrupted", code: exit.Interrupted},
		"cancel scopes":    {keys: "1" + keyEnter, scopeKeys: "q", shows: "hep: cancelled; Brain was not set up here"},
		"interrupt scopes": {keys: "1" + keyEnter, scopeKeys: "\x03", shows: "hep: interrupted", code: exit.Interrupted},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newBrainSetup(t, "todo", "registry")
			f.login()
			f.opened.Store(nil)

			if c.remote {
				f.env["SSH_CONNECTION"] = "192.0.2.1 1 192.0.2.2 22"
			}

			term := f.openTTY()
			done := term.start(f.fixture, "brain", "init")
			term.expect(f.asks())
			term.expect("enter confirm · q cancel")
			term.keys(c.keys)

			if c.scopeKeys != "" {
				term.expect(brainAsksScopes)
				term.expect("enter continue")
				term.keys(c.scopeKeys)
			}

			term.expect(c.shows)
			term.end(done, c.code)
			f.untouched(name)

			if opened := listOf(&f.opened); c.opens != slices.Equal(opened, []string{brainConsole}) ||
				!c.opens && opened != nil {
				t.Errorf("opened %q", opened)
			}
		})
	}
}

// TestBrainInitCannotReadProjects: each reason is one sentence that says what
// to do, before any question.
func TestBrainInitCannotReadProjects(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		set   func(f *brainSetupFixture)
		shows string
		code  exit.Code
	}{
		"none": {
			shows: "hep: you can read no Brain project in workspace Acme QA, qa; create one at " + brainConsole +
				" or ask a workspace admin for access",
			code: exit.NotFound,
		},
		"signed out": {
			set:   func(f *brainSetupFixture) { f.mustRun("", "logout") },
			shows: "hep login --env qa", code: exit.Auth,
		},
		"no access": {
			set:   func(f *brainSetupFixture) { f.scopes = http.StatusForbidden },
			shows: "hep: Brain refused access; check your workspace permissions or scoped key", code: exit.Auth,
		},
		"not turned on": {
			set:   func(f *brainSetupFixture) { f.issuer.refuse(brainAudience) },
			shows: "is unavailable in the selected workspace for --env qa", code: exit.Auth,
		},
		"slow": {
			set:   func(f *brainSetupFixture) { f.hang, f.projectsWait = true, 200*time.Millisecond },
			shows: "hep: Brain did not answer in time; try again later", code: exit.Failure,
		},
		"broken": {
			set: func(f *brainSetupFixture) { f.scopes = http.StatusBadGateway },
			shows: "hep: could not read your Brain projects (Brain could not complete the request); " +
				"try again later",
			code: exit.Failure,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newBrainSetup(t)
			f.login()

			if c.set != nil {
				c.set(f)
			}

			term := f.openTTY()
			done := term.start(f.fixture, "brain", "init")
			term.expect("Reading the Brain projects you can use…")
			term.expect(c.shows)

			if seen := term.end(done, c.code); strings.Contains(squash(seen), squash("Which Brain project")) {
				t.Errorf("hep asked anyway:\n%s", seen)
			}

			f.untouched(name)
		})
	}
}

// TestBrainInitHostileNames: a name that is no slug is never shown or offered,
// nor can the workspace's name reach the terminal as more than text.
func TestBrainInitHostileNames(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "todo", "\x1b[2Jevil", "../../etc", "a b", "UPPER", "-rf", "x\nproject: other", "todo")

	directory := strings.Replace(workspacesJSON, `"Acme QA"`, `"Acme\u001b[2J\u202e QA"`, 1)
	f.accounts.directory.Store(&directory)
	f.login()

	f.terminal = true

	_, stderr, code := f.run("q\n", "brain", "init")
	if code != 0 || !strings.Contains(stderr, "  1. [ ] todo\n  2. [ ] Create a project in the console\n") {
		t.Errorf("exit %d:\n%s", code, stderr)
	}

	for _, bad := range []string{"\x1b", "\u202e", "evil", "etc", "UPPER", "-rf", "other"} {
		if strings.Contains(stderr, bad) {
			t.Errorf("the question shows %q:\n%s", bad, stderr)
		}
	}
}

// TestBrainInitNamesTheWorkspace: when the login could not name the
// workspace, the question asks Accounts for the name, and shows the ID when
// Accounts still does not answer.
func TestBrainInitNamesTheWorkspace(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "todo")
	refused := "rate_limited"
	f.accounts.refusal.Store(&refused)
	f.login()

	f.terminal = true

	for _, want := range []string{acmeWorkspace, "Acme QA"} {
		_, stderr, code := f.run("q\n", "brain", "init")
		if code != 0 || !strings.Contains(stderr, "? (workspace "+want+", qa)") {
			t.Errorf("exit %d, want the workspace as %s:\n%s", code, want, stderr)
		}

		f.accounts.refusal.Store(nil)
	}
}

// TestBrainInitNumberedPrompt: without a terminal to draw on, one number
// chooses, and Enter only a ticked project.
func TestBrainInitNumberedPrompt(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "todo", "registry")
	f.login()

	f.terminal = true

	_, stderr, code := f.run("\n1 2\n9\n2\n\n", "brain", "init")
	if code != 0 || !strings.Contains(stderr, "Choose a project, or q to cancel.") ||
		strings.Count(stderr, "One number between 1 and 4 only.") != 2 {
		t.Fatalf("exit %d:\n%s", code, stderr)
	}

	f.selected("todo")
}

// TestBrainInitSyncFails: the message says what was written and the one
// command that finishes the job.
func TestBrainInitSyncFails(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.render = http.StatusServiceUnavailable
	f.login()

	f.terminal = true

	_, stderr, code := f.run("\n\n", "brain", "init")
	if code != int(exit.Failure) || !strings.Contains(stderr, "hep: wrote .gitignore, .brain.local.yaml, "+
		".brain.yaml, but not the Brain instructions: Brain could not render the project; check that the service is "+
		"available. To finish, run `hep brain sync --env qa` here\n") {
		t.Errorf("exit %d:\n%s", code, stderr)
	}
}

// TestBrainInitWorkspaceSwitchedWhileAsking: the answers were for another
// workspace, so nothing is written.
func TestBrainInitWorkspaceSwitchedWhileAsking(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.login()

	f.onResolve = func() {
		if _, stderr, code := f.run("", "workspaces", "use", betaWorkspace); code != 0 {
			t.Errorf("workspaces use = %d, %s", code, stderr)
		}
	}
	f.terminal = true

	_, stderr, code := f.run("\n\n", "brain", "init")
	if code != int(exit.Auth) || !strings.Contains(stderr, "switched workspaces") {
		t.Errorf("exit %d:\n%s", code, stderr)
	}

	f.untouched("a switched workspace")
}

// TestBrainInitWithoutTerminal: hep asks nothing. It takes the first name that
// is a project, and otherwise lists what to pass to --project.
func TestBrainInitWithoutTerminal(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "todo", "registry")
	f.write("hep-cli/.git/config", "[remote \"origin\"]\n\turl = https://forge.example/hep/cli-tool.git\n")
	f.login()

	const list = "; you can read registry, todo; run `hep brain init --project <slug> --env qa`"

	if _, stderr, code := f.run("", "brain", "init"); code != int(exit.NotFound) ||
		stderr != "hep: Brain has no project hep-cli or cli-tool you can read"+list+"\n" {
		t.Errorf("no match: exit %d: %s", code, stderr)
	}

	if _, stderr, code := f.run("", "brain", "init", "--project", "typo"); code != int(exit.NotFound) ||
		stderr != "hep: Brain has no project of that name you can read"+list+"\n" {
		t.Errorf("an unknown --project: exit %d: %s", code, stderr)
	}

	// In a terminal too: --project already answers the question.
	f.terminal = true

	if _, stderr, code := f.run("", "brain", "init", "--project", "typo"); code != int(exit.NotFound) ||
		!strings.Contains(stderr, list) || strings.Contains(stderr, "Which Brain project") {
		t.Errorf("an unknown --project in a terminal: exit %d: %s", code, stderr)
	}

	_, stderr, code := f.run("", "brain", "init", "--json")

	var failure struct {
		Error struct {
			Code    string   `json:"code"`
			Problem string   `json:"problem"`
			Items   []string `json:"items"`
		} `json:"error"`
	}

	if err := sonic.UnmarshalString(stderr, &failure); err != nil || code != int(exit.NotFound) ||
		failure.Error.Code != "not_found" || failure.Error.Problem != "project_not_found" ||
		!slices.Equal(failure.Error.Items, []string{"registry", "todo"}) {
		t.Errorf("--json: exit %d: %s (%v)", code, stderr, err)
	}

	f.untouched("a refused init")

	f.terminal, f.projects = false, nil

	if _, stderr, code = f.run("", "brain", "init"); code != int(exit.NotFound) ||
		!strings.Contains(stderr, "you can read none: create one at "+brainConsole) {
		t.Errorf("no projects: exit %d: %s", code, stderr)
	}

	for i := range 25 {
		f.projects = append(f.projects, fmt.Sprintf("p%02d", i))
	}

	if _, stderr, _ = f.run("", "brain", "init"); !strings.Contains(stderr, "p18, p19 and 5 more; run") {
		t.Errorf("a long list: %s", stderr)
	}

	f.projects = append(f.projects, "cli-tool")

	if _, stderr, code = f.run("", "brain", "init"); code != 0 ||
		!strings.Contains(f.read("hep-cli/.brain.yaml"), "project: cli-tool\n") {
		t.Errorf("the origin's project: exit %d: %s", code, stderr)
	}
}

// TestInstallOffersBrainProjects: the install reads the projects before it
// offers Brain, never fails for Brain, and leaves the checkout alone unless
// every question was answered.
func TestInstallOffersBrainProjects(t *testing.T) {
	t.Parallel()

	const (
		offer = "Initialize hep brain in"
		yes   = "1" + keyEnter
	)

	f := newBrainSetup(t, "todo", "registry")
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "omp")

	term := f.openTTY()

	install := func(want exit.Code, steps ...string) {
		t.Helper()

		done := term.start(f.fixture, "install", "--harness", "omp")

		// Text to expect, then keys to type, in turn.
		for i, step := range steps {
			if i%2 == 0 {
				term.expect(step)
			} else {
				term.keys(step)
			}
		}

		term.end(done, want)
		f.untouched(steps[len(steps)-1])
	}

	// Enter alone, like q, is not now: the next install asks again.
	install(exit.OK, offer, "", "◉ Not now", "", "Never in this repository", keyEnter, "Not now")
	install(exit.OK, offer, "", "Never in this repository", "q", "✗ "+offer)
	install(
		exit.OK,
		"with workspace Acme QA, qa?",
		"",
		"Never in this repository",
		yes,
		f.asks(),
		"",
		"enter confirm",
		keyUp+keyEnter,
		"hep: skipped; to set up Brain here later, run `hep brain init --env qa`",
	)
	install(
		exit.OK,
		offer,
		"",
		"Never in this repository",
		yes,
		f.asks(),
		"",
		"enter confirm",
		"q",
		"hep: cancelled; Brain was not set up here",
	)
	install(exit.Interrupted, offer, "", "Never in this repository", "\x03", "hep: interrupted")

	f.scopes = http.StatusBadGateway

	install(exit.OK, "hep: Brain was not set up: could not read your Brain projects (Brain could not complete "+
		"the request); try again later. Then run `hep brain init --env qa` here")

	f.scopes, f.projects = 0, nil

	install(exit.OK, "hep: Brain was not set up: you can read no Brain project in workspace Acme QA, qa;")

	f.projects, f.render = []string{"todo", "registry"}, http.StatusServiceUnavailable
	done := term.start(f.fixture, "install", "--harness", "omp")
	term.expect(offer)
	term.expect("Never in this repository")
	term.keys(yes)
	term.expect(f.asks())
	term.expect("enter confirm")
	term.keys("1" + keyEnter)
	term.expect(brainAsksScopes)
	term.keys(keyEnter)
	term.expect("To finish, run `hep brain sync --env qa` here")
	term.end(done, exit.OK)

	if !strings.Contains(f.read("hep-cli/.brain.yaml"), "project: registry\n") {
		t.Error("the picked project was not written")
	}
}

// TestInstallOffersNoBrainSignedOut: signed out, the install says how to sign
// in instead of asking about a setup that cannot work.
func TestInstallOffersNoBrainSignedOut(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")

	install := []string{"install", "--auth", "key", "--harness", "omp"}
	f.mustRun(testKey, append(install, "--yes", "--key-stdin")...)

	term := f.openTTY()
	done := term.start(f.fixture, install...)
	term.expect(
		"hep: Brain was not set up: hep is not signed in to hepos Brain for --env qa; run `hep login --env qa`. " +
			"Then run `hep brain init --env qa` here",
	)

	if seen := term.end(done, exit.OK); strings.Contains(squash(seen), squash("Initialize hep brain in")) {
		t.Errorf("hep offered Brain anyway:\n%s", seen)
	}

	f.untouched("a signed-out install")
}

// TestBrainInitKeepsThePersonalFile: a .brain.local.yaml without .brain.yaml,
// the person's own or from a setup that stopped between its writes, stays as it
// is and the setup completes.
func TestBrainInitKeepsThePersonalFile(t *testing.T) {
	t.Parallel()

	const ignored = "/.brain.local.yaml\n/CLAUDE.local.md\n"

	for name, c := range map[string]struct{ ignore, personal string }{
		"own":                {"", "# mine\ninclude: [{scope: /me}]\n"},
		"stopped before it":  {ignored, ""},
		"stopped after it":   {ignored, "include:\n    - scope: /teams/payments\nversion: 1\n"},
		"empty and ignoring": {"secrets\n" + ignored, "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			const keeps = "hep keeps your .brain.local.yaml as it is; your personal scopes come from it."

			f := newBrainSetup(t, "hep-cli")
			f.login()

			if c.ignore != "" {
				f.write("hep-cli/.gitignore", c.ignore)
			}

			if c.personal != "" {
				f.write("hep-cli/.brain.local.yaml", c.personal)
			}

			f.terminal = true

			// A cancel at the last question leaves everything as it was.
			before := f.snapshot()
			if _, stderr, code := f.run("\nq\n", "brain", "init"); code != 0 {
				t.Fatalf("cancel: exit %d:\n%s", code, stderr)
			}

			assertSame(t, before, f.snapshot(), "a cancelled setup")

			_, stderr, code := f.run("\n\n", "brain", "init")
			if code != 0 {
				t.Fatalf("exit %d:\n%s", code, stderr)
			}

			f.selected("hep-cli")

			said := strings.Index(stderr, keeps)
			if (said >= 0) != (c.personal != "") || said > strings.Index(stderr, f.asks()) {
				t.Errorf("what hep keeps, before the first question:\n%s", stderr)
			}

			if strings.Contains(stderr, "/teams/payments") != (c.personal == "") {
				t.Errorf("only the file decides the personal scopes:\n%s", stderr)
			}

			if got := f.read("hep-cli/.brain.local.yaml"); c.personal != "" && got != c.personal {
				t.Errorf(".brain.local.yaml = %q", got)
			}

			if got := f.read("hep-cli/.gitignore"); strings.Count(got, ignored) != 1 {
				t.Errorf(".gitignore = %q", got)
			}
		})
	}
}

// TestBrainInitUnusablePersonalFile: hep says so, and what to do, before it
// writes anything.
func TestBrainInitUnusablePersonalFile(t *testing.T) {
	t.Parallel()

	const (
		local  = "hep-cli/.brain.local.yaml"
		global = ".config/hep/brain.yaml"
	)

	for name, c := range map[string]struct{ file, body, why string }{
		"another project": {
			local, "include: [{scope: /projects/other}]\n",
			"invalid .brain.local.yaml: expected valid personal selectors and local output",
		},
		"shared output": {
			local, "outputs: {local: AGENTS.md}\n",
			"invalid .brain.local.yaml: local output overlaps a committed output",
		},
		"rendered document": {
			local, "outputs: {local: LEARNINGS.md}\n",
			"invalid .brain.local.yaml: local output overlaps a rendered document",
		},
		"global": {
			global, "outputs: {local: AGENTS.md}\n",
			"invalid global brain.yaml: local output overlaps a committed output",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newBrainSetup(t, "hep-cli")
			f.files = `{"path":"LEARNINGS.md","content":"shared"}`
			f.login()
			f.write(c.file, c.body)

			f.terminal = true

			_, stderr, code := f.run("\n\n", "brain", "init")
			if code != int(exit.Usage) || !strings.HasSuffix(stderr,
				"hep: "+c.why+"; edit or remove it, then run `hep brain init --env qa` again\n") {
				t.Errorf("exit %d:\n%s", code, stderr)
			}

			if f.exists("hep-cli/.gitignore") || f.exists("hep-cli/.brain.yaml") {
				t.Error("hep wrote files the sync cannot use")
			}
		})
	}
}

// TestBrainInitIgnoresDigitsInLongLists: 12 is not row 1, then row 2.
func TestBrainInitIgnoresDigitsInLongLists(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t)
	for i := range 25 {
		f.projects = append(f.projects, fmt.Sprintf("p%02d", i))
	}

	f.login()

	term := f.openTTY()
	done := term.start(f.fixture, "brain", "init")
	term.expect(f.asks())
	term.expect("enter confirm · q cancel")
	term.keys("12" + keyEnter)
	term.expect("Choose a project, or q to cancel.")
	term.keys("q")
	term.end(done, exit.OK)
	f.untouched("a cancelled pick")
}

// TestBrainInitSaysItIsReading: before the credential store, which may be slow.
func TestBrainInitSaysItIsReading(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.login()

	shown := make(chan struct{})
	f.onRingGet = func(string) {
		select {
		case <-shown:
		case <-time.After(15 * time.Second):
		}
	}

	term := f.openTTY()
	done := term.start(f.fixture, "brain", "init")
	term.expect("Reading the Brain projects you can use…")
	close(shown)
	term.expect("enter confirm · q cancel")
	term.keys("q")
	term.end(done, exit.OK)
}

// TestInstallWaitsShortlyForBrain: an install ends soon when Brain hangs.
func TestInstallWaitsShortlyForBrain(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.login()
	f.mustRun("", "install", "--yes", "--harness", "omp")

	f.hang = true
	term := f.openTTY()
	done := term.start(f.fixture, "install", "--harness", "omp")
	term.expect("Reading the Brain projects you can use…")
	term.expect("Brain did not answer in time")
	term.end(done, exit.OK)
}
