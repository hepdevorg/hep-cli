package cli_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const mcpConsole = "https://app.mcp.qa.hep.dev"

// mcpServer is a server as hepos MCP lists it.
func mcpServer(id, state, next, tools string) string {
	return fmt.Sprintf(`{"id":%q,"name":%q,"description":"About %s","official":true,"state":%q,"next":%q,`+
		`"tools":%s,"url":"%s/connections/%s?workspace=%s"}`, id, strings.ToUpper(id[:1])+id[1:], id, state, next, tools,
		mcpConsole, id, acmeWorkspace)
}

func mcpPage(cursor string, servers ...string) string {
	next := "null"
	if cursor != "" {
		next = `"` + cursor + `"`
	}

	return `{"workspace_id":"` + acmeWorkspace + `","servers":[` + strings.Join(servers, ",") + `],"next_cursor":` +
		next + `,"url":"` + mcpConsole + "/connections?workspace=" + acmeWorkspace + `"}`
}

// serve lets the command send request to hepos MCP.
func (f *overviewFixture) servesMCP(request, answer string) {
	f.extra[request] = hepmAudience
	f.answers[request] = answer
}

func TestMCPListJSON(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.servesMCP("GET /v1/servers?limit=20", mcpPage("next-1", mcpServer("linear", "connected", "none", "12"),
		mcpServer("notion", "can_request", "request", "null")))

	page := func(id string) string { return mcpConsole + "/connections/" + id + "?workspace=" + acmeWorkspace }
	want := `{"schema":"hep.mcp.list/v1","env":"qa","workspace":{"id":"` + acmeWorkspace + `","name":"Acme QA"},` +
		`"servers":[{"id":"linear","name":"Linear","description":"About linear","state":"connected","next":"none",` +
		`"tools":12,"url":"` + page("linear") + `","official":true},` +
		`{"id":"notion","name":"Notion","description":"About notion","state":"can_request","next":"request",` +
		`"tools":null,"url":"` + page("notion") + `","official":true}],"next_cursor":"next-1","more":true,` +
		`"url":"` + mcpConsole + "/connections?workspace=" + acmeWorkspace + `"}` + "\n"

	if got := f.mustRun("", "mcp", "list", "--json"); got != want {
		t.Errorf("mcp list --json =\n%s\nwant\n%s", got, want)
	}

	// Search words reach the service as one search, with the page asked for.
	f.servesMCP("GET /v1/servers?cursor=next-1&limit=5&q=google+drive", mcpPage(""))

	got := f.mustRun("", "mcp", "list", "google", " drive", "--limit", "5", "--cursor", "next-1", "--json")
	if !strings.Contains(got, `"servers":[],"next_cursor":null,"more":false,`) {
		t.Errorf("the last page = %s", got)
	}
}

func TestMCPListText(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.servesMCP("GET /v1/servers?limit=20&q=notes", mcpPage(
		"next-1",
		mcpServer("linear", "connected", "none", "1"),
		strings.Replace(
			mcpServer("wiki", "needs_connecting", "connect", "null"),
			"About wiki",
			`\u001b[31mRed\nline`,
			1,
		),
		mcpServer("later", "brand_new", "none", "null"),
	))

	want := `Acme QA · qa

Linear · connected · 1 tool
  About linear
  ` + mcpConsole + `/connections/linear?workspace=` + acmeWorkspace + `

Wiki · needs your account
  [31mRed line
  ` + mcpConsole + `/connections/wiki?workspace=` + acmeWorkspace + `

Later · brand new
  About later
  ` + mcpConsole + `/connections/later?workspace=` + acmeWorkspace + `

There are more: add search words, or --cursor next-1
`
	if got := f.mustRun("", "mcp", "list", "notes"); got != want {
		t.Errorf("mcp list =\n%s\nwant\n%s", got, want)
	}

	f.servesMCP("GET /v1/servers?limit=20&q=nothing", mcpPage(""))

	if got := f.mustRun("", "mcp", "list", "nothing"); !strings.Contains(got, "No MCP servers found.") {
		t.Errorf("an empty list = %q", got)
	}
}

