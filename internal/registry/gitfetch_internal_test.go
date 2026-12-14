package registry

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: a test server for git http-backend; no request header becomes proxy configuration.
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/config"
)

const gitBearer = "hep-v1-registry-bearer-fixture" //nolint:gosec // G101: a synthetic bearer.

// gitFixture is a real git speaking smart HTTP over TLS (git http-backend)
// as the Registry's git origin, which serves only requests with the
// synthetic bearer, and a second TLS origin the Registry redirects to.
type gitFixture struct {
	// origin is the Registry's git origin (https://127.0.0.1:port/git).
	origin string
	// shim is a git that records its environment and arguments before it
	// runs the real one; record is where.
	shim, record string
	// caFile trusts both origins.
	caFile string
	// authorized and unauthorized count the Registry's git requests by
	// whether they carried the bearer; other counts the second origin's.
	authorized, unauthorized, other atomic.Int64
	// otherAuth is every Authorization header the second origin got.
	otherAuth atomic.Pointer[[]string]
}

func realGit(t *testing.T) string {
	t.Helper()

	path, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("a real git is required: %v", err)
	}

	return path
}

func gitIn(t *testing.T, git, dir string, args ...string) {
	t.Helper()

	command := exec.CommandContext(context.Background(), git, args...) //nolint:gosec // G204: the fixture's git.
	command.Dir = dir
	command.Env = []string{
		"PATH=" + config.FromEnviron().Get("PATH"),
		"HOME=" + dir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_AUTHOR_NAME=t",
		"GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.com",
	}

	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newGitFixture(t *testing.T) *gitFixture {
	t.Helper()

	git := realGit(t)
	root := t.TempDir()
	bare := filepath.Join(root, "repos", "github.com", "acme", "agents.git")
	work := filepath.Join(root, "work")

	for _, dir := range []string{bare, work} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	gitIn(t, git, bare, "init", "--bare", "-q", "-b", "main")
	gitIn(t, git, work, "init", "-q", "-b", "main")

	if err := os.WriteFile(filepath.Join(work, "agent.md"), []byte("reviewer\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	gitIn(t, git, work, "add", "agent.md")
	gitIn(t, git, work, "commit", "-q", "-m", "agent")
	gitIn(t, git, work, "push", "-q", bare, "main")

	f := &gitFixture{record: filepath.Join(root, "record")}
	if err := os.MkdirAll(f.record, 0o700); err != nil {
		t.Fatal(err)
	}

	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.other.Add(1)
		appendTo(&f.otherAuth, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(other.Close)

	backend := &cgi.Handler{
		Path: git, Args: []string{"http-backend"}, Root: "/git", Dir: root,
		Env: []string{
			"GIT_PROJECT_ROOT=" + filepath.Join(root, "repos"), "GIT_HTTP_EXPORT_ALL=1", "HOME=" + root,
			"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull,
		},
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+gitBearer {
			f.unauthorized.Add(1)
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		f.authorized.Add(1)

		// A Registry that redirects an authenticated request to another origin.
		if strings.HasPrefix(r.URL.Path, "/git/github.com/acme/moved.git/") {
			http.Redirect(w, r, other.URL+"/stolen.git/info/refs?service=git-upload-pack", http.StatusTemporaryRedirect)

			return
		}

		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	var bundle []byte

	for _, s := range []*httptest.Server{server, other} {
		bundle = append(bundle, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})...)
	}

	f.caFile = filepath.Join(root, "ca.pem")
	if err := os.WriteFile(f.caFile, bundle, 0o600); err != nil {
		t.Fatal(err)
	}

	f.origin = server.URL + "/git"
	f.shim = filepath.Join(root, "bin", "git")

	script := "#!/bin/sh\n" +
		"n=$(date +%s%N)$$\n" +
		"/usr/bin/env > '" + f.record + "'/env.$n\n" +
		"printf '%s\\n' \"$@\" > '" + f.record + "'/argv.$n\n" +
		"GIT_TRACE='" + f.record + "'/trace.$n exec '" + git + "' \"$@\"\n"

	if err := os.MkdirAll(filepath.Dir(f.shim), 0o700); err != nil {
		t.Fatal(err)
	}

	//nolint:gosec // G306: a fake program.
	if err := os.WriteFile(f.shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	return f
}

func appendTo(list *atomic.Pointer[[]string], value string) {
	for {
		old := list.Load()

		var next []string
		if old != nil {
			next = append(next, *old...)
		}

		next = append(next, value)
		if list.CompareAndSwap(old, &next) {
			return
		}
	}
}

// source is the person's environment: the proxy they need for the open
// internet but not for loopback, a CA bundle, the ambient keys, and the SSH
// agent.
func (f *gitFixture) source(t *testing.T) config.Source {
	t.Helper()

	home := t.TempDir()

	source := config.Source{ //nolint:gosec // G101: a synthetic proxy URL.
		"PATH": filepath.Dir(f.shim) + ":/usr/bin:/bin", "HOME": home, "TMPDIR": home, "LANG": "C",
		"HTTPS_PROXY": "http://ada:proxy-secret@proxy.invalid:3128", "NO_PROXY": "127.0.0.1",
		"GIT_SSL_CAINFO": f.caFile, "SSH_AUTH_SOCK": "/agent.sock", "GIT_NO_LAZY_FETCH": "1",
		"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "http.extraHeader", "GIT_CONFIG_VALUE_0": "X-Ambient: synthetic-1",
	}
	for _, name := range ambientKeys {
		source[name] = "synthetic-" + name
	}

	return source
}

// run runs the shim git, as agnthub and the skills CLI run theirs, with the
// environment hep builds, and returns its combined output.
func (f *gitFixture) run(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	command := exec.CommandContext(ctx, f.shim, args...) //nolint:gosec // G204: the fixture's git shim.
	command.Env = env

	out, err := command.CombinedOutput()

	return string(out), err
}

// recorded is everything the shim recorded, by kind (env, argv, trace).
func (f *gitFixture) recorded(t *testing.T, kind string) string {
	t.Helper()

	files, err := filepath.Glob(filepath.Join(f.record, kind+".*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no %s recorded: %v", kind, err)
	}

	var all strings.Builder

	for _, file := range files {
		body, err := os.ReadFile(file) //nolint:gosec // G304: the test's own record.
		if err != nil {
			t.Fatal(err)
		}

		all.Write(body)
	}

	return all.String()
}

// TestGitFetchAuthenticatesWithOnlyTheBearer: a real git fetching from the
// Registry's origin through registry.Env succeeds with the bearer and not
// without it; the bearer is in no argument of git or its helpers (git's
// own trace shows them), only in the origin-scoped header setting; git's
// environment holds no unrelated key, no SSH agent and none of the person's
// own GIT_CONFIG_* settings, but the proxy and CA the fetch needs; and a
// Registry's redirect to another origin is not followed, so that origin
// receives nothing.
func TestGitFetchAuthenticatesWithOnlyTheBearer(t *testing.T) {
	t.Parallel()

	f := newGitFixture(t)
	source := f.source(t)
	url := f.origin + "/github.com/acme/agents.git"

	// Without the bearer the fetch fails at the Registry.
	if out, err := f.run(
		t,
		Env(source, f.origin, nil),
		"clone",
		"-q",
		url,
		filepath.Join(t.TempDir(), "x"),
	); err == nil ||
		f.authorized.Load() != 0 ||
		f.unauthorized.Load() == 0 {
		t.Fatalf("a fetch without the bearer = %v, %d authorized, %d refused:\n%s", err, f.authorized.Load(),
			f.unauthorized.Load(), out)
	}

	// With it, the fetch succeeds.
	dest := filepath.Join(t.TempDir(), "agents")
	if out, err := f.run(t, Env(source, f.origin, []byte(gitBearer)), "clone", "-q", url, dest); err != nil {
		t.Fatalf("an authenticated fetch failed: %v\n%s", err, out)
	}

	body, err := os.ReadFile(filepath.Join(dest, "agent.md")) //nolint:gosec // G304: the test's clone.
	if err != nil || string(body) != "reviewer\n" {
		t.Fatalf("the clone has %q, %v", body, err)
	}

	if f.authorized.Load() == 0 {
		t.Fatal("the Registry saw no authenticated request")
	}

	// The bearer is no argument of git or of the helpers it ran, and no
	// variable but the origin-scoped header setting.
	for _, kind := range []string{"argv", "trace"} {
		if strings.Contains(f.recorded(t, kind), gitBearer) {
			t.Fatalf("the bearer is in git's %s", kind)
		}
	}

	env := f.recorded(t, "env")
	header := "http." + f.origin + "/.extraHeader"

	for _, line := range strings.Split(env, "\n") {
		if strings.Contains(line, gitBearer) && !strings.HasPrefix(line, "GIT_CONFIG_VALUE_") {
			t.Fatalf("the bearer is in %q", line)
		}
	}

	if !strings.Contains(env, "="+header) || !strings.Contains(env, "=Authorization: Bearer "+gitBearer) {
		t.Fatalf("the bearer is not the Registry origin's header:\n%s", env)
	}

	// What git needs stays; no key, SSH agent or ambient git setting does.
	for _, kept := range []string{
		"HOME=", "HTTPS_PROXY=http://ada:proxy-secret@proxy.invalid:3128", "NO_PROXY=127.0.0.1",
		"GIT_SSL_CAINFO=" + f.caFile,
	} {
		if !strings.Contains(env, kept) {
			t.Fatalf("git lost %s:\n%s", kept, env)
		}
	}

	for _, never := range append([]string{"synthetic-", "SSH_AUTH_SOCK", "GIT_NO_LAZY_FETCH", "X-Ambient"}, ambientKeys...) {
		if strings.Contains(env, never) {
			t.Fatalf("git got %s:\n%s", never, env)
		}
	}

	// An authenticated Registry that redirects elsewhere: git does not follow.
	before := f.authorized.Load()

	out, err := f.run(t, Env(source, f.origin, []byte(gitBearer)), "ls-remote", f.origin+"/github.com/acme/moved.git")
	if err == nil || f.authorized.Load() == before || f.other.Load() != 0 {
		t.Fatalf("a redirect to a second origin: %v, second origin saw %d requests (%v):\n%s", err, f.other.Load(),
			f.otherAuth.Load(), out)
	}
}
