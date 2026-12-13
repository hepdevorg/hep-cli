package cli_test

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

// serviceURLVariables are the documented HEP_<SERVICE>_URL variables.
var serviceURLVariables = []string{
	"HEP_ISSUER_URL", "HEP_ACCOUNTS_API_URL", "HEP_ACCOUNTS_CONSOLE_URL", "HEP_GATEWAY_URL",
	"HEP_GATEWAY_CONSOLE_URL", "HEP_TODO_API_URL", "HEP_TODO_CONSOLE_URL", "HEP_APPROVALS_API_URL",
	"HEP_APPROVALS_CONSOLE_URL", "HEP_PUBLISH_API_URL", "HEP_FLOWS_API_URL", "HEP_FLOWS_CONSOLE_URL",
	"HEP_FLOWS_HOOKS_URL", "HEP_MCP_URL", "HEP_REGISTRY_API_URL", "HEP_REGISTRY_GIT_URL",
	"HEP_REGISTRY_CONSOLE_URL", "HEP_SUITE_MCP_URL", "HEP_CHAT_API_URL", "HEP_CHAT_CONSOLE_URL",
	"HEP_BRAIN_API_URL",
}

// newApprovalsStatusFixture answers `hep approvals status proposalID`.
func newApprovalsStatusFixture(t *testing.T) *approvalsFixture {
	t.Helper()

	f := newApprovalsFixture(t)
	f.answers["GET /v1/proposals/"+proposalID] = `{"id":"` + proposalID + `","title":"Checkout redesign",` +
		`"state":"open","current_revision":"` + f.revision() + `","verdict":"pending",` +
		`"tally":{"verdict":"pending","approvals":1,"decisions":[]},"revisions":[],"version":3}`
	f.answers["GET /v1/proposals/"+proposalID+"/revisions/"+f.revision()] = f.revisionView("pending", "")

	return f
}

func TestServiceURLOverrideIsHonoredAndAnnounced(t *testing.T) {
	t.Parallel()

	f := newApprovalsStatusFixture(t)

	want, stderr, code := f.run("approvals", "status", proposalID, "--json")
	if code != 0 || len(f.received()) == 0 {
		t.Fatalf("status without an override: exit %d: %s", code, stderr)
	}

	f.compiled = true
	f.vars = config.Source{"HEP_APPROVALS_API_URL": f.api.URL}

	stdout, stderr, code := f.run("approvals", "status", proposalID, "--json")
	if code != 0 || len(f.received()) == 0 {
		t.Fatalf("status did not answer through the overridden origin: exit %d: %s", code, stderr)
	}

	if stdout != want {
		t.Errorf("the override changed stdout:\n%s\nwant\n%s", stdout, want)
	}

	warning := "hep: HEP_APPROVALS_API_URL overrides hepos Approvals API with " + f.api.URL + "\n"
	if strings.Count(stderr, warning) != 1 {
		t.Errorf("stderr = %q; want the override announced once", stderr)
	}
}

func TestServiceURLOverridesRefuseAnythingButAnOrigin(t *testing.T) {
	t.Parallel()

	f := newApprovalsStatusFixture(t)

	for _, value := range []string{
		"http://api.approvals.qa.hepinfra.dev",
		"http://10.1.2.3:8080",
		f.api.URL + "/v1",
		f.api.URL + "/",
		"https://hep_overrideuser:overridepass@api.approvals.qa.hepinfra.dev",
		f.api.URL + "?token=hep_overridequery",
		f.api.URL + "#overridefragment",
		"ftp://api.approvals.qa.hepinfra.dev",
		"https://",
		"api.approvals.qa.hepinfra.dev",
		"HTTPS://API.APPROVALS.QA.HEPINFRA.DEV",
		"https://\u0430pi.approvals.qa.hepinfra.dev",
		"https://api.approvals.qa.hepinfra\u202e.dev",
		" " + f.api.URL,
		"",
	} {
		f.vars = config.Source{"HEP_APPROVALS_API_URL": value}

		stdout, stderr, code := f.run("approvals", "status", proposalID)
		if code != int(exit.Usage) || !strings.Contains(stderr, "HEP_APPROVALS_API_URL") {
			t.Errorf("%q: exit %d, %s; want %d naming the variable", value, code, stderr, exit.Usage)
		}

		if len(strings.TrimSpace(value)) > len("https://") &&
			strings.Contains(stdout+stderr, strings.TrimSpace(value)) {
			t.Errorf("%q: the refused value was printed: %s", value, stdout+stderr)
		}

		for _, part := range []string{"overridepass", "overrideuser", "overridequery", "overridefragment"} {
			if strings.Contains(stdout+stderr, part) {
				t.Errorf("%q: part of the refused value was printed: %s", value, stdout+stderr)
			}
		}

		if calls := f.received(); len(calls) != 0 {
			t.Errorf("%q: %d requests were sent before the refusal", value, len(calls))
		}
	}

	for _, variable := range serviceURLVariables {
		f.vars = config.Source{variable: "http://hosts.example"}

		_, stderr, code := f.run("approvals", "status", proposalID)
		if code != int(exit.Usage) || !strings.Contains(stderr, variable) ||
			strings.Contains(stderr, "hosts.example") || len(f.received()) != 0 {
			t.Errorf("%s: exit %d, %s; want %d naming it before any request", variable, code, stderr, exit.Usage)
		}
	}
}

