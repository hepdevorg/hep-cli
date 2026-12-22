package cli_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	betaBrainKey   = "hep_" + "betabetabetabetabetabetabetabetabetabetabetabetabetabetabetabetabetabetabetabetabetabeta"
	workspaceRead  = "GET /v1/workspace"
	resolveRead    = "GET /v1/resolve?project=accounts"
	renderRequest  = "POST /v1/render"
	compareRequest = "POST /v1/compare"
	captureRequest = "POST /v1/capture"
	writeRequest   = "PUT /v1/vault/me/learnings/note.md"
)

// brainWorkspaceFixture is signed in to Acme QA, with a checkout and a Brain
// that knows from each credential which workspace it is for.
type brainWorkspaceFixture struct {
	*fixture
	// received are the requests, each with the workspace it reached.
	received atomic.Pointer[[]string]
	// before, when set, runs once, before the first answer to its request;
	// refused then makes that answer a 401.
	before  map[string]func()
	refused bool
	once    sync.Once
	// noRead makes Brain refuse to tell the workspace.
	noRead bool
}

func newBrainWorkspaceFixture(t *testing.T) *brainWorkspaceFixture {
	t.Helper()

	f := &brainWorkspaceFixture{fixture: newFixture(t)}
	// Another terminal reads and writes the sign-in at the same time, which the
	// in-memory keyring does not allow.
	f.keyringDown = true

	brain := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(brain.Close)

	f.brainURL = brain.URL
	// Without a PATH hep looks for git in the system's directories.
	f.env = config.Source{"PATH": ""}

	f.write("project/.git/config", "")
	f.write("project/.git/HEAD", "ref: refs/heads/main\n")

	for _, dir := range []string{"objects", "refs"} {
		if err := os.Mkdir(f.path("project/.git/"+dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	f.login()

	return f
}

func (f *brainWorkspaceFixture) serve(w http.ResponseWriter, r *http.Request) {
	bearer := r.Header.Get("Authorization")
	claims, _ := claimsOf(strings.TrimPrefix(bearer, "Bearer "))
	workspace := claims.Workspace

	switch {
	case bearer == "Bearer "+betaBrainKey:
		workspace = betaWorkspace
	case bearer == "Bearer "+testKey:
		workspace = acmeWorkspace
	case !f.issuer.validAccess(bearer, brainAudience):
		f.t.Errorf("%s has no valid credential", r.URL.Path)
	}

	request := r.Method + " " + r.URL.RequestURI()
	appendTo(&f.received, request+" "+workspace)

	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Error(err)
	}

	refused := false

	if before := f.before[request]; before != nil {
		f.once.Do(func() {
			before()

			refused = f.refused
		})
	}

	w.Header().Set("Content-Type", "application/json")

	switch {
	case refused:
		w.WriteHeader(http.StatusUnauthorized)
	case request == workspaceRead && f.noRead:
		w.WriteHeader(http.StatusForbidden)
	case request == workspaceRead:
		fmt.Fprintf(w, `{"id":%q}`, strings.ToUpper(workspace))
	case request == resolveRead:
		fmt.Fprint(w, `{"chain":["/company","/projects/accounts"],"resolution_etag":"abc"}`)
	case request == renderRequest && strings.Contains(string(body), `"personal"`):
		fmt.Fprint(w, `{"resolution_etag":"p","agents_md":"","files":[],"rules":[]}`)
	case request == renderRequest:
		fmt.Fprint(w, `{"resolution_etag":"c","agents_md":"shared","files":[],"rules":[]}`)
	case request == compareRequest:
		fmt.Fprint(w, `{"mode":"hybrid","comparison":"proof","items":[]}`)
	case request == captureRequest:
		fmt.Fprint(w, brainRecorded)
	case request == writeRequest:
		fmt.Fprint(w, `{"id":"`+searchID+`","revision":1,"state":"accepted"}`)
	default:
		f.t.Errorf("unexpected %s", request)
	}
}

// switchWorkspace is another terminal running `hep workspaces use`.
func (f *brainWorkspaceFixture) switchWorkspace() {
	if _, stderr, code := f.run("", "workspaces", "use", betaWorkspace); code != 0 {
		f.t.Errorf("workspaces use = %d, %s", code, stderr)
	}
}

// take returns the requests received since the last call.
func (f *brainWorkspaceFixture) take() []string {
	received := listOf(&f.received)
	f.received.Store(nil)

	return received
}

// brainWrites are the commands that write, or fetch for writing, with the
// requests each sends once the workspace is confirmed and the file it writes.
var brainWrites = []struct {
	name, input, file string
	args, requests    []string
}{
	{
		name: "init", args: []string{"init", "--project", "accounts"}, requests: []string{resolveRead},
		file: "project/.brain.yaml",
	},
	{
		name: "sync", args: []string{"sync"}, requests: []string{renderRequest, renderRequest},
		file: "project/AGENTS.md",
	},
	{
		name: "capture", args: []string{"capture", "--stdin", "--compare"}, input: "{" + brainCapture + "}",
		requests: []string{compareRequest, captureRequest},
	},
	{
		name: "write", args: []string{"write", "/me/learnings/note.md"}, input: "note",
		requests: []string{writeRequest},
	},
}

// brain runs one of brainWrites, ready to succeed, for the workspace acme.
func (f *brainWorkspaceFixture) brain(i int, options ...string) (stderr string, code int) {
	f.t.Helper()

	c := brainWrites[i]
	if c.name == "sync" {
		f.write("project/.brain.yaml", "version: 1\nproject: accounts\ninclude: [{scope: /company}]\n")
	}

	args := append([]string{"brain"}, c.args...)
	_, stderr, code = f.run(c.input, append(args, options...)...)

	return stderr, code
}

func reaching(requests []string, workspace string) []string {
	reached := make([]string, len(requests))
	for i, request := range requests {
		reached[i] = request + " " + workspace
	}

	return reached
}

func TestBrainWorkspaceConfirmed(t *testing.T) {
	t.Parallel()

	for i, c := range brainWrites {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newBrainWorkspaceFixture(t)

			stderr, code := f.brain(i, "--workspace", strings.ToUpper(acmeWorkspace))
			if code != 0 {
				t.Fatalf("exit %d: %s", code, stderr)
			}

			// One question for the whole command.
			want := reaching(append([]string{workspaceRead}, c.requests...), acmeWorkspace)
			if got := f.take(); !slices.Equal(got, want) {
				t.Errorf("requests = %q, want %q", got, want)
			}
		})
	}
}

