package cli_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// suiteHost is the Suite MCP's QA host: its origin is its audience.
const suiteHost = "mcp.os.qa.hepinfra.dev"

// httpClient is the fixture's HTTP client: the fake gateway's, with
// requests to the Suite MCP's QA origin sent to f.suite when set.
func (f *fixture) httpClient() *http.Client {
	client := f.gateway.Client()
	if f.suite == "" {
		return client
	}

	target, err := url.Parse(f.suite)
	if err != nil {
		f.t.Fatal(err)
	}

	return &http.Client{Transport: suiteRoute{base: client.Transport, target: target}}
}

// suiteRoute sends requests for the Suite's QA origin to target.
type suiteRoute struct {
	base   http.RoundTripper
	target *url.URL
}

func (s suiteRoute) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != suiteHost {
		return s.base.RoundTrip(req)
	}

	routed := req.Clone(req.Context())
	routed.URL.Scheme, routed.URL.Host, routed.Host = s.target.Scheme, s.target.Host, ""

	return s.base.RoundTrip(routed)
}

// suiteServer is a fake Suite MCP router at the root of its origin: it
// accepts hep's tokens for the Suite audience (with the mcp scope) and
// answers initialize. refuse makes it answer 401 to the next request, and
// denyOnce 403 access_denied (as the router answers a product the
// workspace's projection does not grant). turnOff makes the workspace turn
// the Suite off at tools/list: tools/list is answered 403 access_denied,
// and every later refresh for the Suite is refused.
type suiteServer struct {
	*httptest.Server
	authorized atomic.Int64
	refuse     atomic.Bool
	denyOnce   atomic.Bool
	// sessions makes initialize open a session (Mcp-Session-Id), and
	// denyReopen turns the Suite off at the second initialize, a session
	// reopened under a renewed token: it is answered 403 access_denied, and
	// every later refresh for the Suite is refused.
	sessions, denyReopen atomic.Bool
	initializes          atomic.Int64
	// answered is closed once the first request is answered.
	answered     chan struct{}
	answeredOnce atomic.Bool
	turnOff      atomic.Bool
	seen         atomic.Pointer[[]string]
}

// denyAccess answers as the Suite router's deny does for a token it knows
// but whose workspace does not grant the request (platform.Fail, 403
// access_denied, an RFC 9457 problem, no challenge).
func denyAccess(t *testing.T, w http.ResponseWriter) {
	t.Helper()

	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)

	if _, err := w.Write([]byte(`{"type":"about:blank","title":"Forbidden","status":403,` +
		`"code":"access_denied","detail":"access_denied"}`)); err != nil {
		t.Error(err)
	}
}

func newSuiteServer(t *testing.T, issuer *fakeIssuer) *suiteServer {
	t.Helper()

	s := &suiteServer{answered: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/" {
			w.WriteHeader(http.StatusNotFound)

			return
		}

		auth := r.Header.Get("Authorization")
		appendTo(&s.seen, auth)

		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}

		if strings.Contains(string(body), `"method":"tools/list"`) && s.turnOff.Load() {
			issuer.refuse(suiteAudience)
			denyAccess(t, w)

			return
		}

		initialize := strings.Contains(string(body), `"method":"initialize"`)
		if initialize && s.initializes.Add(1) > 1 && s.denyReopen.Load() {
			issuer.refuse(suiteAudience)
			denyAccess(t, w)

			return
		}

		if s.denyOnce.CompareAndSwap(true, false) {
			denyAccess(t, w)

			return
		}

		claims, _ := claimsOf(strings.TrimPrefix(auth, "Bearer "))
		if s.refuse.CompareAndSwap(true, false) || !issuer.validAccess(auth, suiteAudience) ||
			!slices.Contains(strings.Fields(claims.Scope), "mcp") {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		s.authorized.Add(1)
		w.Header().Set("Content-Type", "application/json")

		if initialize && s.sessions.Load() {
			w.Header().Set("Mcp-Session-Id", "s-"+strconv.FormatInt(s.initializes.Load(), 10))
		}

		if _, err := w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25",` +
			`"capabilities":{},"serverInfo":{"name":"suite","version":"1"}}}`)); err != nil {
			t.Error(err)
		}

		if s.answeredOnce.CompareAndSwap(false, true) {
			// On the wire before the test goes on.
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}

			close(s.answered)
		}
	}))
	t.Cleanup(s.Close)

	return s
}