func TestMCPListFailures(t *testing.T) {
	t.Parallel()

	const read = "GET /v1/servers?limit=20"

	f := newOverviewFixture(t)
	f.extra[read] = hepmAudience

	for _, tc := range []struct {
		name, answer, problem string
		status                int
		code                  exit.Code
	}{
		{name: "sign-in refused", status: 401, code: exit.Auth, problem: "signed_out"},
		{name: "no access", status: 403, code: exit.Auth, problem: "access_denied"},
		{name: "older service", status: 404, code: exit.Blocked, problem: "unsupported"},
		{name: "another search's cursor", answer: `{"code":"cursor_invalid"}`, status: 400, code: exit.Usage, problem: "cursor_invalid"},
		{name: "refused search", answer: `{"code":"request_invalid"}`, status: 400, code: exit.Usage, problem: "request_invalid"},
		{name: "outage", status: 503, code: exit.Failure, problem: "unavailable"},
		{name: "not an answer", answer: "<html>", code: exit.Failure},
		{name: "no servers in it", answer: `{"workspace_id":"` + acmeWorkspace + `"}`, code: exit.Failure},
		{name: "a cursor that is none", answer: mcpPage(`\u001b[2J`), code: exit.Failure},
		// Programs open these addresses in the person's browser.
		{
			name: "a page elsewhere", code: exit.Failure,
			answer: strings.Replace(mcpPage("", mcpServer("linear", "connected", "none", "1")),
				mcpConsole+"/connections/linear", "https://app.mcp.qa.hep.dev.evil.example/linear", 1),
		},
		{
			name: "another workspace", code: exit.Auth,
			answer: strings.Replace(mcpPage(""), acmeWorkspace, "0195a9de-a37e-7000-8000-0000000000ff", 1),
		},
	} {
		f.answers[read], f.status[read] = tc.answer, tc.status

		stdout, stderr, code := f.run("", "mcp", "list", "--json")

		var failure struct {
			Error struct{ Message, Problem string } `json:"error"`
		}
		if err := sonic.Unmarshal(
			[]byte(stderr[strings.LastIndex(strings.TrimSpace(stderr), "\n")+1:]),
			&failure,
		); err != nil {
			t.Fatalf("%s: %v in %q", tc.name, err, stderr)
		}

		if code != int(tc.code) || stdout != "" || failure.Error.Problem != tc.problem || failure.Error.Message == "" ||
			strings.ContainsAny(failure.Error.Message, "`") {
			t.Errorf("%s = %d, %q, %q; want %d %s", tc.name, code, stdout, stderr, tc.code, tc.problem)
		}
	}
}

func TestMCPListIsBoundedAndNeverSignsIn(t *testing.T) {
	t.Parallel()

	const read = "GET /v1/servers?limit=20"

	f := newOverviewFixture(t)
	f.servesMCP(read, mcpPage(""))

	f.hangs[read], f.overviewLimit = true, 200*time.Millisecond
	start := time.Now()

	_, stderr, code := f.run("", "mcp", "list", "--json")
	if code != int(exit.Failure) || !strings.Contains(stderr, `"problem":"timeout"`) ||
		time.Since(start) > 5*time.Second {
		t.Errorf("a service that does not answer = %d, %q after %s", code, stderr, time.Since(start))
	}

	f.mustRun("", "logout")

	asked := len(listOf(&f.received))

	stdout, stderr, code := f.run("", "mcp", "list")
	if code != int(exit.Auth) || stdout != "" || !strings.Contains(stderr, "hep login") {
		t.Errorf("signed out = %d, %q, %q", code, stdout, stderr)
	}

	if len(listOf(&f.received)) != asked {
		t.Error("a signed-out list asked the service")
	}
}