func TestBrainWorkspaceSwitchedBefore(t *testing.T) {
	t.Parallel()

	for i, c := range brainWrites {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newBrainWorkspaceFixture(t)
			f.switchWorkspace()

			stderr, code := f.brain(i, "--workspace", acmeWorkspace)
			if code != int(exit.WrongWorkspace) || !strings.Contains(stderr, betaWorkspace+", not "+acmeWorkspace) ||
				!strings.Contains(stderr, "hep workspaces use "+acmeWorkspace+" --env qa") {
				t.Errorf("exit %d: %s", code, stderr)
			}

			if got := f.take(); !slices.Equal(got, reaching([]string{workspaceRead}, betaWorkspace)) {
				t.Errorf("requests = %q", got)
			}

			if c.file != "" && f.exists(c.file) != (c.name == "sync" && c.file == "project/.brain.yaml") {
				t.Errorf("a refused %s wrote %s", c.name, c.file)
			}

			// Without the option the command works where the sign-in is, as before.
			if stderr, code = f.brain(i); code != 0 {
				t.Errorf("without --workspace: exit %d: %s", code, stderr)
			}

			if got := f.take(); !slices.Equal(got, reaching(c.requests, betaWorkspace)) {
				t.Errorf("requests without --workspace = %q", got)
			}
		})
	}
}

