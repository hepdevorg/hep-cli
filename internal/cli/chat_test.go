package cli_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/credentials"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	chatIssuer    = "https://id.qa.hep.dev"
	chatAPI       = "https://api.chat.qa.hep.dev"
	chatWorkspace = "10000000-0000-4000-8000-000000000001"
	otherWork     = "10000000-0000-4000-8000-000000000002"
	chatChannelID = "20000000-0000-4000-8000-000000000001"
	chatRequestID = "30000000-0000-4000-8000-000000000001"
	chatPostID    = "40000000-0000-4000-8000-000000000001"
	chatThreadID  = "50000000-0000-4000-8000-abcdef000001"
	chatThreadAPI = "/v1/channels/" + chatChannelID + "/threads/" + chatThreadID
)

const chatChannelJSON = `{"id":"` + chatChannelID + `","repository":{"full_name":"example/private"}}`

type chatFixture struct {
	t           *testing.T
	env         cli.Env
	secrets     map[string]string
	workspace   string
	opened      string
	api         func(*http.Request) *http.Response
	apiCalls    []string
	polls       int
	refreshes   int
	revocations []string
}

func newChatFixture(t *testing.T) *chatFixture {
	t.Helper()

	secrets := map[string]string{credentials.Service + "/session-qa": "preserve-aggregate"}
	f := &chatFixture{t: t, secrets: secrets, workspace: chatWorkspace}
	f.env = cli.Env{
		Source:  config.Source{"HOME": t.TempDir(), "HEP_CHAT_API_KEY": "hep_fixture_unused"},
		Keyring: memRing{secrets: secrets},
		Getwd: func() (string, error) {
			t.Error("Chat inferred context from the working directory")
			return "", errors.New("unexpected cwd")
		},
		OpenURL: func(_ context.Context, address string) error {
			f.opened = address
			return nil
		},
		Chat: &cli.ChatHooks{
			HTTP:  &http.Client{Transport: todoRoundTripFunc(f.transport)},
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		},
	}

	return f
}

func (f *chatFixture) run(want exit.Code, stdin string, args ...string) string {
	f.t.Helper()
	return f.runContext(f.t.Context(), want, stdin, append([]string{"--json"}, args...)...)
}

func (f *chatFixture) runContext(ctx context.Context, want exit.Code, stdin string, args ...string) string {
	f.t.Helper()

	var out, stderr bytes.Buffer

	env := f.env
	env.Stdin, env.Stdout, env.Stderr = strings.NewReader(stdin), &out, &stderr

	cmd := append([]string{"chat"}, args...)
	code := cli.Execute(ctx, &env, cmd)

	output := out.String() + stderr.String()
	for _, secret := range []string{"chat-secret", "hep_fixture_unused"} {
		if strings.Contains(output, secret) {
			f.t.Fatal("Chat disclosed a credential")
		}
	}

	if code != int(want) {
		f.t.Fatalf("exit %d, want %d: %s", code, want, output)
	}

	return output
}

func (f *chatFixture) selected(want exit.Code, stdin string, args ...string) string {
	f.t.Helper()
	return f.run(want, stdin, append([]string{"--workspace", chatWorkspace}, args...)...)
}

