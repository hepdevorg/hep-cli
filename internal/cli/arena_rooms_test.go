package cli_test

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	arenaHost    = "app.arena.qa.hep.dev"
	captureHost  = "content.qa.hepvw.com"
	arenaAccess  = "fixture-arena-access" + fixtureWorkspaceClaims
	reviewOrigin = "https://app.approvals.qa.hep.dev"
)

// arenaFixture is a signed-in hep with a fake Arena beside a fake Approvals.
type arenaFixture struct {
	*approvalsAuthFixture

	answer string
	status int
	// capture answers downloads of evidence, at any URL that is a credential.
	capture func(*http.Request) *http.Response
	// calls are the requests Arena got: method, path and body.
	calls []string
	// renewed runs when Arena renews the agent's access.
	renewed func()
}

func (f *arenaFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == captureHost && f.capture != nil {
		if r.Header.Get("Authorization") != "" {
			f.t.Error("a credential went to the evidence host")
		}

		return f.capture(r), nil
	}

	if r.URL.Host == arenaHost {
		if r.URL.Path == "/daemon/connect" {
			return approvalsAuthReply(http.StatusServiceUnavailable, ""), nil
		}

		if r.Method == http.MethodDelete && r.URL.Path == "/api/hep/sessions/agent" {
			if r.Header.Get("Authorization") != "Bearer fixture-machine" {
				f.t.Error("the harness didn't leave with its machine key")
			}

			return approvalsAuthReply(http.StatusOK, "{}"), nil
		}

		if r.Header.Get("Authorization") != "Bearer "+arenaAccess {
			f.t.Error("Arena was not called with its own token")
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}

		f.calls = append(f.calls, r.Method+" "+r.URL.Path+" "+string(body))

		if r.Method == http.MethodPatch && r.URL.Path == "/api/hep/sessions/agent" {
			return approvalsAuthReply(http.StatusConflict, `{"error":"bo is taken","code":"NAME_TAKEN"}`), nil
		}

		if r.Method == http.MethodPut && r.URL.Path == "/api/hep/sessions/agent" {
			f.renewed()
		}

		return approvalsAuthReply(f.status, f.answer), nil
	}

	if r.URL.Path == "/oauth/token" && r.ParseForm() == nil && r.PostForm.Get("resource") == "arena-api" {
		// Accounts refuses a repeated one.
		if got := r.PostForm["workspace_id"]; !slices.Equal(got, []string{fixtureWorkspace}) {
			f.t.Errorf("asked for a token of workspaces %q", got)
		}

		return approvalsAuthReply(http.StatusOK, `{"access_token":"`+arenaAccess+`","refresh_token":"`+
			r.PostForm.Get("refresh_token")+`","token_type":"Bearer","expires_in":300}`), nil
	}

	return f.approvalsAuthFixture.RoundTrip(r)
}

func newArenaFixture(t *testing.T) *arenaFixture {
	t.Helper()

	f := &arenaFixture{
		approvalsAuthFixture: newApprovalsAuthFixture(
			t,
			memRing{secrets: map[string]string{}},
		),
		status: http.StatusCreated,
	}
	f.env.Gateway.HTTP = &http.Client{Transport: f}
	f.env.Approvals.HTTP = &http.Client{Transport: f}
	f.run(exit.OK, "login")

	return f
}

func TestArenaRoomsListsTheSignedInWorkspace(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	f.answer = `{"workspace":"` + fixtureWorkspace + `","rooms":["all","design"],"extra":"private"}`

	got := f.run(exit.OK, "alpha", "arena", "rooms", "--env", "qa", "--json")
	if strings.TrimSpace(got) != `{"workspace":"`+fixtureWorkspace+`","rooms":["all","design"]}` ||
		len(f.calls) != 1 || f.calls[0] != "GET /api/hep/rooms " {
		t.Fatalf("unexpected room list: %s %v", got, f.calls)
	}

	if got = f.run(exit.OK, "alpha", "arena", "rooms"); strings.TrimSpace(got) != "#all\n#design" {
		t.Fatalf("room display: %q", got)
	}

	f.answer = `{"workspace":"` + fixtureWorkspace + `","rooms":[]}`

	if got = f.run(exit.OK, "alpha", "arena", "rooms", "--json"); !strings.Contains(got, `"rooms":[]`) {
		t.Fatalf("expected an empty array: %s", got)
	}

	f.answer = `{"workspace":"other","rooms":["private"]}`

	if got = f.run(exit.Blocked, "alpha", "arena", "rooms", "--json"); strings.Contains(got, "private") {
		t.Fatal("printed another workspace's rooms")
	}
}