// TestBrainWorkspaceSwitchedBetweenRequests: what the command still had to do
// does not happen, in either workspace.
func TestBrainWorkspaceSwitchedBetweenRequests(t *testing.T) {
	t.Parallel()

	for i, c := range brainWrites {
		if len(c.requests) < 2 {
			continue
		}

		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newBrainWorkspaceFixture(t)
			f.before = map[string]func(){c.requests[0]: f.switchWorkspace}

			stderr, code := f.brain(i, "--workspace", acmeWorkspace)
			if code != int(exit.WrongWorkspace) {
				t.Errorf("exit %d: %s", code, stderr)
			}

			if got := f.take(); !slices.Equal(got, reaching([]string{workspaceRead, c.requests[0]}, acmeWorkspace)) {
				t.Errorf("requests = %q", got)
			}

			if c.file != "" && f.exists(c.file) {
				t.Errorf("an interrupted %s wrote %s", c.name, c.file)
			}
		})
	}
}

// TestBrainWorkspaceTokenRenewed: a new token is confirmed like the first.
func TestBrainWorkspaceTokenRenewed(t *testing.T) {
	t.Parallel()

	for i, c := range brainWrites {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			f := newBrainWorkspaceFixture(t)
			f.before, f.refused = map[string]func(){c.requests[0]: func() {}}, true

			if stderr, code := f.brain(i, "--workspace", acmeWorkspace); code != 0 {
				t.Errorf("exit %d: %s", code, stderr)
			}

			want := append([]string{workspaceRead, c.requests[0], workspaceRead}, c.requests...)
			if got := f.take(); !slices.Equal(got, reaching(want, acmeWorkspace)) {
				t.Errorf("requests = %q", got)
			}

			// The same, with a switch before hep can renew the token.
			f = newBrainWorkspaceFixture(t)
			f.before, f.refused = map[string]func(){c.requests[0]: f.switchWorkspace}, true

			if stderr, code := f.brain(i, "--workspace", acmeWorkspace); code != int(exit.WrongWorkspace) {
				t.Errorf("after a switch: exit %d: %s", code, stderr)
			}

			if got := f.take(); !slices.Equal(got, reaching([]string{workspaceRead, c.requests[0]}, acmeWorkspace)) {
				t.Errorf("requests after a switch = %q", got)
			}
		})
	}
}

// TestBrainWorkspaceSwitchedWhileRenewing: another terminal asks for a switch
// while the issuer has hep's request. Whichever is first, no request of the
// command reaches the other workspace.
func TestBrainWorkspaceSwitchedWhileRenewing(t *testing.T) {
	t.Parallel()

	f := newBrainWorkspaceFixture(t)

	var (
		once     sync.Once
		terminal sync.WaitGroup
	)

	renewing := func() { once.Do(func() { terminal.Go(f.switchWorkspace) }) }
	f.issuer.onRefresh.Store(&renewing)

	_, code := f.brain(2, "--workspace", acmeWorkspace)

	terminal.Wait()

	got := f.take()
	if code != 0 && code != int(exit.WrongWorkspace) || code == 0 && len(got) != 3 {
		t.Errorf("exit %d after %q", code, got)
	}

	for _, request := range got {
		if !strings.HasSuffix(request, acmeWorkspace) {
			t.Errorf("%s left the expected workspace", request)
		}
	}
}

// TestBrainWorkspaceWithoutBrainThere: hep cannot get a Brain token in the
// workspace it was switched to. The reason is still the switch.
func TestBrainWorkspaceWithoutBrainThere(t *testing.T) {
	t.Parallel()

	f := newBrainWorkspaceFixture(t)
	f.switchWorkspace()
	f.issuer.refuse(brainAudience)

	if stderr, code := f.brain(3, "--workspace", acmeWorkspace); code != int(exit.WrongWorkspace) {
		t.Errorf("exit %d: %s", code, stderr)
	}

	if stderr, code := f.brain(3, "--workspace", betaWorkspace); code != int(exit.Auth) {
		t.Errorf("in the right workspace: exit %d: %s", code, stderr)
	}
}