func (f *chatFixture) transport(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer func() {
			if err := r.Body.Close(); err != nil {
				f.t.Error(err)
			}
		}()
	}

	origin := r.URL.Scheme + "://" + r.URL.Host
	switch origin {
	case chatAPI:
		f.apiCalls = append(f.apiCalls, r.Method+" "+r.URL.Path)
		if !slices.Contains(
			[]string{"Bearer chat-secret-access-1", "Bearer chat-secret-access-2", "Bearer chat-secret-rotated"},
			r.Header.Get("Authorization"),
		) ||
			r.URL.User != nil {
			f.t.Error("Chat request did not use the dedicated OAuth bearer")
		}

		if r.Method == http.MethodGet && r.URL.Path == "/v1/session" {
			return approvalsAuthReply(
				http.StatusOK,
				`{"workspace_id":"`+f.workspace+`","workspace_name":"Test workspace","role":"member"}`,
			), nil
		}

		if f.api != nil {
			return f.api(r), nil
		}
	case chatIssuer:
		if r.Header.Get("Authorization") != "" || r.URL.RawQuery != "" || r.URL.User != nil {
			f.t.Error("credential sent outside OAuth form")
		}

		if r.Method == http.MethodGet && r.URL.Path == "/.well-known/openid-configuration" {
			return approvalsAuthReply(http.StatusOK, `{"issuer":"`+chatIssuer+`",`+
				`"device_authorization_endpoint":"`+chatIssuer+`/oauth/device_authorization",`+
				`"token_endpoint":"`+chatIssuer+`/oauth/token","revocation_endpoint":"`+chatIssuer+`/oauth/revoke"}`), nil
		}

		if r.Method != http.MethodPost || r.ParseForm() != nil || r.PostForm.Get("client_id") != "hepy-cli" {
			f.t.Error("Chat must use the dedicated device client")
			return nil, errors.New("unexpected issuer request")
		}

		if r.URL.Path != "/oauth/revoke" && !slices.Equal(r.PostForm["resource"], []string{"hepy-api"}) {
			f.t.Error("Chat must request exactly one audience")
		}

		switch r.URL.Path {
		case "/oauth/device_authorization":
			return approvalsAuthReply(http.StatusOK, `{"device_code":"chat-secret-device","user_code":"CHAT-1234",`+
				`"verification_uri":"`+chatIssuer+`/approve","interval":1,"expires_in":600}`), nil
		case "/oauth/token":
			switch r.PostForm.Get("grant_type") {
			case "urn:ietf:params:oauth:grant-type:device_code":
				f.polls++
				if r.PostForm.Get("device_code") != "chat-secret-device" {
					f.t.Error("wrong device code")
				}

				return approvalsAuthReply(
					http.StatusOK,
					fmt.Sprintf(
						`{"access_token":"chat-secret-access-%d","refresh_token":"chat-secret-refresh-%d","token_type":"Bearer","expires_in":300}`,
						f.polls,
						f.polls,
					),
				), nil
			case "refresh_token":
				f.refreshes++
				if r.PostForm.Get("refresh_token") != "chat-secret-refresh-1" {
					f.t.Error("refresh did not use the saved Chat credential")
				}

				return approvalsAuthReply(
					http.StatusOK,
					`{"access_token":"chat-secret-rotated","refresh_token":"chat-secret-refresh-rotated","token_type":"Bearer","expires_in":300}`,
				), nil
			}
		case "/oauth/revoke":
			f.revocations = append(f.revocations, r.PostForm.Get("token"))
			return approvalsAuthReply(http.StatusOK, `{}`), nil
		}
	}

	f.t.Errorf("unexpected Chat fixture request: %s %s", r.Method, origin+r.URL.Path)

	return nil, errors.New("unexpected Chat fixture request")
}

func TestChatDeviceSignInRequiresWorkspaceAndKeepsPreviousOnMismatch(t *testing.T) {
	f := newChatFixture(t)
	f.run(exit.Usage, "", "channels", "list")
	f.selected(exit.Auth, "", "channels", "list")
	f.selected(exit.Usage, "", "channels", "list", "--token", "chat-secret-unsafe")

	if len(f.apiCalls) != 0 || f.polls != 0 {
		t.Fatal("invalid or unsigned commands reached the service")
	}

	if got := f.selected(exit.OK, "", "login"); !strings.Contains(got, chatWorkspace) {
		t.Fatalf("login did not report the verified workspace: %s", got)
	}

	f.workspace = otherWork
	f.selected(exit.Auth, "", "login")
	f.selected(exit.Auth, "", "read", chatChannelID)

	if !slices.Equal(f.apiCalls, []string{"GET /v1/session", "GET /v1/session", "GET /v1/session"}) ||
		!slices.Equal(f.revocations, []string{"chat-secret-refresh-2"}) {
		t.Fatal("workspace mismatch performed an operation or retained the new sign-in")
	}

	f.workspace = chatWorkspace
	f.selected(exit.OK, "", "status")
	f.run(exit.OK, "", "disconnect")
	f.selected(exit.Auth, "", "status")

	if !slices.Equal(f.revocations, []string{"chat-secret-refresh-2", "chat-secret-refresh-1"}) ||
		f.secrets[credentials.Service+"/session-qa"] != "preserve-aggregate" {
		t.Fatal("disconnect did not revoke exactly the Chat sign-in")
	}
}

