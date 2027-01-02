package arena_test

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, name, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// As a command, this text would be longer than a line may be, and end the session.
func TestTheLongestDocumentIsPublishedAndTheSessionStays(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{"/agent-api/documents": {http.StatusCreated, `{"url":"https://arena/doc"}`}})
	r.online()

	markdown := strings.Repeat("\"é\n", 1<<18)[:1<<20]
	path := write(t, "Research.MD", markdown)

	r.command(line{"id": "1", "op": "publish", "args": line{"path": path, "target": "#all", "title": "Research"}})

	if got := r.event("result"); got["ok"] != true {
		t.Fatalf("answered %v", got)
	}

	if got := next(t, r.calls, "the document"); got.method != http.MethodPost || got.path != "/agent-api/documents" {
		t.Fatalf("called %v", got)
	}

	sent := decode(t, next(t, r.bodies, "its text"))
	if sent["markdown"] != markdown || sent["title"] != "Research" || sent["target"] != "#all" {
		t.Fatalf("sent %d bytes as %v to %v", len(markdown), sent["title"], sent["target"])
	}

	// What stays as it is must not arrive as empty.
	for _, name := range []string{"id", "kind", "path"} {
		if value, found := sent[name]; found {
			t.Fatalf("sent %s as %v", name, value)
		}
	}

	r.command(line{"id": "2", "op": "documents", "args": line{"target": "#all"}})

	if got := r.event("result"); got["id"] != "2" || got["ok"] != true {
		t.Fatalf("answered %v", got)
	}
}

func TestSendFilesKeepsBytesAndReplyTrigger(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{
		"/agent-api/attachment/upload": {
			http.StatusOK,
			`{"attachments":[{"attachmentId":"a1"},{"attachmentId":"a2"}]}`,
		},
		"/agent-api/message/send": {http.StatusOK, `{"held":true}`},
	})
	r.online()

	path := write(t, "Report.pdf", "%PDF-1.4\n\x00test")
	notes := write(t, "Notes.txt", "notes")
	r.command(line{"id": "1", "op": "send-files", "args": line{
		"target": "thread:deadbeef", "replyTo": "a0", "files": []string{path, notes},
	}})

	if got := r.event("result"); got["ok"] != true {
		t.Fatalf("answered %v", got)
	}

	if got := next(t, r.calls, "the upload"); got.path != "/agent-api/attachment/upload" {
		t.Fatalf("called %v", got)
	}

	body := next(t, r.bodies, "the upload body")
	boundary, _, _ := bytes.Cut(body, []byte("\r\n"))

	form, err := multipart.NewReader(bytes.NewReader(body), string(boundary[2:])).ReadForm(1024)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := form.RemoveAll(); err != nil {
			t.Error(err)
		}
	})

	files := form.File["files"]
	if len(files) != 2 || !slices.Equal(form.Value["channel"], []string{"thread:deadbeef"}) ||
		files[0].Filename != "Report.pdf" || files[0].Header.Get("Content-Type") != "application/pdf" {
		t.Fatalf("wrong multipart upload: %v", form)
	}

	for i, want := range []string{"%PDF-1.4\n\x00test", "notes"} {
		f, err := files[i].Open()
		if err != nil {
			t.Fatal(err)
		}

		got, err := io.ReadAll(f)
		if closed := f.Close(); err == nil {
			err = closed
		}

		if err != nil || string(got) != want {
			t.Fatalf("file %d: got %q, %v", i, got, err)
		}
	}

	if got := next(t, r.calls, "the message"); got.path != "/agent-api/message/send" {
		t.Fatalf("called %v", got)
	}

	sent := decode(t, next(t, r.bodies, "the message body"))

	ids, ok := sent["attachmentIds"].([]any)
	if !ok || sent["replyTo"] != "a0" || sent["target"] != "thread:deadbeef" ||
		!slices.Equal(ids, []any{"a1", "a2"}) || sent["files"] != nil {
		t.Fatalf("sent %v", sent)
	}
}

func TestOnlyMarkdownFilesArePublished(t *testing.T) {
	t.Parallel()

	r := join(t, nil)
	r.online()

	folder := filepath.Join(t.TempDir(), "folder.md")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}

	// A repository from someone else can contain such a link.
	disguised := filepath.Join(filepath.Dir(folder), "notes.md")
	if err := os.Symlink(write(t, ".env", "KEY=secret"), disguised); err != nil {
		t.Fatal(err)
	}

	for path, code := range map[string]any{
		disguised:                          "NOT_MARKDOWN",
		write(t, ".env", "KEY=secret"):     "NOT_MARKDOWN",
		write(t, "notes.md.key", "secret"): "NOT_MARKDOWN",
		folder:                             "NOT_MARKDOWN",
		"":                                 "NOT_MARKDOWN",
		write(t, "long.md", strings.Repeat("x", 1<<20+1)):   "TOO_LARGE",
		filepath.Join(filepath.Dir(folder), "not-there.md"): nil,
	} {
		r.command(line{"id": "1", "op": "publish", "args": line{"path": path, "target": "#all", "title": "T"}})

		if got := r.event("result"); got["ok"] != nil || got["error"] == nil || got["code"] != code {
			t.Fatalf("%q answered %v", path, got)
		}
	}

	r.noCalls()
}

// The title comes from other people, so it must not decide where the file goes.
func TestDocumentIsSavedForTheHarness(t *testing.T) {
	t.Parallel()

	r := join(t, map[string]answer{"/agent-api/documents/d1": {
		http.StatusOK,
		`{"document":{"title":"../../What we found","kind":"slides","version":3},"url":"https://arena/doc","markdown":"# Hi"}`,
	}})
	r.online()
	r.command(line{"id": "1", "op": "document", "args": line{"id": "d1"}})

	got := r.event("result")

	data, ok := got["data"].(map[string]any)
	if !ok || data["kind"] != "slides" || data["url"] != "https://arena/doc" {
		t.Fatalf("answered %v", got)
	}

	path, ok := data["path"].(string)
	if !ok {
		t.Fatalf("answered %v", got)
	}

	content, err := os.ReadFile(path) //nolint:gosec // G304: the file the bridge just saved.
	if err != nil || string(content) != "# Hi" {
		t.Fatalf("saved %q, %v", content, err)
	}

	if same, err := filepath.Match("*-..-..-What-we-found.md", filepath.Base(path)); err != nil || !same {
		t.Fatalf("saved as %s", path)
	}

	r.command(line{"id": "2", "op": "document", "args": line{"id": "../servers"}})
	r.event("result")

	next(t, r.calls, "the document")

	if got := next(t, r.calls, "the other"); got.path != "/agent-api/documents/../servers" {
		t.Fatalf("an ID led to %s", got.path)
	}
}