func TestStoredKeysBelongToTheirHosts(t *testing.T) {
	t.Parallel()

	f := newApprovalsStatusFixture(t)
	f.key, f.ring = "", memRing{secrets: map[string]string{}}
	override := config.Source{"HEP_APPROVALS_API_URL": f.api.URL}
	overriddenKey := "hep_" + strings.Repeat("o", 88)

	store := func(key string, vars config.Source) {
		t.Helper()

		f.stdin, f.vars = key+"\n", vars
		defer func() { f.stdin = "" }()

		if _, stderr, code := f.run("key", "store", "approvals", "--key-stdin"); code != 0 {
			t.Fatalf("key store: exit %d: %s", code, stderr)
		}
	}

	status := func(vars config.Source) (int, []apiCall) {
		t.Helper()

		f.vars = vars
		_, _, code := f.run("approvals", "status", proposalID)

		return code, f.received()
	}

	bearers := func(calls []apiCall, key string) bool {
		for _, call := range calls {
			if call.auth != "Bearer "+key {
				return false
			}
		}

		return len(calls) != 0
	}

	store(approvalsKey, nil)

	if code, calls := status(override); code != int(exit.Auth) || len(calls) != 0 {
		t.Errorf("the key stored without overrides reached the overridden origin: exit %d", code)
	}

	store(overriddenKey, override)

	if !slices.ContainsFunc(
		slices.Collect(maps.Keys(f.ring.secrets)),
		regexp.MustCompile(`^hep/approvals-qa-[a-z2-7]{26}$`).MatchString,
	) {
		t.Errorf(
			"the overridden hosts' key is not named for them with a 128-bit hash: %v",
			slices.Collect(maps.Keys(f.ring.secrets)),
		)
	}

	// The fixture api accepts only approvalsKey: it refuses this one, after
	// recording what it was sent.
	if _, calls := status(override); !bearers(calls, overriddenKey) {
		t.Error("the overridden origin did not get its own key")
	}

	if code, calls := status(nil); code != 0 || !bearers(calls, approvalsKey) {
		t.Errorf("the compiled origin did not get its own key: exit %d", code)
	}

	f.ring.secrets = map[string]string{}

	store(overriddenKey, override)

	if code, calls := status(nil); code != int(exit.Auth) || len(calls) != 0 {
		t.Errorf("the key stored with overrides reached the compiled origin: exit %d", code)
	}
}

func TestQARealmDoesNotReuseEarlierCredentials(t *testing.T) {
	t.Parallel()

	ring := memRing{secrets: map[string]string{
		credentials.Service + "/approvals-qa": approvalsKey,
	}}
	approvals := newApprovalsAuthFixture(t, ring)
	approvals.run(exit.Auth, "approvals", "status", proposalID)

	if approvals.apiCalls != 0 {
		t.Fatal("the previous QA key reached the new origin")
	}

	f := newFixture(t)
	f.ring.secrets[credentials.Service+"/gateway-qa"] = testKey

	if out, _, code := f.run("", "gateway", "token", "--realm=qa.hepinfra.dev", "--harness", "omp"); out != "" ||
		code != int(exit.Auth) {
		t.Fatal("the new Gateway helper returned a previous QA key")
	}

	f.login()

	for _, args := range [][]string{
		{"gateway", "token", "--harness", "claude-code", "--auth", "login"},
		{"gateway", "token", "--harness", "claude-code", "--auth", "login", "--realm=other.example"},
	} {
		out, stderr, code := f.run("", args...)
		if code != int(exit.Blocked) || out != "" || !strings.Contains(stderr, "hep install gateway --env qa") {
			t.Fatal("the old Gateway helper could access the new sign-in or got no reinstall instruction")
		}
	}
}