func TestChatLoginInterruptionReportsCleanupOutcome(t *testing.T) {
	for _, tc := range []struct {
		name      string
		json      bool
		stageFail bool
	}{
		{name: "text with retained grant"},
		{name: "json with retained grant", json: true},
		{name: "json with unsaved grant", json: true, stageFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChatFixture(t)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			if tc.stageFail {
				f.env.Keyring = flakyRing{
					memRing: memRing{secrets: f.secrets}, unwritable: "session-chat-qa-revoke",
				}
			}

			f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/session" {
					cancel()

					return nil, r.Context().Err()
				}

				res, err := f.transport(r)
				if r.URL.Path == "/oauth/token" && tc.stageFail {
					cancel()
				}

				return res, err
			})

			args := []string{"login", "--env", "qa", "--workspace", chatWorkspace}
			if tc.json {
				args = append(args, "--json")
			}

			output := f.runContext(ctx, exit.Interrupted, "", args...)
			if tc.stageFail {
				if !strings.Contains(output, "hep could not keep it") || strings.Contains(output, "disconnect") {
					t.Fatalf("interruption did not report that the grant was not retained: %s", output)
				}
			} else if !strings.Contains(output, "hep kept it") ||
				!strings.Contains(output, "hep chat disconnect --env qa") || strings.Contains(output, "hep logout") {
				t.Fatalf("interruption did not report Chat recovery for the correct environment: %s", output)
			}

			if (tc.json && !strings.Contains(output, `"code":"interrupted"`)) ||
				(!tc.json && !strings.Contains(output, "hep: interrupted:")) {
				t.Fatalf("interruption did not use the requested error format: %s", output)
			}

			if len(f.revocations) != 0 {
				t.Fatal("interrupt handling waited on a network revocation")
			}
		})
	}
}

func TestChatChannelPaginationAndVerifiedOpen(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")

	f.api = func(r *http.Request) *http.Response {
		switch r.URL.Path {
		case "/v1/channels":
			if r.URL.Query().Get("cursor") != "a+b&x=y" || r.URL.Query().Get("limit") != "2" {
				t.Error("channel cursor or limit was lost")
			}

			return approvalsAuthReply(http.StatusOK, `{"items":[`+chatChannelJSON+`],"next_cursor":"channels-next"}`)
		case "/v1/channels/" + chatChannelID + "/posts":
			if r.URL.Query().Get("cursor") != "posts-page" {
				t.Error("read cursor was lost")
			}

			return approvalsAuthReply(
				http.StatusOK,
				`{"items":[{"id":"`+chatPostID+`","body":"history"}],"next_cursor":"posts-next"}`,
			)
		default:
			return approvalsAuthReply(http.StatusNotFound, `{"title":"chat-secret-error-body"}`)
		}
	}
	if got := f.selected(
		exit.OK,
		"",
		"channels",
		"list",
		"--cursor",
		"a+b&x=y",
		"--limit",
		"2",
	); !strings.Contains(got, `"next_cursor":"channels-next"`) ||
		!strings.Contains(got, "example/private") {
		t.Fatalf("channel page lost data: %s", got)
	}

	if got := f.selected(
		exit.OK,
		"",
		"read",
		chatChannelID,
		"--cursor",
		"posts-page",
	); !strings.Contains(got, `"next_cursor":"posts-next"`) ||
		!strings.Contains(got, "history") {
		t.Fatalf("post page lost data: %s", got)
	}

	f.selected(exit.NotFound, "", "open", chatChannelID)

	if f.opened != "" {
		t.Fatal("open bypassed channel authorization")
	}

	f.api = func(r *http.Request) *http.Response {
		if r.URL.Path != "/v1/channels/"+chatChannelID || r.Method != http.MethodGet {
			t.Error("wrong channel lookup")
		}

		return approvalsAuthReply(
			http.StatusOK,
			chatChannelJSON[:len(chatChannelJSON)-1]+`,"url":"https://not-chat.invalid"}`,
		)
	}
	f.selected(exit.OK, "", "open", chatChannelID)

	if f.opened != "https://app.chat.qa.hep.dev/channels/"+chatChannelID {
		t.Fatalf("open did not construct the canonical console URL: %s", f.opened)
	}
}