func TestMCPListRefusesBadFlagsBeforeAsking(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)

	for _, args := range [][]string{
		{"--limit", "0"},
		{"--limit", "51"},
		{"--limit", "many"},
		{"--cursor", ""},
		{"--cursor", "a b"},
		{strings.Repeat("a", 201)},
		{"--env", "staging"},
		{testKey},
		{"linear", "docs " + testKey},
		{"--cursor", testKey},
	} {
		if _, stderr, code := f.run(
			"",
			append([]string{"mcp", "list"}, args...)...); code != int(exit.Usage) ||
			stderr == "" || strings.Contains(stderr, testKey) {
			t.Errorf("mcp list %q = %d, %q", args, code, stderr)
		}
	}

	if asked := listOf(&f.received); len(asked) != 0 {
		t.Errorf("a usage error sent %q", asked)
	}
}

// TestMCPListUnreached: an answer that never comes, or stops, is an outage, and the
// message has neither the address nor the search.
func TestMCPListUnreached(t *testing.T) {
	t.Parallel()

	for name, answer := range map[string]http.HandlerFunc{
		"no answer": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"half an answer": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
		},
	} {
		f := newOverviewFixture(t)
		server := httptest.NewServer(answer)
		t.Cleanup(server.Close)

		f.env["HEP_MCP_URL"] = server.URL
		f.login("--replace")

		stdout, stderr, code := f.run("", "mcp", "list", "my secret plan", "--json")
		_, stderr, _ = strings.Cut(stderr, `{"error"`)

		if code != int(exit.Failure) || stdout != "" || !strings.Contains(stderr, `"problem":"unavailable"`) ||
			strings.Contains(
				stderr,
				"secret",
			) || strings.Contains(stderr, "127.0.0.1") || strings.Contains(stderr, "/v1/servers") {
			t.Errorf("%s = %d, %q", name, code, stderr)
		}
	}
}

// A switch in another terminal can change whose servers the answer has: they
// are not this workspace's counts.
func TestOverviewMCPOfAnotherWorkspace(t *testing.T) {
	t.Parallel()

	f := newOverviewFixture(t)
	f.answers[serversRead] = strings.Replace(
		f.answers[serversRead],
		acmeWorkspace,
		"0195a9de-a37e-7000-8000-0000000000ff",
		1,
	)

	onlyState(t, "mcp", f.overview()["mcp"], "unavailable")
}

// TestMCPListSaysWhyItCannotRead: a program can tell a missing sign-in, a missing
// workspace and a missing right apart, and gets the command to run apart from the
// sentence; a person gets both in one.
func TestMCPListSaysWhyItCannotRead(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, problem, next string
		before              func(f *overviewFixture)
	}{
		{"signed out", "signed_out", "hep login --env qa", func(f *overviewFixture) { f.mustRun("", "logout") }},
		{"sign-in ended", "signed_out", "hep login --env qa", func(f *overviewFixture) { f.issuer.ended.Store(true) }},
		{"no workspace", "no_workspace", "hep workspaces list --env qa", func(f *overviewFixture) {
			none := ""
			f.issuer.workspace.Store(&none)
			f.login("--replace")
		}},
		{"MCP not granted", "access_denied", "hep workspaces list --env qa", func(f *overviewFixture) {
			f.issuer.refuse(hepmAudience)
		}},
	} {
		f := newOverviewFixture(t)
		tc.before(f)

		var failure struct {
			Error struct{ Code, Message, Problem, Next string } `json:"error"`
		}

		stdout, stderr, code := f.run("", "mcp", "list", "--json")
		line := stderr[strings.LastIndex(strings.TrimSpace(stderr), "\n")+1:]

		if err := sonic.Unmarshal([]byte(line), &failure); err != nil {
			t.Fatalf("%s: %v in %q", tc.name, err, stderr)
		}

		got := failure.Error
		if code != int(exit.Auth) || stdout != "" || got.Problem != tc.problem || got.Next != tc.next ||
			got.Message == "" || strings.Contains(got.Message, "--env") || strings.Contains(got.Message, "`") {
			t.Errorf("%s = %d, %+v", tc.name, code, got)
		}

		if _, stderr, code = f.run("", "mcp", "list"); code != int(exit.Auth) ||
			!strings.Contains(stderr, "`"+tc.next+"`") {
			t.Errorf("%s in a terminal = %d, %q", tc.name, code, stderr)
		}
	}
}
