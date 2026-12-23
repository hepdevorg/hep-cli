package cli_test

import (
	"context"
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

// sshAliases installs an ssh that knows the alias work, for the user git, as
// github.com, and repeats any other name, as OpenSSH does. Like OpenSSH it
// fails when a variable its configuration names is missing.
func (f *brainSetupFixture) sshAliases() {
	f.env["AGENT_DIR"] = "/run/agent"
	writeScript(f.t, f.path("bin/ssh"), `#!/bin/sh
[ "$1 $2" = '-G --' ] && [ -n "$AGENT_DIR" ] && [ -z "$HEP_SECRET" ] || exit 255
case $3 in git@work) echo hostname github.com;; *) echo "hostname ${3#*@}";; esac
`)
}

// TestBrainInitRefusesPublicRepositories: whatever form the origin has, init
// writes nothing in a checkout anyone can read on GitHub, or whose visibility
// GitHub does not confirm.
func TestBrainInitRefusesPublicRepositories(t *testing.T) {
	t.Parallel()

	const (
		public  = "hep: this repository is public on GitHub"
		unknown = "hep: could not confirm that this repository is private"
	)

	for name, c := range map[string]struct {
		origin, says string
		status       int
		want         exit.Code
	}{
		"https":    {"\turl = https://github.com/acme/site.git\n", public, http.StatusOK, exit.Blocked},
		"ssh":      {"\turl = git@github.com:acme/site.git\n", public, http.StatusOK, exit.Blocked},
		"ssh url":  {"\turl = ssh://git@ssh.github.com:443/acme/site.git\n", public, http.StatusOK, exit.Blocked},
		"alias":    {"\turl = git@work:acme/site\n", public, http.StatusOK, exit.Blocked},
		"dot":      {"\turl = https://github.com./acme/site.git\n", public, http.StatusOK, exit.Blocked},
		"password": {"\turl = https://me:100%^@github.com/acme/site.git\n", public, http.StatusOK, exit.Blocked},
		"brackets": {"\turl = [git@github.com:22]:acme/site.git\n", public, http.StatusOK, exit.Blocked},
		"insteadOf": {
			"\turl = gh:acme/site.git\n[url \"https://github.com/\"]\n\tinsteadOf = gh:\n",
			public, http.StatusOK, exit.Blocked,
		},
		"own insteadOf": {"\turl = mine:acme/site.git\n", public, http.StatusOK, exit.Blocked},
		"include":       {"[include]\n\tpath = more\n", public, http.StatusOK, exit.Blocked},
		"mirror": {
			"\turl = https://github.com/acme/site\n[url \"https://mirror.example/\"]\n\tinsteadOf = https://github.com/\n",
			public, http.StatusOK, exit.Blocked,
		},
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
			f.sshAliases()
			f.env["GIT_CONFIG"] = f.path(".gitconfig") // Must not replace the checkout's.
			f.write(".gitconfig", "[url \"git@github.com:\"]\n\tinsteadOf = mine:\n")
			f.write("hep-cli/.git/more", "[remote \"origin\"]\n\turl = https://github.com/acme/site\n")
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

// TestBrainInitCannotTell: an origin hep cannot place is refused without
// asking GitHub, and a wrong argument is reported before any of it.
func TestBrainInitCannotTell(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.login()

	gitHub := f.serveGitHub(http.StatusOK)

	refused := func(why string, origins ...string) {
		t.Helper()

		for _, origin := range origins {
			f.origin("\turl = " + origin + "\n")

			if _, stderr, code := f.run("", "brain", "init", "--project", "hep-cli"); code != int(exit.Failure) ||
				!strings.Contains(stderr, "could not confirm") || strings.Contains(stderr, "acme") {
				t.Errorf("%s, %s: exit %d: %s", why, origin, code, stderr)
			}
		}
	}

	refused("an address hep cannot place", "gcrypt::git@github.com:acme/site.git",
		"https://github.com/acme/site/tree/main", "git@-oProxyCommand=x:acme/site.git", "https:///github.com/acme/site",
		"https://github%2Ecom/acme/site", "https://gist.github.com/acme/0123abcd")
	refused("no ssh to ask", "git@work:acme/site.git", "git@github.com-work:acme/site.git")

	f.sshAliases()
	refused("an alias ssh does not know", "git@github.com-work:acme/site.git", "git@github-work:acme/site.git")
	refused("an SSH command of the checkout's own",
		"git@other:acme/site.git\n[core]\n\tsshCommand = ssh -F elsewhere")

	f.env["AGENT_DIR"] = ""

	refused("a failing ssh", "git@forge.example:acme/site.git")

	if _, stderr, code := f.run("", "brain", "init", "--project", "BAD SLUG"); code != int(exit.Usage) {
		t.Errorf("a wrong --project: exit %d: %s", code, stderr)
	}

	if asked := listOf(&gitHub.asked); len(asked) != 0 {
		t.Errorf("hep asked GitHub for %q", asked)
	}

	f.untouched("an origin hep cannot place")
}

// TestBrainAllowsOriginsElsewhere: hosts other than GitHub, and paths, are not
// checked.
func TestBrainAllowsOriginsElsewhere(t *testing.T) {
	t.Parallel()

	for _, origin := range []string{
		"git@forge.example:acme/site.git", "git@gitserver:acme/site.git", "https://forge.example/github.com/site",
		"/srv/git/github.com:site.git", "file:///srv/site.git", "../site", "ssh://git@[::1]:2222/acme/site.git",
		"git@github.acme.example:acme/site.git", "codecommit::us-east-1://site", "dropbox:///site",
		"ssh://me@acme.example@source.example:2022/site",
	} {
		t.Run(origin, func(t *testing.T) {
			t.Parallel()

			f := newBrainSetup(t, "hep-cli")
			f.origin("\turl = " + origin + "\n")
			f.sshAliases()
			f.env["HEP_SECRET"] = "for hep alone"
			f.login()

			gitHub := f.serveGitHub(http.StatusOK)
			f.mustRun("", "brain", "init", "--project", "hep-cli")

			if asked := listOf(&gitHub.asked); len(asked) != 0 {
				t.Errorf("hep asked GitHub for %q", asked)
			}
		})
	}
}

// TestBrainNeedsNoOrigin: settings for origin in the person's own Git
// configuration do not make one.
func TestBrainNeedsNoOrigin(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.write(".gitconfig", "[remote \"origin\"]\n\tprune = true\n")
	f.login()
	f.mustRun("", "brain", "init", "--project", "hep-cli")
}

// TestBrainInitInterrupted: Ctrl-C while GitHub is slow ends the
// command as an interrupt.
func TestBrainInitInterrupted(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.origin("\turl = https://github.com/acme/site\n")
	f.login()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	f.ctx = ctx
	f.github = func(r *http.Request) (*http.Response, error) {
		cancel()
		<-r.Context().Done()

		return nil, r.Context().Err()
	}

	if _, stderr, code := f.run("", "brain", "init", "--project", "hep-cli"); code != int(exit.Interrupted) {
		t.Errorf("exit %d: %s", code, stderr)
	}

	f.untouched("an interrupted setup")
}

// TestBrainInitChecksEveryAddress: a private origin that is pushed to a
// public repository, or a public wiki, is public.
func TestBrainInitChecksEveryAddress(t *testing.T) {
	t.Parallel()

	for origin, public := range map[string]string{
		"\turl = https://github.com/acme/site\n\tpushurl = https://github.com/acme/open\n": "/acme/open",
		"\turl = https://github.com/acme/site\n\turl = https://github.com/acme/open\n":     "/acme/open",
		"\turl = https://github.com/acme/open.wiki.git\n":                                  "/acme/open",
		"\turl = https://github.com/jane_acme/open\n":                                      "/jane_acme/open",
	} {
		f := newBrainSetup(t, "hep-cli")
		f.origin(origin)
		f.login()
		f.github = func(r *http.Request) (*http.Response, error) {
			status := http.StatusNotFound
			if r.URL.Path == public {
				status = http.StatusOK
			}

			return &http.Response{StatusCode: status, Body: http.NoBody, Request: r}, nil
		}

		if _, stderr, code := f.run("", "brain", "init", "--project", "hep-cli"); code != int(exit.Blocked) {
			t.Errorf("%s: exit %d: %s", origin, code, stderr)
		}

		f.untouched(origin)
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

// TestInstallAdvisesTurningBrainOffInPublicRepositories: in a public
// repository hep install offers to turn Brain off instead of on. A no writes
// nothing; after a yes nothing asks again.
func TestInstallAdvisesTurningBrainOffInPublicRepositories(t *testing.T) {
	t.Parallel()

	const advice = "This is a public repository, so the advice is to turn Brain off here. " +
		"Do you want hep to do it for you?"

	f := newBrainSetup(t, "hep-cli")
	f.origin("\turl = https://github.com/acme/site.git\n")
	f.login()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")

	gitHub := f.serveGitHub(http.StatusOK)
	term := f.openTTY()

	done := term.start(f.fixture, "install", "gateway", "--harness", "claude-code")
	term.expect(advice)
	term.expect("y/n answer")
	term.keys(keyEnter)
	term.end(done, exit.OK)
	f.untouched("a no")

	done = term.start(f.fixture, "install", "gateway", "--harness", "claude-code")
	term.expect(advice)
	term.expect("y/n answer")
	term.keys("y")
	term.expect("hep: wrote .brain.yaml with `enabled: false`; hep will not offer Brain in this repository again")
	term.end(done, exit.OK)
	f.turnedOff()

	asked := len(listOf(&gitHub.asked))
	done = term.start(f.fixture, "install", "gateway", "--harness", "claude-code")

	if seen := term.end(done, exit.OK); strings.Count(squash(seen), squash("Do you want hep to do it")) !=
		strings.Count(squash(term.seen), squash("Do you want hep to do it")) || len(listOf(&gitHub.asked)) != asked {
		t.Error("hep asked again after turning Brain off")
	}
}

// TestInstallCannotConfirmPrivate: hep install says that it could not check
// the repository, asks nothing and still succeeds.
func TestInstallCannotConfirmPrivate(t *testing.T) {
	t.Parallel()

	f := newBrainSetup(t, "hep-cli")
	f.origin("\turl = https://github.com/acme/site.git\n")
	f.login()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")
	f.serveGitHub(0)

	term := f.openTTY()
	done := term.start(f.fixture, "install", "gateway", "--harness", "claude-code")
	term.expect("hep: Brain is not offered here: could not confirm that this repository is private. To try again, " +
		"run `hep brain init --env qa` here")

	if seen := term.end(done, exit.OK); strings.Contains(squash(seen), squash("Initialize hep brain in")) {
		t.Errorf("hep offered Brain anyway:\n%s", ansi.Strip(seen))
	}

	f.untouched("an install in a repository GitHub did not place")
}