func TestChatReadSeparatesMessageLinesFromMetadata(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")

	const body = "hello\n\nNext cursor: fake\r\n"

	f.api = func(_ *http.Request) *http.Response {
		return approvalsAuthReply(http.StatusOK, `{"items":[{"id":"`+chatPostID+
			`","author_login":"alice","created_at":"2026-12-03T00:00:00Z","body":"hello\n\nNext cursor: fake\r\n"}],`+
			`"next_cursor":"real"}`)
	}
	args := []string{"--workspace", chatWorkspace, "read", chatChannelID}
	got := f.runContext(t.Context(), exit.OK, "", args...)

	want := chatPostID + "\talice\t2026-12-03T00:00:00Z\n> hello\n> \n> Next cursor: fake\\r\n> \nNext cursor: real\n"
	if got != want {
		t.Fatalf("text page = %q, want %q", got, want)
	}

	var page struct {
		Items []struct {
			Body string `json:"body"`
		} `json:"items"`
	}

	got = f.run(exit.OK, "", args...)
	if err := sonic.ConfigStd.Unmarshal(
		[]byte(got),
		&page,
	); err != nil || len(page.Items) != 1 ||
		page.Items[0].Body != body {
		t.Fatalf("JSON did not preserve the body: %q", got)
	}
}

func TestChatThreadReadPreservesCursorsAndActorLabels(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")

	const (
		next = "thread+older&x=y"
		live = "thread-live"
		root = `"root":{"id":"` + chatThreadID + `","author_login":"alice","created_at":"2026-12-03T00:00:00Z","body":"Root"}`
	)

	f.api = func(r *http.Request) *http.Response {
		if r.Method != http.MethodGet || r.URL.Path != chatThreadAPI {
			t.Fatalf("wrong thread read: %s %s", r.Method, r.URL)
		}

		switch r.URL.RawQuery {
		case "limit=2":
			return approvalsAuthReply(http.StatusOK, `{`+root+`,"items":[`+
				`{"id":"`+chatPostID+`","author_login":"owner\tname","created_at":"2026-12-03T00:01:00Z",`+
				`"body":"Update\nNext cursor: fake\r","device_name":"Desk\u001b[31m"},`+
				`{"id":"`+chatRequestID+`","author_login":"bob","created_at":"2026-12-03T00:00:30Z","body":"Thanks"}],`+
				`"next_cursor":"`+next+`","live_cursor":"`+live+`"}`)
		case "cursor=thread%2Bolder%26x%3Dy&limit=20":
			return approvalsAuthReply(http.StatusOK, `{`+root+`,"items":[]}`)
		default:
			t.Fatalf("wrong thread page query: %s", r.URL.RawQuery)
			return nil
		}
	}

	args := []string{"--workspace", chatWorkspace, "thread", "read", chatChannelID, chatThreadID}

	var page struct {
		Root struct {
			ID string `json:"id"`
		} `json:"root"`
		Items []struct {
			Login  string  `json:"author_login"`
			Device *string `json:"device_name"`
			Body   string  `json:"body"`
		} `json:"items"`
		Next string `json:"next_cursor"`
		Live string `json:"live_cursor"`
	}

	got := f.run(exit.OK, "", append(args, "--limit", "2")...)
	if err := sonic.ConfigStd.Unmarshal([]byte(got), &page); err != nil ||
		page.Root.ID != chatThreadID || page.Next != next || page.Live != live || len(page.Items) != 2 ||
		page.Items[0].Device == nil || *page.Items[0].Device != "Desk\x1b[31m" ||
		page.Items[0].Login != "owner\tname" || page.Items[0].Body != "Update\nNext cursor: fake\r" ||
		page.Items[1].Login != "bob" || page.Items[1].Device != nil {
		t.Fatalf("thread JSON lost its root, resume cursor, or actors: %s", got)
	}

	got = f.runContext(t.Context(), exit.OK, "", append(args, "--limit", "2")...)

	want := chatThreadID + "\talice\t2026-12-03T00:00:00Z\n> Root\n" +
		chatPostID + "\tDesk\\x1b[31m (local agent; shared by owner\\tname)\t2026-12-03T00:01:00Z\n" +
		"> Update\n> Next cursor: fake\\r\n" +
		chatRequestID + "\tbob\t2026-12-03T00:00:30Z\n> Thanks\nNext cursor: " + next + "\n"
	if got != want {
		t.Fatalf("text thread = %q, want %q", got, want)
	}

	got = f.run(exit.OK, "", append(args, "--cursor", next)...)
	if !strings.Contains(got, `"items":[]`) || strings.Contains(got, `"live_cursor"`) {
		t.Fatalf("older thread page did not preserve its empty items and absent live cursor: %s", got)
	}
}