func TestSignInsBelongToTheirHosts(t *testing.T) {
	t.Parallel()

	const overridden = "https://api.approvals.custom.example"

	compiled := newApprovalsAuthFixture(t, memRing{secrets: map[string]string{}})
	compiled.run(exit.OK, "login")
	compiled.env.Source["HEP_APPROVALS_API_URL"] = overridden

	output := compiled.run(exit.Auth, "approvals", "status", proposalID)
	if !strings.Contains(output, "hep login --env qa") || compiled.apiCalls != 0 || compiled.refreshes != 0 {
		t.Error("the compiled hosts' sign-in was used for an overridden origin")
	}

	other := newApprovalsAuthFixture(t, memRing{secrets: map[string]string{}})
	other.env.Source["HEP_APPROVALS_API_URL"] = overridden
	other.run(exit.OK, "login")
	delete(other.env.Source, "HEP_APPROVALS_API_URL")

	output = other.run(exit.Auth, "approvals", "status", proposalID)
	if !strings.Contains(output, "hep login --env qa") || other.apiCalls != 0 || other.refreshes != 0 {
		t.Error("an overridden hosts' sign-in was used for the compiled origin")
	}
}

func TestTodoHonorsItsOverriddenOrigins(t *testing.T) {
	t.Parallel()

	var out, errs bytes.Buffer

	key, home := "hep_"+strings.Repeat("t", 88), t.TempDir()
	env := &cli.Env{
		Stdin:       strings.NewReader(""),
		Stdout:      &out,
		Stderr:      &errs,
		AccountHome: home,
		Source: config.Source{
			"HOME": home, "HEP_TODO_API_KEY": key,
			"HEP_TODO_API_URL":     "https://api.todo.custom.example",
			"HEP_TODO_CONSOLE_URL": "https://app.todo.custom.example",
		},
		Todo: &cli.TodoHooks{
			HTTP: &http.Client{Transport: todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Scheme+"://"+r.URL.Host != "https://api.todo.custom.example" ||
					r.Header.Get("Authorization") != "Bearer "+key {
					t.Error("todo did not call the overridden API origin with its key")
				}

				return &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(`{"id":"TODO-1","title":"Pick","kind":"decision","rev":1}`)),
				}, nil
			})},
		},
	}

	code := cli.Execute(context.Background(), env, []string{"todo", "show", "TODO-1", "--full"})
	if code != 0 || !strings.Contains(out.String(), "https://app.todo.custom.example/inbox?decision=TODO-1") {
		t.Errorf("exit %d, %s %s; want the overridden console's inbox", code, out.String(), errs.String())
	}
}

func TestHarnessCommandsRefuseOverriddenHosts(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"install", "gateway", "--yes"},
		{"install", "--yes"},
		{"gateway", "token", "--harness", "omp"},
		{"mcp", "serve", "--server", "hepm", "--auth", "key"},
		{"mcp", "serve", "--server", "suite", "--auth", "login"},
		{"uninstall", "gateway", "--yes", "--logout"},
		{"uninstall", "hepm", "--yes", "--logout"},
		{"uninstall", "registry", "--yes", "--logout"},
	} {
		var out, errs bytes.Buffer

		home := t.TempDir()
		env := &cli.Env{
			Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errs, AccountHome: home,
			Source:   config.Source{"HOME": home, "HEP_GATEWAY_URL": "https://gw.llm.custom.example"},
			Keyring:  memRing{secrets: map[string]string{}},
			Terminal: func(any) bool { return false },
			Gateway: &cli.GatewayHooks{HTTP: &http.Client{Transport: todoRoundTripFunc(
				func(*http.Request) (*http.Response, error) {
					t.Error("a harness command made a request with overridden hosts")

					return nil, os.ErrPermission
				})}},
		}

		code := cli.Execute(context.Background(), env, args)
		if code != int(exit.Usage) || !strings.Contains(errs.String(), "HEP_GATEWAY_URL") {
			t.Errorf("%v: exit %d, %s; want %d naming the variable", args, code, errs.String(), exit.Usage)
		}

		if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
			t.Errorf("%v: wrote %d entries into the home directory", args, len(entries))
		}
	}
}