// TestBrainWorkspaceOfAKey: hep checks the credential it uses. A key wins over
// the sign-in, which is for the expected workspace here.
func TestBrainWorkspaceOfAKey(t *testing.T) {
	t.Parallel()

	for _, stored := range []bool{false, true} {
		use := func(f *brainWorkspaceFixture, key string) {
			if stored {
				f.mustRun(key+"\n", "key", "store", "brain", "--key-stdin")
			} else {
				f.env["HEP_BRAIN_API_KEY"] = key
			}
		}

		for i, c := range brainWrites {
			t.Run(fmt.Sprintf("%s stored=%t", c.name, stored), func(t *testing.T) {
				t.Parallel()

				f := newBrainWorkspaceFixture(t)
				use(f, betaBrainKey)

				stderr, code := f.brain(i, "--workspace", acmeWorkspace)
				if code != int(exit.WrongWorkspace) || !strings.Contains(stderr, "the Brain key is for workspace") ||
					strings.Contains(stderr, betaBrainKey) {
					t.Errorf("exit %d: %s", code, stderr)
				}

				if got := f.take(); !slices.Equal(got, reaching([]string{workspaceRead}, betaWorkspace)) {
					t.Errorf("requests = %q", got)
				}

				use(f, testKey)

				if stderr, code = f.brain(i, "--workspace", acmeWorkspace); code != 0 {
					t.Errorf("with a key of the workspace: exit %d: %s", code, stderr)
				}

				want := reaching(append([]string{workspaceRead}, c.requests...), acmeWorkspace)
				if got := f.take(); !slices.Equal(got, want) {
					t.Errorf("requests = %q, want %q", got, want)
				}
			})
		}
	}
}

func TestBrainWorkspaceNotConfirmed(t *testing.T) {
	t.Parallel()

	f := newBrainWorkspaceFixture(t)
	f.noRead = true

	if stderr, code := f.brain(3, "--workspace", acmeWorkspace); code != int(exit.Auth) ||
		!strings.Contains(stderr, "brain.read") {
		t.Errorf("exit %d: %s", code, stderr)
	}

	if got := f.take(); !slices.Equal(got, reaching([]string{workspaceRead}, acmeWorkspace)) {
		t.Errorf("requests = %q", got)
	}

	for _, id := range []string{"", "Acme QA", acmeWorkspace + "0"} {
		if _, code := f.brain(3, "--workspace", id); code != int(exit.Usage) {
			t.Errorf("--workspace %q = exit %d", id, code)
		}
	}

	// A render credential is for one project and tells no workspace.
	f.env["HEP_BRAIN_RENDER_TOKEN"] = "render-credential"

	if stderr, code := f.brain(1, "--check", "--workspace", acmeWorkspace); code != int(exit.Usage) {
		t.Errorf("a render credential = exit %d: %s", code, stderr)
	}

	if got := f.take(); got != nil {
		t.Errorf("refused options sent %q", got)
	}
}

func TestBrainWrongWorkspaceJSON(t *testing.T) {
	t.Parallel()

	f := newBrainWorkspaceFixture(t)
	f.switchWorkspace()

	stderr, _ := f.brain(2, "--json", "--workspace", acmeWorkspace)

	// The line before says where hep keeps its secrets.
	lines := strings.Split(strings.TrimSpace(stderr), "\n")

	var failure struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}

	if err := sonic.UnmarshalString(
		lines[len(lines)-1],
		&failure,
	); err != nil ||
		failure.Error.Code != "wrong_workspace" {
		t.Errorf("stderr = %s (%v)", stderr, err)
	}
}