// TestSuiteLoginMode: the Suite MCP installs on hep's sign-in in every
// harness with an MCP client; its stdio server sends tokens for the Suite's
// audience (its origin, with mcp) to the origin's root, and after a 401 one
// it has not sent before. hep status shows it without a key.
func TestSuiteLoginMode(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	suite := newSuiteServer(t, f.issuer)
	f.suite = suite.URL
	f.login()

	stdout, stderr, code := f.run("", "install", "suite", "--yes", "--harness", "omp,claude-code,codex,opencode,pi")
	if code != 0 || strings.Contains(stdout+stderr, "key") {
		t.Fatalf("install suite = %d, %q, %q", code, stdout, stderr)
	}

	args := `["mcp","serve","--env","qa","--server","suite","--auth","login"]`
	for _, file := range []string{".omp/agent/mcp.json", ".claude.json", ".pi/agent/mcp.json"} {
		if config := strings.Join(strings.Fields(f.read(file)), ""); !strings.Contains(config, `"suite-qa":`) ||
			!strings.Contains(config, args) {
			t.Fatalf("%s does not run the Suite on hep's sign-in:\n%s", file, f.read(file))
		}
	}

	if config := f.read(".codex/config.toml"); !strings.Contains(config, "[mcp_servers.suite-qa]") ||
		!strings.Contains(config, `args = ["mcp", "serve", "--env", "qa", "--server", "suite", "--auth", "login"]`) {
		t.Fatalf("Codex's Suite server:\n%s", config)
	}

	if f.ring.secrets[credentials.Service+"/suite-qa.hepinfra.dev"] != "" {
		t.Fatal("the Suite stored a key")
	}

	stdout, stderr, code = f.run(initialize, "mcp", "serve", "--server", "suite", "--auth", "login")
	if code != 0 || !strings.Contains(stdout, `"serverInfo":{"name":"suite"`) || suite.authorized.Load() != 1 {
		t.Fatalf("serve = %d, %q, %q", code, stdout, stderr)
	}

	suite.refuse.Store(true)

	stdout, stderr, code = f.run(initialize, "mcp", "serve", "--server", "suite", "--auth", "login")
	if code != 0 || !strings.Contains(stdout, `"serverInfo":{"name":"suite"`) || suite.authorized.Load() != 2 {
		t.Fatalf("serve after a 401 = %d, %q, %q", code, stdout, stderr)
	}

	seen := listOf(&suite.seen)
	if len(seen) != 3 || seen[1] == seen[2] || seen[0] != seen[1] {
		t.Fatalf("the refused token was sent again: %d requests", len(seen))
	}

	if strings.Contains(stdout+stderr, "rt-") || strings.Contains(stdout+stderr, ".sig") {
		t.Fatal("serve printed a token")
	}

	var status struct {
		Suite struct {
			SignIn struct {
				Granted  *bool `json:"granted"`
				SignedIn bool  `json:"signed_in"`
			} `json:"sign_in"`
			Endpoint string  `json:"endpoint"`
			Key      *string `json:"key"`
			Installs []struct {
				Auth string `json:"auth"`
			} `json:"installs"`
		} `json:"suite"`
	}

	stdout = f.mustRun("", "status", "--json")
	if sonic.Unmarshal([]byte(stdout), &status) != nil || !status.Suite.SignIn.SignedIn ||
		status.Suite.SignIn.Granted == nil || !*status.Suite.SignIn.Granted || len(status.Suite.Installs) != 5 ||
		status.Suite.Installs[0].Auth != "login" || status.Suite.Key != nil ||
		status.Suite.Endpoint != "https://"+suiteHost+"/" {
		t.Fatalf("status --json = %s", stdout)
	}

	stdout = f.mustRun("", "status")
	if !strings.Contains(stdout, "hepos Suite MCP (MCP server suite-qa, https://"+suiteHost+"/)\n") ||
		!strings.Contains(stdout, "hep's sign-in: "+issuerEmail) {
		t.Fatalf("status:\n%s", stdout)
	}
}