func TestSignInThroughOverriddenIssuer(t *testing.T) {
	t.Parallel()

	const overriddenSuite = "https://mcp.os.custom.example"

	f := newFixture(t)
	compiled := f.issuer

	issuer := newFakeIssuer(t)
	issuerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !issuer.serve(w, r) {
			t.Error("unexpected request to the overridden issuer")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(issuerServer.Close)
	issuer.base = issuerServer.URL
	issuer.refuse(overriddenSuite, hepmAudience, registryAudience, flowsAudience, publishAudience, chatAudience)

	var reads atomic.Int64

	accounts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)

		if !issuer.validAccess(r.Header.Get("Authorization"), accountsAudience) || r.URL.Path != "/v1/me/workspaces" {
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		if _, err := io.WriteString(w, workspacesJSON); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(accounts.Close)

	f.login("--env", "qa")

	railway := f.session()
	if railway == "" || compiled.redemptions.Load() != 1 {
		t.Fatal("the compiled issuer's sign-in was not stored")
	}

	f.env = config.Source{
		"HEP_ISSUER_URL": issuerServer.URL, "HEP_ACCOUNTS_API_URL": accounts.URL, "HEP_SUITE_MCP_URL": overriddenSuite,
	}

	stdout, stderr := f.login("--env", "qa", "--json")
	if issuer.redemptions.Load() != 1 || compiled.redemptions.Load() != 1 || compiled.refreshes.Load() != 0 {
		t.Fatalf("login did not sign in through the overridden issuer: %s %s", stdout, stderr)
	}

	if !strings.Contains(stderr, "hep: HEP_ISSUER_URL overrides the hepos issuer with "+issuerServer.URL+"\n") ||
		!strings.Contains(stdout, `"id":"todo"`) {
		t.Errorf("login: %s %s", stdout, stderr)
	}

	resources := listOf(&issuer.resources)
	if slices.Contains(resources, suiteAudience) || slices.Contains(listOf(&compiled.resources), overriddenSuite) {
		t.Errorf("the Suite audience did not follow HEP_SUITE_MCP_URL: %v", resources)
	}

	if f.session() != railway {
		t.Error("the overridden sign-in replaced the compiled issuer's")
	}

	stdout, stderr, code := f.run("", "workspaces", "list", "--json")
	if code != 0 || reads.Load() == 0 || !strings.Contains(stdout, "Acme QA") {
		t.Errorf("workspaces through the overridden account API: exit %d, %s %s", code, stdout, stderr)
	}

	stdout, stderr, code = f.run("", "logout", "--json")
	if code != 0 || !strings.Contains(stdout, `"signed_out":true`) || issuer.revokes.Load() != 1 ||
		compiled.revokes.Load() != 0 || f.session() != railway {
		t.Errorf("logout did not end only the overridden sign-in: exit %d, %s %s", code, stdout, stderr)
	}

	f.env = nil

	if _, stderr, code = f.run("", "logout", "--json"); code != 0 || compiled.revokes.Load() != 1 ||
		issuer.revokes.Load() != 1 || f.session() != "" {
		t.Errorf("logout without overrides did not end the compiled sign-in: exit %d, %s", code, stderr)
	}
}

// TestUninstallLogoutKeepsCompiledSignInsFromOverriddenHosts: Pi's sign-in,
// made for the compiled issuer, is never sent to an overridden one.
func TestUninstallLogoutKeepsCompiledSignInsFromOverriddenHosts(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "pi")
	f.write(".pi/agent/auth.json", `{"hep-qa-infra":{"type":"oauth","access":"a","refresh":"rt-pi","expires":1}}`)

	other := newFakeIssuer(t)
	otherServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other.serve(w, r)
	}))
	t.Cleanup(otherServer.Close)
	other.base = otherServer.URL
	f.env = config.Source{"HEP_ISSUER_URL": otherServer.URL}

	_, stderr, code := f.run("", "uninstall", "gateway", "--yes", "--logout")
	if code != int(exit.Usage) || !strings.Contains(stderr, "HEP_ISSUER_URL") || other.revokes.Load() != 0 ||
		f.issuer.revokes.Load() != 0 || strings.Contains(stderr, "signed out") {
		t.Errorf("uninstall --logout with an overridden issuer = %d, %q", code, stderr)
	}

	if !strings.Contains(f.read(".pi/agent/auth.json"), "rt-pi") {
		t.Error("Pi's sign-in was removed")
	}
}