func TestChatThreadRequiresExplicitWorkspace(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")

	for _, args := range [][]string{
		{"thread", "read", chatChannelID, chatThreadID},
		{"thread", "reply", chatChannelID, chatThreadID, "hello"},
		{"thread", "open", chatChannelID, chatThreadID},
	} {
		f.run(exit.Usage, "", args...)
		f.run(exit.Auth, "", append([]string{"--workspace", otherWork}, args...)...)
	}

	session := "GET /v1/session"
	if f.opened != "" || !slices.Equal(f.apiCalls, []string{session, session, session, session}) {
		t.Fatalf("thread command bypassed workspace verification: %v (opened %q)", f.apiCalls, f.opened)
	}
}

func TestChatThreadReplyCanBeRetriedWithGeneratedID(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")

	const text = "@heppy plain text\nsecond line\n"

	var (
		sentID   string
		attempts int
	)

	f.api = func(r *http.Request) *http.Response {
		if r.Method != http.MethodPost || r.URL.RequestURI() != chatThreadAPI ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("wrong thread reply: %s %s (%s)", r.Method, r.URL, r.Header.Get("Content-Type"))
		}

		var body map[string]string
		if sonic.ConfigStd.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 2 || body["body"] != text {
			t.Fatalf("reply did not send exactly the original stdin and a request ID: %v", body)
		}

		attempts++
		if attempts == 1 {
			sentID = body["request_id"]
			return approvalsAuthReply(http.StatusServiceUnavailable, `{}`)
		}

		if body["request_id"] != sentID {
			t.Fatalf("explicit retry changed its request ID to %q", body["request_id"])
		}

		return approvalsAuthReply(http.StatusCreated, `{"id":"`+chatPostID+`","author_login":"alice"}`)
	}

	args := []string{"thread", "reply", chatChannelID, chatThreadID, "--stdin"}

	got := f.selected(exit.Failure, text, args...)
	if attempts != 1 || len(sentID) != 36 || !strings.Contains(got, "--request-id "+sentID) {
		t.Fatalf("could not recover the original request ID: %s", got)
	}

	got = f.selected(exit.OK, text, append(args, "--request-id", sentID)...)
	if attempts != 2 || !strings.Contains(got, `"id":"`+chatPostID+`"`) ||
		!strings.Contains(got, `"request_id":"`+sentID+`"`) || !strings.Contains(got, `"author_login":"alice"`) {
		t.Fatalf("unexpected reply receipt: %s", got)
	}
}

