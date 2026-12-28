package cli_test

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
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
	publishAPIOrigin = "https://api.publish.test"
	publishRevision  = `{"number":2,"title":"Demo","description":"","tags":[],"source_kind":"html",` +
		`"created_at":"2026-11-30T14:00:00Z","published_by_user_id":"u1","published_by_agent_id":null,` +
		`"restored_from":null,"url":"https://qa.hepvw.com/demo/r/2/"}`
	publishDocument = `{"slug":"demo","current_revision":2,"state":"published","access":"public",` +
		`"unpublished_at":null,"created_at":"2026-11-30T13:00:00Z","taken_down":null,` +
		`"url":"https://qa.hepvw.com/demo/"}`
	publishAccessView = `{"access":"restricted","viewers":[{"user_id":"u2","email":"a@x","name":"Ann"},` +
		`{"user_id":"u3","email":"b@y","name":""}],"creator":{"user_id":"u1","email":"c@x","name":"Cy"},` +
		`"changed_at":"2026-11-30T15:00:00Z","changed_by":{"kind":"key","user_id":"","email":"","name":"",` +
		`"key_id":"k1","key_kind":"automation"}}`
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
	env   *cli.Env
	calls []publishCall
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
	}

	return f
}

func (f *publishFixture) run(args ...string) (stdout, stderr string, code int) {
	var out, errs bytes.Buffer

	env := *f.env
	env.Stdout, env.Stderr, env.Stdin = &out, &errs, strings.NewReader("")
	code = cli.Execute(context.Background(), &env, qaTestArgs(append([]string{"publish"}, args...)))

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
			want:    "demo  r2  published  public  https://qa.hepvw.com/demo/\n",
		},
		{
			name: "ls takes the last tag", args: []string{"ls", "--tag", "a", "--tag", "b"}, response: page(publishEntry),
			targets: []string{"GET /v1/documents?tag=b"},
			want:    "demo  r2  published  public  https://qa.hepvw.com/demo/\n",
		},
		{
			name: "access", args: []string{"access", "demo"}, response: publishAccessView,
			targets: []string{"GET /v1/documents/demo/access"},
			want: "Access: restricted\nViewers: Ann <a@x>, b@y\nCreator: Cy <c@x>\n" +
				"Changed: 2026-11-30 15:00 UTC by key k1 (automation)\n",
		},
		{
			name: "access restricted", args: []string{
				"access", "demo", "--access", "restricted", "--viewer", "a@x",
				"--viewer", "b@y",
			},
			response: publishAccessView, targets: []string{"PUT /v1/documents/demo/access"},
			body: `{"access":"restricted","viewers":["a@x","b@y"]}`,
			want: "Access: restricted\nViewers: Ann <a@x>, b@y\nCreator: Cy <c@x>\n" +
				"Changed: 2026-11-30 15:00 UTC by key k1 (automation)\n",
		},
		{
			name: "access change", args: []string{"access", "demo", "--access", "workspace"},
			response: `{"access":"workspace","viewers":[],"creator":null,"changed_at":"2026-11-30T15:00:00Z",` +
				`"changed_by":{"kind":"person","user_id":"u1","email":"c@x","name":"Cy"}}`,
			targets: []string{"PUT /v1/documents/demo/access"}, body: `{"access":"workspace"}`,
			want: "Access: workspace\nViewers: none\nCreator: none\nChanged: 2026-11-30 15:00 UTC by Cy <c@x>\n",
		},
		{
			// A person whose profile is gone is still named, by user ID.
			name: "access without profiles", args: []string{"access", "demo"},
			response: `{"access":"public","viewers":[],"creator":{"user_id":"u1","email":"","name":""},` +
				`"changed_at":"2026-11-30T15:00:00Z","changed_by":{"kind":"person","user_id":"u9"}}`,
			targets: []string{"GET /v1/documents/demo/access"},
			want:    "Access: public\nViewers: none\nCreator: u1\nChanged: 2026-11-30 15:00 UTC by u9\n",
		},
		{
			name: "history", args: []string{"history", "demo"},
			response: page(strings.Replace(publishRevision, `"restored_from":null`, `"restored_from":1`, 1)),
			targets:  []string{"GET /v1/documents/demo/revisions?"},
			want:     "r2  2026-11-30 14:00 UTC  Demo (restored from r1)\n",
		},
		{
			name: "search", args: []string{"ls", "hello world", "--tag", "a,b", "--tag", "c"}, response: page(item),
			targets: []string{"GET /v1/search?q=hello+world&tag=a&tag=b&tag=c"},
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
			name: "one file of a revision", args: []string{"fetch", "demo@1/css/site.css"}, response: "body{color:red}",
			targets: []string{"GET /v1/documents/demo/revisions/1/files/css/site.css"}, want: "body{color:red}",
		},
		{
			name: "one file with --revision and --json", args: []string{
				"fetch", "demo/css/site.css", "--revision", "1", "--json",
			}, response: "body{color:red}",
			targets: []string{"GET /v1/documents/demo/revisions/1/files/css/site.css"}, want: "body{color:red}",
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

// TestPublishPushAccess covers --access and --viewer: a new Document needs
// them, an existing one refuses them.
func TestPublishPushAccess(t *testing.T) {
	t.Parallel()

	page := filepath.Join(t.TempDir(), "page.md")
	if err := os.WriteFile(page, []byte("# Hi"), 0o600); err != nil {
		t.Fatal(err)
	}

	newDocument := func(status int, post string) *publishFixture {
		return newPublishFixture(t, func(call publishCall) *http.Response {
			if call.method == http.MethodGet {
				return todoAuthReply(http.StatusNotFound, `{"status":404,"code":"not_found"}`)
			}

			return todoAuthReply(status, post)
		})
	}

	f := newDocument(http.StatusCreated, publishEntry)
	if _, stderr, code := f.run("push", "demo", page, "--access", "restricted", "--viewer", "a@x",
		"--viewer", "b@y"); code != int(exit.OK) {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}

	var meta struct {
		Access  string   `json:"access"`
		Viewers []string `json:"viewers"`
	}
	if err := sonic.UnmarshalString(pushForm(t, f.calls[1]).FormValue("metadata"), &meta); err != nil ||
		meta.Access != "restricted" || !slices.Equal(meta.Viewers, []string{"a@x", "b@y"}) {
		t.Fatalf("metadata %+v (%v)", meta, err)
	}

	// Without --access the API refuses a new Document; hep says what to do, never the API's text.
	f = newDocument(http.StatusBadRequest, `{"status":400,"code":"access_required","detail":"server text"}`)

	_, stderr, code := f.run("push", "demo", page, "--json")
	if code != int(exit.Usage) || stderr != `{"error":{"code":"usage","message":"A new Document needs an Access; `+
		`ask your person which one (public: anyone with the address; workspace: every Member; restricted: `+
		`the Viewers given with --viewer), then rerun push with --access.","problem":"access_required"}}`+"\n" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}

	if strings.Contains(string(f.calls[1].body), `"access"`) {
		t.Fatal("push sent an Access nobody chose")
	}

	// An existing Document changes Access with `hep publish access`, never with push. The
	// message never repeats the slug operand and keeps the environment.
	for _, env := range []string{"qa", "prod"} {
		f = newPublishFixture(t, func(call publishCall) *http.Response {
			if call.method == http.MethodGet {
				return todoAuthReply(http.StatusOK, publishEntry)
			}

			return todoAuthReply(http.StatusBadRequest, `{"status":400,"code":"access_on_existing_document"}`)
		})

		_, stderr, code = f.run("push", "sentinel-slug", page, "--access", "public", "--env", env, "--json")
		if code != int(exit.Usage) || stderr != `{"error":{"code":"usage","message":"That slug already exists, so `+
			`push takes no --access or --viewer; change its Access with `+"`hep publish access <slug> --env "+env+
			"`"+`.","problem":"access_on_existing_document","next":"hep publish access <slug> --env `+env+`"}}`+"\n" {
			t.Fatalf("%s: exit %d, stderr %q", env, code, stderr)
		}
	}
}

