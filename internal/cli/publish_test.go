package cli_test

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hepdevorg/hep-cli/internal/cli"
	"github.com/hepdevorg/hep-cli/internal/config"
	"github.com/hepdevorg/hep-cli/internal/exit"
)

const (
	publishAPIOrigin = "https://api.publish.test"
	publishIssuer    = "https://issuer.publish.test"
	publishAccess    = "publish-access-private-value"
	publishRevision  = `{"number":2,"title":"Demo","description":"","tags":[],"source_kind":"html",` +
		`"created_at":"2026-11-30T14:00:00Z","published_by_user_id":"u1","published_by_agent_id":null,` +
		`"restored_from":null,"url":"https://qa.hepvw.com/demo/r/2/"}`
	publishDocument = `{"slug":"demo","current_revision":2,"state":"published","unpublished_at":null,` +
		`"created_at":"2026-11-30T13:00:00Z","taken_down":null,"url":"https://qa.hepvw.com/demo/"}`
	publishEntry = `{"document":` + publishDocument + `,"revision":` + publishRevision + `}`
)

var hepPublishKey = "hep_" + strings.Repeat("p", 88)

// publishCall is one request the fake Publish API saw.
type publishCall struct {
	method, target, auth string
	body                 []byte
	contentType          string
}

type publishFixture struct {
	env    *cli.Env
	calls  []publishCall
	opened []string
}

// newPublishFixture is a home directory whose Publish API answers each
// request with reply.
func newPublishFixture(t *testing.T, reply func(publishCall) *http.Response) *publishFixture {
	t.Helper()

	f := &publishFixture{}
	f.env = &cli.Env{
		Source: config.Source{"HOME": t.TempDir(), "HEP_PUBLISH_API_KEY": hepPublishKey},
		Publish: &cli.PublishHooks{
			APIURL: publishAPIOrigin,
			HTTP: &http.Client{Transport: todoAuthTransport(func(r *http.Request) (*http.Response, error) {
				call := publishCall{
					method: r.Method, target: r.URL.RequestURI(), auth: r.Header.Get("Authorization"),
					contentType: r.Header.Get("Content-Type"),
				}

				if r.Body != nil {
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}

					call.body = body
				}

				if r.URL.Host != "api.publish.test" {
					t.Errorf("request left the Publish API: %s", r.URL.Host)
				}

				f.calls = append(f.calls, call)

				return reply(call), nil
			})},
		},
		OpenURL: func(_ context.Context, url string) error {
			f.opened = append(f.opened, url)

			return nil
		},
	}

	return f
}

func (f *publishFixture) run(args ...string) (stdout, stderr string, code int) {
	var out, errs bytes.Buffer

	env := *f.env
	env.Stdout, env.Stderr, env.Stdin = &out, &errs, strings.NewReader("")
	code = cli.Execute(context.Background(), &env, append([]string{"publish"}, args...))

	return out.String(), errs.String(), code
}

func (f *publishFixture) targets() []string {
	targets := make([]string, 0, len(f.calls))
	for _, call := range f.calls {
		targets = append(targets, call.method+" "+call.target)
	}

	return targets
}