// TestSuiteIsLoginOnly: the Suite takes only a person's token, so it has no
// key mode: `hep install suite` has no --auth or --key-stdin, its server
// refuses --auth key, and `hep install --auth key` skips it without reading
// a key line for it.
func TestSuiteIsLoginOnly(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"install", "suite", "--auth", "key", "--yes", "--harness", "omp"},
		{"install", "suite", "--key-stdin", "--yes", "--harness", "omp"},
		{"mcp", "serve", "--server", "suite", "--auth", "key"},
	} {
		f := newFixture(t)

		_, stderr, code := f.run(testKey+"\n", args...)
		if code != int(exit.Usage) || f.exists(".omp/agent/mcp.json") {
			t.Fatalf("%v = %d, %q", args, code, stderr)
		}
	}

	f := newFixture(t)

	stdout, stderr, code := f.run(testKey+"\n"+testKey2+"\n", "install", "--yes", "--auth", "key", "--key-stdin",
		"--harness", "omp")
	if code != 0 || !strings.Contains(stderr, "hepos Suite MCP: skipped") ||
		strings.Contains(f.read(".omp/agent/mcp.json"), "suite-qa") ||
		f.ring.secrets[credentials.Service+"/hepm-qa.hepinfra.dev"] != testKey2 {
		t.Fatalf("install --auth key = %d, %q, %q", code, stdout, stderr)
	}
}

// TestSuiteNotGranted: a sign-in without the Suite stops its server at once
// with the way back, and sends nothing.
func TestSuiteNotGranted(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	suite := newSuiteServer(t, f.issuer)
	f.suite = suite.URL
	f.issuer.refuse(suiteAudience)
	f.login()

	_, stderr, code := f.run(initialize, "mcp", "serve", "--server", "suite", "--auth", "login")
	if code != int(exit.Auth) || !strings.Contains(stderr, "hepos Suite MCP is not part of hep's hepos sign-in") ||
		len(listOf(&suite.seen)) != 0 {
		t.Fatalf("serve without the Suite = %d, %q", code, stderr)
	}

	_, stderr, code = f.run("", "install", "suite", "--yes", "--harness", "omp")
	if code != 0 || !strings.Contains(stderr, "hepos Suite MCP is not part of hep's hepos sign-in") {
		t.Fatalf("install suite without the Suite = %d, %q", code, stderr)
	}
}