// TestProductKeysBelongToTheirHosts: a product key stored for the compiled
// hosts is not the key of overridden ones.
func TestProductKeysBelongToTheirHosts(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.ring.secrets[credentials.Service+"/hepm-qa.hepinfra.dev"] = scopedKey("m")

	key := func() string {
		t.Helper()

		stdout, stderr, code := f.run("", "status", "--json")
		if code != 0 {
			t.Fatalf("status = %d, %q", code, stderr)
		}

		var report struct {
			HEPM struct {
				Key string `json:"key"`
			} `json:"hepm"`
		}

		if err := sonic.UnmarshalString(stdout, &report); err != nil {
			t.Fatal(err)
		}

		return report.HEPM.Key
	}

	if got := key(); got != "keyring" {
		t.Fatalf("compiled hosts' hepm key = %q; want keyring", got)
	}

	f.env = config.Source{"HEP_MCP_URL": "https://gw.mcp.custom.example"}

	if got := key(); got != "missing" {
		t.Errorf("overridden hosts' hepm key = %q; want missing", got)
	}
}

// TestSignInThroughAnyLoopbackIssuer: an http issuer on any loopback
// address the override accepts also serves hep's sign-in.
func TestSignInThroughAnyLoopbackIssuer(t *testing.T) {
	t.Parallel()

	issuer := newFakeIssuer(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !issuer.serve(w, r) {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	// 127.0.0.2 need not be configured: every connection reaches server.
	issuer.base = "http://127.0.0.2:8080"
	dial := func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}

	var out, errs bytes.Buffer

	home := t.TempDir()
	env := &cli.Env{
		Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errs, AccountHome: home,
		Source:   config.Source{"HOME": home, "HEP_ISSUER_URL": issuer.base},
		Keyring:  memRing{secrets: map[string]string{}},
		Terminal: func(any) bool { return false },
		Gateway: &cli.GatewayHooks{
			HTTP:     &http.Client{Transport: &http.Transport{DialContext: dial}},
			Sleep:    func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
			Hostname: func() (string, error) { return "devbox", nil },
		},
	}

	if code := cli.Execute(context.Background(), env, []string{"login", "--json"}); code != 0 ||
		issuer.redemptions.Load() != 1 {
		t.Errorf("login through %s = %d, %s", issuer.base, code, errs.String())
	}
}

// TestOverriddenSignInIsNotTheInstalls: harness installs belong to the
// compiled hosts, so neither `hep logout` nor `hep status` ties an
// overridden sign-in to them.
func TestOverriddenSignInIsNotTheInstalls(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.login()
	f.mustRun("", "install", "gateway", "--yes", "--harness", "claude-code")

	statusSignIn := func() (bool, string) {
		t.Helper()

		stdout, stderr, code := f.run("", "status", "--json")
		if code != 0 {
			t.Fatalf("status = %d, %q", code, stderr)
		}

		var report struct {
			Gateway struct {
				Installs []struct {
					SignIn *struct{} `json:"sign_in"`
				} `json:"installs"`
			} `json:"gateway"`
		}

		if err := sonic.UnmarshalString(stdout, &report); err != nil || len(report.Gateway.Installs) != 1 {
			t.Fatalf("status --json = %s, %v", stdout, err)
		}

		return report.Gateway.Installs[0].SignIn != nil, stdout
	}

	if attributed, stdout := statusSignIn(); !attributed {
		t.Fatalf("the compiled sign-in is not shown for Claude Code: %s", stdout)
	}

	f.env = config.Source{"HEP_GATEWAY_URL": "https://gw.llm.custom.example"}

	if attributed, stdout := statusSignIn(); attributed {
		t.Errorf("status tied the overridden sign-in to a compiled-hosts install: %s", stdout)
	}

	stdout, stderr, code := f.run("", "logout", "--json")
	if code != 0 || !strings.Contains(stdout, `"used_by":[]`) {
		t.Errorf("logout with overrides = %d, %s %q; want no installs using the sign-in", code, stdout, stderr)
	}
}