func TestPublishCommands(t *testing.T) {
	t.Parallel()

	page := func(items string) string { return `{"items":[` + items + `],"next_cursor":""}` }
	item := `{"slug":"demo","title":"Demo","description":"","tags":["a"],"current_revision":2,` +
		`"published_at":"2026-11-30T14:00:00Z","url":"https://qa.hepvw.com/demo/","preview_url":null}`

	for _, test := range []struct {
		name     string
		args     []string
		response string
		targets  []string
		body     string
		want     string
	}{
		{
			name: "ls", args: []string{"ls", "--state", "all", "--tag", "a"}, response: page(publishEntry),
			targets: []string{"GET /v1/documents?state=all&tag=a"},
			want:    "demo  r2  published  https://qa.hepvw.com/demo/\n",
		},
		{
			name: "history", args: []string{"history", "demo"},
			response: page(strings.Replace(publishRevision, `"restored_from":null`, `"restored_from":1`, 1)),
			targets:  []string{"GET /v1/documents/demo/revisions?"},
			want:     "r2  2026-11-30 14:00 UTC  Demo (restored from r1)\n",
		},
		{
			name: "search", args: []string{"search", "hello world", "--tag", "a,b"}, response: page(item),
			targets: []string{"GET /v1/search?q=hello+world&tag=a&tag=b"},
			want:    "demo  Demo  https://qa.hepvw.com/demo/\n",
		},
		{
			name: "restore", args: []string{"restore", "demo", "--revision", "1", "--expected-revision", "2"},
			response: publishEntry, targets: []string{"POST /v1/documents/demo/restore"},
			body: `{"revision":1,"expected_revision":2}`,
			want: "Restored revision 1 of demo as revision 2: https://qa.hepvw.com/demo/\n",
		},
		{
			name: "unpublish", args: []string{"unpublish", "demo"}, response: publishEntry,
			targets: []string{"POST /v1/documents/demo/unpublish"},
			want:    "Unpublished demo; its addresses answer 404 until you publish or restore it.\n",
		},
		{
			name: "get pinned revision", args: []string{"get", "demo@1/css/site.css"}, response: "body{color:red}",
			targets: []string{"GET /v1/documents/demo/revisions/1/files/css/site.css"}, want: "body{color:red}",
		},
		{
			name: "open", args: []string{"open", "demo"}, response: publishEntry,
			targets: []string{"GET /v1/documents/demo"}, want: "Opened https://qa.hepvw.com/demo/\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			f := newPublishFixture(t, func(publishCall) *http.Response {
				return todoAuthReply(http.StatusOK, test.response)
			})

			stdout, stderr, code := f.run(test.args...)
			if code != int(exit.OK) || stdout != test.want {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
			}

			if got := f.targets(); !slices.Equal(got, test.targets) {
				t.Fatalf("requests %v, want %v", got, test.targets)
			}

			if f.calls[0].auth != "Bearer "+hepPublishKey {
				t.Fatal("the request did not carry HEP_PUBLISH_API_KEY")
			}

			if test.body != "" && string(f.calls[0].body) != test.body {
				t.Fatalf("body %s, want %s", f.calls[0].body, test.body)
			}
		})
	}
}

func TestPublishPushZipsTheFolder(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for name, content := range map[string]string{
		"index.html": "<h1>Hi</h1>", "img/logo.svg": "<svg/>", ".git/HEAD": "ref", ".DS_Store": "x",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A new Document: the title defaults to the slug.
	f := newPublishFixture(t, func(call publishCall) *http.Response {
		if call.method == http.MethodGet {
			return todoAuthReply(http.StatusNotFound, `{"status":404,"code":"not_found"}`)
		}

		return todoAuthReply(http.StatusCreated, publishEntry)
	})

	stdout, stderr, code := f.run("push", "demo", dir, "--tag", "a,b", "--expected-revision", "0")
	if code != int(exit.OK) || stdout != "Published demo revision 2: https://qa.hepvw.com/demo/\n"+
		"Revision 2 stays at https://qa.hepvw.com/demo/r/2/\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	if got := f.targets(); !slices.Equal(got, []string{
		"GET /v1/documents/demo", "POST /v1/documents/demo/revisions",
	}) {
		t.Fatalf("requests %v", got)
	}

	request := pushForm(t, f.calls[1])
	if got := request.FormValue("metadata"); got != `{"title":"demo","description":"","tags":["a","b"],`+
		`"expected_revision":0}` {
		t.Fatalf("metadata %s", got)
	}

	bundle, _, err := request.FormFile("bundle")
	if err != nil {
		t.Fatal(err)
	}

	raw, err := io.ReadAll(bundle)
	if err != nil {
		t.Fatal(err)
	}

	archive, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}

	var names []string
	for _, file := range archive.File {
		names = append(names, file.Name)
	}

	slices.Sort(names)

	if !slices.Equal(names, []string{"img/logo.svg", "index.html"}) {
		t.Fatalf("bundle holds %v", names)
	}
}

func TestPublishPushKeepsTheCurrentMetadata(t *testing.T) {
	t.Parallel()

	page := filepath.Join(t.TempDir(), "page.md")
	if err := os.WriteFile(page, []byte("# Hi"), 0o600); err != nil {
		t.Fatal(err)
	}

	current := strings.Replace(strings.Replace(publishEntry, `"description":""`, `"description":"Old"`, 1),
		`"tags":[]`, `"tags":["x"]`, 1)
	f := newPublishFixture(t, func(publishCall) *http.Response { return todoAuthReply(http.StatusOK, current) })

	if _, stderr, code := f.run("push", "demo", page, "--tag", "a"); code != int(exit.OK) {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}

	// Only the flags given replace the Current Revision's metadata.
	if got := pushForm(t, f.calls[1]).FormValue("metadata"); got != `{"title":"Demo","description":"Old",`+
		`"tags":["a"]}` {
		t.Fatalf("metadata %s", got)
	}

	f = newPublishFixture(t, func(publishCall) *http.Response { return todoAuthReply(http.StatusOK, current) })

	if _, _, code := f.run("push", "demo", page, "--title", "T", "--description", "D", "--tag", ""); code != 0 ||
		len(
			f.calls,
		) != 1 || pushForm(t, f.calls[0]).FormValue("metadata") != `{"title":"T","description":"D","tags":[]}` {
		t.Fatalf("explicit metadata was not sent alone (exit %d, %d requests)", code, len(f.calls))
	}
}

