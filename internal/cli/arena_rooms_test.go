package cli_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	arenaHost    = "app.arena.qa.hep.dev"
	arenaAccess  = "fixture-arena-access" + fixtureWorkspaceClaims
	reviewOrigin = "https://app.approvals.qa.hep.dev"
)

// arenaFixture is a signed-in hep with a fake Arena beside a fake Approvals.
type arenaFixture struct {
	*approvalsAuthFixture

	answer string
	status int
	// calls are the requests Arena got: method, path and body.
	calls []string
}

func (f *arenaFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host == arenaHost {
		if r.Header.Get("Authorization") != "Bearer "+arenaAccess {
			f.t.Error("Arena was not called with its own token")
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}

		f.calls = append(f.calls, r.Method+" "+r.URL.Path+" "+string(body))

		return approvalsAuthReply(f.status, f.answer), nil
	}

	if r.URL.Path == "/oauth/token" && r.ParseForm() == nil && r.PostForm.Get("resource") == "arena-api" {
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