// The plugin tries again after a failure, and gives up when Arena refuses.
func TestArenaConnectTellsAnOutageFromARefusal(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	for status, want := range map[int]exit.Code{
		http.StatusBadGateway:         exit.Failure,
		http.StatusServiceUnavailable: exit.Failure,
		http.StatusForbidden:          exit.Blocked,
		http.StatusNotFound:           exit.NotFound,
	} {
		f.status, f.answer = status, `{"error":"no"}`
		f.run(want, "alpha", "arena", "connect", "--session=s")
	}
}

func TestArenaConnectVerifiesWorkspaceBeforeJoining(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	f.answer = `{"machineKey":"fixture-machine","agentToken":"fixture-agent","agentId":"agent",` +
		`"agentName":"ada","room":"design","workspace":"untrusted"}`

	f.run(exit.Blocked, "alpha", "arena", "connect", "--session=s", "--workspace=other")
	f.run(exit.Usage, "alpha", "arena", "connect", "--session=s", "--workspace=")
	f.run(exit.Usage, "alpha", "arena", "rooms", "--session=s")
	f.run(exit.Usage, "alpha", "arena", "join", "--workspace=other")

	if len(f.calls) != 0 {
		t.Fatalf("reached Arena before checking workspace or flags: %v", f.calls)
	}

	for _, guard := range [][]string{nil, {"--workspace=" + fixtureWorkspace}} {
		args := append([]string{"alpha", "arena", "connect", "--session=s", "--room=design"}, guard...)
		got := f.run(exit.OK, args...)

		first, _, _ := strings.Cut(got, "\n")
		if !strings.Contains(first, `"type":"joined"`) ||
			!strings.Contains(first, `"workspace":"`+fixtureWorkspace+`"`) ||
			strings.Contains(got, "fixture-") {
			t.Fatalf("unexpected join event: %s", got)
		}
	}
}

// RoundTrip fails the test when the rename doesn't carry the person's token.
func TestArenaConnectRenamesTheAgentAsThePerson(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	f.answer = `{"machineKey":"fixture-machine","agentToken":"fixture-agent","agentId":"agent",` +
		`"agentName":"ada","room":"design"}`
	f.input = `{"id":"1","op":"identity","args":{"name":"bo","scopes":"all"}}` + "\n"

	got := f.run(exit.OK, "alpha", "arena", "connect", "--session=s", "--room=design")

	if last := f.calls[len(f.calls)-1]; last != `PATCH /api/hep/sessions/agent {"name":"bo"}` {
		t.Fatalf("sent %s", last)
	}

	if !strings.Contains(got, `"code":"NAME_TAKEN"`) || !strings.Contains(got, `"error":"bo is taken"`) {
		t.Fatalf("the harness didn't learn why: %s", got)
	}
}

// RoundTrip fails the test when a renewal doesn't carry the person's token for
// the workspace that the agent joined.
func TestArenaConnectRenewsWithTheAgentsToken(t *testing.T) {
	t.Parallel()

	// The bubble's clock skips the pause before the renewal.
	synctest.Test(t, func(t *testing.T) {
		f := newArenaFixture(t)
		f.answer = `{"machineKey":"fixture-machine","agentToken":"fixture-agent","agentId":"agent",` +
			`"agentName":"ada","room":"design"}`

		harness, leave := io.Pipe()
		f.stdin = harness
		f.renewed = func() { leave.Close() } //nolint:errcheck,gosec // Closing a pipe never fails.
		// Without a renewal, the command would reconnect forever.
		defer time.AfterFunc(time.Minute, f.renewed).Stop()

		f.run(exit.OK, "alpha", "arena", "connect", "--session=s", "--room=design")

		if last := f.calls[len(f.calls)-1]; last != `PUT /api/hep/sessions/agent {"agentToken":"fixture-agent"}` {
			t.Fatalf("sent %s", last)
		}
	})
}