// pushForm parses a push request's multipart body.
func pushForm(t *testing.T, call publishCall) *http.Request {
	t.Helper()

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "/", bytes.NewReader(call.body))
	if err != nil {
		t.Fatal(err)
	}

	request.Header.Set("Content-Type", call.contentType)

	if err = request.ParseMultipartForm(1 << 20); err != nil {
		t.Fatal(err)
	}

	return request
}

func TestPublishRefusalsBeforeAnyRequest(t *testing.T) {
	t.Parallel()

	text := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(text, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"push", "demo", text},
		{"push", "demo", filepath.Join(t.TempDir(), "missing")},
		{"push", "demo"},
		{"restore", "demo"},
		{"get", "demo"},
		{"get", "demo@0/index.html"},
		{"fetch", "demo", "--revision", "0"},
	} {
		f := newPublishFixture(t, func(publishCall) *http.Response {
			return todoAuthReply(http.StatusOK, publishEntry)
		})

		if _, _, code := f.run(args...); code != int(exit.Usage) || len(f.calls) != 0 {
			t.Fatalf("%v: exit %d after %d requests", args, code, len(f.calls))
		}
	}
}

func TestPublishFetchNeverOverwrites(t *testing.T) {
	t.Parallel()

	f := newPublishFixture(t, func(call publishCall) *http.Response {
		if strings.HasSuffix(call.target, "/bundle") {
			return todoAuthReply(http.StatusOK, "PK-zip")
		}

		return todoAuthReply(http.StatusOK, publishEntry)
	})
	output := filepath.Join(t.TempDir(), "demo.zip")

	stdout, stderr, code := f.run("fetch", "demo", "--output", output, "--json")
	if code != int(exit.OK) || stdout != `{"slug":"demo","revision":2,"path":"`+output+`"}`+"\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}

	if got := f.targets(); !slices.Equal(got, []string{
		"GET /v1/documents/demo", "GET /v1/documents/demo/revisions/2/bundle",
	}) {
		t.Fatalf("requests %v", got)
	}

	if saved, err := os.ReadFile(filepath.Clean(output)); err != nil || string(saved) != "PK-zip" {
		t.Fatalf("saved %q: %v", saved, err)
	}

	if _, _, code = f.run("fetch", "demo", "--revision", "1", "--output", output); code != int(exit.Usage) {
		t.Fatalf("an existing file was not refused (exit %d)", code)
	}

	if saved, err := os.ReadFile(filepath.Clean(output)); err != nil || string(saved) != "PK-zip" {
		t.Fatal("fetch replaced an existing file")
	}
}

func TestPublishOpenOnlyHandsOutWebAddresses(t *testing.T) {
	t.Parallel()

	f := newPublishFixture(t, func(publishCall) *http.Response {
		return todoAuthReply(http.StatusOK, strings.Replace(publishEntry, "https://qa.hepvw.com/demo/\"",
			"file:///etc/passwd\"", 1))
	})

	if _, _, code := f.run("open", "demo"); code != int(exit.Failure) || len(f.opened) != 0 {
		t.Fatalf("a non-https address was opened (exit %d, opened %v)", code, f.opened)
	}
}