func TestPublishJSONCarriesAccess(t *testing.T) {
	t.Parallel()

	t.Run("ls", func(t *testing.T) {
		t.Parallel()

		f := newPublishFixture(t, func(publishCall) *http.Response {
			return todoAuthReply(http.StatusOK, `{"items":[`+publishEntry+`],"next_cursor":""}`)
		})

		stdout, stderr, code := f.run("ls", "--json")

		var entries []struct {
			Document struct {
				Access string `json:"access"`
			} `json:"document"`
		}
		if err := sonic.UnmarshalString(stdout, &entries); code != int(exit.OK) || err != nil ||
			len(entries) != 1 || entries[0].Document.Access != "public" {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})

	t.Run("access", func(t *testing.T) {
		t.Parallel()

		f := newPublishFixture(t, func(publishCall) *http.Response {
			return todoAuthReply(http.StatusOK, publishAccessView)
		})

		stdout, stderr, code := f.run("access", "demo", "--json")

		var got, want any
		if code != int(exit.OK) || sonic.UnmarshalString(stdout, &got) != nil ||
			sonic.UnmarshalString(publishAccessView, &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	})
}

func TestPublishAccessRefusals(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, response string
		status         int
		args           []string
		code           exit.Code
		want           string
	}{
		{
			name: "not the Creator or an admin", status: http.StatusForbidden,
			response: `{"status":403,"code":"access_change_forbidden","detail":"server text"}`,
			args:     []string{"--access", "workspace"}, code: exit.Auth,
			want: `{"error":{"code":"auth","message":"Only the Document's Creator, a workspace owner or admin, or ` +
				`an automation key with publish.write can change its Access.","problem":"access_change_forbidden"}}`,
		},
		{
			name: "viewers who are not Members", status: http.StatusBadRequest,
			response: `{"status":400,"code":"viewer_not_member","detail":"server text",` +
				`"emails":["a@x","b\u001b[31m@y"]}`,
			args: []string{"--access", "restricted", "--viewer", "a@x,b@y"}, code: exit.Usage,
			want: `{"error":{"code":"usage","message":"Every Viewer must be a current Member of the workspace; ` +
				`these are not: a@x, b\\x1b[31m@y","problem":"viewer_not_member"}}`,
		},
		{
			name: "invalid Access", status: http.StatusBadRequest,
			response: `{"status":400,"code":"access_invalid","detail":"server text"}`,
			args:     []string{"--access", "workspace"}, code: exit.Usage,
			want: `{"error":{"code":"usage","message":"Publish refused the Access or its Viewers: --access is ` +
				`public, workspace or restricted, and restricted takes 1 to 100 --viewer emails, the others none.",` +
				`"problem":"access_invalid"}}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			f := newPublishFixture(t, func(publishCall) *http.Response {
				return todoAuthReply(test.status, test.response)
			})

			stdout, stderr, code := f.run(append([]string{"access", "demo", "--json"}, test.args...)...)
			if code != int(test.code) || stdout != "" || stderr != test.want+"\n" {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
			}
		})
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

	dir := t.TempDir()
	text, page := filepath.Join(dir, "notes.txt"), filepath.Join(dir, "page.md")

	for _, path := range []string{text, page} {
		if err := os.WriteFile(path, []byte("hi"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, test := range []struct {
		name string
		args []string
	}{
		{"push a file that is not html or md", []string{"push", "demo", text}},
		{"push a missing path", []string{"push", "demo", filepath.Join(t.TempDir(), "missing")}},
		{"push without a path", []string{"push", "demo"}},
		{"restore without a revision", []string{"restore", "demo"}},
		{"fetch an empty path", []string{"fetch", "demo/"}},
		{"fetch a file of revision 0", []string{"fetch", "demo@0/index.html"}},
		{"fetch two revisions", []string{"fetch", "demo@1", "--revision", "2"}},
		{"search with a state", []string{"ls", "words", "--state", "all"}},
		{"fetch revision 0", []string{"fetch", "demo", "--revision", "0"}},
		{"access without a slug", []string{"access"}},
		// --viewer names the Viewers of restricted Access only, each a plain email.
		{"push viewer without access", []string{"push", "demo", page, "--viewer", "a@x"}},
		{"push empty viewer without access", []string{"push", "demo", page, "--viewer="}},
		{"push viewer with workspace", []string{"push", "demo", page, "--access", "workspace", "--viewer", "a@x"}},
		{"push empty access", []string{"push", "demo", page, "--access="}},
		{"push unknown access", []string{"push", "demo", page, "--access", "SENTINEL"}},
		{"push restricted without viewers", []string{"push", "demo", page, "--access", "restricted"}},
		{"push restricted with an empty viewer", []string{"push", "demo", page, "--access", "restricted", "--viewer="}},
		{"push viewer that is not an email", []string{
			"push", "demo", page, "--access", "restricted", "--viewer",
			"a@x", "--viewer", "SENTINEL",
		}},
		{"push viewer with a display name", []string{
			"push", "demo", page, "--access", "restricted", "--viewer",
			"SENTINEL <a@x>",
		}},
		{"access viewer without access", []string{"access", "demo", "--viewer", "a@x"}},
		{"access empty viewer without access", []string{"access", "demo", "--viewer="}},
		{"access viewer with public", []string{"access", "demo", "--access", "public", "--viewer", "a@x"}},
		{"access empty access", []string{"access", "demo", "--access="}},
		{"access unknown access", []string{"access", "demo", "--access", "SENTINEL"}},
		{"access restricted without viewers", []string{"access", "demo", "--access", "restricted"}},
		{"access viewer that is not an email", []string{
			"access", "demo", "--access", "restricted", "--viewer",
			"SENTINEL@",
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			f := newPublishFixture(t, func(publishCall) *http.Response {
				return todoAuthReply(http.StatusOK, publishEntry)
			})

			_, stderr, code := f.run(test.args...)
			if code != int(exit.Usage) || len(f.calls) != 0 || strings.Contains(stderr, "SENTINEL") {
				t.Fatalf("exit %d after %d requests, stderr %q", code, len(f.calls), stderr)
			}
		})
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

// One file of the current revision, saved under --output, which is never
// overwritten either.
func TestPublishFetchSavesOneFile(t *testing.T) {
	t.Parallel()

	f := newPublishFixture(t, func(call publishCall) *http.Response {
		if strings.Contains(call.target, "/files/") {
			return todoAuthReply(http.StatusOK, "body{}")
		}

		return todoAuthReply(http.StatusOK, publishEntry)
	})
	output := filepath.Join(t.TempDir(), "site.css")

	for _, want := range []exit.Code{exit.OK, exit.Usage} {
		if _, stderr, code := f.run("fetch", "demo/css/site.css", "--output", output); code != int(want) {
			t.Fatalf("exit %d, want %d: %q", code, want, stderr)
		}
	}

	if got := f.targets()[:2]; !slices.Equal(got, []string{
		"GET /v1/documents/demo", "GET /v1/documents/demo/revisions/2/files/css/site.css",
	}) {
		t.Fatalf("requests %v", got)
	}

	if saved, err := os.ReadFile(filepath.Clean(output)); err != nil || string(saved) != "body{}" {
		t.Fatalf("saved %q: %v", saved, err)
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

func TestDirectProductsShareOneSignInButNotBearerOrKey(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	f.issuer.refuse(approvalsAudience)

	var publishBearer, todoBearer string

	env := &cli.Env{
		Source: f.source(), Keyring: f.ring, AccountHome: f.home,
		Gateway: &cli.GatewayHooks{
			Profile: func(name string) (gateway.Profile, error) {
				profile, err := gateway.LookupProfile(name)
				profile.Issuer = f.gateway.URL

				return profile, err
			},
			HTTP:  f.gateway.Client(),
			Now:   f.issuer.clock,
			Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		},
		Publish: &cli.PublishHooks{
			APIURL: publishAPIOrigin,
			HTTP: &http.Client{Transport: todoAuthTransport(func(r *http.Request) (*http.Response, error) {
				publishBearer = r.Header.Get("Authorization")

				return todoAuthReply(http.StatusOK, `{"items":[],"next_cursor":""}`), nil
			})},
		},
		Todo: &cli.TodoHooks{
			APIURL: todoAPIOrigin,
			HTTP: &http.Client{Transport: todoAuthTransport(func(r *http.Request) (*http.Response, error) {
				todoBearer = r.Header.Get("Authorization")

				return todoAuthReply(http.StatusOK, `{}`), nil
			})},
		},
	}

	run := func(want exit.Code, stdin string, args ...string) string {
		t.Helper()

		var out bytes.Buffer

		copyEnv := *env
		copyEnv.Stdout, copyEnv.Stderr, copyEnv.Stdin = &out, &out, strings.NewReader(stdin)

		if code := cli.Execute(t.Context(), &copyEnv, qaTestArgs(args)); code != int(want) {
			t.Fatalf("exit %d, want %d: %s", code, want, out.String())
		}

		return out.String()
	}

	if output := run(exit.Auth, "", "publish", "ls"); !strings.Contains(output, "hep login --env qa") {
		t.Fatalf("Publish did not give shared sign-in advice: %s", output)
	}

	run(exit.OK, "", "login")
	f.shift(7*24*time.Hour - time.Minute)

	run(exit.OK, "", "todo", "list", "--ready")
	run(exit.OK, "", "publish", "ls")

	todoClaims, _ := claimsOf(strings.TrimPrefix(todoBearer, "Bearer "))
	publishClaims, _ := claimsOf(strings.TrimPrefix(publishBearer, "Bearer "))

	if !f.issuer.validAccess(todoBearer, todoAudience) || !f.issuer.validAccess(publishBearer, publishAudience) ||
		todoClaims.ClientID != gateway.HepClient || publishClaims.ClientID != gateway.HepClient {
		t.Fatal("the shared sign-in did not give each product an audience-specific bearer")
	}

	if output := run(exit.Auth, "", "approvals", "status", proposalID); !strings.Contains(output,
		"hepos Approvals is unavailable") {
		t.Fatalf("an ungranted product did not report the grant problem: %s", output)
	}

	run(exit.Auth, "", "approvals", "status", proposalID)

	if resources := listOf(&f.issuer.resources); !slices.Equal(resources,
		[]string{accountsAudience, todoAudience, publishAudience, approvalsAudience, approvalsAudience}) ||
		f.issuer.redemptions.Load() != 1 || f.issuer.ended.Load() {
		t.Fatalf("product commands cached a denial or started a new sign-in: %q", resources)
	}

	run(exit.OK, hepPublishKey+"\n", "key", "store", "publish", "--key-stdin")
	run(exit.OK, "", "logout")
	run(exit.OK, "", "publish", "ls")

	if publishBearer != "Bearer "+hepPublishKey || f.issuer.revokes.Load() != 1 ||
		f.ring.secrets[credentials.Service+"/publish-qa.hep.dev"] != hepPublishKey {
		t.Fatal("logout did not revoke only the shared human sign-in")
	}

	run(exit.Auth, "", "todo", "list", "--ready")
	run(exit.OK, "", "key", "remove", "publish")
	run(exit.Auth, "", "publish", "ls")

	if len(f.ring.secrets) != 0 || f.issuer.revokes.Load() != 1 {
		t.Fatal("local key removal left credentials or contacted the issuer")
	}
}