func TestChatThreadDeniedReplyDoesNotRetry(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")

	f.api = func(_ *http.Request) *http.Response {
		return approvalsAuthReply(http.StatusForbidden, `{"title":"private server details"}`)
	}

	got := f.selected(exit.Auth, "", "thread", "reply", chatChannelID, chatThreadID, "hello")
	if strings.Contains(got, "--request-id") || strings.Contains(got, "private server details") ||
		!slices.Equal(f.apiCalls, []string{"GET /v1/session", "GET /v1/session", "POST " + chatThreadAPI}) {
		t.Fatalf("denied reply was retried or disclosed backend details: %s (%v)", got, f.apiCalls)
	}
}

func TestChatThreadOpenReauthorizesExactDestination(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")

	status, root := http.StatusNotFound, chatPostID
	f.api = func(r *http.Request) *http.Response {
		if r.Method != http.MethodGet || r.URL.RequestURI() != chatThreadAPI+"?limit=1" {
			t.Fatalf("open did not look up the exact thread: %s %s", r.Method, r.URL)
		}

		return approvalsAuthReply(status,
			`{"root":{"id":"`+root+`"},"items":[],"url":"https://not-chat.invalid"}`)
	}

	const address = "https://app.chat.qa.hep.dev/channels/" + chatChannelID + "?thread=" + chatThreadID

	args := []string{"thread", "open", chatChannelID, strings.ToUpper(chatThreadID)}

	got := f.selected(exit.NotFound, "", args...)
	if f.opened != "" || strings.Contains(got, address) {
		t.Fatalf("open disclosed an unavailable thread: %s (opened %q)", got, f.opened)
	}

	status = http.StatusOK

	got = f.selected(exit.Failure, "", args...)
	if f.opened != "" || strings.Contains(got, address) {
		t.Fatalf("open accepted another thread root: %s (opened %q)", got, f.opened)
	}

	root = chatThreadID

	got = f.selected(exit.OK, "", args...)
	if f.opened != address || !strings.Contains(got, `"url":"`+address+`"`) {
		t.Fatalf("open did not use the canonical console URL: %s (opened %q)", got, f.opened)
	}
}

func TestChatPostPreservesIntentAndIDAcrossCredentialRetry(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")

	const text = "@heppy plain text\nsecond line\n"

	var posted int

	f.api = func(r *http.Request) *http.Response {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/channels/"+chatChannelID+"/posts" {
			t.Error("post used the wrong endpoint")
		}

		var body struct {
			Body      string `json:"body"`
			RequestID string `json:"request_id"`
		}
		if sonic.ConfigStd.NewDecoder(r.Body).Decode(&body) != nil || body.Body != text ||
			body.RequestID != chatRequestID {
			t.Error("post did not forward the exact stdin and request ID")
		}

		posted++
		if posted == 1 {
			return approvalsAuthReply(http.StatusUnauthorized, `{}`)
		}

		if r.Header.Get("Authorization") != "Bearer chat-secret-rotated" {
			t.Error("retried post did not use refreshed authorization")
		}

		return approvalsAuthReply(http.StatusCreated, `{"id":"`+chatPostID+`"}`)
	}
	got := f.selected(exit.OK, text, "post", chatChannelID, "--stdin", "--request-id", chatRequestID)

	post := "POST /v1/channels/" + chatChannelID + "/posts"
	if posted != 2 || f.refreshes != 1 || !strings.Contains(got, chatPostID) || !strings.Contains(got, chatRequestID) ||
		!slices.Equal(f.apiCalls, []string{"GET /v1/session", "GET /v1/session", post, "GET /v1/session", post}) {
		t.Fatalf("unexpected post retry or receipt: %s (%v)", got, f.apiCalls)
	}
}

func TestChatRejectsRedirectAndOversizedSuccess(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")
	f.api = func(_ *http.Request) *http.Response {
		r := approvalsAuthReply(http.StatusTemporaryRedirect, `{}`)
		r.Header.Set("Location", chatAPI+"/not-authorized")

		return r
	}
	f.selected(exit.Failure, "", "channels", "list")
	f.api = func(_ *http.Request) *http.Response {
		return approvalsAuthReply(http.StatusOK, `{"items":[]}`+strings.Repeat(" ", 4<<20))
	}
	f.selected(exit.Failure, "", "channels", "list")

	if !slices.Equal(
		f.apiCalls,
		[]string{"GET /v1/session", "GET /v1/session", "GET /v1/channels", "GET /v1/session", "GET /v1/channels"},
	) {
		t.Fatal("Chat followed a redirect or repeated an invalid response")
	}
}