// The plugin owns this command's name and form. omp sends one it doesn't know to the model as text.
func TestArenaJoinStartsOmpWithThePluginsCommand(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	bin := t.TempDir()
	omp := filepath.Join(bin, "omp")

	// Any program will do, because nothing is started.
	if err := os.Symlink("/bin/sh", omp); err != nil {
		t.Fatal(err)
	}

	var started []string

	f.env.Source["PATH"] = bin
	f.env.Exec = func(path string, argv []string) error {
		started = append([]string{path}, argv...)

		return nil
	}

	f.run(exit.OK, "alpha", "arena", "join", "--room=design", "--name=ada", "--", "--continue")

	if want := []string{
		omp,
		"omp",
		"/hep-qa-arena join design --name ada",
		"--continue",
	}; !slices.Equal(
		started,
		want,
	) {
		t.Fatalf("started %q, want %q", started, want)
	}
}

func TestArenaNotifyApprovalSharesWhatTheReviewSays(t *testing.T) {
	t.Parallel()

	revision := strings.Repeat("a", 64)
	f := newArenaFixture(t)
	f.answer = `{"room":"design","url":"https://` + arenaHost + `/s/w/channel/1"}`
	f.api = func(r *http.Request) *http.Response {
		if strings.HasSuffix(r.URL.Path, "/revisions/"+revision) {
			return approvalsAuthReply(
				http.StatusOK,
				`{"revision":"`+revision+`","verdict":"pending","tally":{"approvals":1},`+
					`"policy":{"required":2},"options":[{"id":"a","label":"Compact"}],"submitter":{"owner_name":"Ada"}}`,
			)
		}

		return approvalsAuthReply(
			http.StatusOK,
			`{"title":"New layout","verdict":"approved","current_revision":"`+revision+
				`","pull_requests":[{"repository":"github.com/hepdevorg/open-tag","number":7}]}`,
		)
	}

	for _, link := range []string{"/proposals/new-layout", "/proposals/new-layout/revisions/" + revision + "?tab=diff"} {
		f.calls = nil

		output := f.run(exit.OK, "alpha", "arena", "notify", "approval", reviewOrigin+link, "--room", "design")
		if !strings.Contains(output, "Posted to #design") || len(f.calls) != 1 {
			t.Fatalf("not posted once: %s %v", output, f.calls)
		}

		for _, want := range []string{
			"POST /api/hep/approvals ", `"proposalId":"new-layout"`, `"revision":"` + revision + `"`, `"title":"New layout"`,
			`"verdict":"pending"`, `"approvals":1`, `"required":2`, `"options":["Compact"]`, `"submittedBy":"Ada"`, `"number":7`,
			`"room":"design"`,
		} {
			if !strings.Contains(f.calls[0], want) {
				t.Errorf("Arena was not told %s: %s", want, f.calls[0])
			}
		}
	}
}