// TestSuiteNotGrantedWhileServing: once the workspace turns the Suite off,
// the router answers 403 access_denied, and the token cannot be renewed
// (the issuer answers invalid_target): the server answers the request with
// the way back and stops with exit 5, so the harness starts it again rather
// than talk to a server that cannot work.
func TestSuiteNotGrantedWhileServing(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	suite := newSuiteServer(t, f.issuer)
	f.suite = suite.URL
	f.login()
	suite.turnOff.Store(true)

	stdout, stderr, code := f.run(initialize+`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n",
		"mcp", "serve", "--server", "suite", "--auth", "login")
	if code != int(exit.Auth) || !strings.Contains(stdout, `"id":2,"error"`) ||
		!strings.Contains(stdout, "hepos Suite MCP is not part of hep's hepos sign-in") ||
		!strings.Contains(stderr, "run `hep login --env qa`") {
		t.Fatalf("serve after the Suite was turned off = %d, %q, %q", code, stdout, stderr)
	}

	if strings.Contains(stdout+stderr, "rt-") || strings.Contains(stdout+stderr, ".sig") {
		t.Fatal("serve printed a token")
	}
}

// TestSuiteUninstallLogout: uninstall suite --logout signs hep out once no
// install of any product uses its sign-in, keeps it while another does, and
// has no key to delete.
func TestSuiteUninstallLogout(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "suite", "--yes", "--harness", "omp")
	f.mustRun("", "install", "hepm", "--yes", "--harness", "codex")

	stdout := f.mustRun("", "uninstall", "suite", "--yes", "--logout")
	if f.session() == "" || f.issuer.revokes.Load() != 0 || strings.Contains(stdout, "key") ||
		!strings.Contains(stdout, "Kept hep's sign-in: Codex (hepos MCP Gateway) still use it") {
		t.Fatalf("the Suite's --logout with hepm on hep's sign-in = %q", stdout)
	}

	f.mustRun("", "install", "suite", "--yes", "--harness", "omp")

	stdout = f.mustRun("", "uninstall", "hepm", "--yes", "--logout")
	if f.session() == "" || !strings.Contains(stdout, "Kept hep's sign-in: omp (hepos Suite MCP) still use it") {
		t.Fatalf("hepm's --logout with the Suite on hep's sign-in = %q", stdout)
	}

	stdout = f.mustRun("", "uninstall", "suite", "--yes", "--logout", "--json")
	if f.session() != "" || f.issuer.revokes.Load() != 1 || !strings.Contains(stdout, `"session":"signed_out"`) ||
		strings.Contains(stdout, "key") {
		t.Fatalf("the last --logout = %q", stdout)
	}
}

// TestSuiteAccessDeniedRenews: a 403 access_denied the issuer still grants
// a fresh token for (the router's projection lagged) is retried once with
// a token the router was not sent, and the server goes on.
func TestSuiteAccessDeniedRenews(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	suite := newSuiteServer(t, f.issuer)
	f.suite = suite.URL
	f.login()
	f.mustRun("", "install", "suite", "--yes", "--harness", "omp")
	suite.denyOnce.Store(true)

	refreshes := f.issuer.refreshes.Load()

	stdout, stderr, code := f.run(initialize, "mcp", "serve", "--server", "suite", "--auth", "login")
	if code != 0 || !strings.Contains(stdout, `"serverInfo":{"name":"suite"`) || suite.authorized.Load() != 1 ||
		f.issuer.refreshes.Load() != refreshes+1 {
		t.Fatalf("serve after a 403 access_denied = %d, %q, %q", code, stdout, stderr)
	}

	if seen := listOf(&suite.seen); len(seen) != 2 || seen[0] == seen[1] {
		t.Fatalf("the denied token was sent again: %d requests", len(seen))
	}
}

// TestSuiteReopenDenied: under a session, a renewed token needs the session
// reopened first; when the router denies that reopen (403 access_denied,
// the Suite turned off) the token is renewed once more, and the issuer's
// refusal ends the server with exit 5, as for any request.
func TestSuiteReopenDenied(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	suite := newSuiteServer(t, f.issuer)
	f.suite = suite.URL
	f.login()
	suite.sessions.Store(true)
	suite.denyReopen.Store(true)

	// The clock the running server reads, moved with the issuer's.
	var offset atomic.Int64

	f.now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }

	stdin, input := io.Pipe()
	f.stdin = stdin

	type result struct {
		stdout, stderr string
		code           int
	}

	done := make(chan result, 1)

	go func() {
		stdout, stderr, code := f.run("", "mcp", "serve", "--server", "suite", "--auth", "login")
		done <- result{stdout, stderr, code}
	}()

	if _, err := io.WriteString(input, initialize); err != nil {
		t.Fatal(err)
	}

	select {
	case <-suite.answered:
	case <-time.After(10 * time.Second):
		t.Fatal("initialize was not answered")
	}

	// The token held nears its end: the next request goes under a renewed
	// one, which needs the session reopened.
	shift := int64(14*time.Minute + 30*time.Second)
	offset.Store(shift)
	f.issuer.offset.Store(shift)

	if _, err := io.WriteString(input, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n"); err != nil {
		t.Fatal(err)
	}

	var served result

	select {
	case served = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not stop")
	}

	if err := input.Close(); err != nil {
		t.Fatal(err)
	}

	if served.code != int(exit.Auth) || suite.initializes.Load() != 2 ||
		!strings.Contains(served.stdout, `"id":2,"error"`) ||
		!strings.Contains(served.stdout, "hepos Suite MCP is not part of hep's hepos sign-in") {
		t.Fatalf("serve with its reopen denied = %d, %q, %q", served.code, served.stdout, served.stderr)
	}
}
