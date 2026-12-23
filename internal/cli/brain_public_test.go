package cli_test

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

// gitHub answers for the repositories' pages on github.com and records which
// ones hep asked for.
type gitHub struct {
	t      *testing.T
	asked  atomic.Pointer[[]string]
	status atomic.Int64
}

// serveGitHub makes GitHub answer every repository with status; 0 is offline.
func (f *brainSetupFixture) serveGitHub(status int) *gitHub {
	g := &gitHub{t: f.t}
	g.status.Store(int64(status))
	f.github = g.answer

	return g
}

func (g *gitHub) answer(r *http.Request) (*http.Response, error) {
	appendTo(&g.asked, r.URL.Path)

	if r.Method != http.MethodHead || r.URL.Scheme != "https" || r.URL.RawQuery != "" || r.URL.User != nil ||
		r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		g.t.Errorf("hep asked GitHub with %s %s %v", r.Method, r.URL, r.Header)
	}

	status := int(g.status.Load())
	if status == 0 {
		return nil, errors.New("offline")
	}

	header := http.Header{}
	if status == http.StatusMovedPermanently {
		header.Set("Location", "https://github.com/acme/renamed")
	}

	return &http.Response{StatusCode: status, Header: header, Body: http.NoBody, Request: r}, nil
}

func (f *brainSetupFixture) origin(config string) {
	f.write("hep-cli/.git/config", "[remote \"origin\"]\n"+config)
}

// TestBrainInitRefusesPublicRepositories: whatever form the origin has, init
// writes nothing in a checkout anyone can read on GitHub, or whose visibility
// GitHub does not confirm.
func TestBrainInitRefusesPublicRepositories(t *testing.T) {
	t.Parallel()

	const (
		public  = "hep: this repository is public on GitHub"
		unknown = "hep: could not confirm with GitHub"
	)

	for name, c := range map[string]struct {
		origin, says string
		status       int
		want         exit.Code
	}{
		"https":    {"\turl = https://github.com/acme/site.git\n", public, http.StatusOK, exit.Blocked},
		"ssh":      {"\turl = git@github.com:acme/site.git\n", public, http.StatusOK, exit.Blocked},
		"ssh url":  {"\turl = ssh://git@ssh.github.com:443/acme/site.git\n", public, http.StatusOK, exit.Blocked},
		"alias":    {"\turl = git@github.com-work:acme/site\n", public, http.StatusOK, exit.Blocked},
		"a token":  {"\turl = https://me:secret-token@GitHub.com/acme/site/\n", public, http.StatusOK, exit.Blocked},
		"renamed":  {"\turl = https://github.com/acme/site\n", public, http.StatusMovedPermanently, exit.Blocked},
		"push url": {"\turl = /srv/mirror\n\tpushurl = git@github.com:acme/site.git\n", public, 200, exit.Blocked},
		"limited":  {"\turl = https://github.com/acme/site\n", unknown, http.StatusTooManyRequests, exit.Failure},
		"offline":  {"\turl = https://github.com/acme/site\n", unknown, 0, exit.Failure},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newBrainSetup(t, "hep-cli")
			f.origin(c.origin)
			f.login()

			gitHub := f.serveGitHub(c.status)

			stdout, stderr, code := f.run("", "brain", "init", "--project", "hep-cli")
			if code != int(c.want) || stdout != "" || !strings.HasPrefix(stderr, c.says) {
				t.Errorf("exit %d, want %d: %q %q", code, c.want, stdout, stderr)
			}

			if strings.Contains(stderr, "secret-token") {
				t.Error("hep showed the origin's credentials")
			}

			if asked := listOf(&gitHub.asked); !slices.Equal(asked, []string{"/acme/site"}) {
				t.Errorf("hep asked GitHub for %q", asked)
			}

			f.untouched("a refused setup")
		})
	}
}

// TestBrainSetsUpPrivateRepositories: a setup in a private repository asks
// GitHub once and completes, and later syncs ask again: once the repository
// is public they change nothing. Reading commands do not ask.
func TestBrainSetsUpPrivateRepositories(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.origin("\turl = git@github.com:acme/site.git\n")
	f.login()

	gitHub := f.serveGitHub(http.StatusNotFound)
	term := f.openTTY()
	done := term.start(f.fixture, "brain", "init")
	term.expect(f.asks())
	term.keys(keyEnter)
	term.expect(brainAsksScopes)
	term.keys(keyEnter)
	term.end(done, exit.OK)
	f.selected("hep-cli")

	if asked := listOf(&gitHub.asked); len(asked) != 1 {
		t.Errorf("one setup asked GitHub %d times", len(asked))
	}

	f.tty, f.terminal = nil, false
	f.mustRun("", "brain", "sync")
	gitHub.status.Store(http.StatusOK)

	// Something to sync, so that a sync that went on would write it.
	f.write("hep-cli/AGENTS.md", strings.Replace(f.read("hep-cli/AGENTS.md"), "shared", "older", 1))
	before := f.snapshot()

	if _, stderr, code := f.run("", "brain", "sync"); code != int(exit.Blocked) ||
		!strings.Contains(stderr, "is public on GitHub") {
		t.Errorf("sync in a public repository: exit %d: %s", code, stderr)
	}

	asked := len(listOf(&gitHub.asked))

	f.run("", "brain", "sync", "--check")
	f.run("", "brain", "sync", "--dry-run")

	if now := len(listOf(&gitHub.asked)); now != asked {
		t.Errorf("--check and --dry-run asked GitHub %d times", now-asked)
	}

	assertSame(t, before, f.snapshot(), "syncs in a public repository")
}

// TestInstallOffersNoBrainInPublicRepositories: hep install says why it does
// not offer Brain, asks nothing and still succeeds.
func TestInstallOffersNoBrainInPublicRepositories(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.origin("\turl = https://github.com/acme/site.git\n")
	f.login()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")
	f.serveGitHub(http.StatusOK)

	term := f.openTTY()
	done := term.start(f.fixture, "install", "gateway", "--harness", "claude-code")
	term.expect("hep: Brain is not offered here: this repository is public on GitHub")

	if seen := term.end(done, exit.OK); strings.Contains(squash(seen), squash("Initialize hep brain in")) {
		t.Errorf("hep offered Brain anyway:\n%s", ansi.Strip(seen))
	}

	f.untouched("an install in a public repository")
}