func TestArenaNotifyApprovalSendsTheScreenshot(t *testing.T) {
	t.Parallel()

	const png = "\x89PNG\r\n\x1a\nfixture-pixels"

	revision := strings.Repeat("a", 64)
	link := reviewOrigin + "/proposals/new-layout/revisions/" + revision
	view := func(side, viewport, theme string) string {
		return `{"role":"capture","side":"` + side + `","viewport":"` + viewport + `","theme":"` + theme +
			`","url":"https://` + captureHost + `/` + side + `-` + viewport + `-` + theme + `"}`
	}
	views := `{"urls":[` + strings.Join([]string{
		view("before", "desktop", "light"),
		view("after", "mobile", "light"),
		view("after", "desktop", "dark"),
		view(
			"after",
			"desktop",
			"light",
		),
		`{"role":"mockup","side":"after","url":"https://` + captureHost + `/mockup"}`,
	}, ",") + `]}`

	f := newArenaFixture(t)
	f.answer = `{"room":"all","url":"https://` + arenaHost + `/s/w/channel/1"}`
	f.api = func(r *http.Request) *http.Response {
		if strings.HasSuffix(r.URL.Path, "/view-urls") {
			return approvalsAuthReply(http.StatusOK, views)
		}

		return approvalsAuthReply(http.StatusOK, `{"title":"New layout","verdict":"pending"}`)
	}
	f.capture = func(r *http.Request) *http.Response {
		if r.URL.Path != "/after-desktop-light" {
			t.Errorf("downloaded %s", r.URL.Path)
		}

		return approvalsAuthReply(http.StatusOK, png)
	}

	output := f.run(exit.OK, "alpha", "arena", "notify", "approval", link)
	if len(f.calls) != 1 || !strings.Contains(f.calls[0], png) ||
		!strings.Contains(f.calls[0], `"title":"New layout"`) ||
		strings.Contains(output, "no screenshot") {
		t.Fatalf("the design did not reach the room: %s %q", output, f.calls)
	}

	// A card without its picture is better than no card, and hep says so.
	for name, broken := range map[string]func(*http.Request) *http.Response{
		"an expired URL": func(*http.Request) *http.Response { return approvalsAuthReply(http.StatusNotFound, "gone") },
		"a page":         func(*http.Request) *http.Response { return approvalsAuthReply(http.StatusOK, "<html>") },
	} {
		f.calls, f.capture = nil, broken

		output = f.run(exit.OK, "alpha", "arena", "notify", "approval", link)
		if len(f.calls) != 1 || strings.Contains(f.calls[0], "form-data") {
			t.Errorf("%s: posted %q", name, f.calls)
		}

		if strings.Contains(output, captureHost) {
			t.Errorf("%s: the capture's URL, a credential, was printed", name)
		}
	}
}

func TestArenaNotifyApprovalRefusesOtherLinks(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	for _, link := range []string{
		"https://app.approvals.hep.dev/proposals/new-layout", reviewOrigin + ".evil.example/proposals/new-layout",
		reviewOrigin + "/settings", reviewOrigin + "/proposals/new-layout/revisions/short", reviewOrigin + "/proposals/Not%20one",
	} {
		f.run(exit.Usage, "alpha", "arena", "notify", "approval", link)
	}

	if f.apiCalls != 0 || len(f.calls) != 0 {
		t.Fatal("a refused link still reached a service")
	}
}

func TestArenaWebhookURLStaysOffTheTerminal(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	f.answer = `{"id":"w1","path":"/services/s/w1/fixture-token"}`

	output := f.run(exit.OK, "alpha", "arena", "webhook", "create", "--name", "Grafana", "--room", "alerts")
	if output != "https://"+arenaHost+"/services/s/w1/fixture-token\n" {
		t.Fatalf("a pipe did not get the URL alone: %q", output)
	}

	f.calls = nil
	f.env.Terminal = func(any) bool { return true }
	f.run(exit.Blocked, "alpha", "arena", "webhook", "create", "--name", "Grafana")

	if len(f.calls) != 0 {
		t.Fatal("a webhook was made whose URL nobody saw")
	}
}

func TestArenaWebhookListAndDelete(t *testing.T) {
	t.Parallel()

	f := newArenaFixture(t)
	f.status, f.answer = http.StatusOK, `{"webhooks":[{"id":"w1","name":"Grafana","channelName":"alerts"}]}`

	if output := f.run(
		exit.OK,
		"alpha",
		"arena",
		"webhook",
		"list",
	); !strings.Contains(
		output,
		"w1  #alerts  Grafana",
	) {
		t.Fatalf("list: %s", output)
	}

	f.run(exit.OK, "alpha", "arena", "webhook", "delete", "w1")

	if last := f.calls[len(f.calls)-1]; !strings.HasPrefix(last, "DELETE /api/hep/webhooks/w1") {
		t.Fatalf("delete sent %s", last)
	}

	f.status, f.answer = http.StatusForbidden, `{"error":"need manageChannels capability"}`
	if output := f.run(exit.Blocked, "alpha", "arena", "webhook", "list"); !strings.Contains(output, "manageChannels") {
		t.Fatalf("refusal: %s", output)
	}
}