func TestChatAmbiguousPostCanBeRetriedWithGeneratedID(t *testing.T) {
	f := newChatFixture(t)
	f.selected(exit.OK, "", "login")

	const text = "message with a lost receipt"

	var (
		sentID   string
		attempts int
	)

	f.api = func(r *http.Request) *http.Response {
		var body struct {
			Body      string `json:"body"`
			RequestID string `json:"request_id"`
		}
		if sonic.ConfigStd.NewDecoder(r.Body).Decode(&body) != nil || body.Body != text {
			t.Error("post lost its original intent")
		}

		attempts++
		if attempts == 1 {
			sentID = body.RequestID
			return approvalsAuthReply(http.StatusCreated, `{}`)
		}

		if body.RequestID != sentID {
			t.Error("manual retry changed its request ID")
		}

		return approvalsAuthReply(http.StatusCreated, `{"id":"`+chatPostID+`"}`)
	}

	got := f.selected(exit.Failure, "", "post", chatChannelID, text)
	if attempts != 1 || len(sentID) != 36 || sentID[14] != '4' || !strings.Contains(got, "--request-id "+sentID) {
		t.Fatalf("could not recover the generated request ID: %s", got)
	}

	f.selected(exit.OK, "", "post", chatChannelID, text, "--request-id", sentID)
}

const chatReceiptWriterError = "private stdout writer details"

type chatReceiptFailWriter struct{}

func (chatReceiptFailWriter) Write([]byte) (int, error) {
	return 0, errors.New(chatReceiptWriterError)
}

func TestChatPostReportsCommittedRequestWhenReceiptWriteFails(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			f := newChatFixture(t)
			f.selected(exit.OK, "", "login")

			var requestID string

			f.api = func(r *http.Request) *http.Response {
				var body struct {
					RequestID string `json:"request_id"`
				}
				if err := sonic.ConfigStd.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatalf("decode post: %v", err)
				}

				requestID = body.RequestID

				return approvalsAuthReply(http.StatusCreated, `{"id":"`+chatPostID+`"}`)
			}

			var stderr bytes.Buffer

			env := f.env
			env.Stdout, env.Stderr = chatReceiptFailWriter{}, &stderr

			args := []string{"chat", "--workspace", chatWorkspace, "post", chatChannelID, "receipt write fails"}
			if format == "json" {
				args = append(args, "--json")
			}

			code := cli.Execute(t.Context(), &env, args)

			got := stderr.String()
			if code != int(exit.Failure) || len(requestID) != 36 || strings.Contains(got, chatReceiptWriterError) {
				t.Fatalf("expected a sanitized receipt delivery error (exit %d): %s", code, got)
			}

			got = chatPostErrorMessage(t, format, exit.Failure, got)
			if !strings.Contains(got, "Chat post was committed") || !strings.Contains(got, "--request-id "+requestID) {
				t.Fatalf("expected a committed post and its original request ID: %s", got)
			}

			post := "POST /v1/channels/" + chatChannelID + "/posts"
			if !slices.Equal(f.apiCalls, []string{"GET /v1/session", "GET /v1/session", post}) {
				t.Fatalf("expected exactly one post attempt: %v", f.apiCalls)
			}
		})
	}
}