func TestPublishErrors(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, response string
		status         int
		code           exit.Code
		want           string
	}{
		{
			name: "conflict names the current revision", status: http.StatusConflict,
			response: `{"status":409,"code":"revision_conflict","current_revision":4}`, code: exit.Conflict,
			want: `{"error":{"code":"conflict","message":"The current revision is 4.","problem":"revision_conflict"}}`,
		},
		{
			name: "slug taken", status: http.StatusConflict, response: `{"status":409,"code":"slug_taken"}`,
			code: exit.Conflict,
			want: `{"error":{"code":"conflict","message":"Another workspace owns that slug; choose another.",` +
				`"problem":"slug_taken"}}`,
		},
		{
			name: "refused key", status: http.StatusUnauthorized, response: `{"status":401,"code":"unauthenticated"}`,
			code: exit.Auth,
			want: `{"error":{"code":"auth","message":"Publish refused the key: it is unknown, expired or revoked; ` +
				`create one in Accounts → Workspace → API keys (https://app.accounts.qa.hep.dev)",` +
				`"problem":"unauthenticated"}}`,
		},
		{
			name: "server detail is not echoed", status: http.StatusTeapot,
			response: `{"status":418,"code":"brewing","detail":"` + hepPublishKey + `"}`, code: exit.Failure,
			want: `{"error":{"code":"failure","message":"Publish request failed (HTTP 418)","problem":"http_418"}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			f := newPublishFixture(t, func(publishCall) *http.Response {
				return todoAuthReply(test.status, test.response)
			})

			stdout, stderr, code := f.run("unpublish", "demo", "--json")
			if code != int(test.code) || stdout != "" || stderr != test.want+"\n" {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
			}
		})
	}
}

func TestPublishProductSignIn(t *testing.T) {
	t.Parallel()

	ring := memRing{secrets: map[string]string{}}
	env := &cli.Env{
		Source: config.Source{"HOME": t.TempDir()}, Keyring: ring,
		Publish: &cli.PublishHooks{
			Issuer: publishIssuer, APIURL: publishAPIOrigin,
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		},
	}

	var bearers []string

	env.Publish.HTTP = &http.Client{Transport: todoAuthTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.publish.test" {
			bearers = append(bearers, r.Header.Get("Authorization"))

			return todoAuthReply(http.StatusOK, `{"items":[],"next_cursor":""}`), nil
		}

		if r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				return nil, err
			}

			if r.Form.Get("client_id") != "hepf-cli" {
				t.Error("the Publish device flow did not use the hepf-cli client")
			}

			if r.URL.Path != "/revoke" && r.Form.Get("resource") != "hepf-api" {
				t.Error("the Publish device flow did not ask for the hepf-api audience")
			}
		}

		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			return todoAuthReply(http.StatusOK, `{"issuer":"`+publishIssuer+`",`+
				`"device_authorization_endpoint":"`+publishIssuer+`/authorize",`+
				`"token_endpoint":"`+publishIssuer+`/token","revocation_endpoint":"`+publishIssuer+`/revoke"}`), nil
		case "/authorize":
			return todoAuthReply(http.StatusOK, `{"device_code":"publish-device","user_code":"PUBL-1234",`+
				`"verification_uri":"`+publishIssuer+`/approve","interval":1,"expires_in":600}`), nil
		case "/token":
			return todoAuthReply(http.StatusOK, `{"access_token":"`+publishAccess+`",`+
				`"refresh_token":"publish-refresh","token_type":"Bearer","expires_in":300}`), nil
		case "/revoke":
			return todoAuthReply(http.StatusOK, "{}"), nil
		}

		return todoAuthReply(http.StatusNotFound, "{}"), nil
	})}

	run := func(stdin string, args ...string) (int, string) {
		var out bytes.Buffer

		copyEnv := *env
		copyEnv.Stdout, copyEnv.Stderr, copyEnv.Stdin = &out, &out, strings.NewReader(stdin)

		return cli.Execute(context.Background(), &copyEnv, args), out.String()
	}

	if code, output := run("", "publish", "ls"); code != int(exit.Auth) ||
		!strings.Contains(output, "hep login --product publish --env qa") || len(bearers) != 0 {
		t.Fatalf("no sign-in did not fail closed (exit %d): %s", code, output)
	}

	if code, output := run("", "login", "--product", "publish"); code != int(exit.OK) ||
		!strings.Contains(output, "Signed hep in to Publish (qa).") || strings.Contains(output, publishAccess) {
		t.Fatalf("Publish login failed (exit %d): %s", code, output)
	}

	if code, _ := run("", "publish", "ls"); code != int(exit.OK) || bearers[0] != "Bearer "+publishAccess {
		t.Fatalf("ls did not send the sign-in's token (exit %d)", code)
	}

	// A stored key wins over the sign-in until a logout deletes both.
	if code, _ := run(hepPublishKey+"\n", "login", "--product", "publish", "--auth", "key", "--key-stdin"); code != 0 {
		t.Fatalf("storing the key failed (exit %d)", code)
	}

	if code, _ := run("", "publish", "ls"); code != int(exit.OK) || bearers[1] != "Bearer "+hepPublishKey {
		t.Fatalf("ls did not send the stored key (exit %d)", code)
	}

	if code, _ := run("", "logout", "--product", "publish"); code != int(exit.OK) {
		t.Fatalf("logout failed (exit %d)", code)
	}

	if len(ring.secrets) != 0 {
		t.Fatalf("logout left Publish credentials: %d", len(ring.secrets))
	}
}
