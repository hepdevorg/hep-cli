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
	"github.com/hepdevorg/hep-cli/internal/gateway"
)

const (
	chatFirstToken = "chat-secret-access-1" + fixtureWorkspaceClaims
	chatRetryToken = "chat-secret-rotated" + fixtureWorkspaceClaims
	chatIssuer     = "https://id.qa.hep.dev"
	chatAPI        = "https://api.chat.qa.hep.dev"
	chatWorkspace  = "10000000-0000-4000-8000-000000000001"
	otherWork      = "10000000-0000-4000-8000-000000000002"
	chatChannelID  = "20000000-0000-4000-8000-000000000001"
	chatRequestID  = "30000000-0000-4000-8000-000000000001"
	chatPostID     = "40000000-0000-4000-8000-000000000001"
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

	secrets := map[string]string{credentials.Service + "/session-chat-qa": "old-chat-session"}
	f := &chatFixture{t: t, secrets: secrets, workspace: chatWorkspace}
	home := t.TempDir()

	f.env = cli.Env{
		Source:      config.Source{"HOME": home, "HEP_CHAT_API_KEY": "hep_fixture_unused"},
		Keyring:     memRing{secrets: secrets},
		AccountHome: home,
		Getwd: func() (string, error) {
			t.Error("Chat inferred context from the working directory")
			return "", errors.New("unexpected cwd")
		},
		OpenURL: func(_ context.Context, address string) error {
			f.opened = address
			return nil
		},
		Gateway: &cli.GatewayHooks{
			HTTP:  &http.Client{Transport: todoRoundTripFunc(f.transport)},
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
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
	return f.execute(ctx, want, stdin, append([]string{"chat"}, args...)...)
}

func (f *chatFixture) login() {
	f.t.Helper()

	f.execute(f.t.Context(), exit.OK, "", "login", "--json")
	f.opened = "" // the sign-in opens the browser too, except on Linux without a display
}

func (f *chatFixture) execute(ctx context.Context, want exit.Code, stdin string, args ...string) string {
	f.t.Helper()

	var out, stderr bytes.Buffer

	env := f.env
	env.Stdin, env.Stdout, env.Stderr = strings.NewReader(stdin), &out, &stderr

	code := cli.Execute(ctx, &env, qaTestArgs(args))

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
	if r.URL.Path == "/v1/me/workspaces" {
		profile, err := gateway.LookupProfile("qa")
		if err != nil || origin != profile.AccountsAPI || r.Header.Get("Authorization") != "Bearer "+accountAccess {
			f.t.Error("unexpected workspace directory request")
		}

		return approvalsAuthReply(http.StatusOK, `{"workspaces":[{"workspace_id":"`+chatWorkspace+
			`","name":"Test workspace","role":"member","current":true,"products":[]}]}`), nil
	}

	switch origin {
	case chatAPI:
		f.apiCalls = append(f.apiCalls, r.Method+" "+r.URL.Path)
		if !slices.Contains(
			[]string{"Bearer " + chatFirstToken, "Bearer " + chatRetryToken},
			r.Header.Get("Authorization"),
		) ||
			r.URL.User != nil {
			f.t.Error("Chat request did not use a Chat audience bearer")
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

		if r.Method != http.MethodPost || r.ParseForm() != nil || r.PostForm.Get("client_id") != gateway.HepClient {
			f.t.Error("human Chat authentication must use the shared hep client")
			return nil, errors.New("unexpected issuer request")
		}

		if r.URL.Path == "/oauth/device_authorization" && r.PostForm.Get("resource") != accountsAudience ||
			r.URL.Path == "/oauth/revoke" && r.PostForm.Has("resource") {
			f.t.Error("incorrect human authorization or revocation resource")
		}

		switch r.URL.Path {
		case "/oauth/device_authorization":
			return approvalsAuthReply(http.StatusOK, `{"device_code":"chat-secret-device","user_code":"CHAT-1234",`+
				`"verification_uri":"`+chatIssuer+`/approve","interval":1,"expires_in":600}`), nil
		case "/oauth/token":
			switch r.PostForm.Get("grant_type") {
			case "urn:ietf:params:oauth:grant-type:device_code":
				if r.PostForm.Get("resource") != accountsAudience {
					return approvalsAuthReply(http.StatusBadRequest, `{"error":"invalid_target"}`), nil
				}

				f.polls++
				if r.PostForm.Get("device_code") != "chat-secret-device" {
					f.t.Error("wrong device code")
				}

				return approvalsAuthReply(http.StatusOK, `{"access_token":"`+accountAccess+`",`+
					`"refresh_token":"`+initialRefresh+`","token_type":"Bearer","expires_in":300}`), nil
			case "refresh_token":
				if !slices.Equal(r.PostForm["resource"], []string{chatAudience}) ||
					r.PostForm.Get("workspace_id") != chatWorkspace {
					f.t.Error("refresh did not request the Chat audience for the selected workspace")
				}

				f.refreshes++

				if r.PostForm.Get("refresh_token") == initialRefresh {
					return approvalsAuthReply(http.StatusOK, `{"access_token":"`+chatFirstToken+`",`+
						`"refresh_token":"chat-secret-refresh-1","token_type":"Bearer","expires_in":300}`), nil
				}

				if r.PostForm.Get("refresh_token") != "chat-secret-refresh-1" {
					f.t.Error("refresh did not use the saved Chat credential")
				}

				return approvalsAuthReply(http.StatusOK, `{"access_token":"`+chatRetryToken+`",`+
					`"refresh_token":"chat-secret-refresh-rotated","token_type":"Bearer","expires_in":300}`), nil
			}
		case "/oauth/revoke":
			f.revocations = append(f.revocations, r.PostForm.Get("token"))
			return approvalsAuthReply(http.StatusOK, `{}`), nil
		}
	}

	f.t.Errorf("unexpected Chat fixture request: %s %s", r.Method, origin+r.URL.Path)

	return nil, errors.New("unexpected Chat fixture request")
}

func TestChatVerifiesWorkspaceOnEachCommand(t *testing.T) {
	f := newChatFixture(t)
	if got := f.run(exit.Auth, "", "channels", "list"); !strings.Contains(got, "run `hep login --env qa`") ||
		strings.Contains(got, "UUID") {
		t.Fatalf("an unsigned command did not point at hep login: %s", got)
	}

	f.selected(exit.Auth, "", "channels", "list")
	f.selected(exit.Usage, "", "channels", "list", "--token", "chat-secret-unsafe")
	f.selected(exit.Usage, "", "login")
	f.run(exit.Usage, "", "disconnect")

	if len(f.apiCalls) != 0 || f.polls != 0 {
		t.Fatal("invalid or unsigned commands reached the service")
	}

	f.login()

	if len(f.apiCalls) != 0 {
		t.Fatal("shared login called the Chat API")
	}

	if got := f.selected(exit.OK, "", "status"); !strings.Contains(got, chatWorkspace) {
		t.Fatalf("status did not report the verified workspace: %s", got)
	}

	f.workspace = otherWork
	f.selected(exit.Auth, "", "read", chatChannelID)

	if !slices.Equal(f.apiCalls, []string{"GET /v1/session", "GET /v1/session"}) ||
		len(f.revocations) != 0 || f.polls != 1 {
		t.Fatal("workspace mismatch performed an operation or triggered a new sign-in")
	}

	// Omitting --workspace must not silently accept a different workspace.
	if got := f.run(exit.Auth, "", "status"); !strings.Contains(got, "hep workspaces use") {
		t.Fatalf("status accepted a different workspace: %s", got)
	}

	f.workspace = chatWorkspace
	f.selected(exit.OK, "", "status")
	f.execute(t.Context(), exit.OK, "", "logout")
	f.selected(exit.Auth, "", "status")

	if !slices.Equal(f.revocations, []string{"chat-secret-refresh-1"}) ||
		f.secrets[credentials.Service+"/session-chat-qa"] != "old-chat-session" {
		t.Fatal("logout did not revoke exactly the shared session")
	}
}

func TestChatChannelListNamesProductChannels(t *testing.T) {
	f := newChatFixture(t)
	f.login()

	f.api = func(*http.Request) *http.Response {
		return approvalsAuthReply(http.StatusOK, `{"items":[`+chatChannelJSON+
			`,{"id":"`+chatPostID+`","product":"approvals"},{"id":"`+chatPostID+`","product":"code_review"}]}`)
	}

	got := f.execute(t.Context(), exit.OK, "", "chat", "--workspace", chatWorkspace, "channels", "list")
	want := chatChannelID + "\texample/private\n" + chatPostID + "\t#approvals\n" + chatPostID + "\t#code-review\n"

	if got != want {
		t.Fatalf("channel list = %q, want %q", got, want)
	}
}

func TestChatChannelPaginationAndVerifiedOpen(t *testing.T) {
	f := newChatFixture(t)
	f.login()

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
	f.login()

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

func TestChatPostPreservesIntentAndIDAcrossCredentialRetry(t *testing.T) {
	f := newChatFixture(t)
	f.login()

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

		if r.Header.Get("Authorization") != "Bearer "+chatRetryToken {
			t.Error("retried post did not use refreshed authorization")
		}

		return approvalsAuthReply(http.StatusCreated, `{"id":"`+chatPostID+`"}`)
	}
	got := f.selected(exit.OK, text, "post", chatChannelID, "--stdin", "--request-id", chatRequestID)

	post := "POST /v1/channels/" + chatChannelID + "/posts"
	if posted != 2 || f.refreshes != 2 || !strings.Contains(got, chatPostID) || !strings.Contains(got, chatRequestID) ||
		!slices.Equal(f.apiCalls, []string{"GET /v1/session", post, "GET /v1/session", post}) {
		t.Fatalf("unexpected post retry or receipt: %s (%v)", got, f.apiCalls)
	}
}

func TestChatRejectsRedirectAndOversizedSuccess(t *testing.T) {
	f := newChatFixture(t)
	f.login()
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
		[]string{"GET /v1/session", "GET /v1/channels", "GET /v1/session", "GET /v1/channels"},
	) {
		t.Fatal("Chat followed a redirect or repeated an invalid response")
	}
}

func TestChatAmbiguousPostCanBeRetriedWithGeneratedID(t *testing.T) {
	f := newChatFixture(t)
	f.login()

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
			f.login()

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

			code := cli.Execute(t.Context(), &env, qaTestArgs(args))

			got := stderr.String()
			if code != int(exit.Failure) || len(requestID) != 36 || strings.Contains(got, chatReceiptWriterError) {
				t.Fatalf("expected a sanitized receipt delivery error (exit %d): %s", code, got)
			}

			got = chatPostErrorMessage(t, format, exit.Failure, got)
			if !strings.Contains(got, "Chat post was committed") || !strings.Contains(got, "--request-id "+requestID) {
				t.Fatalf("expected a committed post and its original request ID: %s", got)
			}

			post := "POST /v1/channels/" + chatChannelID + "/posts"
			if !slices.Equal(f.apiCalls, []string{"GET /v1/session", post}) {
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
		f.login()
		f.api = func(*http.Request) *http.Response {
			return approvalsAuthReply(http.StatusCreated, `{"id":"`+chatPostID+`"}`)
		}

		//nolint:forbidigo // exercise the real broken fd 1.
		f.env.Stdout, f.env.Stderr = os.Stdout, os.Stderr
		code := cli.Execute(t.Context(), &f.env, []string{
			"--qa", "chat", "--workspace", chatWorkspace, "post", chatChannelID, "committed",
			"--request-id", chatRequestID,
		})
		os.Exit(code)
	}

	stderr := runChatWithBrokenStdout(t, child)
	if !strings.Contains(stderr, "Chat post was committed") ||
		!strings.Contains(stderr, "--request-id "+chatRequestID) {
		t.Fatalf("broken pipe lost the request ID: %s", stderr)
	}
}

func runChatWithBrokenStdout(t *testing.T, child string) string {
	t.Helper()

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

	return stderr.String()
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
			f.login()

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