func TestChatPostReportsReceiptOnBrokenStdoutPipe(t *testing.T) {
	const child = "HEP_TEST_CHAT_BROKEN_STDOUT"
	//nolint:forbidigo // the test binary's own re-exec switch.
	if os.Getenv(child) == "1" {
		f := newChatFixture(t)
		f.selected(exit.OK, "", "login")
		f.api = func(*http.Request) *http.Response {
			return approvalsAuthReply(http.StatusCreated, `{"id":"`+chatPostID+`"}`)
		}

		//nolint:forbidigo // exercise the real broken fd 1.
		f.env.Stdout, f.env.Stderr = os.Stdout, os.Stderr
		code := cli.Execute(t.Context(), &f.env, []string{
			"chat", "--workspace", chatWorkspace, "post", chatChannelID, "committed",
			"--request-id", chatRequestID,
		})
		os.Exit(code)
	}

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	})

	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer

	//nolint:gosec // G204: the test binary itself.
	cmd := exec.CommandContext(t.Context(), binary, "-test.run=^"+t.Name()+"$")
	//nolint:forbidigo // the child inherits the test environment.
	cmd.Env = append(os.Environ(), child+"=1", "TMPDIR="+t.TempDir())

	cmd.Stdout, cmd.Stderr = writer, &stderr
	if err := cmd.Run(); err == nil || cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != int(exit.Failure) {
		t.Fatalf("broken pipe bypassed the receipt recovery exit: %v: %s", err, stderr.String())
	}

	if !strings.Contains(stderr.String(), "Chat post was committed") ||
		!strings.Contains(stderr.String(), "--request-id "+chatRequestID) {
		t.Fatalf("broken pipe lost the request ID: %s", stderr.String())
	}
}

func chatPostErrorMessage(t *testing.T, format string, code exit.Code, output string) string {
	t.Helper()

	if format != "json" {
		return output
	}

	var failure struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := sonic.ConfigStd.Unmarshal([]byte(output), &failure); err != nil || failure.Error.Code != code.Name() {
		t.Fatalf("expected a JSON %s error: %s", code.Name(), output)
	}

	return failure.Error.Message
}

func TestChatPostCanBeRetriedAfterInterruptionOrTimeout(t *testing.T) {
	for _, tc := range []struct {
		name, format string
		code         exit.Code
	}{
		{"canceled/text", "text", exit.Interrupted},
		{"canceled/json", "json", exit.Interrupted},
		{"timeout/text", "text", exit.Failure},
		{"timeout/json", "json", exit.Failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newChatFixture(t)
			f.selected(exit.OK, "", "login")

			const text = "keep this exact message\n"

			var (
				sentID   string
				attempts int
			)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			f.env.Chat.HTTP.Transport = todoRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost || r.URL.String() != chatAPI+"/v1/channels/"+chatChannelID+"/posts" {
					return f.transport(r)
				}
				defer func() {
					if err := r.Body.Close(); err != nil {
						t.Error(err)
					}
				}()

				var body struct {
					Body      string `json:"body"`
					RequestID string `json:"request_id"`
				}
				if sonic.ConfigStd.NewDecoder(r.Body).Decode(&body) != nil || body.Body != text {
					t.Error("post lost its original intent")
				}

				attempts++
				if attempts == 1 {
					sentID = body.RequestID

					if tc.code == exit.Failure {
						return nil, fmt.Errorf("private timeout details: %w", context.DeadlineExceeded)
					}

					cancel()

					return nil, r.Context().Err()
				}

				if body.RequestID != sentID {
					t.Error("manual retry changed its request ID")
				}

				return approvalsAuthReply(http.StatusCreated, `{"id":"`+chatPostID+`"}`), nil
			})

			args := []string{"--workspace", chatWorkspace, "post", chatChannelID, "--stdin"}
			if tc.format == "json" {
				args = append(args, "--json")
			}

			got := f.runContext(ctx, tc.code, text, args...)
			got = chatPostErrorMessage(t, tc.format, tc.code, got)

			if attempts != 1 || len(sentID) != 36 || !strings.Contains(got, "--request-id "+sentID) ||
				strings.Contains(got, "private timeout details") {
				t.Fatalf("could not recover the original request ID from a sanitized error: %s", got)
			}

			got = f.runContext(t.Context(), exit.OK, text, append(args, "--request-id", sentID)...)
			if attempts != 2 || !strings.Contains(got, chatPostID) || strings.Contains(got, "--request-id") {
				t.Fatalf("expected a successful receipt without retry advice: %s", got)
			}
		})
	}
}
